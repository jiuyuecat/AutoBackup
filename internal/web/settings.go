package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// settingKeys 是 PUT /api/settings 允许写入的键，顺序用于稳定的错误定位。
// 键与默认值见 docs/DEVELOPMENT.md 第 5 节。
var settingKeys = []string{
	"web.host",
	"web.port",
	"web.open_browser",
	"log.level",
	"mode",
	"parallel.max",
	"msg",
	"ui.labels",
}

// restartSettingKeys 是修改后需要重启进程才能生效的设置；界面会提示用户。
var restartSettingKeys = map[string]bool{
	"web.host":         true,
	"web.port":         true,
	"web.open_browser": true,
	"log.level":        true,
	"mode":             true,
	"parallel.max":     true,
}

var (
	logLevels = map[string]bool{
		"trace": true,
		"debug": true,
		"info":  true,
		"warn":  true,
		"error": true,
	}
	runModes = map[string]bool{
		"serial":   true,
		"parallel": true,
		"hybrid":   true,
	}
)

type settingsBody struct {
	OK       bool              `json:"ok"`
	Settings map[string]string `json:"settings"`
}

type settingsUpdateBody struct {
	OK              bool              `json:"ok"`
	Settings        map[string]string `json:"settings"`
	RestartRequired bool              `json:"restart_required"`
}

type settingFieldErrorBody struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Field string `json:"field"`
}

func writeSettingFieldError(w http.ResponseWriter, r *http.Request, field, msg string) {
	writeJSON(w, r, http.StatusBadRequest, settingFieldErrorBody{OK: false, Error: msg, Field: field})
}

// handleSettings 处理 GET/PUT /api/settings。设置只存 SQLite，不读取 YAML。
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, r, http.StatusServiceUnavailable, "设置存储未配置")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.getSettings(w, r)
	case http.MethodPut:
		s.updateSettings(w, r)
	default:
		methodNotAllowed(w, r, "GET, HEAD, PUT")
	}
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "读取设置失败")
		return
	}
	writeJSON(w, r, http.StatusOK, settingsBody{OK: true, Settings: settings})
}

func (s *Server) updateSettings(w http.ResponseWriter, r *http.Request) {
	raw, ok := decodeSettingsPayload(w, r)
	if !ok {
		return
	}
	if len(raw) == 0 {
		writeError(w, r, http.StatusBadRequest, "请求体中没有设置项")
		return
	}

	// 先统一校验，再逐项写库，避免未知键/非法值导致半更新。
	values := make(map[string]string, len(raw))
	restartRequired := false
	for _, key := range settingKeys {
		item, present := raw[key]
		if !present {
			continue
		}
		value, err := normalizeSettingValue(key, item)
		if err != nil {
			writeSettingFieldError(w, r, key, err.Error())
			return
		}
		values[key] = value
		if restartSettingKeys[key] {
			restartRequired = true
		}
	}

	unknown := make([]string, 0)
	for key := range raw {
		if !isSettingKey(key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		writeSettingFieldError(w, r, unknown[0], fmt.Sprintf("未知的设置项 %q", unknown[0]))
		return
	}

	for _, key := range settingKeys {
		value, present := values[key]
		if !present {
			continue
		}
		if err := s.store.SetSetting(r.Context(), key, value); err != nil {
			writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("保存设置 %q 失败", key))
			return
		}
	}

	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "读取设置失败")
		return
	}
	writeJSON(w, r, http.StatusOK, settingsUpdateBody{
		OK:              true,
		Settings:        settings,
		RestartRequired: restartRequired,
	})
}

// decodeSettingsPayload 接受 {"settings":{...}} 或直接的对象映射；值的类型
// 保留为 RawMessage，交给 normalizeSettingValue 逐键解释。
func decodeSettingsPayload(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "请求体过大：上限为 1MB")
			return nil, false
		}
		writeError(w, r, http.StatusBadRequest, "请求体必须是合法的 JSON 对象")
		return nil, false
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		writeError(w, r, http.StatusBadRequest, "请求体必须是单个 JSON 对象")
		return nil, false
	}
	if raw == nil {
		writeError(w, r, http.StatusBadRequest, "请求体必须是合法的 JSON 对象")
		return nil, false
	}

	// 只带 settings 一个键时视为信封格式；裸映射原样使用。
	if len(raw) == 1 {
		if envelope, present := raw["settings"]; present {
			var inner map[string]json.RawMessage
			if err := json.Unmarshal(envelope, &inner); err != nil || inner == nil {
				writeSettingFieldError(w, r, "settings", "settings 必须是 JSON 对象")
				return nil, false
			}
			return inner, true
		}
	}
	return raw, true
}

func isSettingKey(key string) bool {
	for _, allowed := range settingKeys {
		if key == allowed {
			return true
		}
	}
	return false
}

// normalizeSettingValue 校验单个设置并返回存入 SQLite 的规范字符串。
func normalizeSettingValue(key string, raw json.RawMessage) (string, error) {
	switch key {
	case "web.host":
		value, ok := rawJSONString(raw)
		if !ok {
			return "", errors.New("监听地址必须是字符串")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return "", errors.New("监听地址不能为空")
		}
		if strings.ContainsAny(value, " \t\r\n/\\") {
			return "", errors.New("监听地址不能包含空格或斜杠")
		}
		return value, nil

	case "web.port":
		value, ok := rawInteger(raw)
		if !ok || value < 1 || value > 65535 {
			return "", errors.New("端口必须是 1-65535 的整数")
		}
		return strconv.FormatInt(value, 10), nil

	case "web.open_browser":
		value, ok := rawBoolean(raw)
		if !ok {
			return "", errors.New("自动打开浏览器必须是 true 或 false")
		}
		if value {
			return "true", nil
		}
		return "false", nil

	case "log.level":
		value, ok := rawJSONString(raw)
		if !ok {
			return "", errors.New("日志级别必须是字符串")
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if !logLevels[value] {
			return "", errors.New("日志级别必须是 trace、debug、info、warn 或 error")
		}
		return value, nil

	case "mode":
		value, ok := rawJSONString(raw)
		if !ok {
			return "", errors.New("调度模式必须是字符串")
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if !runModes[value] {
			return "", errors.New("调度模式必须是 serial、parallel 或 hybrid")
		}
		return value, nil

	case "parallel.max":
		value, ok := rawInteger(raw)
		if !ok || value < 1 || value > 16 {
			return "", errors.New("并行任务数必须是 1-16 的整数")
		}
		return strconv.FormatInt(value, 10), nil

	case "msg":
		value, ok := rawJSONString(raw)
		if !ok {
			return "", errors.New("消息模板必须是字符串")
		}
		if utf8.RuneCountInString(value) > 1000 {
			return "", errors.New("消息模板不能超过 1000 个字符")
		}
		return value, nil

	case "ui.labels":
		value, err := normalizeLabels(raw)
		if err != nil {
			return "", err
		}
		if utf8.RuneCountInString(value) > 4000 {
			return "", errors.New("界面文本不能超过 4000 个字符")
		}
		return value, nil
	}
	return "", fmt.Errorf("未知的设置项 %q", key)
}

// normalizeLabels 接受 JSON 对象或对象字符串，统一存成紧凑 JSON 字符串。
func normalizeLabels(raw json.RawMessage) (string, error) {
	text := ""
	if value, ok := rawJSONString(raw); ok {
		text = value
	} else {
		trimmed := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(trimmed, "{") {
			return "", errors.New("界面文本必须是合法的 JSON 对象")
		}
		text = trimmed
	}

	var labels map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &labels); err != nil || labels == nil {
		return "", errors.New("界面文本必须是合法的 JSON 对象")
	}
	compact, err := json.Marshal(labels)
	if err != nil {
		return "", errors.New("界面文本必须是合法的 JSON 对象")
	}
	return string(compact), nil
}

func rawJSONString(raw json.RawMessage) (string, bool) {
	if isJSONNull(raw) {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func rawInteger(raw json.RawMessage) (int64, bool) {
	if isJSONNull(raw) {
		return 0, false
	}
	if value, ok := rawJSONString(raw); ok {
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return n, err == nil
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(number.String(), 10, 64)
	return n, err == nil
}

func rawBoolean(raw json.RawMessage) (bool, bool) {
	if isJSONNull(raw) {
		return false, false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err == nil {
		return value, true
	}
	text, ok := rawJSONString(raw)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

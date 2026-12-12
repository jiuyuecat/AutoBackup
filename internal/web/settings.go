package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"autobackup/internal/config"
)

// 设置键、默认值与重启标志只从 config.SettingSpecs 派生，Web 与 app 不再
// 各自枚举同一组键。
func settingKeys() []string {
	keys := make([]string, 0, len(config.SettingSpecs))
	for _, spec := range config.SettingSpecs {
		keys = append(keys, spec.Key)
	}
	return keys
}

var logLevels = map[string]bool{
	"trace": true,
	"debug": true,
	"info":  true,
	"warn":  true,
	"error": true,
}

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
		writeInternalError(w, r, "读取设置失败", err, "读取设置失败")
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

	old, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeInternalError(w, r, "读取设置失败", err, "读取设置失败")
		return
	}

	// 先统一校验，再用单事务写库，避免未知键/非法值导致半更新。
	values := make(map[string]string, len(raw))
	for _, key := range settingKeys() {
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
	}

	unknown := make([]string, 0)
	for key := range raw {
		if !config.IsSettingKey(key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		writeSettingFieldError(w, r, unknown[0], fmt.Sprintf("未知的设置项 %q", unknown[0]))
		return
	}

	restartRequired := false
	for key, value := range values {
		if config.SettingNeedsRestart(key) && old[key] != value {
			restartRequired = true
		}
	}
	if err := s.store.SetSettings(r.Context(), values); err != nil {
		writeInternalError(w, r, "保存设置失败", err, "保存设置失败")
		return
	}

	settings, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeInternalError(w, r, "读取设置失败", err, "读取设置失败")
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

// validateListenHost 校验 web.host：只接受主机名、IPv4 或不带方括号的 IPv6
// 字面量；端口必须通过 web.port 设置，避免保存 "127.0.0.1:9000" 后程序
// 启动时 net.JoinHostPort 生成非法监听地址。
func validateListenHost(value string) error {
	if strings.HasPrefix(value, "[") || strings.HasSuffix(value, "]") {
		return errors.New("监听地址不要使用方括号；IPv6 直接填写地址（如 ::1），端口用 web.port 设置")
	}
	if strings.Contains(value, ":") {
		if net.ParseIP(value) == nil {
			return errors.New("监听地址格式无效：不能包含端口；IPv6 直接填写地址，端口用 web.port 设置")
		}
		return nil
	}
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z',
			char >= 'A' && char <= 'Z',
			char >= '0' && char <= '9',
			char == '.', char == '-', char == '_':
		default:
			return fmt.Errorf("监听地址包含非法字符 %q", char)
		}
	}
	return nil
}

// normalizeSettingValue 校验单个设置并返回存入 SQLite 的规范字符串。
func normalizeSettingValue(key string, raw json.RawMessage) (string, error) {
	switch key {
	case config.SettingWebHost:
		value, ok := rawJSONString(raw)
		if !ok {
			return "", errors.New("监听地址必须是字符串")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return "", errors.New("监听地址不能为空")
		}
		if err := validateListenHost(value); err != nil {
			return "", err
		}
		return value, nil

	case config.SettingWebPort:
		value, ok := rawInteger(raw)
		if !ok || value < 1 || value > 65535 {
			return "", errors.New("端口必须是 1-65535 的整数")
		}
		return strconv.FormatInt(value, 10), nil

	case config.SettingLogLevel:
		value, ok := rawJSONString(raw)
		if !ok {
			return "", errors.New("日志级别必须是字符串")
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if !logLevels[value] {
			return "", errors.New("日志级别必须是 trace、debug、info、warn 或 error")
		}
		return value, nil

	case config.SettingSealAsync:
		value, ok := rawBool(raw)
		if !ok {
			return "", errors.New("增量封卷后台写入必须是布尔值")
		}
		return strconv.FormatBool(value), nil
	}
	return "", fmt.Errorf("未知的设置项 %q", key)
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

// rawBool 接受 JSON 布尔、字符串 "true"/"false"/"1"/"0"，归一为布尔值；
// 其余类型（数字、null、空字符串等）视为非法。
func rawBool(raw json.RawMessage) (bool, bool) {
	if isJSONNull(raw) {
		return false, false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err == nil {
		return value, true
	}
	if s, ok := rawJSONString(raw); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "1":
			return true, true
		case "false", "0":
			return false, true
		}
	}
	return false, false
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

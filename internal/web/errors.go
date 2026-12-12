package web

import (
	"errors"
	"fmt"
	"net/http"

	"autobackup/internal/config"
)

// statusError 是携带 HTTP 状态码的错误。状态码与客户端文案由构造它的业务
// 边界决定，调用方统一用 errors.As 判断，不再解析错误文案。
//
// cause 只用于日志，不会进入响应体；500 的响应文案固定为 msg，避免把
// SQL、文件路径或索引库细节回传给浏览器。
type statusError struct {
	status int
	msg    string
	cause  error
}

func (e *statusError) Error() string { return e.msg }

// Unwrap 暴露底层错误，便于 errors.Is/As 继续匹配（例如 fs.ErrNotExist）。
func (e *statusError) Unwrap() error { return e.cause }

// newStatusError 构造携带状态码的错误；msg 是返回给客户端的文案。
func newStatusError(status int, format string, args ...any) error {
	return &statusError{status: status, msg: fmt.Sprintf(format, args...)}
}

// newBadRequest 构造 400 参数错误，msg 原样返回客户端。
func newBadRequest(format string, args ...any) error {
	return newStatusError(http.StatusBadRequest, format, args...)
}

// newInternalError 构造 500：msg 是返回给客户端的固定文案，cause 只写入日志。
func newInternalError(cause error, msg string) error {
	return &statusError{status: http.StatusInternalServerError, msg: msg, cause: cause}
}

// writeError 是所有 JSON 错误响应的唯一出口：{ok:false, error:msg}。
func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, r, status, errorBody{OK: false, Error: msg})
}

// writeInternalError 统一处理 500：底层错误原文只进日志，客户端只看到固定
// 中文文案，避免把 SQL、文件路径或索引库细节回传给浏览器。
func writeInternalError(w http.ResponseWriter, r *http.Request, scope string, err error, msg string) {
	logWebError(scope, err)
	writeError(w, r, http.StatusInternalServerError, msg)
}

// writeStatusError 按 statusError 的状态码输出响应。4xx 保留原文，便于定位
// 版本参数问题；5xx 只返回固定文案，底层错误与 cause 仅写日志。未携带状态码
// 的错误按读取版本失败的 500 处理，与历史行为一致。
func writeStatusError(w http.ResponseWriter, r *http.Request, err error) {
	var statusErr *statusError
	if errors.As(err, &statusErr) {
		if statusErr.status < http.StatusInternalServerError {
			writeError(w, r, statusErr.status, statusErr.msg)
			return
		}
		cause := statusErr.cause
		if cause == nil {
			cause = statusErr
		}
		writeInternalError(w, r, statusErr.msg, cause, statusErr.msg)
		return
	}
	writeInternalError(w, r, "读取版本失败", err, "读取版本失败")
}

// writeStoreError 把存储错误映射为 404/500：ErrNotFound 用调用方给的文案，
// 其余错误只写日志，不把底层 SQL 暴露给客户端。
func writeStoreError(w http.ResponseWriter, r *http.Request, err error, notFoundMsg string) {
	if errors.Is(err, config.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, notFoundMsg)
		return
	}
	writeInternalError(w, r, "读取任务失败", err, "读取任务失败")
}

// writeValidationError 输出任务字段校验失败：400 + field/step，供前端向导
// 定位到具体字段。响应结构与历史一致。
func writeValidationError(w http.ResponseWriter, r *http.Request, e *validationError) {
	writeJSON(w, r, http.StatusBadRequest, validationErrorBody{
		OK:    false,
		Error: e.Msg,
		Field: e.Field,
		Step:  e.Step,
	})
}

// writeSettingFieldError 输出设置项校验失败：400 + field。响应结构与历史一致。
func writeSettingFieldError(w http.ResponseWriter, r *http.Request, field, msg string) {
	writeJSON(w, r, http.StatusBadRequest, settingFieldErrorBody{OK: false, Error: msg, Field: field})
}

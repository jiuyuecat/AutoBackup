// Package util 收敛与业务无关的小工具：耗时格式化、内部错误标记等。
package util

import (
	"errors"
	"fmt"
)

// InternalError 标记“只应写日志、不能回显给客户端”的服务端内部故障。
//
// Web 层用 errors.As 识别该类型并返回固定文案；错误原文只进日志。它解决了
// 过去靠中文文案子串猜测 400/500 的脆弱分类：只要错误在产生处打上标记，
// 文案怎么改都不影响状态码。
type InternalError struct {
	Err error
}

func (e *InternalError) Error() string { return e.Err.Error() }

func (e *InternalError) Unwrap() error { return e.Err }

// MarkInternal 把 err 标记为内部错误；err 为 nil 时返回 nil，重复标记保持
// 幂等，避免错误链里出现多层包装。
func MarkInternal(err error) error {
	if err == nil {
		return nil
	}
	if IsInternal(err) {
		return err
	}
	return &InternalError{Err: err}
}

// IsInternal 判断错误链中是否有内部错误标记。
func IsInternal(err error) bool {
	var target *InternalError
	return errors.As(err, &target)
}

// InternalFormat 构造并标记内部错误：format/args 与 fmt.Errorf 一致。
func InternalFormat(format string, args ...any) error {
	return &InternalError{Err: fmt.Errorf(format, args...)}
}

//go:build !linux && !windows

package fsutil

import (
	"errors"
	"fmt"
)

// FileID 在当前平台没有实现；调用方应回退到路径解析策略。
func FileID(path string) (FileKey, error) {
	return FileKey{}, fmt.Errorf("当前平台不支持文件 ID: %s: %w", path, errors.ErrUnsupported)
}

//go:build !windows && !linux

package fsutil

import "errors"

func readSystemCounters() (SystemCounters, error) {
	return SystemCounters{}, errors.New("当前平台不支持系统资源采样")
}

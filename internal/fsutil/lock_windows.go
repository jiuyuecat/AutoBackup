//go:build windows

package fsutil

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

// fileLock 是基于 LockFileEx 的非阻塞独占锁。
type fileLock struct {
	mu     sync.Mutex
	f      *os.File
	ol     windows.Overlapped
	locked bool
	closed bool
}

// NewLock 创建/打开锁文件，但不自动加锁。
func NewLock(path string) (Lock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	return &fileLock{f: f}, nil
}

// Lock 获取独占锁；已被占用时返回 ErrLocked。
func (l *fileLock) Lock() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return fmt.Errorf("获取文件锁失败: 锁文件已关闭")
	}
	if l.locked {
		return nil
	}

	l.ol = windows.Overlapped{}
	err := windows.LockFileEx(windows.Handle(l.f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &l.ol)
	if err != nil {
		var errno windows.Errno
		if errors.As(err, &errno) &&
			(errno == windows.ERROR_LOCK_VIOLATION || errno == windows.ERROR_SHARING_VIOLATION) {
			return ErrLocked
		}
		return fmt.Errorf("获取文件锁失败: %w", err)
	}
	l.locked = true
	return nil
}

// Unlock 释放锁；未加锁时直接返回 nil。
func (l *fileLock) Unlock() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed || !l.locked {
		return nil
	}
	if err := windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, &l.ol); err != nil {
		return fmt.Errorf("释放文件锁失败: %w", err)
	}
	l.locked = false
	return nil
}

// Close 释放并关闭锁文件；可重复调用。
func (l *fileLock) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil
	}
	var firstErr error
	if l.locked {
		if err := windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, &l.ol); err != nil {
			firstErr = fmt.Errorf("释放文件锁失败: %w", err)
		}
		l.locked = false
	}
	if err := l.f.Close(); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("关闭锁文件失败: %w", err)
	}
	l.closed = true
	return firstErr
}

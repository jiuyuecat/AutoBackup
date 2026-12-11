//go:build windows

package fsutil

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// TestIsFileBusyWindows 验证共享冲突/锁冲突被识别为“占用”，其余错误保持致命。
func TestIsFileBusyWindows(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"sharing violation", &os.PathError{Op: "read", Path: `C:\data\session.lock`, Err: windows.ERROR_SHARING_VIOLATION}, true},
		{"lock violation", &os.PathError{Op: "read", Path: `C:\data\session.lock`, Err: windows.ERROR_LOCK_VIOLATION}, true},
		{"wrapped sharing violation", fmt.Errorf("读取失败: %w", windows.ERROR_SHARING_VIOLATION), true},
		{"access denied", &os.PathError{Op: "read", Path: `C:\data\x`, Err: windows.ERROR_ACCESS_DENIED}, false},
		{"not found", &os.PathError{Op: "open", Path: `C:\data\x`, Err: windows.ERROR_FILE_NOT_FOUND}, false},
		{"plain error", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsFileBusy(tc.err); got != tc.want {
				t.Fatalf("IsFileBusy(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestSkipCauseWindows(t *testing.T) {
	if got := SkipCause(&os.PathError{Op: "read", Path: "x", Err: windows.ERROR_SHARING_VIOLATION}); got != SkipCauseBusy {
		t.Fatalf("SkipCause(sharing) = %q, want %q", got, SkipCauseBusy)
	}
	if got := SkipCause(&os.PathError{Op: "open", Path: "x", Err: windows.ERROR_ACCESS_DENIED}); got != SkipCausePermission {
		t.Fatalf("SkipCause(denied) = %q, want %q", got, SkipCausePermission)
	}
	if got := SkipCause(&os.PathError{Op: "open", Path: "x", Err: windows.ERROR_FILE_NOT_FOUND}); got != SkipCauseNotFound {
		t.Fatalf("SkipCause(notfound) = %q, want %q", got, SkipCauseNotFound)
	}
}

package fsutil

import (
	"errors"
	"os"
	"testing"
)

// TestSkipCauseText 验证按英文错误文本映射中文短因（非 Windows 平台/SSE 文本）。
func TestSkipCauseText(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{`read C:\mc\session.lock: The process cannot access the file because another process has locked a portion of the file`, SkipCauseBusy},
		{"open x: Access is denied", SkipCausePermission},
		{"open x: The system cannot find the file specified", SkipCauseNotFound},
		{"open x: permission denied", SkipCausePermission},
		{"read x: input/output error", SkipCauseReadFail},
		{"文件名不是合法的 UTF-8", SkipCauseReadFail},
	}
	for _, tc := range cases {
		if got := SkipCauseText(tc.text); got != tc.want {
			t.Errorf("SkipCauseText(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestSkipCauseErrors(t *testing.T) {
	if got := SkipCause(nil); got != SkipCauseReadFail {
		t.Errorf("SkipCause(nil) = %q", got)
	}
	if got := SkipCause(os.ErrPermission); got != SkipCausePermission {
		t.Errorf("SkipCause(ErrPermission) = %q", got)
	}
	if got := SkipCause(os.ErrNotExist); got != SkipCauseNotFound {
		t.Errorf("SkipCause(ErrNotExist) = %q", got)
	}
	if got := SkipCause(errors.New("read x: unexpected")); got != SkipCauseReadFail {
		t.Errorf("SkipCause(other) = %q", got)
	}
	if !IsLikelyIOError("open x: permission denied") || IsLikelyIOError("文件名不是合法的 UTF-8") {
		t.Errorf("IsLikelyIOError 分类错误")
	}
}

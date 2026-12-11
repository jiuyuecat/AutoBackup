package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckSourceTargetOverlap(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	for _, dir := range []string{source, filepath.Join(source, "nested")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name   string
		source string
		target string
		want   error
	}{
		{name: "独立目录", source: source, target: target},
		{name: "相同目录", source: source, target: source, want: ErrSameSourceTarget},
		{name: "目标在源内（尚不存在）", source: source, target: filepath.Join(source, "backup"), want: ErrTargetInsideSource},
		{name: "源在目标内", source: filepath.Join(source, "nested"), target: source, want: ErrSourceInsideTarget},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckSourceTargetOverlap(tc.source, tc.target)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("期望无重叠，得到 %v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("错误 = %v，期望包含 %v", err, tc.want)
			}
		})
	}
}

func TestCheckSourceTargetOverlapSymlink(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	real := filepath.Join(root, "real")
	link := filepath.Join(root, "link")
	for _, dir := range []string{source, real} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("当前环境无法创建符号链接: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(real, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckSourceTargetOverlap(source, filepath.Join(link, "nested")); err != nil {
		t.Fatalf("无重叠目录误判: %v", err)
	}
	if err := CheckSourceTargetOverlap(filepath.Join(link, "nested"), real); !errors.Is(err, ErrSourceInsideTarget) {
		t.Fatalf("链接解析后的嵌套源未被拦截: %v", err)
	}
}

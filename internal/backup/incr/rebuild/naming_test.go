package rebuild

import (
	"regexp"
	"testing"

	"autobackup/internal/backup/incr/core"
)

func TestDListSequence(t *testing.T) {
	re := regexp.MustCompile(`^task_(\d{8})_(\d{6})(?:_(\d+))?\.dlist\.zip$`)

	cases := []struct {
		name    string
		want    int
		wantErr bool
	}{
		{"task_20261208_030405.dlist.zip", 1, false},
		{"task_20261208_030405_2.dlist.zip", 2, false},
		{"task_20261208_030405_10.dlist.zip", 10, false},
		{"task_20261208_030405_0.dlist.zip", 0, true},
		{"task_20261208_030405_.dlist.zip", 0, true},
		{"task_2026128_030405.dlist.zip", 0, true},
		{"other_20261208_030405.dlist.zip", 0, true},
	}
	for _, tc := range cases {
		got, err := dlistSequence(re, tc.name)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("%s 应返回错误", tc.name)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("%s 序号 = %d, err = %v，期望 %d", tc.name, got, err, tc.want)
		}
	}
}

func TestValidBlockHash(t *testing.T) {
	valid := core.HashBase64([]byte("abc"))
	if !validBlockHash(valid) {
		t.Fatalf("合法哈希 %q 被拒绝", valid)
	}
	for _, bad := range []string{"", "abc", valid + "=", "!!!!"} {
		if validBlockHash(bad) {
			t.Fatalf("非法哈希 %q 被接受", bad)
		}
	}
}

func TestFormatSizes(t *testing.T) {
	if got := formatSizes([]int64{1, 4096}); got != "1, 4096" {
		t.Fatalf("formatSizes = %q", got)
	}
	if got := formatSizes(nil); got != "" {
		t.Fatalf("formatSizes(nil) = %q", got)
	}
}

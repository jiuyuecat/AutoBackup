package rebuild

import (
	"testing"

	"autobackup/internal/backup/incr/core"
	"autobackup/internal/backup/incr/volume"
)

func TestDListSequence(t *testing.T) {
	cases := []struct {
		name string
		want int
		ok   bool
	}{
		{"task_20261208_030405.dlist.zip", 1, true},
		{"task_20261208_030405_2.dlist.zip", 2, true},
		{"task_20261208_030405_10.dlist.zip", 10, true},
		{"task_20261208_030405_0.dlist.zip", 0, false},
		{"task_20261208_030405_.dlist.zip", 0, false},
		{"task_2026128_030405.dlist.zip", 0, false},
		{"other_20261208_030405.dlist.zip", 0, false},
	}
	for _, tc := range cases {
		got, ok := volume.ParseDListSequence("task", tc.name)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("%s 序号 = %d, ok = %v，期望 %d, %v", tc.name, got, ok, tc.want, tc.ok)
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

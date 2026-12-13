//go:build windows

package fsutil

import "testing"

func TestAssetGZNameWindows(t *testing.T) {
	got := AssetGZName("v1.2.8-002")
	if want := "autobackup_win_x64.exe.gz"; got != want {
		t.Fatalf("AssetGZName = %q, want %q", got, want)
	}
	// version 不参与命名：不同版本应得到相同产物名。
	if other := AssetGZName("v9.9.9"); other != got {
		t.Fatalf("AssetGZName 应忽略 version，得到 %q 与 %q", other, got)
	}
}

//go:build !windows

package fsutil

import "testing"

func TestHasDriveLetterUnixAllowsColonFileName(t *testing.T) {
	for _, path := range []string{"C:foo", "c:\\dir", "Z:", "/tmp/C:foo", "foo:bar"} {
		if HasDriveLetter(path) {
			t.Errorf("HasDriveLetter(%q) = true, Linux 应视为普通文件名", path)
		}
	}
}

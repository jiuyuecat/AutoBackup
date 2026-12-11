//go:build windows

package fsutil

import "testing"

func TestHasDriveLetterWindows(t *testing.T) {
	tests := map[string]bool{
		"C:foo":           true,
		`c:\dir\file.txt`: true,
		"Z:":              true,
		"1:foo":           false,
		":foo":            false,
		"foo:bar":         false,
		`\\server\share`:  false,
		"":                false,
	}
	for path, want := range tests {
		if got := HasDriveLetter(path); got != want {
			t.Errorf("HasDriveLetter(%q) = %v, want %v", path, got, want)
		}
	}
}

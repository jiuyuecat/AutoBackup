//go:build !windows

package fsutil

import "testing"

func TestNormalizeArchiveNameUnixKeepsBackslash(t *testing.T) {
	tests := map[string]string{
		"a\\b":      "a\\b",
		"a\\\\b":    "a\\\\b",
		"a\\":       "a\\",
		"a/b":       "a/b",
		"plain.txt": "plain.txt",
	}
	for in, want := range tests {
		if got := NormalizeArchiveName(in); got != want {
			t.Errorf("NormalizeArchiveName(%q) = %q, want %q", in, got, want)
		}
	}
}

package main

import (
	"strings"
	"testing"
)

func TestNormalizeListen(t *testing.T) {
	valid := []struct {
		input string
		want  string
	}{
		{"127.0.0.1:8234", "127.0.0.1:8234"},
		{":8234", "0.0.0.0:8234"},
		{"[::1]:9000", "[::1]:9000"},
	}
	for _, tc := range valid {
		got, err := normalizeListen(tc.input)
		if err != nil {
			t.Errorf("normalizeListen(%q) 返回错误: %v", tc.input, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeListen(%q) = %q，期望 %q", tc.input, got, tc.want)
		}
	}

	invalid := []string{"127.0.0.1", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:abc", "127.0.0.1:-1"}
	for _, input := range invalid {
		_, err := normalizeListen(input)
		if err == nil {
			t.Errorf("normalizeListen(%q) 期望报错", input)
			continue
		}
		if strings.Contains(input, ":") && strings.Contains(err.Error(), "端口") == false &&
			!strings.HasSuffix(input, ":") {
			t.Errorf("normalizeListen(%q) 错误 %q 未说明端口问题", input, err.Error())
		}
	}
}

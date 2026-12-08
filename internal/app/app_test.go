package app

import (
	"testing"
	"time"
)

func TestListenAddress(t *testing.T) {
	tests := []struct {
		name     string
		override string
		settings map[string]string
		want     string
		wantErr  bool
	}{
		{
			name:     "命令行覆盖优先",
			override: "0.0.0.0:9000",
			settings: map[string]string{"web.host": "127.0.0.1", "web.port": "8765"},
			want:     "0.0.0.0:9000",
		},
		{
			name:     "使用设置",
			settings: map[string]string{"web.host": "192.168.1.2", "web.port": "9001"},
			want:     "192.168.1.2:9001",
		},
		{
			name:     "空设置使用默认值",
			settings: map[string]string{},
			want:     "127.0.0.1:8765",
		},
		{
			name:     "端口非法",
			settings: map[string]string{"web.port": "abc"},
			wantErr:  true,
		},
		{
			name:     "端口越界",
			settings: map[string]string{"web.port": "70000"},
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := listenAddress(tt.override, tt.settings)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("listenAddress() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("listenAddress() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("listenAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDisplayAddr(t *testing.T) {
	tests := map[string]string{
		"0.0.0.0:8765": "127.0.0.1:8765",
		":8765":        "127.0.0.1:8765",
		"127.0.0.1:1":  "127.0.0.1:1",
		"[::]:8765":    "[::1]:8765",
	}
	for in, want := range tests {
		if got := displayAddr(in); got != want {
			t.Errorf("displayAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeMode(t *testing.T) {
	tests := map[string]string{
		"":          "serial",
		"serial":    "serial",
		"HYBRID":    "hybrid",
		" parallel": "parallel",
		"unknown":   "serial",
	}
	for in, want := range tests {
		if got := normalizeMode(in); got != want {
			t.Errorf("normalizeMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatElapsed(t *testing.T) {
	tests := []struct {
		ms   int64
		want string
	}{
		{1500, "1.5s"},
		{90000, "1.5m"},
		{0, "0.0s"},
	}
	for _, tt := range tests {
		if got := formatElapsed(tt.ms); got != tt.want {
			t.Errorf("formatElapsed(%d) = %q, want %q", tt.ms, got, tt.want)
		}
	}
}

func TestFormatLocalTime(t *testing.T) {
	local := time.Date(2026, 12, 8, 3, 5, 0, 0, time.Local)
	value := local.UTC().Format(time.RFC3339)
	if got, want := formatLocalTime(value), "2026.12.8 3:05"; got != want {
		t.Errorf("formatLocalTime(%q) = %q, want %q", value, got, want)
	}
	if got := formatLocalTime(""); got != "" {
		t.Errorf("formatLocalTime(空) = %q, want 空", got)
	}
	if got, want := formatLocalTime("bad"), "bad"; got != want {
		t.Errorf("formatLocalTime(非法) = %q, want %q", got, want)
	}
}

package app

import (
	"net"
	"testing"
)

func TestChooseLANIPv4(t *testing.T) {
	tests := []struct {
		name       string
		candidates []lanCandidate
		want       string
	}{
		{
			name: "优先真实网卡而不是 WSL",
			candidates: []lanCandidate{
				{ip: net.ParseIP("172.31.192.1"), iface: "vEthernet (WSL (Hyper-V firewall))"},
				{ip: net.ParseIP("10.0.35.101"), iface: "WLAN"},
			},
			want: "10.0.35.101",
		},
		{
			name: "优先 192.168 网段",
			candidates: []lanCandidate{
				{ip: net.ParseIP("10.0.0.5"), iface: "eth0"},
				{ip: net.ParseIP("192.168.2.53"), iface: "WLAN"},
			},
			want: "192.168.2.53",
		},
		{
			name: "跳过回环与链路本地地址",
			candidates: []lanCandidate{
				{ip: net.ParseIP("127.0.0.1"), iface: "Loopback"},
				{ip: net.ParseIP("169.254.10.20"), iface: "本地连接"},
				{ip: net.ParseIP("192.168.2.53"), iface: "WLAN"},
			},
			want: "192.168.2.53",
		},
		{
			name: "同网段时虚拟网卡降权",
			candidates: []lanCandidate{
				{ip: net.ParseIP("172.20.0.1"), iface: "vEthernet (Default Switch)"},
				{ip: net.ParseIP("172.20.5.20"), iface: "Ethernet"},
			},
			want: "172.20.5.20",
		},
		{
			name:       "没有可用地址",
			candidates: []lanCandidate{{ip: net.ParseIP("127.0.0.1"), iface: "Loopback"}},
			want:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseLANIPv4(tt.candidates); got != tt.want {
				t.Fatalf("chooseLANIPv4() = %q，期望 %q", got, tt.want)
			}
		})
	}
}

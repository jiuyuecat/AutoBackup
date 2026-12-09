package app

import (
	"net"
	"strings"
	"time"
)

// lanProbeTimeout 限制默认路由探测时间；UDP Dial 只做路由查找，不发送数据包。
const lanProbeTimeout = time.Second

type lanCandidate struct {
	ip    net.IP
	iface string
}

// localIPv4 返回最适合在局域网访问提示中展示的本机 IPv4。
// 优先使用默认路由对应的地址，避免在 Windows 上误选 WSL/Hyper-V 虚拟网卡。
func localIPv4() string {
	if ip := routeIPv4(); ip != "" {
		return ip
	}
	return chooseLANIPv4(interfaceCandidates())
}

func routeIPv4() string {
	conn, err := net.DialTimeout("udp4", "8.8.8.8:80", lanProbeTimeout)
	if err != nil {
		return ""
	}
	defer func() { _ = conn.Close() }()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	return usableIPv4(addr.IP)
}

func interfaceCandidates() []lanCandidate {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var candidates []lanCandidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip := usableIPv4(ipNet.IP); ip != "" {
				candidates = append(candidates, lanCandidate{ip: ipNet.IP.To4(), iface: iface.Name})
			}
		}
	}
	return candidates
}

func usableIPv4(ip net.IP) string {
	v4 := ip.To4()
	if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() ||
		v4.IsLinkLocalUnicast() || !v4.IsGlobalUnicast() {
		return ""
	}
	return v4.String()
}

// chooseLANIPv4 按“家庭/办公网段优先、虚拟网卡降权”选择展示地址。
func chooseLANIPv4(candidates []lanCandidate) string {
	best := ""
	bestScore := 0
	for _, candidate := range candidates {
		score, ok := lanScore(candidate.ip, candidate.iface)
		if !ok {
			continue
		}
		if best == "" || score < bestScore {
			best = candidate.ip.String()
			bestScore = score
		}
	}
	return best
}

func lanScore(ip net.IP, iface string) (int, bool) {
	v4 := ip.To4()
	if v4 == nil || v4.IsLoopback() || v4.IsUnspecified() ||
		v4.IsLinkLocalUnicast() || !v4.IsGlobalUnicast() {
		return 0, false
	}

	score := 3
	switch {
	case v4[0] == 192 && v4[1] == 168:
		score = 0
	case v4[0] == 10:
		score = 1
	case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31:
		score = 2
	}

	name := strings.ToLower(iface)
	for _, virtual := range []string{
		"wsl", "hyper-v", "vethernet", "default switch",
		"docker", "veth", "br-", "virbr", "vmnet", "tun", "tap",
	} {
		if strings.Contains(name, virtual) {
			score += 10
			break
		}
	}
	return score, true
}

package util

import (
	"net"
	"strings"
	"testing"
)

// TestIsLocalIPv6 验证 IsLocalIP 的本机 IPv6 判断：此前 GetAllIPs 只收集
// IPv4，IPv6 直连访问时本机地址会被误判为外部对端。
func TestIsLocalIPv6(t *testing.T) {
	// 固定行为
	fixed := []struct {
		ip   string
		want bool
	}{
		{"::1", true},
		{"::", true},               // unspecified
		{"192.0.2.1", false},       // TEST-NET，非本机
		{"fe80::dead:beef", false}, // 假链路本地地址，本机没有
	}
	for _, tc := range fixed {
		if got := IsLocalIP(tc.ip); got != tc.want {
			t.Errorf("IsLocalIP(%q) = %v, want %v", tc.ip, got, tc.want)
		}
	}

	// 本机真实 IPv6 地址（链路本地/全局任一）必须判为本机：
	// 先触发缓存刷新（IsLocalIP 内部走 GetAllIPs → refreshNetCacheLocked），
	// 再从系统接口枚举一个真实 v6 地址断言
	IsLocalIP("::1") // 触发缓存
	var found []string
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("枚举接口失败: %v", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipn, ok := addr.(*net.IPNet); ok {
				s := ipn.IP.String()
				if len(s) > 0 && !ipn.IP.IsLoopback() && isV6String(s) {
					found = append(found, s)
				}
			}
		}
	}
	if len(found) == 0 {
		t.Skip("本机无 IPv6 地址，跳过真实地址断言")
	}
	for _, s := range found {
		if !IsLocalIP(s) {
			t.Errorf("本机 IPv6 地址 %s 被误判为外部", s)
		}
		// 带 zone 的形式（zone 名任意）也应判为本机：zone 归一化后比较
		if !IsLocalIP(s + "%fakezone") {
			t.Errorf("带 zone 的本机 IPv6 %s%%fakezone 被误判为外部", s)
		}
	}
}

func isV6String(s string) bool {
	for _, c := range s {
		if c == ':' {
			return true
		}
	}
	return false
}

// TestIsLocalIPPrefixAndCaseNormalization 回归两类误判：非 IP 字符串因
// "127." 前缀捷径被判本机；大写 IPv6 因与小写规范形式直接比较而不匹配。
func TestIsLocalIPPrefixAndCaseNormalization(t *testing.T) {
	fixed := []struct {
		ip   string
		want bool
	}{
		{"127.evil.com", false}, // 非 IP，不能因 127. 前缀判为本机
		{"127.999.0.1", false},  // 非法 IPv4
		{"127.0.0.1", true},     // 合法 IPv4 回环
		{"192.0.2.1", false},    // 合法 IPv4，非本机
		{"2001:db8::1", false},  // 合法 IPv6，非本机
		{"::1", true},           // 合法 IPv6 回环
	}
	for _, tc := range fixed {
		if got := IsLocalIP(tc.ip); got != tc.want {
			t.Errorf("IsLocalIP(%q) = %v, want %v", tc.ip, got, tc.want)
		}
	}

	// 大写 IPv6 必须与对应小写的判定一致：本机恰有 fe80::1 时两者皆 true，
	// 没有时两者皆 false；比较的是归一化后的一致性而非写死某台机器的网卡。
	if upper, lower := IsLocalIP("FE80::1"), IsLocalIP("fe80::1"); upper != lower {
		t.Errorf("IsLocalIP(%q) = %v, IsLocalIP(%q) = %v, want 一致", "FE80::1", upper, "fe80::1", lower)
	}

	// 本机真实 IPv6 的大写形式必须判为本机（归一化到规范小写后比较）。
	IsLocalIP("::1") // 触发缓存
	var found []string
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				if ipn, ok := addr.(*net.IPNet); ok {
					s := ipn.IP.String()
					if !ipn.IP.IsLoopback() && isV6String(s) {
						found = append(found, s)
					}
				}
			}
		}
	}
	if len(found) == 0 {
		t.Log("本机无非回环 IPv6，跳过大写形式断言")
	}
	for _, s := range found {
		if !IsLocalIP(strings.ToUpper(s)) {
			t.Errorf("大写形式本机 IPv6 %s 被误判为外部", strings.ToUpper(s))
		}
	}

	// 本机真实 IPv4 必须判为本机（合法 IPv4 例）。
	if ips := GetAllIPs(); len(ips) == 0 {
		t.Log("本机无 IPv4 地址，跳过真实地址断言")
	} else {
		for _, info := range ips {
			if !IsLocalIP(info.IP) {
				t.Errorf("本机 IPv4 地址 %s 被误判为外部", info.IP)
			}
		}
	}
}

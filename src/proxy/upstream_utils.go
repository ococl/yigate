package proxy

import (
	"net"
	"strings"
	"time"
)

// DialTarget 直接连接到目标
func DialTarget(target string) (net.Conn, error) {
	return DialTargetTimeout(target, ProxyDialTimeout())
}

// DialTargetTimeout 直连目标地址。
// 目标主机先转成 ASCII（punycode），Unicode 域名直接交给 net.Dial 会解析失败。
func DialTargetTimeout(target string, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("tcp", normalizeTargetAddr(target), timeout)
}

func namesToSet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" {
			set[name] = struct{}{}
		}
	}
	return set
}

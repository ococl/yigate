package proxy

import (
	"net"
	"strings"

	"golang.org/x/net/idna"
)

// idnaProfile 用于把域名统一到可比较的 ASCII 形式（A-label/punycode）。
//
// 规则匹配、缓存键、目标拨号三方必须用同一形式，否则用户在规则里写
// "例子.中国"、客户端请求 "xn--fsqu00a.xn--fiqs8s" 时永远匹配不上。
// 转换规则：
//   - MapForLookup 做大小写折叠与兼容字符映射（全角转半角等）；
//   - Transitional(false) 保留 ß→ss 这类非过渡映射，与浏览器一致；
//   - StrictDomainName(false) 允许下划线与数字开头的标签（真实世界存在）。
//
// 转换失败（非法标签、超长）时保留原始小写值，避免因规范化把本可工作的
// 规则值直接丢掉。
var idnaProfile = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.StrictDomainName(false),
)

// toASCIIHost 把可能含 Unicode 的域名转成小写 punycode 形式。
// 已经是 ASCII 的输入只做小写化，保证与历史行为一致。
func toASCIIHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if !hasNonASCII(host) {
		return strings.ToLower(host)
	}
	ascii, err := idnaProfile.ToASCII(host)
	if err != nil || ascii == "" {
		return strings.ToLower(host)
	}
	return strings.ToLower(ascii)
}

// toUnicodeHost 把 punycode 形式的域名还原成 Unicode 形式，用于日志与展示。
// 不是 punycode 或转换失败时原样返回。
func toUnicodeHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" || !strings.Contains(host, "xn--") {
		return host
	}
	unicode, err := idnaProfile.ToUnicode(host)
	if err != nil || unicode == "" {
		return host
	}
	return unicode
}

// hasNonASCII 报告字符串里是否含有非 ASCII 字节。
func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

// normalizeDomainHost 把任意形式的主机名（可带端口、可带括号、可为 Unicode）
// 归一到小写 punycode 形式。字面 IP 只做小写化，不做 IDN 转换。
func normalizeDomainHost(host string) string {
	host = strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return ""
	}
	host = strings.TrimSuffix(host, ".")
	if ip := net.ParseIP(host); ip != nil {
		return strings.ToLower(host)
	}
	return strings.TrimSuffix(toASCIIHost(host), ".")
}

// normalizeTargetAddr 把 host:port 目标中的主机名转成 ASCII（punycode）形式。
//
// 拨号与协议编码（HTTP CONNECT 的请求行、SOCKS5 的域名 ATYP）都要求 ASCII：
// 直接传 Unicode 会得到 "no such host"。无法解析为 host:port 时原样返回，
// 由调用方按原有逻辑报错。
func normalizeTargetAddr(target string) string {
	target = strings.TrimSpace(target)
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return target
	}
	if host == "" {
		return target
	}
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return target
	}
	ascii := strings.TrimSuffix(toASCIIHost(host), ".")
	if ascii == "" {
		return target
	}
	return net.JoinHostPort(ascii, port)
}

// targetForLog 把 host:port 目标里的 punycode 还原成 Unicode 以便日志辨认。
// 仅用于输出，不参与匹配或拨号：内部比较必须始终使用 ASCII 形式。
func targetForLog(target string) string {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return toUnicodeHost(target)
	}
	return net.JoinHostPort(toUnicodeHost(host), port)
}

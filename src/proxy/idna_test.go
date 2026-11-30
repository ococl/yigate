package proxy

import (
	"net"
	"testing"
)

func TestNormalizeHostIDN(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"例子.中国", "xn--fsqu00a.xn--fiqs8s"},
		{"XN--FSQU00A.XN--FIQS8S", "xn--fsqu00a.xn--fiqs8s"},
		{"例子.中国.", "xn--fsqu00a.xn--fiqs8s"},
		{"Bücher.de", "xn--bcher-kva.de"},
		{"ＡＢＣ.example.com", "abc.example.com"},
		{"Example.COM.", "example.com"},
		{"127.0.0.1", "127.0.0.1"},
		{"[::1]", "::1"},
	}
	for _, tc := range cases {
		if got := normalizeHost(tc.in); got != tc.want {
			t.Errorf("normalizeHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeDomainRuleValueIDN(t *testing.T) {
	// 规则值无论写成 Unicode 还是 punycode，都应归一到同一形式。
	if got := normalizeDomainRuleValue("*.例子.中国"); got != "xn--fsqu00a.xn--fiqs8s" {
		t.Fatalf("unicode rule = %q", got)
	}
	if got := normalizeDomainRuleValue("+.xn--fsqu00a.xn--fiqs8s"); got != "xn--fsqu00a.xn--fiqs8s" {
		t.Fatalf("punycode rule = %q", got)
	}
	if got := normalizeDomainRuleValue("例子.中国."); got != "xn--fsqu00a.xn--fiqs8s" {
		t.Fatalf("trailing dot rule = %q", got)
	}
}

// 规则里写 Unicode 域名、请求里用 punycode（或反向）都必须命中同一条规则。
func TestRouterDecideIDNBothDirections(t *testing.T) {
	router, err := NewRouter(RoutingConfig{
		Final: ActionDirect,
		Rules: []RouteRule{
			{Type: "domain", Values: []string{"例子.中国"}, Action: ActionProxy, Upstreams: []string{"up1"}},
		},
	}, DNSConfig{})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	for _, target := range []string{
		"例子.中国:443",
		"xn--fsqu00a.xn--fiqs8s:443",
		"XN--FSQU00A.XN--FIQS8S:443",
	} {
		if got := router.Decide(target).Action; got != ActionProxy {
			t.Errorf("Decide(%q) = %q, want proxy", target, got)
		}
	}
	if got := router.Decide("example.com:443").Action; got != ActionDirect {
		t.Errorf("non-matching host = %q, want direct", got)
	}
}

// 策略里的 deny_domains 同样要能匹配 punycode 形式的目标。
func TestDestinationPolicyIDN(t *testing.T) {
	policy, err := NewDestinationPolicy(DestinationPolicyConfig{
		DenyDomains: []string{"例子.中国"},
	})
	if err != nil {
		t.Fatalf("NewDestinationPolicy: %v", err)
	}
	if err := policy.Check("xn--fsqu00a.xn--fiqs8s", 443, net.ParseIP("1.2.3.4")); err == nil {
		t.Fatal("punycode target should be denied")
	}
	if err := policy.Check("例子.中国", 443, net.ParseIP("1.2.3.4")); err == nil {
		t.Fatal("unicode target should be denied")
	}
}

// 目标是 Unicode 域名时，拨号与协议编码必须使用 punycode 形式。
func TestNormalizeTargetAddr(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"例子.中国:443", "xn--fsqu00a.xn--fiqs8s:443"},
		{"例子.中国.:80", "xn--fsqu00a.xn--fiqs8s:80"},
		{"example.com:8080", "example.com:8080"},
		{"127.0.0.1:80", "127.0.0.1:80"},
		{"[::1]:80", "[::1]:80"},
		{"bad-target", "bad-target"},
		{":443", ":443"},
	}
	for _, tc := range cases {
		if got := normalizeTargetAddr(tc.in); got != tc.want {
			t.Errorf("normalizeTargetAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// SOCKS5 域名 ATYP 只能是 ASCII，Unicode 必须转成 punycode 后编码。
func TestSocks5AddressBytesIDN(t *testing.T) {
	addr, err := socks5AddressBytes("例子.中国")
	if err != nil {
		t.Fatalf("socks5AddressBytes: %v", err)
	}
	if addr[0] != 0x03 {
		t.Fatalf("atyp = %#x, want domain", addr[0])
	}
	want := "xn--fsqu00a.xn--fiqs8s"
	if got := string(addr[2:]); got != want {
		t.Fatalf("encoded host = %q, want %q", got, want)
	}
}

// geosite 数据里的 Unicode 条目与请求的 punycode 应相互匹配。
func TestDomainSetIDNMatch(t *testing.T) {
	set := newDomainSet()
	set.add(2, "例子.中国") // Domain 类型：后缀匹配
	for _, host := range []string{"xn--fsqu00a.xn--fiqs8s", "例子.中国", "www.xn--fsqu00a.xn--fiqs8s"} {
		if !set.Match(host) {
			t.Errorf("DomainSet.Match(%q) = false, want true", host)
		}
	}
	if set.Match("example.com") {
		t.Error("unrelated host should not match")
	}
}

// 展示用主机名应还原成 Unicode，便于日志识别。
func TestToUnicodeHost(t *testing.T) {
	if got := toUnicodeHost("xn--fsqu00a.xn--fiqs8s"); got != "例子.中国" {
		t.Errorf("toUnicodeHost = %q, want 例子.中国", got)
	}
	if got := toUnicodeHost("example.com"); got != "example.com" {
		t.Errorf("ascii host changed: %q", got)
	}
}

// 日志里的目标地址应还原成 Unicode，但端口与字面 IP 不受影响。
func TestTargetForLog(t *testing.T) {
	if got := targetForLog("xn--fsqu00a.xn--fiqs8s:443"); got != "例子.中国:443" {
		t.Errorf("targetForLog = %q, want 例子.中国:443", got)
	}
	if got := targetForLog("example.com:80"); got != "example.com:80" {
		t.Errorf("targetForLog ascii = %q", got)
	}
	if got := targetForLog("127.0.0.1:8080"); got != "127.0.0.1:8080" {
		t.Errorf("targetForLog ip = %q", got)
	}
}

// DNS 解析入口必须把 Unicode/带端口的主机名归一成 punycode，
// 否则解析器收到 Unicode 会直接返回 "no such host"。
func TestNormalizeDomainHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"例子.中国", "xn--fsqu00a.xn--fiqs8s"},
		{"例子.中国:443", "xn--fsqu00a.xn--fiqs8s"},
		{"xn--fsqu00a.xn--fiqs8s.:80", "xn--fsqu00a.xn--fiqs8s"},
		{"[::1]", "::1"},
		{"127.0.0.1", "127.0.0.1"},
		{"Example.COM", "example.com"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeDomainHost(tc.in); got != tc.want {
			t.Errorf("normalizeDomainHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

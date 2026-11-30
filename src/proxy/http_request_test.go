package proxy

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 流式 direct_first 不能用 1.5s 探测超时限制整个上传与响应头：
// 回源头在慢速上传后才响应，仍应走直连成功，而不是被判超时转代理。
func TestHandleStreamedRequestDirectFirstNotBoundedByDirectTimeout(t *testing.T) {
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	var proxyUsed atomic.Bool
	go func() {
		for {
			c, err := proxyLn.Accept()
			if err != nil {
				return
			}
			proxyUsed.Store(true)
			c.Close()
		}
	}()

	origin, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	var originHits atomic.Int32
	go func() {
		for {
			c, err := origin.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				// 读完整个（较慢的）请求体后再响应，模拟慢上传 + 慢响应头。
				_, _ = io.Copy(io.Discard, req.Body)
				originHits.Add(1)
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
			}(c)
		}
	}()

	router, err := NewRouter(RoutingConfig{
		Final: ActionDirectFirst,
		Auto:  AutoConfig{Mode: "direct_first", DirectTimeout: Duration(200 * time.Millisecond)},
	}, DNSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewUpstreamManager([]UpstreamConfig{{Name: "p", URL: "http://" + proxyLn.Addr().String()}})
	if err != nil {
		t.Fatal(err)
	}

	pr, pw := io.Pipe()
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = pw.Write([]byte("chunk"))
		time.Sleep(1800 * time.Millisecond)
		_, _ = pw.Write([]byte("ed"))
		_ = pw.Close()
	}()

	req, err := http.NewRequest(http.MethodPost, "http://"+origin.Addr().String()+"/", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = origin.Addr().String()
	req.TransferEncoding = []string{"chunked"}
	req.ContentLength = -1

	client, server := net.Pipe()
	defer client.Close()
	go func() { _, _ = io.Copy(io.Discard, client) }()

	done := make(chan bool, 1)
	go func() { done <- handleStreamedRequest(server, req, mgr, router, "", "") }()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("streamed request hung")
	}
	if proxyUsed.Load() {
		t.Fatal("direct_first streamed request fell back to proxy; direct upload was cut by DirectTimeout")
	}
	if originHits.Load() == 0 {
		t.Fatal("origin never received the streamed request")
	}
}

func TestRequestViaProxy(t *testing.T) {
	proxyAddr := startMockHTTPProxy(t)
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "http", URL: "http://" + proxyAddr}})
	router, _ := NewRouter(RoutingConfig{Final: ActionProxy}, DNSConfig{})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proxied"))
	}))
	defer ts.Close()

	req := httptest.NewRequest("GET", ts.URL+"/path", nil)
	resp, err := requestViaProxy(req, mgr, router, "test-key", nil, func() {}, "")
	if err != nil {
		t.Fatalf("requestViaProxy: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "proxied" {
		t.Fatalf("body = %q", body)
	}
}

func TestRequestViaProxyNoRetry(t *testing.T) {
	proxyAddr := startMockHTTPProxy(t)
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{
		Name:        "http",
		URL:         "http://" + proxyAddr,
		HealthCheck: HealthCheckConfig{SuccessThreshold: 2},
	}})
	router, _ := NewRouter(RoutingConfig{Final: ActionProxy}, DNSConfig{})
	up := mgr.SelectForWithSourceIP(nil, "")
	if up == nil {
		t.Fatal("no upstream selected")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proxied"))
	}))
	defer ts.Close()

	req := httptest.NewRequest("GET", ts.URL+"/path", nil)
	resp, err := requestViaProxyNoRetry(req, mgr, router, nil, "")
	if err != nil {
		t.Fatalf("requestViaProxyNoRetry: %v", err)
	}
	defer resp.Body.Close()

	// 只拿到响应头时不能记账：流式请求的响应体可能中途断开且无法重试。
	mgr.mu.Lock()
	successes := up.successes
	mgr.mu.Unlock()
	if successes != 0 {
		t.Fatalf("successes = %d after headers, want 0", successes)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "proxied" {
		t.Fatalf("body = %q", body)
	}
	finishExchange(mgr, resp, nil)

	mgr.mu.Lock()
	successes = up.successes
	mgr.mu.Unlock()
	if successes != 1 {
		t.Fatalf("successes = %d after body, want 1", successes)
	}
}

func TestRequestViaProxyNoRetryMarksNodeFailure(t *testing.T) {
	badLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	badAddr := badLn.Addr().String()
	badLn.Close()

	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "bad", URL: "http://" + badAddr}})
	router, _ := NewRouter(RoutingConfig{Final: ActionProxy}, DNSConfig{})
	up := mgr.SelectForWithSourceIP(nil, "")
	if up == nil {
		t.Fatal("no upstream selected")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("unreachable"))
	}))
	defer ts.Close()

	req := httptest.NewRequest("GET", ts.URL+"/path", nil)
	if _, err := requestViaProxyNoRetry(req, mgr, router, nil, ""); err == nil {
		t.Fatal("expected forwarding failure")
	}

	mgr.mu.Lock()
	failures := up.passiveFailures
	mgr.mu.Unlock()
	if failures != 1 {
		t.Fatalf("passiveFailures = %d, want 1", failures)
	}
}

func TestRequestAutoDirectFirst(t *testing.T) {
	proxyAddr := startMockHTTPProxy(t)
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "http", URL: "http://" + proxyAddr}})
	router, _ := NewRouter(RoutingConfig{Final: ActionAuto}, DNSConfig{})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("auto"))
	}))
	defer ts.Close()

	req := httptest.NewRequest("GET", ts.URL+"/path", nil)
	resp, err := requestAuto(req, mgr, router, RouteDecision{Action: ActionAuto}, func() {}, "")
	if err != nil {
		t.Fatalf("requestAuto: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "auto" {
		t.Fatalf("body = %q", body)
	}
}

func TestRequestAutoProxyFirstDecision(t *testing.T) {
	proxyAddr := startMockHTTPProxy(t)
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "http", URL: "http://" + proxyAddr}})
	router, _ := NewRouter(RoutingConfig{Final: ActionAuto}, DNSConfig{})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("proxy-first"))
	}))
	defer ts.Close()

	req := httptest.NewRequest("GET", ts.URL+"/path", nil)
	resp, err := requestAuto(req, mgr, router, RouteDecision{Action: ActionProxyFirst, Mode: "proxy_first"}, func() {}, "")
	if err != nil {
		t.Fatalf("requestAuto proxy_first: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "proxy-first" {
		t.Fatalf("body = %q", body)
	}
}

func TestRequestViaProxyRetriesBufferedBody(t *testing.T) {
	badLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer badLn.Close()
	go func() {
		conn, err := badLn.Accept()
		if err == nil {
			conn.Close()
		}
	}()
	badProxy := badLn.Addr().String()
	goodProxy := startMockHTTPProxy(t)
	mgr, err := NewUpstreamManager([]UpstreamConfig{
		{Name: "bad", URL: "http://" + badProxy, Priority: 1},
		{Name: "good", URL: "http://" + goodProxy, Priority: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.StartHealthCheck(3600)
	defer mgr.StopHealthCheck()
	router, _ := NewRouter(RoutingConfig{Final: ActionProxy}, DNSConfig{})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "retry-body" {
			t.Fatalf("body = %q, want retry-body", body)
		}
		w.Write([]byte("retried"))
	}))
	defer ts.Close()

	bodyBytes := []byte("retry-body")
	req := httptest.NewRequest("POST", ts.URL+"/path", strings.NewReader(string(bodyBytes)))
	resetBody := func() {
		req.Body = io.NopCloser(strings.NewReader(string(bodyBytes)))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(string(bodyBytes))), nil }
		req.ContentLength = int64(len(bodyBytes))
	}
	resp, err := requestViaProxy(req, mgr, router, "test-key", nil, resetBody, "")
	if err != nil {
		t.Fatalf("requestViaProxy: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "retried" {
		t.Fatalf("response body = %q", body)
	}
}

func TestIsTargetError(t *testing.T) {
	targetErr := newDialErrorCode(ErrCategoryTarget, "request", 0x05, "target refused")
	if !IsTargetError(targetErr) {
		t.Fatal("expected target error")
	}
	upstreamErr := newDialError(ErrCategoryUpstream, "dial", errorFor("connection refused"))
	if IsTargetError(upstreamErr) {
		t.Fatal("upstream error should not be target error")
	}
	if IsTargetError(nil) {
		t.Fatal("expected nil not target error")
	}
}

// 流式请求响应体中途断开（上游侧故障）必须计入被动失败：
// 若沿用"收到响应头即成功"的旧语义，失败会被清零，节点永远摘不掉。
func TestFinishStreamedExchangeCountsUpstreamAbort(t *testing.T) {
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "up1", URL: "http://127.0.0.1:1"}})
	up := mgr.byName["up1"]

	resp := &http.Response{
		Body: &responseBody{
			ReadCloser: io.NopCloser(bytes.NewReader(nil)),
			conn:       taggedTestConn("up1"),
			err:        io.ErrUnexpectedEOF,
		},
	}
	finishExchange(mgr, resp, nil)

	mgr.mu.Lock()
	passive := up.passiveFailures
	successes := up.successes
	mgr.mu.Unlock()
	if passive != 1 {
		t.Fatalf("passiveFailures = %d, want 1", passive)
	}
	if successes != 0 {
		t.Fatalf("successes = %d, want 0", successes)
	}
}

// 读超时这类无法归因到节点的失败不应计入，避免把慢目标误判为上游故障。
func TestFinishStreamedExchangeIgnoresUnattributableError(t *testing.T) {
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "up1", URL: "http://127.0.0.1:1"}})
	up := mgr.byName["up1"]

	resp := &http.Response{
		Body: &responseBody{
			ReadCloser: io.NopCloser(bytes.NewReader(nil)),
			conn:       taggedTestConn("up1"),
			err:        os.ErrDeadlineExceeded,
		},
	}
	finishExchange(mgr, resp, nil)

	mgr.mu.Lock()
	passive := up.passiveFailures
	mgr.mu.Unlock()
	if passive != 0 {
		t.Fatalf("passiveFailures = %d, want 0", passive)
	}
}

// 响应体完整但写回客户端失败时，不记成功也不记失败。
func TestFinishStreamedExchangeSkipsOnClientWriteError(t *testing.T) {
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "up1", URL: "http://127.0.0.1:1"}})
	up := mgr.byName["up1"]

	resp := &http.Response{
		Body: &responseBody{ReadCloser: io.NopCloser(bytes.NewReader(nil)), conn: taggedTestConn("up1")},
	}
	finishExchange(mgr, resp, errors.New("client gone"))

	mgr.mu.Lock()
	successes := up.successes
	passive := up.passiveFailures
	mgr.mu.Unlock()
	if successes != 0 || passive != 0 {
		t.Fatalf("successes = %d passiveFailures = %d, want both 0", successes, passive)
	}
}

// 响应体完整且写回客户端成功时计入一次成功：累积的被动失败应被清零。
func TestFinishStreamedExchangeCountsCompleteTransfer(t *testing.T) {
	mgr, _ := NewUpstreamManager([]UpstreamConfig{{
		Name:        "up1",
		URL:         "http://127.0.0.1:1",
		HealthCheck: HealthCheckConfig{SuccessThreshold: 2},
	}})
	up := mgr.byName["up1"]
	up.passiveFailures = 3

	resp := &http.Response{
		Body: &responseBody{ReadCloser: io.NopCloser(bytes.NewReader(nil)), conn: taggedTestConn("up1")},
	}
	finishExchange(mgr, resp, nil)

	mgr.mu.Lock()
	successes := up.successes
	passive := up.passiveFailures
	mgr.mu.Unlock()
	if successes != 1 {
		t.Fatalf("successes = %d, want 1", successes)
	}
	if passive != 0 {
		t.Fatalf("passiveFailures = %d, want 0", passive)
	}
}

func errorFor(msg string) error {
	return &mockError{msg}
}

// 带缓冲路径同样不能在收到响应头时就记成功：
// 上游声明 Content-Length 却提前断开时，必须计入被动失败。
func TestHandleHTTPRequestTruncatedBodyMarksFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// 极简 HTTP 上游：回一个声明 100 字节、实际只发 5 字节就关闭的响应。
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		if _, readErr := http.ReadRequest(br); readErr != nil {
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhello"))
	}()

	mgr, _ := NewUpstreamManager([]UpstreamConfig{{Name: "up1", URL: "http://" + ln.Addr().String()}})
	router, _ := NewRouter(RoutingConfig{Final: ActionProxy}, DNSConfig{})
	up := mgr.byName["up1"]
	// 预置已累积的失败：若实现仍在收到响应头时记成功，这些失败会被清零，
	// 断言即可区分两种行为。
	up.passiveFailures = 5

	client, server := net.Pipe()
	defer client.Close()
	go func() { _, _ = io.Copy(io.Discard, client) }()

	req := httptest.NewRequest("GET", "http://example.com/path", nil)
	done := make(chan bool, 1)
	go func() { done <- handleHTTPRequest(server, req, mgr, router, "", "") }()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("buffered request hung")
	}

	mgr.mu.Lock()
	passive := up.passiveFailures
	successes := up.successes
	mgr.mu.Unlock()
	if passive != 6 {
		t.Fatalf("passiveFailures = %d, want 6 (truncated body must add to, not reset, failures)", passive)
	}
	if successes != 0 {
		t.Fatalf("successes = %d, want 0", successes)
	}
}

// taggedTestConn 返回一个带上游名称标记、但不真正读写的连接，
// 供只关心上游名解析的记账测试使用。
func taggedTestConn(name string) net.Conn {
	client, server := net.Pipe()
	_ = client.Close()
	return tagUpstream(server, name)
}

type mockError struct{ msg string }

func (e *mockError) Error() string { return e.msg }

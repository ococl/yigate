package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

const maxBufferedRequestBody = 1 << 20 // 1 MiB

// handleHTTPRequest 处理单个非 CONNECT 的 HTTP 请求，将响应写回客户端。
// 返回 true 表示可保持连接（keep-alive），false 表示应关闭连接。
func handleHTTPRequest(client net.Conn, req *http.Request, mgr *UpstreamManager, router *Router, sourceIP string, user string) bool {
	if err := rejectRequestTarget(router, req); err != nil {
		writePolicyDeniedResponse(client, targetHost(req), err)
		return false
	}
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Proxy-Connection")

	// Chunked 或超大请求体无法缓冲重试，直接透传。
	if isChunkedRequest(req) || req.ContentLength < 0 || req.ContentLength > maxBufferedRequestBody {
		return handleStreamedRequest(client, req, mgr, router, sourceIP, user)
	}
	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(req.Body, maxBufferedRequestBody+1))
		if err != nil {
			Logger().Warnw("read request body failed", "error", err)
			writeResponse(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return false
		}
		if len(bodyBytes) > maxBufferedRequestBody {
			Logger().Warnw("request body too large", "size", len(bodyBytes), "max", maxBufferedRequestBody)
			writeResponse(client, "HTTP/1.1 413 Payload Too Large\r\n\r\n")
			return false
		}
	}
	resetBody := func() {
		req.TransferEncoding = nil
		req.ContentLength = int64(len(bodyBytes))
		if len(bodyBytes) == 0 {
			req.Body = http.NoBody
			req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyBytes)), nil
		}
	}

	var resp *http.Response
	var err error
	// 必须先决策：socks5h 等价于走代理，只在决策允许走代理时启用，
	// 否则会绕过 direct / direct_first 规则。
	decision := router.Decide(targetHost(req))
	if decision.Action == ActionDeny {
		writePolicyDeniedResponse(client, targetHost(req),
			NewError(CodeDestinationDenied, "destination denied by route rule: "+targetHost(req)))
		return false
	}
	if router.Socks5HApplies(decision) {
		resp, err = requestViaSocks5H(req, mgr, router, resetBody)
		if err == nil {
			defer resp.Body.Close()
			if err := setConnDeadline(client, HTTPExchangeTimeout()); err != nil {
				Logger().Warnw("set response deadline failed", "error", err)
				return false
			}
			if err := resp.Write(client); err != nil {
				Logger().Warnw("write response to client failed", "error", err)
				return false
			}
			recordHTTPTraffic(user, req, resp, int64(len(bodyBytes)))
			return !req.Close
		}
		if !errors.Is(err, ErrSocks5HNoUpstream) {
			Logger().Warnw("socks5h request failed, fallback to routing", "error", err)
		}
	}
	switch decision.Action {
	case ActionDirect:
		resetBody()
		resp, err = directRequest(req, router)
	case ActionProxy:
		key := routeCacheKeyFor(targetHost(req), "", sourceIP, decision.Upstreams)
		resp, err = requestViaProxy(req, mgr, router, key, decision.Upstreams, resetBody, sourceIP)
	default:
		resp, err = requestAuto(req, mgr, router, decision, resetBody, sourceIP)
	}
	if err != nil {
		Logger().Warnw("forward request failed", "target", targetForLog(targetHost(req)), "error", err)
		status := HTTPStatusFromError(err)
		writeResponse(client, fmt.Sprintf("HTTP/1.1 %d %s\r\n\r\n", status, HTTPStatusText(status)))
		return false
	}
	defer resp.Body.Close()
	if err := setConnDeadline(client, HTTPExchangeTimeout()); err != nil {
		Logger().Warnw("set response deadline failed", "error", err)
		return false
	}
	writeErr := resp.Write(client)
	finishExchange(mgr, resp, writeErr)
	if writeErr != nil {
		Logger().Warnw("write response to client failed", "error", writeErr)
		return false
	}
	recordHTTPTraffic(user, req, resp, int64(len(bodyBytes)))
	return !req.Close
}

// recordHTTPTraffic 记录普通 HTTP 请求的流量。
// 上游名称来自上游连接上的标记，直连请求为空。
func recordHTTPTraffic(user string, req *http.Request, resp *http.Response, reqBytes int64) {
	accounter := getGlobalTrafficAccounter()
	if accounter == nil {
		return
	}
	var bytesOut int64
	upstream := ""
	if rb, ok := resp.Body.(*responseBody); ok {
		bytesOut = rb.bytes
		upstream = upstreamNameOf(rb.conn)
	}
	if reqBytes < 0 {
		reqBytes = 0
	}
	key := TrafficKey{User: user, Upstream: upstream, Target: targetHostFromAddr(targetHost(req))}
	if err := accounter.Record(key, reqBytes, bytesOut); err != nil {
		Logger().Warnw("traffic quota exceeded", "user", user, "upstream", upstream, "target", key.Target, "error", err)
	}
}

// rejectRequestTarget 在协议分支之前统一执行目标访问策略。
// 路由决策只决定走直连还是上游，不能替代访问授权；若只检查 Dial/CONNECT 路径，
// 普通 HTTP 请求经上游转发时会绕过 deny_* 与 default_action=deny。
func rejectRequestTarget(router *Router, req *http.Request) error {
	if router == nil || req == nil {
		return nil
	}
	target := targetHost(req)
	if target == "" {
		return nil
	}
	return router.CheckTarget(target)
}

func writePolicyDeniedResponse(client net.Conn, target string, err error) {
	Logger().Warnw("request target denied by policy", "target", target, "error", err)
	status := HTTPStatusFromError(err)
	writeResponse(client, fmt.Sprintf("HTTP/1.1 %d %s\r\n\r\n", status, HTTPStatusText(status)))
}

func isChunkedRequest(req *http.Request) bool {
	for _, enc := range req.TransferEncoding {
		if strings.EqualFold(enc, "chunked") {
			return true
		}
	}
	return false
}

// handleStreamedRequest 处理无法缓冲重试的流式请求（chunked 或超大请求体）。
// 返回 true 表示可保持连接（keep-alive），false 表示应关闭连接。
func handleStreamedRequest(client net.Conn, req *http.Request, mgr *UpstreamManager, router *Router, sourceIP string, user string) bool {
	if err := rejectRequestTarget(router, req); err != nil {
		writePolicyDeniedResponse(client, targetHost(req), err)
		return false
	}
	var resp *http.Response
	var err error
	decision := router.Decide(targetHost(req))
	if decision.Action == ActionDeny {
		writePolicyDeniedResponse(client, targetHost(req),
			NewError(CodeDestinationDenied, "destination denied by route rule: "+targetHost(req)))
		return false
	}
	if router.Socks5HApplies(decision) {
		resp, err = requestViaSocks5H(req, mgr, router, func() {})
		if err == nil {
			defer resp.Body.Close()
			if err := setConnDeadline(client, HTTPExchangeTimeout()); err != nil {
				Logger().Warnw("set streamed response deadline failed", "error", err)
				return false
			}
			writeErr := resp.Write(client)
			finishExchange(mgr, resp, writeErr)
			if writeErr != nil {
				Logger().Warnw("write streamed response to client failed", "error", writeErr)
				return false
			}
			recordHTTPTraffic(user, req, resp, req.ContentLength)
			return !req.Close
		}
		if !errors.Is(err, ErrSocks5HNoUpstream) {
			Logger().Warnw("socks5h streamed request failed, fallback to routing", "error", err)
		}
	}

	switch decision.Action {
	case ActionDirect:
		resp, err = directRequest(req, router)
	case ActionProxy:
		resp, err = requestViaProxyNoRetry(req, mgr, router, decision.Upstreams, sourceIP)
	default:
		if router.autoMode(decision) == "proxy_first" {
			resp, err = requestViaProxyNoRetry(req, mgr, router, decision.Upstreams, sourceIP)
			if err != nil {
				resp, err = directRequest(req, router)
			}
			break
		}
		// 流式请求的 body 可能持续很久，DirectTimeout 只用于探测直连是否可达；
		// 若同时限制上传与响应头，chunked/大 body 会被误判为直连失败并转代理。
		resp, err = directRequestWithDeadlines(req, router.auto.DirectTimeout, HTTPExchangeTimeout(), HTTPExchangeTimeout(), router)
		if err != nil {
			resp, err = requestViaProxyNoRetry(req, mgr, router, decision.Upstreams, sourceIP)
		}
	}
	if err != nil {
		Logger().Warnw("forward streamed request failed", "target", targetForLog(targetHost(req)), "error", err)
		status := HTTPStatusFromError(err)
		writeResponse(client, fmt.Sprintf("HTTP/1.1 %d %s\r\n\r\n", status, HTTPStatusText(status)))
		return false
	}
	defer resp.Body.Close()
	if err := setConnDeadline(client, HTTPExchangeTimeout()); err != nil {
		Logger().Warnw("set streamed response deadline failed", "error", err)
		return false
	}
	writeErr := resp.Write(client)
	finishExchange(mgr, resp, writeErr)
	if writeErr != nil {
		Logger().Warnw("write streamed response to client failed", "error", writeErr)
		return false
	}
	recordHTTPTraffic(user, req, resp, req.ContentLength)
	return !req.Close
}

// finishExchange 在响应体传输结束后为这次交互记账一次。
//
// 不能在拿到响应头时就记成功：此时响应体尚未传输，中途断流既不会被记录，
// 还会把已累积的失败清零，导致连续断流的节点永远摘不掉。判定规则：
//   - 上游中途读失败：若错误明确指向上游（连接重置、TLS 记录层损坏、
//     声明长度后提前关闭）则计入被动失败，否则（目标侧重置、读超时）
//     无法归因到节点，不做记账；
//   - 响应体完整且写回客户端无错：成功，清零该节点的被动失败计数；
//   - 仅写回客户端失败：上游数据是完整的，但这次交互对客户端无效，
//     不记成功也不记失败。
//
// writeErr 是写回客户端的错误；resp 必须由 responseBody 包装才会带上结束状态。
func finishExchange(mgr *UpstreamManager, resp *http.Response, writeErr error) {
	if mgr == nil || resp == nil {
		return
	}
	rb, ok := resp.Body.(*responseBody)
	if !ok {
		return
	}
	name := upstreamNameOf(rb.conn)
	if name == "" {
		// 直连：不属于任何上游节点的健康状态。
		return
	}
	if rb.err != nil {
		if isUpstreamStreamFailure(rb.err) {
			mgr.markPassiveFailureByName(name)
		}
		return
	}
	if writeErr == nil {
		mgr.markAliveByName(name)
	}
}

func requestViaProxyNoRetry(req *http.Request, mgr *UpstreamManager, router *Router, names []string, sourceIP string) (*http.Response, error) {
	up := mgr.SelectForWithSourceIP(names, sourceIP)
	if up == nil {
		return nil, errors.New("no available upstream")
	}
	resp, err := forwardRequest(req, up)
	if err == nil {
		// 此处只拿到响应头，还不能判定这次交互成功：响应体可能中途断开。
		// 成功/失败统一在传输结束后由 finishExchange 记账。
		key := routeCacheKeyFor(targetHost(req), "", sourceIP, names)
		router.cache.SetProxy(key, up.Name, router.auto.CacheTTL)
		return resp, nil
	}
	if IsNodeFailure(err) {
		mgr.markPassiveFailure(up)
	}
	return nil, err
}

func requestAuto(req *http.Request, mgr *UpstreamManager, router *Router, decision RouteDecision, resetBody func(), sourceIP string) (*http.Response, error) {
	target := targetHost(req)
	mode := router.autoMode(decision)
	key := routeCacheKeyFor(target, mode, sourceIP, decision.Upstreams)
	if entry, ok := router.cache.Get(key); ok {
		switch entry.Action {
		case ActionDirect:
			resetBody()
			resp, err := directRequestWithTimeout(req, router.auto.DirectTimeout, router)
			if err == nil {
				return resp, nil
			}
			router.cache.Delete(key)
		case ActionProxy:
			// direct_first 规则必须真实探测直连，不能复用缓存的代理结果，
			// 否则规则要求直连时仍会走代理。删除后继续走下面的直连优先探测。
			if mode != "proxy_first" {
				router.cache.Delete(key)
				break
			}
			resp, err := requestViaProxy(req, mgr, router, key, []string{entry.UpstreamName}, resetBody, sourceIP)
			if err == nil {
				return resp, nil
			}
			router.cache.Delete(key)
		}
	}

	if mode == "proxy_first" {
		resp, err := requestViaProxy(req, mgr, router, key, decision.Upstreams, resetBody, sourceIP)
		if err == nil {
			return resp, nil
		}
		resetBody()
		resp, err = directRequestWithTimeout(req, router.auto.DirectTimeout, router)
		if err == nil {
			router.cache.SetDirect(key, router.auto.CacheTTL)
		}
		return resp, err
	}

	resetBody()
	resp, directErr := directRequestWithTimeout(req, router.auto.DirectTimeout, router)
	if directErr == nil {
		router.cache.SetDirect(key, router.auto.CacheTTL)
		return resp, nil
	}
	resp, proxyErr := requestViaProxy(req, mgr, router, key, decision.Upstreams, resetBody, sourceIP)
	if proxyErr == nil {
		return resp, nil
	}
	return nil, fmt.Errorf("direct failed: %v; proxy failed: %w", directErr, proxyErr)
}

func requestViaProxy(req *http.Request, mgr *UpstreamManager, router *Router, key string, names []string, resetBody func(), sourceIP string) (*http.Response, error) {
	var lastErr error
	tried := make(map[*Upstream]struct{})
	for i := 0; i < mgr.AttemptCount(names); i++ {
		up := mgr.SelectForExcludingWithSourceIP(names, tried, sourceIP)
		if up == nil {
			break
		}
		tried[up] = struct{}{}
		resetBody()
		resp, err := forwardRequest(req, up)
		if err == nil {
			// 只拿到响应头不算成功：响应体可能中途断开。成功/失败统一由
			// 调用方在传输结束后通过 finishExchange 记账。
			router.cache.SetProxy(key, up.Name, router.auto.CacheTTL)
			return resp, nil
		}
		lastErr = err
		Logger().Warnw("forward via upstream failed", "upstream", up.Name, "target", targetForLog(targetHost(req)), "error", err)
		if IsNodeFailure(err) {
			mgr.markPassiveFailure(up)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no available upstream")
	}
	return nil, lastErr
}

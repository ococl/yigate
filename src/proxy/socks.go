package proxy

import (
	"bufio"
	"errors"
	"io"
	"net"
	"syscall"
)

// isClientGone 判断错误是否只是客户端在握手阶段自己断开。
//
// 端口扫描、健康探测和半开连接会连上就关：这类事件既不是服务异常，也无法
// 通过修复服务消除，却会以固定间隔持续刷 warn。线上曾出现探测流量占满
// 日志的 99%，把真正的告警淹没，因此这类错误降到 debug。
func isClientGone(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	return false
}

// logHandshakeError 按错误性质选择日志级别：客户端断开记 debug，其余记 warn。
func logHandshakeError(msg string, err error) {
	if isClientGone(err) {
		Logger().Debugw(msg, "error", err)
		return
	}
	Logger().Warnw(msg, "error", err)
}

// HandleSOCKS5 处理 SOCKS5 代理请求，并在 socks5h_redirect 开启时尝试恢复域名
func HandleSOCKS5(client net.Conn, clientReader *bufio.Reader, users map[string]string, mgr *UpstreamManager, router *Router, access *AccessController, allowBind, allowUDP bool) {
	defer client.Close()
	MetricInc("yigate_requests_total", "protocol=socks5")

	user, err := socks5NegotiateAuth(client, clientReader, users)
	if err != nil {
		logHandshakeError("socks5 auth failed", err)
		return
	}
	if access != nil && user != "" {
		if !access.AcquireUserSlot(user) {
			Logger().Warnw("socks5 user connection limit exceeded", "user", user)
			socks5Reply(client, 0x02)
			return
		}
		defer access.ReleaseUserSlot(user)
	}

	cmd, target, rep, err := socks5ReadRequest(clientReader)
	if err != nil {
		logHandshakeError("socks5 request failed", err)
		if rep == 0 {
			rep = 0x01
		}
		socks5Reply(client, rep)
		return
	}

	switch cmd {
	case 0x01: // CONNECT
		handleSOCKS5Connect(client, clientReader, target, mgr, router, access, user)
	case 0x02: // BIND
		if !allowBind {
			Logger().Warnw("socks5 bind command disabled", "target", target)
			socks5Reply(client, 0x07)
			return
		}
		handleSOCKS5Bind(client, target, mgr, router, user)
	case 0x03: // UDP ASSOCIATE
		if !allowUDP {
			Logger().Warnw("socks5 udp associate command disabled", "target", target)
			socks5Reply(client, 0x07)
			return
		}
		handleSOCKS5UDPAssociate(client, clientReader, target, mgr, router, user)
	default:
		Logger().Warnw("socks5 unsupported command", "command", cmd)
		socks5Reply(client, 0x07)
	}
}

func handleSOCKS5Connect(client net.Conn, clientReader *bufio.Reader, target string, mgr *UpstreamManager, router *Router, access *AccessController, user string) {
	sourceIP := clientSourceIP(client)
	host, _, err := net.SplitHostPort(target)
	if router != nil && err == nil && net.ParseIP(host) != nil && router.Socks5HApplies(router.Decide(target)) {
		Logger().Infow("socks5 ip target will be handled with sniff/rewrite", "target", target)
		handleSOCKS5ConnectWithSniff(client, target, mgr, router, access, user, sourceIP)
		return
	}

	targetConn, err := dialTargetForRequest(target, mgr, router, sourceIP)
	if err != nil {
		Logger().Warnw("socks5 connect failed", "target", target, "error", err)
		socks5Reply(client, SOCKS5ReplyFromError(err))
		return
	}
	if err := setConnDeadline(client, TunnelIdleTimeout()); err != nil {
		Logger().Warnw("set socks5 client deadline failed", "error", err)
		targetConn.Close()
		return
	}
	if err := setConnDeadline(targetConn, TunnelIdleTimeout()); err != nil {
		Logger().Warnw("set socks5 target deadline failed", "error", err)
		targetConn.Close()
		return
	}

	socks5Reply(client, 0x00)
	Tunnel(client, clientReader, targetConn, newTrafficKey(user, targetConn, target), getGlobalTrafficAccounter())
}

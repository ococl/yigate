package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 客户端在握手阶段自行断开（探测、扫描、半开连接）不应产生 warn：
// 这类事件无法通过修服务消除，却会以固定间隔刷屏，把真正的告警淹掉。
func TestIsClientGone(t *testing.T) {
	gone := []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		io.ErrClosedPipe,
		net.ErrClosed,
		syscall.ECONNRESET,
		syscall.EPIPE,
		// 包装后仍应识别
		&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
	}
	for _, err := range gone {
		if !isClientGone(err) {
			t.Errorf("isClientGone(%v) = false, want true", err)
		}
	}

	notGone := []error{
		nil,
		errors.New("not socks5"),
		errors.New("invalid reserved byte"),
		errors.New("no acceptable auth method"),
		os.ErrDeadlineExceeded,
	}
	for _, err := range notGone {
		if isClientGone(err) {
			t.Errorf("isClientGone(%v) = true, want false", err)
		}
	}
}

// 探测连接完成方法协商后不发请求就断开时，必须只留 debug 日志。
// 旧行为会在这里打一条 warn，线上 11 天累积了 2.8 万条。
func TestSocks5ProbeDisconnectIsNotWarn(t *testing.T) {
	logs := captureLogsAtDebug(t)
	addr := startSocks5Server(t, nil)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("write methods: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read method reply: %v", err)
	}
	// 协商完成后直接关闭：服务端读请求头得到 EOF。
	_ = conn.Close()

	waitForLog(t, logs, `"level":"debug"`)
	assertNoWarn(t, logs)
}

// 协议错误仍必须是 warn：不能因为降低探测噪音而把真实异常也静音。
func TestSocks5ProtocolErrorStillWarns(t *testing.T) {
	logs := captureLogsAtDebug(t)
	addr := startSocks5Server(t, nil)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("write methods: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read method reply: %v", err)
	}
	// 版本号正确但保留字节非法，属于客户端实现错误。
	_, _ = conn.Write([]byte{0x05, 0x01, 0x02, 0x01, 127, 0, 0, 1, 0, 80})

	waitForLog(t, logs, "socks5 request failed")
	out := logs()
	if !strings.Contains(out, `"level":"warn"`) {
		t.Fatalf("expected warn for protocol error, got: %s", out)
	}
}

func startSocks5Server(t *testing.T, users map[string]string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				HandleSOCKS5(c, bufio.NewReader(c), users, nil, nil, nil, false, false)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

// captureLogsAtDebug 把全局 logger 切到 debug 级别并写入临时文件，
// 返回读取当前日志内容的函数。测试结束后恢复 stdout 配置。
func captureLogsAtDebug(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "handshake.log")
	if err := InitLogger(LogConfig{Level: "debug", Output: "file", File: path, Rotation: "size"}); err != nil {
		t.Fatalf("init logger: %v", err)
	}
	t.Cleanup(func() {
		_ = InitLogger(LogConfig{Level: "info", Output: "stdout"})
	})
	return func() string {
		SyncLogger()
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.ToValidUTF8(string(data), "")
	}
}

// waitForLog 等待日志中出现指定片段：服务端协程与断言存在调度间隙。
func waitForLog(t *testing.T, logs func() string, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logs(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in logs: %s", want, logs())
}

// assertNoWarn 断言日志里没有 warn/error 条目。
func assertNoWarn(t *testing.T, logs func() string) {
	t.Helper()
	for _, line := range bytes.Split([]byte(logs()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry.Level == "warn" || entry.Level == "error" {
			t.Fatalf("unexpected %s entry: %s", entry.Level, entry.Msg)
		}
	}
}

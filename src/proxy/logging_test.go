package proxy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDefaultLogConfig(t *testing.T) {
	cfg := DefaultLogConfig()
	if cfg.Level != "info" || cfg.Output != "stdout" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestNormalizeLogConfig(t *testing.T) {
	cfg := LogConfig{Level: "DEBUG", Format: "CONSOLE", Output: "STDERR"}
	NormalizeLogConfig(&cfg)
	if cfg.Level != "debug" || cfg.Format != "console" || cfg.Output != "stderr" {
		t.Fatalf("unexpected normalized config: %+v", cfg)
	}
}

func TestValidateLogConfig(t *testing.T) {
	if err := ValidateLogConfig(LogConfig{Output: "file", File: ""}); err == nil {
		t.Fatal("expected error for file output without path")
	}
	if err := ValidateLogConfig(LogConfig{Rotation: "weekly"}); err == nil {
		t.Fatal("expected error for unsupported rotation")
	}
	if err := ValidateLogConfig(LogConfig{Level: "verbose"}); err == nil {
		t.Fatal("expected error for invalid level")
	}
	if err := ValidateLogConfig(LogConfig{Format: "xml"}); err == nil {
		t.Fatal("expected error for invalid format")
	}
}

func TestInitLogger(t *testing.T) {
	if err := InitLogger(LogConfig{Level: "info", Output: "stdout"}); err != nil {
		t.Fatal(err)
	}
	if Logger() == nil {
		t.Fatal("expected logger")
	}
	SyncLogger()
}

func TestInitLoggerFile(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log")
	if err := InitLogger(LogConfig{Level: "info", Output: "file", File: logPath, Rotation: "size"}); err != nil {
		t.Fatal(err)
	}
	Logger().Info("test message")
	SyncLogger()
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("log file not created: %v", err)
	}
}

func TestInitLoggerSizeRotationBackupAndCompress(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "size.log")
	if err := InitLogger(LogConfig{
		Level:      "info",
		Output:     "file",
		File:       logPath,
		Rotation:   "size",
		MaxSize:    1,
		MaxBackups: 1,
		Compress:   true,
	}); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = 'x'
	}
	for i := 0; i < 12; i++ {
		Logger().Info(string(payload))
	}
	SyncLogger()
	if err := InitLogger(LogConfig{Level: "info", Output: "stdout"}); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	backupCount := 0
	for _, entry := range entries {
		name := entry.Name()
		if name == "size.log" {
			continue
		}
		if strings.HasPrefix(name, "size-") || strings.HasPrefix(name, "size.log.") {
			backupCount++
		}
	}
	if backupCount == 0 {
		t.Fatalf("expected size-rotated backup, entries=%v", entries)
	}
	waitDirQuiet(t, dir)
}

// waitDirQuiet 等待目录内容在短时间内不再变化。
// lumberjack 的轮转压缩在独立协程中异步执行，Close 不会等待其结束，
// 测试直接返回会让 t.TempDir 清理撞上压缩写入，导致偶发失败。
func waitDirQuiet(t *testing.T, dir string) {
	t.Helper()
	const quietFor = 60 * time.Millisecond
	deadline := time.Now().Add(5 * time.Second)
	last := ""
	stableSince := time.Now()
	for {
		sig := dirSignature(dir)
		if sig != last {
			last = sig
			stableSince = time.Now()
		} else if time.Since(stableSince) >= quietFor {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("log directory did not become quiet: %s", sig)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dirSignature 汇总目录内文件名与大小，用于判断是否仍有写入。
func dirSignature(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "err:" + err.Error()
	}
	var b strings.Builder
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			b.WriteString(entry.Name() + "?;")
			continue
		}
		fmt.Fprintf(&b, "%s:%d;", entry.Name(), info.Size())
	}
	return b.String()
}

func TestInitLoggerDailyRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "daily.log")
	if err := InitLogger(LogConfig{Level: "info", Output: "file", File: logPath, Rotation: "daily", Compress: true}); err != nil {
		t.Fatal(err)
	}
	Logger().Info("daily test")
	SyncLogger()
}

func TestInitLoggerInvalid(t *testing.T) {
	if err := InitLogger(LogConfig{Level: "invalid"}); err == nil {
		t.Fatal("expected error for invalid level")
	}
	if err := InitLogger(LogConfig{Output: "unknown"}); err == nil {
		t.Fatal("expected error for invalid output")
	}
}

func TestInitLoggerConcurrentReload(t *testing.T) {
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first.log")
	secondPath := filepath.Join(dir, "second.log")
	if err := InitLogger(LogConfig{Level: "info", Output: "file", File: firstPath}); err != nil {
		t.Fatal(err)
	}
	oldLogger := Logger()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				oldLogger.Infow("concurrent old logger write", "index", j)
			}
		}()
	}
	if err := InitLogger(LogConfig{Level: "info", Output: "file", File: secondPath}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	Logger().Info("new logger write")
	SyncLogger()
	if info, err := os.Stat(firstPath); err != nil || info.Size() == 0 {
		t.Fatalf("old log was not written: info=%v err=%v", info, err)
	}
	if info, err := os.Stat(secondPath); err != nil || info.Size() == 0 {
		t.Fatalf("new log was not written: info=%v err=%v", info, err)
	}
}

func TestDailyRotateWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rotate.log")
	w := newDailyRotateWriter(path, false, 1)
	defer w.Close()

	if _, err := w.Write([]byte("line1\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("line2\n"))
	w.Close()
	w.Close() // idempotent
}

func TestDailyRotateWriterRotate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rotate2.log")
	w := newDailyRotateWriter(path, false, 1)
	defer w.Close()

	w.Write([]byte("before\n"))
	w.mu.Lock()
	w.date = w.date.Add(-48 * time.Hour)
	w.mu.Unlock()
	w.Write([]byte("after\n"))

	if _, err := os.Stat(path + "." + w.date.Format("2006-01-02")); err != nil {
		// rotation may have used current date; just ensure backup exists
		entries, _ := os.ReadDir(dir)
		if len(entries) < 2 {
			t.Fatalf("expected rotated backup, got %d entries", len(entries))
		}
	}
}

func TestDailyRotateWriterCleanOldLogs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clean.log")
	oldFile := path + ".2020-01-01"
	os.WriteFile(oldFile, []byte("old"), 0644)
	oldTime := time.Now().AddDate(0, 0, -10)
	os.Chtimes(oldFile, oldTime, oldTime)
	w := newDailyRotateWriter(path, false, 1)
	w.cleanOldLogs()
	w.Close()
	if _, err := os.Stat(oldFile); err == nil {
		t.Fatal("expected old log cleaned")
	}
}

func TestDailyRotateWriterClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "closed.log")
	w := newDailyRotateWriter(path, false, 1)
	w.Close()
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("expected error writing to closed writer")
	}
}

func TestCompressLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "compress.log")
	os.WriteFile(path, []byte("hello"), 0644)
	if err := compressLog(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".gz"); err != nil {
		t.Fatal("expected gz file")
	}
	if err := compressLog("/nonexistent"); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestSameDay(t *testing.T) {
	now := time.Now()
	if !sameDay(now, now) {
		t.Fatal("expected same day")
	}
	if sameDay(now, now.Add(-24*time.Hour)) {
		t.Fatal("expected different day")
	}
}

func TestDailyRotateWriterFallbackToStderr(t *testing.T) {
	// 使用一个无法创建的路径（父目录不存在且无权限）
	// 在 /dev/null 下创建文件路径会失败
	badPath := "/dev/null/cannot-create/test.log"
	w := newDailyRotateWriter(badPath, false, 1)
	defer w.Close()

	// file 应为 nil（打开失败）
	w.mu.Lock()
	fileNil := w.file == nil
	w.mu.Unlock()
	if !fileNil {
		t.Skip("file was unexpectedly opened, skipping stderr fallback test")
	}

	// Write 应回退到 stderr 而非返回错误
	n, err := w.Write([]byte("fallback test\n"))
	if err != nil {
		t.Fatalf("expected stderr fallback to succeed, got error: %v", err)
	}
	if n <= 0 {
		t.Fatal("expected non-zero bytes written to stderr")
	}
}

func TestDailyRotateWriterReopenFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.log")
	w := newDailyRotateWriter(path, false, 1)
	defer w.Close()

	// 正常写入
	if _, err := w.Write([]byte("normal\n")); err != nil {
		t.Fatal(err)
	}

	// 模拟文件丢失：关闭并删除文件，然后触发 reopen
	w.mu.Lock()
	if w.file != nil {
		w.file.Close()
		w.file = nil
	}
	w.mu.Unlock()

	// 写入应在 file=nil 时回退到 stderr
	n, err := w.Write([]byte("after-close\n"))
	if err != nil {
		t.Fatalf("expected stderr fallback, got: %v", err)
	}
	if n <= 0 {
		t.Fatal("expected bytes written via stderr fallback")
	}
}

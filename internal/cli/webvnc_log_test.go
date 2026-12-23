package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testWebVNCDaemonLog(t *testing.T) (*webVNCDaemonLog, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lease.log")
	file, err := openWebVNCDaemonLog(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	log, err := newWebVNCDaemonLog(path, file, file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.reader.Close() })
	return log, path
}

func TestWebVNCDaemonLogBoundsConcurrentOutputAndRetainsReady(t *testing.T) {
	log, path := testWebVNCDaemonLog(t)
	for _, part := range []string{webVNCDaemonReadyMessage[:12], webVNCDaemonReadyMessage[12:] + "\n"} {
		if _, err := io.WriteString(log, part); err != nil {
			t.Fatal(err)
		}
	}
	var writers sync.WaitGroup
	for i := 0; i < 4; i++ {
		writers.Go(func() {
			chunk := bytes.Repeat([]byte("old diagnostic\n"), 1<<15)
			for j := 0; j < 16; j++ {
				if n, err := log.Write(chunk); err != nil || n != len(chunk) {
					t.Errorf("write = %d, %v", n, err)
					return
				}
				if info, err := os.Stat(path); err != nil || info.Size() > webVNCDaemonLogMaxBytes {
					t.Errorf("log exceeded cap: %v, %v", info, err)
					return
				}
			}
		})
	}
	writers.Wait()
	if _, err := io.WriteString(log, "viewer: newest event\n"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte(webVNCDaemonLogDiscarded)) || !bytes.HasSuffix(data, []byte("viewer: newest event\n")) {
		t.Fatal("missing discard marker or recent event")
	}
	if !webVNCDaemonLogHasReady(path) {
		t.Fatal("readiness lost after trimming")
	}
	if got := recentWebVNCLogEvents(path, 1); len(got) != 1 || got[0] != "viewer: newest event" {
		t.Fatalf("recent events = %v", got)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("log mode: %v, %v", info, err)
	}
}

func TestWebVNCDaemonLogBoundsSingleOversizedWrite(t *testing.T) {
	log, path := testWebVNCDaemonLog(t)
	payload := bytes.Repeat([]byte("x"), 3*webVNCDaemonLogMaxBytes)
	copy(payload, webVNCDaemonReadyMessage)
	copy(payload[len(payload)-6:], "latest")
	if n, err := log.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("write = %d, %v", n, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > webVNCDaemonLogMaxBytes || !bytes.HasSuffix(data, []byte("latest")) || !webVNCDaemonLogHasReady(path) {
		t.Fatal("oversized write lost bound, tail, or ready fact")
	}
}

func TestWebVNCDaemonLogRejectsUnownedOutputs(t *testing.T) {
	log, path := testWebVNCDaemonLog(t)
	other := filepath.Join(t.TempDir(), "operator.log")
	if err := os.WriteFile(other, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(other, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, pair := range [][2]io.Writer{{file, file}, {log.file, file}, {io.Discard, io.Discard}} {
		if _, err := newWebVNCDaemonLog(path, pair[0], pair[1]); err == nil {
			t.Fatal("accepted unowned output")
		}
	}
	link := filepath.Join(t.TempDir(), "linked.log")
	if err := os.Symlink(other, link); err == nil {
		if _, err := newWebVNCDaemonLog(link, file, file); err == nil {
			t.Fatal("accepted linked log")
		}
	}
	data, err := os.ReadFile(other)
	if err != nil || string(data) != "preserve" {
		t.Fatalf("unowned log changed: %q, %v", data, err)
	}
}

func TestWebVNCDaemonLogTailStartsOnLineBoundary(t *testing.T) {
	const event = "viewer: diagnostic at the cutoff"
	tail := event + "\n" + strings.Repeat("x", webVNCDaemonLogTailBytes-len(event)-2) + "\n"
	for _, tc := range []struct {
		name, prefix, want string
	}{
		{"complete", "older\n", event},
		{"partial", "older ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lease.log")
			if err := os.WriteFile(path, []byte(tc.prefix+tail), 0o600); err != nil {
				t.Fatal(err)
			}
			events := recentWebVNCLogEvents(path, 1)
			if got := strings.Join(events, "\n"); got != tc.want {
				t.Errorf("recent event = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWebVNCDaemonLogReadsBoundedLegacyTail(t *testing.T) {
	log, path := testWebVNCDaemonLog(t)
	if _, err := io.WriteString(log.file, webVNCDaemonReadyMessage+"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := log.file.Seek(64<<20, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(log.file, "\nviewer: recent legacy event\n"); err != nil {
		t.Fatal(err)
	}
	data, err := readWebVNCDaemonLogTail(path)
	if err != nil || len(data) > webVNCDaemonLogTailBytes || !bytes.Contains(data, []byte("viewer: recent legacy event")) {
		t.Fatalf("bounded tail size=%d, err=%v", len(data), err)
	}
	if !webVNCDaemonLogHasReady(path) {
		t.Fatal("legacy readiness missing")
	}
	info, err := log.file.Stat()
	if err != nil || info.Size() < 64<<20 {
		t.Fatal("reader modified legacy file")
	}
}

func TestWebVNCDaemonLogSupervisorCapturesBothStreams(t *testing.T) {
	log, path := testWebVNCDaemonLog(t)
	t.Setenv("CRABBOX_TEST_LOG_CHILD", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runWebVNCDaemonSupervisor(ctx, exe, []string{"-test.run=^TestWebVNCDaemonLogChild$"}, "", "", log, log)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := readWebVNCDaemonLogTail(path)
		if strings.Contains(string(data), "stderr: newest event") && strings.Contains(string(data), "child exited code=0") {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("synthetic child output did not arrive")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("supervisor did not stop")
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > webVNCDaemonLogMaxBytes || !bytes.Contains(data, []byte("stdout: newest event")) || !webVNCDaemonLogHasReady(path) {
		t.Fatalf("invalid supervisor log size=%d, err=%v", len(data), err)
	}
}

func TestWebVNCDaemonLogChild(t *testing.T) {
	if os.Getenv("CRABBOX_TEST_LOG_CHILD") != "1" {
		return
	}
	fmt.Fprintln(os.Stdout, webVNCDaemonReadyMessage)
	chunk := bytes.Repeat([]byte("diagnostic\n"), 1<<16)
	for i := 0; i < 20; i++ {
		os.Stdout.Write(chunk)
		os.Stderr.Write(chunk)
	}
	fmt.Fprintln(os.Stdout, "stdout: newest event")
	fmt.Fprintln(os.Stderr, "stderr: newest event")
	os.Exit(0)
}

func TestWebVNCDaemonLogOpenPreservesLinkedContents(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "operator.log")
	if err := os.WriteFile(other, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []struct {
		name     string
		create   func(string, string) error
		rejected bool
	}{
		{"symlink", os.Symlink, true}, {"hardlink", os.Link, false},
	} {
		t.Run(link.name, func(t *testing.T) {
			path := filepath.Join(dir, link.name+".log")
			if err := link.create(other, path); err != nil {
				t.Skipf("link unsupported: %v", err)
			}
			file, err := openWebVNCDaemonLog(path)
			if file != nil {
				defer file.Close()
			}
			if link.rejected != (err != nil) {
				t.Fatalf("open error = %v", err)
			}
			if file != nil {
				if _, err := io.WriteString(file, "new daemon"); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(other)
			if err != nil || string(data) != "preserve" {
				t.Fatalf("linked content changed: %q, %v", data, err)
			}
		})
	}
}

func TestWebVNCDaemonLogRefusesShortRetainedTail(t *testing.T) {
	log, path := testWebVNCDaemonLog(t)
	if _, err := log.Write(bytes.Repeat([]byte("x"), webVNCDaemonLogMaxBytes)); err != nil {
		t.Fatal(err)
	}
	if err := log.file.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(log, "next"); err == nil {
		t.Fatal("accepted externally truncated log")
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 {
		t.Fatal("short tail was padded or rewritten")
	}
}

package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"
)

const webVNCDaemonLogMaxBytes = 8 << 20
const webVNCDaemonLogTailBytes = 256 << 10
const webVNCDaemonReadyMessage = "bridge: connected; keep this process running while using WebVNC"
const webVNCDaemonLogDiscarded = "webvnc daemon log: earlier output discarded; retaining recent diagnostics\n"

// Only the long-lived supervisor writes this inherited descriptor. Children
// share one pipe-backed writer, so restarts cannot retain an unbounded log FD.
type webVNCDaemonLog struct {
	mu     sync.Mutex
	file   *os.File
	reader *os.File
	size   int64
	ready  bool
	suffix []byte
}

// Start holds the lease launch lock and has already stopped the prior daemon.
// Publish a new private inode rather than truncating a possibly linked old log.
func openWebVNCDaemonLog(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("WebVNC daemon log must be a regular file")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return openPrivateRunOutputFile(path)
}

func newWebVNCDaemonLog(path string, stdout, stderr io.Writer) (*webVNCDaemonLog, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("WebVNC daemon log must be its owned regular file")
	}
	for _, output := range []io.Writer{stdout, stderr} {
		file, ok := output.(*os.File)
		if !ok {
			return nil, fmt.Errorf("WebVNC daemon output must inherit its owned log")
		}
		actual, err := file.Stat()
		if err != nil || !os.SameFile(info, actual) {
			return nil, fmt.Errorf("WebVNC daemon output does not match its owned log")
		}
	}
	file := stdout.(*os.File)
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		return nil, err
	}
	// Windows private output handles are write-only. Keep a separately opened
	// reader bound to the same inode; never reopen a changed path during trim.
	reader, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	actual, err := reader.Stat()
	if err != nil || !os.SameFile(info, actual) {
		_ = reader.Close()
		return nil, fmt.Errorf("WebVNC daemon log reader does not match its owned log")
	}
	return &webVNCDaemonLog{file: file, reader: reader, size: info.Size()}, nil
}

func (w *webVNCDaemonLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if !w.ready {
		// A pipe read can split the readiness message across two writes.
		prefix := p[:min(len(p), len(webVNCDaemonReadyMessage))]
		w.ready = bytes.Contains(p, []byte(webVNCDaemonReadyMessage)) || bytes.Contains(append(w.suffix, prefix...), []byte(webVNCDaemonReadyMessage))
		if len(p) >= len(webVNCDaemonReadyMessage)-1 {
			w.suffix = bytes.Clone(p[len(p)-len(webVNCDaemonReadyMessage)+1:])
		} else {
			w.suffix = append(w.suffix, p...)
			w.suffix = bytes.Clone(w.suffix[max(0, len(w.suffix)-len(webVNCDaemonReadyMessage)+1):])
		}
	}
	if int64(n) > webVNCDaemonLogMaxBytes-w.size {
		header := webVNCDaemonLogDiscarded
		if w.ready {
			// Startup polls the log. Keep the observed fact when its original
			// line ages out, retaining the existing ever-ready semantics.
			header += webVNCDaemonReadyMessage + "\n"
		}
		p = p[max(0, len(p)-(webVNCDaemonLogMaxBytes-len(header))):]
		keep := min(w.size, webVNCDaemonLogMaxBytes/2, int64(webVNCDaemonLogMaxBytes-len(header)-len(p)))
		tail := make([]byte, int(keep))
		if _, err := w.reader.ReadAt(tail, w.size-keep); err != nil {
			return 0, err
		}
		if err := w.file.Truncate(0); err != nil {
			return 0, err
		}
		if _, err := w.file.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		w.size = 0
		for _, part := range [][]byte{[]byte(header), tail} {
			written, err := w.file.Write(part)
			w.size += int64(written)
			if err != nil {
				return 0, err
			}
		}
	}
	written, err := w.file.Write(p)
	w.size += int64(written)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func readWebVNCDaemonLogTail(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// Include the preceding byte so a newline immediately before the tail
	// preserves its first complete diagnostic.
	size := info.Size()
	start := max(int64(0), size-webVNCDaemonLogTailBytes-1)
	data, err := io.ReadAll(io.NewSectionReader(file, start, size-start))
	if size > webVNCDaemonLogTailBytes {
		if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
			data = data[newline+1:]
		} else {
			data = nil
		}
	}
	return data, err
}

func webVNCDaemonLogHasReady(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	reader := io.LimitReader(file, webVNCDaemonLogMaxBytes)
	var buffer [32 * 1024]byte
	carry := 0
	for {
		n, err := reader.Read(buffer[carry:])
		data := buffer[:carry+n]
		if bytes.Contains(data, []byte(webVNCDaemonReadyMessage)) {
			return true
		}
		if err != nil {
			return false
		}
		carry = min(len(data), len(webVNCDaemonReadyMessage)-1)
		copy(buffer[:carry], data[len(data)-carry:])
	}
}

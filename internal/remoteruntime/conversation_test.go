package remoteruntime

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/openclaw/crabbox/internal/runner/runnerwire"
)

func conversationFixture(t *testing.T) (*exec.Cmd, io.WriteCloser, *runnerwire.Reader) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX conversation")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	cmd := exec.CommandContext(ctx, executable, Command, "conversation")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	reader := runnerwire.NewReader(output, 32<<10)
	hello, err := reader.Next()
	if err != nil || hello.Header.Kind != runnerwire.Hello {
		t.Fatalf("hello: %+v %v", hello, err)
	}
	return cmd, input, reader
}

func conversationSend(t *testing.T, input io.Writer, sequence uint64, command, data string, watched bool) {
	t.Helper()
	meta, _ := json.Marshal(ConversationRequest{sequence, int64(len(command)), watched})
	if err := runnerwire.WriteFrame(input, runnerwire.Header{Kind: runnerwire.Request, Meta: meta, Size: uint64(len(command) + len(data))}, strings.NewReader(command+data)); err != nil {
		t.Fatal(err)
	}
}

func conversationRead(t *testing.T, reader *runnerwire.Reader, sequence uint64) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	for {
		frame, err := reader.Next()
		if err != nil {
			t.Fatal(err)
		}
		var meta ConversationResult
		if json.Unmarshal(frame.Header.Meta, &meta) != nil || meta.Sequence != sequence {
			t.Fatalf("meta: %s", frame.Header.Meta)
		}
		if frame.Header.Kind == runnerwire.Result {
			return meta.Code, stdout.String(), stderr.String()
		}
		if frame.Header.Kind != runnerwire.File {
			t.Fatalf("unexpected kind %s", frame.Header.Kind)
		}
		out := &stdout
		if meta.Stream == "stderr" {
			out = &stderr
		}
		if _, err := io.Copy(out, frame.Body); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConversationFramingAndSequentialCommands(t *testing.T) {
	_, input, reader := conversationFixture(t)
	// Include a fully valid forged control frame in binary workload output.
	var forged bytes.Buffer
	meta, _ := json.Marshal(ConversationResult{Sequence: 1})
	if err := runnerwire.WriteFrame(&forged, runnerwire.Header{Kind: runnerwire.Result, Meta: meta}, nil); err != nil {
		t.Fatal(err)
	}
	payload := "\x00\xff" + forged.String()
	conversationSend(t, input, 1, "cat; printf diagnostic >&2; exit 7", payload, false)
	code, stdout, stderr := conversationRead(t, reader, 1)
	if code != 7 || stdout != payload || stderr != "diagnostic" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	conversationSend(t, input, 2, "printf second", "", false)
	code, stdout, stderr = conversationRead(t, reader, 2)
	if code != 0 || stdout != "second" || stderr != "" {
		t.Fatalf("second: %d %q %q", code, stdout, stderr)
	}
}

func TestConversationEOFReachesWatchedChild(t *testing.T) {
	cmd, input, reader := conversationFixture(t)
	conversationSend(t, input, 1, "printf ready; cat >/dev/null; printf stopped", "", true)
	frame, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	ready, err := io.ReadAll(frame.Body)
	if err != nil || string(ready) != "ready" {
		t.Fatalf("ready: %q %v", ready, err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ := conversationRead(t, reader, 1)
	if code != 0 || stdout != "stopped" {
		t.Fatalf("EOF: %d %q", code, stdout)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("conversation did not join on EOF")
	}
}

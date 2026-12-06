package remoteruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"

	"github.com/openclaw/crabbox/internal/runner/runnerwire"
)

// ConversationRequest carries a finite command and input. Watched keeps the
// child's stdin alive until the next request or controller EOF.
type ConversationRequest struct {
	Sequence     uint64 `json:"sequence"`
	CommandBytes int64  `json:"commandBytes"`
	Watched      bool   `json:"watched"`
}

type ConversationResult struct {
	Sequence uint64 `json:"sequence"`
	Stream   string `json:"stream,omitempty"`
	Code     int    `json:"code,omitempty"`
}

type ConversationIdentity struct {
	Identity
	Path string `json:"path"`
}

type conversationOutput struct {
	sync.Mutex
	out io.Writer
}

func (o *conversationOutput) frame(kind runnerwire.Kind, meta any, data []byte) error {
	o.Lock()
	defer o.Unlock()
	encoded, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return runnerwire.WriteFrame(o.out, runnerwire.Header{Kind: kind, Meta: encoded, Size: uint64(len(data))}, bytes.NewReader(data))
}

type conversationStream struct {
	out  *conversationOutput
	meta ConversationResult
}

func (w conversationStream) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n := min(len(data), 32<<10)
		if err := w.out.frame(runnerwire.File, w.meta, data[:n]); err != nil {
			return written, err
		}
		written += n
		data = data[n:]
	}
	return written, nil
}

// ServeConversation owns all framing; child output cannot impersonate metadata.
// The reader remains live during execution so controller EOF reaches the watched
// supervisor even if the authenticated SSH master outlives its caller.
func ServeConversation(ctx context.Context, stdin *os.File, stdout io.Writer) error {
	out := &conversationOutput{out: stdout}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err := out.frame(runnerwire.Hello, ConversationIdentity{Identity{Protocol, runtime.GOOS, runtime.GOARCH, runtime.GOOS == "linux"}, executable}, nil); err != nil {
		return err
	}
	type job struct {
		request ConversationRequest
		command string
		input   *os.File
	}
	jobs := make(chan job)
	readDone := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { _ = stdin.Close() })
	defer stop()
	go func() {
		var live *os.File
		defer func() {
			if live != nil {
				_ = live.Close()
			}
			close(jobs)
		}()
		reader := runnerwire.NewReader(stdin, 1<<40)
		var sequence uint64
		for {
			frame, err := reader.Next()
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				readDone <- err
				return
			}
			var req ConversationRequest
			if frame.Header.Kind != runnerwire.Request || json.Unmarshal(frame.Header.Meta, &req) != nil || req.Sequence != sequence+1 || req.CommandBytes <= 0 || req.CommandBytes > 64<<20 || uint64(req.CommandBytes) > frame.Header.Size {
				readDone <- errors.New("invalid conversation request")
				return
			}
			sequence = req.Sequence
			command := make([]byte, req.CommandBytes)
			if _, err := io.ReadFull(frame.Body, command); err != nil {
				readDone <- err
				return
			}
			if live != nil {
				_ = live.Close()
			}
			r, w, err := os.Pipe()
			if err != nil {
				readDone <- err
				return
			}
			live = w
			current := job{req, string(command), r}
			select {
			case jobs <- current:
			case <-ctx.Done():
				_ = r.Close()
				readDone <- context.Cause(ctx)
				return
			}
			_, err = io.CopyN(w, frame.Body, int64(frame.Header.Size)-req.CommandBytes)
			if err != nil {
				readDone <- err
				return
			}
			if !req.Watched {
				_ = w.Close()
			}
			// Next reads the lifetime immediately. A following request can wait
			// for the previous result, but is never executed concurrently.
		}
	}()
	var result error
	for current := range jobs {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", current.command)
		cmd.Stdin = current.input
		cmd.Stdout = conversationStream{out, ConversationResult{Sequence: current.request.Sequence, Stream: "stdout"}}
		cmd.Stderr = conversationStream{out, ConversationResult{Sequence: current.request.Sequence, Stream: "stderr"}}
		err := cmd.Run()
		_ = current.input.Close()
		code := 0
		if err != nil {
			code = failureCode
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() >= 0 {
				code = exit.ExitCode()
			}
		}
		if err := out.frame(runnerwire.Result, ConversationResult{Sequence: current.request.Sequence, Code: code}, nil); err != nil {
			result = errors.Join(result, err)
			_ = stdin.Close()
		}
	}
	return errors.Join(result, <-readDone)
}

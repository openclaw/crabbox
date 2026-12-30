package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/openclaw/crabbox/internal/remoteruntime"
	"github.com/openclaw/crabbox/internal/runner/runnerwire"
)

type nativeConversationKey struct{}
type nativeConversationRequestedKey struct{}

type nativeConversation struct {
	mu        sync.Mutex
	sequence  uint64
	input     *os.File
	reader    *runnerwire.Reader
	cmd       *exec.Cmd
	waitErr   error
	cancel    context.CancelFunc
	done      chan struct{}
	closed    chan struct{}
	once      sync.Once
	target    SSHTarget
	transport *sshTransportSession
}

func startNativeConversation(ctx context.Context, r *remoteNativeRuntime, command string) (*nativeConversation, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	profile := sshReadinessProfileForTarget(r.target)
	args := sshArgsWithOptions(r.target, command, profile.connectTimeout, profile.connectionAttempts)
	var transport *sshTransportSession
	if r.target.AuthSecret || r.target.SSHConfigFile != "" {
		transport, err = newSSHTransportSession(ctx, r.target, false)
		if err != nil {
			cancel()
			_ = reader.Close()
			_ = writer.Close()
			return nil, err
		}
		args = append(transport.commandPrefixWithOptions(profile.connectTimeout, profile.connectionAttempts), transport.host(), command)
	}
	started := false
	defer func() {
		if !started && transport != nil {
			_ = transport.Close()
		}
	}()
	cmd := sshCommandContext(lifetime, r.target, args...)
	cmd.Stdin = reader
	diagnostic := newSynchronizedBuffer(4096)
	cmd.Stderr = &diagnostic
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	s := &nativeConversation{input: writer, reader: runnerwire.NewReader(output, 32<<10), cmd: cmd, cancel: cancel, done: make(chan struct{}), closed: make(chan struct{}), target: r.target, transport: transport}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	_ = reader.Close()
	go func() { s.waitErr = cmd.Wait(); close(s.done) }()
	stop := context.AfterFunc(ctx, s.breakStream)
	defer stop()
	hello, err := s.reader.Next()
	if err == nil && (hello.Header.Kind != runnerwire.Hello || hello.Header.Size != 0) {
		err = errors.New("invalid runtime conversation hello")
	}
	if err == nil {
		var identity remoteruntime.ConversationIdentity
		decoder := json.NewDecoder(bytes.NewReader(hello.Header.Meta))
		decoder.DisallowUnknownFields()
		err = decoder.Decode(&identity)
		if err == nil {
			encoded, _ := json.Marshal(identity.Identity)
			err = validateNativeRuntimeIdentity(encoded, r.identity.Target.Arch)
		}
		if err == nil && (!path.IsAbs(identity.Path) || path.Base(identity.Path) != "crabbox" || path.Base(path.Dir(identity.Path)) != "crabbox-runtime-"+r.nonce || r.path != "" && identity.Path != r.path) {
			err = errors.New("runtime conversation executable mismatch")
		}
		if err == nil {
			r.path = identity.Path
		}
	}
	if err != nil {
		_ = s.Close()
		// Wait has finished, so the bounded SSH stderr buffer is complete.
		// Surface it the same way the workspace-owner control connection does.
		if text := strings.TrimSpace(redactSSHTransportDiagnostic(r.target, diagnostic.String())); text != "" {
			err = fmt.Errorf("%w: %s", err, text)
		}
		return nil, errors.Join(err, s.waitErr)
	}
	started = true
	return s, nil
}

func (s *nativeConversation) breakStream() {
	s.once.Do(func() {
		close(s.closed)
		_ = s.input.Close()
		go func() {
			select {
			case <-s.done:
			case <-time.After(15 * time.Second):
				s.cancel()
			}
		}()
	})
}

func (s *nativeRuntimeScope) prepareLifecycleOwner(ctx context.Context, target SSHTarget, stderr io.Writer, acquire func(context.Context, SSHTarget) (*workspaceOwner, error)) (context.Context, SSHTarget, *workspaceOwner, time.Duration, error) {
	start := time.Now()
	prepared, err := s.prepareCommandRuntime(ctx, &target, stderr)
	elapsed := time.Since(start)
	if err != nil {
		return ctx, target, nil, elapsed, err
	}
	owner, err := acquire(prepared, target)
	if err != nil {
		return ctx, target, owner, elapsed, err
	}
	if owner == nil {
		return ctx, target, nil, elapsed, errors.New("workspace owner acquisition returned no handle")
	}
	return contextWithWorkspaceOwner(owner.Context(), owner), target, owner, elapsed, nil
}

func (s *nativeConversation) usable() bool {
	select {
	case <-s.closed:
		return false
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *nativeConversation) Close() error {
	s.breakStream()
	defer s.cancel()
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
		s.cancel()
		<-s.done
	}
	if s.transport != nil {
		return s.transport.Close()
	}
	return nil
}

// A failed request is never replayed. Later nonce-bound recovery and owner
// cleanup may use their existing independent SSH transport.
func (s *nativeConversation) call(ctx context.Context, command string, input io.Reader, size int64, watched bool, stdout, stderr io.Writer, beforeDispatch ...func(context.Context) error) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if !s.usable() {
		return errors.New("runtime conversation ended")
	}
	if len(beforeDispatch) > 0 && beforeDispatch[0] != nil {
		if err := beforeDispatch[0](ctx); err != nil {
			return err
		}
	}
	stop := context.AfterFunc(ctx, s.breakStream)
	defer stop()
	s.sequence++
	meta, _ := json.Marshal(remoteruntime.ConversationRequest{Sequence: s.sequence, CommandBytes: int64(len(command)), Watched: watched})
	if input == nil {
		input = strings.NewReader("")
	}
	uploaded := make(chan error, 1)
	go func() {
		err := runnerwire.WriteFrame(s.input, runnerwire.Header{Kind: runnerwire.Request, Meta: meta, Size: uint64(int64(len(command)) + size)}, io.MultiReader(strings.NewReader(command), input))
		if err != nil {
			s.breakStream()
		}
		uploaded <- err
	}()
	confirmed := false
	defer func() {
		if !confirmed {
			s.breakStream()
		}
		err = errors.Join(err, <-uploaded)
	}()
	for err == nil {
		var frame runnerwire.Frame
		frame, err = s.reader.Next()
		if err != nil {
			break
		}
		var result remoteruntime.ConversationResult
		if json.Unmarshal(frame.Header.Meta, &result) != nil || result.Sequence != s.sequence {
			err = errors.New("runtime conversation sequence mismatch")
			break
		}
		if frame.Header.Kind == runnerwire.Result && frame.Header.Size == 0 {
			if result.Code < 0 || result.Code > 255 {
				err = errors.New("invalid runtime conversation exit code")
				break
			}
			confirmed = true
			if result.Code != 0 {
				return Exit(result.Code, "remote command failed")
			}
			return context.Cause(ctx)
		}
		if frame.Header.Kind != runnerwire.File || result.Stream != "stdout" && result.Stream != "stderr" {
			err = errors.New("invalid runtime conversation output")
			break
		}
		out := stdout
		if result.Stream == "stderr" {
			out = stderr
		}
		_, err = io.Copy(out, frame.Body)
	}
	s.breakStream()
	return errors.Join(err, context.Cause(ctx))
}

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

const workspaceOwnerSetupPrefix = "CRABBOX_OWNER_SETUP_V1 "

type workspaceOwnerSetupError struct {
	phase string
	cause error
}

func (e *workspaceOwnerSetupError) Error() string {
	if e.phase == "lease" {
		return "The command did not start because the lease ended during setup. Try again with a new lease."
	}
	if e.phase == "clock" {
		return "The command did not start because Crabbox could not read the remote system clock. Check the machine and try again."
	}
	if e.phase == "workspace" {
		return "prepare remote workdir failed; workload was not started"
	}
	return fmt.Sprintf("remote workspace owner setup failed (%s); workload was not started; check remote process-observation permissions and workspace-owner state", e.phase)
}

func (e *workspaceOwnerSetupError) Unwrap() error { return e.cause }

func workspaceOwnerReadinessError(err error, phase string) error {
	var setupErr *workspaceOwnerSetupError
	if errors.As(err, &setupErr) {
		return fmt.Errorf("%s: %w", phase, err)
	}
	return nil
}

// Attach only to the command execution, never staging, route probes, or cleanup.
// The returned finisher runs after both streams have stopped.
func workspaceOwnerSetupStreams(marker string, stdout, stderr io.Writer, started ...func()) (io.Writer, io.Writer, func(error) error) {
	if marker == "" {
		return stdout, stderr, func(err error) error { return err }
	}
	if stderr == nil {
		stderr = io.Discard
	}
	diagnostic := &workspaceOwnerSetupWriter{destination: stderr, marker: marker}
	if len(started) > 0 {
		diagnostic.onStarted = started[0]
	}
	if sameCommandStreamWriter(stdout, stderr) {
		stdout = workspaceOwnerSetupStdout{setup: diagnostic}
	}
	return stdout, diagnostic, func(err error) error {
		err = errors.Join(err, diagnostic.flush())
		if diagnostic.failure != "" {
			return &workspaceOwnerSetupError{phase: diagnostic.failure, cause: err}
		}
		return err
	}
}

// Only the current witness can report setup failure, and only before handing
// off to user code. Do not classify a workload's exit code or stderr as setup.
type workspaceOwnerSetupWriter struct {
	mu          sync.Mutex
	destination io.Writer
	marker      string
	pending     []byte
	started     bool
	onStarted   func()
	failure     string
}

// Separating stderr for protocol filtering must retain os/exec's guarantee
// that a shared stdout/stderr writer is never called concurrently.
type workspaceOwnerSetupStdout struct{ setup *workspaceOwnerSetupWriter }

func (w workspaceOwnerSetupStdout) Write(data []byte) (int, error) {
	w.setup.mu.Lock()
	defer w.setup.mu.Unlock()
	return w.setup.destination.Write(data)
}

func (w *workspaceOwnerSetupWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	length := len(data)
	for len(data) > 0 {
		if w.started {
			n, err := w.destination.Write(data)
			return length - len(data) + n, err
		}
		b := data[0]
		data = data[1:]
		w.pending = append(w.pending, b)
		if b == '\n' {
			line := string(bytes.TrimSuffix(w.pending, []byte{'\n'}))
			prefix := strings.LastIndex(line, w.marker)
			if prefix < 0 {
				prefix = 0
			}
			line = line[prefix:]
			matched := false
			if line == w.marker+" started" {
				w.started, matched = true, true
				if w.onStarted != nil {
					w.onStarted()
				}
			} else {
				for _, phase := range []string{"staging", "input", "identity", "registration", "handoff", "workspace", "lease", "clock"} {
					if line == w.marker+" failed "+phase {
						if w.failure == "" {
							w.failure = phase
						}
						matched = true
						break
					}
				}
			}
			if matched {
				w.pending = w.pending[:prefix]
				if err := w.flush(); err != nil {
					return length - len(data), err
				}
			} else if err := w.flush(); err != nil {
				return length - len(data), err
			}
		} else if len(w.pending) >= 160 {
			keep := 0
			if index := bytes.LastIndex(w.pending, []byte(w.marker)); index >= 0 {
				keep = len(w.pending) - index
			} else {
				for n := 1; n < len(w.marker) && n <= len(w.pending); n++ {
					if bytes.Equal(w.pending[len(w.pending)-n:], []byte(w.marker[:n])) {
						keep = n
					}
				}
			}
			if keep >= 160 {
				keep = 0
			}
			suffix := bytes.Clone(w.pending[len(w.pending)-keep:])
			w.pending = w.pending[:len(w.pending)-keep]
			if err := w.flush(); err != nil {
				return length - len(data), err
			}
			w.pending = suffix
		}
	}
	return length, nil
}

func (w *workspaceOwnerSetupWriter) flush() error {
	if len(w.pending) == 0 {
		return nil
	}
	n, err := w.destination.Write(w.pending)
	if err == nil && n != len(w.pending) {
		err = io.ErrShortWrite
	}
	w.pending = w.pending[:0]
	return err
}

func commandWithStartupMarker(target SSHTarget, command, marker string) string {
	if isWindowsNativeTarget(target) {
		return "$marker = [Text.Encoding]::UTF8.GetBytes(" + psQuote(marker+" started\n") + "); [Console]::OpenStandardError().Write($marker, 0, $marker.Length); " + command
	}
	return "printf '%s\\n' " + shellQuote(marker+" started") + " >&2 || exit 74; " + command
}

func commandWithStartup(target SSHTarget, command string, startup sshCommandStartup) string {
	if startup.marker == "" {
		return command
	}
	command = commandWithStartupMarker(target, command, startup.marker)
	if startup.expires.IsZero() {
		return command
	}
	if isWindowsNativeTarget(target) {
		return "if ([DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds() -ge " + strconv.FormatInt(startup.expires.UnixMilli(), 10) + ") { $failure = [Text.Encoding]::UTF8.GetBytes(" + psQuote(startup.marker+" failed lease\n") + "); [Console]::OpenStandardError().Write($failure, 0, $failure.Length); exit 7 }; " + command
	}
	return "cbx_start_now=$(/bin/date +%s 2>/dev/null || /usr/bin/date +%s 2>/dev/null) || { printf '%s\\n' " + shellQuote(startup.marker+" failed clock") + " >&2; exit 7; }; case $cbx_start_now in ''|*[!0-9]*) printf '%s\\n' " + shellQuote(startup.marker+" failed clock") + " >&2; exit 7;; esac; [ \"$cbx_start_now\" -lt " + strconv.FormatInt(startup.expires.Unix(), 10) + " ] || { printf '%s\\n' " + shellQuote(startup.marker+" failed lease") + " >&2; exit 7; }; unset cbx_start_now; " + command
}

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type workspaceOwnerShortWriter struct {
	calls, failAt int
	err           error
}

func (w *workspaceOwnerShortWriter) Write(data []byte) (int, error) {
	w.calls++
	if w.calls == w.failAt {
		return len(data) - 1, w.err
	}
	return len(data), nil
}

func TestWorkspaceOwnerSetupDiagnosticPreservesWriteFailures(t *testing.T) {
	for _, test := range []struct {
		name, prefix, input string
		finishOnly          bool
	}{
		{name: "line-flush", input: "ordinary setup output\n"},
		{name: "buffer-flush", input: strings.Repeat("x", 160)},
		{name: "passthrough", prefix: strings.Repeat("x", 160), input: "more output"},
		{name: "passthrough-newline", prefix: strings.Repeat("x", 160), input: "more output\n"},
		{name: "trailing-partial", input: "ordinary partial output", finishOnly: true},
	} {
		for _, writerErr := range []error{nil, io.ErrClosedPipe} {
			t.Run(fmt.Sprintf("%s/error=%v", test.name, writerErr), func(t *testing.T) {
				destination := &workspaceOwnerShortWriter{failAt: 1, err: writerErr}
				_, stderr, finish := workspaceOwnerSetupStreams("test-marker", io.Discard, destination)
				if test.prefix != "" {
					destination.failAt = 2
					if _, err := io.WriteString(stderr, test.prefix); err != nil {
						t.Fatal(err)
					}
				}
				_, err := io.WriteString(stderr, test.input)
				if test.finishOnly && err != nil {
					t.Fatalf("partial line should be buffered: %v", err)
				}
				err = finish(err)
				want := writerErr
				if want == nil {
					want = io.ErrShortWrite
				}
				if !errors.Is(err, want) {
					t.Fatalf("forwarding error=%v, want %v", err, want)
				}
				if destination.calls != destination.failAt {
					t.Fatalf("failed output replayed: calls=%d", destination.calls)
				}
			})
		}
	}
}

func TestWorkspaceOwnerSetupFailureDoesNotRetrySSHPort(t *testing.T) {
	err := &workspaceOwnerSetupError{phase: "handoff", cause: Exit(255, "connection closed")}
	if shouldRetrySSHPort(err) {
		t.Fatal("proven setup failure was retried as transport failure")
	}
}

func TestWorkspaceOwnerSetupDiagnosticFraming(t *testing.T) {
	marker := workspaceOwnerSetupPrefix + strings.Repeat("1", 32)
	failure := marker + " failed registration\n"
	started := marker + " started\n"
	for _, test := range []struct {
		name, input, output, phase string
	}{
		{"setup", failure, "", "registration"},
		{"lease", marker + " failed lease\n", "", "lease"},
		{"clock", marker + " failed clock\n", "", "clock"},
		{"first-failure", failure + marker + " failed handoff\n", "", "registration"},
		{"workload", started + failure, failure, ""},
		{"silent-start", started, "", ""},
		{"other-invocation", workspaceOwnerSetupPrefix + "other failed registration\n", workspaceOwnerSetupPrefix + "other failed registration\n", ""},
		{"partial", strings.TrimSuffix(failure, "\n"), strings.TrimSuffix(failure, "\n"), ""},
		{"embedded", "warning: " + failure, "warning: ", "registration"},
		{"unterminated-start", "loading" + started, "loading", ""},
		{"unterminated-long", strings.Repeat("x", 1024*1024) + marker + " failed lease\n", strings.Repeat("x", 1024*1024), "lease"},
		{"unknown-phase", marker + " failed arbitrary-output\n", marker + " failed arbitrary-output\n", ""},
		{"bounded", strings.Repeat("x", 1024*1024) + "\n" + failure, strings.Repeat("x", 1024*1024) + "\n", "registration"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, chunkSize := range []int{1, 17, 4096} {
				var out bytes.Buffer
				starts := 0
				writer := workspaceOwnerSetupWriter{destination: &out, marker: marker, onStarted: func() { starts++ }}
				data := []byte(test.input)
				for len(data) > 0 {
					n := min(chunkSize, len(data))
					if count, err := writer.Write(data[:n]); err != nil || count != n {
						t.Fatalf("write count=%d err=%v", count, err)
					}
					if len(writer.pending) >= 160 {
						t.Fatal("diagnostic parser exceeded its buffer bound")
					}
					data = data[n:]
				}
				if err := writer.flush(); err != nil {
					t.Fatal(err)
				}
				if (starts == 1) != strings.Contains(test.input, started) {
					t.Fatalf("startup notification count=%d", starts)
				}
				if out.String() != test.output || writer.failure != test.phase {
					t.Fatalf("chunk=%d output-bytes=%d phase=%q", chunkSize, out.Len(), writer.failure)
				}
			}
		})
	}
}

func TestWindowsCommandStartupPreservesScope(t *testing.T) {
	shell, err := exec.LookPath("powershell.exe")
	if err != nil {
		shell, err = exec.LookPath("pwsh")
	}
	if err != nil {
		t.Skip("PowerShell unavailable")
	}
	target := SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}
	for _, preset := range []bool{false, true} {
		t.Run(fmt.Sprint(preset), func(t *testing.T) {
			startup := sshCommandStartup{marker: workspaceOwnerSetupPrefix + "scope", expires: time.Now().Add(time.Minute)}
			prefix := "Remove-Variable marker -ErrorAction SilentlyContinue; "
			if preset {
				prefix = "$marker = 'keep'; "
			}
			body := `if (-not (Get-Variable marker -ErrorAction SilentlyContinue)) { $marker = 'mine' }; [Console]::Out.Write([string]$marker)`
			var out, diagnostic bytes.Buffer
			cmd := exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", prefix+commandWithStartup(target, body, startup))
			cmd.Stdout, cmd.Stderr = &out, &diagnostic
			want := "mine"
			if preset {
				want = "keep"
			}
			if err := cmd.Run(); err != nil || out.String() != want || diagnostic.String() != startup.marker+" started\n" {
				t.Fatalf("scope changed: output=%q diagnostic=%q error=%v", out.String(), diagnostic.String(), err)
			}
		})
	}
	startup := sshCommandStartup{marker: workspaceOwnerSetupPrefix + "expired", expires: time.Now().Add(-time.Second)}
	var out, diagnostic bytes.Buffer
	cmd := exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", commandWithStartup(target, "[Console]::Out.Write('unexpected')", startup))
	cmd.Stdout, cmd.Stderr = &out, &diagnostic
	err = cmd.Run()
	if exitCode(err) != 7 || out.Len() != 0 || diagnostic.String() != startup.marker+" failed lease\n" {
		t.Fatalf("refusal changed: output=%q diagnostic=%q error=%v", out.String(), diagnostic.String(), err)
	}
}

func TestCommandStartupExpiry(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("POSIX shell unavailable")
	}
	for _, expired := range []bool{true, false} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "executed")
			expires := time.Now().Add(2 * time.Second).Truncate(time.Second)
			if expired {
				expires = time.Now().Add(-time.Second)
			}
			startup := sshCommandStartup{marker: workspaceOwnerSetupPrefix + "fixture", expires: expires}
			command := commandWithStartup(SSHTarget{TargetOS: targetLinux}, "sleep 2; printf done > "+shellQuote(file), startup)
			var output bytes.Buffer
			starts := 0
			out, diagnostic, finish := workspaceOwnerSetupStreams(startup.marker, &output, &output, func() { starts++ })
			cmd := exec.Command("sh", "-c", command)
			cmd.Stdout, cmd.Stderr = out, diagnostic
			err := finish(cmd.Run())
			data, readErr := os.ReadFile(file)
			if expired {
				var setup *workspaceOwnerSetupError
				if !errors.As(err, &setup) || setup.phase != "lease" || starts != 0 || !os.IsNotExist(readErr) {
					t.Fatalf("expired command ran: starts=%d file=%q error=%v", starts, data, err)
				}
			} else if err != nil || starts != 1 || string(data) != "done" || time.Now().Before(expires) {
				t.Fatalf("started command did not outlive expiry: starts=%d file=%q error=%v", starts, data, err)
			}
		})
	}
}

func TestCommandStartupAfterEnvironment(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("Bash unavailable")
	}
	root := t.TempDir()
	env := filepath.Join(root, "environment")
	file := filepath.Join(root, "executed")
	if err := os.WriteFile(env, []byte("sleep 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	startup := sshCommandStartup{marker: workspaceOwnerSetupPrefix + "environment", expires: time.Now().Add(time.Second)}
	command := remoteCommandWithEnvFiles(root, nil, []string{env}, []string{"sh", "-c", "printf done > " + shellQuote(file)}, startup)
	var output bytes.Buffer
	starts := 0
	out, diagnostic, finish := workspaceOwnerSetupStreams(startup.marker, &output, &output, func() { starts++ })
	cmd := exec.Command("sh", "-c", command)
	cmd.Stdout, cmd.Stderr = out, diagnostic
	err := finish(cmd.Run())
	var setup *workspaceOwnerSetupError
	if _, statErr := os.Stat(file); !os.IsNotExist(statErr) || !errors.As(err, &setup) || setup.phase != "lease" || starts != 0 {
		t.Fatalf("setup crossed expiry: starts=%d output=%q error=%v", starts, output.String(), err)
	}
}

func TestCommandStartupPreservesRestrictedPath(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("POSIX shell unavailable")
	}
	path := t.TempDir()
	startup := sshCommandStartup{marker: workspaceOwnerSetupPrefix + "restricted-path", expires: time.Now().Add(time.Minute)}
	command := "PATH=" + shellQuote(path) + "; cbx_start_now=keep; export PATH cbx_start_now; " + commandWithStartup(SSHTarget{TargetOS: targetLinux}, `/bin/true && printf '%s|%s' "$PATH" "$cbx_start_now"`, startup)
	var output, diagnostic bytes.Buffer
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Stdout, cmd.Stderr = &output, &diagnostic
	if err := cmd.Run(); err != nil || output.String() != path+"|keep" {
		t.Fatalf("restricted PATH changed or blocked workload: output=%q error=%v diagnostic=%q", output.String(), err, diagnostic.String())
	}
}

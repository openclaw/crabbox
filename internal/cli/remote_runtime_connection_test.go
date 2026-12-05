package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNativeRuntimeConnectionProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH process fixture")
	}
	for _, route := range []string{"posix", "metadata"} {
		t.Run(route, func(t *testing.T) {
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			writeExecutable(t, filepath.Join(dir, "ssh"), `#!/bin/sh
for arg do
  case "$arg" in
    ConnectTimeout=*) timeout=${arg#*=} ;;
    ConnectionAttempts=*) attempts=${arg#*=} ;;
  esac
done
if [ "$timeout" != 5 ] || [ "$attempts" != 1 ]; then
  echo 'fixture: readiness connection budget was shortened' >&2
  exit 255
fi
printf native-ready
`)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			r := remoteNativeRuntime{target: SSHTarget{Host: "example.invalid", Port: "22", TargetOS: targetLinux, NoControlMaster: true}}
			var output strings.Builder
			var err error
			if route == "metadata" {
				err = r.runMetadata(t.Context(), []string{"identity"}, &output)
			} else {
				err = r.runPOSIX(t.Context(), "true", &output)
			}
			if err != nil || output.String() != "native-ready" {
				t.Fatalf("native setup: output=%q err=%v", output.String(), err)
			}
		})
	}
}

func TestNativeRuntimeFailureDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH process fixture")
	}
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	calls := filepath.Join(dir, "calls")
	writeExecutable(t, filepath.Join(dir, "ssh"), "#!/bin/sh\necho call >> "+shellQuote(calls)+`
printf 'Connection timed out; token=fixture-token; fixture-private\n' >&2
exit 255
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := remoteNativeRuntime{target: SSHTarget{Host: "example.invalid", Port: "22", TargetOS: targetLinux, NoControlMaster: true, DiagnosticSecrets: []string{"fixture-private"}}}
	err := r.runPOSIX(t.Context(), "true", io.Discard)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 255 || !strings.Contains(err.Error(), "Connection timed out") {
		t.Fatalf("missing transport error or diagnostic: %v", err)
	}
	if strings.Contains(err.Error(), "fixture-token") || strings.Contains(err.Error(), "fixture-private") {
		t.Fatalf("unredacted diagnostic: %v", err)
	}
	data, readErr := os.ReadFile(calls)
	if readErr != nil || string(data) != "call\n" {
		t.Fatalf("ambiguous failure was replayed: calls=%q err=%v", data, readErr)
	}
	writeExecutable(t, filepath.Join(dir, "ssh"), "#!/bin/sh\nhead -c 16384 /dev/zero | tr '\\000' x >&2\nexit 255\n")
	err = r.runPOSIX(t.Context(), "true", io.Discard)
	if err == nil || len(err.Error()) > 5000 || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("unbounded diagnostics: %v", err)
	}
	writeExecutable(t, filepath.Join(dir, "ssh"), "#!/bin/sh\nexec sleep 30\n")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = r.runPOSIX(ctx, "true", io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("caller deadline was not preserved: elapsed=%s err=%v", time.Since(start), err)
	}
}

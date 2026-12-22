package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openclaw/crabbox/internal/runner"
	"github.com/openclaw/crabbox/internal/runner/runnerwire"
	"github.com/openclaw/crabbox/internal/runtimeartifact"
)

type rejectTimingJSONWriter struct {
	bytes.Buffer
	rejected bool
}

func (writer *rejectTimingJSONWriter) WriteTimingReport(TimingReport) error {
	writer.rejected = true
	return errors.New("timing JSON sink unavailable")
}

type terminalOrderTimingWriter struct {
	bytes.Buffer
	mu     *sync.Mutex
	events *[]string
}

func (writer *terminalOrderTimingWriter) WriteTimingReport(report TimingReport) error {
	writer.mu.Lock()
	*writer.events = append(*writer.events, "timing")
	writer.mu.Unlock()
	return encodeTimingJSON(&writer.Buffer, report)
}

func assertNoReceiptArtifact(t *testing.T, artifacts []runArtifact) {
	t.Helper()
	for _, artifact := range artifacts {
		if artifact.Kind == "receipt" {
			t.Fatalf("timing contains receipt before persistence: %#v", artifacts)
		}
	}
}

func writeRunTestAttestKey(t *testing.T, path string, key ed25519.PrivateKey) {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func installRunTestTransportMarkers(t *testing.T, dir, markerPath string) {
	t.Helper()
	for _, name := range []string{"ssh", "rsync", "scp", "tar"} {
		path := filepath.Join(dir, name)
		script := "#!/bin/sh\nprintf '%s\\n' \"$0\" >> \"$CRABBOX_TRANSPORT_MARKER\"\nexit 99\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_TRANSPORT_MARKER", markerPath)
}

func init() {
	RegisterProvider(windowsEnvHelperTestProvider{})
	RegisterProvider(runEnvProfileTestProvider{})
	RegisterProvider(runReadyPoolPreflightTestProvider{})
	RegisterProvider(runPrepareTestProvider{})
	RegisterProvider(runModuleRuntimeTestProvider{})
	RegisterProvider(runArchiveSyncPreflightTestProvider{})
}

type warmupFailureReleaseBackend struct {
	releases int
	resolves int
}

type ownershipChangedReleaseBackend struct {
	*warmupFailureReleaseBackend
}

func (b *ownershipChangedReleaseBackend) RefreshReleaseLeaseTarget(context.Context, LeaseTarget) (LeaseTarget, error) {
	return LeaseTarget{}, ErrReleaseLeaseOwnershipChanged
}

func (b *ownershipChangedReleaseBackend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

func (b *warmupFailureReleaseBackend) Spec() ProviderSpec {
	return ProviderSpec{Name: "warmup-release-test"}
}
func (b *warmupFailureReleaseBackend) Acquire(context.Context, AcquireRequest) (LeaseTarget, error) {
	return LeaseTarget{}, nil
}
func (b *warmupFailureReleaseBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	b.resolves++
	return LeaseTarget{}, nil
}
func (b *warmupFailureReleaseBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	return nil, nil
}
func (b *warmupFailureReleaseBackend) ReleaseLease(context.Context, ReleaseLeaseRequest) error {
	b.releases++
	return nil
}
func (b *warmupFailureReleaseBackend) Touch(context.Context, TouchRequest) (Server, error) {
	return Server{}, nil
}

func TestWarmupFailureLeavesAcknowledgedLeaseForControllerReleaseGate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // standalone cleanup stops egress daemons; keep lock files out of the real state dir
	backend := &warmupFailureReleaseBackend{}
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	lease := LeaseTarget{LeaseID: "cbx_abcdef123456"}
	app.releaseWarmupLeaseAfterFailure(context.Background(), backend, defaultConfig(), lease, true)
	if backend.releases != 0 {
		t.Fatalf("controller-owned cleanup released provider directly: %d", backend.releases)
	}
	app.releaseWarmupLeaseAfterFailure(context.Background(), backend, defaultConfig(), lease, false)
	if backend.releases != 1 {
		t.Fatalf("standalone warmup cleanup releases=%d", backend.releases)
	}
	if backend.resolves != 0 {
		t.Fatalf("standalone warmup cleanup resolves=%d, want no implicit preparation", backend.resolves)
	}
}

func TestReleaseBackendLeaseStopsBeforeCleanupAfterOwnershipChange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // same release path; only the ownership-change early return keeps it off the state dir
	base := &warmupFailureReleaseBackend{}
	backend := &ownershipChangedReleaseBackend{warmupFailureReleaseBackend: base}
	lease := LeaseTarget{LeaseID: "cbx_abcdef123456", SSH: SSHTarget{Host: "192.0.2.70"}}
	err := (App{Stdout: io.Discard, Stderr: io.Discard}).releaseBackendLeaseBestEffort(context.Background(), backend, defaultConfig(), lease)
	if !errors.Is(err, ErrReleaseLeaseOwnershipChanged) {
		t.Fatalf("err=%v, want ownership-change sentinel", err)
	}
	if base.releases != 0 {
		t.Fatalf("releases=%d, want no cleanup or release after ownership change", base.releases)
	}
}

func TestReleaseBackendLeaseBestEffortCleansMediatedEgressBeforeRelease(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	logPath := installRecordingSSH(t, dir)
	runEnvProfileTestReleaseHook = func() error {
		assertSSHLogContains(t, logPath, remoteStopEgressClientCommand())
		return nil
	}
	runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
		if !req.DeferProviderCleanupObservation {
			return errors.New("automatic release did not defer provider cleanup observation")
		}
		return nil
	}
	t.Cleanup(func() {
		runEnvProfileTestReleaseHook = nil
		runEnvProfileTestReleaseRequestHook = nil
	})

	backend := runEnvProfileTestBackend{spec: runEnvProfileTestProvider{}.Spec()}
	lease := LeaseTarget{
		Server:  Server{Provider: "run-env-profile-test"},
		SSH:     SSHTarget{User: "crabbox", Host: "127.0.0.1", Port: "22", TargetOS: targetLinux},
		LeaseID: "cbx_env_profile_test",
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).releaseBackendLeaseBestEffort(context.Background(), backend, defaultConfig(), lease)
	if err != nil {
		t.Fatalf("releaseBackendLeaseBestEffort error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	assertSSHLogContains(t, logPath, remoteStopEgressClientCommand())
}

func TestReleaseCoordinatorLeaseHonorsCancellationDuringBackoff(t *testing.T) {
	// Prove cancel is observed during the inter-attempt backoff, not only at
	// the next release attempt. The coordinator always fails so release enters the sleep.
	var (
		mu    sync.Mutex
		calls int
		first = make(chan struct{})
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/release") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "bad", http.StatusNotFound)
			return
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(first)
		}
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	client := &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- releaseCoordinatorLease(ctx, client, "cbx_123", "aws")
	}()

	select {
	case <-first:
		// First failed release completed and the retry sleep is next.
	case err := <-errCh:
		t.Fatalf("releaseCoordinatorLease returned before backoff: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("releaseCoordinatorLease did not reach the backoff")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("releaseCoordinatorLease returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("releaseCoordinatorLease did not return within 3s after cancel; still blocked on bare sleep")
	}

	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("release attempts=%d, want 1 (no retries after cancel)", calls)
	}
}

func TestStopCleansMediatedEgressBeforeRelease(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	logPath := installRecordingSSH(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	for _, id := range []string{"friendly-slug", "cbx_env_profile_test"} {
		_, pidPath, err := egressDaemonPaths(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pidPath, []byte("99999999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runEnvProfileTestReleaseHook = func() error {
		assertSSHLogContains(t, logPath, remoteStopEgressClientCommand())
		return nil
	}
	runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
		if req.DeferProviderCleanupObservation {
			return errors.New("explicit stop deferred provider cleanup observation")
		}
		return nil
	}
	t.Cleanup(func() {
		runEnvProfileTestReleaseHook = nil
		runEnvProfileTestReleaseRequestHook = nil
	})

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).stop(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--id", "friendly-slug",
	})
	if err != nil {
		t.Fatalf("stop error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	assertSSHLogContains(t, logPath, remoteStopEgressClientCommand())
	for _, id := range []string{"friendly-slug", "cbx_env_profile_test"} {
		_, pidPath, err := egressDaemonPaths(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
			t.Fatalf("egress pid path for %s still exists: %v", id, err)
		}
	}
}

func TestStopDefersUnsafeLocalConnectionCleanupUntilRelease(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	logPath := installRecordingSSH(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	leaseID := "cbx_env_profile_test"
	requestedID := "friendly-slug"
	pidPaths := map[string]string{}
	for _, id := range []string{requestedID, leaseID} {
		_, pidPath, err := egressDaemonPaths(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(pidPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pidPath, []byte("99999999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		pidPaths[id] = pidPath
	}
	runEnvProfileTestConnectionCleanupSafe = false
	t.Cleanup(func() { runEnvProfileTestConnectionCleanupSafe = true })
	runEnvProfileTestReleaseHook = func() error {
		assertSSHLogContains(t, logPath, remoteStopEgressClientCommand())
		for id, pidPath := range pidPaths {
			if _, err := os.Stat(pidPath); err != nil {
				return fmt.Errorf("local connection cleanup for %s ran before guarded release", id)
			}
		}
		return nil
	}
	t.Cleanup(func() { runEnvProfileTestReleaseHook = nil })

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).stop(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--id", requestedID,
	})
	if err != nil {
		t.Fatalf("stop error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	for id, pidPath := range pidPaths {
		if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
			t.Fatalf("egress pid path for %s still exists after release: %v", id, err)
		}
	}
}

// Handlers see decoded commands without depending on the recorder's shell layout.
func installRecordingSSH(t *testing.T, dir string, commandHandlers ...string) string {
	t.Helper()
	logPath := filepath.Join(dir, "ssh.log")
	sshPath := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\n" + recordLegacyBashProbeShell(t, logPath+".prerequisites") + `cmd=""
for arg do cmd="$arg"; done
decoded=""
case "$cmd" in
  *'payload_b64="'*'"; decoded=; if command -v base64'*)
    payload_b64=${cmd#*'payload_b64="'}
    payload_b64=${payload_b64%%'"; decoded=; if command -v base64'*}
    decoded=$(printf %s "$payload_b64" | /usr/bin/base64 --decode 2>/dev/null) ||
      decoded=$(printf %s "$payload_b64" | /usr/bin/base64 -d 2>/dev/null) ||
      decoded=$(printf %s "$payload_b64" | /usr/bin/base64 -D 2>/dev/null) || decoded=""
    ;;
esac
printf '%s\n%s\n---\n' "$cmd" "$decoded" >> "$CRABBOX_FAKE_SSH_LOG"
match=$cmd
if [ -n "$decoded" ]; then match=$decoded; fi
` + strings.Join(commandHandlers, "\n") + `
if [ -n "${CRABBOX_FAKE_SSH_FILESYSTEM_PATH:-}" ]; then
  case "$match" in
    *"uname -m"*|*"/tmp/crabbox-runtime-"*)
      case "$match" in
        *"__filesystem"*)
          /usr/bin/tee "$CRABBOX_FAKE_SSH_FILESYSTEM_REQUEST" | PATH="$CRABBOX_FAKE_SSH_FILESYSTEM_PATH" /bin/sh -c "$match"
          ;;
        *) PATH="$CRABBOX_FAKE_SSH_FILESYSTEM_PATH" /bin/sh -c "$match" ;;
      esac
      exit $?
      ;;
  esac
fi
case "$match" in
  *"protocol_action='acquire'"*) printf ACQUIRED; exit 0 ;;
  *"protocol_action='renew'"*) printf RENEWED; exit 0 ;;
  *"protocol_action='inspect'"*) printf OWNED; exit 0 ;;
  *"protocol_action='release'"*) printf RELEASED; exit 0 ;;
esac
if [ -n "${CRABBOX_FAKE_SSH_STDIN_LOG:-}" ]; then
  /bin/cat >> "$CRABBOX_FAKE_SSH_STDIN_LOG" || true
else
  /bin/cat >/dev/null || true
fi
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	return logPath
}

func installWorkspaceOwnerAwareSSH(t *testing.T, sshPath, commandScript string) {
	t.Helper()
	commandPath := filepath.Join(filepath.Dir(sshPath), "ssh-command")
	if err := os.WriteFile(commandPath, []byte(commandScript), 0o755); err != nil {
		t.Fatal(err)
	}
	wrapper := `#!/bin/sh
# Configuration queries must never enter the simulated remote-command path.
for arg do
  if [ "$arg" = -G ]; then exec /usr/bin/ssh "$@"; fi
done
cmd=""
for arg do cmd="$arg"; done
current=$cmd
decode_depth=0
while [ "$decode_depth" -lt 8 ]; do
  case "$current" in
    *'payload_b64="'*'"; decoded=; if command -v base64'*)
      payload_b64=${current#*'payload_b64="'}
      payload_b64=${payload_b64%%'"; decoded=; if command -v base64'*}
      ;;
    *'payload_b64=$(cat)'*)
      payload_b64=$(/bin/cat) || exit 74
      ;;
    *) break ;;
  esac
  current=$(printf %s "$payload_b64" | /usr/bin/base64 --decode 2>/dev/null) ||
    current=$(printf %s "$payload_b64" | /usr/bin/base64 -d 2>/dev/null) ||
    current=$(printf %s "$payload_b64" | /usr/bin/base64 -D 2>/dev/null) || break
  decode_depth=$((decode_depth + 1))
done
case "$current" in
  *"protocol_action='acquire'"*) printf ACQUIRED; exit 0 ;;
  *"protocol_action='renew'"*) printf RENEWED; exit 0 ;;
  *"protocol_action='inspect'"*)
    case "${CRABBOX_FAKE_OWNER_INSPECT:-}" in
      CHILD|AMBIGUOUS) printf %s "$CRABBOX_FAKE_OWNER_INSPECT" ;;
      *) if [ -e "$(dirname "$0")/owner-child" ]; then printf CHILD; else printf OWNED; fi ;;
    esac
    exit 0
    ;;
  *"protocol_action='release'"*) printf RELEASED; exit 0 ;;
  *"rsync-stop."*"phase_live="*) : > "$(dirname "$0")/owner-child"; printf '123\n'; exit 0 ;;
  *'touch "$HOME/.crabbox/workspace-owners/'*"rsync-stop."*) rm -f "$(dirname "$0")/owner-child"; exit 0 ;;
  *"kill -0"*"exit=unknown"*) printf 'exit=unknown\nno marker written\n'; exit 0 ;;
esac
case "$current" in
  *'CRABBOX_OWNER_SETUP_V1 '*' started'*)
    marker=${current#*'CRABBOX_OWNER_SETUP_V1 '}
    marker=$(printf '%.32s' "$marker")
    test -n "$CRABBOX_FAKE_NO_START" || printf 'CRABBOX_OWNER_SETUP_V1 %s started\n' "$marker" >&2
    ;;
esac
exec "$(dirname "$0")/ssh-command" "$current"
`
	if err := os.WriteFile(sshPath, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceOwnerSSHFixtureConfigQueryDoesNotExecuteRemoteCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH fixture")
	}
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	marker := filepath.Join(dir, "remote-command-executed")
	sshPath := filepath.Join(dir, "ssh")
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nprintf unexpected > "+shellQuote(marker)+"\nexit 99\n")
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("Host fixture\n  HostName 127.0.0.1\n  User fixture\n  Port 2222\n  IdentityFile none\n  IdentityAgent none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(sshPath, "-G", "-F", config, "--", "fixture", "rsync --server").CombinedOutput()
	if err != nil || !strings.Contains(string(output), "hostname 127.0.0.1") || !strings.Contains(string(output), "port 2222") {
		t.Fatalf("fixture config query failed: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("configuration query executed remote command: %v", err)
	}
}

func assertSSHLogContains(t *testing.T, logPath, want string) {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("ssh log missing %q:\n%s", want, data)
	}
}

func TestRunExposeOnExistingManagedLeaseDiagnostic(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	const leaseID = "cbx_abcdef123456"
	var leaseReads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/leases/"+leaseID:
			leaseReads.Add(1)
			http.Error(w, "expose run reached coordinator", http.StatusNotFound)
		default:
			t.Errorf("unexpected coordinator request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).Run(context.Background(), []string{
		"run", "--provider", "run-ready-pool-preflight-test", "--id", leaseID,
		"--expose", "8080", "--no-sync", "--no-hydrate", "--", "true",
	})
	var httpErr CoordinatorHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound || !strings.Contains(httpErr.Message, "expose run reached coordinator") {
		t.Fatalf("run error=%v, want coordinator lookup failure; stderr=%s", err, stderr.String())
	}
	if got := leaseReads.Load(); got != 1 {
		t.Fatalf("lease reads=%d, want 1 after the warning", got)
	}
	for _, want := range []string{"warning: --expose", leaseID, "port declarations are unchanged", "crabbox tunnel --id"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr missing %q: %s", want, stderr.String())
		}
	}
}

func TestRunCommandInjectsReservedMetadataAcrossSSHCommandModes(t *testing.T) {
	tests := []struct {
		name string
		args func(string) []string
	}{
		{name: "argv", args: func(string) []string { return []string{"--", "env"} }},
		{name: "shell", args: func(string) []string { return []string{"--shell", "--", "env | sort"} }},
		{name: "script", args: func(script string) []string { return []string{"--script", script} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			logPath := installRecordingSSH(t, dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
			t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
			t.Setenv(runEnvLeaseID, "ambient-lease")
			t.Setenv(runEnvRunID, "ambient-run")
			t.Setenv(runEnvSlug, "ambient-slug")

			profile := filepath.Join(dir, "env.profile")
			if err := os.WriteFile(profile, []byte("CRABBOX_LEASE_ID=profile-lease\nCRABBOX_RUN_ID=profile-run\nCRABBOX_SLUG=profile-slug\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(dir, "proof.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\nenv | sort\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{
				"--provider", "run-env-profile-test",
				"--no-sync",
				"--allow-env", strings.Join(reservedRunEnvNames, ","),
				"--env-from-profile", profile,
			}
			args = append(args, tt.args(script)...)
			var stdout, stderr bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), args); err != nil {
				t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			logText := string(data)
			if !strings.Contains(logText, "CRABBOX_LEASE_ID='cbx_env_profile_test'") {
				t.Fatalf("lease metadata missing from SSH command:\n%s", logText)
			}
			if !strings.Contains(logText, "CRABBOX_SLUG=''") {
				t.Fatalf("empty slug metadata missing from SSH command:\n%s", logText)
			}
			runIDMatch := regexp.MustCompile(`CRABBOX_RUN_ID='(run_[a-f0-9]{32})'`).FindStringSubmatch(logText)
			if len(runIDMatch) != 2 {
				t.Fatalf("CLI-generated run metadata missing from SSH command:\n%s", logText)
			}
			if !strings.Contains(stderr.String(), "run="+runIDMatch[1]) {
				t.Fatalf("reported run ID differs from command metadata: run=%s stderr=%s", runIDMatch[1], stderr.String())
			}
			for _, forbidden := range []string{"ambient-lease", "ambient-run", "ambient-slug", "profile-lease", "profile-run", "profile-slug"} {
				if strings.Contains(logText, forbidden) {
					t.Fatalf("reserved metadata override %q reached SSH command:\n%s", forbidden, logText)
				}
			}
		})
	}
}

func TestRunCommandRetriesIdempotentRemoteWorkdirCreation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	mkdirCallsPath := filepath.Join(dir, "mkdir-calls")
	firstMkdirPath := filepath.Join(dir, "first-mkdir")
	mkdirCommandPath := filepath.Join(dir, "mkdir-command")
	script := `#!/bin/sh
remote=""
for arg do remote="$arg"; done
case "$remote" in
  "mkdir -p "*|\(umask\ *mkdir\ -p*)
    if [ ! -e "$CRABBOX_FAKE_SSH_MKDIR_COMMAND" ]; then
      printf '%s\n' "$remote" > "$CRABBOX_FAKE_SSH_MKDIR_COMMAND"
    fi
    mkdir_command=$(/bin/cat "$CRABBOX_FAKE_SSH_MKDIR_COMMAND")
    if [ "$remote" = "$mkdir_command" ]; then
      printf 'call\n' >> "$CRABBOX_FAKE_SSH_MKDIR_CALLS"
      if [ ! -e "$CRABBOX_FAKE_SSH_FIRST_MKDIR" ]; then
        : > "$CRABBOX_FAKE_SSH_FIRST_MKDIR"
        exit 255
      fi
    fi
    ;;
esac
/bin/cat >/dev/null || true
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	t.Setenv("CRABBOX_FAKE_SSH_MKDIR_CALLS", mkdirCallsPath)
	t.Setenv("CRABBOX_FAKE_SSH_FIRST_MKDIR", firstMkdirPath)
	t.Setenv("CRABBOX_FAKE_SSH_MKDIR_COMMAND", mkdirCommandPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")

	var stdout, stderr bytes.Buffer
	if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--no-hydrate",
		"--",
		"true",
	}); err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	calls, err := os.ReadFile(mkdirCallsPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(calls), "call\n"); got != 2 {
		t.Fatalf("remote mkdir calls=%d want 2", got)
	}
}

type windowsEnvHelperTestProvider struct{}

func (windowsEnvHelperTestProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Name: "windows-env-helper-test",
		Kind: ProviderKindSSHLease,
		Targets: []TargetSpec{
			{OS: targetWindows, WindowsMode: windowsModeNormal},
		},
		Features:    FeatureSet{FeatureSSH, FeatureCrabboxSync},
		Coordinator: CoordinatorNever,
	}
}
func (windowsEnvHelperTestProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (windowsEnvHelperTestProvider) ApplyFlags(*Config, *flag.FlagSet, any) error {
	return nil
}
func (p windowsEnvHelperTestProvider) Configure(Config, Runtime) (Backend, error) {
	return windowsEnvHelperTestBackend{spec: p.Spec()}, nil
}

type windowsEnvHelperTestBackend struct {
	spec ProviderSpec
}

var windowsEnvHelperTestTouchCount int

func (b windowsEnvHelperTestBackend) Spec() ProviderSpec { return b.spec }
func (b windowsEnvHelperTestBackend) Acquire(context.Context, AcquireRequest) (LeaseTarget, error) {
	return LeaseTarget{
		Server: Server{Provider: b.spec.Name},
		SSH: SSHTarget{
			User:        "crabbox",
			Host:        "203.0.113.10",
			Port:        "22",
			TargetOS:    targetWindows,
			WindowsMode: windowsModeNormal,
		},
		LeaseID: "cbx_win",
	}, nil
}
func (b windowsEnvHelperTestBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	return b.Acquire(context.Background(), AcquireRequest{})
}
func (b windowsEnvHelperTestBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	return nil, nil
}
func (b windowsEnvHelperTestBackend) ReleaseLease(context.Context, ReleaseLeaseRequest) error {
	return nil
}
func (b windowsEnvHelperTestBackend) Touch(context.Context, TouchRequest) (Server, error) {
	windowsEnvHelperTestTouchCount++
	return Server{Provider: b.spec.Name}, nil
}

type runEnvProfileTestProvider struct{}

func (runEnvProfileTestProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Name:        "run-env-profile-test",
		Kind:        ProviderKindSSHLease,
		Targets:     []TargetSpec{{OS: targetLinux}, {OS: targetMacOS}, {OS: targetWindows, WindowsMode: windowsModeNormal}},
		Features:    FeatureSet{FeatureSSH, FeatureCrabboxSync},
		Coordinator: CoordinatorNever,
	}
}
func (runEnvProfileTestProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (runEnvProfileTestProvider) ApplyFlags(*Config, *flag.FlagSet, any) error {
	return nil
}
func (p runEnvProfileTestProvider) Configure(cfg Config, _ Runtime) (Backend, error) {
	if runEnvProfileTestConfigureHook != nil {
		runEnvProfileTestConfigureHook(cfg)
	}
	return runEnvProfileTestBackend{spec: p.Spec()}, nil
}

type runReadyPoolPreflightTestProvider struct{}

func (runReadyPoolPreflightTestProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Name:        "run-ready-pool-preflight-test",
		Kind:        ProviderKindSSHLease,
		Targets:     []TargetSpec{{OS: targetLinux}},
		Features:    FeatureSet{FeatureSSH, FeatureCrabboxSync},
		Coordinator: CoordinatorSupported,
	}
}
func (runReadyPoolPreflightTestProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (runReadyPoolPreflightTestProvider) ApplyFlags(*Config, *flag.FlagSet, any) error {
	return nil
}
func (p runReadyPoolPreflightTestProvider) Configure(Config, Runtime) (Backend, error) {
	return runEnvProfileTestBackend{spec: p.Spec()}, nil
}

type runEnvProfileTestBackend struct {
	spec ProviderSpec
}

func (b runEnvProfileTestBackend) AcquireIsExclusiveOneShot() bool {
	return !runEnvProfileTestCloseBeforeRelease
}

var runEnvProfileTestReleaseErr error
var runEnvProfileTestReleaseHook func() error
var runEnvProfileTestReleaseRequestHook func(ReleaseLeaseRequest) error
var runEnvProfileTestConnectionCleanupSafe = true
var runEnvProfileTestPreservesSSHWorkspace bool
var runEnvProfileTestCloseBeforeRelease bool
var runEnvProfileTestRetainsLease bool
var runEnvProfileTestTerminalReleaseError bool
var runEnvProfileTestAcquireHook func(AcquireRequest)
var runEnvProfileTestConfigureHook func(Config)
var runEnvProfileTestAcquireLease func(AcquireRequest) (LeaseTarget, error)
var runEnvProfileTestTouchHook func(TouchRequest) error
var runEnvProfileTestEvidenceHook func(context.Context, RunFailureEvidenceRequest) (RunFailureEvidenceCollector, error)

func (b runEnvProfileTestBackend) BeginRunFailureEvidence(ctx context.Context, req RunFailureEvidenceRequest) (RunFailureEvidenceCollector, error) {
	if runEnvProfileTestEvidenceHook != nil {
		return runEnvProfileTestEvidenceHook(ctx, req)
	}
	return nil, nil
}

func (b runEnvProfileTestBackend) Spec() ProviderSpec { return b.spec }
func (b runEnvProfileTestBackend) Acquire(_ context.Context, req AcquireRequest) (LeaseTarget, error) {
	if runEnvProfileTestAcquireHook != nil {
		runEnvProfileTestAcquireHook(req)
	}
	if runEnvProfileTestAcquireLease != nil {
		return runEnvProfileTestAcquireLease(req)
	}
	return LeaseTarget{
		Server: Server{Provider: b.spec.Name},
		SSH: SSHTarget{
			User:           "crabbox",
			Host:           "127.0.0.1",
			Port:           os.Getenv("CRABBOX_FAKE_SSH_PORT"),
			TargetOS:       targetLinux,
			SSHConfigProxy: os.Getenv("CRABBOX_FAKE_SSH_PROXY") == "1",
		},
		LeaseID: "cbx_env_profile_test",
	}, nil
}
func (b runEnvProfileTestBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	return b.Acquire(context.Background(), AcquireRequest{})
}
func (b runEnvProfileTestBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	return nil, nil
}
func (b runEnvProfileTestBackend) ReleaseLease(ctx context.Context, req ReleaseLeaseRequest) error {
	if req.GuardedRemoteCleanup != nil {
		req.GuardedRemoteCleanup(ctx, req.Lease)
	}
	if runEnvProfileTestReleaseHook != nil {
		if err := runEnvProfileTestReleaseHook(); err != nil {
			return err
		}
	}
	if runEnvProfileTestReleaseRequestHook != nil {
		if err := runEnvProfileTestReleaseRequestHook(req); err != nil {
			return err
		}
	}
	return runEnvProfileTestReleaseErr
}
func (b runEnvProfileTestBackend) Touch(_ context.Context, req TouchRequest) (Server, error) {
	if runEnvProfileTestTouchHook != nil {
		if err := runEnvProfileTestTouchHook(req); err != nil {
			return Server{}, err
		}
	}
	server := req.Lease.Server
	server.Provider = b.spec.Name
	return server, nil
}

func setupRunClaimSnapshotTest(t *testing.T) (LeaseTarget, leaseClaim) {
	t.Helper()
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	installRecordingSSH(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")

	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig()
	cfg.Provider = runEnvProfileTestProvider{}.Spec().Name
	lease := LeaseTarget{
		LeaseID: "cbx_env_profile_test",
		Server: Server{
			CloudID:  "task-owned-container",
			Provider: cfg.Provider,
			Labels: map[string]string{
				"lease":    "cbx_env_profile_test",
				"provider": cfg.Provider,
				"slug":     "claim-snapshot",
				"state":    "ready",
			},
		},
		SSH: SSHTarget{
			User:           "crabbox",
			Host:           "127.0.0.1",
			Port:           "22",
			TargetOS:       targetLinux,
			SSHConfigProxy: true,
		},
	}
	if err := ClaimLeaseTargetForRepoConfig(lease.LeaseID, "claim-snapshot", cfg, lease.Server, lease.SSH, repo.Root, cfg.IdleTimeout, false); err != nil {
		t.Fatal(err)
	}
	initial, err := ReadLeaseClaim(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	SetServerLeaseClaimSnapshot(&lease.Server, initial, true)
	runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) { return lease, nil }
	t.Cleanup(func() {
		runEnvProfileTestAcquireLease = nil
		runEnvProfileTestReleaseRequestHook = nil
		RemoveLeaseClaim(lease.LeaseID)
	})
	return lease, initial
}

func TestRunCommandOneShotCleanupUsesUpdatedClaimSnapshot(t *testing.T) {
	lease, initial := setupRunClaimSnapshotTest(t)
	resourceDeleted := false
	runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
		claim, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
		if !set || !exists {
			return errors.New("release did not receive a claim snapshot")
		}
		if claim.Revision == initial.Revision {
			return errors.New("release received the pre-registration claim snapshot")
		}
		return RemoveLeaseClaimIfUnchangedAfter(req.Lease.LeaseID, claim, func() error {
			resourceDeleted = true
			return nil
		})
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", runEnvProfileTestProvider{}.Spec().Name,
		"--no-sync",
		"--",
		"true",
	})
	if err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if !resourceDeleted {
		t.Fatal("task-owned resource was not deleted")
	}
	if _, exists, err := ReadLeaseClaimWithPresence(lease.LeaseID); err != nil || exists {
		t.Fatalf("claim exists=%v err=%v after successful cleanup", exists, err)
	}
}

func TestWarmupFailureAfterRegistrationReleasesNewestClaimSnapshot(t *testing.T) {
	lease, initial := setupRunClaimSnapshotTest(t)
	releases := 0
	runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
		releases++
		snapshot, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
		if !set || !exists || snapshot.Revision == initial.Revision {
			return fmt.Errorf("release received stale claim snapshot: %#v", snapshot)
		}
		return RemoveLeaseClaimIfUnchangedAfter(req.Lease.LeaseID, snapshot, nil)
	}
	err := (App{Stdout: io.Discard, Stderr: io.Discard}).warmup(context.Background(), []string{
		"--provider", runEnvProfileTestProvider{}.Spec().Name, "--network", "tailscale",
	})
	if err == nil || !strings.Contains(err.Error(), "no tailnet address") || releases != 1 {
		t.Fatalf("warmup error=%v releases=%d", err, releases)
	}
	if _, exists, err := ReadLeaseClaimWithPresence(lease.LeaseID); err != nil || exists {
		t.Fatalf("claim exists=%t err=%v", exists, err)
	}
}

func TestResolvedRegistrationTouchReceivesNewestClaimSnapshot(t *testing.T) {
	lease, initial := setupRunClaimSnapshotTest(t)
	cfg := baseConfig()
	setProviderSelection(&cfg, runEnvProfileTestProvider{}.Spec().Name, providerSelectionFlag)
	touches := 0
	runEnvProfileTestTouchHook = func(req TouchRequest) error {
		touches++
		snapshot, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
		current, err := ReadLeaseClaim(req.Lease.LeaseID)
		if err != nil || !set || !exists || snapshot.Revision == initial.Revision || !reflect.DeepEqual(snapshot, current) {
			return fmt.Errorf("touch received stale snapshot: snapshot=%#v current=%#v exists=%t set=%t err=%v", snapshot, current, exists, set, err)
		}
		return nil
	}
	t.Cleanup(func() { runEnvProfileTestTouchHook = nil })
	var stderr bytes.Buffer
	if err := (App{Stderr: &stderr}).claimAndTouchLeaseTarget(context.Background(), cfg, &lease.Server, lease.SSH, lease.LeaseID, false); err != nil {
		t.Fatal(err)
	}
	if touches != 1 {
		t.Fatalf("touches=%d stderr=%q", touches, stderr.String())
	}
}

func TestRunCommandCleanupRejectsClaimReplacedAfterRegistration(t *testing.T) {
	lease, _ := setupRunClaimSnapshotTest(t)
	resourceDeleted := false
	runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
		claim, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
		if !set || !exists {
			return errors.New("release did not receive a claim snapshot")
		}
		labels := cloneStringMap(claim.Labels)
		labels["owner"] = "replacement-process"
		if _, err := UpdateLeaseClaimLabelsIfUnchanged(req.Lease.LeaseID, claim, labels); err != nil {
			return err
		}
		return RemoveLeaseClaimIfUnchangedAfter(req.Lease.LeaseID, claim, func() error {
			resourceDeleted = true
			return nil
		})
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", runEnvProfileTestProvider{}.Spec().Name,
		"--no-sync",
		"--",
		"true",
	})
	if err == nil || !strings.Contains(err.Error(), "claim changed") {
		t.Fatalf("run error=%v, want ownership-change cleanup failure\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if resourceDeleted {
		t.Fatal("replacement-owned resource was deleted")
	}
	replacement, readErr := ReadLeaseClaim(lease.LeaseID)
	if readErr != nil || replacement.Labels["owner"] != "replacement-process" {
		t.Fatalf("replacement claim=%#v err=%v", replacement, readErr)
	}
}
func (b runEnvProfileTestBackend) ReleaseLeaseConnectionCleanupSafe() bool {
	return runEnvProfileTestConnectionCleanupSafe
}

func (b runEnvProfileTestBackend) RequiresSSHWorkspaceCloseBeforeRelease() bool {
	return runEnvProfileTestCloseBeforeRelease
}

func (b runEnvProfileTestBackend) PreservesSSHWorkspaceAfterRelease() bool {
	return runEnvProfileTestPreservesSSHWorkspace
}

func (b runEnvProfileTestBackend) RetainLeaseClaimAfterRelease(LeaseTarget) bool {
	return runEnvProfileTestRetainsLease
}

func (b runEnvProfileTestBackend) ReleaseLeaseWithOutcome(ctx context.Context, req ReleaseLeaseRequest) (ReleaseLeaseOutcome, error) {
	err := b.ReleaseLease(ctx, req)
	return ReleaseLeaseOutcome{Terminal: runEnvProfileTestTerminalReleaseError || (err == nil && !runEnvProfileTestRetainsLease)}, err
}

type runWorkdirCase struct {
	name       string
	native     bool
	diagnostic string
	guidance   []string
}

type runArchiveSyncPreflightTestProvider struct{}

func (runArchiveSyncPreflightTestProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Name:        "run-archive-sync-preflight-test",
		Kind:        ProviderKindDelegatedRun,
		Targets:     []TargetSpec{{OS: targetLinux}},
		Features:    FeatureSet{FeatureArchiveSync},
		Coordinator: CoordinatorNever,
	}
}
func (runArchiveSyncPreflightTestProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (runArchiveSyncPreflightTestProvider) ApplyFlags(*Config, *flag.FlagSet, any) error {
	return nil
}
func (p runArchiveSyncPreflightTestProvider) Configure(Config, Runtime) (Backend, error) {
	runArchiveSyncPreflightProviderCalls.Add(1)
	return runArchiveSyncPreflightTestBackend{spec: p.Spec()}, nil
}

type runArchiveSyncPreflightTestBackend struct {
	spec ProviderSpec
}

var runArchiveSyncPreflightProviderCalls atomic.Int64

func (b runArchiveSyncPreflightTestBackend) Spec() ProviderSpec { return b.spec }
func (runArchiveSyncPreflightTestBackend) Warmup(context.Context, WarmupRequest) error {
	runArchiveSyncPreflightProviderCalls.Add(1)
	return nil
}
func (b runArchiveSyncPreflightTestBackend) Run(context.Context, RunRequest) (RunResult, error) {
	runArchiveSyncPreflightProviderCalls.Add(1)
	return RunResult{Provider: b.spec.Name}, nil
}
func (runArchiveSyncPreflightTestBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	runArchiveSyncPreflightProviderCalls.Add(1)
	return nil, nil
}
func (runArchiveSyncPreflightTestBackend) Status(context.Context, StatusRequest) (StatusView, error) {
	runArchiveSyncPreflightProviderCalls.Add(1)
	return StatusView{}, nil
}
func (runArchiveSyncPreflightTestBackend) Stop(context.Context, StopRequest) error {
	runArchiveSyncPreflightProviderCalls.Add(1)
	return nil
}

func setupDelegatedArchiveSyncPreflightWorkspace(t *testing.T, colocatedGit, invalidGitMarker bool) string {
	t.Helper()
	clearConfigEnv(t)
	outer := t.TempDir()
	runGit(t, outer, "init")
	root := filepath.Join(outer, "native-workspace")
	makeNativeJujutsuWorkspace(t, root)
	if colocatedGit {
		runGit(t, root, "init")
	} else if invalidGitMarker {
		if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, "tracked.txt"), "tracked\n")
	if colocatedGit {
		runGit(t, root, "add", "tracked.txt")
	}
	isolateRunTestUserDirs(t, root)
	t.Chdir(root)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(root, "missing.yaml"))
	return root
}

func TestRunDelegatedArchiveSyncValidatesSourceBeforeProviderCall(t *testing.T) {
	provider := runArchiveSyncPreflightTestProvider{}.Spec().Name

	t.Run("native Jujutsu", func(t *testing.T) {
		root := setupDelegatedArchiveSyncPreflightWorkspace(t, false, false)
		runArchiveSyncPreflightProviderCalls.Store(0)

		var stdout, stderr bytes.Buffer
		err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
			"--provider", provider,
			"--", "true",
		})
		var exitErr ExitError
		if !AsExitError(err, &exitErr) || exitErr.Code != 6 {
			t.Fatalf("error=%v, want exit 6\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
		}
		for _, want := range []string{root, "native Jujutsu workspace", "install jj", "--no-sync"} {
			if !strings.Contains(exitErr.Message, want) {
				t.Fatalf("message missing %q: %q", want, exitErr.Message)
			}
		}
		if calls := runArchiveSyncPreflightProviderCalls.Load(); calls != 0 {
			t.Fatalf("delegated provider calls=%d, want zero before source validation", calls)
		}
	})

	t.Run("invalid colocated Git marker", func(t *testing.T) {
		setupDelegatedArchiveSyncPreflightWorkspace(t, false, true)
		runArchiveSyncPreflightProviderCalls.Store(0)

		err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), []string{
			"--provider", provider,
			"--", "true",
		})
		var exitErr ExitError
		if !AsExitError(err, &exitErr) || exitErr.Code != 6 || !strings.Contains(exitErr.Message, "native Jujutsu workspace") {
			t.Fatalf("error=%v, want native Jujutsu exit 6", err)
		}
		if calls := runArchiveSyncPreflightProviderCalls.Load(); calls != 0 {
			t.Fatalf("delegated provider calls=%d, want zero for invalid Git metadata", calls)
		}
	})

	t.Run("no sync", func(t *testing.T) {
		setupDelegatedArchiveSyncPreflightWorkspace(t, false, false)
		runArchiveSyncPreflightProviderCalls.Store(0)

		err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), []string{
			"--provider", provider,
			"--no-sync",
			"--", "true",
		})
		if err != nil {
			t.Fatalf("run error=%v", err)
		}
		if calls := runArchiveSyncPreflightProviderCalls.Load(); calls != 2 {
			t.Fatalf("delegated provider calls=%d, want configure and --no-sync run", calls)
		}
	})

	t.Run("colocated Git", func(t *testing.T) {
		setupDelegatedArchiveSyncPreflightWorkspace(t, true, false)
		runArchiveSyncPreflightProviderCalls.Store(0)

		err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), []string{
			"--provider", provider,
			"--", "true",
		})
		if err != nil {
			t.Fatalf("run error=%v", err)
		}
		if calls := runArchiveSyncPreflightProviderCalls.Load(); calls != 2 {
			t.Fatalf("delegated provider calls=%d, want configure and colocated Git run", calls)
		}
	})

	t.Run("fresh PR remains provider option validation", func(t *testing.T) {
		setupDelegatedArchiveSyncPreflightWorkspace(t, false, false)
		runArchiveSyncPreflightProviderCalls.Store(0)

		err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), []string{
			"--provider", provider,
			"--fresh-pr", "example-org/my-app#1",
			"--", "true",
		})
		var exitErr ExitError
		if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "--fresh-pr is not supported") {
			t.Fatalf("error=%v, want delegated fresh-PR rejection", err)
		}
		if strings.Contains(exitErr.Message, "native Jujutsu workspace") {
			t.Fatalf("fresh-PR option rejection triggered local source validation: %q", exitErr.Message)
		}
		if calls := runArchiveSyncPreflightProviderCalls.Load(); calls != 0 {
			t.Fatalf("delegated provider calls=%d, want zero for rejected fresh PR", calls)
		}
	})
}

func runWorkdirCases() []runWorkdirCase {
	return []runWorkdirCase{
		{name: "ordinary non-Git", diagnostic: "not a Git repository", guidance: []string{"git init", "--no-sync"}},
		{name: "native Jujutsu", native: true, diagnostic: "native Jujutsu workspace", guidance: []string{"install jj", "--no-sync"}},
	}
}

func setupRunWorkdirCase(t *testing.T, tc runWorkdirCase) string {
	t.Helper()
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	if tc.native {
		makeNativeJujutsuWorkspace(t, dir)
	}
	t.Chdir(dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	return dir
}

func TestRunOrdinarySparseScopeBeforeLeaseWork(t *testing.T) {
	for _, skip := range []bool{false, true} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("skip=%t/existing=%t", skip, existing), func(t *testing.T) {
				setupOrdinaryHiddenSyncRepo(t, skip)
				acquires := 0
				runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) {
					acquires++
					return LeaseTarget{}, Exit(9, "acquire captured")
				}
				t.Cleanup(func() { runEnvProfileTestAcquireLease = nil })
				runPrepareTestResolveRequests = nil
				args := []string{"--provider", "run-env-profile-test"}
				if existing {
					args = []string{"--provider", "run-prepare-test", "--id", "cbx_existing"}
				}
				args = append(args, "--", "true")
				err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), args)
				if acquires != 0 || len(runPrepareTestResolveRequests) != 0 {
					t.Errorf("lease calls before scope failure: Acquire=%d Resolve/Prepare=%d", acquires, len(runPrepareTestResolveRequests))
				}
				var exitErr ExitError
				if !AsExitError(err, &exitErr) || exitErr.Code != 6 {
					t.Errorf("error=%v want exit6", err)
				}
				assertOrdinaryHiddenSyncGuidance(t, err)
			})
		}
	}
}

func TestRunOrdinarySparseScopeBeforePoolRequest(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip=%t", skip), func(t *testing.T) {
			setupOrdinaryHiddenSyncRepo(t, skip)
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "recorded unit-test request", http.StatusBadRequest)
			}))
			t.Cleanup(server.Close)
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")
			err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), []string{"--provider", "run-ready-pool-preflight-test", "--pool", "shared-linux", "--pool-return", "drain", "--", "true"})
			if n := requests.Load(); n != 0 {
				t.Errorf("ready-pool requests before scope failure=%d", n)
			}
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 6 {
				t.Errorf("error=%v want exit6", err)
			}
			assertOrdinaryHiddenSyncGuidance(t, err)
		})
	}
}

func TestRunOrdinarySparseScopeControls(t *testing.T) {
	for _, tc := range []struct {
		name, config, ignore string
		materialized         bool
	}{
		{name: "outside include", config: "sync: {include: [visible]}\n"},
		{name: "excluded", config: "sync: {exclude: [hidden]}\n"},
		{name: "ignore file", ignore: "hidden\n"},
		{name: "materialized", materialized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupOrdinaryHiddenSyncRepo(t, false)
			if tc.materialized {
				runGit(t, dir, "sparse-checkout", "set", "visible", "hidden")
			}
			if tc.config != "" {
				writeFile(t, os.Getenv("CRABBOX_CONFIG"), tc.config)
			}
			if tc.ignore != "" {
				writeFile(t, filepath.Join(dir, ".crabboxignore"), tc.ignore)
			}
			runPrepareTestResolveRequests = nil
			err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(context.Background(), []string{"--provider", "run-prepare-test", "--id", "cbx_existing", "--", "true"})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 9 || !strings.Contains(exitErr.Message, "resolve captured") {
				t.Fatalf("scope control error=%v", err)
			}
			if len(runPrepareTestResolveRequests) != 1 || !runPrepareTestResolveRequests[0].Prepare {
				t.Fatalf("Resolve/Prepare=%#v", runPrepareTestResolveRequests)
			}
		})
	}
}

func TestRunWorkdirFailsBeforeAcquire(t *testing.T) {
	for _, tc := range runWorkdirCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupRunWorkdirCase(t, tc)
			acquireCalls := 0
			runEnvProfileTestAcquireHook = func(AcquireRequest) { acquireCalls++ }
			t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })

			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-env-profile-test",
				"--", "true",
			})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 6 {
				t.Fatalf("error=%v, want exit 6\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if acquireCalls != 0 {
				t.Fatalf("Acquire called %d time(s) before local manifest failure", acquireCalls)
			}
			for _, want := range append([]string{dir, tc.diagnostic}, tc.guidance...) {
				if !strings.Contains(exitErr.Message, want) {
					t.Fatalf("message missing %q: %q", want, exitErr.Message)
				}
			}
		})
	}
}

func TestRunWorkdirFailsBeforeReadyPoolBorrow(t *testing.T) {
	for _, tc := range runWorkdirCases() {
		t.Run(tc.name, func(t *testing.T) {
			setupRunWorkdirCase(t, tc)
			requests := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.Method + " " + r.URL.Path
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-ready-pool-preflight-test",
				"--pool", "shared-linux",
				"--pool-return", "drain",
				"--", "true",
			})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 6 || !strings.Contains(exitErr.Message, tc.diagnostic) {
				t.Fatalf("error=%v, want %s exit 6\nstdout=%s\nstderr=%s", err, tc.name, stdout.String(), stderr.String())
			}
			select {
			case request := <-requests:
				t.Fatalf("ready-pool request occurred before local manifest failure: %s", request)
			default:
			}
		})
	}
}

func TestRunBuildsSyncManifestAfterAcquire(t *testing.T) {
	for _, source := range []string{"git", "directory", "directory-size-growth"} {
		t.Run(source, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			t.Chdir(dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			if source == "git" {
				runGit(t, dir, "init")
				runGit(t, dir, "config", "user.email", "test@example.com")
				runGit(t, dir, "config", "user.name", "Test")
			}
			writeFile(t, filepath.Join(dir, "before-acquire.txt"), "before\n")
			if source == "git" {
				runGit(t, dir, "add", ".")
				runGit(t, dir, "commit", "-m", "init")
			} else {
				config := filepath.Join(t.TempDir(), "config.yaml")
				writeFile(t, config, "sync: {source: directory, include: ['*.txt']}\n")
				if source == "directory-size-growth" {
					writeFile(t, config, "sync: {source: directory, include: ['*.txt'], failBytes: 12}\n")
				}
				t.Setenv("CRABBOX_CONFIG", config)
			}

			binDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			sshPath := filepath.Join(binDir, "ssh")
			if err := os.WriteFile(sshPath, []byte("#!/bin/sh\n/bin/cat >/dev/null || true\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			rsyncLog := filepath.Join(dir, "rsync-manifest.log")
			rsyncPath := filepath.Join(binDir, "rsync")
			if err := os.WriteFile(rsyncPath, []byte("#!/bin/sh\n/bin/cat > \"$CRABBOX_FAKE_RSYNC_STDIN_LOG\"\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_FAKE_RSYNC_STDIN_LOG", rsyncLog)
			t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
			t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
			acquireCalls := 0
			runEnvProfileTestAcquireHook = func(req AcquireRequest) {
				acquireCalls++
				writeFile(t, filepath.Join(req.Repo.Root, "after-acquire.txt"), "after\n")
			}
			t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })

			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-env-profile-test",
				"--", "true",
			})
			if source == "directory-size-growth" {
				var exitErr ExitError
				if !AsExitError(err, &exitErr) || exitErr.Code != 6 || acquireCalls != 1 {
					t.Fatalf("calls=%d error=%v stderr=%s", acquireCalls, err, &stderr)
				}
				if _, statErr := os.Stat(rsyncLog); !os.IsNotExist(statErr) {
					t.Fatalf("transfer ran before final guardrail: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if acquireCalls != 1 {
				t.Fatalf("Acquire calls=%d, want 1", acquireCalls)
			}
			manifest, err := os.ReadFile(rsyncLog)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(manifest, []byte("before-acquire.txt\x00")) {
				t.Fatalf("ordinary sync omitted initial file: %q", manifest)
			}
			if !bytes.Contains(manifest, []byte("after-acquire.txt\x00")) {
				t.Fatalf("ordinary sync reused the pre-acquisition file list: %q", manifest)
			}
		})
	}
}

func installPOSIXRunSSH(t *testing.T, bin, ssh, home string) {
	t.Helper()
	// SSH is invoked for every control command. Execute those commands directly
	// in the fixture environment, including on race-instrumented test runs.
	writeExecutable(t, filepath.Join(bin, "ssh"), `#!/bin/sh
for arg do
  if [ "$arg" = -G ]; then exec `+shellQuote(ssh)+` "$@"; fi
  remote=$arg
done
if [ "$CRABBOX_POSIX_BASH_AVAILABLE" = false ]; then
  case "$remote" in */bin/bash*) echo 'fixture: absolute Bash control invocation is unavailable' >&2; exit 127;; esac
fi
export HOME=`+shellQuote(home)+` PATH="$CRABBOX_POSIX_REMOTE_PATH"
exec /bin/sh -c "$remote"
`)
}

func installPOSIXRunTransport(t *testing.T, bin, ssh, rsync string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	installPOSIXRunSSH(t, bin, ssh, os.Getenv("HOME"))
	writeExecutable(t, filepath.Join(bin, "rsync"), "#!/bin/sh\n"+synchronousHelperRacePrefix()+"exec "+shellQuote(self)+" -test.run='^TestPOSIXRunTransportHelper$' -- \"$@\"\n")
	t.Setenv("CRABBOX_POSIX_TRANSPORT_HELPER", "1")
	t.Setenv("CRABBOX_POSIX_REAL_RSYNC", rsync)
	t.Setenv("CRABBOX_POSIX_REMOTE_HOME", os.Getenv("HOME"))
}

// Adapt only the remote operand and its shell-expanded receiver path for a
// local copy. The real rsync processes receive the original manifest on stdin.
func TestPOSIXRunTransportHelper(t *testing.T) {
	if os.Getenv("CRABBOX_POSIX_TRANSPORT_HELPER") != "1" {
		return
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 || len(os.Args) <= separator+1 {
		os.Exit(90)
	}
	args := os.Args[separator+1:]
	remoteHome := os.Getenv("CRABBOX_POSIX_REMOTE_HOME")
	var local []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-e" {
			i++
			continue
		}
		// The remote shell normally expands the staged receiver's home path.
		if args[i] == "--rsync-path" && i+1 < len(args) {
			if rel, ok := strings.CutPrefix(args[i+1], "~/"); ok {
				args[i+1] = filepath.Join(remoteHome, rel)
			}
		}
		local = append(local, args[i])
	}
	if len(local) < 2 {
		os.Exit(91)
	}
	_, destination, remote := strings.Cut(local[len(local)-1], ":")
	if !remote && slices.Contains(local, "--server") {
		destination, remote = local[len(local)-1], true
	}
	destination = strings.Trim(destination, "'")
	root := os.Getenv("CRABBOX_POSIX_REMOTE_ROOT") + string(os.PathSeparator)
	if !remote || !strings.HasPrefix(filepath.Clean(destination), root) {
		fmt.Fprintf(os.Stderr, "fixture: unexpected rsync destination %q\n", local[len(local)-1])
		os.Exit(92)
	}
	local[len(local)-1] = destination
	command := exec.Command(os.Getenv("CRABBOX_POSIX_REAL_RSYNC"), local...)
	command.Env = append(os.Environ(), "PATH="+filepath.Dir(os.Getenv("CRABBOX_POSIX_REAL_RSYNC"))+string(os.PathListSeparator)+os.Getenv("PATH"), "HOME="+remoteHome)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		os.Exit(exitCode(err))
	}
	os.Exit(0)
}

func TestRunActionsWorkspaceRealFinalEffects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX transport fixture; native identity probes have separate required coverage")
	}
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	rsync, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("real rsync unavailable")
	}
	for _, kind := range []string{"matching-custom", "configured", "bound", "foreign", "foreign-no-sync", "foreign-full-resync", "reassigned", "competing-owner"} {
		t.Run(kind, func(t *testing.T) {
			clearConfigEnv(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			isolateRunTestUserDirs(t, root)
			source, remoteRoot, transport := filepath.Join(root, "source"), filepath.Join(root, "remote"), filepath.Join(root, "transport")
			workspace := filepath.Join(remoteRoot, "custom workspace")
			for _, dir := range []string{source, workspace, transport} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			origin := filepath.Join(root, "source-origin.git")
			runGit(t, source, "init", "-q")
			runGit(t, source, "remote", "add", "origin", origin)
			runGit(t, source, "config", "user.email", "test@example.com")
			runGit(t, source, "config", "user.name", "Fixture")
			writeFile(t, filepath.Join(source, "input.txt"), "local source bytes\n")
			runGit(t, source, "add", ".")
			runGit(t, source, "commit", "-qm", "fixture")
			runGit(t, root, "clone", "-q", source, workspace)
			remoteOrigin := origin
			if strings.HasPrefix(kind, "foreign") {
				remoteOrigin = filepath.Join(root, "foreign-origin.git")
			} else if kind == "configured" || kind == "bound" {
				remoteOrigin = "git@github.com:example-org/workflow.git"
			}
			runGit(t, workspace, "remote", "set-url", "origin", remoteOrigin)
			writeFile(t, filepath.Join(workspace, "input.txt"), "retained remote bytes\n")
			const leaseID = "cbx_workspace_effect"
			marker := filepath.Join(os.Getenv("HOME"), actionsHydrationStatePath(leaseID))
			envFile, envEffect := filepath.Join(remoteRoot, "environment.sh"), filepath.Join(remoteRoot, "environment-used")
			state := actionsHydrationState{Workspace: workspace, EnvFile: envFile, RunID: "123", ReadyAt: "2026-01-01T00:00:00Z"}
			writeFile(t, marker, "WORKSPACE="+workspace+"\nENV_FILE="+envFile+"\nRUN_ID="+state.RunID+"\nREADY_AT="+state.ReadyAt+"\n")
			writeFile(t, envFile, "printf used > "+shellQuote(envEffect)+"\n")
			installPOSIXRunTransport(t, transport, ssh, rsync)
			t.Setenv("CRABBOX_POSIX_REMOTE_PATH", "/usr/bin:/bin:"+os.Getenv("PATH"))
			t.Setenv("CRABBOX_POSIX_REMOTE_ROOT", remoteRoot)
			t.Setenv("PATH", transport+string(os.PathListSeparator)+os.Getenv("PATH"))
			config := filepath.Join(root, "config.yaml")
			configBody := "workRoot: " + strconv.Quote(remoteRoot) + "\n"
			if kind == "configured" {
				configBody += "actions:\n  repo: example-org/workflow\n"
			}
			writeFile(t, config, configBody)
			t.Setenv("CRABBOX_CONFIG", config)
			t.Chdir(source)
			// The local SSH wrapper executes commands but has no control socket.
			target := SSHTarget{User: "fixture", Host: "127.0.0.1", Port: startTCPReadinessFixture(t), TargetOS: targetLinux, ReadyCheck: "true", NoControlMaster: true}
			providerName := runEnvProfileTestProvider{}.Spec().Name
			runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) {
				return LeaseTarget{Server: Server{Provider: providerName}, SSH: target, LeaseID: leaseID}, nil
			}
			t.Cleanup(func() { runEnvProfileTestAcquireLease = nil })
			if kind == "bound" {
				if err := ClaimLeaseForRepoProvider(leaseID, "", providerName, source, time.Minute, false); err != nil {
					t.Fatal(err)
				}
				claim, exists, err := prepareActionsWorkspaceClaim(t.Context(), leaseID, Repo{Root: source})
				if err != nil {
					t.Fatal(err)
				}
				if err := bindActionsWorkspaceClaim(t.Context(), target, Repo{Root: source, RemoteURL: origin}, GitHubRepo{Owner: "example-org", Name: "workflow"}, state, claim, exists); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "competing-owner" {
				owner, err := acquireWorkspaceOwner(t.Context(), target, leaseID, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := owner.Close(context.Background()); err != nil {
						t.Errorf("release fixture owner: %v", err)
					}
				})
			}
			snapshot := func() map[string]string {
				t.Helper()
				files := map[string]string{}
				err := filepath.WalkDir(remoteRoot, func(path string, entry os.DirEntry, err error) error {
					if err != nil || entry.IsDir() {
						return err
					}
					data, err := os.ReadFile(path)
					if err == nil {
						files[path] = string(data)
					}
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(marker)
				if err != nil {
					t.Fatal(err)
				}
				files[marker] = string(data)
				return files
			}
			run := func() error {
				var stdout, stderr bytes.Buffer
				timeout := 30 * time.Second
				if kind == "competing-owner" {
					timeout = time.Second
				}
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				args := []string{"--provider", providerName, "--id", leaseID, "--no-hydrate"}
				if kind == "foreign-no-sync" {
					args = append(args, "--no-sync")
				} else if kind == "foreign-full-resync" {
					args = append(args, "--full-resync")
				}
				args = append(args, "--", "/bin/sh", "-c", "cat input.txt > workload-effect.txt")
				err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(ctx, args)
				if err != nil {
					t.Logf("run: %v\n%s", err, &stderr)
				}
				return err
			}
			before := snapshot()
			err = run()
			reject := strings.HasPrefix(kind, "foreign") || kind == "competing-owner"
			if (err != nil) != reject {
				t.Fatalf("run error=%v, want rejection=%t", err, reject)
			}
			if reject {
				if strings.HasPrefix(kind, "foreign") && !strings.Contains(err.Error(), "does not match an authorized repository") {
					t.Fatalf("foreign workspace failed for an unrelated reason: %v", err)
				}
				if kind == "competing-owner" && !strings.Contains(err.Error(), "workspace owner") {
					t.Fatalf("competing owner failed for an unrelated reason: %v", err)
				}
				if !reflect.DeepEqual(before, snapshot()) {
					t.Fatal("rejected workspace changed marker, environment, Git, or workload bytes")
				}
				return
			}
			for _, name := range []string{"input.txt", "workload-effect.txt"} {
				if data, err := os.ReadFile(filepath.Join(workspace, name)); err != nil || string(data) != "local source bytes\n" {
					t.Fatalf("real sync/workload effect %s=%q err=%v", name, data, err)
				}
			}
			if _, err := os.Stat(envEffect); err != nil {
				t.Fatalf("verified environment was not sourced: %v", err)
			}
			if data, err := os.ReadFile(marker); err != nil || string(data) != before[marker] {
				t.Fatal("successful attach changed the retained marker")
			}
			if kind == "reassigned" {
				runGit(t, workspace, "remote", "set-url", "origin", filepath.Join(root, "foreign-origin.git"))
				writeFile(t, filepath.Join(source, "input.txt"), "must not transfer\n")
				before = snapshot()
				if err := run(); err == nil {
					t.Fatal("workspace reassignment was not rejected on the next invocation")
				}
				if !reflect.DeepEqual(before, snapshot()) {
					t.Fatal("reassigned workspace changed after rejection")
				}
			}
		})
	}
}

func TestRunDefaultSyncWithoutBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX transport fixture; native WSL is qualified separately")
	}
	ssh, sshErr := exec.LookPath("ssh")
	rsync, rsyncErr := exec.LookPath("rsync")
	if sshErr != nil || rsyncErr != nil {
		t.Skip("requires local SSH config inspection and real rsync")
	}
	for _, tc := range []struct {
		targetOS      string
		bashAvailable bool
		workloadExit  int
	}{
		{targetLinux, true, 0},
		{targetLinux, true, 23},
		{targetLinux, false, 0},
		{targetLinux, false, 23},
		{targetMacOS, false, 0},
	} {
		bashAvailable, workloadExit := tc.bashAvailable, tc.workloadExit
		t.Run(fmt.Sprintf("%s/bash=%t/exit=%d", tc.targetOS, bashAvailable, workloadExit), func(t *testing.T) {
			if tc.targetOS == targetMacOS && runtime.GOOS != "darwin" {
				t.Skip("native macOS default preflight")
			}
			clearConfigEnv(t)
			root := t.TempDir()
			isolateRunTestUserDirs(t, root)
			source, remoteRoot := filepath.Join(root, "source"), filepath.Join(root, "remote")
			transport, remoteBin := filepath.Join(root, "transport"), filepath.Join(root, "remote-bin")
			for _, path := range []string{source, remoteRoot, transport, remoteBin} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range strings.Fields("sh cat head tail sed tr cut wc dd id whoami uname dirname basename mkdir mktemp rm rmdir chmod mv cp ln find touch date sleep sort comm git perl python3 env base64 tar gzip ps mkfifo od awk") {
				if path, err := exec.LookPath(name); err == nil {
					if err := os.Symlink(path, filepath.Join(remoteBin, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if bashAvailable {
				bash, err := exec.LookPath("bash")
				if err != nil {
					t.Skip("Bash-present compatibility control requires Bash")
				}
				if err := os.Symlink(bash, filepath.Join(remoteBin, "bash")); err != nil {
					t.Fatal(err)
				}
			}
			installPOSIXRunTransport(t, transport, ssh, rsync)
			t.Setenv("CRABBOX_POSIX_REMOTE_PATH", remoteBin)
			t.Setenv("CRABBOX_POSIX_REMOTE_ROOT", remoteRoot)
			t.Setenv("CRABBOX_POSIX_BASH_AVAILABLE", strconv.FormatBool(bashAvailable))
			t.Setenv("PATH", transport+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_CONFIG", filepath.Join(root, "missing.yaml"))
			t.Setenv("CRABBOX_WORK_ROOT", remoteRoot)
			t.Setenv("FIXTURE_VALUE", "forwarded-value")
			t.Chdir(source)
			runGit(t, source, "init")
			runGit(t, source, "config", "user.email", "test@example.com")
			runGit(t, source, "config", "user.name", "Test")
			writeFile(t, filepath.Join(source, "tracked.txt"), "tracked\n")
			runGit(t, source, "add", ".")
			runGit(t, source, "commit", "-m", "initial fixture")
			writeFile(t, filepath.Join(source, "new.txt"), "newly-synced-content\n")
			writeFile(t, filepath.Join(source, "workload.sh"), "#!/bin/sh\ncat new.txt\nprintf 'cwd=%s\\nenv=%s\\narg=%s\\n' \"$PWD\" \"$FIXTURE_VALUE\" \"$1\"\nexit \"$2\"\n")
			profile := filepath.Join(root, "profile.env")
			writeFile(t, profile, "FIXTURE_VALUE=profile-value\n")
			port := startTCPReadinessFixture(t)
			runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) {
				return LeaseTarget{Server: Server{Provider: "run-env-profile-test"}, SSH: SSHTarget{User: "fixture", Host: "127.0.0.1", Port: port, TargetOS: tc.targetOS, ReadyCheck: "true", NoControlMaster: true}, LeaseID: "cbx_posix_fixture"}, nil
			}
			t.Cleanup(func() { runEnvProfileTestAcquireLease = nil })
			var stdout, stderr bytes.Buffer
			allowance := 30 * time.Second
			if tc.targetOS == targetMacOS {
				allowance = 2 * time.Minute
			}
			ctx, cancel := context.WithTimeout(t.Context(), allowance)
			defer cancel()
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(ctx, []string{
				"--provider", "run-env-profile-test", "--target", tc.targetOS, "--no-hydrate", "--preflight", "--preflight-tools", "default,bash,bash",
				"--env-from-profile", profile, "--allow-env", "FIXTURE_VALUE", "--", "/bin/sh", "workload.sh", "literal value;*", strconv.Itoa(workloadExit),
			})
			code := exitCode(err)
			var commandExit ExitError
			if AsExitError(err, &commandExit) {
				code = commandExit.Code
			}
			if code != workloadExit {
				t.Fatalf("exit=%d want=%d err=%v\nstdout=%s\nstderr=%s", code, workloadExit, err, &stdout, &stderr)
			}
			workspace := filepath.Join(remoteRoot, "cbx_posix_fixture", "source")
			for _, want := range []string{"newly-synced-content\n", "cwd=" + workspace + "\n", "env=profile-value\n", "arg=literal value;*\n"} {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("output missing %q: %s", want, &stdout)
				}
			}
			if strings.Count(stderr.String(), "remote preflight bash=") != 1 {
				t.Errorf("Bash diagnostic not emitted exactly once: %s", &stderr)
			}
			if !bashAvailable && !strings.Contains(stderr.String(), "remote preflight bash=missing") {
				t.Errorf("missing Bash was not diagnostic: %s", &stderr)
			}
			if bashAvailable && !strings.Contains(stderr.String(), "remote preflight bash=GNU bash, version ") {
				t.Errorf("available Bash did not report its literal version: %s", &stderr)
			}
			if strings.Contains(stderr.String(), "remote preflight failed:") {
				t.Errorf("base probe failed instead of reporting tool results: %s", &stderr)
			}
			if tc.targetOS == targetMacOS {
				nativeCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
				defer stop()
				native := func(args ...string) (string, error) {
					out, err := exec.CommandContext(nativeCtx, args[0], args[1:]...).Output()
					return strings.TrimSpace(string(out)), err
				}
				observed := map[string]string{}
				for _, query := range []struct{ key, command, argument string }{
					{"macos_version", "/usr/bin/sw_vers", "-productVersion"},
					{"macos_build", "/usr/bin/sw_vers", "-buildVersion"},
					{"architecture", "/usr/bin/uname", "-m"},
				} {
					value, err := native(query.command, query.argument)
					if err != nil || value == "" {
						t.Fatalf("native %s unavailable: %q %v", query.key, value, err)
					}
					observed[query.key] = value
				}
				developer := os.Getenv("DEVELOPER_DIR")
				if developer == "" {
					var err error
					developer, err = native("/usr/bin/xcode-select", "-p")
					if err != nil {
						developer = "missing"
					}
				}
				observed["developer_directory"] = macOSPreflightValue(developer)
				observed["developer_tools"] = "unavailable"
				if clang, err := native("/usr/bin/xcrun", "clang", "--version"); err == nil && clang != "" {
					observed["developer_tools"] = "clt"
					if xcode, err := native("/usr/bin/xcodebuild", "-version"); err == nil && xcode != "" {
						observed["developer_tools"] = "xcode"
					}
				}
				for key, value := range observed {
					prefix := "remote preflight " + key + "="
					if strings.Count(stderr.String(), prefix) != 1 || !strings.Contains(stderr.String(), prefix+value+"\n") {
						t.Errorf("platform field %s did not match native %q: %s", key, value, &stderr)
					}
				}
			}
		})
	}
}

type runPrepareTestProvider struct{}

func (runPrepareTestProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Name:        "run-prepare-test",
		Kind:        ProviderKindSSHLease,
		Targets:     []TargetSpec{{OS: targetLinux}},
		Features:    FeatureSet{FeatureSSH, FeatureCrabboxSync},
		Coordinator: CoordinatorNever,
	}
}
func (runPrepareTestProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (runPrepareTestProvider) ApplyFlags(*Config, *flag.FlagSet, any) error {
	return nil
}
func (p runPrepareTestProvider) Configure(Config, Runtime) (Backend, error) {
	return runPrepareTestBackend{spec: p.Spec()}, nil
}

type runPrepareTestBackend struct {
	spec ProviderSpec
}

var runPrepareTestResolveRequests []ResolveRequest

func (b runPrepareTestBackend) Spec() ProviderSpec { return b.spec }
func (b runPrepareTestBackend) Acquire(context.Context, AcquireRequest) (LeaseTarget, error) {
	return LeaseTarget{}, Exit(9, "unexpected acquire")
}
func (b runPrepareTestBackend) Resolve(_ context.Context, req ResolveRequest) (LeaseTarget, error) {
	runPrepareTestResolveRequests = append(runPrepareTestResolveRequests, req)
	return LeaseTarget{}, Exit(9, "resolve captured")
}
func (b runPrepareTestBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	return nil, nil
}
func (b runPrepareTestBackend) ReleaseLease(context.Context, ReleaseLeaseRequest) error {
	return nil
}
func (b runPrepareTestBackend) Touch(context.Context, TouchRequest) (Server, error) {
	return Server{Provider: b.spec.Name}, nil
}

type runModuleRuntimeTestProvider struct{}

func (runModuleRuntimeTestProvider) Spec() ProviderSpec {
	return ProviderSpec{
		Name:        "module-runtime-test",
		Kind:        ProviderKindDelegatedRun,
		Targets:     []TargetSpec{{OS: targetWorkerRuntime}},
		Features:    FeatureSet{FeatureModuleRun},
		Coordinator: CoordinatorNever,
	}
}
func (runModuleRuntimeTestProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (runModuleRuntimeTestProvider) ApplyFlags(*Config, *flag.FlagSet, any) error {
	return nil
}
func (p runModuleRuntimeTestProvider) Configure(_ Config, rt Runtime) (Backend, error) {
	return runModuleRuntimeTestBackend{spec: p.Spec(), rt: rt}, nil
}

type runModuleRuntimeTestBackend struct {
	spec ProviderSpec
	rt   Runtime
}

var runModuleRuntimeTestRequests []RunRequest
var runModuleRuntimeTestWork func(context.Context) error

type countingReader struct {
	data  string
	reads int
}

func (r *countingReader) Read(p []byte) (int, error) {
	r.reads++
	if r.data == "" {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (b runModuleRuntimeTestBackend) Spec() ProviderSpec { return b.spec }
func (b runModuleRuntimeTestBackend) Warmup(context.Context, WarmupRequest) error {
	return nil
}
func (b runModuleRuntimeTestBackend) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	runModuleRuntimeTestRequests = append(runModuleRuntimeTestRequests, req)
	if runModuleRuntimeTestWork != nil {
		if err := runModuleRuntimeTestWork(ctx); err != nil {
			return RunResult{}, err
		}
	}
	if req.Observation != nil {
		fmt.Fprintln(b.rt.Stderr, "fixture provider planning")
		req.Observation.Phase(RunPhaseCommand)
		stdout, stderr := req.Observation.CommandWriters(b.rt.Stdout, b.rt.Stderr, RunOutputProvider)
		fmt.Fprintln(stdout, "fixture command stdout")
		fmt.Fprintln(stderr, "fixture command stderr")
	}
	return RunResult{Provider: b.spec.Name, LeaseID: "mod_test", Slug: "module-runtime-test"}, nil
}
func (b runModuleRuntimeTestBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	return nil, nil
}
func (b runModuleRuntimeTestBackend) Status(context.Context, StatusRequest) (StatusView, error) {
	return StatusView{}, nil
}
func (b runModuleRuntimeTestBackend) Stop(context.Context, StopRequest) error {
	return nil
}

func TestRunNoSyncRequestsExistingLeasePreparation(t *testing.T) {
	for _, tc := range runWorkdirCases() {
		t.Run(tc.name, func(t *testing.T) {
			setupRunWorkdirCase(t, tc)
			runPrepareTestResolveRequests = nil

			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-prepare-test",
				"--id", "cbx_existing",
				"--no-sync",
				"--", "true",
			})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 9 || !strings.Contains(exitErr.Message, "resolve captured") {
				t.Fatalf("run error=%v, want backend resolve proof\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if strings.Contains(exitErr.Message, "native Jujutsu workspace") {
				t.Fatalf("--no-sync triggered native Jujutsu guard: %q", exitErr.Message)
			}
			if len(runPrepareTestResolveRequests) != 1 {
				t.Fatalf("resolve requests=%#v, want one", runPrepareTestResolveRequests)
			}
			if got := runPrepareTestResolveRequests[0]; got.ID != "cbx_existing" || !got.Prepare {
				t.Fatalf("resolve request=%#v, want existing id with Prepare", got)
			}
		})
	}
}

func TestRunWorkdirFailsBeforeExistingLeaseResolveAndPrepare(t *testing.T) {
	for _, tc := range runWorkdirCases() {
		t.Run(tc.name, func(t *testing.T) {
			setupRunWorkdirCase(t, tc)
			runPrepareTestResolveRequests = nil

			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-prepare-test",
				"--id", "cbx_existing",
				"--", "true",
			})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 6 || !strings.Contains(exitErr.Message, tc.diagnostic) {
				t.Fatalf("error=%v, want %s exit 6\nstdout=%s\nstderr=%s", err, tc.name, stdout.String(), stderr.String())
			}
			if len(runPrepareTestResolveRequests) != 0 {
				t.Fatalf("Resolve/Prepare called before local manifest failure: %#v", runPrepareTestResolveRequests)
			}
		})
	}
}

func TestRunNonGitFreshPRStillResolvesExistingLease(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Chdir(dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	runPrepareTestResolveRequests = nil

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-prepare-test",
		"--id", "cbx_existing",
		"--fresh-pr", "example-org/my-app#123",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 9 || !strings.Contains(exitErr.Message, "resolve captured") {
		t.Fatalf("run error=%v, want resolve-captured exit\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if len(runPrepareTestResolveRequests) != 1 || !runPrepareTestResolveRequests[0].Prepare {
		t.Fatalf("fresh-PR run did not reach Resolve/Prepare: %#v", runPrepareTestResolveRequests)
	}
}

func TestRunWithExistingLeaseRoutesProviderFromClaim(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_PROVIDER", "hetzner")
	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	const leaseID = "cbx_1257abcdefff"
	if err := ClaimLeaseForRepoProvider(leaseID, "claim-routed", "run-prepare-test", repo.Root, time.Minute, false); err != nil {
		t.Fatal(err)
	}

	runPrepareTestResolveRequests = nil
	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--id", leaseID,
		"--no-sync",
		"--",
		"true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 9 || !strings.Contains(exitErr.Message, "resolve captured") {
		t.Fatalf("run error=%v, want claim-routed resolve-captured exit; stderr=%s", err, stderr.String())
	}
	if len(runPrepareTestResolveRequests) != 1 {
		t.Fatalf("resolve requests=%#v, want one", runPrepareTestResolveRequests)
	}
	if got := runPrepareTestResolveRequests[0]; got.ID != leaseID || !got.Prepare {
		t.Fatalf("resolve request=%#v, want claim-routed existing id with Prepare", got)
	}
}

func TestFormatRunSummary(t *testing.T) {
	endToEndStartedAt := time.Unix(0, 0)
	got := formatRunSummary(runTimings{
		started:           endToEndStartedAt.Add(1500 * time.Millisecond),
		endToEndStartedAt: endToEndStartedAt,
		lease:             time.Second,
		sync:              1200 * time.Millisecond,
		command:           3400 * time.Millisecond,
		syncSteps: syncStepTimings{
			manifest: 20 * time.Millisecond,
			rsync:    900 * time.Millisecond,
		},
		syncSkipped: true,
	}, 5*time.Second, 7)
	for _, want := range []string{
		"run summary",
		"sync=1.2s",
		"command=3.4s",
		"total=5s",
		"end_to_end=6.5s",
		"sync_skipped=true",
		"exit=7",
		"sync_steps=manifest:20ms,rsync:900ms",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q in %q", want, got)
		}
	}
}

func TestFormatRunSummaryIncludesGitHydrateSkipReason(t *testing.T) {
	got := formatRunSummary(runTimings{
		sync: 2 * time.Second,
		syncSteps: syncStepTimings{
			gitHydrateSkipped:    true,
			gitHydrateSkipReason: "remote base current",
		},
	}, 3*time.Second, 0)
	if !strings.Contains(got, "git_hydrate:skipped_remote_base_current") {
		t.Fatalf("summary missing git hydrate skip reason: %q", got)
	}
}

func TestFormatRunSummaryNoSync(t *testing.T) {
	got := formatRunSummary(runTimings{
		syncSkipped: true,
	}, 500*time.Millisecond, 0)
	for _, want := range []string{
		"sync=0s",
		"sync_skipped=true",
		"exit=0",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q in %q", want, got)
		}
	}
}

func TestShouldReplaceLeaseAfterBeforeCommandSSHFailure(t *testing.T) {
	waitErr := Exit(5, "timed out waiting for SSH on 203.0.113.10 during before command")
	otherErr := Exit(6, "rsync failed")
	tests := []struct {
		name            string
		err             error
		acquired        bool
		useCoordinator  bool
		explicitLeaseID bool
		keep            bool
		keepOnFailure   bool
		noSync          bool
		syncOnly        bool
		stopAfter       string
		requestedSlug   string
		want            bool
	}{
		{name: "fresh coordinator one shot", err: waitErr, acquired: true, useCoordinator: true, want: true},
		{name: "wrong error", err: otherErr, acquired: true, useCoordinator: true},
		{name: "direct backend", err: waitErr, acquired: true},
		{name: "existing lease", err: waitErr, acquired: true, useCoordinator: true, explicitLeaseID: true},
		{name: "kept lease", err: waitErr, acquired: true, useCoordinator: true, keep: true},
		{name: "keep on failure", err: waitErr, acquired: true, useCoordinator: true, keepOnFailure: true},
		{name: "no sync", err: waitErr, acquired: true, useCoordinator: true, noSync: true},
		{name: "sync only", err: waitErr, acquired: true, useCoordinator: true, syncOnly: true},
		{name: "custom slug", err: waitErr, acquired: true, useCoordinator: true, requestedSlug: "qa-smoke"},
		{name: "stop after failure", err: waitErr, acquired: true, useCoordinator: true, stopAfter: "failure", want: true},
		{name: "stop after success", err: waitErr, acquired: true, useCoordinator: true, stopAfter: "success"},
		{name: "stop after never", err: waitErr, acquired: true, useCoordinator: true, stopAfter: "never"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldReplaceLeaseAfterBeforeCommandSSHFailure(tt.err, tt.acquired, tt.useCoordinator, tt.explicitLeaseID, tt.keep, tt.keepOnFailure, tt.noSync, tt.syncOnly, tt.stopAfter, tt.requestedSlug)
			if got != tt.want {
				t.Fatalf("shouldReplaceLeaseAfterBeforeCommandSSHFailure()=%t, want %t", got, tt.want)
			}
		})
	}
}

func TestTimingJSONShape(t *testing.T) {
	var buf bytes.Buffer
	endToEndStartedAt := time.Unix(0, 0)
	err := writeTimingJSON(&buf, timingReportFromRun("aws", "cbx_123", "blue-crab", runTimings{
		started:           endToEndStartedAt.Add(2600 * time.Millisecond),
		endToEndStartedAt: endToEndStartedAt,
		lease:             2300 * time.Millisecond,
		bootstrap:         700 * time.Millisecond,
		sync:              1200 * time.Millisecond,
		command:           3400 * time.Millisecond,
		syncSteps: syncStepTimings{
			rsync:                900 * time.Millisecond,
			gitHydrateSkipped:    true,
			gitHydrateSkipReason: "marker base current",
		},
		syncSkipped: true,
	}, 5*time.Second, 7))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Provider    string `json:"provider"`
		LeaseID     string `json:"leaseId"`
		LeaseMs     int64  `json:"leaseMs"`
		BootstrapMs int64  `json:"bootstrapMs"`
		SyncMs      int64  `json:"syncMs"`
		CommandMs   int64  `json:"commandMs"`
		TotalMs     int64  `json:"totalMs"`
		EndToEndMs  int64  `json:"endToEndMs"`
		ExitCode    int    `json:"exitCode"`
		RunStatus   string `json:"runStatus"`
		ErrorKind   string `json:"errorKind"`
		SyncSkipped bool   `json:"syncSkipped"`
		SyncPhases  []struct {
			Name    string `json:"name"`
			Ms      int64  `json:"ms"`
			Skipped bool   `json:"skipped"`
			Reason  string `json:"reason"`
		} `json:"syncPhases"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Provider != "aws" || got.LeaseID != "cbx_123" || got.LeaseMs != 2300 || got.BootstrapMs != 700 || got.SyncMs != 1200 || got.CommandMs != 3400 || got.TotalMs != 5000 || got.EndToEndMs != 7600 || got.ExitCode != 7 || !got.SyncSkipped {
		t.Fatalf("unexpected report: %#v", got)
	}
	if got.RunStatus != "failed" || got.ErrorKind != "command-exit" {
		t.Fatalf("runStatus/errorKind=%q/%q", got.RunStatus, got.ErrorKind)
	}
	if len(got.SyncPhases) != 2 || got.SyncPhases[1].Name != "git_hydrate" || !got.SyncPhases[1].Skipped || got.SyncPhases[1].Reason != "marker base current" {
		t.Fatalf("unexpected phases: %#v", got.SyncPhases)
	}
}

func TestTimingJSONDefaultsSuccessfulRunStatus(t *testing.T) {
	var buf bytes.Buffer
	if err := writeTimingJSON(&buf, timingReportFromRun("aws", "cbx_123", "blue-crab", runTimings{}, time.Second, 0)); err != nil {
		t.Fatal(err)
	}
	var got TimingReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.RunStatus != RunStatusSucceeded || got.ErrorKind != RunErrorNone {
		t.Fatalf("runStatus/errorKind=%q/%q", got.RunStatus, got.ErrorKind)
	}
	if strings.Contains(buf.String(), `"errorKind"`) {
		t.Fatalf("successful timing JSON should omit errorKind: %s", buf.String())
	}
}

func TestTimingJSONPreservesProviderOutcome(t *testing.T) {
	var buf bytes.Buffer
	report := timingReportFromRun("sandbox", "cbx_123", "blue-crab", runTimings{}, time.Second, 1)
	report.RunStatus = RunStatusTimedOut
	report.ErrorKind = RunErrorTimeout
	if err := writeTimingJSON(&buf, report); err != nil {
		t.Fatal(err)
	}
	var got TimingReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.RunStatus != RunStatusTimedOut || got.ErrorKind != RunErrorTimeout {
		t.Fatalf("runStatus/errorKind=%q/%q", got.RunStatus, got.ErrorKind)
	}
}

func TestTimingJSONIncludesActionsRunURLWhenAvailable(t *testing.T) {
	var buf bytes.Buffer
	err := writeTimingJSON(&buf, timingReportFromRunWithActionsURL("aws", "cbx_123", "blue-crab", runTimings{
		sync:    1200 * time.Millisecond,
		command: 3400 * time.Millisecond,
	}, 5*time.Second, 0, "https://github.com/openclaw/openclaw/actions/runs/123"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ActionsRunURL string `json:"actionsRunUrl"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ActionsRunURL != "https://github.com/openclaw/openclaw/actions/runs/123" {
		t.Fatalf("actionsRunUrl=%q", got.ActionsRunURL)
	}
}

func TestTimingJSONIncludesLabelWhenAvailable(t *testing.T) {
	var buf bytes.Buffer
	report := timingReportFromRun("aws", "cbx_123", "blue-crab", runTimings{}, time.Second, 0)
	report.Label = "update flow smoke"
	if err := writeTimingJSON(&buf, report); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Label != "update flow smoke" {
		t.Fatalf("label=%q", got.Label)
	}
}

func TestRunCommandRejectsUnsupportedDelegatedCaptureOptions(t *testing.T) {
	clearConfigEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CRABBOX_CONFIG", "")

	tests := []struct {
		name     string
		provider string
		args     []string
		want     string
	}{
		{name: "daytona capture stdout", provider: "daytona", args: []string{"--capture-stdout", "stdout.bin"}, want: "daytona delegates run execution; --capture-stdout is not supported"},
		{name: "islo capture stdout", provider: "islo", args: []string{"--capture-stdout", "stdout.bin"}, want: "islo delegates run execution; --capture-stdout is not supported"},
		{name: "e2b capture stdout", provider: "e2b", args: []string{"--capture-stdout", "stdout.bin"}, want: "e2b delegates run execution; --capture-stdout is not supported"},
		{name: "daytona capture stderr", provider: "daytona", args: []string{"--capture-stderr", "stderr.bin"}, want: "daytona delegates run execution; --capture-stderr is not supported"},
		{name: "islo capture on fail", provider: "islo", args: []string{"--capture-on-fail"}, want: "islo delegates run execution; --capture-on-fail is not supported"},
		{name: "daytona download", provider: "daytona", args: []string{"--download", "/tmp/proof=proof.bin"}, want: "daytona delegates run execution; --download is not supported"},
		{name: "islo unsafe download", provider: "islo", args: []string{"--download", "/tmp/proof=proof.bin"}, want: "--download for delegated providers requires a safe relative file path"},
		{name: "e2b download", provider: "e2b", args: []string{"--download", "/tmp/proof=proof.bin"}, want: "e2b delegates run execution; --download is not supported"},
		{name: "daytona require artifact", provider: "daytona", args: []string{"--require-artifact", "reports/data/manifest.json"}, want: "daytona delegates run execution; --require-artifact is not supported"},
		{name: "islo unsafe require artifact", provider: "islo", args: []string{"--require-artifact", "../manifest.json"}, want: "--require-artifact contains unsupported characters or non-relative path"},
		{name: "e2b require artifact", provider: "e2b", args: []string{"--require-artifact", "reports/data/manifest.json"}, want: "e2b delegates run execution; --require-artifact is not supported"},
		{name: "e2b stop after", provider: "e2b", args: []string{"--stop-after", "never"}, want: "e2b delegates run execution; --stop-after is not supported"},
		{name: "islo script", provider: "islo", args: []string{"--script", "testdata/missing.sh"}, want: "islo delegates run execution; --script is not supported"},
		{name: "blacksmith script", provider: "blacksmith", args: []string{"--script", "testdata/missing.sh"}, want: "blacksmith-testbox delegates run execution; --script is not supported"},
		{name: "e2b fresh pr", provider: "e2b", args: []string{"--fresh-pr", "example-org/my-app#1"}, want: "e2b delegates sync; --fresh-pr is not supported"},
		{name: "e2b full resync", provider: "e2b", args: []string{"--full-resync"}, want: "e2b delegates sync; --full-resync is not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := App{Stdout: &stdout, Stderr: &stderr}
			args := append([]string{"--provider", tt.provider}, tt.args...)
			args = append(args, "--", "true")
			err := app.runCommand(context.Background(), args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
				t.Fatalf("error=%v, want exit 2", err)
			}
			if !strings.Contains(exitErr.Message, tt.want) {
				t.Fatalf("message=%q want %q", exitErr.Message, tt.want)
			}
		})
	}
}

func TestRunCommandAcceptsE2BLeaseOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.runCommand(t.Context(), []string{"--provider", "e2b", "--keep", "--lease-output", path, "--", "true"}); err != nil {
		t.Fatalf("runCommand: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read lease output: %v", err)
	}
	var session RunSessionHandle
	if err := json.Unmarshal(data, &session); err != nil {
		t.Fatalf("parse lease output: %v", err)
	}
	if session.Provider != "e2b" || session.LeaseID != "tbx_test" || !session.Kept || session.CleanupCommand == "" {
		t.Fatalf("session=%#v", session)
	}
}

func TestRunCommandWorkspaceOwnerInspectPreservesOrOverridesRemoteExit(t *testing.T) {
	for _, tt := range []struct {
		name, inspect string
		wantCode      int
		wantMessage   string
	}{
		{name: "clean", wantCode: 23, wantMessage: "remote command exited 23"},
		{name: "ambiguous", inspect: "AMBIGUOUS", wantCode: 7, wantMessage: "ambiguous"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setupLocalContainerRunSessionTest(t, "#!/bin/sh\ncase \"$1\" in *\"exit 23\"*) exit 23;; esac\nexit 0\n")
			t.Setenv("CRABBOX_FAKE_OWNER_INSPECT", tt.inspect)
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-env-profile-test", "--no-sync", "--no-hydrate", "--keep", "--shell", "--", "exit 23",
			})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != tt.wantCode || !strings.Contains(exitErr.Message, tt.wantMessage) {
				t.Fatalf("error=%v want exit=%d containing %q\nstdout=%s\nstderr=%s", err, tt.wantCode, tt.wantMessage, stdout.String(), stderr.String())
			}
		})
	}
}

const localContainerRunSessionTestLeaseID = "cbx_1260abc12345"

func setupLocalContainerRunSessionTest(t *testing.T, commandScript string) (string, LeaseTarget) {
	t.Helper()
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	if strings.TrimSpace(commandScript) == "" {
		commandScript = "#!/bin/sh\nexit 0\n"
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, commandScript)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
	lease := LeaseTarget{
		LeaseID: localContainerRunSessionTestLeaseID,
		Server: Server{
			CloudID:  "container-secret-id",
			Provider: "local-container",
			Labels: map[string]string{
				"lease":             localContainerRunSessionTestLeaseID,
				"provider":          "local-container",
				"slug":              "session-slug",
				"state":             "ready",
				"target":            targetLinux,
				"provider_metadata": "provider-metadata-secret",
			},
		},
		SSH: SSHTarget{
			User:           "crabbox",
			Host:           "secret-host.invalid",
			Port:           "22",
			Key:            "/tmp/private-secret-key",
			TargetOS:       targetLinux,
			SSHConfigProxy: true,
		},
	}
	runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) { return lease, nil }
	runEnvProfileTestAcquireHook = nil
	runEnvProfileTestReleaseHook = nil
	runEnvProfileTestReleaseRequestHook = nil
	runEnvProfileTestTouchHook = nil
	runEnvProfileTestReleaseErr = nil
	t.Cleanup(func() {
		runEnvProfileTestAcquireLease = nil
		runEnvProfileTestAcquireHook = nil
		runEnvProfileTestReleaseHook = nil
		runEnvProfileTestReleaseRequestHook = nil
		runEnvProfileTestTouchHook = nil
		runEnvProfileTestReleaseErr = nil
		RemoveLeaseClaim(localContainerRunSessionTestLeaseID)
	})
	return dir, lease
}

func readRunSessionHandleTest(t *testing.T, path string) (RunSessionHandle, map[string]json.RawMessage, []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read lease output: %v", err)
	}
	var session RunSessionHandle
	if err := json.Unmarshal(data, &session); err != nil {
		t.Fatalf("parse lease output: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("parse lease output fields: %v", err)
	}
	return session, fields, data
}

func installRunSessionValidationFailureMarkers(t *testing.T, dir string) (string, string) {
	t.Helper()
	commandMarker := filepath.Join(dir, "command-ran")
	syncMarker := filepath.Join(dir, "sync-ran")
	t.Setenv("CRABBOX_COMMAND_MARKER", commandMarker)
	t.Setenv("CRABBOX_SYNC_MARKER", syncMarker)
	if err := os.WriteFile(filepath.Join(dir, "rsync"), []byte("#!/bin/sh\n: > \"$CRABBOX_SYNC_MARKER\"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return commandMarker, syncMarker
}

func assertRunSessionValidationStoppedBeforeWork(t *testing.T, sessionPath, commandMarker, syncMarker string) {
	t.Helper()
	for label, path := range map[string]string{
		"lease output": sessionPath,
		"user command": commandMarker,
		"sync":         syncMarker,
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s unexpectedly exists after validation failure: %v", label, err)
		}
	}
}

func TestRunCommandWritesFreshLocalContainerLeaseOutputAfterClaim(t *testing.T) {
	dir, _ := setupLocalContainerRunSessionTest(t, "")
	path := filepath.Join(dir, "session.json")
	releases := 0
	runEnvProfileTestReleaseHook = func() error {
		releases++
		return nil
	}
	touchObserved := false
	runEnvProfileTestTouchHook = func(req TouchRequest) error {
		if _, exists, err := ReadLeaseClaimWithPresence(req.Lease.LeaseID); err != nil || !exists {
			return fmt.Errorf("touch observed before exact claim: exists=%t err=%v", exists, err)
		}
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("touch observed before lease output: %w", err)
		}
		touchObserved = true
		return nil
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", "local-container",
		"--keep",
		"--no-sync",
		"--no-hydrate",
		"--lease-output", path,
		"--", "true",
	})
	if err != nil {
		t.Fatalf("runCommand: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if !touchObserved {
		t.Fatal("post-claim touch did not observe the lease output")
	}
	if releases != 0 {
		t.Fatalf("retained run released lease %d time(s)", releases)
	}

	session, fields, data := readRunSessionHandleTest(t, path)
	if session.Provider != "local-container" || session.LeaseID != localContainerRunSessionTestLeaseID || session.Slug != "session-slug" || session.Reused || !session.Kept {
		t.Fatalf("session=%#v", session)
	}
	if !regexp.MustCompile(`^run_[a-f0-9]{32}$`).MatchString(session.RunID) {
		t.Fatalf("runId=%q", session.RunID)
	}
	if want := "crabbox stop --provider local-container --target linux --id " + localContainerRunSessionTestLeaseID; session.CleanupCommand != want {
		t.Fatalf("cleanupCommand=%q want %q", session.CleanupCommand, want)
	}
	wantFields := map[string]bool{"provider": true, "leaseId": true, "slug": true, "reused": true, "kept": true, "runId": true, "cleanupCommand": true}
	if len(fields) != len(wantFields) {
		t.Fatalf("lease output fields=%v", fields)
	}
	for key := range fields {
		if !wantFields[key] {
			t.Fatalf("unexpected lease output field %q", key)
		}
	}
	for _, secret := range []string{"container-secret-id", "secret-host.invalid", "/tmp/private-secret-key", "provider-metadata-secret", "workdir", "keyPath", "claim"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("lease output contains forbidden value %q: %s", secret, data)
		}
	}
}

func TestRunCommandWritesReusedLocalContainerLeaseOutput(t *testing.T) {
	for _, stopAfter := range []string{"", "never"} {
		name := blank(stopAfter, "default")
		t.Run(name, func(t *testing.T) {
			dir, _ := setupLocalContainerRunSessionTest(t, "")
			path := filepath.Join(dir, "session.json")
			releases := 0
			runEnvProfileTestReleaseHook = func() error {
				releases++
				return nil
			}
			args := []string{
				"--provider", "local-container",
				"--id", localContainerRunSessionTestLeaseID,
				"--no-sync",
				"--no-hydrate",
				"--lease-output", path,
			}
			if stopAfter != "" {
				args = append(args, "--stop-after", stopAfter)
			}
			args = append(args, "--", "true")
			var stdout, stderr bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), args); err != nil {
				t.Fatalf("runCommand: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			session, _, _ := readRunSessionHandleTest(t, path)
			if !session.Reused || !session.Kept || session.LeaseID != localContainerRunSessionTestLeaseID {
				t.Fatalf("session=%#v", session)
			}
			if releases != 0 {
				t.Fatalf("reused run released lease %d time(s)", releases)
			}
		})
	}
}

func TestRunCommandWritesBrokeredReusedAWSLeaseOutputBeforeCommand(t *testing.T) {
	for _, tc := range []struct {
		name          string
		createRunFail bool
	}{
		{name: "success"},
		{name: "create run failure", createRunFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			t.Chdir(dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			runGit(t, dir, "init")
			runGit(t, dir, "config", "user.email", "test@example.com")
			runGit(t, dir, "config", "user.name", "Test")
			writeFile(t, filepath.Join(dir, "README.md"), "fixture\n")
			runGit(t, dir, "add", ".")
			runGit(t, dir, "commit", "-m", "fixture")

			const (
				leaseID = "cbx_aws_session"
				slug    = "aws-session"
			)
			sessionPath := filepath.Join(dir, "session.json")
			commandMarker := filepath.Join(dir, "command-ran")
			sshPath := filepath.Join(dir, "ssh")
			installWorkspaceOwnerAwareSSH(t, sshPath, `#!/bin/sh
case "$1" in
  *session-command-sentinel*)
    test -s "$CRABBOX_TEST_LEASE_OUTPUT" || exit 91
    : > "$CRABBOX_TEST_COMMAND_MARKER"
    ;;
esac
/bin/cat >/dev/null || true
exit 0
`)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_TEST_LEASE_OUTPUT", sessionPath)
			t.Setenv("CRABBOX_TEST_COMMAND_MARKER", commandMarker)

			lease := CoordinatorLease{
				ID:                 leaseID,
				Slug:               slug,
				Provider:           "aws",
				TargetOS:           targetLinux,
				State:              "active",
				Host:               "127.0.0.1",
				SSHUser:            "crabbox",
				SSHPort:            startTCPReadinessFixture(t),
				SSHHostKey:         "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICFNHmH+uXzuQadD4Pg9JhPQvl5fkM4L9spUDQ/mI+pc",
				WorkRoot:           "/work/crabbox",
				IdleTimeoutSeconds: 1800,
				ExpiresAt:          time.Now().Add(time.Hour).Format(time.RFC3339Nano),
			}
			var (
				admittedRunID  atomic.Value
				mu             sync.Mutex
				createRunCalls atomic.Int32
				storedReceipt  terminalRunReceipt
			)
			startedAt := time.Now().UTC().Format(time.RFC3339Nano)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				runID := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/runs/"), "/", 2)[0]
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
					http.NotFound(w, r)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/leases/"+leaseID:
					_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
				case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/"+runID:
					createRunCalls.Add(1)
					if tc.createRunFail {
						http.Error(w, "run store unavailable", http.StatusServiceUnavailable)
						return
					}
					var body struct {
						LeaseID       string   `json:"leaseID"`
						Command       []string `json:"command"`
						CommandSHA256 string   `json:"commandSHA256"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					if body.LeaseID != leaseID {
						http.Error(w, "wrong lease", http.StatusBadRequest)
						return
					}
					admittedRunID.Store(runID)
					_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
						ID: runID, LeaseID: leaseID, Provider: "aws", State: "running", Phase: "starting", Command: body.Command, CommandSHA256: body.CommandSHA256,
						StartedAt: startedAt,
					}})
				case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/events":
					_ = json.NewEncoder(w).Encode(map[string]any{"event": CoordinatorRunEvent{
						RunID: runID, Seq: 1, Type: "run.event", CreatedAt: startedAt,
					}})
				case r.Method == http.MethodPost && r.URL.Path == "/v1/leases/"+leaseID+"/heartbeat":
					_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
				case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/finish":
					var body struct {
						Receipt terminalRunReceipt `json:"receipt"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					mu.Lock()
					storedReceipt = body.Receipt
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
						ID: runID, LeaseID: leaseID, Provider: "aws", State: "succeeded",
						StartedAt: startedAt,
					}})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/"+runID+"/receipt":
					mu.Lock()
					receipt := storedReceipt
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"receipt": receipt})
				default:
					http.Error(w, r.Method+" "+r.URL.Path, http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")
			testAWSBackendOverride = testSSHBackend{spec: testAWSProvider{}.Spec()}
			t.Cleanup(func() {
				testAWSBackendOverride = nil
				RemoveLeaseClaim(leaseID)
			})
			disableRunAdmissionBackoff(t)

			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
				"--provider", "aws",
				"--id", leaseID,
				"--no-sync",
				"--no-hydrate",
				"--lease-output", sessionPath,
				"--", "session-command-sentinel",
			})
			wantCalls := int32(1)
			if tc.createRunFail {
				wantCalls = runAdmissionAttempts
			}
			if calls := createRunCalls.Load(); calls != wantCalls {
				t.Fatalf("create run calls=%d, wrong bounded count; error=%v\nstdout=%s\nstderr=%s", calls, err, stdout.String(), stderr.String())
			}
			if tc.createRunFail {
				var exitErr ExitError
				if !AsExitError(err, &exitErr) || exitErr.Code != 7 || !strings.Contains(exitErr.Message, "unavailable before command") {
					t.Fatalf("error=%v, want exit 7 coordinator handle failure\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
				}
				assertRunSessionValidationStoppedBeforeWork(t, sessionPath, commandMarker, filepath.Join(dir, "unused-sync-marker"))
				return
			}
			if err != nil {
				t.Fatalf("runCommand: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(commandMarker); err != nil {
				t.Fatalf("command marker: %v", err)
			}
			session, _, _ := readRunSessionHandleTest(t, sessionPath)
			if session.Provider != "aws" || session.LeaseID != leaseID || session.Slug != slug || !session.Reused || !session.Kept {
				t.Fatalf("session=%#v", session)
			}
			runID, _ := admittedRunID.Load().(string)
			if session.RunID != runID || len(runID) != 36 {
				t.Fatalf("runId=%q want %q", session.RunID, runID)
			}
			if want := "crabbox stop --provider aws --target linux --id " + leaseID; session.CleanupCommand != want {
				t.Fatalf("cleanupCommand=%q want %q", session.CleanupCommand, want)
			}
			client := CoordinatorClient{BaseURL: server.URL, Token: "test-token", Client: server.Client()}
			receipt, err := client.RunReceipt(t.Context(), runID)
			if err != nil {
				t.Fatalf("retrieve persisted receipt: %v", err)
			}
			if receipt.SchemaVersion != terminalReceiptSchemaVersion || receipt.ReceiptType != terminalReceiptType {
				t.Fatalf("receipt schema=%d type=%q", receipt.SchemaVersion, receipt.ReceiptType)
			}
			if receipt.Provider != "aws" || receipt.LeaseID != leaseID || receipt.RunID != runID {
				t.Fatalf("receipt identity=%#v", receipt)
			}
			if strings.TrimSpace(receipt.Signer) == "" || strings.TrimSpace(receipt.Signature) == "" {
				t.Fatalf("receipt missing signer or signature: %#v", receipt)
			}
		})
	}
}

func TestRunCommandLocalContainerLeaseOutputValidationFailureReleasesFreshLease(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		configure   func(*testing.T, string)
		mutateLease func(*LeaseTarget)
		want        string
	}{
		{
			name: "managed capability",
			args: []string{"--desktop"},
			want: "was not created with desktop=true",
		},
		{
			name: "native Windows profile doctor",
			args: []string{"--profile", "qa"},
			configure: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "missing.yaml"), []byte(`
profiles:
  qa:
    doctor:
      enabled: true
      tools: [node]
`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			mutateLease: func(lease *LeaseTarget) {
				lease.Server.Labels["target"] = targetWindows
				lease.Server.Labels["windows_mode"] = windowsModeNormal
				lease.SSH.TargetOS = targetWindows
				lease.SSH.WindowsMode = windowsModeNormal
			},
			want: "profile doctor is not supported for native Windows targets",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, lease := setupLocalContainerRunSessionTest(t, "#!/bin/sh\ncase \"$1\" in *session-should-not-run*) : > \"$CRABBOX_COMMAND_MARKER\" ;; esac\nexit 0\n")
			if tc.configure != nil {
				tc.configure(t, dir)
			}
			if tc.mutateLease != nil {
				tc.mutateLease(&lease)
				runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) { return lease, nil }
			}
			path := filepath.Join(dir, "session.json")
			commandMarker, syncMarker := installRunSessionValidationFailureMarkers(t, dir)
			releases := 0
			runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
				releases++
				if req.Lease.LeaseID != localContainerRunSessionTestLeaseID || req.Lease.Server.CloudID != "container-secret-id" {
					t.Errorf("released unexpected lease: %#v", req.Lease)
				}
				return nil
			}

			args := []string{
				"--provider", "local-container",
				"--keep",
				"--lease-output", path,
			}
			args = append(args, tc.args...)
			args = append(args, "--", "session-should-not-run")
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v want %q\nstdout=%s\nstderr=%s", err, tc.want, stdout.String(), stderr.String())
			}
			if releases != 1 {
				t.Fatalf("fresh unreported lease released %d time(s), want 1", releases)
			}
			assertRunSessionValidationStoppedBeforeWork(t, path, commandMarker, syncMarker)
			if _, exists, readErr := ReadLeaseClaimWithPresence(localContainerRunSessionTestLeaseID); readErr != nil || exists {
				t.Fatalf("claim after validation failure exists=%t err=%v", exists, readErr)
			}
		})
	}
}

func TestRunCommandLocalContainerLeaseOutputValidationFailureDoesNotReleaseReusedLease(t *testing.T) {
	dir, _ := setupLocalContainerRunSessionTest(t, "#!/bin/sh\ncase \"$1\" in *session-should-not-run*) : > \"$CRABBOX_COMMAND_MARKER\" ;; esac\nexit 0\n")
	path := filepath.Join(dir, "session.json")
	commandMarker, syncMarker := installRunSessionValidationFailureMarkers(t, dir)
	releases := 0
	runEnvProfileTestReleaseHook = func() error {
		releases++
		return nil
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", "local-container",
		"--id", localContainerRunSessionTestLeaseID,
		"--lease-output", path,
		"--desktop",
		"--", "session-should-not-run",
	})
	if err == nil || !strings.Contains(err.Error(), "was not created with desktop=true") {
		t.Fatalf("error=%v want managed-capability validation failure\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if releases != 0 {
		t.Fatalf("reused lease released %d time(s), want 0", releases)
	}
	assertRunSessionValidationStoppedBeforeWork(t, path, commandMarker, syncMarker)
}

func TestRunCommandLocalContainerLeaseOutputCleanupFailurePreservesValidationError(t *testing.T) {
	dir, _ := setupLocalContainerRunSessionTest(t, "#!/bin/sh\ncase \"$1\" in *session-should-not-run*) : > \"$CRABBOX_COMMAND_MARKER\" ;; esac\nexit 0\n")
	path := filepath.Join(dir, "session.json")
	commandMarker, syncMarker := installRunSessionValidationFailureMarkers(t, dir)
	releases := 0
	runEnvProfileTestReleaseHook = func() error {
		releases++
		return errors.New("release failure sentinel")
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", "local-container",
		"--keep",
		"--lease-output", path,
		"--desktop",
		"--", "session-should-not-run",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "was not created with desktop=true") {
		t.Fatalf("error=%v want original exit 2 managed-capability failure", err)
	}
	if strings.Contains(err.Error(), "release failure sentinel") {
		t.Fatalf("cleanup failure replaced original validation error: %v", err)
	}
	if releases != 1 {
		t.Fatalf("fresh unreported lease release attempts=%d, want 1", releases)
	}
	if got := stderr.String(); !strings.Contains(got, "lease cleanup stopped=false") || !strings.Contains(got, `error="release failure sentinel"`) {
		t.Fatalf("cleanup failure not reported with lifecycle convention: %q", got)
	}
	assertRunSessionValidationStoppedBeforeWork(t, path, commandMarker, syncMarker)
}

func TestRunCommandRejectsLocalContainerLeaseOutputStopPoliciesBeforeAcquisition(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "fresh auto", args: nil, want: "requires --keep"},
		{name: "fresh keep on failure", args: []string{"--keep-on-failure"}, want: "requires --keep"},
		{name: "fresh stop success", args: []string{"--keep", "--stop-after", "success"}, want: "may release it"},
		{name: "fresh stop failure", args: []string{"--keep", "--stop-after", "failure"}, want: "may release it"},
		{name: "fresh stop always", args: []string{"--keep", "--stop-after", "always"}, want: "may release it"},
		{name: "reused stop success", args: []string{"--id", localContainerRunSessionTestLeaseID, "--stop-after", "success"}, want: "may release it"},
		{name: "reused stop failure", args: []string{"--id", localContainerRunSessionTestLeaseID, "--stop-after", "failure"}, want: "may release it"},
		{name: "reused stop always", args: []string{"--id", localContainerRunSessionTestLeaseID, "--stop-after", "always"}, want: "may release it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			calls := 0
			runEnvProfileTestAcquireHook = func(AcquireRequest) { calls++ }
			t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })
			args := []string{"--provider", "local-container", "--lease-output", filepath.Join(dir, "session.json")}
			args = append(args, tc.args...)
			args = append(args, "--", "true")
			err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(t.Context(), args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, tc.want) {
				t.Fatalf("error=%v want exit 2 containing %q", err, tc.want)
			}
			if calls != 0 {
				t.Fatalf("backend acquisition/resolution calls=%d, want 0", calls)
			}
		})
	}
}

func TestRunCommandRejectsReadyPoolLeaseOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "without keep", want: "requires --keep"},
		{name: "with keep", args: []string{"--keep"}, want: "--pool uses --pool-return for lifecycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			acquireCalls := 0
			runEnvProfileTestAcquireHook = func(AcquireRequest) { acquireCalls++ }
			t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })

			args := []string{
				"--provider", "local-container",
				"--pool", "shared-linux",
				"--pool-return", "drain",
				"--lease-output", filepath.Join(dir, "session.json"),
			}
			args = append(args, tc.args...)
			args = append(args, "--", "true")
			err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(t.Context(), args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, tc.want) {
				t.Fatalf("error=%v, want exit 2 containing %q", err, tc.want)
			}
			if acquireCalls != 0 {
				t.Fatalf("backend acquisition calls=%d, want 0", acquireCalls)
			}
		})
	}
}

func TestRunCommandLocalContainerLeaseOutputSurvivesCommandAndSyncFailure(t *testing.T) {
	for _, phase := range []string{"command", "sync"} {
		t.Run(phase, func(t *testing.T) {
			commandScript := "#!/bin/sh\ncase \"$1\" in *session-command-fail*) test -f \"$CRABBOX_SESSION_PATH\" || exit 98; exit 19 ;; esac\nexit 0\n"
			dir, _ := setupLocalContainerRunSessionTest(t, commandScript)
			path := filepath.Join(dir, "session.json")
			t.Setenv("CRABBOX_SESSION_PATH", path)
			releases := 0
			runEnvProfileTestReleaseHook = func() error {
				releases++
				return nil
			}
			args := []string{
				"--provider", "local-container",
				"--keep",
				"--no-hydrate",
				"--lease-output", path,
			}
			if phase == "command" {
				args = append(args, "--no-sync", "--", "session-command-fail")
			} else {
				rsyncPath := filepath.Join(dir, "rsync")
				rsyncScript := "#!/bin/sh\ntest -f \"$CRABBOX_SESSION_PATH\" || exit 98\nexit 23\n"
				if err := os.WriteFile(rsyncPath, []byte(rsyncScript), 0o755); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--", "true")
			}
			var stdout, stderr bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), args); err == nil {
				t.Fatalf("%s failure unexpectedly succeeded\nstdout=%s\nstderr=%s", phase, stdout.String(), stderr.String())
			}
			session, _, _ := readRunSessionHandleTest(t, path)
			if session.LeaseID != localContainerRunSessionTestLeaseID || !session.Kept {
				t.Fatalf("session after %s failure=%#v", phase, session)
			}
			if releases != 0 {
				t.Fatalf("reported retained lease released %d time(s) after %s failure", releases, phase)
			}
		})
	}
}

func TestRunCommandLocalContainerLeaseOutputClaimFailureReleasesFreshLease(t *testing.T) {
	dir, _ := setupLocalContainerRunSessionTest(t, "#!/bin/sh\ncase \"$1\" in *session-should-not-run*) : > \"$CRABBOX_COMMAND_MARKER\" ;; esac\nexit 0\n")
	path := filepath.Join(dir, "session.json")
	marker := filepath.Join(dir, "command-ran")
	t.Setenv("CRABBOX_COMMAND_MARKER", marker)
	runEnvProfileTestAcquireHook = func(AcquireRequest) {
		if err := ClaimLeaseForRepoProvider(
			localContainerRunSessionTestLeaseID,
			"session-slug",
			"local-container",
			filepath.Join(dir, "other-repo"),
			time.Minute,
			false,
		); err != nil {
			t.Errorf("install conflicting claim: %v", err)
		}
	}
	releases := 0
	runEnvProfileTestReleaseHook = func() error {
		releases++
		return nil
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", "local-container",
		"--keep",
		"--no-sync",
		"--no-hydrate",
		"--lease-output", path,
		"--", "session-should-not-run",
	})
	if err == nil || !strings.Contains(err.Error(), "use --reclaim") {
		t.Fatalf("error=%v want claim failure\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if releases != 1 {
		t.Fatalf("fresh unreported lease released %d time(s), want 1", releases)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("lease output exists after claim failure: %v", statErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("user command ran after claim failure: %v", statErr)
	}
}

func TestRunCommandLocalContainerLeaseOutputWriteFailureReleasesFreshLease(t *testing.T) {
	dir, _ := setupLocalContainerRunSessionTest(t, "#!/bin/sh\ncase \"$1\" in *session-should-not-run*) : > \"$CRABBOX_COMMAND_MARKER\" ;; esac\nexit 0\n")
	path := filepath.Join(dir, "session.json")
	marker := filepath.Join(dir, "command-ran")
	t.Setenv("CRABBOX_COMMAND_MARKER", marker)
	runEnvProfileTestAcquireHook = func(AcquireRequest) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Errorf("replace lease output with directory: %v", err)
		}
	}
	releasedID := ""
	runEnvProfileTestReleaseRequestHook = func(req ReleaseLeaseRequest) error {
		releasedID = req.Lease.LeaseID
		claim, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
		if !set || !exists {
			return errors.New("release did not receive the exact recorded claim")
		}
		return RemoveLeaseClaimIfUnchangedAfter(req.Lease.LeaseID, claim, nil)
	}

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", "local-container",
		"--keep",
		"--no-sync",
		"--no-hydrate",
		"--lease-output", path,
		"--", "session-should-not-run",
	})
	if err == nil || !strings.Contains(err.Error(), "write "+path) {
		t.Fatalf("error=%v want lease output write failure\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if releasedID != localContainerRunSessionTestLeaseID {
		t.Fatalf("released lease=%q want %q", releasedID, localContainerRunSessionTestLeaseID)
	}
	if _, exists, readErr := ReadLeaseClaimWithPresence(localContainerRunSessionTestLeaseID); readErr != nil || exists {
		t.Fatalf("claim residue exists=%t err=%v", exists, readErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("user command ran before output failure cleanup: %v", statErr)
	}
}

func TestRunCommandAcceptsIsloBoundedFileEvidence(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "proof.txt")
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", "islo",
		"--no-sync",
		"--require-artifact", "reports/proof.txt",
		"--download", "reports/proof.txt=" + local,
		"--",
		"true",
	})
	if err != nil {
		t.Fatalf("run err=%v\nstderr=%s", err, stderr.String())
	}
	data, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "islo-test-proof" {
		t.Fatalf("download=%q", data)
	}
	if !strings.Contains(stderr.String(), "required artifact reports/proof.txt matched=1") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestRunCommandRejectsSlugWithExistingLease(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--id", "blue-lobster",
		"--slug", "update-flow-smoke",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("err=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--slug only applies when creating a new lease") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandRejectsDelegatedScriptStdinBeforeReading(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := (App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  strings.NewReader("should-not-be-consumed"),
	}).runCommand(context.Background(), []string{"--provider", "e2b", "--script-stdin"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "e2b delegates run execution; --script is not supported") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandPassesScriptToModuleDelegatedProvider(t *testing.T) {
	clearConfigEnv(t)
	runModuleRuntimeTestRequests = nil
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Chdir(dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	script := filepath.Join(dir, "worker.mjs")
	if err := os.WriteFile(script, []byte("export default { fetch() { return new Response('ok') } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "module-runtime-test",
		"--script", script,
	})
	if err != nil {
		t.Fatalf("run error=%v stderr=%q", err, stderr.String())
	}
	if len(runModuleRuntimeTestRequests) != 1 {
		t.Fatalf("run requests=%#v, want one", runModuleRuntimeTestRequests)
	}
	req := runModuleRuntimeTestRequests[0]
	if !req.ScriptRequested || req.Script == nil {
		t.Fatalf("script not loaded in request: %#v", req)
	}
	if req.Script.Source != script || string(req.Script.Data) != "export default { fetch() { return new Response('ok') } }\n" {
		t.Fatalf("script=%#v", req.Script)
	}
	if len(req.Command) != 0 {
		t.Fatalf("command=%v, want none", req.Command)
	}
}

func TestRunCommandInjectsReservedMetadataIntoDelegatedRequest(t *testing.T) {
	clearConfigEnv(t)
	runModuleRuntimeTestRequests = nil
	t.Setenv(runEnvLeaseID, "ambient-lease")
	t.Setenv(runEnvRunID, "ambient-run")
	t.Setenv(runEnvSlug, "ambient-slug")
	script := filepath.Join(t.TempDir(), "worker.mjs")
	if err := os.WriteFile(script, []byte("export default { fetch() { return new Response('ok') } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "module-runtime-test",
		"--id", "cbx_delegated",
		"--allow-env", strings.Join(reservedRunEnvNames, ","),
		"--script", script,
	})
	if err != nil {
		t.Fatalf("run error=%v stderr=%q", err, stderr.String())
	}
	if len(runModuleRuntimeTestRequests) != 1 {
		t.Fatalf("run requests=%#v, want one", runModuleRuntimeTestRequests)
	}
	env := runModuleRuntimeTestRequests[0].Env
	if env[runEnvLeaseID] != "cbx_delegated" || env[runEnvSlug] != "" {
		t.Fatalf("delegated lease metadata=%#v", env)
	}
	if !regexp.MustCompile(`^run_[a-f0-9]{32}$`).MatchString(env[runEnvRunID]) {
		t.Fatalf("delegated run ID=%q", env[runEnvRunID])
	}
	if runModuleRuntimeTestRequests[0].RunID != env[runEnvRunID] {
		t.Fatalf("delegated request run ID=%q, env run ID=%q", runModuleRuntimeTestRequests[0].RunID, env[runEnvRunID])
	}
	for _, forbidden := range []string{"ambient-lease", "ambient-run", "ambient-slug"} {
		for _, value := range env {
			if value == forbidden {
				t.Fatalf("reserved override %q reached delegated request: %#v", forbidden, env)
			}
		}
	}
}

func TestPrintRunContextSummarySeparatesExecutionAndHistoryRunIDs(t *testing.T) {
	coord := &CoordinatorClient{BaseURL: "https://coordinator.example.test"}
	var local bytes.Buffer
	printRunContextSummary(&local, coord, Config{Provider: "aws", TargetOS: targetLinux}, Server{}, SSHTarget{}, "cbx_123", "run_local", "", "/work/repo", false, "")
	if got := local.String(); !strings.Contains(got, "run=run_local portal=- logs=-") || strings.Contains(got, "/runs/run_local") {
		t.Fatalf("local run context exposed nonexistent history URLs:\n%s", got)
	}

	var recorded bytes.Buffer
	printRunContextSummary(&recorded, coord, Config{Provider: "aws", TargetOS: targetLinux}, Server{}, SSHTarget{}, "cbx_123", "run_execution", "run_history", "/work/repo", false, "")
	for _, want := range []string{
		"run=run_execution",
		"portal=https://coordinator.example.test/portal/runs/run_history",
		"logs=https://coordinator.example.test/v1/runs/run_history/logs",
	} {
		if !strings.Contains(recorded.String(), want) {
			t.Fatalf("recorded run context missing %q:\n%s", want, recorded.String())
		}
	}
}

func TestPrintRunContextSummaryRedactsCoordinatorURLCredentials(t *testing.T) {
	username, userinfo := "fixture-user", "fixture-value"
	coord := &CoordinatorClient{BaseURL: fmt.Sprintf("https://%s:%s@coordinator.example.test/team?key=fixture-query#fixture-fragment", username, userinfo)}
	var output bytes.Buffer
	printRunContextSummary(&output, coord, Config{Provider: "aws", TargetOS: targetLinux}, Server{}, SSHTarget{}, "cbx_123", "run_execution", "run_history", "/work/repo", false, "")

	for _, want := range []string{
		"portal=https://<redacted>@coordinator.example.test/team/portal/runs/run_history",
		"logs=https://<redacted>@coordinator.example.test/team/v1/runs/run_history/logs",
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("redacted run context missing %q:\n%s", want, output.String())
		}
	}
	for _, forbidden := range []string{username, userinfo, "fixture-query", "fixture-fragment"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("run context exposed %q:\n%s", forbidden, output.String())
		}
	}
}

func TestRunCommandInjectsReservedMetadataIntoStaticSSH(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	logPath := installRecordingSSH(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	sshPort := openLoopbackSSHPort(t)
	var stdout, stderr bytes.Buffer
	args := []string{
		"--provider", "ssh",
		"--static-host", "127.0.0.1",
		"--static-port", sshPort,
		"--static-user", "runner",
		"--static-work-root", "/tmp/crabbox-static-test",
		"--no-sync",
		"--",
		"env",
	}
	for iteration := 0; iteration < 2; iteration++ {
		if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), args); err != nil {
			t.Fatalf("static SSH run %d error=%v\nstdout=%s\nstderr=%s", iteration+1, err, stdout.String(), stderr.String())
		}
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(data)
	for _, pattern := range []string{
		`CRABBOX_LEASE_ID=.*static_127-0-0-1`,
		`CRABBOX_RUN_ID=.*run_[a-f0-9]{12}`,
		`CRABBOX_SLUG=`,
	} {
		if !regexp.MustCompile(pattern).MatchString(logText) {
			t.Fatalf("static SSH metadata %q missing:\n%s", pattern, logText)
		}
	}
	if got := strings.Count(logText, "protocol_action='acquire'"); got != 2 {
		t.Fatalf("static no-id owner acquisitions=%d want 2:\n%s", got, logText)
	}
}

func TestRunCommandPassesScriptStdinToModuleDelegatedProvider(t *testing.T) {
	runModuleRuntimeTestRequests = nil
	var stdout, stderr bytes.Buffer
	err := (App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  strings.NewReader("export default { fetch() { return new Response('stdin') } }\n"),
	}).runCommand(context.Background(), []string{
		"--provider", "module-runtime-test",
		"--script-stdin",
	})
	if err != nil {
		t.Fatalf("run error=%v stderr=%q", err, stderr.String())
	}
	if len(runModuleRuntimeTestRequests) != 1 {
		t.Fatalf("run requests=%#v, want one", runModuleRuntimeTestRequests)
	}
	req := runModuleRuntimeTestRequests[0]
	if req.Script == nil || req.Script.Source != "stdin" || string(req.Script.Data) != "export default { fetch() { return new Response('stdin') } }\n" {
		t.Fatalf("script=%#v", req.Script)
	}
}

func TestRunCommandRejectsModuleDelegatedTrailingCommand(t *testing.T) {
	runModuleRuntimeTestRequests = nil
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "module-runtime-test",
		"--",
		"node",
		"worker.mjs",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "module-runtime-test executes module source; trailing shell commands are not supported") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	if len(runModuleRuntimeTestRequests) != 0 {
		t.Fatalf("delegated run should not be called: %#v", runModuleRuntimeTestRequests)
	}
}

func TestRunCommandRejectsModuleDelegatedScriptStdinTrailingCommandBeforeReading(t *testing.T) {
	runModuleRuntimeTestRequests = nil
	stdin := &countingReader{data: "export default {}"}
	var stdout, stderr bytes.Buffer
	err := (App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  stdin,
	}).runCommand(context.Background(), []string{
		"--provider", "module-runtime-test",
		"--script-stdin",
		"--",
		"echo",
		"nope",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "module-runtime-test executes module source; trailing shell commands are not supported") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	if stdin.reads != 0 {
		t.Fatalf("stdin was read %d times before delegated option validation", stdin.reads)
	}
	if len(runModuleRuntimeTestRequests) != 0 {
		t.Fatalf("delegated run should not be called: %#v", runModuleRuntimeTestRequests)
	}
}

func TestRunCommandRejectsModuleDelegatedShellBeforeReadingScriptStdin(t *testing.T) {
	runModuleRuntimeTestRequests = nil
	stdin := &countingReader{data: "export default {}"}
	var stdout, stderr bytes.Buffer
	err := (App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  stdin,
	}).runCommand(context.Background(), []string{
		"--provider", "module-runtime-test",
		"--shell",
		"--script-stdin",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "module-runtime-test executes module source; --shell is not supported") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	if stdin.reads != 0 {
		t.Fatalf("stdin was read %d times before delegated option validation", stdin.reads)
	}
	if len(runModuleRuntimeTestRequests) != 0 {
		t.Fatalf("delegated run should not be called: %#v", runModuleRuntimeTestRequests)
	}
}

func TestRunCommandRejectsDelegatedEnvHelper(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "env.profile")
	if err := os.WriteFile(profile, []byte("API_TOKEN=secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "e2b",
		"--allow-env", "API_TOKEN",
		"--env-from-profile", profile,
		"--env-helper", "live",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "e2b delegates run execution; --env-helper is not supported") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandRejectsDelegatedProfileDoctor(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".crabbox.yaml")
	t.Setenv("CRABBOX_CONFIG", cfgPath)
	if err := os.WriteFile(cfgPath, []byte(`
profiles:
  qa:
    doctor:
      enabled: true
      tools: [node]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "e2b",
		"--profile", "qa",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "e2b delegates run execution; profile doctor is not supported") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandRejectsSyncOnlyScriptStdinBeforeReading(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := (App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  strings.NewReader("should-not-be-consumed"),
	}).runCommand(context.Background(), []string{"--sync-only", "--script-stdin"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--script cannot be combined with --sync-only") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandRejectsEnvHelperWithSyncOnly(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "env.profile")
	if err := os.WriteFile(profile, []byte("API_TOKEN=secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--sync-only",
		"--allow-env", "API_TOKEN",
		"--env-from-profile", profile,
		"--env-helper", "live",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--env-helper cannot be combined with --sync-only") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandRejectsProofAndArtifactsWithSyncOnly(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "artifact glob",
			args: []string{"--sync-only", "--artifact-glob", ".artifacts/**"},
			want: "--artifact-glob cannot be combined with --sync-only",
		},
		{
			name: "require artifact",
			args: []string{"--sync-only", "--require-artifact", "reports/data/manifest.json"},
			want: "--require-artifact cannot be combined with --sync-only",
		},
		{
			name: "consecutive dots artifact glob",
			args: []string{"--sync-only", "--artifact-glob", "reports/result..json"},
			want: "--artifact-glob cannot be combined with --sync-only",
		},
		{
			name: "consecutive dots required artifact",
			args: []string{"--sync-only", "--require-artifact", "reports/result..json"},
			want: "--require-artifact cannot be combined with --sync-only",
		},
		{
			name: "protected artifact glob",
			args: []string{"--sync-only", "--artifact-glob", "reports/.git/config"},
			want: "--artifact-glob excludes protected path components",
		},
		{
			name: "protected required artifact",
			args: []string{"--sync-only", "--require-artifact", ".crabbox/evidence/proof.json"},
			want: "--require-artifact excludes protected path components",
		},
		{
			name: "emit proof",
			args: []string{"--sync-only", "--emit-proof", filepath.Join(t.TempDir(), "proof.md")},
			want: "--emit-proof cannot be combined with --sync-only",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), tt.args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
				t.Fatalf("error=%v, want exit 2", err)
			}
			if !strings.Contains(exitErr.Message, tt.want) {
				t.Fatalf("message=%q want %q", exitErr.Message, tt.want)
			}
		})
	}
}

func TestRunCommandRejectsTargetOnlyProfileOutputsBeforeLease(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config string
		args   []string
		want   string
	}{
		{
			name: "native windows doctor",
			config: `
profiles:
  qa:
    doctor:
      enabled: true
      tools: [node]
`,
			args: []string{"--provider", "windows-env-helper-test", "--target", "windows", "--windows-mode", "normal", "--profile", "qa", "--", "true"},
			want: "profile doctor is not supported for native Windows targets",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			cfgPath := filepath.Join(dir, ".crabbox.yaml")
			t.Setenv("CRABBOX_CONFIG", cfgPath)
			if strings.TrimSpace(tt.config) != "" {
				if err := os.WriteFile(cfgPath, []byte(tt.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), tt.args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
				t.Fatalf("error=%v, want exit 2", err)
			}
			if !strings.Contains(exitErr.Message, tt.want) {
				t.Fatalf("message=%q want %q", exitErr.Message, tt.want)
			}
			if strings.Contains(stderr.String(), "leased ") || strings.Contains(stderr.String(), "claim") {
				t.Fatalf("lease work happened before target rejection: %q", stderr.String())
			}
		})
	}
}

func TestRunCommandRejectsExistingLeaseTargetBeforeTouch(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	windowsEnvHelperTestTouchCount = 0
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "windows-env-helper-test",
		"--target", "windows",
		"--windows-mode", "normal",
		"--id", "cbx_win",
		"--artifact-glob", ".artifacts/**",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--artifact-glob is not supported for native Windows targets") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	if windowsEnvHelperTestTouchCount != 0 {
		t.Fatalf("touch count=%d, want 0", windowsEnvHelperTestTouchCount)
	}
}

func startTCPReadinessFixture(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return sshPort
}

func TestRunCommandTimingJSONRemainsFinalLineWithCleanup(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	sshPort := startTCPReadinessFixture(t)
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--timing-json",
		"--stop-after", "success",
		"--", "true",
	})
	if err != nil {
		t.Fatalf("runCommand error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) == 0 {
		t.Fatal("stderr was empty")
	}
	last := lines[len(lines)-1]
	var report TimingReport
	if err := json.Unmarshal([]byte(last), &report); err != nil {
		t.Fatalf("last stderr line is not timing JSON: %q\nfull stderr:\n%s", last, stderr.String())
	}
	if strings.Contains(last, "lease cleanup") {
		t.Fatalf("cleanup log appended to timing JSON: %q", last)
	}
	if report.LeaseStopped == nil || !*report.LeaseStopped {
		t.Fatalf("leaseStopped=%v, want true", report.LeaseStopped)
	}
}

func TestRunCommandTimingJSONSurfacesCleanupFailure(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	runEnvProfileTestReleaseErr = errors.New("release API unavailable")
	t.Cleanup(func() { runEnvProfileTestReleaseErr = nil })

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--timing-json",
		"--stop-after", "success",
		"--", "true",
	})
	if err != nil {
		t.Fatalf("runCommand error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	last := lines[len(lines)-1]
	var report TimingReport
	if err := json.Unmarshal([]byte(last), &report); err != nil {
		t.Fatalf("last stderr line is not timing JSON: %q\nfull stderr:\n%s", last, stderr.String())
	}
	if report.LeaseStopped == nil || *report.LeaseStopped {
		t.Fatalf("leaseStopped=%v, want false", report.LeaseStopped)
	}
	if !strings.Contains(report.LeaseStopErr, "release API unavailable") {
		t.Fatalf("leaseStopError=%q", report.LeaseStopErr)
	}
}

func TestRunCommandRequireArtifactFailsAfterSuccessfulCommand(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	downloadPath := filepath.Join(dir, "manifest.json")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	downloaded := []byte("downloaded\n")
	script := `#!/bin/sh
cmd=""
for arg do cmd="$arg"; done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"base64 <"*) printf '%s' ` + shellQuote(encodedRunDownloadPayload(int64(len(downloaded)), downloaded)) + `; exit 0 ;;
  *"check_artifact_file()"*) printf 'missing required artifact: reports/data/manifest.json\n' >&2; exit 8 ;;
  *"fixture-stage-success"*) printf 'CRABBOX_PHASE:install\npnpm install --package-import-method=copy completed\nCRABBOX_PHASE:test\n'; exit 0 ;;
esac
exit 0
`
	installWorkspaceOwnerAwareSSH(t, sshPath, script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--keep-on-failure",
		"--timing-json",
		"--require-artifact", "reports/data/manifest.json",
		"--require-artifact", "reports/proof-*.json",
		"--download", "reports/data/manifest.json=" + downloadPath,
		"--", "fixture-stage-success",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want exit 7\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	for _, want := range []string{"require artifacts", "missing required artifact: reports/data/manifest.json"} {
		if !strings.Contains(exitErr.Message, want) {
			t.Fatalf("message missing %q: %q", want, exitErr.Message)
		}
	}
	if _, err := os.Stat(downloadPath); !os.IsNotExist(err) {
		t.Fatalf("download ran before required artifact failure, stat err=%v", err)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logData), "test -f 'reports/data/manifest.json' && base64 < 'reports/data/manifest.json'") {
		t.Fatalf("download command ran before required artifact check:\n%s", logData)
	}
	if !strings.Contains(stderr.String(), "keep-on-failure: kept lease=cbx_env_profile_test") {
		t.Fatalf("missing keep-on-failure hint after required artifact failure:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "next: crabbox run ") {
		t.Fatalf("unknown artifact failure advertised a blind rerun:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "next: crabbox ssh --provider run-env-profile-test --target linux --id cbx_env_profile_test") {
		t.Fatalf("unknown artifact failure omitted lease-scoped diagnosis:\n%s", stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	var report TimingReport
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &report); err != nil {
		t.Fatalf("last stderr line is not timing JSON: %q\nfull stderr:\n%s", lines[len(lines)-1], stderr.String())
	}
	if report.ExitCode != 7 {
		t.Fatalf("timing exitCode=%d, want 7\nreport=%#v", report.ExitCode, report)
	}
	if report.BlockedStage != "artifacts" || report.ErrorKind != RunErrorProvider || report.RunStatus != RunStatusFailed || report.RetryLikely != "unknown" || finalTimingPhaseName(report.CommandPhases) != "test" {
		t.Fatalf("artifact failure blamed successful workload: %+v", report)
	}
	for _, want := range []string{"\n  phase: artifacts\n", "\n  area: artifacts\n"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("artifact digest missing %q:\n%s", want, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "\n  failed_phase: test\n") {
		t.Fatalf("failure digest blamed successful workload:\n%s", stderr.String())
	}
}

func TestRunCommandWritesTerminalReceiptOnSuccess(t *testing.T) {
	for _, tc := range []struct{ name, raw, capture, scrubbed string }{
		{name: "unicode", raw: "café € 😀\n"},
		{name: "redacted", raw: "Cookie: sid=synthetic-value\nsafe output\n", scrubbed: "Cookie: [redacted]\nsafe output\n"},
		{name: "captured private stdout", raw: "Cookie: sid=synthetic-value\n", capture: "stdout"},
		{name: "malformed", raw: "raw\xff\xfe\n"},
		{name: "captured stdout", raw: "raw\xff\xfe\n", capture: "stdout"},
		{name: "captured stderr", raw: "raw\xff\xfe\n", capture: "stderr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			sshPath := filepath.Join(dir, "ssh")
			receiptPath := filepath.Join(dir, "receipt.json")
			timingRecordPath := filepath.Join(dir, "timings.jsonl")
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					_ = conn.Close()
				}
			}()
			_, sshPort, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			payloadPath := filepath.Join(dir, "payload")
			writeFile(t, payloadPath, tc.raw)
			t.Setenv("CRABBOX_TEST_LOG_PAYLOAD", payloadPath)
			redirect := ""
			if tc.capture == "stderr" {
				redirect = " >&2"
			}
			installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\ncase \"$1\" in *unicode-output-sentinel*) cat \"$CRABBOX_TEST_LOG_PAYLOAD\""+redirect+";; esac\nexit 0\n")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

			var stdout, stderr bytes.Buffer
			args := []string{
				"--provider", "run-env-profile-test",
				"--no-sync",
				"--timing-json",
				"--timing-record", timingRecordPath,
				"--attest", receiptPath,
			}
			capturePath := filepath.Join(dir, "capture.raw")
			if tc.capture != "" {
				args = append(args, "--capture-"+tc.capture, capturePath)
			}
			args = append(args, "--", "unicode-output-sentinel")
			err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), args)
			if err != nil {
				t.Fatalf("runCommand error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			data, err := os.ReadFile(receiptPath)
			if err != nil {
				t.Fatalf("read terminal receipt: %v", err)
			}
			receipt, err := decodeTerminalRunReceipt(data)
			if err != nil {
				t.Fatalf("decode terminal receipt: %v", err)
			}
			if receipt.SchemaVersion != terminalReceiptSchemaVersion || receipt.ReceiptType != terminalReceiptType || receipt.ExitCode != 0 {
				t.Fatalf("receipt=%+v", receipt)
			}
			info, err := os.Stat(receiptPath)
			if err != nil {
				t.Fatal(err)
			}
			confirmation := fmt.Sprintf("artifact kind=receipt path=%s bytes=%d", receiptPath, info.Size())
			if !strings.Contains(stderr.String(), confirmation) {
				t.Fatalf("missing terminal receipt confirmation %q:\n%s", confirmation, stderr.String())
			}
			var timing TimingReport
			for _, line := range strings.Split(stderr.String(), "\n") {
				var candidate TimingReport
				if json.Unmarshal([]byte(line), &candidate) == nil && candidate.Provider == "run-env-profile-test" {
					timing = candidate
				}
			}
			if timing.Provider != "run-env-profile-test" {
				t.Fatalf("missing timing JSON:\n%s", stderr.String())
			}
			assertNoReceiptArtifact(t, timing.Artifacts)
			records, err := readBenchmarkTimingRecords(timingRecordPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != 1 {
				t.Fatalf("timing records=%d, want one", len(records))
			}
			assertNoReceiptArtifact(t, records[0].Timing.Artifacts)

			if receipt.LogSHA256 != sha256Digest([]byte(tc.raw)) {
				t.Fatal("receipt lost raw stream digest")
			}
			retained, lossy := retainedRunLogText(tc.raw, maxRunLogBytes)
			if tc.scrubbed != "" {
				retained, lossy = tc.scrubbed, true
				if stdout.String() != tc.raw {
					t.Fatal("scrubbing changed interactive stdout")
				}
			}
			if tc.capture != "" {
				captured, err := os.ReadFile(capturePath)
				if err != nil || string(captured) != tc.raw {
					t.Fatalf("raw capture changed: %v", err)
				}
				retained, lossy = "", true
			}
			if receipt.RetainedLogSHA256 != sha256Digest([]byte(retained)) || receipt.LogTruncated != lossy {
				t.Fatal("receipt does not bind retained representation")
			}
		})
	}
}

func TestRunCommandRejectsMissingSSHAttestKeyBeforeAcquisition(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	receiptPath := filepath.Join(dir, "receipt.json")
	markerPath := filepath.Join(dir, "transport-called")
	installRunTestTransportMarkers(t, dir, markerPath)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	acquireCalls := 0
	runEnvProfileTestAcquireHook = func(AcquireRequest) { acquireCalls++ }
	t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })
	var coordinatorCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		coordinatorCalls.Add(1)
		http.Error(w, "unexpected coordinator call", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-ready-pool-preflight-test",
		"--attest", receiptPath,
		"--attest-key", filepath.Join(dir, "missing.pem"),
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "attest key") {
		t.Fatalf("error=%v, want SSH signer exit 2\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if acquireCalls != 0 {
		t.Fatalf("acquire calls=%d, want 0", acquireCalls)
	}
	if calls := coordinatorCalls.Load(); calls != 0 {
		t.Fatalf("coordinator calls=%d, want 0", calls)
	}
	if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
		t.Fatalf("SSH/rsync/upload ran before signer validation: %v", statErr)
	}
	if _, statErr := os.Stat(receiptPath); !os.IsNotExist(statErr) {
		t.Fatalf("receipt exists after signer validation failure: %v", statErr)
	}
}

func TestRunCommandPreloadsImplicitSSHSignerBeforeCoordinator(t *testing.T) {
	routes := []struct {
		name string
		args []string
	}{
		{name: "Acquire"},
		{name: "Resolve", args: []string{"--id", "cbx_existing"}},
	}
	keyStates := []struct {
		name  string
		setup func(*testing.T, string, string)
	}{
		{
			name: "corrupt existing",
			setup: func(t *testing.T, _ string, keyPath string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keyPath, []byte("not a private key\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "absent but uncreatable",
			setup: func(t *testing.T, _ string, keyPath string) {
				t.Helper()
				blockedPath := filepath.Dir(filepath.Dir(keyPath))
				if err := os.MkdirAll(filepath.Dir(blockedPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(blockedPath, []byte("not a directory\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, route := range routes {
		for _, keyState := range keyStates {
			t.Run(route.name+"/"+keyState.name, func(t *testing.T) {
				clearConfigEnv(t)
				dir := t.TempDir()
				isolateRunTestUserDirs(t, dir)
				t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
				keyPath, err := attestKeyPath()
				if err != nil {
					t.Fatal(err)
				}
				keyState.setup(t, dir, keyPath)

				markerPath := filepath.Join(dir, "transport-called")
				installRunTestTransportMarkers(t, dir, markerPath)
				providerCalls := 0
				runEnvProfileTestAcquireHook = func(AcquireRequest) { providerCalls++ }
				t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })
				var coordinatorCalls atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					coordinatorCalls.Add(1)
					http.Error(w, "unexpected coordinator call", http.StatusInternalServerError)
				}))
				t.Cleanup(server.Close)
				t.Setenv("CRABBOX_COORDINATOR", server.URL)
				t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

				args := []string{"--provider", "run-ready-pool-preflight-test"}
				args = append(args, route.args...)
				args = append(args, "--", "true")
				var stdout, stderr bytes.Buffer
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(ctx, args)
				var exitErr ExitError
				if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "attest key") {
					t.Fatalf("error=%v, want implicit SSH signer exit 2\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
				}
				if calls := coordinatorCalls.Load(); calls != 0 {
					t.Fatalf("coordinator calls=%d, want 0", calls)
				}
				if providerCalls != 0 {
					t.Fatalf("provider calls=%d, want 0", providerCalls)
				}
				if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
					t.Fatalf("SSH/rsync/upload ran before implicit signer validation: %v", statErr)
				}
			})
		}
	}
}

func TestRunCommandDirectSSHWithoutReceiptDoesNotCreateSigner(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	keyPath, err := attestKeyPath()
	if err != nil {
		t.Fatal(err)
	}
	sshPath := filepath.Join(dir, "ssh")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--", "true",
	})
	if err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if _, statErr := os.Stat(keyPath); !os.IsNotExist(statErr) {
		t.Fatalf("direct SSH created an implicit receipt signer: %v", statErr)
	}
}

func TestRunCommandCachesSSHAttestSignerBeforeAcquisition(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	receiptPath := filepath.Join(dir, "receipt.json")
	keyPath := filepath.Join(dir, "signer.pem")
	replacementPath := filepath.Join(dir, "replacement.pem")
	_, originalKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, replacementKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeRunTestAttestKey(t, keyPath, originalKey)
	writeRunTestAttestKey(t, replacementPath, replacementKey)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	acquireCalls := 0
	runEnvProfileTestAcquireHook = func(AcquireRequest) {
		acquireCalls++
		if err := os.Remove(keyPath); err != nil {
			t.Errorf("remove original signer: %v", err)
			return
		}
		if err := os.Rename(replacementPath, keyPath); err != nil {
			t.Errorf("replace signer: %v", err)
		}
	}
	t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--attest", receiptPath,
		"--attest-key", keyPath,
		"--", "true",
	})
	if err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if acquireCalls != 1 {
		t.Fatalf("acquire calls=%d, want 1", acquireCalls)
	}
	data, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := decodeTerminalRunReceipt(data)
	if err != nil {
		t.Fatal(err)
	}
	originalPublicKey := originalKey.Public().(ed25519.PublicKey)
	replacementPublicKey := replacementKey.Public().(ed25519.PublicKey)
	if receipt.PublicKey != base64.StdEncoding.EncodeToString(originalPublicKey) || receipt.Signer != attestFingerprint(originalPublicKey) {
		t.Fatalf("receipt signer=%q publicKey=%q, want cached original signer", receipt.Signer, receipt.PublicKey)
	}
	if receipt.PublicKey == base64.StdEncoding.EncodeToString(replacementPublicKey) {
		t.Fatal("receipt used replacement signer")
	}
}

func TestRunCommandTerminalReceiptIncludesCleanupFailure(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	receiptPath := filepath.Join(dir, "receipt.json")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	runEnvProfileTestReleaseErr = errors.New("release API unavailable")
	t.Cleanup(func() { runEnvProfileTestReleaseErr = nil })

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--stop-after", "success",
		"--attest", receiptPath,
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want exit 7\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	data, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatalf("read terminal receipt: %v", err)
	}
	receipt, err := decodeTerminalRunReceipt(data)
	if err != nil {
		t.Fatalf("decode terminal receipt: %v", err)
	}
	if receipt.ExitCode != 7 {
		t.Fatalf("receipt exit=%d, want cleanup exit 7\nreceipt=%+v", receipt.ExitCode, receipt)
	}
	if !strings.Contains(exitErr.Message, "lease cleanup failed") || !strings.Contains(stderr.String(), "lease cleanup stopped=false") {
		t.Fatalf("missing cleanup failure:\n%s", stderr.String())
	}
}

func TestRunCommandTerminalReceiptIncludesLateTimingRecordFailure(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	receiptPath := filepath.Join(dir, "receipt.json")
	timingRecordPath := filepath.Join(dir, "timings")
	if err := os.Mkdir(timingRecordPath, 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--timing-record", timingRecordPath,
		"--timing-json",
		"--attest", receiptPath,
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want late timing-record exit 2\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	data, readErr := os.ReadFile(receiptPath)
	if readErr != nil {
		t.Fatalf("read terminal receipt: %v", readErr)
	}
	receipt, decodeErr := decodeTerminalRunReceipt(data)
	if decodeErr != nil {
		t.Fatalf("decode terminal receipt: %v", decodeErr)
	}
	if receipt.ExitCode != 2 {
		t.Fatalf("receipt exit=%d, want late timing-record exit 2\nreceipt=%+v", receipt.ExitCode, receipt)
	}
	info, statErr := os.Stat(receiptPath)
	if statErr != nil {
		t.Fatal(statErr)
	}
	var timing TimingReport
	for _, line := range strings.Split(stderr.String(), "\n") {
		var candidate TimingReport
		if json.Unmarshal([]byte(line), &candidate) == nil && candidate.Provider == "run-env-profile-test" {
			timing = candidate
		}
	}
	if timing.ExitCode != 2 {
		t.Fatalf("timing exit=%d, want late timing-record exit 2", timing.ExitCode)
	}
	assertNoReceiptArtifact(t, timing.Artifacts)
	confirmation := fmt.Sprintf("artifact kind=receipt path=%s bytes=%d", receiptPath, info.Size())
	if !strings.Contains(stderr.String(), confirmation) {
		t.Fatalf("missing terminal receipt confirmation %q:\n%s", confirmation, stderr.String())
	}
	if !strings.Contains(exitErr.Message, "open benchmark timing store") {
		t.Fatalf("missing timing-record failure: %v", exitErr)
	}
	timingIndex := strings.LastIndex(stderr.String(), `"runnerTotalMs"`)
	receiptIndex := strings.LastIndex(stderr.String(), "artifact kind=receipt")
	if timingIndex < 0 || receiptIndex <= timingIndex {
		t.Fatalf("terminal order must be timing record, timing JSON, then receipt:\n%s", stderr.String())
	}
}

func TestRunCommandReceiptPersistenceFailureFinishesWithRefreshedReceipt(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	receiptPath := filepath.Join(dir, "receipt.json")
	timingRecordPath := filepath.Join(dir, "timings.jsonl")
	keyPath := filepath.Join(dir, "signer.pem")
	replacementPath := filepath.Join(dir, "replacement.pem")
	_, originalKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, replacementKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	writeRunTestAttestKey(t, keyPath, originalKey)
	writeRunTestAttestKey(t, replacementPath, replacementKey)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	const (
		leaseID = "cbx_receipt_write_failure"
	)
	lease := CoordinatorLease{
		ID:         leaseID,
		Slug:       "receipt-write-failure",
		Provider:   "run-ready-pool-preflight-test",
		Owner:      "test@example.com",
		Org:        "test",
		Class:      "standard",
		ServerType: "test",
		Host:       "127.0.0.1",
		SSHUser:    "crabbox",
		SSHPort:    sshPort,
		WorkRoot:   "/work/crabbox",
		State:      "active",
		ExpiresAt:  time.Now().Add(time.Hour).Format(time.RFC3339Nano),
	}
	var (
		mu            sync.Mutex
		events        []string
		finishCalls   int
		finishCode    int
		finishBlocked string
		finishRetry   string
		finishReceipt terminalRunReceipt
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runID := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/runs/"), "/", 2)[0]
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/leases/"+leaseID:
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/leases/"+leaseID+"/heartbeat":
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/"+runID:
			var body struct {
				Command       []string `json:"command"`
				CommandSHA256 string   `json:"commandSHA256"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			if err := os.Remove(keyPath); err != nil {
				t.Errorf("remove original signer: %v", err)
			}
			if err := os.Rename(replacementPath, keyPath); err != nil {
				t.Errorf("replace signer: %v", err)
			}
			if err := os.Mkdir(receiptPath, 0o700); err != nil {
				t.Errorf("replace receipt path with directory: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
				ID: runID, LeaseID: leaseID, Provider: lease.Provider, State: "running", Phase: "starting", Command: body.Command, CommandSHA256: body.CommandSHA256,
				StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"event": CoordinatorRunEvent{
				RunID: runID, Seq: 1, Type: "run.event", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/finish":
			var body struct {
				ExitCode     int                `json:"exitCode"`
				BlockedStage string             `json:"blockedStage"`
				RetryLikely  string             `json:"retryLikely"`
				Receipt      terminalRunReceipt `json:"receipt"`
			}
			if decodeErr := json.NewDecoder(r.Body).Decode(&body); decodeErr != nil {
				http.Error(w, decodeErr.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			events = append(events, "finish")
			finishCalls++
			finishCode = body.ExitCode
			finishBlocked = body.BlockedStage
			finishRetry = body.RetryLikely
			finishReceipt = body.Receipt
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
				ID: runID, LeaseID: leaseID, Provider: lease.Provider, State: "failed",
				ExitCode: &body.ExitCode,
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/"+runID+"/receipt":
			mu.Lock()
			receipt := finishReceipt
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"receipt": receipt})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

	var stdout bytes.Buffer
	stderr := &terminalOrderTimingWriter{mu: &mu, events: &events}
	outcome := shardRunOutcome{}
	err = (App{Stdout: &stdout, Stderr: stderr, runOutcome: &outcome}).runCommand(context.Background(), []string{
		"--provider", "run-ready-pool-preflight-test",
		"--id", leaseID,
		"--no-sync",
		"--stop-after", "never",
		"--timing-json",
		"--timing-record", timingRecordPath,
		"--attest", receiptPath,
		"--attest-key", keyPath,
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want receipt persistence exit 2\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if count := strings.Count(err.Error(), "write receipt"); count != 1 {
		t.Fatalf("receipt persistence diagnostics=%d, want one attempt: %v", count, err)
	}
	if !outcome.Recorded || outcome.ExitCode != 2 {
		t.Fatalf("run outcome=%+v, want recorded exit 2", outcome)
	}
	mu.Lock()
	gotEvents := append([]string(nil), events...)
	gotFinishCalls := finishCalls
	gotFinishCode := finishCode
	gotFinishBlocked := finishBlocked
	gotFinishRetry := finishRetry
	gotFinishReceipt := finishReceipt
	mu.Unlock()
	if !reflect.DeepEqual(gotEvents, []string{"timing", "finish", "timing"}) {
		t.Fatalf("terminal events=%v, want checked timing, finish, final timing", gotEvents)
	}
	var reports []TimingReport
	for _, line := range strings.Split(stderr.String(), "\n") {
		var report TimingReport
		if json.Unmarshal([]byte(line), &report) == nil && report.RunnerTotalMs > 0 {
			reports = append(reports, report)
		}
	}
	if len(reports) != 2 || !reports[0].TerminalPending || reports[1].TerminalPending || reports[1].RunnerTotalMs < reports[0].RunnerTotalMs {
		t.Fatalf("missing checked and final timing snapshots: %+v", reports)
	}
	var phaseTotal int64
	for _, phase := range reports[1].RunnerPhases {
		phaseTotal += phase.Ms
		if phase.Name == "unattributed" {
			t.Fatal("final snapshot left terminal work unattributed")
		}
	}
	if phaseTotal != reports[1].RunnerTotalMs {
		t.Fatalf("phase total=%d runner total=%d", phaseTotal, reports[1].RunnerTotalMs)
	}
	if gotFinishCalls != 1 || gotFinishCode != 2 || gotFinishReceipt.ExitCode != 2 {
		t.Fatalf("finish calls=%d code=%d receipt exit=%d, want one failure finish", gotFinishCalls, gotFinishCode, gotFinishReceipt.ExitCode)
	}
	if err := verifyTerminalRunReceiptSignature(gotFinishReceipt); err != nil {
		t.Fatalf("verify refreshed finish receipt: %v", err)
	}
	if gotFinishBlocked != "unknown" || gotFinishRetry != "unknown" {
		t.Fatalf("finish classification blocked=%q retry=%q, want recomputed failure classification", gotFinishBlocked, gotFinishRetry)
	}
	originalPublicKey := originalKey.Public().(ed25519.PublicKey)
	replacementPublicKey := replacementKey.Public().(ed25519.PublicKey)
	if gotFinishReceipt.PublicKey != base64.StdEncoding.EncodeToString(originalPublicKey) || gotFinishReceipt.Signer != attestFingerprint(originalPublicKey) {
		t.Fatalf("finish receipt signer=%q publicKey=%q, want cached original signer", gotFinishReceipt.Signer, gotFinishReceipt.PublicKey)
	}
	if gotFinishReceipt.PublicKey == base64.StdEncoding.EncodeToString(replacementPublicKey) {
		t.Fatal("finish receipt used replacement signer")
	}
	if strings.Contains(stderr.String(), "artifact kind=receipt") {
		t.Fatalf("failed receipt persistence reported an artifact:\n%s", stderr.String())
	}
	var timing TimingReport
	for _, line := range strings.Split(stderr.String(), "\n") {
		var candidate TimingReport
		if json.Unmarshal([]byte(line), &candidate) == nil && candidate.Provider == lease.Provider {
			timing = candidate
		}
	}
	if timing.Provider != lease.Provider {
		t.Fatalf("missing timing JSON:\n%s", stderr.String())
	}
	assertNoReceiptArtifact(t, timing.Artifacts)
	records, readErr := readBenchmarkTimingRecords(timingRecordPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(records) != 1 {
		t.Fatalf("timing records=%d, want one", len(records))
	}
	assertNoReceiptArtifact(t, records[0].Timing.Artifacts)
}

func TestRunCommandTimingJSONFailureIsTerminalAndUpdatesReceipt(t *testing.T) {
	for _, withReceipt := range []bool{false, true} {
		name := "without receipt"
		if withReceipt {
			name = "with receipt"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			sshPath := filepath.Join(dir, "ssh")
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					_ = conn.Close()
				}
			}()
			_, sshPort, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

			args := []string{
				"--provider", "run-env-profile-test",
				"--no-sync",
				"--timing-json",
				"--stop-after", "never",
			}
			receiptPath := filepath.Join(dir, "receipt.json")
			if withReceipt {
				args = append(args, "--attest", receiptPath)
			}
			args = append(args, "--", "true")
			var stdout bytes.Buffer
			stderr := &rejectTimingJSONWriter{}
			err = (App{Stdout: &stdout, Stderr: stderr}).runCommand(context.Background(), args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
				t.Fatalf("error=%v, want timing sink exit 7\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if !stderr.rejected || !strings.Contains(exitErr.Message, "write timing JSON") {
				t.Fatalf("timing sink was not terminal: error=%v stderr=%s", err, stderr.String())
			}
			if !withReceipt {
				return
			}
			data, readErr := os.ReadFile(receiptPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			receipt, decodeErr := decodeTerminalRunReceipt(data)
			if decodeErr != nil {
				t.Fatal(decodeErr)
			}
			if receipt.ExitCode != 7 {
				t.Fatalf("receipt exit=%d, want timing sink exit 7", receipt.ExitCode)
			}
			if !strings.Contains(stderr.String(), "artifact kind=receipt") {
				t.Fatalf("missing persisted receipt diagnostic:\n%s", stderr.String())
			}
		})
	}
}

func TestRunCommandDelegatedTerminalOrder(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	receiptPath := filepath.Join(dir, "receipt.json")
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "benchmark-timing-test",
		"--timing-json",
		"--attest", receiptPath,
		"--", "true",
	})
	if err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	timingIndex := strings.LastIndex(stderr.String(), `"runnerTotalMs"`)
	receiptIndex := strings.LastIndex(stderr.String(), "artifact kind=receipt")
	if timingIndex < 0 || receiptIndex <= timingIndex {
		t.Fatalf("delegated terminal order must be timing then receipt:\n%s", stderr.String())
	}
	data, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := decodeRunReceipt(data)
	if err != nil {
		t.Fatal(err)
	}
	if exitCode, ok := receipt["exit_code"].(json.Number); !ok || exitCode.String() != "0" {
		t.Fatalf("delegated receipt exit=%v", receipt["exit_code"])
	}
	var timing TimingReport
	for _, line := range strings.Split(stderr.String(), "\n") {
		var candidate TimingReport
		if json.Unmarshal([]byte(line), &candidate) == nil && candidate.Provider == "benchmark-timing-test" {
			timing = candidate
		}
	}
	if timing.Provider != "benchmark-timing-test" {
		t.Fatalf("missing delegated timing JSON:\n%s", stderr.String())
	}
	assertNoReceiptArtifact(t, timing.Artifacts)
}

func TestRunCommandSyncOnlyFinalizesAfterTiming(t *testing.T) {
	for _, missingEvents := range []bool{false, true} {
		t.Run(fmt.Sprint("missing-events=", missingEvents), func(t *testing.T) { runCommandSyncOnlyFinalization(t, missingEvents) })
	}
}

func runCommandSyncOnlyFinalization(t *testing.T, missingEvents bool) {
	t.Helper()
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	const (
		leaseID = "cbx_sync_only"
	)
	lease := CoordinatorLease{
		ID:         leaseID,
		Slug:       "sync-only",
		Provider:   "run-ready-pool-preflight-test",
		Owner:      "test@example.com",
		Org:        "test",
		Class:      "standard",
		ServerType: "test",
		Host:       "127.0.0.1",
		SSHUser:    "crabbox",
		SSHPort:    sshPort,
		WorkRoot:   "/work/crabbox",
		State:      "active",
		ProvisioningTiming: &CoordinatorProvisioningTiming{
			RequestMs:      101,
			NetworkReadyMs: 102,
			BootstrapMs:    103,
			TotalMs:        306,
			Phases: []CoordinatorProvisioningPhase{
				{Name: "request", Ms: 101},
				{Name: "network_ready", Ms: 102},
				{Name: "bootstrap", Ms: 103},
			},
		},
	}
	var (
		mu     sync.Mutex
		events []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runID := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/runs/"), "/", 2)[0]
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/leases/"+leaseID:
			time.Sleep(10 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/leases/"+leaseID+"/heartbeat":
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/"+runID:
			var body struct {
				Command       []string `json:"command"`
				CommandSHA256 string   `json:"commandSHA256"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
				ID: runID, LeaseID: leaseID, Provider: lease.Provider, State: "running", Phase: "starting", Command: body.Command, CommandSHA256: body.CommandSHA256,
				StartedAt: "2026-09-04T00:00:00Z",
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/events":
			if missingEvents {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"event": CoordinatorRunEvent{
				RunID: runID, Seq: 1, Type: "run.event", CreatedAt: "2026-09-04T00:00:00Z",
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/finish":
			mu.Lock()
			events = append(events, "finish")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
				ID: runID, LeaseID: leaseID, Provider: lease.Provider, State: "finished",
				StartedAt: "2026-09-04T00:00:00Z",
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

	var stdout bytes.Buffer
	stderr := &terminalOrderTimingWriter{mu: &mu, events: &events}
	err = (App{Stdout: &stdout, Stderr: stderr}).runCommand(context.Background(), []string{
		"--provider", "run-ready-pool-preflight-test",
		"--id", leaseID,
		"--no-sync",
		"--sync-only",
		"--timing-json",
		"--stop-after", "never",
	})
	if err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if missingEvents && !strings.Contains(stderr.String(), "warning: sync-only run history binding unavailable") {
		t.Fatalf("optional history failure was not visible: %s", stderr.String())
	}
	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if !reflect.DeepEqual(gotEvents, []string{"timing", "finish"}) {
		t.Fatalf("terminal events=%v, want timing then finish", gotEvents)
	}

	var report TimingReport
	foundReport := false
	for _, line := range strings.Split(stderr.String(), "\n") {
		var candidate TimingReport
		if json.Unmarshal([]byte(line), &candidate) == nil && candidate.LeaseID == leaseID {
			report = candidate
			foundReport = true
		}
	}
	if !foundReport {
		t.Fatalf("missing timing JSON:\n%s", stderr.String())
	}
	foundResolve := false
	for _, phase := range report.RunnerPhases {
		switch phase.Name {
		case "provider.request", "connect.provider", "bootstrap.readiness":
			t.Fatalf("timing JSON retained historical provisioning phase: %#v", phase)
		case "provider.resolve":
			foundResolve = true
			if phase.Ms <= 0 || phase.Provider != lease.Provider || phase.LeaseID != leaseID || phase.Slug != lease.Slug {
				t.Fatalf("provider.resolve phase lacks measured lease identity: %#v", phase)
			}
		}
	}
	if !foundResolve {
		t.Fatalf("timing JSON missing measured provider.resolve phase: %#v", report.RunnerPhases)
	}
}

func TestRunCommandTerminalReceiptPreservesOriginalAfterCoordinatorFinishFailure(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	receiptPath := filepath.Join(dir, "receipt.json")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	const (
		leaseID = "cbx_finish_failure"
	)
	lease := CoordinatorLease{
		ID:         leaseID,
		Slug:       "finish-failure",
		Provider:   "run-ready-pool-preflight-test",
		Owner:      "test@example.com",
		Org:        "test",
		Class:      "standard",
		ServerType: "test",
		Host:       "127.0.0.1",
		SSHUser:    "crabbox",
		SSHPort:    sshPort,
		WorkRoot:   "/work/crabbox",
		State:      "active",
		ExpiresAt:  time.Now().Add(time.Hour).Format(time.RFC3339Nano),
	}
	var (
		mu                  sync.Mutex
		finishAttempts      int
		finishReceipts      []terminalRunReceipt
		finishLocalReceipts []terminalRunReceipt
		finishLocalErrors   []error
		unexpectedCalls     []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runID := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/runs/"), "/", 2)[0]
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/leases/"+leaseID:
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/leases/"+leaseID+"/heartbeat":
			_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/"+runID:
			var body struct {
				Command       []string `json:"command"`
				CommandSHA256 string   `json:"commandSHA256"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{"run": CoordinatorRun{
				ID: runID, LeaseID: leaseID, Provider: lease.Provider, State: "running", Phase: "starting", Command: body.Command, CommandSHA256: body.CommandSHA256,
				StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/events":
			_ = json.NewEncoder(w).Encode(map[string]any{"event": CoordinatorRunEvent{
				RunID: runID, Seq: 1, Type: "run.event", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/"+runID+"/finish":
			var body struct {
				Receipt terminalRunReceipt `json:"receipt"`
			}
			if decodeErr := json.NewDecoder(r.Body).Decode(&body); decodeErr != nil {
				http.Error(w, decodeErr.Error(), http.StatusBadRequest)
				return
			}
			localData, localErr := os.ReadFile(receiptPath)
			var localReceipt terminalRunReceipt
			if localErr == nil {
				localReceipt, localErr = decodeTerminalRunReceipt(localData)
			}
			mu.Lock()
			finishAttempts++
			finishReceipts = append(finishReceipts, body.Receipt)
			finishLocalReceipts = append(finishLocalReceipts, localReceipt)
			finishLocalErrors = append(finishLocalErrors, localErr)
			mu.Unlock()
			http.Error(w, "terminal store unavailable", http.StatusServiceUnavailable)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/"+runID+"/receipt":
			http.NotFound(w, r)
		default:
			mu.Lock()
			unexpectedCalls = append(unexpectedCalls, r.Method+" "+r.URL.Path)
			mu.Unlock()
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "test-token")

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-ready-pool-preflight-test",
		"--id", leaseID,
		"--no-sync",
		"--stop-after", "never",
		"--attest", receiptPath,
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want coordinator finish exit 7\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	data, readErr := os.ReadFile(receiptPath)
	if readErr != nil {
		t.Fatalf("read terminal receipt: %v", readErr)
	}
	localReceipt, decodeErr := decodeTerminalRunReceipt(data)
	if decodeErr != nil {
		t.Fatalf("decode terminal receipt: %v", decodeErr)
	}
	if localReceipt.ExitCode != 0 {
		t.Fatalf("local receipt exit=%d, want original task exit 0", localReceipt.ExitCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if finishAttempts != runRecorderFinishAttempts || len(finishReceipts) != runRecorderFinishAttempts || len(finishLocalReceipts) != runRecorderFinishAttempts {
		t.Fatalf("finish attempts=%d remote receipts=%d local receipts=%d, want %d", finishAttempts, len(finishReceipts), len(finishLocalReceipts), runRecorderFinishAttempts)
	}
	for i, receipt := range finishReceipts {
		if receipt.ExitCode != 0 {
			t.Fatalf("remote receipt attempt %d exit=%d, want original execution exit 0", i+1, receipt.ExitCode)
		}
		if receipt != finishReceipts[0] {
			t.Fatalf("remote receipt attempt %d changed:\nfirst=%+v\ncurrent=%+v", i+1, finishReceipts[0], receipt)
		}
		if finishLocalErrors[i] != nil {
			t.Fatalf("read local receipt during finish attempt %d: %v", i+1, finishLocalErrors[i])
		}
		if finishLocalReceipts[i] != receipt {
			t.Fatalf("finish attempt %d used a different receipt from local persistence:\nlocal=%+v\nremote=%+v", i+1, finishLocalReceipts[i], receipt)
		}
	}
	if localReceipt != finishReceipts[0] {
		t.Fatal("transport failure must not reconstruct or re-sign the original receipt")
	}
	if len(unexpectedCalls) != 0 {
		t.Fatalf("unexpected coordinator calls: %v", unexpectedCalls)
	}
}

func TestRunCommandWritesTerminalReceiptWhenPostCommandDownloadFails(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	receiptPath := filepath.Join(dir, "receipt.json")
	downloadPath := filepath.Join(dir, "manifest.json")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	installWorkspaceOwnerAwareSSH(t, sshPath, `#!/bin/sh
cmd=""
for arg do cmd="$arg"; done
case "$cmd" in
  *"base64 <"*) printf 'post-command download failed\n' >&2; exit 8 ;;
esac
exit 0
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--keep-on-failure",
		"--timing-json",
		"--attest", receiptPath,
		"--download", "reports/data/manifest.json=" + downloadPath,
		"--", "true",
	})
	if err == nil {
		t.Fatalf("runCommand succeeded\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}
	data, readErr := os.ReadFile(receiptPath)
	if readErr != nil {
		t.Fatalf("read terminal receipt: %v\nrun error=%v\nstderr=%s", readErr, err, stderr.String())
	}
	receipt, decodeErr := decodeTerminalRunReceipt(data)
	if decodeErr != nil {
		t.Fatalf("decode terminal receipt: %v", decodeErr)
	}
	if receipt.ExitCode != ExitCodeForError(err, 7) || receipt.ExitCode == 0 {
		t.Fatalf("receipt exit=%d want=%d run error=%v", receipt.ExitCode, ExitCodeForError(err, 7), err)
	}
	if !strings.Contains(stderr.String(), "artifact kind=receipt") {
		t.Fatalf("missing terminal receipt output:\n%s", stderr.String())
	}
	timingIndex := strings.LastIndex(stderr.String(), `"runnerTotalMs"`)
	receiptIndex := strings.LastIndex(stderr.String(), "artifact kind=receipt")
	if timingIndex < 0 || receiptIndex <= timingIndex {
		t.Fatalf("terminal order must be timing then receipt:\n%s", stderr.String())
	}
}

func TestRunCommandMacOSMissingRequiredArtifactE2E(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	downloadPath := filepath.Join(dir, "manifest.json")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
cmd=""
for arg do cmd="$arg"; done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"check_artifact_file()"*) printf 'missing required artifact: reports/data/manifest.json\n' >&2; exit 8 ;;
esac
exit 0
`
	installWorkspaceOwnerAwareSSH(t, sshPath, script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
	runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) {
		return LeaseTarget{
			Server:  Server{Provider: "run-env-profile-test"},
			SSH:     SSHTarget{User: "crabbox", Host: "127.0.0.1", Port: sshPort, TargetOS: targetMacOS},
			LeaseID: "cbx_env_profile_test",
		}, nil
	}
	t.Cleanup(func() { runEnvProfileTestAcquireLease = nil })
	releases := 0
	runEnvProfileTestReleaseHook = func() error {
		releases++
		file, openErr := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if openErr != nil {
			return openErr
		}
		_, writeErr := file.WriteString("RELEASE\n")
		return errors.Join(writeErr, file.Close())
	}
	t.Cleanup(func() { runEnvProfileTestReleaseHook = nil })

	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--stop-after", "always",
		"--require-artifact", "reports/data/manifest.json",
		"--download", "reports/data/manifest.json=" + downloadPath,
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want exit 7\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if releases != 1 {
		t.Fatalf("release calls=%d, want 1", releases)
	}
	if _, err := os.Stat(downloadPath); !os.IsNotExist(err) {
		t.Fatalf("download ran before required artifact failure, stat err=%v", err)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logData)
	requireIndex := strings.Index(logText, "check_artifact_file()")
	releaseIndex := strings.Index(logText, "RELEASE")
	if requireIndex < 0 || releaseIndex <= requireIndex {
		t.Fatalf("required check and release were not ordered correctly:\n%s", logText)
	}
	if strings.Contains(logText, "test -f 'reports/data/manifest.json' && base64 < 'reports/data/manifest.json'") || strings.Contains(logText, "-artifacts.tgz") {
		t.Fatalf("download or artifact collection ran after missing required evidence:\n%s", logText)
	}
}

func TestRunCommandSSHArtifactE2E(t *testing.T) {
	t.Setenv("CI", "true")
	for _, targetOS := range []string{targetLinux, targetMacOS} {
		t.Run(targetOS, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			t.Chdir(dir)

			sshPath := filepath.Join(dir, "ssh")
			logPath := filepath.Join(dir, "ssh.log")
			remoteRoot := filepath.Join(dir, "remote-root")
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					_ = conn.Close()
				}
			}()
			_, sshPort, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
cmd=""
for arg do cmd="$arg"; done
input="$(cat)"
printf '%s\n%s\n---\n' "$cmd" "$input" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  mkdir\ -p*|\(umask\ *mkdir\ -p*|cd\ *|\(cd\ *|bash\ -lc*|/bin/bash\ -lc*|/usr/bin/env\ *) printf '%s' "$input" | sh -c "$cmd"; exit $? ;;
esac
exit 0
`
			if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))
			t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
			t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
			t.Setenv("CRABBOX_WORK_ROOT", remoteRoot)
			runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) {
				return LeaseTarget{
					Server:  Server{Provider: "run-env-profile-test"},
					SSH:     SSHTarget{User: "crabbox", Host: "127.0.0.1", Port: sshPort, TargetOS: targetOS},
					LeaseID: "cbx_env_profile_test",
				}, nil
			}
			t.Cleanup(func() { runEnvProfileTestAcquireLease = nil })
			releases := 0
			runEnvProfileTestReleaseHook = func() error {
				releases++
				remoteFiles, readErr := os.ReadDir(filepath.Join(remoteRoot, "cbx_env_profile_test", filepath.Base(dir), ".crabbox"))
				if readErr != nil {
					return readErr
				}
				for _, file := range remoteFiles {
					if strings.HasSuffix(file.Name(), "-artifacts.tgz") {
						return fmt.Errorf("remote archive still present at release: %s", file.Name())
					}
				}
				file, openErr := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if openErr != nil {
					return openErr
				}
				_, writeErr := file.WriteString("RELEASE\n")
				return errors.Join(writeErr, file.Close())
			}
			t.Cleanup(func() { runEnvProfileTestReleaseHook = nil })

			var stdout, stderr bytes.Buffer
			err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
				"--provider", "run-env-profile-test",
				"--no-sync",
				"--stop-after", "always",
				"--require-artifact", "reports/data/manifest.json",
				"--artifact-glob", "reports/data/*.txt",
				"--", "sh", "-c", "mkdir -p reports/data && printf '{}\n' > reports/data/manifest.json && printf 'ok\n' > reports/data/quality.txt && printf 'data run complete\n'",
			})
			if err != nil {
				t.Fatalf("runCommand error=%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if releases != 1 {
				t.Fatalf("release calls=%d, want 1", releases)
			}
			if !strings.Contains(stdout.String(), "data run complete") {
				t.Fatalf("stdout missing command output:\n%s", stdout.String())
			}
			for _, want := range []string{"required artifact reports/data/manifest.json matched=1", "artifact kind=artifact-glob"} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("stderr missing %q:\n%s", want, stderr.String())
				}
			}
			matches, err := filepath.Glob(filepath.Join(dir, ".crabbox", "runs", "*", "*-artifacts.tgz"))
			if err != nil {
				t.Fatal(err)
			}
			if len(matches) != 1 {
				t.Fatalf("artifact tarballs=%#v, want exactly one", matches)
			}
			names := tarGzNames(t, matches[0])
			for _, want := range []string{"reports/data/manifest.json", "reports/data/quality.txt"} {
				if !stringSliceContains(names, want) {
					t.Fatalf("archive missing %q: %#v", want, names)
				}
			}
			if info, err := os.Stat(filepath.Dir(matches[0])); err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("artifact directory mode info=%v err=%v, want 0700", info, err)
			}
			if info, err := os.Stat(matches[0]); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("artifact file mode info=%v err=%v, want 0600", info, err)
			}
			logData, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			logText := string(logData)
			previous := -1
			for _, want := range []string{"check_artifact_file()", "tar -czf", "base64 <", "RELEASE"} {
				relative := strings.Index(logText[previous+1:], want)
				if relative < 0 {
					t.Fatalf("ssh log missing %q:\n%s", want, logText)
				}
				previous += relative + 1
			}
		})
	}
}

func TestCollectRunArtifactGlobsStreamsScriptOutsideSSHArguments(t *testing.T) {
	dir := t.TempDir()
	workdir := filepath.Join(dir, "remote")
	if err := os.MkdirAll(filepath.Join(workdir, "reports"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first.txt", "second.txt"} {
		if err := os.WriteFile(filepath.Join(workdir, "reports", name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(dir, "ssh.log")
	sshPath := filepath.Join(dir, "ssh")
	sshScript := `#!/bin/sh
cmd=""
for arg do cmd="$arg"; done
if [ ${#cmd} -gt 1024 ]; then
  printf 'mux_client_request_session: send fds failed\n' >&2
  exit 255
fi
printf 'argv:%s\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
exec sh -c "$cmd"
`
	if err := os.WriteFile(sshPath, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	target := SSHTarget{User: "runner", Host: "example.test", Port: "2222", TargetOS: targetLinux}
	artifacts, _, err := collectRunArtifactGlobs(t.Context(), target, workdir, dir, "run_artifacts", "cbx_artifacts", []string{"reports/first.txt", "reports/second.txt"})
	if err != nil {
		t.Fatalf("collect multiple artifact globs: %v", err)
	}
	if len(artifacts) != 1 {
		t.Fatalf("artifacts=%#v, want one archive", artifacts)
	}
	for _, name := range []string{"reports/first.txt", "reports/second.txt"} {
		if !stringSliceContains(tarGzNames(t, artifacts[0].Path), name) {
			t.Fatalf("artifact archive missing %q", name)
		}
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "artifact_safe_search_root") {
		t.Fatalf("artifact script leaked into SSH arguments:\n%s", log)
	}
}

func TestDelegatedRunArtifactScriptSkipsSlashNormalizedMatches(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "passwd"), []byte("repo fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tarLog := filepath.Join(dir, "tar.log")
	tarPath := filepath.Join(binDir, "tar")
	if err := os.WriteFile(tarPath, []byte(`#!/bin/sh
printf '%s\n' "$@" > "$CRABBOX_FAKE_TAR_LOG"
out=""
prev=""
for arg do
  if [ "$prev" = "-czf" ]; then out="$arg"; break; fi
  prev="$arg"
done
: > "$out"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_TAR_LOG", tarLog)
	cmd := exec.Command("bash", "-c", DelegatedRunArtifactScript(nil, []string{".//etc/passwd"}, 16, 1024*1024))
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("delegated artifact script failed: %v\n%s", err, out)
	}
	logData, err := os.ReadFile(tarLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logData), "/etc/passwd") {
		t.Fatalf("tar received slash-normalized path:\n%s", logData)
	}
	if !strings.Contains(string(logData), "--files-from\n/dev/null") {
		t.Fatalf("tar should receive an empty archive after rejecting slash-normalized matches:\n%s", logData)
	}
}

func TestDelegatedRunArtifactScriptRejectsDanglingRequiredArtifact(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join("reports", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing.json"), filepath.Join("reports", "data", "proof.json")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	out, err := exec.Command("bash", "-c", DelegatedRunArtifactScript([]string{"reports/data/**/*.json"}, nil, 16, 1024*1024)).CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 8 {
		t.Fatalf("error=%v, want exit 8; output=%s", err, out)
	}
	if !strings.Contains(string(out), "missing required artifact: reports/data/**/*.json") {
		t.Fatalf("missing required artifact output:\n%s", out)
	}
}

func TestDelegatedRunArtifactScriptRejectsIntermediateSymlinkRoot(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("safe", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "proof.txt"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join("safe", "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	out, err := exec.Command("bash", "-c", DelegatedRunArtifactScript([]string{"safe/link/*.txt"}, nil, 16, 1024*1024)).CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 8 {
		t.Fatalf("error=%v, want exit 8; output=%s", err, out)
	}
	if !strings.Contains(string(out), "missing required artifact: safe/link/*.txt") {
		t.Fatalf("missing required artifact output:\n%s", out)
	}
}

func TestRunCommandCleansEnvProfileWhenProbeFails(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, sshPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
cmd=""
for arg do
  cmd="$arg"
done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"secret=true"*) exit 9 ;;
esac
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", sshPort)
	profile := filepath.Join(dir, "env.profile")
	if err := os.WriteFile(profile, []byte("API_TOKEN=secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--allow-env", "API_TOKEN",
		"--env-from-profile", profile,
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want exit 7", err)
	}
	if !strings.Contains(exitErr.Message, "probe env profile") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(logData), "rm -f --") || !regexp.MustCompile(`\.crabbox/env/run_[a-f0-9]{32}\.env`).Match(logData) {
		t.Fatalf("cleanup command missing from ssh log:\n%s", logData)
	}
}

func TestRunCommandHardFailsMissingJSRuntimeBeforeCommand(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	script := `#!/bin/sh
cmd=""
for arg do
  cmd="$arg"
done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"` + missingRemoteToolPrefix + `"*) printf '` + missingRemoteToolPrefix + `pnpm\n' ;;
esac
exit 0
`
	installWorkspaceOwnerAwareSSH(t, sshPath, script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--keep-on-failure",
		"--", "pnpm", "test:docs",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 {
		t.Fatalf("error=%v, want exit 5", err)
	}
	for _, want := range []string{
		"remote raw workspace missing JS runtime tool(s): pnpm",
		"command starts with \"pnpm\"",
		"would fail before project code runs",
	} {
		if !strings.Contains(exitErr.Message, want) {
			t.Fatalf("message missing %q in %q", want, exitErr.Message)
		}
	}
	if strings.Contains(stderr.String(), "running on ") {
		t.Fatalf("remote command should not start after JS preflight failure:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "keep-on-failure: kept lease=cbx_env_profile_test") {
		t.Fatalf("keep-on-failure hint missing:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "releasing cbx_env_profile_test") {
		t.Fatalf("preflight failure should keep lease:\n%s", stderr.String())
	}
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(logData), "pnpm test:docs") {
		t.Fatalf("user command reached ssh log:\n%s", logData)
	}
}

func TestRunCommandKeepOnFailureKeepsLeaseAfterLocalActionsHydrationFailure(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	rsyncPath := filepath.Join(dir, "rsync")
	logPath := filepath.Join(dir, "ssh.log")
	configPath := filepath.Join(dir, ".crabbox.yaml")
	if err := os.WriteFile(configPath, []byte(`actions:
  workflow: .github/workflows/hydrate.yml
`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
cmd=""
for arg do
  cmd="$arg"
done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"nohup sh -c"*) printf '123\n'; exit 0 ;;
  *"kill -0 '123'"*) printf 'exit=unknown\nno marker written\n'; exit 0 ;;
esac
exit 0
`
	installWorkspaceOwnerAwareSSH(t, sshPath, script)
	if err := os.WriteFile(rsyncPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	releases := 0
	runEnvProfileTestReleaseHook = func() error {
		releases++
		return nil
	}
	t.Cleanup(func() { runEnvProfileTestReleaseHook = nil })
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_CONFIG", configPath)
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")

	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--keep-on-failure",
		"--", "pnpm", "test:docs",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want exit 7\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(exitErr.Message, "local Actions hydration exited before writing marker") {
		t.Fatalf("message missing local Actions hydration failure: %q", exitErr.Message)
	}
	if !strings.Contains(stderr.String(), "keep-on-failure: kept lease=cbx_env_profile_test") {
		t.Fatalf("keep-on-failure hint missing:\n%s", stderr.String())
	}
	if releases != 0 {
		t.Fatalf("local Actions hydration failure released kept lease %d time(s)\n%s", releases, stderr.String())
	}
}

func TestRunCommandSyncOnlyIgnoresJSCommandRuntime(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	script := `#!/bin/sh
cmd=""
for arg do
  cmd="$arg"
done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"` + missingRemoteToolPrefix + `"*) printf 'pnpm\n' ;;
esac
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--sync-only",
		"--", "pnpm", "test",
	})
	if err != nil {
		t.Fatalf("sync-only should ignore command runtime: %v", err)
	}
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(logData), "command -v") {
		t.Fatalf("sync-only should not probe command runtime:\n%s", logData)
	}
}

func TestRunCommandEmptyReplacementLists(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX recording SSH fixture")
	}
	// Compile once before the recording fixture deliberately removes Go from PATH.
	artifact, err := runner.DevelopmentSource().Open(t.Context(), runtimeartifact.Target{OS: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		t.Fatal(err)
	}
	if err := artifact.Close(); err != nil {
		t.Fatal(err)
	}
	nativePath := os.Getenv("PATH")
	for _, tc := range []struct {
		name      string
		flags     []string
		auto      bool
		wantAllow bool
		wantJUnit bool
	}{
		{name: "cleared"},
		{name: "CLI append and selection", flags: []string{"--allow-env", "BUILD_FLAVOR", "--junit", "new-report.xml"}, wantAllow: true, wantJUnit: true},
		{name: "auto remains independent", auto: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("CRABBOX_CONFIG", "")
			// Allowlist assertions observe stdin uploads as well as command strings.
			logPath := installRecordingSSH(t, dir, `
case "$match" in
  *'cat > '*'/values.sh'*) /bin/cat >> "$CRABBOX_FAKE_SSH_LOG"; exit 0 ;;
esac
`)
			requestPath := filepath.Join(dir, "filesystem.request")
			t.Setenv("CRABBOX_FAKE_SSH_FILESYSTEM_PATH", nativePath)
			t.Setenv("CRABBOX_FAKE_SSH_FILESYSTEM_REQUEST", requestPath)
			for _, name := range []string{"CI", "NODE_OPTIONS", "BUILD_FLAVOR"} {
				t.Setenv(name, "synthetic-local-proof")
			}
			writeReplacementListConfig(t, "crabbox.yaml", fmt.Sprintf("env:\n  allow: [CI, NODE_OPTIONS, BUILD_FLAVOR]\nresults:\n  junit: [old-report.xml]\n  auto: %t\nrun:\n  preflightTools: [cmake]\n", tc.auto))
			writeReplacementListConfig(t, ".crabbox.yaml", "env:\n  allow: []\nresults:\n  junit: []\nrun:\n  preflightTools: []\n")
			args := []string{"--provider", "ssh", "--static-host", "127.0.0.1", "--static-port", openLoopbackSSHPort(t), "--static-user", "runner", "--static-work-root", filepath.Join(dir, "remote"), "--no-sync", "--preflight"}
			if runtime.GOOS == "darwin" {
				args = append(args, "--target", "macos")
			}
			args = append(args, tc.flags...)
			args = append(args, "--", "true")
			var stdout, stderr bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), args); err != nil {
				t.Fatalf("run error=%v\nstderr=%s", err, stderr.String())
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(data)
			for _, forbidden := range []string{"old-report.xml", "NODE_OPTIONS=", "CI=", "cmake --version"} {
				if strings.Contains(log, forbidden) {
					t.Errorf("cleared config reached SSH transport: %s", forbidden)
				}
			}
			if strings.Contains(log, "BUILD_FLAVOR=") != tc.wantAllow {
				t.Errorf("forwarding BUILD_FLAVOR does not match CLI append=%t", tc.wantAllow)
			}
			requestData, requestErr := os.ReadFile(requestPath)
			if !tc.wantJUnit && !tc.auto {
				if !os.IsNotExist(requestErr) {
					t.Errorf("cleared results started a filesystem request: %v", requestErr)
				}
			} else {
				if requestErr != nil {
					t.Fatal(requestErr)
				}
				frame, err := runnerwire.NewReader(bytes.NewReader(requestData), 0).Next()
				if err != nil || frame.Header.Kind != runnerwire.Request {
					t.Fatalf("filesystem request frame: %v, %s", err, frame.Header.Kind)
				}
				var request runner.Request
				if err := json.Unmarshal(frame.Header.Meta, &request); err != nil {
					t.Fatal(err)
				}
				var wantPaths []string
				if tc.wantJUnit {
					wantPaths = []string{"new-report.xml"}
				}
				if request.Operation != runner.Collect || !slices.Equal(request.Paths, wantPaths) || request.Auto != tc.auto {
					t.Errorf("filesystem collection=%+v; want paths=%v auto=%t", request, wantPaths, tc.auto)
				}
			}
			if strings.Contains(log, remoteResultsMarker) != tc.auto {
				t.Errorf("auto collection marker does not match results.auto=%t", tc.auto)
			}
			if !strings.Contains(log, "CRABBOX_RUN_ID=") {
				t.Error("clearing allowlist removed independent execution metadata")
			}
		})
	}
}

func TestRunCommandSkipsJSRuntimePreflightWithForwardedPATH(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	script := `#!/bin/sh
cmd=""
for arg do
  cmd="$arg"
done
printf '%s\n---\n' "$cmd" >> "$CRABBOX_FAKE_SSH_LOG"
case "$cmd" in
  *"` + missingRemoteToolPrefix + `"*) printf '` + missingRemoteToolPrefix + `pnpm\n' ;;
esac
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "run-env-profile-test",
		"--no-sync",
		"--allow-env", "PATH",
		"--", "pnpm", "test",
	})
	if err != nil {
		t.Fatalf("forwarded PATH should skip hard runtime preflight: %v", err)
	}
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(logData), missingRemoteToolPrefix) {
		t.Fatalf("forwarded PATH should skip command runtime probe:\n%s", logData)
	}
	if !strings.Contains(string(logData), "pnpm") {
		t.Fatalf("user command missing from ssh log:\n%s", logData)
	}
}

func TestValidateRunEnvHelperTargetRejectsNativeWindows(t *testing.T) {
	err := validateRunEnvHelperTarget(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, ".crabbox/env/live")
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--env-helper is not supported for native Windows targets yet") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	if err := validateRunEnvHelperTarget(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}, ".crabbox/env/live"); err != nil {
		t.Fatalf("wsl2 helper rejected: %v", err)
	}
}

func TestRunCommandRejectsWindowsEnvHelperBeforeRemoteCommands(t *testing.T) {
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	script := `#!/bin/sh
printf 'ssh called\n' >> "$CRABBOX_FAKE_SSH_LOG"
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	profile := filepath.Join(dir, "env.profile")
	if err := os.WriteFile(profile, []byte("API_TOKEN=secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{
		"--provider", "windows-env-helper-test",
		"--target", "windows",
		"--windows-mode", "normal",
		"--static-host", "203.0.113.10",
		"--static-user", "crabbox",
		"--static-work-root", `C:\crabbox-test`,
		"--no-sync",
		"--allow-env", "API_TOKEN",
		"--env-from-profile", profile,
		"--env-helper", "live",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--env-helper is not supported for native Windows targets yet") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	if _, readErr := os.ReadFile(logPath); !os.IsNotExist(readErr) {
		t.Fatalf("ssh should not run before Windows env-helper rejection, readErr=%v", readErr)
	}
}

func isolateRunTestUserDirs(t *testing.T, dir string) {
	t.Helper()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg-state"))
}

func TestFullResyncPrunesEvenWhenDeleteDisabled(t *testing.T) {
	for _, tt := range []struct {
		name       string
		delete     bool
		fullResync bool
		want       bool
	}{
		{name: "normal delete off", want: false},
		{name: "normal delete on", delete: true, want: true},
		{name: "full resync delete off", fullResync: true, want: true},
		{name: "full resync delete on", delete: true, fullResync: true, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldPruneRemoteSync(tt.delete, tt.fullResync); got != tt.want {
				t.Fatalf("shouldPruneRemoteSync=%t want %t", got, tt.want)
			}
		})
	}
}

func TestFullResyncSeedsPruneManifestFromGit(t *testing.T) {
	if !shouldSeedRemotePruneManifest(false, true) {
		t.Fatal("full-resync should seed old manifest from git before pruning")
	}
	if !shouldSeedRemotePruneManifest(true, false) {
		t.Fatal("hydrated actions workspace should seed old manifest from git before pruning")
	}
	if shouldSeedRemotePruneManifest(false, false) {
		t.Fatal("normal non-hydrated sync should not seed old manifest from git")
	}
}

type fullResyncActionsTestOptions struct {
	timingJSON       bool
	failFingerprint  bool
	noHydrate        bool
	noSync           bool
	normalSync       bool
	syncOnly         bool
	failInvalidation bool
	failBinding      bool
	workRoot         string
	adoptedWorkspace string
	workflow         string
	mutateWorkflow   bool
	markerOrigin     string
	identityExit     string
	hydratedOrigin   string
	markerExit       string
	actionsRepo      string
	noOrigin         bool
	explicitHydrate  bool
	hydrateRepo      string
	seedFallback     bool
}

type fullResyncActionsTestResult struct {
	err             error
	runAfterErr     error
	stdout          string
	stderr          string
	events          []string
	resetCommand    string
	syncTarget      string
	hydrationScript string
}

func runFullResyncActionsTest(t *testing.T, opts fullResyncActionsTestOptions) fullResyncActionsTestResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	repoRoot := filepath.Join(dir, "crabbox")
	workflowPath := filepath.Join(repoRoot, ".github", "workflows", "hydrate.yml")
	if err := os.MkdirAll(filepath.Dir(workflowPath), 0o755); err != nil {
		t.Fatal(err)
	}
	workflow := opts.workflow
	if workflow == "" {
		workflow = `name: Hydrate
on:
  workflow_dispatch:
    inputs:
      crabbox_id:
        required: true
      crabbox_runner_label:
        required: true
      crabbox_keep_alive_minutes:
        required: true
jobs:
  hydrate:
    steps:
      - run: echo prepared-snapshot
`
	}
	if err := os.WriteFile(workflowPath, []byte(workflow), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Crabbox Test"},
		{"remote", "add", "origin", "https://github.com/example-org/crabbox.git"},
		{"add", "."},
		{"commit", "-qm", "fixture"},
	} {
		if opts.noOrigin && args[0] == "remote" {
			continue
		}
		cmd := exec.Command("git", args...)
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if opts.seedFallback {
		runGit(t, repoRoot, "update-ref", "refs/remotes/origin/main", "HEAD")
	}
	t.Chdir(repoRoot)
	sshPath := filepath.Join(dir, "ssh")
	rsyncPath := filepath.Join(dir, "rsync")
	eventsPath := filepath.Join(dir, "events")
	hydratedPath := filepath.Join(dir, "hydrated")
	resetCommandPath := filepath.Join(dir, "reset-command")
	syncTargetPath := filepath.Join(dir, "sync-target")
	hydrationScriptPath := filepath.Join(dir, "hydration-script")
	configPath := filepath.Join(dir, ".crabbox.yaml")
	sshScript := `#!/bin/sh
remote=""
for arg do remote="$arg"; done
current=$remote
decoded_view=""
decode_depth=0
while [ "$decode_depth" -lt 3 ]; do
  case "$current" in
    *'payload_b64="'*'"; decoded=; if command -v base64'*)
      payload_b64=${current#*'payload_b64="'}
      payload_b64=${payload_b64%%'"; decoded=; if command -v base64'*}
      current=$(printf %s "$payload_b64" | /usr/bin/base64 --decode 2>/dev/null) ||
        current=$(printf %s "$payload_b64" | /usr/bin/base64 -d 2>/dev/null) ||
        current=$(printf %s "$payload_b64" | /usr/bin/base64 -D 2>/dev/null) || break
      decoded_view="$decoded_view
$current"
      decode_depth=$((decode_depth + 1))
      ;;
    *) break ;;
  esac
done
if [ -n "$decoded_view" ]; then remote=$decoded_view; fi
case "$remote" in
  *"origin_git clone"*)
    if [ "$CRABBOX_FAKE_SEED_FALLBACK" = "1" ]; then
      printf '%s\n' 'fatal: unable to access: Could not resolve host: github.com' >&2
      exit 78
    fi
    ;;
  *'rm -f -- "$meta_dir/sync-fingerprint"'*)
    if [ "${CRABBOX_FAKE_PREPARATION_TIMING:-0}" = "1" ]; then sleep 0.03; fi
    if [ "${CRABBOX_FAKE_FINGERPRINT_FAIL:-0}" = "1" ]; then
      printf 'fingerprint invalidation denied\n' >&2
      exit 1
    fi
    case "$remote" in *"pnpm"*"test"*) printf 'command\n' >> "$CRABBOX_FAKE_EVENTS" ;; esac
    exit 0
    ;;
  *'CRABBOX_LOCAL_ACTIONS_NODE_PATH'*)
    printf 'env-handoff\n' >> "$CRABBOX_FAKE_EVENTS"
    exit 0
    ;;
  *'exact_git_root || exit 2'*'git remote get-url origin'*)
    printf 'verify-workspace\n' >> "$CRABBOX_FAKE_EVENTS"
    if [ -f "$CRABBOX_FAKE_HYDRATED" ] && [ -n "$CRABBOX_FAKE_HYDRATED_ORIGIN" ]; then
      printf '%s\n' "$CRABBOX_FAKE_HYDRATED_ORIGIN"
    else
      printf '%s\n' "$CRABBOX_FAKE_MARKER_ORIGIN"
    fi
    exit "${CRABBOX_FAKE_IDENTITY_EXIT:-0}"
    ;;
esac
# Match the dedicated probe, not metadata programs which also contain pwd -P.
# The decoded witness quotes its registrar's command assignment once.
if [ "$current" = 'pwd -P' ] || printf '%s\n' "$current" | grep -Fqx -- ` + shellQuote(`owner_command='\''pwd -P'\''`) + `; then
  printf 'bind-workspace\n' >> "$CRABBOX_FAKE_EVENTS"
  if [ "${CRABBOX_FAKE_BINDING_FAIL:-0}" = "1" ]; then exit 41; fi
  printf '/fixture-root\n'
  exit 0
fi
# A witness has its own rm commands; do not match them across payload lines.
marker_mutation=$(printf '%s\n' "$remote" | awk '
  /rm -f/ && /[.]crabbox\/actions\/cbx_env_profile_test[.]env[.]sh/ { print "clear"; exit }
  /rm -f/ && /[.]crabbox\/actions\/cbx_env_profile_test[.]env/ { print "invalidate"; exit }
')
case "$marker_mutation:$remote" in
  *"protocol_action='acquire'"*) printf 'owner-acquire\n' >> "$CRABBOX_FAKE_EVENTS"; printf ACQUIRED; exit 0 ;;
  *"protocol_action='renew'"*) printf RENEWED; exit 0 ;;
  *"protocol_action='inspect'"*)
    if [ -e "$CRABBOX_FAKE_OWNER_CHILD" ]; then printf CHILD; else printf OWNED; fi
    exit 0
    ;;
  *"protocol_action='release'"*) printf 'owner-release\n' >> "$CRABBOX_FAKE_EVENTS"; printf RELEASED; exit 0 ;;
  *"rsync-stop."*"phase_live="*)
    : > "$CRABBOX_FAKE_OWNER_CHILD"
    printf '123\n'
    exit 0
    ;;
  *'touch "$HOME/.crabbox/workspace-owners/'*"rsync-stop."*)
    rm -f "$CRABBOX_FAKE_OWNER_CHILD"
    exit 0
    ;;
  *"nohup"*"cbx_env_profile_test.local.sh"*)
    if [ "${CRABBOX_FAKE_PREPARATION_TIMING:-0}" = "1" ]; then sleep 0.03; fi
    printf 'hydrate\n' >> "$CRABBOX_FAKE_EVENTS"
    : > "$CRABBOX_FAKE_HYDRATED"
    printf '123\n'
    ;;
  clear:*)
    printf 'clear\n' >> "$CRABBOX_FAKE_EVENTS"
    ;;
  invalidate:*)
    printf 'invalidate\n' >> "$CRABBOX_FAKE_EVENTS"
    if [ "${CRABBOX_FAKE_INVALIDATE_FAIL:-0}" = "1" ]; then
      printf 'marker invalidation denied\n' >&2
      exit 1
    fi
    if [ "${CRABBOX_FAKE_MUTATE_WORKFLOW:-0}" = "1" ]; then
      cat > "$CRABBOX_FAKE_WORKFLOW_PATH" <<'EOF'
jobs:
  hydrate:
    steps:
      - run: echo "${{ matrix.node }}"
EOF
    fi
    ;;
  *"rm -rf --"*)
    printf 'reset\n' >> "$CRABBOX_FAKE_EVENTS"
    printf '%s\n' "$remote" > "$CRABBOX_FAKE_RESET_COMMAND"
    ;;
  *"cat >"*"cbx_env_profile_test.local.sh"*)
    /bin/cat > "$CRABBOX_FAKE_HYDRATION_SCRIPT"
    exit 0
    ;;
  *"cat "*".crabbox/actions/cbx_env_profile_test.env"*)
    if [ -n "$CRABBOX_FAKE_MARKER_EXIT" ]; then
      exit "$CRABBOX_FAKE_MARKER_EXIT"
    fi
    if [ -e "$CRABBOX_FAKE_HYDRATED" ]; then
      printf 'WORKSPACE=%s\n' "$CRABBOX_FAKE_CANONICAL_WORKSPACE"
      printf '%s\n' \
        'RUN_ID=local-cbx_env_profile_test' \
        'ENV_FILE=/home/crabbox/.crabbox/actions/cbx_env_profile_test.env.sh'
    elif [ "$CRABBOX_FAKE_EXPLICIT_HYDRATE" != "1" ]; then
      printf 'WORKSPACE=%s\n' "$CRABBOX_FAKE_ADOPTED_WORKSPACE"
      printf '%s\n' \
        'RUN_ID=123' \
        'ENV_FILE=/home/crabbox/.crabbox/actions/cbx_env_profile_test.env.sh'
    fi
    ;;
  *"pnpm"*"test"*)
    printf 'command\n' >> "$CRABBOX_FAKE_EVENTS"
    ;;
esac
/bin/cat >/dev/null || true
exit 0
`
	rsyncScript := `#!/bin/sh
printf 'sync\n' >> "$CRABBOX_FAKE_EVENTS"
last=""
for arg do last="$arg"; done
printf '%s\n' "$last" > "$CRABBOX_FAKE_SYNC_TARGET"
exit 0
`
	if err := os.WriteFile(sshPath, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rsyncPath, []byte(rsyncScript), 0o755); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("actions:\n  workflow: .github/workflows/hydrate.yml\n  repo: %q\nsync:\n  fingerprint: false\n  gitSeed: %t\n", opts.actionsRepo, opts.seedFallback)
	if opts.seedFallback {
		config += "  baseRef: main\n"
		t.Setenv("CRABBOX_FAKE_SEED_FALLBACK", "1")
	}
	if opts.workRoot != "" {
		config += fmt.Sprintf("workRoot: %q\n", opts.workRoot)
	}
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_CONFIG", configPath)
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
	t.Setenv("CRABBOX_FAKE_EVENTS", eventsPath)
	t.Setenv("CRABBOX_FAKE_HYDRATED", hydratedPath)
	t.Setenv("CRABBOX_FAKE_RESET_COMMAND", resetCommandPath)
	t.Setenv("CRABBOX_FAKE_SYNC_TARGET", syncTargetPath)
	t.Setenv("CRABBOX_FAKE_HYDRATION_SCRIPT", hydrationScriptPath)
	t.Setenv("CRABBOX_FAKE_WORKFLOW_PATH", workflowPath)
	t.Setenv("CRABBOX_FAKE_OWNER_CHILD", filepath.Join(dir, "owner-child"))
	cfg := defaultConfig()
	if opts.workRoot != "" {
		cfg.WorkRoot = opts.workRoot
	}
	canonicalWorkspace := remoteJoin(cfg, "cbx_env_profile_test", "crabbox")
	if !strings.HasPrefix(canonicalWorkspace, "/") {
		canonicalWorkspace = "/fixture-root/" + canonicalWorkspace
	}
	adoptedWorkspace := opts.adoptedWorkspace
	if adoptedWorkspace == "" {
		adoptedWorkspace = canonicalWorkspace
	}
	t.Setenv("CRABBOX_FAKE_CANONICAL_WORKSPACE", canonicalWorkspace)
	t.Setenv("CRABBOX_FAKE_ADOPTED_WORKSPACE", adoptedWorkspace)
	t.Setenv("CRABBOX_FAKE_MARKER_ORIGIN", blank(opts.markerOrigin, "https://github.com/example-org/crabbox.git"))
	t.Setenv("CRABBOX_FAKE_IDENTITY_EXIT", blank(opts.identityExit, "0"))
	t.Setenv("CRABBOX_FAKE_HYDRATED_ORIGIN", opts.hydratedOrigin)
	t.Setenv("CRABBOX_FAKE_MARKER_EXIT", opts.markerExit)
	if opts.failBinding {
		t.Setenv("CRABBOX_FAKE_BINDING_FAIL", "1")
	}
	if opts.failInvalidation {
		t.Setenv("CRABBOX_FAKE_INVALIDATE_FAIL", "1")
	}
	if opts.mutateWorkflow {
		t.Setenv("CRABBOX_FAKE_MUTATE_WORKFLOW", "1")
	}
	if opts.timingJSON {
		t.Setenv("CRABBOX_FAKE_PREPARATION_TIMING", "1")
	}
	if opts.failFingerprint {
		t.Setenv("CRABBOX_FAKE_FINGERPRINT_FAIL", "1")
	}
	args := []string{
		"--provider", "run-env-profile-test",
		"--id", "cbx_env_profile_test",
	}
	if opts.timingJSON {
		args = append(args, "--timing-json")
	}
	if opts.noSync {
		args = append(args, "--no-sync")
	} else if !opts.normalSync {
		args = append(args, "--full-resync")
	}
	if opts.noHydrate {
		args = append(args, "--no-hydrate")
	}
	if opts.syncOnly {
		args = append(args, "--sync-only")
	} else {
		args = append(args, "--", "pnpm", "test")
	}
	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	var err, runAfterErr error
	if opts.explicitHydrate {
		t.Setenv("CRABBOX_FAKE_EXPLICIT_HYDRATE", "1")
		const leaseID = "cbx_env_profile_test"
		hydrateArgs := []string{"actions", "hydrate", "--provider", "run-env-profile-test", "--id", leaseID, "--wait-timeout", "5s"}
		if opts.hydrateRepo != "" {
			hydrateArgs = append(hydrateArgs, "--repo", opts.hydrateRepo)
		}
		err = app.Run(t.Context(), hydrateArgs)
		runAfterErr = (App{Stdout: io.Discard, Stderr: io.Discard}).Run(t.Context(), []string{
			"run", "--provider", "run-env-profile-test", "--id", leaseID, "--no-sync", "--no-hydrate", "--", "pnpm", "test",
		})
	} else {
		err = app.runCommand(context.Background(), args)
	}
	eventsData, readErr := os.ReadFile(eventsPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	readOptional := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
	return fullResyncActionsTestResult{
		err:             err,
		runAfterErr:     runAfterErr,
		stdout:          stdout.String(),
		stderr:          stderr.String(),
		events:          strings.Fields(string(eventsData)),
		resetCommand:    readOptional(resetCommandPath),
		syncTarget:      readOptional(syncTargetPath),
		hydrationScript: readOptional(hydrationScriptPath),
	}
}

func TestRunCommandRejectsForeignActionsWorkspaceBeforeMutation(t *testing.T) {
	for _, mode := range []string{"no-sync", "normal-sync", "full-resync"} {
		t.Run(mode, func(t *testing.T) {
			workspace := "/work/another-project"
			if mode == "full-resync" {
				workspace = remoteJoin(defaultConfig(), "cbx_env_profile_test", "crabbox")
			}
			result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{
				noSync:           mode == "no-sync",
				noHydrate:        mode == "no-sync",
				normalSync:       mode == "normal-sync",
				adoptedWorkspace: workspace,
				markerOrigin:     "https://github.com/example-org/another-project.git",
				actionsRepo:      "example-org/workflow",
			})
			var exitErr ExitError
			if !AsExitError(result.err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "does not match an authorized repository") {
				t.Errorf("error=%v, want repository mismatch\nstderr=%s", result.err, result.stderr)
			}
			if result.resetCommand != "" || result.syncTarget != "" || result.hydrationScript != "" {
				t.Error("foreign Actions workspace was mutated")
			}
			assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "owner-release"})
		})
	}
}

func TestRunCommandAcceptsExplicitActionsWorkspaceRepository(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{
		noSync: true, noHydrate: true, adoptedWorkspace: "/work/custom-project",
		markerOrigin: "git@github.com:example-org/another-project.git",
		actionsRepo:  "example-org/another-project",
	})
	if result.err != nil {
		t.Fatalf("explicit repository rejected: %v", result.err)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "command", "owner-release"})
}

func TestRunCommandRejectsUnverifiableActionsWorkspaceBeforeMutation(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{identityExit: "2"})
	if result.err == nil {
		t.Fatal("failed Git identity probe was ignored")
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "owner-release"})
}

func TestRunCommandRejectsUnreadableActionsMarkerBeforeMutation(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{markerExit: "42"})
	if result.err == nil {
		t.Fatal("failed marker read was treated as absence")
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "owner-release"})
}

func TestRunCommandRejectsActionsWorkspaceWithoutInvokingOrigin(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{noSync: true, noHydrate: true, noOrigin: true})
	var exitErr ExitError
	if !AsExitError(result.err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "authorized repository origin") {
		t.Fatalf("error=%v, want missing invoking repository origin", result.err)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "owner-release"})
}

func TestRunCommandVerifiesFreshActionsWorkspaceBeforeCommand(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{
		hydratedOrigin: "https://github.com/example-org/other.git",
		actionsRepo:    "example-org/other",
	})
	var exitErr ExitError
	if !AsExitError(result.err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, "does not match an authorized repository") {
		t.Fatalf("error=%v, want fresh workspace repository mismatch", result.err)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "invalidate", "reset", "sync", "clear", "hydrate", "verify-workspace", "owner-release"})
}

func TestExplicitLocalActionsHydrationVerifiesWorkspaceBeforeSuccess(t *testing.T) {
	for _, tt := range []struct {
		name     string
		options  fullResyncActionsTestOptions
		exitCode int
		message  string
	}{
		{
			name:     "file-only fallback without a Git root",
			options:  fullResyncActionsTestOptions{seedFallback: true, identityExit: "2"},
			exitCode: 7,
			message:  "cannot verify Actions workspace Git root and origin; refusing workspace adoption",
		},
		{name: "same origin after fallback", options: fullResyncActionsTestOptions{seedFallback: true}},
		{
			name:    "configured origin",
			options: fullResyncActionsTestOptions{noOrigin: true, actionsRepo: "example-org/workflow", hydratedOrigin: "git@github.com:example-org/workflow.git"},
		},
		{
			name:     "flag-only foreign origin",
			options:  fullResyncActionsTestOptions{hydrateRepo: "example-org/workflow", hydratedOrigin: "git@github.com:example-org/workflow.git"},
			exitCode: 2,
			message:  "Actions workspace repository does not match an authorized repository",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := tt.options
			opts.explicitHydrate = true
			result := runFullResyncActionsTest(t, opts)
			if opts.seedFallback && !strings.Contains(result.stderr, "git origin fallback reason=origin_unavailable; using plain manifest sync") {
				t.Fatalf("explicit hydration did not exercise the file-only fallback: %v\n%s", result.err, result.stderr)
			}
			hasSummary := strings.Contains(result.stdout, "actions hydrated local ")
			hasCompletion := strings.Contains(result.stdout, "actions hydrate complete ")
			wantEvents := []string{"owner-acquire", "clear", "sync", "hydrate", "verify-workspace"}
			if tt.exitCode != 0 {
				var exitErr ExitError
				if !AsExitError(result.err, &exitErr) || exitErr.Code != tt.exitCode ||
					!strings.Contains(exitErr.Message, "local Actions hydration failed") || !strings.Contains(exitErr.Message, tt.message) || hasSummary || hasCompletion {
					t.Fatalf("hydrate error=%v, want exit %d with %q and no success output\nstdout=%s\nstderr=%s", result.err, tt.exitCode, tt.message, result.stdout, result.stderr)
				}
				if result.runAfterErr == nil || !strings.Contains(result.runAfterErr.Error(), tt.message) {
					t.Fatalf("run after failed hydration returned %v, want %q", result.runAfterErr, tt.message)
				}
			} else {
				if result.err != nil || !hasSummary || !hasCompletion || result.runAfterErr != nil {
					t.Fatalf("hydrate error=%v, run error=%v\nstdout=%s\nstderr=%s", result.err, result.runAfterErr, result.stdout, result.stderr)
				}
				wantEvents = append(wantEvents, "env-handoff")
			}
			wantEvents = append(wantEvents, "owner-release", "owner-acquire", "verify-workspace")
			if tt.exitCode == 0 {
				wantEvents = append(wantEvents, "command")
			}
			assertRunEvents(t, result.events, append(wantEvents, "owner-release"))
		})
	}
}

func TestRunCommandPreservesSameRepositoryCustomActionsWorkspace(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{
		noSync: true, noHydrate: true, adoptedWorkspace: "/work/custom-project",
		markerOrigin: "git@github.com:example-org/crabbox.git",
	})
	if result.err != nil {
		t.Fatalf("same-repository custom workspace rejected: %v", result.err)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "command", "owner-release"})
	if !strings.Contains(result.stderr, "workdir=/work/custom-project") {
		t.Fatalf("custom workspace not retained:\n%s", result.stderr)
	}
}

func assertRunEvents(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events=%v want %v", got, want)
	}
}

type runPreparationTimingProvider struct{ runEnvProfileTestProvider }

func (runPreparationTimingProvider) Spec() ProviderSpec {
	spec := (runEnvProfileTestProvider{}).Spec()
	spec.Name = "run-preparation-timing-test"
	return spec
}

func (p runPreparationTimingProvider) Configure(Config, Runtime) (Backend, error) {
	return runPreparationTimingBackend{runEnvProfileTestBackend{spec: p.Spec()}}, nil
}

type runPreparationTimingBackend struct{ runEnvProfileTestBackend }

func (b runPreparationTimingBackend) Resolve(ctx context.Context, req ResolveRequest) (LeaseTarget, error) {
	scope := ctx.Value(nativeRuntimeScopeKey{}).(*nativeRuntimeScope)
	scope.manifest = "fixture"
	scope.discoveryErr = nil
	scope.loadOnce.Do(func() {})
	scope.ready = func(context.Context, *SSHTarget, io.Writer) error {
		time.Sleep(30 * time.Millisecond)
		return errors.New("fixture cold runtime preparation failed")
	}
	return b.runEnvProfileTestBackend.Resolve(ctx, req)
}

func TestRunCommandColdRuntimePreparationFailureTiming(t *testing.T) {
	for _, syncOnly := range []bool{false, true} {
		t.Run(fmt.Sprint("sync-only=", syncOnly), func(t *testing.T) {
			setupRunCleanupWorkspaceOwnerTest(t)
			provider := runPreparationTimingProvider{}
			RegisterProvider(provider)
			t.Cleanup(func() { delete(providerRegistry, provider.Spec().Name) })
			args := []string{"--provider", provider.Spec().Name, "--id", "cbx_env_profile_test", "--no-sync", "--timing-json"}
			if syncOnly {
				args = append(args, "--sync-only")
			} else {
				args = append(args, "--", "true")
			}
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), args)
			if err == nil || !strings.Contains(err.Error(), "fixture cold runtime preparation failed") {
				t.Fatalf("unexpected error=%v\nstderr=%s", err, stderr.String())
			}
			var report TimingReport
			for _, line := range strings.Split(stderr.String(), "\n") {
				var candidate TimingReport
				if json.Unmarshal([]byte(line), &candidate) == nil && candidate.LeaseID == "cbx_env_profile_test" {
					report = candidate
				}
			}
			var runtimeMs int64
			for _, phase := range report.RunnerPhases {
				if phase.Name == "runtime.prepare" {
					runtimeMs += phase.Ms
				}
			}
			if report.ExitCode == 0 || report.CommandMs != 0 || runtimeMs < 30 {
				t.Fatalf("cold preparation failure lost timing: %#v", report)
			}
		})
	}
}

func TestRunCommandPostSyncPreparationTiming(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     bool
		syncOnly bool
	}{
		{name: "success"},
		{name: "fingerprint failure", fail: true},
		{name: "sync only", syncOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{
				timingJSON: true, failFingerprint: tc.fail, syncOnly: tc.syncOnly,
			})
			wantCode := 0
			if tc.fail {
				wantCode = 7
				var exitErr ExitError
				if !AsExitError(result.err, &exitErr) || exitErr.Code != wantCode || !strings.Contains(exitErr.Message, "invalidate reusable sync fingerprint") {
					t.Fatalf("error=%v, want fingerprint failure", result.err)
				}
			} else if result.err != nil {
				t.Fatalf("run error=%v\nstderr=%s", result.err, result.stderr)
			}
			var report TimingReport
			for _, line := range strings.Split(result.stderr, "\n") {
				var candidate TimingReport
				if json.Unmarshal([]byte(line), &candidate) == nil && candidate.LeaseID == "cbx_env_profile_test" {
					report = candidate
				}
			}
			if report.LeaseID == "" || report.ExitCode != wantCode {
				t.Fatalf("missing or incorrect timing report: %#v\nstderr=%s", report, result.stderr)
			}
			preparation := make(map[string]int64)
			for _, phase := range report.RunnerPhases {
				if phase.Name == "workspace.invalidate" || phase.Name == "actions.hydrate" {
					if phase.LeaseID != report.LeaseID {
						t.Fatalf("phase identity=%#v", phase)
					}
					preparation[phase.Name] += phase.Ms
				}
			}
			if tc.syncOnly {
				if len(preparation) != 0 {
					t.Fatalf("sync-only performed command preparation: %v", preparation)
				}
			} else {
				if preparation["workspace.invalidate"] < 30 {
					t.Fatalf("fingerprint preparation was not measured: %v", report.RunnerPhases)
				}
				if !tc.fail && preparation["actions.hydrate"] < 30 {
					t.Fatalf("Actions hydration was not measured: %v", report.RunnerPhases)
				}
			}
			if (tc.fail || tc.syncOnly) && slices.Contains(result.events, "command") {
				t.Fatalf("unexpected command execution: %v", result.events)
			}
		})
	}
}

func TestRunCommandFullResyncRehydratesAdoptedActionsWorkspaceInOrderUnderOwner(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{})
	if result.err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "invalidate", "reset", "sync", "clear", "hydrate", "verify-workspace", "env-handoff", "command", "owner-release"})
	canonicalWorkspace := remoteJoin(defaultConfig(), "cbx_env_profile_test", "crabbox")
	for name, value := range map[string]string{
		"reset command":    result.resetCommand,
		"sync target":      result.syncTarget,
		"hydration script": result.hydrationScript,
	} {
		if !strings.Contains(value, canonicalWorkspace) {
			t.Fatalf("%s does not use canonical workspace %q:\n%s", name, canonicalWorkspace, value)
		}
	}
}

func TestRunCommandFullResyncBindsRelativeActionsWorkspaceBeforeMutation(t *testing.T) {
	const rawWorkspace = "work/cbx_env_profile_test/crabbox"
	const boundWorkspace = "/fixture-root/" + rawWorkspace
	tests := []struct {
		name        string
		adopted     string
		failBinding bool
		wantExit    int
		wantMessage string
	}{
		{name: "adopted-absolute", adopted: boundWorkspace},
		{name: "configured-relative", adopted: rawWorkspace},
		{name: "different-workspace", adopted: "/fixture-root/other", wantExit: 2, wantMessage: "local hydration uses"},
		{name: "binding-failure", adopted: rawWorkspace, failBinding: true, wantExit: 7, wantMessage: "resolve local Actions workspace"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{
				workRoot:         "work",
				adoptedWorkspace: tt.adopted,
				failBinding:      tt.failBinding,
			})
			if tt.wantExit != 0 {
				var exitErr ExitError
				if !AsExitError(result.err, &exitErr) || exitErr.Code != tt.wantExit || !strings.Contains(exitErr.Message, tt.wantMessage) {
					t.Errorf("error=%v, want exit %d containing %q\nstdout=%s\nstderr=%s", result.err, tt.wantExit, tt.wantMessage, result.stdout, result.stderr)
				}
				if result.resetCommand != "" || result.syncTarget != "" || result.hydrationScript != "" {
					t.Error("workspace mutation occurred after refused preparation")
				}
				if tt.failBinding {
					assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "bind-workspace", "owner-release"})
				} else {
					var effects []string
					for _, event := range result.events {
						if event != "bind-workspace" {
							effects = append(effects, event)
						}
					}
					assertRunEvents(t, effects, []string{"owner-acquire", "verify-workspace", "owner-release"})
				}
				return
			}
			if result.err != nil {
				t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
			}
			assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "bind-workspace", "invalidate", "reset", "sync", "clear", "hydrate", "verify-workspace", "env-handoff", "command", "owner-release"})
			for name, value := range map[string]string{
				"reset command":    result.resetCommand,
				"sync target":      result.syncTarget,
				"hydration script": result.hydrationScript,
			} {
				if !strings.Contains(value, boundWorkspace) {
					t.Errorf("%s does not retain bound workspace %q:\n%s", name, boundWorkspace, value)
				}
			}
		})
	}
}

func TestRunCommandFullResyncRejectsUnsupportedWorkflowBeforeRemoteMutation(t *testing.T) {
	tests := []struct{ name, job string }{
		{name: "expression", job: "    steps:\n      - run: echo \"${{ matrix.node }}\"\n"},
		{name: "container", job: "    container: node:22\n    steps:\n      - run: echo unsupported\n"},
		{name: "services", job: "    services:\n      cache:\n        image: redis:7\n    steps:\n      - run: echo unsupported\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{workflow: "jobs:\n  hydrate:\n" + tt.job})
			var exitErr ExitError
			if !AsExitError(result.err, &exitErr) || exitErr.Code != 2 {
				t.Errorf("error=%v, want exit 2\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
			}
			if result.resetCommand != "" || result.syncTarget != "" || result.hydrationScript != "" {
				t.Error("unsupported workflow reached workspace mutation")
			}
			assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "owner-release"})
		})
	}
}

func TestRunCommandFullResyncUsesPreparedWorkflowSnapshot(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{mutateWorkflow: true})
	if result.err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
	}
	if !strings.Contains(result.hydrationScript, "prepared-snapshot") || strings.Contains(result.hydrationScript, "matrix.node") {
		t.Fatalf("hydration did not use prepared workflow snapshot:\n%s", result.hydrationScript)
	}
}

func TestRunCommandFullResyncRejectsNonCanonicalAdoptedActionsWorkspace(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{adoptedWorkspace: "/work/actions/crabbox"})
	var exitErr ExitError
	if !AsExitError(result.err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
	}
	if !strings.Contains(exitErr.Message, "local hydration uses") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "owner-release"})
}

func TestRunCommandFullResyncNoHydrateFailsBeforeResetOrCommand(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{noHydrate: true})
	var exitErr ExitError
	if !AsExitError(result.err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
	}
	if !strings.Contains(exitErr.Message, "cannot rehydrate") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "owner-release"})
}

func TestRunCommandFullResyncInvalidationFailureStopsBeforeResetOrCommand(t *testing.T) {
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{failInvalidation: true})
	var exitErr ExitError
	if !AsExitError(result.err, &exitErr) || exitErr.Code != 7 {
		t.Fatalf("error=%v, want exit 7\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
	}
	if !strings.Contains(exitErr.Message, "invalidate GitHub Actions hydration marker") {
		t.Fatalf("message=%q", exitErr.Message)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "invalidate", "owner-release"})
}

func TestRunCommandFullResyncSyncOnlyInvalidatesWithoutRehydrate(t *testing.T) {
	const adoptedWorkspace = "/work/actions/crabbox"
	result := runFullResyncActionsTest(t, fullResyncActionsTestOptions{syncOnly: true, adoptedWorkspace: adoptedWorkspace})
	if result.err != nil {
		t.Fatalf("run error=%v\nstdout=%s\nstderr=%s", result.err, result.stdout, result.stderr)
	}
	assertRunEvents(t, result.events, []string{"owner-acquire", "verify-workspace", "invalidate", "reset", "sync", "owner-release"})
	if !strings.Contains(result.resetCommand, adoptedWorkspace) || !strings.Contains(result.syncTarget, adoptedWorkspace) {
		t.Fatalf("sync-only did not preserve adopted workspace reset/sync:\nreset=%s\nsync=%s", result.resetCommand, result.syncTarget)
	}
	if result.hydrationScript != "" {
		t.Fatalf("sync-only unexpectedly installed hydration script:\n%s", result.hydrationScript)
	}
}

func TestAllowRemoteSyncMassDeletionsForIncludeWhitelist(t *testing.T) {
	cfg := baseConfig()
	t.Setenv("CRABBOX_ALLOW_MASS_DELETIONS", "")
	if allowRemoteSyncMassDeletions(cfg, false) {
		t.Fatal("ordinary sync should keep mass deletion guard enabled")
	}
	if !allowRemoteSyncMassDeletions(cfg, true) {
		t.Fatal("hydrated actions workspace should allow mass deletions")
	}
	cfg.Sync.Includes = []string{"src"}
	if !allowRemoteSyncMassDeletions(cfg, false) {
		t.Fatal("sync.include should allow intentional whitelist pruning")
	}
	cfg.Sync.Includes = nil
	t.Setenv("CRABBOX_ALLOW_MASS_DELETIONS", "1")
	if !allowRemoteSyncMassDeletions(cfg, false) {
		t.Fatal("env override should allow mass deletions")
	}
}

func TestRunCommandRejectsApplyLocalPatchWithoutFreshPR(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{"--apply-local-patch", "--", "true"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--apply-local-patch requires --fresh-pr") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandRejectsFullResyncWithNoSync(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{"--full-resync", "--no-sync", "--", "true"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
		t.Fatalf("error=%v, want exit 2", err)
	}
	if !strings.Contains(exitErr.Message, "--full-resync cannot be combined with --no-sync") {
		t.Fatalf("message=%q", exitErr.Message)
	}
}

func TestRunCommandPreflightsLocalOutputOptions(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "malformed download", args: []string{"--download", "out.bin", "--", "true"}, want: "--download expects remote=local"},
		{name: "missing capture directory", args: []string{"--capture-stdout", filepath.Join(t.TempDir(), "missing", "stdout.bin"), "--", "true"}, want: "capture stdout:"},
		{name: "missing stderr capture directory", args: []string{"--capture-stderr", filepath.Join(t.TempDir(), "missing", "stderr.bin"), "--", "true"}, want: "capture stderr:"},
		{name: "missing lease output directory", args: []string{"--lease-output", filepath.Join(t.TempDir(), "missing", "session.json"), "--", "true"}, want: "lease output:"},
		{name: "same lease output and proof path", args: []string{"--lease-output", "session.json", "--emit-proof", "session.json", "--", "true"}, want: "lease output and emit proof paths must be different"},
		{name: "same capture path", args: []string{"--capture-stdout", "run.log", "--capture-stderr", "run.log", "--", "true"}, want: "paths must be different"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), tt.args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 {
				t.Fatalf("error=%v, want exit 2", err)
			}
			if !strings.Contains(exitErr.Message, tt.want) {
				t.Fatalf("message=%q want %q", exitErr.Message, tt.want)
			}
		})
	}
}

func TestFailureStreamCapturesCloseOnCleanup(t *testing.T) {
	root := t.TempDir()
	captures, err := openFailureStreamCaptures(filepath.Join(root, "stdout"), filepath.Join(root, "stderr"), false)
	if err != nil {
		t.Fatal(err)
	}
	var files []*os.File
	for _, capture := range []*failureStreamCapture{captures.stdout, captures.stderr} {
		writer, _, err := capture.writer(io.Discard, &phaseMarkerWriter{}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte("retained")); err != nil {
			t.Fatal(err)
		}
		files = append(files, capture.capture.WriteCloser.(*os.File))
	}
	captures.cleanup()
	for i, file := range files {
		if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("capture %d remains open: %v", i, err)
		}
	}
	for _, capture := range []*failureStreamCapture{captures.stdout, captures.stderr} {
		data, err := os.ReadFile(capture.explicitPath)
		if err != nil || string(data) != "retained" {
			t.Fatalf("capture lost: %q %v", data, err)
		}
	}
}

func TestFailureStreamCaptureRetainsMetadataAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout.bin")
	capture := &failureStreamCapture{label: "stdout", explicitPath: path}
	writer, explicit, err := capture.writer(io.Discard, &phaseMarkerWriter{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !explicit {
		t.Fatal("explicit capture was not selected")
	}
	if _, ok := capture.metadata(); ok {
		t.Fatal("capture metadata became available before close")
	}
	payload := []byte{0, 1, 2, 3, 4}
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := capture.closeAfterStream(nil, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	metadata, ok := capture.metadata()
	if !ok {
		t.Fatal("capture metadata missing after close")
	}
	if metadata.Label != "stdout" || metadata.Path != path || metadata.Bytes != int64(len(payload)) {
		t.Fatalf("metadata=%+v", metadata)
	}
}

func TestRunCommandProofReportsExplicitStreamCaptures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh fixture")
	}
	tests := []struct {
		name          string
		mode          string
		captureStdout bool
		captureStderr bool
		stdoutData    []byte
		stderrData    []byte
		proofContains []string
		proofExcludes []string
	}{
		{
			name:          "text stdout capture",
			mode:          "text-stdout",
			captureStdout: true,
			stdoutData:    []byte("captured text stdout\n"),
			proofExcludes: []string{"captured text stdout", "(no console output captured)"},
		},
		{
			name:          "binary control stdout capture",
			mode:          "binary-stdout",
			captureStdout: true,
			stdoutData:    []byte{0, 1, 0x1b, '[', '3', '1', 'm', 'S', 'E', 'C', 'R', 'E', 'T', 0xff},
			proofExcludes: []string{"SECRET", "\x00", "\x01", "\x1b", "(no console output captured)"},
		},
		{
			name:          "both streams captured",
			mode:          "both",
			captureStdout: true,
			captureStderr: true,
			stdoutData:    []byte("stdout-only\n"),
			stderrData:    []byte("stderr-only\n"),
			proofExcludes: []string{"stdout-only", "stderr-only", "(no console output captured)"},
		},
		{
			name:          "live stderr and captured stdout",
			mode:          "live-stderr",
			captureStdout: true,
			stdoutData:    []byte("hidden stdout\n"),
			stderrData:    []byte("visible live stderr\n"),
			proofContains: []string{"visible live stderr"},
			proofExcludes: []string{"hidden stdout", "(no console output captured)"},
		},
		{
			name:          "no output and no captures",
			mode:          "none",
			proofContains: []string{"(no console output captured)"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			sshPath := filepath.Join(dir, "ssh")
			sshScript := `#!/bin/sh
remote=""
for arg do remote="$arg"; done
case "$remote" in
  *"proof-capture-fixture"*)
    case "$CRABBOX_TEST_CAPTURE_MODE" in
      text-stdout) printf 'captured text stdout\n' ;;
      binary-stdout) printf '\000\001\033[31mSECRET\377' ;;
      both) printf 'stdout-only\n'; printf 'stderr-only\n' >&2 ;;
      live-stderr) printf 'hidden stdout\n'; printf 'visible live stderr\n' >&2 ;;
    esac
    ;;
esac
exit 0
`
			installWorkspaceOwnerAwareSSH(t, sshPath, sshScript)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
			t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
			t.Setenv("CRABBOX_TEST_CAPTURE_MODE", tt.mode)

			proofPath := filepath.Join(dir, "proof.md")
			args := []string{
				"--provider", "run-env-profile-test",
				"--no-sync",
				"--no-hydrate",
				"--keep",
				"--emit-proof", proofPath,
			}
			var stdoutPath, stderrPath string
			if tt.captureStdout {
				stdoutPath = filepath.Join(dir, "stdout`\n# proof-injection.bin")
				args = append(args, "--capture-stdout", stdoutPath)
			}
			if tt.captureStderr {
				stderrPath = filepath.Join(dir, "stderr.bin")
				args = append(args, "--capture-stderr", stderrPath)
			}
			args = append(args, "--", "proof-capture-fixture")
			var stdout, stderr bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), args); err != nil {
				t.Fatalf("run error=%v\nstdout=%q\nstderr=%s", err, stdout.Bytes(), stderr.String())
			}
			proofData, err := os.ReadFile(proofPath)
			if err != nil {
				t.Fatal(err)
			}
			proof := string(proofData)
			if tt.captureStdout {
				got, err := os.ReadFile(stdoutPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, tt.stdoutData) {
					t.Fatalf("stdout capture=%q want=%q", got, tt.stdoutData)
				}
				metadata := fmt.Sprintf("captured stream=stdout path=%s bytes=%d", quoteProofCapturePath(stdoutPath), len(tt.stdoutData))
				if !strings.Contains(proof, metadata) {
					t.Fatalf("proof missing stdout metadata %q:\n%s", metadata, proof)
				}
			}
			if tt.captureStderr {
				got, err := os.ReadFile(stderrPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, tt.stderrData) {
					t.Fatalf("stderr capture=%q want=%q", got, tt.stderrData)
				}
				metadata := fmt.Sprintf("captured stream=stderr path=%s bytes=%d", quoteProofCapturePath(stderrPath), len(tt.stderrData))
				if !strings.Contains(proof, metadata) {
					t.Fatalf("proof missing stderr metadata %q:\n%s", metadata, proof)
				}
			}
			if tt.captureStdout && tt.captureStderr {
				if strings.Index(proof, "captured stream=stdout") > strings.Index(proof, "captured stream=stderr") {
					t.Fatalf("capture metadata order is not stdout then stderr:\n%s", proof)
				}
			}
			for _, want := range tt.proofContains {
				if !strings.Contains(proof, want) {
					t.Fatalf("proof missing %q:\n%s", want, proof)
				}
			}
			for _, forbidden := range tt.proofExcludes {
				if strings.Contains(proof, forbidden) {
					t.Fatalf("proof contains forbidden %q:\n%s", forbidden, proof)
				}
			}
		})
	}
}

func TestWriteRunLeaseOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	session := &RunSessionHandle{
		Provider:       "blacksmith-testbox",
		LeaseID:        "tbx_abc123",
		Slug:           "blue-lobster",
		Kept:           true,
		CleanupCommand: "crabbox stop --provider blacksmith-testbox tbx_abc123",
	}
	if err := writeRunLeaseOutput(path, session); err != nil {
		t.Fatal(err)
	}
	var got RunSessionHandle
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Provider != session.Provider || got.LeaseID != session.LeaseID || !got.Kept || got.CleanupCommand != session.CleanupCommand {
		t.Fatalf("session=%#v", got)
	}
	if err := writeRunLeaseOutput(filepath.Join(t.TempDir(), "unsupported.json"), nil); err == nil || !strings.Contains(err.Error(), "provider did not return a session handle") {
		t.Fatalf("unsupported err=%v", err)
	}
}

func TestEnvForwardingSummaryRedactsSecretValues(t *testing.T) {
	t.Setenv("CRABBOX_ENV_ALLOW", "OPENAI_API_KEY,CI")
	var buf bytes.Buffer
	printEnvForwardingSummary(&buf, "aws", "forwarded", []string{"OPENAI_API_KEY", "CI"}, map[string]string{
		"OPENAI_API_KEY": "sk-live-secret",
		"CI":             "1",
	})
	got := buf.String()
	if strings.Contains(got, "sk-live-secret") {
		t.Fatalf("summary leaked value: %s", got)
	}
	for _, want := range []string{
		"provider=aws",
		"behavior=forwarded",
		"OPENAI_API_KEY=set len=14 secret=true",
		"CI=set",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q in %q", want, got)
		}
	}
}

func TestPhaseMarkerParsingAndTimingJSON(t *testing.T) {
	if name, ok := phaseNameFromLine("CRABBOX_PHASE: install deps"); !ok || name != "install-deps" {
		t.Fatalf("phase=%q ok=%t", name, ok)
	}
	if _, ok := phaseNameFromLine("not a marker"); ok {
		t.Fatal("unexpected phase marker")
	}

	var buf bytes.Buffer
	err := writeTimingJSON(&buf, timingReportFromRun("aws", "cbx_123", "blue-crab", runTimings{
		command: 1500 * time.Millisecond,
		commandPhases: []timingPhase{
			{Name: "install", Ms: 500},
			{Name: "build", Ms: 1000},
		},
	}, 2*time.Second, 1))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		CommandPhases []struct {
			Name string `json:"name"`
			Ms   int64  `json:"ms"`
		} `json:"commandPhases"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.CommandPhases) != 2 || got.CommandPhases[0].Name != "install" || got.CommandPhases[1].Ms != 1000 {
		t.Fatalf("unexpected command phases: %#v", got.CommandPhases)
	}
}

func TestPhaseMarkerWritersKeepStreamBuffersSeparate(t *testing.T) {
	tracker := NewCommandPhaseTracker(time.Now())
	stdoutWriter := &phaseMarkerWriter{tracker: tracker}
	stderrWriter := &phaseMarkerWriter{tracker: tracker}

	if _, err := stdoutWriter.Write([]byte("CRABBOX_PHASE:build")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderrWriter.Write([]byte("CRABBOX_PHASE:test\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := stdoutWriter.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}

	phases := tracker.Finish(time.Now())
	names := make(map[string]bool)
	for _, phase := range phases {
		names[phase.Name] = true
	}
	if !names["build"] || !names["test"] {
		t.Fatalf("phases=%#v want independent stdout/stderr markers", phases)
	}
}

func TestPhaseMarkerWriterParsesCompleteLinesBeforePendingTruncation(t *testing.T) {
	tracker := NewCommandPhaseTracker(time.Now())
	writer := &phaseMarkerWriter{tracker: tracker}

	if _, err := writer.Write([]byte("CRABBOX_PHASE:build\n" + strings.Repeat("x", phaseMarkerPendingBytes*2))); err != nil {
		t.Fatal(err)
	}
	if len(writer.pending) > phaseMarkerPendingBytes {
		t.Fatalf("pending=%d want <=%d", len(writer.pending), phaseMarkerPendingBytes)
	}

	phases := tracker.Finish(time.Now())
	names := make(map[string]bool)
	for _, phase := range phases {
		names[phase.Name] = true
	}
	if !names["build"] {
		t.Fatalf("phases=%#v want build marker from large chunk", phases)
	}
}

func TestRemotePreflightRawWorkspaceHydrateWarning(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	lines := remotePreflightWorkspaceLines(cfg, SSHTarget{TargetOS: targetLinux}, "cbx_123", "/work/crabbox/cbx_123/repo", false, "", true)
	got := strings.Join(lines, "\n")
	for _, want := range []string{
		"workspace=raw",
		"workdir=/work/crabbox/cbx_123/repo",
		"hydrate_supported=true",
		"hydrate_suggestion=crabbox actions hydrate --id cbx_123 --provider aws --target linux --workflow .github/workflows/hydrate.yml",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("preflight text missing %q in %q", want, got)
		}
	}
}

func TestRemotePreflightNativeWindowsHydrateSuggestionUsesGitHubRunner(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.TargetOS = targetWindows
	cfg.WindowsMode = windowsModeNormal
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	lines := remotePreflightWorkspaceLines(cfg, SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, "cbx_123", `C:\crabbox\cbx_123\repo`, false, "", true)
	got := strings.Join(lines, "\n")
	for _, want := range []string{
		"hydrate_supported=true",
		"--target windows",
		"--windows-mode normal",
		"--github-runner",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("preflight text missing %q in %q", want, got)
		}
	}
}

func TestRemotePreflightRawWorkspaceSkipsHydrateSuggestionWithoutWorkflow(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	lines := remotePreflightWorkspaceLines(cfg, SSHTarget{TargetOS: targetLinux}, "cbx_123", "/work/crabbox/cbx_123/repo", false, "", true)
	got := strings.Join(lines, "\n")
	if strings.Contains(got, "hydrate_suggestion=") {
		t.Fatalf("unexpected hydrate suggestion without workflow: %q", got)
	}
	if !strings.Contains(got, "workspace=raw") {
		t.Fatalf("preflight text missing workspace: %q", got)
	}
}

func TestRemoteCapabilityPreflightCommandUsesCommandEnvironment(t *testing.T) {
	got := remoteCapabilityPreflightCommand("/home/runner/work/repo/repo", map[string]string{"CI": "1"}, []string{"/home/runner/.crabbox/actions/cbx-123.env.sh"}, []string{"node", "bun"})
	for _, want := range []string{
		"cd '/home/runner/work/repo/repo'",
		". '/home/runner/.crabbox/actions/cbx-123.env.sh'",
		"CI='1'",
		"pwd -P",
		`exe="$1"; shift`,
		"preflight_cmd '\\''node'\\'' '\\''node'\\'' node --version",
		"preflight_cmd '\\''bun'\\'' '\\''bun'\\'' bun --version",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("preflight command missing %q in %q", want, got)
		}
	}
}

func TestWindowsRemoteCapabilityPreflightCommandUsesCommandEnvironment(t *testing.T) {
	got := windowsRemoteCapabilityPreflightCommand(`C:\crabbox\repo`, map[string]string{"CI": "1"}, []string{`.crabbox\env\run.env`}, []string{"powershell", "node", "bun", "pwsh"})
	decoded := decodePowerShellCommand(t, got)
	for _, want := range []string{
		`Set-Location -LiteralPath 'C:\crabbox\repo'`,
		`Import-CrabboxEnvFile '.crabbox\env\run.env'`,
		`$env:CI = '1'`,
		`Test-Value "user" { whoami }`,
		`Test-Value "cwd" { (Get-Location).Path }`,
		`Test-Value "powershell"`,
		`Test-Tool 'node' 'node' @('--version')`,
		`Test-Tool 'bun' 'bun' @('--version')`,
		`Test-Tool 'pwsh' 'pwsh' @('--version')`,
	} {
		if !strings.Contains(decoded, want) {
			t.Fatalf("windows preflight command missing %q in %q", want, decoded)
		}
	}
}

func TestPackageManagerPreflightWindowsEnvironment(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows process environment restoration")
	}
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure_%t", fail), func(t *testing.T) {
			env := map[string]string{"COREPACK_ENABLE_NETWORK": "1", "COREPACK_DEFAULT_TO_LATEST": "1", "COREPACK_ENABLE_AUTO_PIN": "1", "COREPACK_ENABLE_PROJECT_SPEC": "1", "PNPM_CONFIG_PM_ON_FAIL": "error"}
			body := `Write-Output (($args -join ',') + '|' + $env:COREPACK_ENABLE_NETWORK + '|' + $env:COREPACK_DEFAULT_TO_LATEST + '|' + $env:COREPACK_ENABLE_AUTO_PIN + '|' + $env:COREPACK_ENABLE_DOWNLOAD_PROMPT + '|' + $env:COREPACK_ENABLE_PROJECT_SPEC + '|' + $env:PNPM_CONFIG_PM_ON_FAIL)`
			if fail {
				body = `throw 'ordinary probe error'`
			}
			script := "function npm { " + body + " }\nfunction pnpm { " + body + " }\nfunction yarn { " + body + " }\n"
			script += windowsRemoteCapabilityPreflightScript(t.TempDir(), env, nil, []string{"npm", "pnpm", "yarn"})
			script += `Write-Output ('after=' + $env:COREPACK_ENABLE_NETWORK + '|' + $env:COREPACK_DEFAULT_TO_LATEST + '|' + $env:COREPACK_ENABLE_AUTO_PIN + '|' + [string](Test-Path Env:COREPACK_ENABLE_DOWNLOAD_PROMPT) + '|' + $env:COREPACK_ENABLE_PROJECT_SPEC + '|' + $env:PNPM_CONFIG_PM_ON_FAIL)`
			path := filepath.Join(t.TempDir(), "probe.ps1")
			if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
			for _, value := range os.Environ() {
				if !strings.HasPrefix(strings.ToUpper(value), "COREPACK_") {
					cmd.Env = append(cmd.Env, value)
				}
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("Windows probe: %v\n%s", err, out)
			}
			for _, tool := range []string{"npm", "pnpm", "yarn"} {
				want := "--version|0|0|0|0|1|error"
				if tool == "pnpm" {
					want = "--version|0|0|0|0|1|ignore"
				}
				if fail {
					want = "error:ordinary probe error"
				}
				if !strings.Contains(string(out), tool+"="+want) {
					t.Fatalf("%s probe output: %s", tool, out)
				}
			}
			if !strings.Contains(string(out), "after=1|1|1|False|1|error") {
				t.Fatalf("Windows environment not restored: %s", out)
			}
		})
	}
}

func TestPackageManagerPreflightEnvironment(t *testing.T) {
	for _, tool := range []string{"npm", "pnpm", "yarn"} {
		t.Run(tool, func(t *testing.T) {
			windows := windowsPreflightProbe(tool)
			for _, setting := range preflightProbeEnvironment(tool) {
				if !strings.Contains(windows, psQuote(setting.name)+"="+psQuote(setting.value)) {
					t.Fatalf("Windows probe missing %s: %s", setting.name, windows)
				}
			}
			if !strings.Contains(windows, "@('--version')") {
				t.Fatalf("literal arguments changed: %s", windows)
			}
		})
	}
	if len(preflightProbeEnvironment("python")) != 0 || len(preflightProbeEnvironment("python3")) != 0 || len(preflightProbeEnvironment("corepack")) != 0 {
		t.Fatal("unrelated version probes must keep their environment")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX execution; Windows renderer assertions above remain active")
	}
	for _, exitCode := range []int{0, 12} {
		t.Run(fmt.Sprintf("posix_exit_%d", exitCode), func(t *testing.T) {
			bin := t.TempDir()
			for name, path := range map[string]string{"id": "/usr/bin/id", "sed": "/usr/bin/sed", "whoami": "/usr/bin/whoami", "head": "/usr/bin/head", "cat": "/bin/cat"} {
				if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{
				"bash":    "#!/bin/sh\nif [ \"$1\" = \"-lc\" ]; then shift; exec /bin/bash --noprofile --norc -c \"$@\"; fi\nexec /bin/bash \"$@\"\n",
				"python3": "#!/bin/sh\nprintf '%s|%s|%s|%s|%s|%s|%s\\n' \"$COREPACK_ENABLE_NETWORK\" \"$COREPACK_DEFAULT_TO_LATEST\" \"$COREPACK_ENABLE_AUTO_PIN\" \"${COREPACK_ENABLE_DOWNLOAD_PROMPT-unset}\" \"$COREPACK_ENABLE_PROJECT_SPEC\" \"$PNPM_CONFIG_PM_ON_FAIL\" \"$pnpm_config_pm_on_fail\"\n",
			}
			for _, tool := range []string{"npm", "pnpm", "yarn"} {
				files[tool] = "#!/bin/sh\nprintf '%s|%s|%s|%s|%s|%s|%s|%s\\n' \"$*\" \"$COREPACK_ENABLE_NETWORK\" \"$COREPACK_DEFAULT_TO_LATEST\" \"$COREPACK_ENABLE_AUTO_PIN\" \"$COREPACK_ENABLE_DOWNLOAD_PROMPT\" \"$COREPACK_ENABLE_PROJECT_SPEC\" \"$PNPM_CONFIG_PM_ON_FAIL\" \"$pnpm_config_pm_on_fail\"\n" + fmt.Sprintf("exit %d\n", exitCode)
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			repo := t.TempDir()
			profile := filepath.Join(repo, "profile.env")
			if err := os.WriteFile(profile, []byte("export COREPACK_ENABLE_AUTO_PIN=1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"PATH": bin, "COREPACK_ENABLE_NETWORK": "1", "COREPACK_DEFAULT_TO_LATEST": "1", "COREPACK_ENABLE_PROJECT_SPEC": "1", "PNPM_CONFIG_PM_ON_FAIL": "error", "pnpm_config_pm_on_fail": "download"}
			command := remoteCapabilityPreflightCommand(repo, env, []string{profile}, []string{"npm", "pnpm", "yarn", "python3"})
			command += "; " + remoteShellCommandWithEnvFiles(repo, env, []string{profile}, "python3")
			cmd := exec.Command("/bin/sh", "-c", command)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("probe/workload: %v\n%s", err, out)
			}
			for _, tool := range []string{"npm", "pnpm", "yarn"} {
				want := "error"
				if tool == "pnpm" {
					want = "ignore"
				}
				if !strings.Contains(string(out), tool+"=--version|0|0|0|0|1|"+want+"|download\n") {
					t.Fatalf("probe policy missing for %s: %s", tool, out)
				}
			}
			if !strings.Contains(string(out), "python3=1|1|1|unset|1|error|download\n") || !strings.HasSuffix(string(out), "1|1|1|unset|1|error|download\n") {
				t.Fatalf("later probe/workload environment changed: %s", out)
			}
		})
	}
}

func TestWindowsRemoteCapabilityPreflightUploadsScriptBeforeRunning(t *testing.T) {
	dir := t.TempDir()
	logPath := installRecordingSSH(t, dir)
	cfg := defaultConfig()
	cfg.Run.PreflightTools = []string{"node"}
	target := SSHTarget{
		User:        "crabbox",
		Host:        "127.0.0.1",
		Port:        "22",
		TargetOS:    targetWindows,
		WindowsMode: windowsModeNormal,
	}
	env := map[string]string{"CRABBOX_LONG_ENV": strings.Repeat("x", 40000)}

	var out bytes.Buffer
	printRemoteCapabilityPreflight(context.Background(), &out, cfg, Server{}, target, "cbx_123", `C:\crabbox\repo`, []string{`.crabbox\env\run.env`}, true, "", true, env)

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	commands := recordedSSHCommands(string(data))
	if len(commands) != 3 {
		t.Fatalf("ssh commands=%d want 3:\n%s", len(commands), data)
	}
	upload := decodePowerShellCommand(t, commands[0])
	for _, want := range []string{
		`Set-Location -LiteralPath 'C:\crabbox\repo'`,
		`$stdin.CopyTo($memory)`,
		`.crabbox/preflight/`,
	} {
		if !strings.Contains(upload, want) {
			t.Fatalf("upload command missing %q in %q", want, upload)
		}
	}
	run := decodePowerShellCommand(t, commands[1])
	for _, want := range []string{
		`Set-Location -LiteralPath 'C:\crabbox\repo'`,
		`$__crabboxPreflight = '.crabbox/preflight/`,
		`-File $__crabboxPreflight`,
	} {
		if !strings.Contains(run, want) {
			t.Fatalf("run command missing %q in %q", want, run)
		}
	}
	cleanup := decodePowerShellCommand(t, commands[2])
	for _, want := range []string{
		`Set-Location -LiteralPath 'C:\crabbox\repo'`,
		`$__crabboxPreflight = '.crabbox/preflight/`,
		`if (Test-Path -LiteralPath $__crabboxPreflight)`,
		`Remove-Item -LiteralPath $__crabboxPreflight -Force -ErrorAction Stop`,
	} {
		if !strings.Contains(cleanup, want) {
			t.Fatalf("cleanup command missing %q in %q", want, cleanup)
		}
	}
	if strings.Contains(run, env["CRABBOX_LONG_ENV"]) || strings.Contains(upload, env["CRABBOX_LONG_ENV"]) || strings.Contains(cleanup, env["CRABBOX_LONG_ENV"]) {
		t.Fatalf("large preflight script leaked into encoded commands")
	}
}

func recordedSSHCommands(log string) []string {
	parts := strings.Split(log, "---\n")
	commands := make([]string, 0, len(parts))
	for _, part := range parts {
		command := strings.TrimSpace(part)
		if command != "" {
			commands = append(commands, command)
		}
	}
	return commands
}

func TestPreflightToolsForTargetFiltersByOS(t *testing.T) {
	got := preflightToolsForTarget(SSHTarget{TargetOS: targetMacOS}, []string{"node", "apt", "powershell", "bash", "bun"})
	if strings.Join(got, ",") != "node,bash,bun" {
		t.Fatalf("mac tools=%v", got)
	}
	got = preflightToolsForTarget(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, []string{"node", "apt", "powershell", "bash", "bun"})
	if strings.Join(got, ",") != "node,powershell,bun" {
		t.Fatalf("windows tools=%v", got)
	}
	got = preflightToolsForTarget(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}, []string{"node", "apt", "powershell", "bash", "bun"})
	if strings.Join(got, ",") != "node,apt,bash,bun" {
		t.Fatalf("wsl2 tools=%v", got)
	}
	got = preflightToolsForTarget(SSHTarget{TargetOS: targetLinux}, []string{"none"})
	if len(got) != 0 {
		t.Fatalf("none tools=%v", got)
	}
	got = preflightToolsForTarget(SSHTarget{TargetOS: targetMacOS}, []string{"apt", "powershell"})
	if len(got) != 0 {
		t.Fatalf("unsupported mac tools=%v", got)
	}
}

func TestPreflightToolsCSVOverridePreservesEmptySemantics(t *testing.T) {
	for _, value := range []string{" ", ", ,", "go,GO", "none"} {
		t.Run(value, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("CRABBOX_PREFLIGHT_TOOLS", value)
			cfg := baseConfig()
			if err := applyEnv(&cfg); err != nil {
				t.Fatal(err)
			}
			want := []string{"go"}
			if value == "none" {
				want = nil
			} else if strings.Trim(value, " ,") == "" {
				want = preflightToolsForTarget(SSHTarget{TargetOS: targetLinux}, nil)
			}
			for _, tools := range [][]string{cfg.Run.PreflightTools, parsePreflightToolsOverride(value)} {
				if got := preflightToolsForTarget(SSHTarget{TargetOS: targetLinux}, tools); !reflect.DeepEqual(got, want) {
					t.Fatalf("CSV override=%q probes=%v, want %v", value, got, want)
				}
			}
		})
	}
}

func TestWindowsWSL2RemoteCapabilityPreflightUsesBoundedWrapper(t *testing.T) {
	dir := t.TempDir()
	logPath := installRecordingSSH(t, dir)
	stdinLog := filepath.Join(dir, "ssh.stdin")
	t.Setenv("CRABBOX_FAKE_SSH_STDIN_LOG", stdinLog)
	nonce := strings.Repeat("a", 32)
	var staged []byte
	var launcher string
	captureWSLStage(t, nonce, func(spool *wslStageSpool, target *SSHTarget, _ wslStageTiming, data []byte) {
		staged = data
		target.NoControlMaster = true
		launcher = wslStageLauncherCommand(nonce, spool.size, spool.digest(), wslStageCMD)
	})
	cfg := defaultConfig()
	cfg.Run.PreflightTools = []string{"node"}
	target := SSHTarget{
		User:        "crabbox",
		Host:        "127.0.0.1",
		Port:        "22",
		TargetOS:    targetWindows,
		WindowsMode: windowsModeWSL2,
	}

	var out bytes.Buffer
	printRemoteCapabilityPreflight(context.Background(), &out, cfg, Server{}, target, "cbx_123", `/work/repo`, nil, false, "", true, nil)

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	commands := recordedSSHCommands(string(data))
	if len(commands) != 1 {
		t.Fatalf("ssh commands=%d want 1:\n%s", len(commands), data)
	}
	if probes, err := os.ReadFile(logPath + ".prerequisites"); err != nil || string(probes) != "probe\n" {
		t.Fatalf("Bash prerequisite calls=%q err=%v, want one", probes, err)
	}
	if commands[0] != launcher || len(commands[0]) >= wslStageLauncherCommandLimit {
		t.Fatalf("WSL2 preflight launcher=%q", commands[0])
	}
	payloadBytes, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatal(err)
	}
	if len(payloadBytes) != 0 {
		t.Fatalf("WSL2 preflight execute stdin bytes=%d want zero", len(payloadBytes))
	}
	_, _, suffix, _ := decodeWSLStage(t, staged)
	if binary.LittleEndian.Uint64(staged[32:]) != uint64((15 * time.Second).Milliseconds()) {
		t.Fatal("preflight lost its execution limit")
	}
	if strings.Contains(decodePowerShellCommand(t, commands[0]), "preflight_cmd") {
		t.Fatal("preflight leaked into argv")
	}
	if !strings.Contains(suffix, `preflight_cmd '\''node'\'' '\''node'\'' node --version`) {
		t.Fatalf("WSL2 preflight payload missing node probe in %q", suffix)
	}
}

func TestRemotePreflightNonePrintsWorkspaceOnly(t *testing.T) {
	cfg := defaultConfig()
	cfg.Run.PreflightTools = []string{"none"}
	var out bytes.Buffer
	printRemoteCapabilityPreflight(context.Background(), &out, cfg, Server{}, SSHTarget{TargetOS: targetLinux}, "cbx_123", "/work/repo", nil, false, "", false, nil)
	got := out.String()
	if !strings.Contains(got, "remote preflight workspace=raw workdir=/work/repo hydrate_supported=false") {
		t.Fatalf("missing workspace summary: %q", got)
	}
	if strings.Contains(got, "remote preflight failed") || strings.Contains(got, "remote preflight user=") || strings.Contains(got, "remote preflight cwd=") {
		t.Fatalf("none should skip remote probes, got %q", got)
	}
}

func TestRemotePreflightPrintsEffectiveArchitectureEvidence(t *testing.T) {
	cfg := defaultConfig()
	cfg.Run.PreflightTools = []string{"none"}
	cfg.architectureExplicit = true
	server := Server{Labels: map[string]string{"architecture": ArchitectureARM64}}
	var out bytes.Buffer
	printRemoteCapabilityPreflight(context.Background(), &out, cfg, server, SSHTarget{TargetOS: targetLinux}, "cbx_123", "/work/repo", nil, false, "", false, nil)
	if !strings.Contains(out.String(), "remote preflight architecture=arm64\n") {
		t.Fatalf("missing architecture evidence: %q", out.String())
	}
}

func TestRemotePreflightOmitsUnassertedArchitectureLabel(t *testing.T) {
	cfg := defaultConfig()
	cfg.Run.PreflightTools = []string{"none"}
	server := Server{Labels: map[string]string{"architecture": ArchitectureARM64}}
	var out bytes.Buffer
	printRemoteCapabilityPreflight(context.Background(), &out, cfg, server, SSHTarget{TargetOS: targetLinux}, "cbx_123", "/work/repo", nil, false, "", false, nil)
	if strings.Contains(out.String(), "remote preflight architecture=") {
		t.Fatalf("omitted architecture printed stale evidence: %q", out.String())
	}
}

func TestValidatePreflightToolsRejectsUnknown(t *testing.T) {
	if err := validatePreflightTools([]string{"node", "bogus"}); ExitCodeForError(err, 1) != 2 || !strings.Contains(err.Error(), "crabbox preflight-tools") {
		t.Fatalf("expected unknown preflight tool error with discovery hint: %v", err)
	}
	if err := validatePreflightTools([]string{"default", "bun", "bash"}); err != nil {
		t.Fatalf("default tools should validate: %v", err)
	}
}

func TestPythonPreflightToolValidationAndTargetFiltering(t *testing.T) {
	if err := validatePreflightTools([]string{"python", "python3"}); err != nil {
		t.Fatalf("python tools should validate: %v", err)
	}
	err := validatePreflightTools([]string{"python", "bogus", "python3"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, `unknown preflight tool "bogus"`) {
		t.Fatalf("error=%v, want exit 2 for bogus tool", err)
	}

	targets := []struct {
		name   string
		target SSHTarget
	}{
		{name: "linux", target: SSHTarget{TargetOS: targetLinux}},
		{name: "macos", target: SSHTarget{TargetOS: targetMacOS}},
		{name: "wsl2", target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}},
		{name: "windows", target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}},
	}
	for _, tt := range targets {
		t.Run(tt.name, func(t *testing.T) {
			got := preflightToolsForTarget(tt.target, []string{"python", "python3"})
			if strings.Join(got, ",") != "python,python3" {
				t.Fatalf("tools=%v", got)
			}
		})
	}

	for _, tool := range preflightToolsForTarget(SSHTarget{TargetOS: targetLinux}, nil) {
		if tool == "python" || tool == "python3" {
			t.Fatalf("%s must remain opt-in, default tools=%v", tool, defaultPreflightToolNames)
		}
	}
}

func TestPythonPreflightPOSIXProbeUsesLiteralExecutableAndMissingContract(t *testing.T) {
	script := remoteCapabilityPreflightCommand("/work/repo", nil, nil, []string{"python", "python3"})
	for _, want := range []string{
		`preflight_cmd '\''python'\'' '\''python'\'' python --version`,
		`preflight_cmd '\''python3'\'' '\''python3'\'' python3 --version`,
		`printf '\''%s=missing\n'\'' "$label"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("POSIX preflight script missing %q in %q", want, script)
		}
	}
}

func TestPythonPreflightWindowsProbeUsesLiteralExecutableAndMissingContract(t *testing.T) {
	script := windowsRemoteCapabilityPreflightScript(`C:\crabbox\repo`, nil, nil, []string{"python", "python3"})
	for _, want := range []string{
		`Test-Tool 'python' 'python' @('--version')`,
		`Test-Tool 'python3' 'python3' @('--version')`,
		`Write-Output ($Label + "=missing")`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("Windows preflight script missing %q in %q", want, script)
		}
	}
}

func TestCMakePreflightToolValidationAndTargetFiltering(t *testing.T) {
	if err := validatePreflightTools([]string{"cmake"}); err != nil {
		t.Fatalf("cmake should validate: %v", err)
	}

	targets := []struct {
		name   string
		target SSHTarget
	}{
		{name: "linux", target: SSHTarget{TargetOS: targetLinux}},
		{name: "macos", target: SSHTarget{TargetOS: targetMacOS}},
		{name: "wsl2", target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}},
		{name: "native_windows", target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}},
	}
	for _, tt := range targets {
		t.Run(tt.name, func(t *testing.T) {
			got := preflightToolsForTarget(tt.target, []string{"cmake"})
			if strings.Join(got, ",") != "cmake" {
				t.Fatalf("tools=%v", got)
			}
		})
	}

	for _, tool := range preflightToolsForTarget(SSHTarget{TargetOS: targetLinux}, nil) {
		if tool == "cmake" {
			t.Fatalf("cmake must remain opt-in, default tools=%v", defaultPreflightToolNames)
		}
	}
	tools := normalizePreflightToolNames([]string{"default,cmake,cmake"})
	if count := strings.Count(","+strings.Join(tools, ",")+",", ",cmake,"); count != 1 {
		t.Fatalf("default plus duplicate cmake tools=%v, cmake count=%d", tools, count)
	}
	if len(tools) != len(defaultPreflightToolNames)+1 {
		t.Fatalf("default plus cmake tools=%v, want %d entries", tools, len(defaultPreflightToolNames)+1)
	}
}

func TestCMakePreflightLiteralCommandGeneration(t *testing.T) {
	const posixProbe = `preflight_cmd '\''cmake'\'' '\''cmake'\'' cmake --version`
	posix := remoteCapabilityPreflightCommand("/work/repo", nil, nil, []string{"cmake"})
	if !strings.Contains(posix, posixProbe) {
		t.Fatalf("POSIX preflight script missing %q in %q", posixProbe, posix)
	}
	wsl2Tools := preflightToolsForTarget(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}, []string{"cmake"})
	wsl2 := remoteCapabilityPreflightCommand("/work/repo", nil, nil, wsl2Tools)
	if !strings.Contains(wsl2, posixProbe) {
		t.Fatalf("WSL2 preflight script missing %q in %q", posixProbe, wsl2)
	}
	windows := windowsRemoteCapabilityPreflightScript(`C:\crabbox\repo`, nil, nil, []string{"cmake"})
	if !strings.Contains(windows, `Test-Tool 'cmake' 'cmake' @('--version')`) {
		t.Fatalf("native Windows preflight script does not use literal cmake command: %q", windows)
	}
	for name, script := range map[string]string{"posix": posix, "wsl2": wsl2, "windows": windows} {
		if strings.Contains(script, "cmake3") {
			t.Fatalf("%s preflight script contains unsupported alias: %q", name, script)
		}
	}
}

func TestFunctionalPreflightProcessExit(t *testing.T) {
	value := os.Getenv("CRABBOX_TEST_PREFLIGHT_EXIT")
	if value == "" {
		return
	}
	code, err := strconv.Atoi(value)
	if err != nil || code < 1 || code > 255 {
		t.Fatal("invalid synthetic exit")
	}
	os.Exit(code)
}

func TestFunctionalPreflightCompletionLifecycle(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name, state                                                                 string
		code                                                                        int
		canceled, partial, retireFailure, joinedFailure, ownerWrapped, ownerFailure bool
	}{
		{name: "ready", state: "ready"},
		{name: "missing", state: "missing-python3", code: 20},
		{name: "venv", state: "venv-unavailable", code: 21},
		{name: "pip", state: "pip-unavailable", code: 22},
		{name: "timeout", state: "timed-out", code: 74},
		{name: "cleaned worker failure", state: "worker-failed", code: 23},
		{name: "caller cancellation", state: "canceled", code: 74, canceled: true},
		{name: "owner canceled with successful transport", state: "canceled"},
		{name: "missing completion", code: 255, partial: true},
		{name: "retirement failed", state: "ready", retireFailure: true},
		{name: "transport failure is not readiness", state: "ready", code: 255},
		{name: "capability exit with envelope cleanup failure", state: "missing-python3", code: 20, joinedFailure: true},
		{name: "ordinary workspace owner wrapper", state: "venv-unavailable", code: 21, ownerWrapped: true},
		{name: "workspace setup error is retained", state: "venv-unavailable", code: 21, ownerFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := runFunctionalPreflightControl
			t.Cleanup(func() { runFunctionalPreflightControl = old })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			var runErr error
			if tc.code != 0 {
				childCtx, childCancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer childCancel()
				child := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestFunctionalPreflightProcessExit$")
				child.Env = append(os.Environ(), "CRABBOX_TEST_PREFLIGHT_EXIT="+strconv.Itoa(tc.code))
				runErr = child.Run()
				if exitCode(runErr) != tc.code {
					t.Fatalf("synthetic process exit=%v", runErr)
				}
				if tc.joinedFailure {
					runErr = errors.Join(runErr, errors.New("synthetic envelope cleanup failure"))
				}
				if tc.ownerWrapped {
					_, _, finish := workspaceOwnerSetupStreams("synthetic-marker", io.Discard, io.Discard)
					runErr = finish(runErr)
				}
				if tc.ownerFailure {
					runErr = &workspaceOwnerSetupError{phase: "synthetic", cause: runErr}
				}
			}
			calls := []string{}
			cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), pythonVenvPreflightCleanupTime)
			defer cleanupCancel()
			sharedCleanup := cleanupCtx
			runFunctionalPreflightControl = func(cleanupCtx context.Context, _ SSHTarget, gotNonce, action string) ([]byte, error) {
				deadline, ok := cleanupCtx.Deadline()
				if cleanupCtx != sharedCleanup || gotNonce != nonce || cleanupCtx.Err() != nil || !ok || time.Until(deadline) > pythonVenvPreflightCleanupTime {
					t.Fatal("cleanup lost its independent bounded operation identity")
				}
				calls = append(calls, action)
				if action == "retire" {
					if tc.retireFailure {
						return nil, errors.New("synthetic retirement failure")
					}
					return nil, nil
				}
				if tc.partial {
					return []byte("CBX-PREFLIGHT-1\n"), nil
				}
				return []byte("CBX-PREFLIGHT-1\n" + nonce + "\n" + tc.state + "\nworker-quiesced\nscratch-removed\ncomplete\n"), nil
			}
			got, err := finishFunctionalPreflight(ctx, cleanupCtx, SSHTarget{}, nonce, runErr)
			wantAction := "observe"
			if tc.code != 0 || tc.canceled {
				wantAction = "cancel"
			}
			wantCalls := []string{wantAction, "retire"}
			if tc.partial {
				wantCalls = wantCalls[:1]
			}
			if !reflect.DeepEqual(calls, wantCalls) {
				t.Fatalf("calls=%v want=%v", calls, wantCalls)
			}
			failure := tc.canceled || tc.state == "canceled" || tc.partial || tc.retireFailure || tc.code == 255 || tc.joinedFailure || tc.ownerFailure
			if (err != nil) != failure {
				t.Fatalf("completion=%+v error=%v", got, err)
			}
			if failure {
				if got.State != "" {
					t.Fatalf("failed completion claimed capability: %+v", got)
				}
			} else if got.State != tc.state || !got.WorkerQuiesced || !got.ScratchRemoved || !got.StageRetired {
				t.Fatalf("completion=%+v", got)
			}
			if tc.canceled && !errors.Is(err, context.Canceled) {
				t.Fatal("caller cancellation lost")
			}
			if tc.state == "canceled" && !tc.canceled && errors.Is(err, context.Canceled) {
				t.Fatal("invented caller cancellation")
			}
			if (tc.code == 255 || tc.joinedFailure || tc.ownerFailure) && !errors.Is(err, runErr) {
				t.Fatal("original transport outcome lost")
			}
			wantState, wantCleanup := tc.state, "confirmed"
			if failure {
				wantState = "unavailable"
			}
			if tc.canceled {
				wantState = "canceled"
			}
			if tc.partial || tc.retireFailure {
				wantCleanup = "unconfirmed"
			}
			wantDiagnostic := "python3-venv=" + wantState + " cleanup=" + wantCleanup
			if got := functionalPreflightDiagnostic(ctx, got, err); got != wantDiagnostic {
				t.Fatalf("diagnostic=%q want=%q", got, wantDiagnostic)
			}
		})
	}
}

func TestFunctionalPreflightCompletion(t *testing.T) {
	const nonce = "0123456789abcdef0123456789abcdef"
	record := func(state string) string {
		return "CBX-PREFLIGHT-1\n" + nonce + "\n" + state + "\nworker-quiesced\nscratch-removed\ncomplete\n"
	}
	for _, state := range []string{"ready", "missing-python3", "venv-unavailable", "pip-unavailable", "worker-failed", "timed-out", "canceled"} {
		t.Run(state, func(t *testing.T) {
			got, err := parseFunctionalPreflightCompletion([]byte(record(state)), nonce)
			if err != nil || got.State != state || !got.WorkerQuiesced || !got.ScratchRemoved {
				t.Fatalf("completion=%+v error=%v", got, err)
			}
		})
	}
	for _, tc := range []struct{ name, value, nonce string }{
		{"missing", "", nonce},
		{"partial", strings.TrimSuffix(record("ready"), "complete\n"), nonce},
		{"other-operation", record("ready"), "abcdef0123456789abcdef0123456789"},
		{"unknown-protocol", strings.Replace(record("ready"), "CBX-PREFLIGHT-1", "CBX-PREFLIGHT-2", 1), nonce},
		{"unknown-state", record("finished"), nonce},
		{"scratch-retained", strings.Replace(record("ready"), "scratch-removed", "scratch-retained", 1), nonce},
		{"worker-only", "ready\n", nonce},
		{"trailing-output", record("ready") + "extra\n", nonce},
		{"oversized", strings.Repeat("x", functionalPreflightCompletionLimit+1), nonce},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseFunctionalPreflightCompletion([]byte(tc.value), tc.nonce)
			if err == nil || err.Error() != "functional preflight cleanup unconfirmed" || got != (functionalPreflightCompletion{}) {
				t.Fatalf("completion=%+v error=%v", got, err)
			}
		})
	}
}

func TestPythonVenvWorkerTemporaryEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX interpreter environment fixture")
	}
	root := t.TempDir()
	tools := filepath.Join(root, "tools")
	scratch := filepath.Join(root, "scratch")
	ambient := filepath.Join(root, "ambient")
	for _, dir := range []string{tools, scratch, ambient} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	record, parent := filepath.Join(root, "child"), filepath.Join(root, "parent")
	// Capture only the literal interpreter's environment/flags; real ensurepip
	// containment is a separate runtime qualification, not simulated here.
	writeExecutable(t, filepath.Join(tools, "python3"), "#!/bin/sh\nprintf '%s\\n' \"$TMPDIR\" \"$TMP\" \"$TEMP\" \"$1\" \"$2\" >"+shellQuote(record)+"\n")
	script := pythonVenvPreflightWorker(scratch) + "\ncode=$?\nprintf '%s\\n' \"$TMPDIR\" \"$TMP\" \"$TEMP\" >" + shellQuote(parent) + "\nexit \"$code\"\n"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", script)
	cmd.Env = []string{"PATH=" + tools, "HOME=" + root, "TMPDIR=" + ambient, "TMP=" + ambient, "TEMP=" + ambient}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worker environment: %v %s", err, out)
	}
	child, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if string(child) != strings.Repeat(scratch+"\n", 3)+"-I\n-B\n" {
		t.Fatalf("child environment/flags=%q", child)
	}
	after, err := os.ReadFile(parent)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != strings.Repeat(ambient+"\n", 3) {
		t.Fatalf("caller temporary environment changed: %q", after)
	}
}

func TestPythonVenvPreflightSelection(t *testing.T) {
	if err := validatePreflightTools([]string{"python3-venv"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		target SSHTarget
		want   string
	}{
		{"linux", SSHTarget{TargetOS: targetLinux}, "python3-venv"},
		{"macos", SSHTarget{TargetOS: targetMacOS}, "python3-venv"},
		{"wsl2", SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}, "python3-venv"},
		{"native windows", SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(preflightToolsForTarget(tc.target, []string{"python3-venv"}), ","); got != tc.want {
				t.Fatalf("tools=%q want %q", got, tc.want)
			}
		})
	}
	for _, tool := range defaultPreflightToolNames {
		if tool == "python3-venv" {
			t.Fatal("functional probe became a default")
		}
	}
	got := normalizePreflightToolNames([]string{"default,python3-venv,python3-venv"})
	want := append(append([]string(nil), defaultPreflightToolNames...), "python3-venv")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("deduplicated tools=%v want %v", got, want)
	}
}

func TestCMakePreflightPOSIXPresentFirstLineAndMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell behavior is covered on non-Windows CI")
	}
	for _, tc := range []struct {
		name, output, want string
		missing, stderr    bool
	}{
		{name: "first line", output: "cmake version 9.8.7\nignored second line\n", want: "cmake version 9.8.7"},
		{name: "missing", missing: true, want: "missing"},
		{name: "empty", want: "present"},
		{name: "blank first line", output: "\nignored second line\n", want: "present"},
		{name: "exact limit", output: strings.Repeat("v", 4096), want: strings.Repeat("v", 4096)},
		{name: "long first line", output: strings.Repeat("v", 2<<20) + "\n", want: strings.Repeat("v", 4096)},
		{name: "long later line", output: "version 1\n" + strings.Repeat("v", 2<<20), want: "version 1"},
		{name: "stderr", output: strings.Repeat("e", 2<<20), want: strings.Repeat("e", 4096), stderr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			bash := "#!/bin/sh\nif [ \"$1\" = \"-lc\" ]; then shift; exec /bin/bash --noprofile --norc -c \"$@\"; fi\nexec /bin/bash \"$@\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "bash"), []byte(bash), 0o700); err != nil {
				t.Fatal(err)
			}
			for name, path := range map[string]string{"id": "/usr/bin/id", "sed": "/usr/bin/sed", "whoami": "/usr/bin/whoami", "head": "/usr/bin/head", "cat": "/bin/cat"} {
				if err := os.Symlink(path, filepath.Join(binDir, name)); err != nil {
					t.Fatal(err)
				}
			}
			repo := t.TempDir()
			completed := filepath.Join(repo, "probe-completed")
			if !tc.missing {
				payload := filepath.Join(repo, "version-output")
				if err := os.WriteFile(payload, []byte(tc.output), 0o600); err != nil {
					t.Fatal(err)
				}
				redirect := ""
				if tc.stderr {
					redirect = " >&2"
				}
				cmake := "#!/bin/sh\nset -e\ncat " + shellQuote(payload) + redirect + "\nprintf completed >" + shellQuote(completed) + "\n"
				if err := os.WriteFile(filepath.Join(binDir, "cmake"), []byte(cmake), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			command := remoteCapabilityPreflightCommand(repo, map[string]string{"PATH": binDir}, nil, []string{"cmake"})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run POSIX preflight: %v\n%s", err, out)
			}
			_, got, ok := strings.Cut(string(out), "cmake=")
			if !ok || got != tc.want+"\n" {
				t.Fatalf("probe output length=%d, want=%d; prefix=%.80q", len(got), len(tc.want)+1, got)
			}
			if !tc.missing {
				if value, err := os.ReadFile(completed); err != nil || string(value) != "completed" {
					t.Fatalf("probe must finish after excess output is drained: %q, %v", value, err)
				}
			}
		})
	}
}

func TestCMakePreflightNativeWindowsPresentAndMissing(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows PowerShell behavior requires windows-latest")
	}

	run := func(t *testing.T, installCMake bool) string {
		t.Helper()
		binDir := t.TempDir()
		if installCMake {
			cmake := "@echo off\r\necho cmake version 9.8.7\r\necho ignored second line\r\n"
			if err := os.WriteFile(filepath.Join(binDir, "cmake.cmd"), []byte(cmake), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		script := windowsRemoteCapabilityPreflightScript(t.TempDir(), map[string]string{"Path": binDir}, nil, []string{"cmake"})
		out, err := runWindowsPowerShellScript(t, script)
		if err != nil {
			t.Fatalf("run native Windows preflight: %v\n%s", err, out)
		}
		return strings.ReplaceAll(string(out), "\r\n", "\n")
	}

	present := run(t, true)
	if !strings.Contains(present, "cmake=cmake version 9.8.7\n") || strings.Contains(present, "ignored second line") {
		t.Fatalf("present output did not preserve first-line contract: %q", present)
	}
	missing := run(t, false)
	if !strings.Contains(missing, "cmake=missing\n") {
		t.Fatalf("missing output did not preserve diagnostic-only contract: %q", missing)
	}
}

func TestCMakePreflightUserAndRepositoryConfig(t *testing.T) {
	testPreflightToolUserAndRepositoryConfig(t, "cmake")
}

func TestBashPreflightUserAndRepositoryConfig(t *testing.T) {
	testPreflightToolUserAndRepositoryConfig(t, "bash")
}

func TestPythonVenvPreflightUserAndRepositoryConfig(t *testing.T) {
	testPreflightToolUserAndRepositoryConfig(t, "python3-venv")
}

func testPreflightToolUserAndRepositoryConfig(t *testing.T, tool string) {
	t.Helper()
	for _, source := range []string{"user", "repository"} {
		t.Run(source, func(t *testing.T) {
			clearConfigEnv(t)
			root := t.TempDir()
			home := filepath.Join(root, "home")
			repo := filepath.Join(root, "repo")
			if err := os.MkdirAll(repo, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("CRABBOX_CONFIG", "")
			t.Chdir(repo)

			path := filepath.Join(repo, ".crabbox.yaml")
			if source == "user" {
				path = userConfigPath()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte("run:\n  preflightTools: ["+tool+"]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(cfg.Run.PreflightTools, ","); got != tool {
				t.Fatalf("%s run.preflightTools=%q", source, got)
			}
			if err := validatePreflightTools(cfg.Run.PreflightTools); err != nil {
				t.Fatalf("%s %s config should validate: %v", source, tool, err)
			}
		})
	}
}

func TestPreflightRawEmptyFlagKeepsConfiguredTools(t *testing.T) {
	for _, supplied := range []bool{false, true} {
		t.Run(fmt.Sprintf("supplied-%t", supplied), func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			t.Setenv("CRABBOX_PREFLIGHT_TOOLS", "unknown-inherited-tool")
			acquireCalls := 0
			runEnvProfileTestAcquireHook = func(AcquireRequest) { acquireCalls++ }
			t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })
			args := []string{"--provider", runEnvProfileTestProvider{}.Spec().Name, "--preflight", "--no-sync", "--no-hydrate"}
			if supplied {
				args = append(args, "--preflight-tools", "")
			}
			args = append(args, "--", "true")
			err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(t.Context(), args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, `unknown preflight tool "unknown-inherited-tool"`) || acquireCalls != 0 {
				t.Fatalf("resolved tools changed or acquired: %v; calls=%d", err, acquireCalls)
			}
		})
	}
}

func TestCMakeUnknownPreflightToolFailsBeforeAcquire(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	acquireCalls := 0
	runEnvProfileTestAcquireHook = func(AcquireRequest) { acquireCalls++ }
	t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })

	err := (App{Stdout: io.Discard, Stderr: io.Discard}).runCommand(t.Context(), []string{
		"--provider", runEnvProfileTestProvider{}.Spec().Name,
		"--preflight",
		"--preflight-tools", "cmake,cmake3",
		"--no-sync",
		"--no-hydrate",
		"--", "true",
	})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(exitErr.Message, `unknown preflight tool "cmake3"`) {
		t.Fatalf("error=%v, want exit 2 for unknown cmake alias", err)
	}
	if acquireCalls != 0 {
		t.Fatalf("Acquire called %d time(s) before unknown preflight tool rejection", acquireCalls)
	}
	if !strings.Contains(exitErr.Message, "crabbox preflight-tools") {
		t.Fatal("pre-acquisition error omitted offline discovery hint")
	}
}

func TestRawSocketPreflightToolValidationAndTargetFiltering(t *testing.T) {
	if err := validatePreflightTools([]string{rawSocketPreflightTool}); err != nil {
		t.Fatalf("raw_socket should validate: %v", err)
	}

	tests := []struct {
		name   string
		target SSHTarget
		want   string
	}{
		{name: "linux", target: SSHTarget{TargetOS: targetLinux}, want: rawSocketPreflightTool},
		{name: "wsl2", target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}, want: rawSocketPreflightTool},
		{name: "macos", target: SSHTarget{TargetOS: targetMacOS}},
		{name: "native_windows", target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(preflightToolsForTarget(tt.target, []string{rawSocketPreflightTool}), ",")
			if got != tt.want {
				t.Fatalf("tools=%q want %q", got, tt.want)
			}
		})
	}

	for _, tool := range preflightToolsForTarget(SSHTarget{TargetOS: targetLinux}, nil) {
		if tool == rawSocketPreflightTool {
			t.Fatalf("raw_socket must remain opt-in, default tools=%v", defaultPreflightToolNames)
		}
	}
}

func TestRawSocketPreflightConfigRoundTripAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crabbox.yaml")
	if err := os.WriteFile(path, []byte("run:\n  preflightTools: [raw_socket]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	if err := applyConfigFile(&cfg, path, configPathTrust{trusted: true}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Run.PreflightTools, ","); got != rawSocketPreflightTool {
		t.Fatalf("run.preflightTools=%q", got)
	}
	if err := validatePreflightTools(cfg.Run.PreflightTools); err != nil {
		t.Fatalf("configured raw_socket should validate: %v", err)
	}
}

func TestRawSocketOnlyPreflightUsesOneBoundedRemoteCommand(t *testing.T) {
	dir := t.TempDir()
	logPath := installRecordingSSH(t, dir)
	cfg := defaultConfig()
	cfg.Run.PreflightTools = []string{rawSocketPreflightTool}
	target := SSHTarget{
		User:     "crabbox",
		Host:     "127.0.0.1",
		Port:     "22",
		TargetOS: targetLinux,
	}

	var out bytes.Buffer
	printRemoteCapabilityPreflight(context.Background(), &out, cfg, Server{}, target, "cbx_123", "/work/repo", nil, false, "", true, nil)
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	commands := recordedSSHCommands(string(data))
	if len(commands) != 1 {
		t.Fatalf("raw_socket-only SSH commands=%d want 1:\n%s", len(commands), data)
	}
	if !strings.Contains(commands[0], rawSocketProbePrefix) {
		t.Fatalf("raw_socket command missing protocol: %q", commands[0])
	}
	if !strings.Contains(out.String(), "remote preflight raw_socket=unavailable\n") {
		t.Fatalf("unexpected preflight output: %q", out.String())
	}
}

func TestRawSocketPreflightScriptIsMinimalAndProtocolBound(t *testing.T) {
	script := rawSocketPreflightScript()
	for _, want := range []string{
		"for interpreter_name in python3 python",
		`"$interpreter" -B -E -S -c ` + shellQuote(rawSocketPythonProbe) + ` >/dev/null 2>&1`,
		`for sudo_executable in '/usr/bin/sudo' '/bin/sudo' '/usr/local/bin/sudo' '/run/wrappers/bin/sudo' '/run/setuid-programs/sudo'`,
		`"$sudo_executable" -n -- /bin/sh -c `,
		`case "$1" in`,
		`python3|python) ;;`,
		rawSocketSudoPATH,
		rawSocketProbeDirect,
		rawSocketProbeSudo,
		rawSocketProbeUnavailable,
		rawSocketProbeMissing,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("raw socket script missing %q in %q", want, script)
		}
	}
	if strings.Count(script, rawSocketPythonProbe) != 2 {
		t.Fatalf("direct and sudo attempts must use identical code: %q", script)
	}
	if strings.Contains(script, "command -v sudo") || strings.Contains(script, " sudo -n") {
		t.Fatalf("sudo must not resolve through workload PATH: %q", script)
	}
	if strings.Count(rawSocketPythonProbe, "socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_RAW)") != 1 || strings.Count(rawSocketPythonProbe, "probe.close()") != 1 {
		t.Fatalf("unexpected Python probe: %q", rawSocketPythonProbe)
	}
	if strings.Contains(rawSocketPythonProbe, "PermissionError") || strings.Contains(script, " -I ") || !strings.Contains(script, " -B -E -S -c ") {
		t.Fatalf("probe must remain bytecode-free and compatible with the literal python fallback: %q", script)
	}
	for _, forbidden := range []string{".bind(", ".connect(", ".send(", ".sendto(", ".recv(", "scapy", "tcpdump", "setcap", "cap_net_raw", "apt ", "install "} {
		if strings.Contains(strings.ToLower(rawSocketPythonProbe), forbidden) {
			t.Fatalf("Python probe contains forbidden operation %q: %q", forbidden, rawSocketPythonProbe)
		}
	}
	ordinary := remoteCapabilityPreflightCommand("/work/repo", nil, nil, []string{"node"})
	if strings.Contains(ordinary, rawSocketProbePrefix) || strings.Contains(ordinary, "sudo -n --") {
		t.Fatalf("ordinary preflight gained raw-socket elevation: %q", ordinary)
	}

	workdir := "/work/runner's repo"
	envFile := "/work/env file's/run.env"
	command := rawSocketCapabilityPreflightCommand(workdir, map[string]string{"CI": "value with ' quote"}, []string{envFile})
	for _, want := range []string{
		"cd " + shellQuote(workdir),
		". " + shellQuote(envFile),
		"CI=" + shellQuote("value with ' quote"),
		shellQuote(rawSocketPythonProbe),
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("quoted raw socket command missing %q in %q", want, command)
		}
	}
}

func TestRawSocketPreflightStatesAndPermissionFallback(t *testing.T) {
	tests := []struct {
		name          string
		pythonName    string
		directExit    int
		sudoExit      int
		installPython bool
		installSudo   bool
		want          string
		wantSudo      bool
		errexit       bool
	}{
		{name: "direct", pythonName: "python3", directExit: 0, sudoExit: 0, installPython: true, installSudo: true, want: "direct"},
		{name: "sudo", pythonName: "python3", directExit: 77, sudoExit: 0, installPython: true, installSudo: true, want: "sudo", wantSudo: true},
		{name: "sudo_with_errexit", pythonName: "python3", directExit: 77, sudoExit: 0, installPython: true, installSudo: true, want: "sudo", wantSudo: true, errexit: true},
		{name: "permission_denied_without_sudo", pythonName: "python3", directExit: 77, sudoExit: 0, installPython: true, want: "unavailable"},
		{name: "permission_denied_sudo_fails", pythonName: "python3", directExit: 77, sudoExit: 78, installPython: true, installSudo: true, want: "unavailable", wantSudo: true},
		{name: "other_error_does_not_elevate", pythonName: "python3", directExit: 78, sudoExit: 0, installPython: true, installSudo: true, want: "unavailable"},
		{name: "python_fallback", pythonName: "python", directExit: 0, installPython: true, want: "direct"},
		{name: "probe_missing", want: "probe_missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sudoLog := filepath.Join(dir, "sudo.log")
			if tt.installPython {
				python := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' '%s'
if [ "${CRABBOX_TEST_RAW_SOCKET_SUDO:-}" = 1 ]; then exit %d; fi
exit %d
`, rawSocketProbeDirect, tt.sudoExit, tt.directExit)
				if err := os.WriteFile(filepath.Join(dir, tt.pythonName), []byte(python), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tt.installSudo {
				sudo := `#!/bin/sh
printf 'called\n' >> ` + shellQuote(sudoLog) + `
if [ "$1" = -n ]; then shift; fi
if [ "$1" = -- ]; then shift; fi
CRABBOX_TEST_RAW_SOCKET_SUDO=1
export CRABBOX_TEST_RAW_SOCKET_SUDO
exec "$@"
`
				if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(sudo), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			script := rawSocketPreflightScriptWithSudoEnvironment([]string{filepath.Join(dir, "sudo")}, dir)
			if tt.errexit {
				script = "set -e\n" + script
			}
			cmd := exec.Command("/bin/bash", "-c", script)
			cmd.Env = []string{"PATH=" + dir}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("probe script: %v: %s", err, out)
			}
			if got := parseRawSocketProbeOutput(string(out)); got != tt.want {
				t.Fatalf("state=%q want %q, output=%q", got, tt.want, out)
			}
			_, statErr := os.Stat(sudoLog)
			if gotSudo := statErr == nil; gotSudo != tt.wantSudo {
				t.Fatalf("sudo called=%t want %t", gotSudo, tt.wantSudo)
			}
		})
	}
}

func TestRawSocketPreflightTriesEachTrustedSudoCandidate(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "sudo.log")
	python := `#!/bin/sh
if [ "${CRABBOX_TEST_RAW_SOCKET_SUDO:-}" = 1 ]; then exit 0; fi
exit 77
`
	if err := os.WriteFile(filepath.Join(dir, "python3"), []byte(python), 0o700); err != nil {
		t.Fatal(err)
	}
	firstSudo := filepath.Join(dir, "sudo-first")
	if err := os.WriteFile(firstSudo, []byte("#!/bin/sh\nprintf 'first\\n' >> "+shellQuote(logPath)+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	secondSudo := filepath.Join(dir, "sudo-second")
	sudo := `#!/bin/sh
printf 'second\n' >> ` + shellQuote(logPath) + `
if [ "$1" = -n ]; then shift; fi
if [ "$1" = -- ]; then shift; fi
CRABBOX_TEST_RAW_SOCKET_SUDO=1
export CRABBOX_TEST_RAW_SOCKET_SUDO
exec "$@"
`
	if err := os.WriteFile(secondSudo, []byte(sudo), 0o700); err != nil {
		t.Fatal(err)
	}

	script := rawSocketPreflightScriptWithSudoEnvironment([]string{firstSudo, secondSudo}, dir)
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe script: %v: %s", err, out)
	}
	if got := parseRawSocketProbeOutput(string(out)); got != "sudo" {
		t.Fatalf("state=%q want sudo, output=%q", got, out)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "first\nsecond\n" {
		t.Fatalf("sudo attempts=%q", got)
	}
}

func TestRawSocketPreflightFallsBackAfterBrokenPython3(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "interpreters.log")
	python3 := "#!/bin/sh\nprintf 'python3\\n' >> " + shellQuote(logPath) + "\nexit 78\n"
	if err := os.WriteFile(filepath.Join(dir, "python3"), []byte(python3), 0o700); err != nil {
		t.Fatal(err)
	}
	python := "#!/bin/sh\nprintf 'python\\n' >> " + shellQuote(logPath) + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "python"), []byte(python), 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("/bin/bash", "-c", rawSocketPreflightScriptWithSudoEnvironment(nil, dir))
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe script: %v: %s", err, out)
	}
	if got := parseRawSocketProbeOutput(string(out)); got != "direct" {
		t.Fatalf("state=%q want direct, output=%q", got, out)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "python3\npython\n" {
		t.Fatalf("interpreter order=%q", got)
	}
}

func TestRawSocketPreflightDoesNotResolveSudoInterpreterFromWorkloadPATH(t *testing.T) {
	dir := t.TempDir()
	sudoPath := t.TempDir()
	privilegedMarker := filepath.Join(dir, "privileged")
	python := `#!/bin/sh
if [ "${CRABBOX_TEST_RAW_SOCKET_SUDO:-}" = 1 ]; then
  printf 'ran\n' > ` + shellQuote(privilegedMarker) + `
  exit 0
fi
exit 77
`
	if err := os.WriteFile(filepath.Join(dir, "python3"), []byte(python), 0o700); err != nil {
		t.Fatal(err)
	}
	sudoLog := filepath.Join(dir, "sudo.log")
	sudo := `#!/bin/sh
printf 'called\n' >> ` + shellQuote(sudoLog) + `
if [ "$1" = -n ]; then shift; fi
if [ "$1" = -- ]; then shift; fi
CRABBOX_TEST_RAW_SOCKET_SUDO=1
export CRABBOX_TEST_RAW_SOCKET_SUDO
exec "$@"
`
	sudoExecutable := filepath.Join(dir, "sudo")
	if err := os.WriteFile(sudoExecutable, []byte(sudo), 0o700); err != nil {
		t.Fatal(err)
	}

	script := rawSocketPreflightScriptWithSudoEnvironment([]string{sudoExecutable}, sudoPath)
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe script: %v: %s", err, out)
	}
	if got := parseRawSocketProbeOutput(string(out)); got != "unavailable" {
		t.Fatalf("state=%q want unavailable, output=%q", got, out)
	}
	if _, err := os.Stat(sudoLog); err != nil {
		t.Fatalf("sudo fallback not attempted: %v", err)
	}
	if _, err := os.Stat(privilegedMarker); !os.IsNotExist(err) {
		t.Fatalf("workload PATH interpreter ran through sudo: %v", err)
	}
}

func TestRawSocketPythonProbeIgnoresWorkdirModuleShadow(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "shadow-imported")
	shadow := "from pathlib import Path\nPath(" + fmt.Sprintf("%q", marker) + ").write_text('imported')\n"
	if err := os.WriteFile(filepath.Join(dir, "socket.py"), []byte(shadow), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-B", "-E", "-S", "-c", rawSocketPythonProbe)
	cmd.Dir = dir
	_ = cmd.Run()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("workdir socket.py was imported: %v", err)
	}
	cmd = exec.Command(python, "-B", "-E", "-S", "-c", `import sys; print("site" in sys.modules, sys.dont_write_bytecode)`)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("check isolated Python startup: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "False True" {
		t.Fatalf("isolated bytecode-free Python startup not active: %q", got)
	}
}

func TestRawSocketPreflightProtocolRejectsAmbiguousMarkersAndToleratesNoise(t *testing.T) {
	valid := map[string]string{
		rawSocketProbeDirect:                       "direct",
		rawSocketProbeSudo:                         "sudo",
		rawSocketProbeUnavailable:                  "unavailable",
		rawSocketProbeMissing:                      "probe_missing",
		"login banner\n" + rawSocketProbeDirect:    "direct",
		rawSocketProbeSudo + "\nlogout diagnostic": "sudo",
	}
	for output, want := range valid {
		if got := parseRawSocketProbeOutput(output); got != want {
			t.Fatalf("output %q produced %q want %q", output, got, want)
		}
	}
	for _, out := range []string{
		rawSocketProbeDirect + "\n" + rawSocketProbeUnavailable,
		rawSocketProbePrefix + "unknown",
		"raw_socket=direct",
		"direct",
		"",
	} {
		if got := parseRawSocketProbeOutput(out); got != "unavailable" {
			t.Fatalf("ambiguous output %q produced %q", out, got)
		}
	}
}

func TestRawSocketPreflightAttemptIsBounded(t *testing.T) {
	started := time.Now()
	state := runRawSocketCapabilityPreflightWithRunner(context.Background(), 20*time.Millisecond, func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return rawSocketProbeDirect, ctx.Err()
	})
	if state != "unavailable" {
		t.Fatalf("state=%q want unavailable", state)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("probe timeout took %s", elapsed)
	}
}

func TestDelegatedPreflightPrintsUnsupportedMessage(t *testing.T) {
	var stderr bytes.Buffer
	printDelegatedPreflightUnsupported(&stderr, "e2b")
	got := stderr.String()
	for _, want := range []string{"provider=e2b", "delegated unsupported", "provider owns workspace and command transport"} {
		if !strings.Contains(got, want) {
			t.Fatalf("message missing %q in %q", want, got)
		}
	}
}

func TestRemoteFailureCaptureCommandAvoidsDuplicateDirectoryChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX capture command")
	}
	shell := "/bin/sh"
	if dash, err := exec.LookPath("dash"); err == nil {
		shell = dash
	}
	binDir, tempRoot := t.TempDir(), t.TempDir()
	for _, name := range []string{"mkdir", "mktemp", "rm", "dd", "df", "awk", "date", "hostname", "tail", "find", "sed", "sort", "tar", "gzip", "wc", "tr", "dirname"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	workdir := t.TempDir()
	if err := os.Mkdir(filepath.Join(workdir, "test-results"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "test-results", "failure.log"), []byte("failure"), 0o666); err != nil {
		t.Fatal(err)
	}

	command := remoteFailureCaptureCommand(workdir, ".crabbox/capture.tar.gz", "")
	command = strings.Replace(command, "/bin/sh -c ", shellQuote(shell)+" -c ", 1)
	cmd := exec.Command(shell, "-c", command)
	cmd.Env = []string{"PATH=" + binDir, "HOME=" + t.TempDir(), "TMPDIR=" + tempRoot, "BASH_ENV=" + os.DevNull, "ENV=" + os.DevNull}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("capture command failed: %v\n%s", err, out)
	}
	if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
		t.Fatalf("capture scratch retained: entries=%v err=%v", entries, err)
	}

	file, err := os.Open(filepath.Join(workdir, ".crabbox", "capture.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	counts := make(map[string]int)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		counts[header.Name]++
	}
	if counts["test-results/failure.log"] != 1 {
		t.Fatalf("test-results/failure.log count=%d entries=%#v", counts["test-results/failure.log"], counts)
	}
}

func TestRemoteFailureCaptureLeavesCheckoutStatusUnchanged(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX capture command test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for checkout cleanliness test")
	}
	workdir := t.TempDir()
	tempRoot := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	if out, err := exec.Command("git", "-C", workdir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for name, data := range map[string]string{
		".crabbox/capture-manifest.txt":     "user manifest",
		".crabbox/capture-files.txt.sorted": "user sorted list",
		".crabbox/gateway-log-tail.txt":     "user gateway tail",
		"test-results/failure.log":          "failure",
		"user-target.txt":                   "user target",
	} {
		path := filepath.Join(workdir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(workdir, ".crabbox", "capture-files.txt")
	if err := os.Symlink("../user-target.txt", link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	status := func() string {
		t.Helper()
		cmd := exec.Command("git", "-C", workdir, "status", "--porcelain=v1", "--untracked-files=all")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	before := status()
	command := remoteFailureCaptureCommand(workdir, ".crabbox/run-capture.tar.gz", "")
	if out, err := exec.Command("bash", "-lc", command).CombinedOutput(); err != nil {
		t.Fatalf("capture command failed: %v\n%s", err, out)
	}
	archive := filepath.Join(workdir, ".crabbox", "run-capture.tar.gz")
	contents := readTarGzContents(t, archive)
	if manifest := contents[".crabbox/capture-manifest.txt"]; !bytes.Contains(manifest, []byte("captured_at=")) || bytes.Contains(manifest, []byte("user manifest")) {
		t.Fatalf("capture metadata=%q", manifest)
	}
	cleanup := remoteRemoveFailureCaptureCommand(workdir, ".crabbox/run-capture.tar.gz")
	if out, err := exec.Command("bash", "-lc", cleanup).CombinedOutput(); err != nil {
		t.Fatalf("capture cleanup failed: %v\n%s", err, out)
	}
	if after := status(); after != before {
		t.Fatalf("failure capture changed checkout status:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	for name, want := range map[string]string{
		".crabbox/capture-manifest.txt":     "user manifest",
		".crabbox/capture-files.txt.sorted": "user sorted list",
		".crabbox/gateway-log-tail.txt":     "user gateway tail",
		"user-target.txt":                   "user target",
	} {
		data, err := os.ReadFile(filepath.Join(workdir, filepath.FromSlash(name)))
		if err != nil || string(data) != want {
			t.Fatalf("user path %s=%q err=%v", name, data, err)
		}
	}
	if target, err := os.Readlink(link); err != nil || target != "../user-target.txt" {
		t.Fatalf("user symlink target=%q err=%v", target, err)
	}
	if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
		t.Fatalf("failure capture scratch retained: entries=%v err=%v", entries, err)
	}
}

func TestRemoteFailureCaptureRemovesPartialArchiveOnFailure(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX capture command test")
	}
	workdir := t.TempDir()
	tempRoot := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeGzip := filepath.Join(binDir, "gzip")
	if err := os.WriteFile(fakeGzip, []byte(`#!/bin/sh
printf partial
exit 42
`), 0o700); err != nil {
		t.Fatal(err)
	}
	command := remoteFailureCaptureCommand(workdir, ".crabbox/capture.tar.gz", "")
	command = strings.Replace(command, "bash -lc ", "bash --noprofile --norc -c ", 1)
	out, err := exec.Command("bash", "-c", command).CombinedOutput()
	if err == nil {
		t.Fatalf("capture unexpectedly succeeded:\n%s", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("capture exit=%v want=42:\n%s", err, out)
	}
	archive := filepath.Join(workdir, ".crabbox", "capture.tar.gz")
	if _, err := os.Lstat(archive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial capture remains at %s: %v", archive, err)
	}
	if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
		t.Fatalf("failure capture scratch retained: entries=%v err=%v", entries, err)
	}
}

func TestRemoteFailureCaptureKeepsLargeFileListOffArgv(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX capture command test")
	}
	realTar, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar is required for POSIX capture command test")
	}
	workdir := t.TempDir()
	tempRoot := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const argumentBudget = 1024
	dfLog := filepath.Join(binDir, "df.log")
	fakeDF := filepath.Join(binDir, "df")
	dfScript := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuote(dfLog) + "\nprintf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\nfake 9999999 0 9999999 0%% /\\n'\n"
	if err := os.WriteFile(fakeDF, []byte(dfScript), 0o700); err != nil {
		t.Fatal(err)
	}
	var fileListBytes int
	var want []string
	scriptPath := filepath.Join("scripts", "capture.sh ")
	for _, name := range []string{
		"-leading-dash.log",
		`back\slash.log`,
		" leading-whitespace.log",
		scriptPath,
	} {
		path := filepath.Join(workdir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		fileListBytes += len(name) + 1
		want = append(want, name)
	}
	for i := range 40 {
		name := fmt.Sprintf("evidence-%02d-%s.log", i, strings.Repeat("x", 64))
		if err := os.WriteFile(filepath.Join(workdir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		fileListBytes += len(name) + 1
		want = append(want, name)
	}
	if fileListBytes <= argumentBudget {
		t.Fatalf("file-list fixture bytes=%d want>%d", fileListBytes, argumentBudget)
	}
	fakeTar := filepath.Join(binDir, "tar")
	wrapper := `#!/bin/sh
budget=` + strconv.Itoa(argumentBudget) + `
bytes=0
mode=
list=no
null=no
directories=0
manifest=no
previous=
for argument do
  bytes=$((bytes + ${#argument} + 1))
  case "$previous" in
    -T) list=yes ;;
    -C) directories=$((directories + 1)) ;;
  esac
  case "$argument" in
    -cf) mode=create ;;
    -rf) mode=append ;;
    --null) null=yes ;;
    .crabbox/capture-manifest.txt) manifest=yes ;;
  esac
  previous=$argument
done
[ "$bytes" -le "$budget" ] || exit 91
case "$mode" in
  create) [ "$list" = yes ] && [ "$null" = yes ] && [ "$directories" -eq 1 ] || exit 92 ;;
  append) [ "$list" = no ] && [ "$directories" -eq 1 ] && [ "$manifest" = yes ] || exit 93 ;;
  *) exit 94 ;;
esac
exec ` + shellQuote(realTar) + ` "$@"
`
	if err := os.WriteFile(fakeTar, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	command := remoteFailureCaptureCommand(workdir, ".crabbox/capture.tar.gz", scriptPath)
	command = strings.Replace(command, "bash -lc ", "bash --noprofile --norc -c ", 1)
	if out, err := exec.Command("bash", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("capture command failed: %v\n%s", err, out)
	}
	dfCalls, err := os.ReadFile(dfLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(dfCalls)), "\n")
	if len(lines) != 4 ||
		!strings.HasPrefix(lines[0], "-Pk .crabbox/crabbox-failure-capture.") || lines[2] != lines[0] ||
		lines[1] != "-Pk .crabbox" || lines[3] != lines[1] {
		t.Fatalf("disk admission calls=%q", lines)
	}
	contents := readTarGzContents(t, filepath.Join(workdir, ".crabbox", "capture.tar.gz"))
	for _, name := range append(want, ".crabbox/capture-manifest.txt") {
		if _, ok := contents[name]; !ok {
			t.Fatalf("capture missing %q", name)
		}
	}
	if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
		t.Fatalf("failure capture scratch retained: entries=%v err=%v", entries, err)
	}
}

func TestRemoteFailureCaptureUsesOutputDiskWhenTempIsSmall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX capture command")
	}
	workdir, tempRoot, binDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Tiny Linux guests can have a small /tmp tmpfs despite ample workspace disk.
	dfScript := `#!/bin/sh
available=9999999
case "$2" in "$TMPDIR"/*) available=1000000 ;; esac
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
printf 'fake 9999999 0 %s 0%% /\n' "$available"
`
	if err := os.WriteFile(filepath.Join(binDir, "df"), []byte(dfScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "failure.log"), []byte("synthetic failure evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := remoteFailureCaptureCommand(workdir, ".crabbox/capture.tar.gz", "")
	command = strings.Replace(command, "bash -lc ", "bash --noprofile --norc -c ", 1)
	if out, err := exec.Command("/bin/sh", "-c", command).CombinedOutput(); err != nil {
		t.Fatalf("capture with ample output disk failed: %v\n%s", err, out)
	}
	archive := filepath.Join(workdir, ".crabbox", "capture.tar.gz")
	if got := string(readTarGzContents(t, archive)["failure.log"]); got != "synthetic failure evidence" {
		t.Fatalf("captured log=%q", got)
	}
	if entries, err := os.ReadDir(filepath.Join(workdir, ".crabbox")); err != nil || len(entries) != 1 || entries[0].Name() != "capture.tar.gz" {
		t.Fatalf("capture scratch retained beside output: entries=%v err=%v", entries, err)
	}
	if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
		t.Fatalf("capture scratch retained in temp: entries=%v err=%v", entries, err)
	}
}

func TestRemoteFailureCaptureRejectsLowOrUnknownDiskAdmission(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX capture command test")
	}
	for _, test := range []struct {
		name   string
		dfBody string
		want   string
	}{
		{
			name:   "low",
			dfBody: "printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\nfake 100 65 35 65%% /\\n'",
			want:   "required_blocks=36",
		},
		{
			name:   "unknown",
			dfBody: "printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\n'",
			want:   "disk availability unknown",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			workdir := t.TempDir()
			tempRoot := t.TempDir()
			binDir := t.TempDir()
			t.Setenv("TMPDIR", tempRoot)
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			fakeDF := filepath.Join(binDir, "df")
			if err := os.WriteFile(fakeDF, []byte("#!/bin/sh\n"+test.dfBody+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			command := remoteFailureCaptureCommandWithLimits(workdir, ".crabbox/capture.tar.gz", "", runDownloadLimits{
				MaxBytes:         16 << 10,
				DiskReserveBytes: 4 << 10,
			})
			command = strings.Replace(command, "bash -lc ", "bash --noprofile --norc -c ", 1)
			out, err := exec.Command("bash", "-c", command).CombinedOutput()
			if err == nil || !strings.Contains(string(out), test.want) {
				t.Fatalf("capture err=%v want=%q:\n%s", err, test.want, out)
			}
			assertRemoteFailureCaptureFilesRemoved(t, workdir, tempRoot)
		})
	}
}

func TestRemoteFailureCaptureRechecksDiskAdmissionAfterScratchInputs(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX capture command test")
	}
	workdir := t.TempDir()
	tempRoot := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	dfCalls := filepath.Join(binDir, "df.calls")
	fakeDF := filepath.Join(binDir, "df")
	dfScript := `#!/bin/sh
calls=0
if [ -f "$CRABBOX_TEST_DF_CALLS" ]; then calls=$(cat "$CRABBOX_TEST_DF_CALLS"); fi
calls=$((calls + 1))
printf '%s\n' "$calls" > "$CRABBOX_TEST_DF_CALLS"
available=9999999
if [ "$calls" -eq 4 ]; then available=35; fi
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n'
printf 'fake 9999999 0 %s 0%% /\n' "$available"
`
	if err := os.WriteFile(fakeDF, []byte(dfScript), 0o700); err != nil {
		t.Fatal(err)
	}
	writerLog := filepath.Join(binDir, "writers.log")
	for _, name := range []string{"tar", "gzip"} {
		path := filepath.Join(binDir, name)
		script := "#!/bin/sh\nprintf '%s\\n' " + shellQuote(name) + " >> \"$CRABBOX_TEST_WRITER_LOG\"\nexit 99\n"
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CRABBOX_TEST_DF_CALLS", dfCalls)
	t.Setenv("CRABBOX_TEST_WRITER_LOG", writerLog)
	if err := os.WriteFile(filepath.Join(workdir, "evidence.log"), []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}

	command := remoteFailureCaptureCommandWithLimits(workdir, ".crabbox/capture.tar.gz", "", runDownloadLimits{
		MaxBytes:         16 << 10,
		DiskReserveBytes: 4 << 10,
	})
	command = strings.Replace(command, "bash -lc ", "bash --noprofile --norc -c ", 1)
	out, err := exec.Command("bash", "-c", command).CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("capture exit=%v want=7:\n%s", err, out)
	}
	if !strings.Contains(string(out), "failure capture disk reserve unavailable: output") {
		t.Fatalf("capture did not fail the late output admission:\n%s", out)
	}
	if calls, readErr := os.ReadFile(dfCalls); readErr != nil || string(calls) != "4\n" {
		t.Fatalf("disk admission calls=%q err=%v, want four", calls, readErr)
	}
	if writers, readErr := os.ReadFile(writerLog); !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("archive writer ran before late admission: %q err=%v", writers, readErr)
	}
	assertRemoteFailureCaptureFilesRemoved(t, workdir, tempRoot)
}

func TestRemoteFailureCaptureEnforcesWriterCaps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX capture writer limits")
	}
	shells := []string{"/bin/sh"}
	for _, name := range []string{"bash", "dash"} {
		if shell, err := exec.LookPath(name); err == nil {
			shells = append(shells, shell)
		}
	}
	for _, shell := range shells {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			for _, test := range []struct {
				name        string
				maxBytes    int64
				evidence    int
				gzipBytes   int
				lowerLimit  bool
				shortProbe  bool
				wantSuccess bool
			}{
				{name: "raw tar", maxBytes: 32 << 10, evidence: 64 << 10},
				{name: "gzip output", maxBytes: 64 << 10, evidence: 1, gzipBytes: 128 << 10},
				{name: "lower inherited limit", maxBytes: 64 << 10, evidence: 1, lowerLimit: true},
				{name: "exact cap", maxBytes: 64 << 10, evidence: 1, gzipBytes: 64 << 10, wantSuccess: true},
				{name: "one byte over cap", maxBytes: 64 << 10, evidence: 1, gzipBytes: (64 << 10) + 1},
				{name: "ordinary short probe write", maxBytes: 64 << 10, evidence: 1, shortProbe: true},
			} {
				t.Run(test.name, func(t *testing.T) {
					workdir, tempRoot, binDir := t.TempDir(), t.TempDir(), t.TempDir()
					t.Setenv("TMPDIR", tempRoot)
					t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
					t.Setenv("BASH_ENV", os.DevNull)
					t.Setenv("ENV", os.DevNull)
					if err := os.WriteFile(filepath.Join(workdir, "evidence.log"), bytes.Repeat([]byte("x"), test.evidence), 0o600); err != nil {
						t.Fatal(err)
					}
					if test.gzipBytes > 0 {
						fake := "#!/bin/sh\nexec dd if=/dev/zero bs=" + strconv.Itoa(test.gzipBytes) + " count=1 2>/dev/null\n"
						if err := os.WriteFile(filepath.Join(binDir, "gzip"), []byte(fake), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					if test.shortProbe {
						fake := "#!/bin/sh\nfor arg do case \"$arg\" in of=*) out=${arg#of=};; esac; done\nprintf '%s' " + shellQuote(strings.Repeat("x", 512)) + " > \"$out\"\nexit 1\n"
						if err := os.WriteFile(filepath.Join(binDir, "dd"), []byte(fake), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					command := remoteFailureCaptureScript(workdir, ".crabbox/capture.tar.gz", "", runDownloadLimits{MaxBytes: test.maxBytes, DiskReserveBytes: 0})
					if test.lowerLimit {
						command = "ulimit -f 1; " + command
					}
					out, err := exec.Command(shell, "-c", command).CombinedOutput()
					if test.wantSuccess {
						if err != nil {
							t.Fatalf("exact-cap capture failed: %v\n%s", err, out)
						}
						if string(out) != remoteFailureCaptureOwnedPrefix+".crabbox/capture.tar.gz\n.crabbox/capture.tar.gz\n" {
							t.Fatalf("successful capture emitted calibration noise: %q", out)
						}
						info, err := os.Stat(filepath.Join(workdir, ".crabbox", "capture.tar.gz"))
						if err != nil || info.Size() != test.maxBytes {
							t.Fatalf("exact-cap size: info=%v err=%v", info, err)
						}
						if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
							t.Fatalf("capture scratch retained: entries=%v err=%v", entries, err)
						}
					} else {
						if err == nil {
							t.Fatalf("capture unexpectedly succeeded:\n%s", out)
						}
						if test.shortProbe && !strings.Contains(string(out), "file-limit unit unavailable") {
							t.Fatalf("ordinary short write was accepted as calibration: %q", out)
						}
						assertRemoteFailureCaptureFilesRemoved(t, workdir, tempRoot)
					}
				})
			}
		})
	}
}

func assertRemoteFailureCaptureFilesRemoved(t *testing.T, workdir, tempRoot string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(workdir, ".crabbox", "capture.tar.gz")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial capture remains: %v", err)
	}
	if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
		t.Fatalf("failure capture scratch retained: entries=%v err=%v", entries, err)
	}
	if paths, err := filepath.Glob(filepath.Join(workdir, ".crabbox", "crabbox-failure-capture.*")); err != nil || len(paths) != 0 {
		t.Fatalf("failure capture scratch retained beside output: paths=%v err=%v", paths, err)
	}
}

func TestCleanupRemoteFailureCaptureUsesBoundedUncancelledContext(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	_, err := cleanupRemoteFailureCapture(parent, SSHTarget{}, "/work", ".crabbox/capture.tar.gz", func(ctx context.Context, _ SSHTarget, command string) (string, error) {
		called = true
		if err := ctx.Err(); err != nil {
			t.Fatalf("cleanup inherited cancellation: %v", err)
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("cleanup context is not bounded")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || remaining > remoteFailureCaptureCleanupTime {
			t.Fatalf("cleanup deadline remaining=%s", remaining)
		}
		if !strings.Contains(command, "capture.tar.gz") {
			t.Fatalf("cleanup command=%q", command)
		}
		return "", nil
	})
	if err != nil || !called {
		t.Fatalf("cleanup called=%t err=%v", called, err)
	}
}

func TestRemoteRemoveFailureCaptureCommandRemovesBundle(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX cleanup command test")
	}
	workdir := t.TempDir()
	captureDir := filepath.Join(workdir, ".crabbox")
	if err := os.Mkdir(captureDir, 0o777); err != nil {
		t.Fatal(err)
	}
	capturePath := filepath.Join(captureDir, "capture.tar.gz")
	if err := os.WriteFile(capturePath, []byte("secret logs"), 0o666); err != nil {
		t.Fatal(err)
	}

	command := remoteRemoveFailureCaptureCommand(workdir, ".crabbox/capture.tar.gz")
	if out, err := exec.Command("bash", "-lc", command).CombinedOutput(); err != nil {
		t.Fatalf("cleanup command failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(capturePath); !os.IsNotExist(err) {
		t.Fatalf("capture bundle should be removed, stat err=%v", err)
	}
}

func TestRemoteFailureCaptureSelectsOnlyAvailableScriptFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX capture command")
	}
	t.Setenv("COPYFILE_DISABLE", "1")
	for _, kind := range []string{"file", "missing", "directory", "symlink", "no-script"} {
		t.Run(kind, func(t *testing.T) {
			workdir := filepath.Join(t.TempDir(), "work ' space")
			store := filepath.Join(workdir, ".crabbox", "scripts")
			if err := os.MkdirAll(store, 0o700); err != nil {
				t.Fatal(err)
			}
			selected := ".crabbox/scripts/abc-current.log"
			fullPath := filepath.Join(workdir, filepath.FromSlash(selected))
			switch kind {
			case "file":
				if err := os.WriteFile(fullPath, []byte("current bytes"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(fullPath, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(fullPath, "junit.xml"), []byte("neighbor"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink("prior.log", fullPath); err != nil {
					t.Fatal(err)
				}
			case "no-script":
				selected = ""
			}
			for _, name := range []string{".crabbox/scripts/prior.log", ".crabbox/scripts/junit.xml", ".crabbox/scripts-other/junit.xml", "other/.crabbox/scripts.log", "test-results/failure.log", "playwright-report/failure.log", "coverage/failure.log", "junit.xml", "results.xml"} {
				full := filepath.Join(workdir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("report"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			command := remoteFailureCaptureCommand(workdir, ".crabbox/capture.tar.gz", selected)
			if out, err := exec.Command("sh", "-c", command).CombinedOutput(); err != nil {
				t.Fatalf("capture: %v\n%s", err, out)
			}
			entries := readTarGzContents(t, filepath.Join(workdir, ".crabbox/capture.tar.gz"))
			for name, data := range entries {
				if strings.HasPrefix(name, ".crabbox/scripts/") && (kind != "file" || name != selected || string(data) != "current bytes") {
					t.Fatalf("unexpected upload store entry %s", name)
				}
			}
			if kind == "file" && string(entries[selected]) != "current bytes" {
				t.Fatal("selected script missing")
			}
			for _, name := range []string{".crabbox/scripts-other/junit.xml", "other/.crabbox/scripts.log", "test-results/failure.log", "playwright-report/failure.log", "coverage/failure.log", "junit.xml", "results.xml"} {
				if string(entries[name]) != "report" {
					t.Fatalf("report lost: %s", name)
				}
			}
		})
	}
}

func TestFailureEnvSummaryRedactsSecretValues(t *testing.T) {
	got := failureEnvSummary([]string{"API_TOKEN", "CI", "MISSING"}, map[string]string{
		"API_TOKEN": "secret-value",
		"CI":        "1",
	})
	if strings.Contains(got, "secret-value") {
		t.Fatalf("summary leaked secret: %s", got)
	}
	for _, want := range []string{
		"API_TOKEN=present len=12 secret=true",
		"CI=present",
		"MISSING=missing",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q in %q", want, got)
		}
	}
}

func TestWriteLocalFailureBundleIncludesMetadataStreamsAndRemoteFiles(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required for POSIX capture command test")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	stdoutPath := filepath.Join(dir, "stdout.log")
	stderrPath := filepath.Join(dir, "stderr.log")
	if err := os.WriteFile(stdoutPath, []byte("remote stdout\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stderrPath, []byte("remote stderr\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	remoteWorkdir := filepath.Join(dir, "remote")
	if err := os.MkdirAll(filepath.Join(remoteWorkdir, "test-results"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteWorkdir, "test-results", "failure.log"), []byte("failure"), 0o666); err != nil {
		t.Fatal(err)
	}
	command := remoteFailureCaptureCommand(remoteWorkdir, ".crabbox/remote.tar.gz", "")
	if out, err := exec.Command("bash", "-lc", command).CombinedOutput(); err != nil {
		t.Fatalf("remote capture command failed: %v\n%s", err, out)
	}

	const (
		urlUser     = "url-user"
		urlPassword = "url-password"
	)
	knownSecrets := []string{
		"configured-overlap-secret",
		"overlap-secret",
		"configured-profile-secret",
		"forwarded-exact-secret",
		"q7x",
		"z9q",
		urlUser,
		urlPassword,
		"query-token",
		"assignment-token",
		"client-token",
		"header-token",
	}
	commandDisplay := strings.Join([]string{
		"deploy --region us-west-2 --artifact report.json",
		"--endpoint=https://" + urlUser + ":" + urlPassword + "@example.test/v1?token=query-token&trace=keep",
		"api-key=assignment-token client-secret:client-token --token=forwarded-exact-secret",
		"configured-overlap-secret overlap-secret configured-profile-secret",
		"forwarded-exact-secret forwarded-exact-secret q7x",
		"--header 'Authorization: Bearer header-token'",
		"z9q",
	}, " ")
	local, _, err := writeLocalFailureBundle("bundle.tar.gz", filepath.Join(remoteWorkdir, ".crabbox", "remote.tar.gz"), FailureCaptureMetadata{
		Provider:       "aws",
		LeaseID:        "cbx_123",
		Slug:           "blue-crab",
		RunID:          "run_123",
		CommandDisplay: commandDisplay,
		Workdir:        "/work/crabbox/cbx_123/repo",
		ExitCode:       7,
		Timing:         timingReport{Provider: "aws", LeaseID: "cbx_123", ExitCode: 7},
		EnvAllow:       []string{"API_TOKEN", "OVERLAP_TOKEN", "SHORT_SECRET", "TRAILING_SECRET"},
		Env: map[string]string{
			"API_TOKEN":       "forwarded-exact-secret",
			"OVERLAP_TOKEN":   "overlap-secret",
			"SHORT_SECRET":    "q7x",
			"TRAILING_SECRET": "z9q ",
		},
		Config: Config{
			Provider:    "aws",
			TargetOS:    targetLinux,
			Class:       "standard",
			IdleTimeout: time.Minute,
			TTL:         time.Hour,
			WorkRoot:    "/work/crabbox",
			CoordToken:  "configured-overlap-secret",
			Profiles: map[string]ProfileConfig{
				"proof": {Env: map[string]string{"SERVICE_TOKEN": "configured-profile-secret"}},
			},
		},
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	contents := readTarGzContents(t, local)
	for _, want := range []string{
		"crabbox-artifacts/crabbox-run.json",
		"crabbox-artifacts/timings.json",
		"crabbox-artifacts/env.redacted.txt",
		"crabbox-artifacts/config.redacted.txt",
		"crabbox-artifacts/stdout.log",
		"crabbox-artifacts/stderr.log",
		"crabbox-artifacts/remote/test-results/failure.log",
	} {
		if _, ok := contents[want]; !ok {
			t.Fatalf("bundle missing %q; entries=%#v", want, contents)
		}
	}
	var runMetadata struct {
		Command string `json:"command"`
		RunID   string `json:"runId"`
	}
	if err := json.Unmarshal(contents["crabbox-artifacts/crabbox-run.json"], &runMetadata); err != nil {
		t.Fatalf("decode crabbox-run.json: %v", err)
	}
	if runMetadata.RunID != "run_123" {
		t.Fatalf("run metadata ID=%q, want durable run_123", runMetadata.RunID)
	}
	for _, want := range []string{"deploy", "--region us-west-2", "--artifact report.json", "example.test/v1", "trace=keep"} {
		if !strings.Contains(runMetadata.Command, want) {
			t.Fatalf("redacted command lost harmless context %q: %q", want, runMetadata.Command)
		}
	}
	if !strings.Contains(runMetadata.Command, diagnosticRedaction) {
		t.Fatalf("command metadata contains no redaction marker: %q", runMetadata.Command)
	}
	for name, data := range contents {
		for _, secret := range knownSecrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("bundle entry %s leaked known secret %q", name, secret)
			}
		}
	}
}

func TestWriteLocalFailureBundleConfinesRemoteLinks(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	remoteTar := filepath.Join(dir, "remote.tar.gz")
	file, err := os.Create(remoteTar)
	if err != nil {
		t.Fatal(err)
	}
	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)
	entries := []struct {
		header tar.Header
		data   string
	}{
		{header: tar.Header{Name: "logs/result.txt", Typeflag: tar.TypeReg, Mode: 0o600, Size: 6}, data: "result"},
		{header: tar.Header{Name: "logs/result-link", Typeflag: tar.TypeSymlink, Linkname: "result.txt", Mode: 0o777}},
		{header: tar.Header{Name: "logs/result-hard", Typeflag: tar.TypeLink, Linkname: "logs/result.txt", Mode: 0o600}},
		{header: tar.Header{Name: "logs/symlink-out", Typeflag: tar.TypeSymlink, Linkname: "../../outside", Mode: 0o777}},
		{header: tar.Header{Name: "logs/windows-link-out", Typeflag: tar.TypeSymlink, Linkname: `C:\outside`, Mode: 0o777}},
		{header: tar.Header{Name: "logs/hardlink-out", Typeflag: tar.TypeLink, Linkname: "/etc/passwd", Mode: 0o600}},
		{header: tar.Header{Name: "logs/empty-link", Typeflag: tar.TypeSymlink, Mode: 0o777}},
		{header: tar.Header{Name: "logs/pipe", Typeflag: tar.TypeFifo, Mode: 0o600}},
	}
	for _, entry := range entries {
		if err := tarWriter.WriteHeader(&entry.header); err != nil {
			t.Fatal(err)
		}
		if entry.data != "" {
			if _, err := io.WriteString(tarWriter, entry.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	local, _, err := writeLocalFailureBundle("bundle.tar.gz", remoteTar, FailureCaptureMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	headers := readTarGzHeaders(t, local)
	regular := headers["crabbox-artifacts/remote/logs/result.txt"]
	if regular == nil || regular.Typeflag != tar.TypeReg {
		t.Fatalf("safe regular entry missing: %#v", regular)
	}
	symlink := headers["crabbox-artifacts/remote/logs/result-link"]
	if symlink == nil || symlink.Typeflag != tar.TypeSymlink || symlink.Linkname != "result.txt" {
		t.Fatalf("safe symlink=%#v", symlink)
	}
	hardlink := headers["crabbox-artifacts/remote/logs/result-hard"]
	if hardlink == nil || hardlink.Typeflag != tar.TypeLink || hardlink.Linkname != "crabbox-artifacts/remote/logs/result.txt" {
		t.Fatalf("safe hardlink=%#v", hardlink)
	}
	for _, name := range []string{"symlink-out", "windows-link-out", "hardlink-out", "empty-link", "pipe"} {
		if header := headers["crabbox-artifacts/remote/logs/"+name]; header != nil {
			t.Fatalf("unsafe remote entry preserved: %#v", header)
		}
	}
}

func TestNativeWindowsFailureBundleUsesLocalStreams(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	stdoutPath := filepath.Join(dir, "stdout.log")
	stderrPath := filepath.Join(dir, "stderr.log")
	if err := os.WriteFile(stdoutPath, []byte("native stdout\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stderrPath, []byte("native stderr\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	local, _, err := captureFailureBundle(context.Background(), SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, "C:\\crabbox\\repo", "cbx_win", "run_win", FailureCaptureMetadata{
		Provider:         "aws",
		LeaseID:          "cbx_win",
		RunID:            "run_win",
		CommandDisplay:   "dotnet test --configuration Release",
		Workdir:          "C:\\crabbox\\repo",
		RemoteScriptPath: ".crabbox/scripts/current.ps1",
		ExitCode:         9,
		Timing:           timingReport{Provider: "aws", LeaseID: "cbx_win", ExitCode: 9},
		Config:           Config{Provider: "aws", TargetOS: targetWindows, WindowsMode: windowsModeNormal},
		StdoutPath:       stdoutPath,
		StderrPath:       stderrPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	contents := readTarGzContents(t, local)
	if !bytes.Contains(contents["crabbox-artifacts/stdout.log"], []byte("native stdout")) {
		t.Fatalf("stdout missing: %#v", contents["crabbox-artifacts/stdout.log"])
	}
	if !bytes.Contains(contents["crabbox-artifacts/stderr.log"], []byte("native stderr")) {
		t.Fatalf("stderr missing: %#v", contents["crabbox-artifacts/stderr.log"])
	}
	var runMetadata struct {
		Command string `json:"command"`
		RunID   string `json:"runId"`
	}
	if err := json.Unmarshal(contents["crabbox-artifacts/crabbox-run.json"], &runMetadata); err != nil {
		t.Fatalf("decode native Windows crabbox-run.json: %v", err)
	}
	if runMetadata.Command != "dotnet test --configuration Release" || runMetadata.RunID != "run_win" {
		t.Fatalf("native Windows run metadata=%+v", runMetadata)
	}
	if _, ok := contents["crabbox-artifacts/remote/.crabbox/capture-manifest.txt"]; ok {
		t.Fatalf("native Windows bundle should be local-only: %#v", contents)
	}
}

func TestFailureBundleStreamsLargeStreamFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	stdoutPath := filepath.Join(dir, "stdout.log")
	stderrPath := filepath.Join(dir, "stderr.log")
	stdoutData := bytes.Repeat([]byte("stdout0123456789\n"), 128*1024)
	stderrData := []byte("stderr\n")
	if err := os.WriteFile(stdoutPath, stdoutData, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stderrPath, stderrData, 0o666); err != nil {
		t.Fatal(err)
	}
	local, _, err := writeLocalFailureBundle("large-streams.tar.gz", "", FailureCaptureMetadata{
		Provider:   "aws",
		LeaseID:    "cbx_large",
		RunID:      "run_large",
		ExitCode:   1,
		Timing:     timingReport{Provider: "aws", LeaseID: "cbx_large", ExitCode: 1},
		Config:     Config{Provider: "aws", TargetOS: targetLinux},
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	contents := readTarGzContents(t, local)
	if !bytes.Equal(contents["crabbox-artifacts/stdout.log"], stdoutData) {
		t.Fatalf("stdout data mismatch: got=%d want=%d", len(contents["crabbox-artifacts/stdout.log"]), len(stdoutData))
	}
	if !bytes.Equal(contents["crabbox-artifacts/stderr.log"], stderrData) {
		t.Fatalf("stderr data mismatch: got=%q want=%q", contents["crabbox-artifacts/stderr.log"], stderrData)
	}
}

func TestCappedFailureBundleStreamBoundsImplicitCapture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := NewCappedFailureBundleStream(file)
	chunk := bytes.Repeat([]byte("x"), 1024*1024)
	for i := 0; i < 24; i++ {
		if _, err := writer.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > failureBundleStreamCaptureBytes+256 {
		t.Fatalf("implicit capture grew too large: %d", info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("failure-bundle stream truncated")) {
		t.Fatalf("missing truncation marker")
	}
}

func readTarGzContents(t *testing.T, path string) map[string][]byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	entries := make(map[string][]byte)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA {
			data, err := io.ReadAll(tarReader)
			if err != nil {
				t.Fatal(err)
			}
			entries[header.Name] = data
		} else {
			entries[header.Name] = nil
		}
	}
	return entries
}

func readTarGzHeaders(t *testing.T, path string) map[string]*tar.Header {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	entries := make(map[string]*tar.Header)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		copy := *header
		entries[header.Name] = &copy
	}
}

func TestPrintKeepOnFailureSSHHint(t *testing.T) {
	var buf bytes.Buffer
	cfg := Config{Provider: "aws", IdleTimeout: 30 * time.Minute, TTL: 90 * time.Minute}
	server := Server{Labels: map[string]string{"slug": "blue-crab", "expires_at": "1777777777"}}
	target := SSHTarget{User: "crabbox", Host: "203.0.113.10", Port: "22", Key: "/tmp/key"}
	printKeepOnFailureSSHHint(&buf, cfg, "cbx_123", server, target)
	got := buf.String()
	for _, want := range []string{
		"keep-on-failure: kept lease=cbx_123",
		"ssh: crabbox ssh --provider aws --id blue-crab",
		"ssh-direct:",
		"stop: crabbox stop --provider aws blue-crab",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("hint missing %q in %q", want, got)
		}
	}
}

func TestStreamTailBufferBoundsLongPendingLine(t *testing.T) {
	tail := newStreamTailBuffer(2)
	chunk := strings.Repeat("a", failureTailLineBytes*3)
	if _, err := tail.Write([]byte(chunk)); err != nil {
		t.Fatal(err)
	}
	if len(tail.pending) > failureTailLineBytes+len("[truncated] ") {
		t.Fatalf("pending length=%d", len(tail.pending))
	}
	lines := tail.Lines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "[truncated] ") {
		t.Fatalf("unexpected lines: %#v", lines)
	}
	if _, err := tail.Write([]byte("\n" + strings.Repeat("b", failureTailLineBytes*2) + "\n")); err != nil {
		t.Fatal(err)
	}
	lines = tail.Lines()
	if len(lines) != 2 {
		t.Fatalf("lines=%d want 2", len(lines))
	}
	for _, line := range lines {
		if len(line) > failureTailLineBytes+len("[truncated] ") {
			t.Fatalf("line length=%d", len(line))
		}
	}
}

func TestApplyCapacityMarketFlag(t *testing.T) {
	fs := newFlagSet("test", io.Discard)
	market := fs.String("market", "spot", "")
	if err := parseFlags(fs, []string{"--market", "on-demand"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	if err := applyCapacityMarketFlag(&cfg, fs, *market); err != nil {
		t.Fatal(err)
	}
	if cfg.Capacity.Market != "on-demand" {
		t.Fatalf("market=%s want on-demand", cfg.Capacity.Market)
	}
	if !CapacityMarketExplicit(cfg) {
		t.Fatal("command-line market must retain explicit-selection provenance")
	}

	fs = newFlagSet("test", io.Discard)
	market = fs.String("market", "spot", "")
	if err := parseFlags(fs, []string{"--market", "reserved"}); err != nil {
		t.Fatal(err)
	}
	if err := applyCapacityMarketFlag(&cfg, fs, *market); err == nil {
		t.Fatal("expected invalid market failure")
	}
}

func TestAutoRouteClaimLeaseProvider(t *testing.T) {
	newFlags := func(t *testing.T, configured string, args ...string) (*flag.FlagSet, *string) {
		t.Helper()
		fs := newFlagSet("test", io.Discard)
		provider := fs.String("provider", configured, "")
		if err := parseFlags(fs, args); err != nil {
			t.Fatal(err)
		}
		return fs, provider
	}

	t.Run("exact id canonicalizes fixed AWS marker", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		const leaseID = "cbx_1257aaaa0001"
		if err := ClaimLeaseForRepoProvider(leaseID, "fixed", FixedAWSClaimProvider, "/repo", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, leaseID); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "aws" {
			t.Fatalf("provider=%q want aws", cfg.Provider)
		}
		if cfg.providerSelectionSource != providerSelectionLeaseContext {
			t.Fatalf("provider source=%q want %q", cfg.providerSelectionSource, providerSelectionLeaseContext)
		}
	})

	t.Run("exact id wins over slug collision", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		const leaseID = "cbx_1257aaaa0002"
		if err := ClaimLeaseForRepoProvider(leaseID, "exact-owner", "run-prepare-test", "/repo-a", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		if err := ClaimLeaseForRepoProvider("cbx_1257bbbb0002", leaseID, "local-container", "/repo-b", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, leaseID); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "run-prepare-test" {
			t.Fatalf("provider=%q want exact claim provider", cfg.Provider)
		}
	})

	t.Run("unique slug routes provider", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := ClaimLeaseForRepoProvider("cbx_1257aaaa0003", "Blue Lobster", "local-container", "/repo", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, "blue-lobster"); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "local-container" {
			t.Fatalf("provider=%q want local-container", cfg.Provider)
		}
		if cfg.providerSelectionSource != providerSelectionLeaseContext {
			t.Fatalf("provider source=%q want %q", cfg.providerSelectionSource, providerSelectionLeaseContext)
		}
	})

	t.Run("duplicate slug within one provider defers scope resolution", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for _, leaseID := range []string{"cbx_1257aaaa0007", "cbx_1257bbbb0007"} {
			if err := ClaimLeaseForRepoProviderScope(leaseID, "Scoped Slug", "local-container", leaseID, "/repo", time.Minute, false); err != nil {
				t.Fatal(err)
			}
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, "scoped-slug"); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "local-container" {
			t.Fatalf("provider=%q want local-container", cfg.Provider)
		}
	})

	t.Run("aliases of one provider do not create ambiguity", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for i, providerName := range []string{"external", "exec-provider"} {
			leaseID := fmt.Sprintf("cbx_1257eeee000%d", i)
			if err := ClaimLeaseForRepoProviderScope(leaseID, "External Alias", providerName, leaseID, "/repo", time.Minute, false); err != nil {
				t.Fatal(err)
			}
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, "external-alias"); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "external" {
			t.Fatalf("provider=%q want external", cfg.Provider)
		}
	})

	t.Run("ambiguous slug fails with guidance", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := ClaimLeaseForRepoProvider("cbx_1257aaaa0004", "Shared Slug", "local-container", "/repo-a", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		if err := ClaimLeaseForRepoProvider("cbx_1257bbbb0004", "Shared Slug", "run-prepare-test", "/repo-b", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		err := autoRouteClaimLeaseProvider(&cfg, fs, "shared-slug")
		if err == nil || !strings.Contains(err.Error(), "canonical lease id") || !strings.Contains(err.Error(), "--provider") {
			t.Fatalf("err=%v, want ambiguity guidance", err)
		}
	})

	t.Run("explicit provider remains authoritative", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		const leaseID = "cbx_1257aaaa0005"
		if err := ClaimLeaseForRepoProvider(leaseID, "explicit", "local-container", "/repo", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner", "--provider", "run-prepare-test")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, leaseID); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "run-prepare-test" {
			t.Fatalf("provider=%q want explicit provider", cfg.Provider)
		}
	})

	t.Run("legacy claim without provider preserves configured provider", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		const leaseID = "cbx_1257aaaa0006"
		if err := claimLeaseForRepo(leaseID, "legacy", "/repo", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, leaseID); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "hetzner" {
			t.Fatalf("provider=%q want configured provider", cfg.Provider)
		}
	})

	t.Run("provider-empty slug preserves configured provider", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if err := claimLeaseForRepo("cbx_1257aaaa0008", "Legacy Slug", "/repo", time.Minute, false); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, "legacy-slug"); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "hetzner" {
			t.Fatalf("provider=%q want configured provider", cfg.Provider)
		}
	})

	t.Run("missing identifier preserves configured provider", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, "missing-slug"); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "hetzner" {
			t.Fatalf("provider=%q want configured provider", cfg.Provider)
		}
	})

	t.Run("empty identifier preserves configured provider", func(t *testing.T) {
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, ""); err != nil {
			t.Fatal(err)
		}
		if cfg.Provider != "hetzner" {
			t.Fatalf("provider=%q want configured provider", cfg.Provider)
		}
	})

	t.Run("malformed exact claim fails", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		const leaseID = "cbx_1257aaaa0009"
		path, err := leaseClaimPath(leaseID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, leaseID); err == nil || !strings.Contains(err.Error(), "parse claim") {
			t.Fatalf("err=%v, want malformed exact claim failure", err)
		}
	})

	t.Run("malformed claim directory entry fails slug routing", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path, err := leaseClaimPath("cbx_1257aaaa0010")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		fs, provider := newFlags(t, "hetzner")
		cfg := Config{Provider: *provider}
		if err := autoRouteClaimLeaseProvider(&cfg, fs, "some-slug"); err == nil || !strings.Contains(err.Error(), "parse claim") {
			t.Fatalf("err=%v, want malformed claim directory failure", err)
		}
	})
}

func TestApplyLeaseCreateFlagsForExistingAWSMacOSLeaseDefaultsOnDemand(t *testing.T) {
	fs := newFlagSet("test", io.Discard)
	values := registerLeaseCreateFlags(fs, defaultConfig())
	if err := parseFlags(fs, []string{"--provider", "aws", "--target", "macos"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Coordinator = "https://broker.example.test"
	if err := applyLeaseCreateFlagsForLease(&cfg, fs, values, "cbx_123"); err != nil {
		t.Fatal(err)
	}
	if cfg.Capacity.Market != "on-demand" {
		t.Fatalf("market=%s want on-demand", cfg.Capacity.Market)
	}
}

func TestApplyLeaseCreateFlagsForExistingAWSMacOSLeaseRejectsExplicitSpot(t *testing.T) {
	fs := newFlagSet("test", io.Discard)
	values := registerLeaseCreateFlags(fs, defaultConfig())
	if err := parseFlags(fs, []string{"--provider", "aws", "--target", "macos", "--market", "spot"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Coordinator = "https://broker.example.test"
	err := applyLeaseCreateFlagsForLease(&cfg, fs, values, "cbx_123")
	if err == nil || !strings.Contains(err.Error(), "requires --market on-demand") {
		t.Fatalf("err=%v, want explicit spot rejection", err)
	}
}

func TestApplyServerTypeFlagOverridesUsesTargetAwareAWSDefaults(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "macos",
			args: []string{"--provider", "aws", "--target", "macos", "--class", "standard"},
			want: "mac2.metal",
		},
		{
			name: "windows",
			args: []string{"--provider", "aws", "--target", "windows", "--class", "standard"},
			want: "m7i.large",
		},
		{
			name: "windows wsl2",
			args: []string{"--provider", "aws", "--target", "windows", "--windows-mode", "wsl2", "--class", "standard"},
			want: "m8i.large",
		},
		{
			name: "windows mode only",
			args: []string{"--windows-mode", "wsl2"},
			want: "m8i.4xlarge",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Provider:    "aws",
				TargetOS:    targetWindows,
				WindowsMode: windowsModeNormal,
				Class:       "beast",
				ServerType:  "c7a.48xlarge",
				WorkRoot:    defaultWindowsWorkRoot,
			}
			fs := newFlagSet("test", io.Discard)
			provider := fs.String("provider", cfg.Provider, "")
			class := fs.String("class", cfg.Class, "")
			serverType := fs.String("type", "", "")
			targetFlags := registerTargetFlags(fs, cfg)
			if err := parseFlags(fs, tt.args); err != nil {
				t.Fatal(err)
			}
			cfg.Provider = *provider
			cfg.Class = *class
			if err := applyTargetFlagOverrides(&cfg, fs, targetFlags); err != nil {
				t.Fatal(err)
			}
			applyServerTypeFlagOverrides(&cfg, fs, *serverType)
			if cfg.ServerType != tt.want {
				t.Fatalf("serverType=%q want %q", cfg.ServerType, tt.want)
			}
			if cfg.WindowsMode == windowsModeWSL2 && cfg.WorkRoot != defaultPOSIXWorkRoot {
				t.Fatalf("workRoot=%q want %q", cfg.WorkRoot, defaultPOSIXWorkRoot)
			}
			if cfg.ServerTypeExplicit {
				t.Fatal("ServerTypeExplicit=true, want false")
			}
		})
	}
}

func TestApplyTargetFlagOverridesRefreshesDefaultWorkRoot(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		args []string
		want string
	}{
		{
			name: "native windows to wsl2",
			cfg: Config{
				TargetOS:    targetWindows,
				WindowsMode: windowsModeNormal,
				WorkRoot:    defaultWindowsWorkRoot,
			},
			args: []string{"--windows-mode", "wsl2"},
			want: defaultPOSIXWorkRoot,
		},
		{
			name: "wsl2 to native windows",
			cfg: Config{
				TargetOS:    targetWindows,
				WindowsMode: windowsModeWSL2,
				WorkRoot:    defaultPOSIXWorkRoot,
			},
			args: []string{"--windows-mode", "normal"},
			want: defaultWindowsWorkRoot,
		},
		{
			name: "custom root is preserved",
			cfg: Config{
				TargetOS:    targetWindows,
				WindowsMode: windowsModeNormal,
				WorkRoot:    `/custom/root`,
			},
			args: []string{"--windows-mode", "wsl2"},
			want: `/custom/root`,
		},
		{
			name: "linux to macos",
			cfg: Config{
				Provider:    "aws",
				TargetOS:    targetLinux,
				WindowsMode: windowsModeNormal,
				SSHUser:     baseConfig().SSHUser,
				WorkRoot:    defaultPOSIXWorkRoot,
			},
			args: []string{"--target", "macos"},
			want: defaultMacOSWorkRoot,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := newFlagSet("test", io.Discard)
			targetFlags := registerTargetFlags(fs, tt.cfg)
			if err := parseFlags(fs, tt.args); err != nil {
				t.Fatal(err)
			}
			cfg := tt.cfg
			if err := applyTargetFlagOverrides(&cfg, fs, targetFlags); err != nil {
				t.Fatal(err)
			}
			if cfg.WorkRoot != tt.want {
				t.Fatalf("workRoot=%q want %q", cfg.WorkRoot, tt.want)
			}
		})
	}
}

func TestApplyServerTypeFlagOverridesPreservesExplicitType(t *testing.T) {
	cfg := Config{
		Provider:    "aws",
		TargetOS:    targetLinux,
		WindowsMode: windowsModeNormal,
		Class:       "beast",
		ServerType:  "c7a.48xlarge",
	}
	fs := newFlagSet("test", io.Discard)
	provider := fs.String("provider", cfg.Provider, "")
	class := fs.String("class", cfg.Class, "")
	serverType := fs.String("type", "", "")
	targetFlags := registerTargetFlags(fs, cfg)
	if err := parseFlags(fs, []string{"--provider", "aws", "--target", "macos", "--class", "standard", "--type", "mac1.metal"}); err != nil {
		t.Fatal(err)
	}
	cfg.Provider = *provider
	cfg.Class = *class
	if err := applyTargetFlagOverrides(&cfg, fs, targetFlags); err != nil {
		t.Fatal(err)
	}
	applyServerTypeFlagOverrides(&cfg, fs, *serverType)
	if cfg.ServerType != "mac1.metal" {
		t.Fatalf("serverType=%q want mac1.metal", cfg.ServerType)
	}
	if !cfg.ServerTypeExplicit {
		t.Fatal("ServerTypeExplicit=false, want true")
	}
}

func TestCommandNeedsHydrationHint(t *testing.T) {
	if !commandNeedsHydrationHint([]string{"env NODE_OPTIONS=--max-old-space-size=4096 pnpm test"}, true) {
		t.Fatal("expected shell pnpm command to need hydration hint")
	}
	if !commandNeedsHydrationHint([]string{"pnpm", "test:docs"}, false) {
		t.Fatal("expected pnpm docs command to need hydration hint")
	}
	if !commandNeedsHydrationHint([]string{"node", "scripts/check.mjs"}, false) {
		t.Fatal("expected node script command to need hydration hint")
	}
	if commandNeedsHydrationHint([]string{"go", "test", "./..."}, false) {
		t.Fatal("go test should not need hydration hint")
	}
}

func TestShouldAutoHydrateActions(t *testing.T) {
	cfg := defaultConfig()
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	if !shouldAutoHydrateActions(cfg, false, false, FreshPRSpec{}, false) {
		t.Fatal("configured workflow should auto-hydrate normal runs")
	}
	if shouldAutoHydrateActions(cfg, true, false, FreshPRSpec{}, false) {
		t.Fatal("--no-hydrate should disable auto hydration")
	}
	if shouldAutoHydrateActions(cfg, false, true, FreshPRSpec{}, false) {
		t.Fatal("--no-sync should disable auto hydration")
	}
	if shouldAutoHydrateActions(cfg, false, false, FreshPRSpec{Owner: "example-org", Repo: "my-app", Number: 1}, false) {
		t.Fatal("--fresh-pr should disable auto hydration")
	}
	if shouldAutoHydrateActions(cfg, false, false, FreshPRSpec{}, true) {
		t.Fatal("--sync-only should disable auto hydration")
	}
	cfg.Actions.Workflow = ""
	if shouldAutoHydrateActions(cfg, false, false, FreshPRSpec{}, false) {
		t.Fatal("missing workflow should disable auto hydration")
	}
}

func TestCommandRuntimePreflightToolsFocusesEntrypoint(t *testing.T) {
	if got := strings.Join(commandRuntimePreflightTools([]string{"env CI=1 pnpm test"}, true), ","); got != "pnpm" {
		t.Fatalf("tools=%q want pnpm", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"env -u NODE_OPTIONS pnpm test"}, true), ","); got != "pnpm" {
		t.Fatalf("tools=%q want pnpm through env -u", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"env", "--unset=NODE_OPTIONS", "pnpm", "test"}, false), ","); got != "pnpm" {
		t.Fatalf("tools=%q want pnpm through env --unset", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"/usr/bin/env", "pnpm", "test"}, false), ","); got != "pnpm" {
		t.Fatalf("tools=%q want pnpm through /usr/bin/env", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"/opt/node/bin/pnpm", "test"}, false), ","); got != "/opt/node/bin/pnpm" {
		t.Fatalf("tools=%q want explicit pnpm path", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"./scripts/pnpm", "test"}, false), ","); got != "" {
		t.Fatalf("repo-relative wrapper should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"env PATH=/opt/node/bin:$PATH pnpm test"}, true), ","); got != "" {
		t.Fatalf("custom PATH command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"export PATH=/opt/node/bin:$PATH; pnpm test"}, true), ","); got != "" {
		t.Fatalf("export PATH setup should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"bash", "-lc", "source ~/.nvm/nvm.sh && pnpm test"}, false), ","); got != "" {
		t.Fatalf("bash setup wrapper should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"powershell -NoProfile -Command \"$env:Path = 'C:\\node;' + $env:Path; node -v\""}, true), ","); got != "" {
		t.Fatalf("PowerShell wrapper should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"pwsh.exe", "-NoProfile", "-Command", "$env:Path = 'C:\\node;' + $env:Path; pnpm test"}, false), ","); got != "" {
		t.Fatalf("pwsh wrapper should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"sudo apt-get update && sudo apt-get install -y nodejs npm && npm test"}, true), ","); got != "" {
		t.Fatalf("sudo runtime setup command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"corepack enable && pnpm install"}, true), ","); got != "" {
		t.Fatalf("corepack setup command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"npm install -g pnpm && pnpm test"}, true), ","); got != "" {
		t.Fatalf("npm global setup command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"cd web && pnpm test"}, true), ","); got != "pnpm" {
		t.Fatalf("shell cd prefix should still preflight pnpm, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"echo starting; pnpm install"}, true), ","); got != "pnpm" {
		t.Fatalf("shell echo prefix should still preflight pnpm, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{`echo "ok&&pnpm"`}, true), ","); got != "" {
		t.Fatalf("quoted shell separator should not expose pnpm preflight, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"echo 'ok; pnpm'"}, true), ","); got != "" {
		t.Fatalf("quoted semicolon should not expose pnpm preflight, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"node --version && pnpm test"}, true), ","); got != "node,pnpm" {
		t.Fatalf("multi-segment JS command should preflight node and pnpm, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"pnpm test && bash scripts/post.sh"}, true), ","); got != "pnpm" {
		t.Fatalf("later setup wrapper should not erase earlier pnpm preflight, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"pnpm test && curl -fsSL https://example.invalid/setup.sh | bash"}, true), ","); got != "pnpm" {
		t.Fatalf("later installer command should not erase earlier pnpm preflight, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"sudo", "-E", "pnpm", "test"}, false), ","); got != "pnpm" {
		t.Fatalf("sudo JS command should preflight pnpm, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"sudo", "env", "CI=1", "pnpm", "test"}, false), ","); got != "pnpm" {
		t.Fatalf("sudo env JS command should preflight pnpm, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"sudo", "CI=1", "pnpm", "test"}, false), ","); got != "pnpm" {
		t.Fatalf("sudo assignment JS command should preflight pnpm, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"apt-get update && apt-get install -y nodejs npm && npm test"}, true), ","); got != "" {
		t.Fatalf("runtime setup command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"pnpm --version || npm --version"}, true), ","); got != "" {
		t.Fatalf("shell fallback command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"pnpm --version||npm --version"}, true), ","); got != "" {
		t.Fatalf("compact shell fallback command should not be preflight-blocked, got %q", got)
	}
	if got := strings.Join(commandRuntimePreflightTools([]string{"pnpm", "--version", "||", "npm", "--version"}, false), ","); got != "" {
		t.Fatalf("argv fallback command should not be preflight-blocked, got %q", got)
	}
}

func TestRunEnvProvidesPathHandlesWindowsCasing(t *testing.T) {
	if !runEnvProvidesPath(map[string]string{"PATH": "/opt/node/bin"}, SSHTarget{TargetOS: targetLinux}) {
		t.Fatal("POSIX PATH should skip runtime preflight")
	}
	if runEnvProvidesPath(map[string]string{"Path": "/opt/node/bin"}, SSHTarget{TargetOS: targetLinux}) {
		t.Fatal("POSIX Path should not skip runtime preflight")
	}
	if !runEnvProvidesPath(map[string]string{"Path": `C:\node`}, SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}) {
		t.Fatal("native Windows Path should skip runtime preflight")
	}
}

func TestRemoteMissingToolsCommandUsesLoginShell(t *testing.T) {
	got := remoteMissingToolsCommand([]string{"pnpm"})
	if !strings.Contains(got, "exec bash -lc ") {
		t.Fatalf("command=%q want Bash-present login branch", got)
	}
	if !strings.Contains(got, "command -v") {
		t.Fatalf("command=%q want command -v probe", got)
	}
	if !strings.Contains(got, missingRemoteToolPrefix) {
		t.Fatalf("command=%q want missing tool sentinel", got)
	}
	if runtime.GOOS == "windows" {
		return
	}
	home, tools := t.TempDir(), t.TempDir()
	tool := filepath.Join(tools, "fixture-tool")
	mustWriteTestFile(t, tool, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(tool, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWriteTestFile(t, filepath.Join(home, ".bash_profile"), "export PATH="+shellQuote(tools)+"\n")
	for _, bashPresent := range []bool{true, false} {
		path := os.Getenv("PATH")
		if !bashPresent {
			path = tools
		}
		cmd := exec.Command("/bin/sh", "-c", remoteMissingToolsCommand([]string{"fixture-tool", "fixture-missing"}))
		cmd.Env = []string{"HOME=" + home, "PATH=" + path, "BASH_ENV=" + os.DevNull, "ENV=" + os.DevNull}
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != missingRemoteToolPrefix+"fixture-missing\n" {
			t.Fatalf("bash=%t missing-tool output=%q err=%v", bashPresent, out, err)
		}
	}
}

func TestParseMissingRemoteToolsOutputIgnoresShellNoise(t *testing.T) {
	got := strings.Join(parseMissingRemoteToolsOutput("Welcome\n"+missingRemoteToolPrefix+"pnpm\nwarning\n"+missingRemoteToolPrefix+"pnpm\n"), ",")
	if got != "pnpm" {
		t.Fatalf("missing=%q want pnpm", got)
	}
}

func TestRawJSRuntimeMissingErrorMessage(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	err := rawJSRuntimeMissingError(cfg, []string{"pnpm"}, []string{"pnpm", "test:docs"}, false, "crabbox actions hydrate --id cbx_123 --provider aws")
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 {
		t.Fatalf("error=%v, want exit 5", err)
	}
	for _, want := range []string{
		"remote raw workspace missing JS runtime tool(s): pnpm",
		"command starts with \"pnpm\"",
		"hydrate first: crabbox actions hydrate --id cbx_123 --provider aws",
		"include Node/Corepack/package-manager setup",
		"provider/image with the JS toolchain",
	} {
		if !strings.Contains(exitErr.Message, want) {
			t.Fatalf("message missing %q in %q", want, exitErr.Message)
		}
	}
}

func TestRawJSRuntimeHydrateSuggestionAvoidsReleasedLease(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	target := SSHTarget{TargetOS: targetLinux}
	got := rawJSRuntimeHydrateSuggestion(cfg, target, "cbx_released", true, false, false)
	if strings.Contains(got, "cbx_released") || !strings.Contains(got, "--keep") {
		t.Fatalf("suggestion=%q should not target released lease", got)
	}
	got = rawJSRuntimeHydrateSuggestion(cfg, target, "cbx_kept", true, true, false)
	if !strings.Contains(got, "cbx_kept") {
		t.Fatalf("suggestion=%q should target kept lease", got)
	}
}

func TestPrintCommandNotFoundHint(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	var out bytes.Buffer
	printCommandNotFoundHint(&out, cfg, SSHTarget{TargetOS: targetLinux}, "cbx_123", []string{"pnpm", "test"}, false, 127, false, "crabbox actions hydrate --id cbx_123 --provider aws")
	got := out.String()
	for _, want := range []string{"exit 127", "pnpm", "crabbox actions hydrate --id cbx_123"} {
		if !strings.Contains(got, want) {
			t.Fatalf("hint missing %q in %q", want, got)
		}
	}
}

func TestPrintCommandNotFoundHintAvoidsReleasedLease(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	var out bytes.Buffer
	suggestion := rawJSRuntimeHydrateSuggestion(cfg, SSHTarget{TargetOS: targetLinux}, "cbx_released", true, false, false)
	printCommandNotFoundHint(&out, cfg, SSHTarget{TargetOS: targetLinux}, "cbx_released", []string{"pnpm", "test"}, false, 127, false, suggestion)
	got := out.String()
	if strings.Contains(got, "cbx_released") || !strings.Contains(got, "--keep") {
		t.Fatalf("hint should avoid released lease and suggest --keep, got %q", got)
	}
}

func TestRecordRunFailureCapturesShadowedReturnErrors(t *testing.T) {
	var recorded error
	func() {
		if err := errors.New("sync failed"); err != nil {
			_ = recordRunFailure(&recorded, err)
			return
		}
	}()
	if recorded == nil || recorded.Error() != "sync failed" {
		t.Fatalf("recorded=%v", recorded)
	}
	_ = recordRunFailure(&recorded, nil)
	if recorded == nil || recorded.Error() != "sync failed" {
		t.Fatalf("nil failure should not clear recorded error, got %v", recorded)
	}
}

func TestLocalContainerDockerSocketSyncUsesResolvedLabels(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "local-container"
	server := Server{
		Provider: "local-container",
		Labels:   map[string]string{"docker_socket": "1"},
	}
	if !localContainerDockerSocketSync(cfg, server) {
		t.Fatal("socket-enabled resolved lease should sync without preserving mtimes")
	}
	server.Labels["docker_socket"] = "0"
	cfg.LocalContainer.DockerSocket = true
	if !localContainerDockerSocketSync(cfg, server) {
		t.Fatal("socket-enabled config should sync without preserving mtimes")
	}
	cfg.Provider = "aws"
	server.Provider = "aws"
	if localContainerDockerSocketSync(cfg, server) {
		t.Fatal("non-local-container provider should preserve normal rsync defaults")
	}
}

func TestApplyResolvedServerConfigRestoresLocalContainerSocketConfig(t *testing.T) {
	cfg := defaultConfig()
	server := Server{
		Provider: "local-container",
		Labels: map[string]string{
			"docker_socket": "1",
			"work_root":     "/tmp/crabbox-local-container-work",
		},
	}
	applyResolvedServerConfig(&cfg, server)
	if cfg.Provider != "local-container" || !cfg.LocalContainer.DockerSocket {
		t.Fatalf("local-container socket labels not restored: provider=%s local=%#v", cfg.Provider, cfg.LocalContainer)
	}
	if cfg.WorkRoot != server.Labels["work_root"] || cfg.LocalContainer.WorkRoot != server.Labels["work_root"] {
		t.Fatalf("work roots not restored: workRoot=%q local=%q", cfg.WorkRoot, cfg.LocalContainer.WorkRoot)
	}
	if !localContainerDockerSocketConfig(cfg) {
		t.Fatal("restored socket config should use no-times sync")
	}
}

func TestApplyResolvedServerConfigRestoresTargetAndWorkRoot(t *testing.T) {
	tests := []struct {
		name        string
		targetOS    string
		windowsMode string
		workRoot    string
	}{
		{name: "custom Windows root", targetOS: targetWindows, windowsMode: windowsModeWSL2, workRoot: `D:\crabbox`},
		{name: "POSIX default on macOS", targetOS: targetMacOS, windowsMode: windowsModeNormal, workRoot: defaultPOSIXWorkRoot},
		{name: "macOS default on Linux", targetOS: targetLinux, windowsMode: windowsModeNormal, workRoot: defaultMacOSWorkRoot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			server := Server{Labels: map[string]string{
				"target":       tt.targetOS,
				"windows_mode": tt.windowsMode,
				"work_root":    tt.workRoot,
			}}

			applyResolvedServerConfig(&cfg, server)

			if cfg.TargetOS != tt.targetOS || cfg.WindowsMode != tt.windowsMode || cfg.WorkRoot != tt.workRoot {
				t.Fatalf("resolved config=%#v", cfg)
			}
		})
	}
}

func TestApplyResolvedLeaseConfigPreservesServerPlatformDefaultWorkRoot(t *testing.T) {
	cfg := defaultConfig()
	target := SSHTarget{TargetOS: targetLinux, User: cfg.SSHUser}
	server := Server{Labels: map[string]string{
		"target":    targetMacOS,
		"work_root": defaultPOSIXWorkRoot,
	}}

	applyResolvedLeaseConfig(&cfg, server, &target)

	if cfg.TargetOS != targetMacOS || cfg.WorkRoot != defaultPOSIXWorkRoot {
		t.Fatalf("resolved config=%#v", cfg)
	}
	if target.TargetOS != targetMacOS {
		t.Fatalf("resolved target=%#v", target)
	}
}

func TestApplyResolvedLeaseConfigPrefersStoredLabelsAndUpdatesTarget(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	target := SSHTarget{TargetOS: targetLinux, User: cfg.SSHUser}
	server := Server{Labels: map[string]string{
		"target":       targetWindows,
		"windows_mode": windowsModeWSL2,
		"work_root":    "/work/crabbox",
	}}

	applyResolvedLeaseConfig(&cfg, server, &target)

	if cfg.TargetOS != targetWindows || cfg.WindowsMode != windowsModeWSL2 || cfg.WorkRoot != "/work/crabbox" || cfg.SSHUser != "Administrator" {
		t.Fatalf("resolved config=%#v", cfg)
	}
	if target.TargetOS != targetWindows || target.WindowsMode != windowsModeWSL2 || target.User != "Administrator" {
		t.Fatalf("resolved target=%#v", target)
	}
}

func TestApplyResolvedLeaseConfigRefreshesProviderReadinessForRecordedPlatform(t *testing.T) {
	linuxGate := func(t *testing.T, readyCheck string) {
		t.Helper()
		if !strings.Contains(readyCheck, "cloud-init status --wait") {
			t.Fatalf("ready check=%q, want the provider Linux bootstrap gate", readyCheck)
		}
	}
	for _, test := range []struct {
		name            string
		configTargetOS  string
		configMode      string
		labels          map[string]string
		wantReadyCheck  func(*testing.T, string)
		wantProbeNative bool
	}{
		{
			name:           "Linux defaults resolve a native Windows lease",
			configTargetOS: targetLinux,
			labels:         map[string]string{"target": targetWindows, "windows_mode": windowsModeNormal},
			wantReadyCheck: func(t *testing.T, readyCheck string) {
				t.Helper()
				if readyCheck != "" {
					t.Fatalf("ready check=%q, want the platform default for native Windows", readyCheck)
				}
			},
			wantProbeNative: true,
		},
		{
			name:           "Linux defaults resolve a WSL2 lease",
			configTargetOS: targetLinux,
			labels:         map[string]string{"target": targetWindows, "windows_mode": windowsModeWSL2},
			wantReadyCheck: func(t *testing.T, readyCheck string) {
				t.Helper()
				if readyCheck != "" {
					t.Fatalf("ready check=%q, want the platform default for WSL2", readyCheck)
				}
			},
		},
		{
			name:           "Linux defaults resolve a Linux lease",
			configTargetOS: targetLinux,
			labels:         map[string]string{"target": targetLinux},
			wantReadyCheck: linuxGate,
		},
		{
			name:           "Windows defaults resolve a Linux lease",
			configTargetOS: targetWindows,
			configMode:     windowsModeNormal,
			labels:         map[string]string{"target": targetLinux},
			wantReadyCheck: linuxGate,
		},
		{
			name:           "Linux defaults resolve a macOS lease",
			configTargetOS: targetLinux,
			labels:         map[string]string{"target": targetMacOS},
			wantReadyCheck: func(t *testing.T, readyCheck string) {
				t.Helper()
				if readyCheck != "" {
					t.Fatalf("ready check=%q, want the platform default for macOS", readyCheck)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Provider = "aws"
			cfg.TargetOS = test.configTargetOS
			cfg.WindowsMode = test.configMode
			normalizeTargetConfig(&cfg)
			target := sshTargetForLease(cfg, "203.0.113.5", "", "")
			if test.configTargetOS == targetLinux {
				linuxGate(t, target.ReadyCheck)
			} else if target.ReadyCheck != "" {
				t.Fatalf("initial ready check=%q, want platform default", target.ReadyCheck)
			}

			applyResolvedLeaseConfig(&cfg, Server{Labels: test.labels}, &target)

			if target.TargetOS != test.labels["target"] {
				t.Fatalf("resolved target=%#v, want platform from lease labels", target)
			}
			test.wantReadyCheck(t, target.ReadyCheck)
			command := sshReadyCommand(target)
			if strings.Contains(command, "cloud-init") && test.labels["target"] != targetLinux {
				t.Fatalf("readiness command=%q still carries the Linux bootstrap gate", command)
			}
			if test.wantProbeNative && command != sshReadyCommand(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}) {
				t.Fatalf("readiness command=%q, want the native Windows readiness probe", command)
			}
		})
	}
}

func TestApplyResolvedLeaseConfigKeepsCustomReadinessAcrossPlatformChange(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	target := sshTargetForLease(cfg, "203.0.113.5", "", "")
	target.ReadyCheck = "test -f /opt/custom-ready"

	applyResolvedLeaseConfig(&cfg, Server{Labels: map[string]string{"target": targetWindows, "windows_mode": windowsModeNormal}}, &target)

	if target.TargetOS != targetWindows || target.ReadyCheck != "test -f /opt/custom-ready" {
		t.Fatalf("resolved target=%#v, want the custom readiness command preserved", target)
	}
}

func TestApplyResolvedLeaseConfigKeepsReadinessWhenPlatformUnchanged(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	target := sshTargetForLease(cfg, "203.0.113.5", "", "")
	before := target.ReadyCheck
	if !strings.Contains(before, "cloud-init status --wait") {
		t.Fatalf("initial ready check=%q, want the provider Linux bootstrap gate", before)
	}

	applyResolvedLeaseConfig(&cfg, Server{Labels: map[string]string{"work_root": "/srv/crabbox"}}, &target)

	if target.ReadyCheck != before || cfg.WorkRoot != "/srv/crabbox" {
		t.Fatalf("resolved target=%#v config work root=%q, want unchanged readiness", target, cfg.WorkRoot)
	}
}

func TestApplyResolvedLeaseConfigPreservesProviderTargetUser(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	target := SSHTarget{TargetOS: targetLinux, User: "image-admin"}
	server := Server{Labels: map[string]string{
		"target":       targetWindows,
		"windows_mode": windowsModeWSL2,
	}}

	applyResolvedLeaseConfig(&cfg, server, &target)

	if target.User != "image-admin" {
		t.Fatalf("resolved target user=%q, want provider user", target.User)
	}
}

func TestTypedReadyPoolRunRejectsProviderBeforeBackendLoad(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, ".crabbox.yaml")
	if err := os.WriteFile(configPath, []byte("provider: gcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(dir, "identity.json")
	identity, err := json.Marshal(testReadyPoolIdentity(t, "", "", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identityPath, identity, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("CRABBOX_CONFIG", configPath)

	err = (App{Stdout: io.Discard, Stderr: io.Discard}).Run(context.Background(), []string{
		"run", "--pool", "builders", "--pool-identity-file", identityPath, "--", "true",
	})
	if err == nil || !strings.Contains(err.Error(), "configured typed ready-pool provider") {
		t.Fatalf("error=%v", err)
	}
}

func TestLoadRunConfigBindsReadyPoolIdentityBeforeProviderDefaults(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, ".crabbox.yaml"))

	defaults := defaultConfig()
	if defaults.Provider != "hetzner" {
		t.Fatalf("compiled provider=%q, want hetzner", defaults.Provider)
	}
	fs := newFlagSet("run", io.Discard)
	flags := registerRunFlags(fs, defaults, ordinaryLeaseCreateFlagRegistrationOptions())
	if err := parseFlags(fs, []string{"--pool", "builders"}); err != nil {
		t.Fatal(err)
	}
	identity := testReadyPoolIdentity(t, "", "", "", "")
	cfg, err := loadRunConfig(fs, flags, leaseFlagTarget{}, false, &identity)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "aws" || cfg.providerSelectionSource != providerSelectionLeaseContext || *flags.Lease.Provider != "aws" {
		t.Fatalf("provider binding cfg=%q source=%q flag=%q", cfg.Provider, cfg.providerSelectionSource, *flags.Lease.Provider)
	}
	if cfg.ServerType == defaults.ServerType || cfg.ServerType != serverTypeForConfig(cfg) {
		t.Fatalf("server type=%q, compiled hetzner=%q, projected aws=%q", cfg.ServerType, defaults.ServerType, serverTypeForConfig(cfg))
	}
}

func TestRunDirectorySourcePreAcquire(t *testing.T) {
	for _, tc := range []struct {
		name, config, diagnostic string
		args                     []string
		code                     int
	}{
		{name: "missing include", config: "sync: {source: directory}", diagnostic: "nonempty sync.include", code: 2},
		{name: "unknown source", config: "sync: {source: other}", diagnostic: "sync.source", code: 2},
		{name: "size", config: "sync: {source: directory, include: [README.txt], failBytes: 2}", diagnostic: "sync", code: 6},
		{name: "overlay", config: "sync: {source: directory, include: [README.txt], gitOverlay: true}", diagnostic: "gitOverlay", code: 2},
		{name: "base ref", config: "sync: {source: directory, include: [README.txt], baseRef: main}", diagnostic: "baseRef", code: 2},
		{name: "fresh PR", config: "sync: {source: directory, include: [README.txt]}", args: []string{"--fresh-pr", "1"}, diagnostic: "--fresh-pr", code: 2},
		{name: "local patch", config: "sync: {source: directory, include: [README.txt]}", args: []string{"--apply-local-patch"}, diagnostic: "--apply-local-patch", code: 2},
		{name: "Actions", config: "sync: {source: directory, include: [README.txt]}\nactions: {workflow: ci.yml}", diagnostic: "Actions hydration", code: 2},
		{name: "native Windows", config: "sync: {source: directory, include: [README.txt]}", args: []string{"--target", "windows"}, diagnostic: "native-Windows", code: 2},
		{name: "delegated", config: "sync: {source: directory, include: [README.txt]}", args: []string{"--provider", "module-runtime-test"}, diagnostic: "ordinary SSH lease", code: 2},
		{name: "SSH without manifest sync", config: "sync: {source: directory, include: [README.txt]}", args: []string{"--provider", claimRoutingUnusableProvider}, diagnostic: "ordinary SSH lease provider with crabbox-sync is required", code: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("TMPDIR", t.TempDir())
			writeFile(t, filepath.Join(root, "README.txt"), "ordinary readme\n")
			config := filepath.Join(t.TempDir(), "config.yaml")
			writeFile(t, config, tc.config+"\n")
			t.Setenv("CRABBOX_CONFIG", config)
			calls := 0
			runEnvProfileTestAcquireHook = func(AcquireRequest) { calls++ }
			t.Cleanup(func() { runEnvProfileTestAcquireHook = nil })
			args := append([]string{"--provider", "run-env-profile-test"}, tc.args...)
			args = append(args, "--", "true")
			var out, stderr bytes.Buffer
			err := (App{Stdout: &out, Stderr: &stderr}).runCommand(context.Background(), args)
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != tc.code || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("error=%v want=%d/%s stderr=%s", err, tc.code, tc.diagnostic, &stderr)
			}
			if calls != 0 {
				t.Fatalf("Acquire calls=%d", calls)
			}
		})
	}
}

func TestRunDirectorySourceNoSyncDoesNotEnumerate(t *testing.T) {
	clearConfigEnv(t)
	root := t.TempDir()
	t.Chdir(root)
	// If active enumeration ran, an in-source temporary root would reject it.
	t.Setenv("TMPDIR", root)
	config := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, config, "sync: {source: directory}\n")
	t.Setenv("CRABBOX_CONFIG", config)
	calls := 0
	runEnvProfileTestAcquireLease = func(AcquireRequest) (LeaseTarget, error) {
		calls++
		return LeaseTarget{}, Exit(9, "ordinary acquisition control")
	}
	t.Cleanup(func() { runEnvProfileTestAcquireLease = nil })
	var out, stderr bytes.Buffer
	err := (App{Stdout: &out, Stderr: &stderr}).runCommand(context.Background(), []string{"--provider", "run-env-profile-test", "--no-sync", "--", "true"})
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "ordinary acquisition control") {
		t.Fatalf("calls=%d error=%v stderr=%s", calls, err, &stderr)
	}
	matches, err := filepath.Glob(filepath.Join(root, "crabbox-directory-sync-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("metadata=%v err=%v", matches, err)
	}
}

func TestRunDirectorySourceActionsWorkspaceRejected(t *testing.T) {
	for _, tc := range []struct {
		name, response, diagnostic string
		code                       int
	}{
		{"owned workspace", "printf 'WORKSPACE=/work/prepared-actions\\n'", "Actions-owned workspace", 2},
		{"lookup error", "exit 1", "verify directory sync workspace", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("TMPDIR", t.TempDir())
			writeFile(t, filepath.Join(root, "README.txt"), "ordinary readme\n")
			config := filepath.Join(t.TempDir(), "config.yaml")
			writeFile(t, config, "sync: {source: directory, include: [README.txt]}\n")
			t.Setenv("CRABBOX_CONFIG", config)
			bin := t.TempDir()
			events := filepath.Join(t.TempDir(), "events")
			script := "#!/bin/sh\ncase \"$1\" in\n *'cat '*'.crabbox/actions/cbx_env_profile_test.env'*) printf 'marker\\n' >> " + shellQuote(events) + "; " + tc.response + "; exit 0 ;;\n *'invalid sync manifest length'*) printf 'unexpected-sync\\n' >> " + shellQuote(events) + " ;;\nesac\n/bin/cat >/dev/null || true\nexit 0\n"
			installWorkspaceOwnerAwareSSH(t, filepath.Join(bin, "ssh"), script)
			if err := os.WriteFile(filepath.Join(bin, "rsync"), []byte("#!/bin/sh\nprintf 'unexpected-sync\\n' >> "+shellQuote(events)+"\nexit 0\n"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
			t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
			releases := 0
			runEnvProfileTestReleaseHook = func() error { releases++; return nil }
			t.Cleanup(func() { runEnvProfileTestReleaseHook = nil })
			var out, stderr bytes.Buffer
			err := (App{Stdout: &out, Stderr: &stderr}).runCommand(context.Background(), []string{"--provider", "run-env-profile-test", "--", "true"})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != tc.code || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("error=%v stderr=%s", err, &stderr)
			}
			data, readErr := os.ReadFile(events)
			if readErr != nil || !bytes.Contains(data, []byte("marker\n")) || bytes.Contains(data, []byte("unexpected-sync")) {
				t.Fatalf("events=%q error=%v", data, readErr)
			}
			if releases != 1 {
				t.Fatalf("release calls=%d", releases)
			}
		})
	}
}

func TestStopIgnoresInactiveSyncSource(t *testing.T) {
	clearConfigEnv(t)
	root := t.TempDir()
	t.Chdir(root)
	config := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, config, "sync: {source: unsupported, gitOverlay: true, baseRef: unused}\n")
	t.Setenv("CRABBOX_CONFIG", config)
	bin := t.TempDir()
	installWorkspaceOwnerAwareSSH(t, filepath.Join(bin, "ssh"), "#!/bin/sh\n/bin/cat >/dev/null || true\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
	t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
	releases := 0
	runEnvProfileTestReleaseHook = func() error { releases++; return nil }
	t.Cleanup(func() { runEnvProfileTestReleaseHook = nil })
	var out, stderr bytes.Buffer
	err := (App{Stdout: &out, Stderr: &stderr}).stop(context.Background(), []string{"--provider", "run-env-profile-test", "--id", "cbx_env_profile_test"})
	if err != nil || releases != 1 {
		t.Fatalf("releases=%d error=%v stderr=%s", releases, err, &stderr)
	}
}

func TestRunDirectorySourcePreservesConfigRoot(t *testing.T) {
	clearConfigEnv(t)
	outer := t.TempDir()
	runGit(t, outer, "init")
	root := filepath.Join(outer, "inner")
	writeFile(t, filepath.Join(root, "README.txt"), "inner\n")
	t.Chdir(root)
	t.Setenv("TMPDIR", t.TempDir())
	config := filepath.Join(root, "crabbox.yaml")
	writeFile(t, config, "sync: {source: directory, include: [README.txt]}\n")
	t.Setenv("CRABBOX_CONFIG", config)
	before, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if before.credentialProvenance.repositoryRoot != canonicalRepositoryPath(outer) {
		t.Fatalf("configuration root=%q", before.credentialProvenance.repositoryRoot)
	}
	var configuredRoot, acquiredRoot string
	runEnvProfileTestConfigureHook = func(cfg Config) { configuredRoot = cfg.credentialProvenance.repositoryRoot }
	runEnvProfileTestAcquireLease = func(req AcquireRequest) (LeaseTarget, error) {
		acquiredRoot = req.Repo.Root
		return LeaseTarget{}, Exit(9, "ordinary acquisition control")
	}
	t.Cleanup(func() { runEnvProfileTestConfigureHook = nil; runEnvProfileTestAcquireLease = nil })
	var out, stderr bytes.Buffer
	err = (App{Stdout: &out, Stderr: &stderr}).runCommand(context.Background(), []string{"--provider", "run-env-profile-test", "--", "true"})
	if err == nil || !strings.Contains(err.Error(), "ordinary acquisition control") {
		t.Fatalf("error=%v stderr=%s", err, &stderr)
	}
	if configuredRoot != before.credentialProvenance.repositoryRoot || acquiredRoot != canonicalRepositoryPath(root) {
		t.Fatalf("configured root=%q acquired source=%q", configuredRoot, acquiredRoot)
	}
}

type fixedDelegatedRoutingProvider struct{ backend *fixedDelegatedRoutingBackend }

func (p fixedDelegatedRoutingProvider) Spec() ProviderSpec { return p.backend.Spec() }
func (fixedDelegatedRoutingProvider) RegisterFlags(*flag.FlagSet, Config) any {
	return noProviderFlags{}
}
func (fixedDelegatedRoutingProvider) ApplyFlags(*Config, *flag.FlagSet, any) error { return nil }
func (p fixedDelegatedRoutingProvider) Configure(Config, Runtime) (Backend, error) {
	return p.backend, nil
}

type fixedDelegatedRoutingBackend struct {
	runArchiveSyncPreflightTestBackend
	warmup       FixedWarmupRequest
	stop         FixedStopRequest
	acknowledged bool
}

func (*fixedDelegatedRoutingBackend) SupportsRequestedLeaseID() bool { return true }
func (b *fixedDelegatedRoutingBackend) WarmupFixed(_ context.Context, req FixedWarmupRequest) error {
	b.warmup = req
	if req.OnAcquired == nil {
		return errors.New("missing acquisition callback")
	}
	if err := req.OnAcquired(FixedAcquisitionReceipt{LeaseID: req.RequestedLeaseID, Slug: "fixed-route", Provider: b.Spec().Name, ResourceID: "claim-uid"}); err != nil {
		return err
	}
	b.acknowledged = true
	return nil
}
func (b *fixedDelegatedRoutingBackend) StopFixed(_ context.Context, req FixedStopRequest) error {
	b.stop = req
	return nil
}

func TestDelegatedFixedWarmupAndReleaseRouting(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if out, err := exec.Command("git", "init", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(config, []byte("network: public\ntailscale:\n  enabled: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRABBOX_CONFIG", config)
	const provider = "fixed-delegated-routing-fixture"
	b := &fixedDelegatedRoutingBackend{runArchiveSyncPreflightTestBackend: runArchiveSyncPreflightTestBackend{spec: ProviderSpec{Name: provider, Kind: ProviderKindDelegatedRun, Targets: []TargetSpec{{OS: targetLinux}}, Coordinator: CoordinatorNever}}}
	RegisterProvider(fixedDelegatedRoutingProvider{backend: b})
	t.Cleanup(func() { delete(providerRegistry, provider) })
	const id = "cbx_174200000020"
	a := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := a.warmup(t.Context(), []string{"--provider", provider, "--lease-id", id, "--slug", "fixed-route"}); err != nil {
		t.Fatal(err)
	}
	if b.warmup.RequestedLeaseID != id || !b.acknowledged {
		t.Fatal("fixed request or acknowledgment lost")
	}
	if err := a.stop(t.Context(), []string{"--provider", provider, "--id", id, "--expected-provider-lease-id", id, "--expected-provider-attempt-lease-id", id, "--expected-provider-slug", "fixed-route", "--expected-provider-resource-id", "claim-uid"}); err != nil {
		t.Fatal(err)
	}
	want := ProviderIdentityExpectation{LeaseID: id, AttemptLeaseID: id, Slug: "fixed-route", ResourceID: "claim-uid"}
	if b.stop.ID != id || b.stop.ExpectedProviderIdentity != want {
		t.Fatalf("release identity=%#v", b.stop)
	}
}

func TestRunClosesWorkspaceBeforeProviderRelease(t *testing.T) {
	dir, _ := setupLocalContainerRunSessionTest(t, "")
	logPath := installRecordingSSH(t, dir)
	runEnvProfileTestCloseBeforeRelease = true
	runEnvProfileTestPreservesSSHWorkspace = true
	t.Cleanup(func() { runEnvProfileTestCloseBeforeRelease = false; runEnvProfileTestPreservesSSHWorkspace = false })
	released := false
	runEnvProfileTestReleaseHook = func() error {
		data, err := os.ReadFile(logPath)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), "protocol_action='release'") {
			return errors.New("provider release ran before workspace authority closed")
		}
		released = true
		return nil
	}
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(context.Background(), []string{"--provider", "run-env-profile-test", "--no-sync", "--no-hydrate", "--", "true"})
	if err != nil || !released {
		t.Fatalf("released=%v err=%v stderr=%s", released, err, stderr.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "protocol_action='release'"); n != 1 {
		t.Fatalf("workspace released %d times", n)
	}
}

func writeDelegatedRunReceipt(path, keyPath string, cfg Config, result RunResult, req RunRequest) (runArtifact, error) {
	key, err := resolveAttestKey(keyPath)
	if err != nil {
		return runArtifact{}, Exit(2, "attest key: %v", err)
	}
	prepared, err := prepareDelegatedRunReceipt(path, key, cfg, result, req)
	if err != nil {
		return runArtifact{}, err
	}
	return persistPreparedRunReceipt(prepared)
}

func runCommandShellString(command []string, shellMode bool) string {
	return runCommandShellStringWithLiteralArgs(command, shellMode, nil)
}

func shouldUseShell(command []string) bool {
	return shouldUseShellWithLiteralArgs(command, nil)
}

func releaseCoordinatorLease(ctx context.Context, coord *CoordinatorClient, leaseID, expectedProvider string) error {
	_, err := releaseCoordinatorLeaseResult(ctx, coord, leaseID, expectedProvider)
	return err
}

func TestRecordedFailureBundleContainsOnlyHistoryReference(t *testing.T) {
	t.Chdir(t.TempDir())
	const id = "run_0123456789ab"
	file, _, err := captureFailureBundle(t.Context(), SSHTarget{}, "", "", id, FailureCaptureMetadata{HistorySource: "coordinator", RunID: id, CommandDisplay: "synthetic command", StdoutPath: "does-not-exist"})
	if err != nil {
		t.Fatal(err)
	}
	entries := readTarGzContents(t, file)
	if len(entries) != 1 || string(entries["crabbox-artifacts/history.json"]) != `{"runId":"run_0123456789ab","source":"coordinator"}` {
		t.Fatal("unexpected history reference")
	}
}

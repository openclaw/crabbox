package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openclaw/crabbox/internal/testutil"
)

func TestStatusRegisteredTelemetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX fake SSH command")
	}
	const id = "cbx_abcdef123456"
	sample := &LeaseTelemetry{Source: "ssh-macos", CapturedAt: "2026-05-05T01:02:03Z"}
	for _, tt := range []struct {
		name   string
		change func(*CoordinatorLease)
	}{
		{"matching registration", nil},
		{"different lease", func(l *CoordinatorLease) { l.ID = "cbx_123456abcdef" }},
		{"different provider", func(l *CoordinatorLease) { l.Provider = "other" }},
		{"different target", func(l *CoordinatorLease) { l.TargetOS = targetLinux }},
		{"different host", func(l *CoordinatorLease) { l.Host = "other.example.org" }},
		{"different login", func(l *CoordinatorLease) { l.SSHUser = "other" }},
		{"different port", func(l *CoordinatorLease) { l.SSHPort = "2222" }},
		{"managed", func(l *CoordinatorLease) { l.Lifecycle = "managed" }},
		{"released", func(l *CoordinatorLease) { l.State = "released" }},
		{"unregistered", func(l *CoordinatorLease) { *l = CoordinatorLease{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lease := CoordinatorLease{
				ID: id, Provider: "ssh", TargetOS: targetMacOS, Lifecycle: "registered", State: "active",
				Host: "127.0.0.1", SSHUser: "tester", SSHPort: "1",
				Telemetry: sample, TelemetryHistory: []*LeaseTelemetry{sample},
			}
			if tt.change != nil {
				tt.change(&lease)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/leases/"+id {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				if lease.ID == "" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"lease": lease})
			}))
			defer server.Close()
			configureHeartbeatCoordinatorTest(t, server.URL)
			installStatusSSHProbe(t)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("CRABBOX_COORDINATOR_MODE", "registered")
			t.Setenv("CRABBOX_STATIC_ID", id)
			var stdout bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: io.Discard}).status(t.Context(), []string{
				"--provider", "ssh", "--target", "macos", "--static-host", "127.0.0.1",
				"--static-user", "tester", "--static-port", "1", "--id", id, "--json",
			})
			if err != nil {
				t.Fatal(err)
			}
			var got statusView
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.ID != id || got.SSHHost != "127.0.0.1" || got.SSHPort != "1" || got.SSHUser != "tester" {
				t.Fatalf("direct lease changed: %s", stdout.String())
			}
			if tt.change == nil {
				if !reflect.DeepEqual(got.Telemetry, sample) || !reflect.DeepEqual(got.TelemetryHistory, lease.TelemetryHistory) {
					t.Fatalf("missing registered telemetry: %s", stdout.String())
				}
			} else if got.Telemetry != nil || len(got.TelemetryHistory) != 0 {
				t.Fatalf("unexpected telemetry: %s", stdout.String())
			}
		})
	}
}

func TestStatusWaitCoordinatorDoesNotRequireDirectClaim(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/leases/cbx_abcdef123456" {
			t.Errorf("unexpected coordinator request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		reads.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"lease": CoordinatorLease{
			ID: "cbx_abcdef123456", Slug: "fixed-coordinator", Provider: "aws", State: "provisioning",
		}})
	}))
	defer server.Close()
	configureHeartbeatCoordinatorTest(t, server.URL)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: testutil.CancelOnWrite(&stdout, cancel), Stderr: &stderr}).Run(ctx, []string{
		"status", "--provider", "aws", "--id", "cbx_abcdef123456", "--wait", "--wait-timeout", "30s",
	})
	if !errors.Is(err, context.Canceled) || reads.Load() != 1 || stderr.Len() != 0 {
		t.Fatalf("coordinator wait changed: reads=%d err=%v stderr=%s", reads.Load(), err, &stderr)
	}
	if !strings.Contains(stdout.String(), "provider=aws") || !strings.Contains(stdout.String(), "state=provisioning") {
		t.Fatalf("coordinator snapshot=%s", &stdout)
	}
}

func TestMemoryDiagnosticsPresentationRouting(t *testing.T) {
	for _, mode := range []string{"inspect", "status", "plain-status", "wait", "wait-json", "helper"} {
		t.Run(mode, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
			backend := &statusResolveRecordingBackend{state: "exited"}
			testAWSBackendOverride = backend
			t.Cleanup(func() { testAWSBackendOverride = nil })
			app := App{Stdout: io.Discard, Stderr: io.Discard}
			args := []string{"--provider", "aws", "--id", "cbx_status"}
			switch mode {
			case "inspect":
				_ = app.inspect(t.Context(), append(args, "--json"))
			case "status":
				_ = app.status(t.Context(), append(args, "--json"))
			case "plain-status":
				_ = app.status(t.Context(), args)
			case "wait":
				_ = app.status(t.Context(), append(args, "--wait"))
			case "wait-json":
				_ = app.status(t.Context(), append(args, "--wait", "--json"))
			case "helper":
				cfg := defaultConfig()
				cfg.Provider = "aws"
				setProviderSelection(&cfg, "aws", providerSelectionFlag)
				_, _ = app.leaseStatus(t.Context(), cfg, "cbx_status")
			}
			if len(backend.requests) != 1 {
				t.Fatalf("resolve calls=%d", len(backend.requests))
			}
			req := backend.requests[0]
			got := req.IncludeDiagnostics
			if want := mode == "inspect" || mode == "status"; got != want {
				t.Fatalf("presentation diagnostics=%t want %t", got, want)
			}
			data, err := json.Marshal(req)
			if err != nil || strings.Contains(strings.ToLower(string(data)), "includediagnostics") {
				t.Fatalf("internal flag entered wire request: %s err=%v", data, err)
			}
		})
	}
}

func TestStatusWaitDoneTreatsTerminalStatesAsDone(t *testing.T) {
	for _, state := range []string{"dead", "deleting", "exited", "expired", "failed", "missing", "released", "stopped", "stopped_with_code", "terminated"} {
		if !statusWaitDone(statusView{State: state}) {
			t.Fatalf("statusWaitDone(%q) = false, want true", state)
		}
	}
	if statusWaitDone(statusView{State: "provisioning"}) {
		t.Fatal("statusWaitDone(provisioning) = true, want false")
	}
	if !statusWaitDone(statusView{State: "provisioning", Ready: true}) {
		t.Fatal("statusWaitDone(ready provisioning) = false, want true")
	}
}

func TestStatusAllowsServiceControlProviderToResolveConfiguredID(t *testing.T) {
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	testServiceControlStatusHook = func(req StatusRequest) (StatusView, error) {
		if req.ID != "" {
			t.Fatalf("status ID = %q, want provider-resolved empty ID", req.ID)
		}
		return StatusView{
			ID:       "configured-app",
			Provider: "service-control-test",
			TargetOS: targetLinux,
			State:    "ready",
			Ready:    true,
		}, nil
	}
	defer func() { testServiceControlStatusHook = nil }()

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.status(context.Background(), []string{"--provider", "service-control-test"}); err != nil {
		t.Fatalf("status returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "configured-app") {
		t.Fatalf("status output = %q, want configured app", stdout.String())
	}
}

func TestStatusWaitTerminalErrorFailsNonReadyTerminalState(t *testing.T) {
	err := statusWaitTerminalError("cbx_123", statusView{State: "stopped"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 {
		t.Fatalf("statusWaitTerminalError = %#v, want exit 5", err)
	}
	if err := statusWaitTerminalError("cbx_123", statusView{State: "stopped", Ready: true}); err != nil {
		t.Fatalf("ready terminal state returned error: %v", err)
	}
	if err := statusWaitTerminalError("cbx_123", statusView{State: "provisioning"}); err != nil {
		t.Fatalf("non-terminal state returned error: %v", err)
	}
}

func TestLeaseStatusStateCanBeReadyRejectsTerminalStates(t *testing.T) {
	for _, state := range []string{"dead", "deleting", "exited", "shutting-down", "stopped", "released", "terminated"} {
		if leaseStatusStateCanBeReady(LeaseTarget{}, state) {
			t.Fatalf("leaseStatusStateCanBeReady(%q) = true, want false", state)
		}
	}
	if leaseStatusStateCanBeReady(LeaseTarget{}, "provisioning") {
		t.Fatal("leaseStatusStateCanBeReady(provisioning) = true, want false")
	}
	if !leaseStatusStateCanBeReady(LeaseTarget{}, "ready") {
		t.Fatal("leaseStatusStateCanBeReady(ready) = false, want true")
	}
}

func TestStatusViewIncludesProviderMetadata(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Network = NetworkPublic
	metadata := map[string]any{
		"instanceProfileAttached": false,
		"internal":                "must-not-leak",
	}
	view, err := statusViewFromLeaseTarget(context.Background(), cfg, LeaseTarget{
		LeaseID: "cbx_status",
		Server: Server{
			Provider:         "aws",
			Status:           "running",
			Labels:           map[string]string{},
			ProviderMetadata: metadata,
		},
	})
	if err != nil {
		t.Fatalf("statusViewFromLeaseTarget returned error: %v", err)
	}
	if got := view.ProviderMetadata["instanceProfileAttached"]; got != false {
		t.Fatalf("instanceProfileAttached=%v, want false", got)
	}
	if _, ok := view.ProviderMetadata["internal"]; ok {
		t.Fatal("providerMetadata unexpectedly exposed an internal field")
	}
	metadata["instanceProfileAttached"] = "false"
	view, err = statusViewFromLeaseTarget(context.Background(), cfg, LeaseTarget{
		LeaseID: "cbx_status_invalid",
		Server: Server{
			Provider:         "aws",
			Status:           "running",
			Labels:           map[string]string{},
			ProviderMetadata: metadata,
		},
	})
	if err != nil {
		t.Fatalf("statusViewFromLeaseTarget returned error: %v", err)
	}
	if view.ProviderMetadata != nil {
		t.Fatalf("providerMetadata=%v, want omitted invalid metadata", view.ProviderMetadata)
	}
}

func TestInspectReadinessUsesResolvedSSHTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh helper is only reliable on Unix hosts")
	}
	clearConfigEnv(t)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	sshCalls := installStatusSSHProbe(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	directHost, directPort, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		publicHost  string
		target      SSHTarget
		probeExit   string
		wantReady   bool
		wantHasHost bool
		wantProbes  int
	}{
		{
			name: "provider proxy target succeeds without public host",
			target: SSHTarget{
				Host: "i-0123456789abcdef0", User: "ec2-user", Port: "22",
				ProxyCommand:   "aws ssm start-session --target %h --document-name AWS-StartSSHSession --parameters portNumber=%p",
				SSHConfigProxy: true, NoControlMaster: true, ReadyCheck: "true",
			},
			wantReady: true, wantProbes: 1,
		},
		{
			name: "provider proxy probe failure remains not ready",
			target: SSHTarget{
				Host: "i-0123456789abcdef0", User: "ec2-user", Port: "22",
				ProxyCommand:   "aws ssm start-session --target %h --document-name AWS-StartSSHSession --parameters portNumber=%p",
				SSHConfigProxy: true, NoControlMaster: true, ReadyCheck: "true",
			},
			probeExit: "255", wantReady: false, wantProbes: 1,
		},
		{
			name:       "direct SSH target remains ready",
			publicHost: directHost,
			target: SSHTarget{
				Host: directHost, User: "ec2-user", Port: directPort,
				NetworkKind: NetworkPublic, ReadyCheck: "true",
			},
			wantReady: true, wantHasHost: true, wantProbes: 1,
		},
		{
			name: "unresolved target remains not ready",
			target: SSHTarget{
				User: "ec2-user", Port: "22",
				ProxyCommand:   "aws ssm start-session --target %h --document-name AWS-StartSSHSession --parameters portNumber=%p",
				SSHConfigProxy: true, NoControlMaster: true, ReadyCheck: "true",
			},
			wantReady: false, wantProbes: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(sshCalls, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRABBOX_FAKE_SSH_EXIT", test.probeExit)
			backend := &statusInspectBackend{lease: LeaseTarget{
				LeaseID: "cbx_status",
				Server: Server{Provider: "aws", CloudID: "i-0123456789abcdef0", Status: "running", Labels: map[string]string{
					"lease": "cbx_status", "slug": "status", "provider": "aws", "state": "ready",
				}},
				SSH: test.target,
			}}
			backend.lease.Server.PublicNet.IPv4.IP = test.publicHost
			testAWSBackendOverride = backend
			t.Cleanup(func() { testAWSBackendOverride = nil })

			var stdout bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: io.Discard}).inspect(t.Context(), []string{"--provider", "aws", "--id", "cbx_status", "--json"}); err != nil {
				t.Fatal(err)
			}
			var view statusView
			if err := json.Unmarshal(stdout.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if view.Ready != test.wantReady {
				t.Fatalf("ready=%t, want %t; inspect=%s", view.Ready, test.wantReady, stdout.String())
			}
			if view.HasHost != test.wantHasHost {
				t.Fatalf("hasHost=%t, want %t; inspect=%s", view.HasHost, test.wantHasHost, stdout.String())
			}
			data, err := os.ReadFile(sshCalls)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(data), "probe\n"); got != test.wantProbes {
				t.Fatalf("probe calls=%d, want %d", got, test.wantProbes)
			}
			if test.target.ProxyCommand != "" && test.wantProbes > 0 && !strings.Contains(string(data), "ProxyCommand="+test.target.ProxyCommand) {
				t.Fatalf("probe did not preserve provider ProxyCommand: %s", data)
			}
		})
	}
}

type statusInspectBackend struct {
	testSSHBackend
	lease LeaseTarget
}

func (b *statusInspectBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	return b.lease, nil
}

func installStatusSSHProbe(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf 'probe\n' >> "$CRABBOX_FAKE_SSH_CALLS"
printf '%s\n' "$@" >> "$CRABBOX_FAKE_SSH_CALLS"
exit "${CRABBOX_FAKE_SSH_EXIT:-0}"
`
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_CALLS", calls)
	return calls
}

func TestStatusViewKeepsFourSecondWindowsSSHProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh helper is only reliable on Unix hosts")
	}
	logPath := installSSHArgsRecorder(t)
	t.Setenv("CRABBOX_FAKE_SSH_DELAY", "4.2")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig()
	cfg.Provider = "aws"
	cfg.TargetOS = targetWindows
	cfg.WindowsMode = windowsModeNormal
	cfg.Network = NetworkPublic
	start := time.Now()
	view, err := statusViewFromLeaseTarget(context.Background(), cfg, LeaseTarget{
		LeaseID: "cbx_status_windows",
		Server: Server{
			Provider: "aws",
			Status:   "active",
			Labels:   map[string]string{"target": targetWindows, "windows_mode": windowsModeNormal},
		},
		SSH: SSHTarget{
			User:        "crabbox",
			Host:        host,
			Port:        port,
			TargetOS:    targetWindows,
			WindowsMode: windowsModeNormal,
			NetworkKind: NetworkPublic,
			ReadyCheck:  "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if view.Ready {
		t.Fatal("status Ready=true, want false when Windows SSH exceeds the 4s status budget")
	}
	if elapsed := time.Since(start); elapsed < 3500*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("status probe elapsed=%s, want approximately 4s", elapsed)
	}
	args := readSSHArgsRecorder(t, logPath)
	assertSSHOption(t, args, "ConnectTimeout", "10")
	assertSSHOption(t, args, "ConnectionAttempts", "3")
}

func TestStatusViewProbesRecordedWindowsPlatform(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh helper is only reliable on Unix hosts")
	}
	logPath := installSSHArgsRecorder(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig()
	cfg.Provider = "aws"
	cfg.Network = NetworkPublic
	// The resolver builds the target from configuration defaults before the
	// lease labels are read, so it carries the Linux bootstrap gate.
	target := sshTargetForLease(cfg, host, "", port)
	target.NetworkKind = NetworkPublic
	if !strings.Contains(target.ReadyCheck, "cloud-init status --wait") {
		t.Fatalf("initial ready check=%q, want the provider Linux bootstrap gate", target.ReadyCheck)
	}

	view, err := statusViewFromLeaseTarget(context.Background(), cfg, LeaseTarget{
		LeaseID: "cbx_status_recorded_windows",
		Server: Server{
			Provider: "aws",
			Status:   "active",
			Labels:   map[string]string{"target": targetWindows, "windows_mode": windowsModeNormal},
		},
		SSH: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !view.Ready {
		t.Fatal("status Ready=false, want the recorded Windows readiness probe to succeed")
	}
	if view.TargetOS != targetWindows || view.WindowsMode != windowsModeNormal {
		t.Fatalf("status target=%q mode=%q, want the recorded Windows platform", view.TargetOS, view.WindowsMode)
	}
	recorded := strings.Join(readSSHArgsRecorder(t, logPath), "\n")
	if strings.Contains(recorded, "cloud-init") {
		t.Fatalf("status probe still ran the Linux bootstrap gate: %q", recorded)
	}
	if want := sshReadyCommand(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}); !strings.Contains(recorded, want) {
		t.Fatalf("status probe args=%q, want the native Windows readiness command", recorded)
	}
}

func TestStatusWSL2ReadinessAllowsCompleteProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh helper is only reliable on Unix hosts")
	}
	installSSHArgsRecorder(t)
	t.Setenv("CRABBOX_FAKE_SSH_DELAY", "2.1")
	previous := probeWSLSFTPSubsystem
	probeWSLSFTPSubsystem = func(context.Context, SSHTarget, string, string, io.Writer) error { return nil }
	t.Cleanup(func() { probeWSLSFTPSubsystem = previous })
	cfg := baseConfig()
	cfg.Network = NetworkPublic
	target := SSHTarget{Host: "example.test", User: "runner", Port: "22", FallbackPorts: []string{}, TargetOS: targetWindows, WindowsMode: windowsModeWSL2, NetworkKind: NetworkPublic, ReadyCheck: "true"}
	view, err := statusViewFromLeaseTarget(t.Context(), cfg, LeaseTarget{
		Server: Server{Status: "active"}, SSH: target,
	})
	if err != nil || !view.Ready {
		t.Fatalf("ready=%t err=%v; two successful WSL invocations may exceed four seconds", view.Ready, err)
	}
}

func TestStatusSSHReadinessTimeout(t *testing.T) {
	for _, test := range []struct {
		name, target, mode string
		want               time.Duration
	}{
		{"linux", targetLinux, "", 4 * time.Second},
		{"native Windows", targetWindows, windowsModeNormal, 4 * time.Second},
		{"WSL2", targetWindows, windowsModeWSL2, 30 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := statusSSHReadinessTimeout(SSHTarget{TargetOS: test.target, WindowsMode: test.mode}); got != test.want {
				t.Fatalf("timeout=%s, want %s", got, test.want)
			}
		})
	}
}

func TestStatusWaitRequestsReadyProbe(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &statusResolveRecordingBackend{}
	testAWSBackendOverride = backend
	defer func() { testAWSBackendOverride = nil }()

	app := App{Stdout: io.Discard, Stderr: &bytes.Buffer{}}
	if err := app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status"}); err != nil {
		t.Fatalf("status returned error: %v", err)
	}
	if len(backend.requests) != 1 {
		t.Fatalf("resolve calls=%d want 1", len(backend.requests))
	}
	if !backend.requests[0].StatusOnly {
		t.Fatal("plain status should use status-only resolve")
	}
	if !backend.requests[0].NoLocalStateMutations {
		t.Fatal("plain status should not mutate local claims")
	}
	if backend.requests[0].ReadyProbe {
		t.Fatal("plain status should not request a readiness probe")
	}

	backend.requests = nil
	err := app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status", "--wait", "--wait-timeout", "1ns"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 {
		t.Fatalf("status --wait error = %#v, want timeout exit 5", err)
	}
	if len(backend.requests) != 1 {
		t.Fatalf("resolve calls=%d want 1", len(backend.requests))
	}
	if !backend.requests[0].StatusOnly {
		t.Fatal("status --wait should still use status-only resolve")
	}
	if !backend.requests[0].NoLocalStateMutations {
		t.Fatal("status --wait should not mutate local claims")
	}
	if !backend.requests[0].ReadyProbe {
		t.Fatal("status --wait should request SSH readiness data")
	}
	if len(backend.touches) != 0 {
		t.Fatalf("claimless status --wait touch calls=%d want 0", len(backend.touches))
	}

	cfg := defaultConfig()
	cfg.Provider = "aws"
	claimServer := Server{
		Provider: "aws",
		CloudID:  "i-status",
		Labels: map[string]string{
			"lease":    "cbx_status",
			"slug":     "status",
			"provider": "aws",
		},
	}
	if err := ClaimLeaseTargetForRepoConfig("cbx_status", "status", cfg, claimServer, SSHTarget{}, "/repo", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	beforePlainStatus, err := ReadLeaseClaim("cbx_status")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status"}); err != nil {
		t.Fatal(err)
	}
	afterPlainStatus, err := ReadLeaseClaim("cbx_status")
	if err != nil || !reflect.DeepEqual(afterPlainStatus, beforePlainStatus) || len(backend.touches) != 0 {
		t.Fatalf("plain status mutated claim: before=%#v after=%#v touches=%#v err=%v", beforePlainStatus, afterPlainStatus, backend.touches, err)
	}
	providerScope := leaseOptionsFromConfig(cfg).ProviderScope
	claim, claimed, err := statusLeaseExactClaim(context.Background(), backend, LeaseTarget{LeaseID: "cbx_status", Server: claimServer}, "aws", providerScope)
	if err != nil || !claimed || claim.LeaseID != "cbx_status" || claim.Revision == "" {
		t.Fatalf("matching exact claim=%#v allowed=%t err=%v", claim, claimed, err)
	}
	rejecting := &statusTouchClaimRejectingBackend{statusResolveRecordingBackend: backend}
	if _, claimed, err := statusLeaseExactClaim(context.Background(), rejecting, LeaseTarget{LeaseID: "cbx_status", Server: claimServer}, "aws", providerScope); err != nil || claimed {
		t.Fatalf("provider identity-rejected claim allowed=%t err=%v", claimed, err)
	}
	if _, claimed, err := statusLeaseExactClaim(context.Background(), backend, LeaseTarget{LeaseID: "cbx_status", Server: claimServer}, "aws", providerScope+"-other"); err != nil || claimed {
		t.Fatalf("scope-mismatched claim allowed=%t err=%v", claimed, err)
	}
	wrongResource := claimServer
	wrongResource.CloudID = "i-other"
	if _, claimed, err := statusLeaseExactClaim(context.Background(), backend, LeaseTarget{LeaseID: "cbx_status", Server: wrongResource}, "aws", providerScope); err != nil || claimed {
		t.Fatalf("resource-mismatched claim allowed=%t err=%v", claimed, err)
	}
	err = app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status", "--wait", "--wait-timeout", "1ns"})
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 {
		t.Fatalf("claimed status --wait error = %#v, want timeout exit 5", err)
	}
	if len(backend.touches) != 1 {
		t.Fatalf("claimed status --wait touch calls=%d want 1", len(backend.touches))
	}
	snapshot, exists, set := ServerLeaseClaimSnapshot(backend.touches[0].Lease.Server)
	if !set || !exists || snapshot.Revision != claim.Revision || backend.touches[0].IdleTimeoutOverride != nil {
		t.Fatalf("status touch snapshot=%#v exists=%t set=%t override=%v", snapshot, exists, set, backend.touches[0].IdleTimeoutOverride)
	}
}

func TestStatusWaitTerminalRuntimeStatePreservesExactClaim(t *testing.T) {
	for _, state := range []string{"exited", "dead", "stopped"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
			t.Setenv("CRABBOX_COORDINATOR", "")
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
			backend := &statusResolveRecordingBackend{state: state}
			testAWSBackendOverride = backend
			defer func() { testAWSBackendOverride = nil }()

			cfg := defaultConfig()
			cfg.Provider = "aws"
			claimServer := Server{
				Provider: "aws",
				CloudID:  "i-status",
				Labels: map[string]string{
					"lease": "cbx_status", "slug": "status", "provider": "aws",
					"state": "provisioning", "recovery": "ssh-readiness-pending",
				},
			}
			if err := ClaimLeaseTargetForRepoConfig("cbx_status", "status", cfg, claimServer, SSHTarget{}, "/repo", time.Minute, false); err != nil {
				t.Fatal(err)
			}
			before, err := ReadLeaseClaim("cbx_status")
			if err != nil {
				t.Fatal(err)
			}

			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			if err := app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status"}); err != nil {
				t.Fatalf("plain terminal status failed: %v", err)
			}
			if !strings.Contains(stdout.String(), "state="+state) {
				t.Fatalf("plain terminal status output=%q", stdout.String())
			}
			stdout.Reset()
			started := time.Now()
			err = app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status", "--wait", "--wait-timeout", "1m", "--json"})
			var exitErr ExitError
			if !AsExitError(err, &exitErr) || exitErr.Code != 5 || !strings.Contains(err.Error(), "terminal state "+state) {
				t.Fatalf("terminal status --wait error=%v", err)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("terminal status --wait took %s", elapsed)
			}
			if !strings.Contains(stdout.String(), `"state":"`+state+`"`) {
				t.Fatalf("terminal JSON status output=%q", stdout.String())
			}
			if len(backend.touches) != 0 {
				t.Fatalf("terminal status touched claim: %#v", backend.touches)
			}
			after, err := ReadLeaseClaim("cbx_status")
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("terminal status changed claim: before=%#v after=%#v err=%v", before, after, err)
			}
		})
	}
}

func TestStatusWaitClaimReplacementPreventsProviderMutation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &statusResolveRecordingBackend{}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	cfg := defaultConfig()
	cfg.Provider = "aws"
	server := Server{Provider: "aws", CloudID: "i-status", Labels: map[string]string{
		"lease": "cbx_status", "slug": "status", "provider": "aws",
	}}
	if err := ClaimLeaseTargetForRepoConfig("cbx_status", "status", cfg, server, SSHTarget{}, "/repo", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	var replacement leaseClaim
	providerWrites := 0
	backend.touchFn = func(req TouchRequest) (Server, error) {
		snapshot, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
		if !set || !exists {
			return Server{}, errors.New("exact claim snapshot missing")
		}
		labels := cloneStringMap(snapshot.Labels)
		labels["owner"] = "replacement-owner"
		var err error
		replacement, err = UpdateLeaseClaimLabelsIfUnchanged(req.Lease.LeaseID, snapshot, labels)
		if err != nil {
			return Server{}, err
		}
		_, updated, _, err := UpdateLeaseClaimTouchIfUnchangedAction(t.Context(), req.Lease.LeaseID, snapshot, time.Now(), req.IdleTimeoutOverride, func() (Server, SSHTarget, bool, error) {
			providerWrites++
			return req.Lease.Server, req.Lease.SSH, true, nil
		})
		return updated, err
	}
	var stderr bytes.Buffer
	err := (App{Stdout: io.Discard, Stderr: &stderr}).status(context.Background(), []string{
		"--provider", "aws", "--id", "cbx_status", "--wait", "--wait-timeout", "1ns",
	})
	var exitErr ExitError
	persisted, readErr := ReadLeaseClaim("cbx_status")
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 ||
		!strings.Contains(stderr.String(), "claim changed") || providerWrites != 0 ||
		readErr != nil || !reflect.DeepEqual(persisted, replacement) {
		t.Fatalf("status error=%v stderr=%q provider writes=%d persisted=%#v replacement=%#v readErr=%v", err, stderr.String(), providerWrites, persisted, replacement, readErr)
	}
}

func TestStatusLeaseExactClaimAuthorizerOwnsDynamicScopeValidation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	leaseID := "cbx_dynamic_status"
	server := Server{Provider: "aws", CloudID: "dynamic-resource", Labels: map[string]string{
		"lease": leaseID, "provider": "aws", "runtime_scope": "runtime:dynamic/context:owned",
	}}
	if err := ClaimLeaseForRepoProviderScopePondEndpoint(
		leaseID,
		"dynamic-status",
		"aws",
		"runtime:dynamic/context:owned",
		"",
		t.TempDir(),
		time.Minute,
		false,
		server,
		SSHTarget{},
	); err != nil {
		t.Fatal(err)
	}

	ctx := context.WithValue(context.Background(), statusAuthorizerContextKey{}, "present")
	backend := &statusTouchClaimAuthorizingBackend{}
	claim, claimed, err := statusLeaseExactClaim(ctx, backend, LeaseTarget{LeaseID: leaseID, Server: server}, "aws", "")
	if err != nil || !claimed || claim.Revision == "" {
		t.Fatalf("dynamic claim=%#v authorized=%t err=%v", claim, claimed, err)
	}
	if backend.calls != 1 || backend.contextValue != "present" || backend.claim.ProviderScope != "runtime:dynamic/context:owned" {
		t.Fatalf("authorizer calls=%d context=%q claim=%#v", backend.calls, backend.contextValue, backend.claim)
	}

	backend.err = errors.New("dynamic ownership mismatch")
	_, claimed, err = statusLeaseExactClaim(ctx, backend, LeaseTarget{LeaseID: leaseID, Server: server}, "aws", "")
	if claimed || err == nil || !strings.Contains(err.Error(), "dynamic ownership mismatch") {
		t.Fatalf("rejected dynamic claim authorized=%t err=%v", claimed, err)
	}

	backend.calls = 0
	wrongProvider := server
	wrongProvider.Provider = "gcp"
	if _, claimed, err := statusLeaseExactClaim(ctx, backend, LeaseTarget{LeaseID: leaseID, Server: wrongProvider}, "aws", ""); err != nil || claimed {
		t.Fatalf("wrong-provider claim authorized=%t err=%v", claimed, err)
	}
	if backend.calls != 0 {
		t.Fatalf("authorizer called before exact canonical-provider claim check: %d", backend.calls)
	}
	if _, claimed, err := statusLeaseExactClaim(ctx, backend, LeaseTarget{LeaseID: "cbx_missing_dynamic", Server: server}, "aws", ""); err != nil || claimed {
		t.Fatalf("missing claim authorized=%t err=%v", claimed, err)
	}
	if backend.calls != 0 {
		t.Fatalf("authorizer called for missing claim: %d", backend.calls)
	}
}

func TestStatusWaitBoundsResolveByTimeout(t *testing.T) {
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &statusResolveRecordingBackend{block: true}
	testAWSBackendOverride = backend
	defer func() { testAWSBackendOverride = nil }()

	app := App{Stdout: io.Discard, Stderr: &bytes.Buffer{}}
	start := time.Now()
	err := app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status", "--wait", "--wait-timeout", "20ms"})
	elapsed := time.Since(start)
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 {
		t.Fatalf("status --wait error = %#v, want timeout exit 5", err)
	}
	if elapsed > time.Second {
		t.Fatalf("status --wait ignored timeout: elapsed=%s", elapsed)
	}
	if len(backend.requests) != 1 {
		t.Fatalf("resolve calls=%d want 1", len(backend.requests))
	}
}

func TestStatusWaitPreservesBackendTimeoutDetail(t *testing.T) {
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &statusResolveRecordingBackend{block: true, timeoutDetail: "auth denied"}
	testAWSBackendOverride = backend
	defer func() { testAWSBackendOverride = nil }()

	app := App{Stdout: io.Discard, Stderr: &bytes.Buffer{}}
	err := app.status(context.Background(), []string{"--provider", "aws", "--id", "cbx_status", "--wait", "--wait-timeout", "20ms"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 5 || !strings.Contains(err.Error(), "auth denied") {
		t.Fatalf("status --wait error = %#v, want timeout exit 5 with backend detail", err)
	}
}

type statusResolveRecordingBackend struct {
	testSSHBackend
	requests      []ResolveRequest
	touches       []TouchRequest
	touchFn       func(TouchRequest) (Server, error)
	state         string
	block         bool
	timeoutDetail string
}

type statusTouchClaimRejectingBackend struct {
	*statusResolveRecordingBackend
}

func (*statusTouchClaimRejectingBackend) StatusTouchClaimMatches(LeaseTarget, LeaseClaim) bool {
	return false
}

type statusAuthorizerContextKey struct{}

type statusTouchClaimAuthorizingBackend struct {
	testSSHBackend
	calls        int
	contextValue string
	claim        LeaseClaim
	err          error
}

func (b *statusTouchClaimAuthorizingBackend) AuthorizeStatusTouchClaim(ctx context.Context, _ LeaseTarget, claim LeaseClaim) error {
	b.calls++
	b.contextValue, _ = ctx.Value(statusAuthorizerContextKey{}).(string)
	b.claim = claim
	return b.err
}

func (b *statusResolveRecordingBackend) Resolve(ctx context.Context, req ResolveRequest) (LeaseTarget, error) {
	b.requests = append(b.requests, req)
	if b.block {
		<-ctx.Done()
		if b.timeoutDetail != "" {
			return LeaseTarget{}, errors.Join(ctx.Err(), errors.New(b.timeoutDetail))
		}
		return LeaseTarget{}, ctx.Err()
	}
	state := blank(b.state, "ready")
	return LeaseTarget{
		Server: Server{
			Provider: "aws",
			CloudID:  "i-status",
			Status:   "running",
			Labels: map[string]string{
				"lease":             "cbx_status",
				"slug":              "status",
				"provider":          "aws",
				"state":             state,
				"idle_timeout_secs": "60",
			},
		},
		LeaseID: "cbx_status",
	}, nil
}

func (b *statusResolveRecordingBackend) Touch(_ context.Context, req TouchRequest) (Server, error) {
	b.touches = append(b.touches, req)
	if b.touchFn != nil {
		return b.touchFn(req)
	}
	return req.Lease.Server, nil
}

// TestStatusViewOmitsProviderResourceIDWhenUnset pins the backward-compatible
// half of the inspect JSON contract: providers whose only identity is the
// resource name must not gain a new key in `crabbox inspect --json`.
func TestStatusViewOmitsProviderResourceIDWhenUnset(t *testing.T) {
	encoded, err := json.Marshal(statusView{ID: "cbx_example", Provider: "example", ServerID: "example-server"})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded["providerResourceId"]; ok {
		t.Fatalf("inspect JSON = %s, want no providerResourceId key when the provider sets none", encoded)
	}
	decoded = nil
	encoded, err = json.Marshal(statusView{ID: "cbx_example", Provider: "example", ServerID: "example-server", ProviderResourceID: "resource-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["providerResourceId"] != "resource-1" {
		t.Fatalf("inspect JSON providerResourceId=%v, want the provider resource id", decoded["providerResourceId"])
	}
}

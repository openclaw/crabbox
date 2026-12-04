package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func TestEgressRunCommandFailureJoinsBridge(t *testing.T) {
	clearConfigEnv(t)
	isolateRunTestUserDirs(t, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		_, _, _ = ws.Read(ctx)
		close(closed)
	}))
	defer server.Close()
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	bridge, err := app.connectEgressHost(ctx, &CoordinatorClient{BaseURL: server.URL}, "cbx_abcdef123456", "egress_0123456789abcdef0123456789abcdef", "egress_run", "", []string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}
	err = app.runWithEgress(ctx, bridge, []string{"example.com"}, nil, []string{"--unsupported-run-option"}, nil)
	assertEgressExitCode(t, err, 2)
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("command failure left its bridge connected")
	}
}

func TestEgressRunHostCredentialIsExcludedFromRunEnvironment(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Chdir(dir)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	t.Setenv("HOST_MODEL_PROXY", "http://operator:synthetic-password@127.0.0.1:3128")
	t.Setenv("HOST_MODEL_PUBLIC", "preserved")
	runModuleRuntimeTestRequests = nil
	t.Cleanup(func() { runModuleRuntimeTestRequests = nil })
	app := App{
		Stdout: io.Discard, Stderr: io.Discard,
		Stdin:          strings.NewReader("export default { fetch() { return new Response('ok') } }"),
		runEnvDenylist: []string{"HOST_MODEL_PROXY"},
	}
	if err := app.runCommand(t.Context(), []string{"--provider", "module-runtime-test", "--script-stdin", "--allow-env", "HOST_MODEL_*"}); err != nil {
		t.Fatal(err)
	}
	if len(runModuleRuntimeTestRequests) != 1 {
		t.Fatalf("workload requests = %d", len(runModuleRuntimeTestRequests))
	}
	env := runModuleRuntimeTestRequests[0].Env
	if _, found := env["HOST_MODEL_PROXY"]; found || env["HOST_MODEL_PUBLIC"] != "preserved" {
		t.Fatal("run environment did not isolate the host credential while preserving allowed public values")
	}
}

func TestEgressRunReconnectRefusesTerminalOrOccupiedSession(t *testing.T) {
	for _, tc := range []struct {
		name, lease      string
		status           int
		active, occupied bool
		id               string
	}{
		{"unauthorized", "", 401, false, false, ""}, {"access revoked", "", 403, false, false, ""}, {"deleted", "", 404, false, false, ""},
		{"expired", "", 410, false, false, ""}, {"no active broker session", "lease", 200, false, false, "job"}, {"replaced", "lease", 200, true, false, "new-job"},
		{"wrong lease", "other", 200, true, false, "job"}, {"missing lease", "", 200, true, false, "job"}, {"other host connected", "lease", 200, true, true, "job"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, mint atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					mint.Add(1)
					w.WriteHeader(403)
					return
				}
				reads.Add(1)
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(CoordinatorEgressStatus{LeaseID: tc.lease, Active: tc.active, SessionID: tc.id, HostConnected: &tc.occupied, ClientConnected: &tc.occupied})
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
			defer cancel()
			_, e := (App{}).reconnectRunEgress(ctx, &CoordinatorClient{BaseURL: srv.URL, Client: srv.Client()}, SSHTarget{}, "lease", "job", "", []string{"example.com"})
			if e == nil || mint.Load() != 0 || (!tc.occupied && (reads.Load() != 1 || ctx.Err() != nil)) || (tc.occupied && ctx.Err() == nil) {
				t.Fatalf("err=%v ctx=%v reads=%d tickets=%d", e, ctx.Err(), reads.Load(), mint.Load())
			}
		})
	}
	args := []string{"helper", "egress", "client", egressReticketArg, "lease", "job"}
	if !egressClientSessionArgsMatch(args, "lease", "job") || egressClientSessionArgsMatch(args, "lease", "replacement") {
		t.Fatal("wrong recovery-delivery stop scope")
	}
	for _, ce := range []websocket.CloseError{{Code: 1000, Reason: "stopped"}, {Code: 1012, Reason: "replaced by a newer egress session"}, {Code: 1008, Reason: "principal revoked"}, {Code: 1008, Reason: "Service overloaded; retry later."}, {Code: 1011, Reason: "lease ended"}, {Code: 1008, Reason: "egress client disconnected"}, {Code: 1011, Reason: "egress host disconnected"}} {
		if runDisconnectReason(ce, "client") != "" {
			t.Fatalf("unexpected host reconnect on close: %v", ce)
		}
	}
}

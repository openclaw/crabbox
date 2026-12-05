package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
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
	err = app.runWithEgress(ctx, bridge, []string{"example.com"}, nil, []string{"--unsupported-run-option"})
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

func TestEgressRunClaimArgvAndEnvironment(t *testing.T) {
	probe := setupProbeAdmission(t, nil)
	isolateRunTestUserDirs(t, t.TempDir())
	t.Setenv("JOB_TOKEN", "synthetic-host-value")
	t.Setenv("JOB_PUBLIC", "preserved")
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	const spec = "JOB_TOKEN=https://claim.example/job"
	wrapped, err := app.prepareClaimCommand(spec, "[::1]:9128", []string{"job", "a b", "&&", ""})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runCommand(t.Context(), append([]string{"--provider", probe.Spec().Name, "--id", "cbx_0123456789ab", "--no-sync", "--no-hydrate", "--allow-env", "JOB_*", "--"}, wrapped...)); err != nil {
		t.Fatal(err)
	}
	req := probe.execution.req
	want := []string{egressRemoteBinary, "egress", "claim-exec", "--listen", "[::1]:9128", "--claim-env", spec, "--", "job", "a b", "&&", ""}
	if !slices.Equal(req.Command, want) || req.ShellMode || shouldUseShellWithLiteralArgs(req.Command, req.CommandLiteralArgs) {
		t.Fatal("claim helper and workload must be literal argv")
	}
	if _, found := req.Env["JOB_TOKEN"]; found || req.Env["JOB_PUBLIC"] != "preserved" {
		t.Fatal("claim target must not be forwarded from the controller")
	}
	// A workload SSH process with SendEnv must not see the controller's value either.
	cmd := sshCommandContext(t.Context(), sshTargetFromConfig(probe.execution.cfg, "127.0.0.1"), "true")
	if env := cmd.Environ(); slices.Contains(env, "JOB_TOKEN=synthetic-host-value") || !slices.Contains(env, "JOB_PUBLIC=preserved") {
		t.Fatal("workload transport inherited the controller credential or lost unrelated environment")
	}
}

func TestEgressRunRejectsInvalidClaimBeforeSetup(t *testing.T) {
	for _, tc := range []struct {
		spec, listen string
		command      []string
	}{
		{"", defaultEgressListen, []string{"job"}},
		{"9BAD=https://claim.example/job", defaultEgressListen, []string{"job"}},
		{"CRABBOX_RUN_ID=https://claim.example/job", defaultEgressListen, []string{"job"}},
		{"KEY=http://claim.example/job", defaultEgressListen, []string{"job"}},
		{"KEY=https://name:synthetic-password@claim.example/job", defaultEgressListen, []string{"job"}},
		{"KEY=https://claim.example:65536/job", defaultEgressListen, []string{"job"}},
		{"KEY=https://claim.example/job", "192.0.2.1:443", []string{"job"}},
		{"KEY=https://claim.example/job", "127.0.0.1:0", []string{"job"}},
		{"KEY=https://claim.example/job", defaultEgressListen, nil},
	} {
		args := []string{"run", "--id", "test", "--allow", "claim.example", "--listen", tc.listen, "--claim-env", tc.spec, "--script-stdin", "--"}
		err := (App{Stdout: io.Discard, Stderr: io.Discard, Stdin: strings.NewReader("")}).egress(t.Context(), append(args, tc.command...))
		assertEgressExitCode(t, err, 2)
		if !strings.Contains(err.Error(), "claim") || strings.Contains(err.Error(), "synthetic-password") {
			t.Fatal("claim must fail before script or transport setup without echoing input")
		}
	}
}

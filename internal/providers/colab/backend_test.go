package colab

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

type fakeRuntime struct {
	stopDuringSetup       bool
	duringCommand         func()
	name, endpoint        string
	uploads, stops, calls int
	failStop, failAuth    bool
	code                  int
	cancel                context.CancelFunc
}

func (f *fakeRuntime) preflight(context.Context) error {
	if f.failAuth {
		return errors.New("not authenticated")
	}
	return nil
}

func (f *fakeRuntime) create(_ context.Context, name, gpu string) (string, error) {
	f.name = name
	f.endpoint = "cpu-example"
	return f.endpoint, nil
}

func (f *fakeRuntime) exists(_ context.Context, n, e string) (bool, error) {
	return n == f.name && e == f.endpoint, nil
}

func (f *fakeRuntime) stop(ctx context.Context, n, e string) error {
	if ctx.Err() != nil || n != f.name || e != f.endpoint {
		return errors.New("wrong session or canceled cleanup")
	}
	f.stops++
	if f.failStop {
		return errors.New("unconfirmed")
	}
	f.endpoint = ""
	return nil
}

func (f *fakeRuntime) upload(ctx context.Context, n, e, local, remote string) error {
	if ok, _ := f.exists(ctx, n, e); !ok || !strings.HasSuffix(remote, ".tgz") {
		return errors.New("bad upload")
	}
	f.uploads++
	_, err := os.Stat(local)
	return err
}

func (f *fakeRuntime) exec(ctx context.Context, n, e string, args []string, out, errout io.Writer) (int, error) {
	if ok, _ := f.exists(ctx, n, e); !ok {
		return 1, errors.New("wrong endpoint")
	}
	f.calls++
	if !f.stopDuringSetup && f.calls == 1 && strings.Contains(strings.Join(args, " "), "mkdir") {
		return 0, nil
	}
	if f.duringCommand != nil {
		f.duringCommand()
		select {
		case <-ctx.Done():
			return 1, ctx.Err()
		case <-time.After(4 * time.Second):
			return 0, nil
		}
	}
	if f.cancel != nil {
		f.cancel()
		return 1, ctx.Err()
	}
	return f.code, nil
}

func fixture(t *testing.T) (*backend, *fakeRuntime, core.RunRequest) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &fakeRuntime{}
	b := NewColabBackend(core.ProviderSpec{Name: "colab"}, core.Config{TTL: time.Minute}, core.Runtime{Stdout: io.Discard, Stderr: io.Discard}).(*backend)
	b.connect = func() (runtimeClient, error) { return f, nil }
	return b, f, core.RunRequest{Repo: core.Repo{Root: t.TempDir(), Name: "sample"}, NoSync: true, Env: map[string]string{"CRABBOX_LEASE_ID": "local", "CI": "true"}, Command: []string{"false"}}
}

func TestOneShot(t *testing.T) {
	for _, mode := range []string{"success", "exit", "cancel", "auth", "keep", "reuse", "download", "env", "keep-on-failure", "sync-only"} {
		t.Run(mode, func(t *testing.T) {
			b, f, r := fixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch mode {
			case "exit":
				f.code = 17
			case "cancel":
				f.cancel = cancel
			case "auth":
				f.failAuth = true
			case "keep":
				r.Keep = true
			case "reuse":
				r.ID = "other"
			case "download":
				r.Downloads = []string{"a=b"}
			case "env":
				r.Env = map[string]string{"A": "b"}
			case "keep-on-failure":
				r.KeepOnFailure = true
			case "sync-only":
				r.SyncOnly = true
			}
			res, err := b.Run(ctx, r)
			if mode != "success" && mode != "exit" && mode != "cancel" {
				if err == nil || f.name != "" {
					t.Fatalf("expected pre-allocation refusal: %v, %s", err, f.name)
				}
				return
			}
			if (mode == "success") != (err == nil) || f.stops != 1 || f.calls != 2 || mode == "exit" && res.ExitCode != 17 {
				t.Fatalf("exit=%d err=%v runtime=%+v", res.ExitCode, err, f)
			}
			if claims, err := core.ListLeaseClaims(); err != nil || len(claims) != 0 {
				t.Fatalf("claims remain: %v %v", claims, err)
			}
		})
	}
}

func TestRecoverFailedStop(t *testing.T) {
	b, f, r := fixture(t)
	f.failStop = true
	ctx := t.Context()
	res, err := b.Run(ctx, r)
	if err == nil || res.LeaseID == "" {
		t.Fatalf("missing failure or claim: %v", err)
	}
	if rows, err := b.List(ctx, core.ListRequest{}); err != nil || len(rows) != 1 {
		t.Fatalf("inventory: %v %v", rows, err)
	}
	if st, err := b.Status(ctx, core.StatusRequest{ID: res.LeaseID}); err != nil || !st.Ready {
		t.Fatalf("status: %+v %v", st, err)
	}
	f.failStop = false
	f.endpoint = "replacement"
	if b.Stop(ctx, core.StopRequest{ID: res.LeaseID}) == nil || f.stops != 1 {
		t.Fatal("released replacement")
	}
	f.endpoint = "cpu-example"
	if b.Stop(ctx, core.StopRequest{ID: "unowned"}) == nil || f.stops != 1 {
		t.Fatal("stopped unowned resource")
	}
	if err := b.Stop(ctx, core.StopRequest{ID: res.LeaseID}); err != nil || f.stops != 2 {
		t.Fatalf("recovery: %v", err)
	}
}

func TestArchiveRun(t *testing.T) {
	b, f, r := fixture(t)
	r.NoSync = false
	if out, err := exec.Command("git", "init", "-q", r.Repo.Root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	b.spec = Provider{}.Spec()
	b.cfg = core.BaseConfig()
	b.cfg.Provider = "colab"
	if err := os.WriteFile(filepath.Join(r.Repo.Root, "input"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Run(t.Context(), r); err != nil || f.uploads != 1 || f.stops != 1 {
		t.Fatalf("run: %v runtime: %+v", err, f)
	}
}

func TestStopWhileExecuting(t *testing.T) { testInterrupt(t, false) }
func TestStopDuringSetup(t *testing.T)    { testInterrupt(t, true) }
func testInterrupt(t *testing.T, setup bool) {
	t.Helper()
	b, f, r := fixture(t)
	f.stopDuringSetup = setup
	var stopErr error
	f.duringCommand = func() {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		stopErr = b.Stop(ctx, core.StopRequest{ID: "cbx_" + strings.TrimPrefix(f.name, "crabbox-")})
	}
	started := time.Now()
	_, err := b.Run(t.Context(), r)
	if err == nil || time.Since(started) >= 4*time.Second {
		t.Fatal("stopped command was not interrupted")
	}
	if stopErr != nil || f.stops != 1 {
		t.Fatalf("concurrent stop: %v stops=%d", stopErr, f.stops)
	}
}

package asciibox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestBoatExecCapabilitiesAreOffline(t *testing.T) {
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	var output bytes.Buffer
	err := (core.App{Stdout: &output, Stderr: &bytes.Buffer{}}).Run(t.Context(), []string{"exec", "--check", "--provider", "boat"})
	if err != nil {
		t.Fatal(err)
	}
	var capabilities struct {
		Provider        string `json:"provider"`
		Execution       bool   `json:"execution"`
		CurrentRepoStop bool   `json:"currentRepoStop"`
	}
	if err := json.Unmarshal(output.Bytes(), &capabilities); err != nil {
		t.Fatal(err)
	}
	if capabilities.Provider != providerName || !capabilities.Execution || !capabilities.CurrentRepoStop {
		t.Fatalf("Boat native execution capabilities: %s", output.String())
	}
}

func TestBoatExecKeepsTheCapturedClaimAndDeadline(t *testing.T) {
	b, f, req, _ := fixedBoxFixture(t)
	lease, err := b.Acquire(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := core.ReadLeaseClaim(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	f.prepareIDs = nil
	err = core.WithLeaseClaimUnchangedShared(t.Context(), claim.LeaseID, claim, func() error {
		resolved, err := b.ResolveExecLeaseUnderClaim(t.Context(), core.ResolveRequest{ID: claim.LeaseID, Repo: req.Repo}, claim)
		if err != nil {
			return err
		}
		if resolved.LeaseID != claim.LeaseID || resolved.Server.CloudID != claim.CloudID || resolved.Server.ImmutableID != claim.CloudImmutableID || !resolved.SSH.NoControlMaster {
			t.Fatalf("execution changed the target: %+v", resolved)
		}
		captured, present, set := core.ServerLeaseClaimSnapshot(resolved.Server)
		if !set || !present || !reflect.DeepEqual(captured, claim) {
			t.Fatal("execution lost the captured claim")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.keys) != 1 || !reflect.DeepEqual(f.prepareIDs, []string{claim.CloudID}) {
		t.Fatalf("unexpected allocation or access preparation: creates=%v prepare=%v", f.keys, f.prepareIDs)
	}
	assertClaimRetained(t, claim)
}

func TestBoatExecRejectsInvalidClaimsBeforeProviderAccess(t *testing.T) {
	for _, scenario := range []string{"ordinary", "prepared", "scope", "repository", "empty repository", "checkpoint", "deleting", "deletion receipt", "target"} {
		t.Run(scenario, func(t *testing.T) {
			b, f, req, _ := fixedBoxFixture(t)
			lease, err := b.Acquire(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			claim, err := core.ReadLeaseClaim(lease.LeaseID)
			if err != nil {
				t.Fatal(err)
			}
			claim = core.CloneLeaseClaim(claim)
			resolve := core.ResolveRequest{ID: claim.LeaseID, Repo: req.Repo}
			switch scenario {
			case "ordinary":
				claim.FixedCreateIntent = nil
			case "prepared":
				claim.FixedCreateIntent.State = "prepared"
			case "scope":
				claim.ProviderScope = "different account"
			case "repository":
				resolve.Repo.Root = t.TempDir()
			case "empty repository":
				resolve.Repo.Root = ""
			case "checkpoint":
				claim.CheckpointCapture = &core.CheckpointCaptureBinding{ID: "chk_held"}
			case "deleting":
				claim.Labels["state"] = "deleting"
			case "deletion receipt":
				claim.Labels[boxDeletionLabel] = boxDeletionBinding(claim)
			case "target":
				resolve.Options.TargetOS = core.TargetMacOS
			}
			calls := 0
			f.getHook = func(string) (boxData, error) { calls++; return f.box, nil }
			f.prepareIDs = nil
			if _, err := b.ResolveExecLeaseUnderClaim(t.Context(), resolve, claim); err == nil {
				t.Fatal("invalid execution claim accepted")
			}
			if calls != 0 || len(f.prepareIDs) != 0 {
				t.Fatal("rejected execution reached provider access")
			}
		})
	}
}

func TestBoatExecRejectsChangedResourceAndPrivacy(t *testing.T) {
	for _, scenario := range []string{"identity", "privacy"} {
		t.Run(scenario, func(t *testing.T) {
			b, f, req, _ := fixedBoxFixture(t)
			if scenario == "privacy" {
				t.Setenv("BOX_ORG", "org_example")
				b.cfg.AsciiBox.Visibility = "private"
				f.box = testBox()
				f.box.Visibility = "private"
			}
			lease, err := b.Acquire(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			claim, _ := core.ReadLeaseClaim(lease.LeaseID)
			f.prepareIDs = nil
			if scenario == "identity" {
				f.box.CreatedAt = "2026-08-31T12:00:00Z"
			} else {
				f.box.Visibility = "shared"
			}
			if _, err := b.ResolveExecLeaseUnderClaim(t.Context(), core.ResolveRequest{ID: claim.LeaseID, Repo: req.Repo}, claim); err == nil {
				t.Fatal("changed resource admitted")
			}
			if len(f.prepareIDs) != 0 {
				t.Fatal("changed resource reached SSH access")
			}
			assertClaimRetained(t, claim)
		})
	}
}

type boatExecReadinessAPI struct {
	api
	readiness *client
}

func (f *boatExecReadinessAPI) waitForBoxReady(ctx context.Context, box boxData) (boxData, error) {
	return f.readiness.waitForBoxReady(ctx, box)
}

func TestBoatExecReadinessKeepsTheOriginalIdentityWindow(t *testing.T) {
	for _, seconds := range []int{5, 6} {
		t.Run(fmt.Sprintf("ready-offset-%d", seconds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, f, req, _ := fixedBoxFixture(t)
				lease, err := b.Acquire(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				claim, err := core.ReadLeaseClaim(lease.LeaseID)
				if err != nil {
					t.Fatal(err)
				}
				created, err := time.Parse(time.RFC3339Nano, claim.CloudImmutableID)
				if err != nil {
					t.Fatal(err)
				}
				f.box.CreatedAt = created.Add(4 * time.Second).Format(time.RFC3339Nano)
				f.box.State, f.box.IP = "provisioning", ""
				f.prepareIDs = nil
				home := t.TempDir()
				readiness := &client{apiKey: "test-credential", apiURL: "https://ascii.dev", cliPath: "box", home: home}
				readiness.runner = boxCommandRunnerFunc(func(_ context.Context, command core.LocalCommandRequest) (core.LocalCommandResult, error) {
					switch boxCLIAction(command.Args) {
					case "status":
						return core.LocalCommandResult{Stdout: fmt.Sprintf(`{"config":{"path":%q}}`, filepath.Join(home, "config.json"))}, nil
					case "info":
						return core.LocalCommandResult{Stdout: fmt.Sprintf(`{"box":{"id":"bx_1","state":"ready","ip":"203.0.113.10","createdAt":%q}}`, created.Add(time.Duration(seconds)*time.Second).Format(time.RFC3339Nano))}, nil
					default:
						return core.LocalCommandResult{}, fmt.Errorf("unexpected readiness command")
					}
				})
				withFakeAPI(t, &boatExecReadinessAPI{api: f, readiness: readiness})
				_, err = b.ResolveExecLeaseUnderClaim(t.Context(), core.ResolveRequest{ID: claim.LeaseID, Repo: req.Repo}, claim)
				if seconds == 5 {
					if err != nil || len(f.prepareIDs) != 1 {
						t.Fatalf("allowed identity skew rejected: %v", err)
					}
				} else if err == nil || len(f.prepareIDs) != 0 {
					t.Fatalf("readiness moved the identity window: err=%v SSH preparations=%v", err, f.prepareIDs)
				}
				assertClaimRetained(t, claim)
			})
		})
	}
}

func TestBoatExecCommandPreservesArgumentsStreamsAndExit(t *testing.T) {
	_, f, req, _ := fixedBoxFixture(t)
	root, err := filepath.EvalSymlinks(req.Repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("CRABBOX_SYNC_SOURCE", "directory")
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("ASCII_BOX_API_KEY", "test-credential")
	bin := t.TempDir()
	// Let OpenSSH parse the private transport configuration, then execute only
	// the fixture command locally. No SSH connection is opened.
	ssh := `#!/bin/sh
for arg do
  if [ "$arg" = -G ]; then exec /usr/bin/ssh "$@"; fi
done
for arg do command="$arg"; done
exec /bin/sh -c "$command"
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, diagnostic bytes.Buffer
	app := core.App{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &diagnostic}
	if err := app.Run(t.Context(), []string{"warmup", "--provider", "boat", "--lease-id", f.leaseID, "--keep"}); err != nil {
		t.Fatal(err)
	}
	claim, err := core.ReadLeaseClaim(f.leaseID)
	if err != nil {
		t.Fatal(err)
	}
	// Core deliberately clears static-target metadata on non-static claims.
	if claim.TargetOS != "" {
		t.Fatalf("warmup retained static-target metadata: %q", claim.TargetOS)
	}
	f.prepareIDs = nil
	out.Reset()
	diagnostic.Reset()
	err = (core.App{Stdin: strings.NewReader("stdin\n"), Stdout: &out, Stderr: &diagnostic}).Run(t.Context(), []string{
		"exec", "--provider", "boat", "--id", f.leaseID, "--", "/bin/sh", "-c",
		`cat; printf '%s\n' "$1"; printf 'command stderr\n' >&2; exit 7`, "fixture", `literal $(false) ' quoted`,
	})
	if core.ExitCodeForError(err, 1) != 7 || out.String() != "stdin\nliteral $(false) ' quoted\n" || !strings.Contains(diagnostic.String(), "command stderr\n") {
		t.Fatalf("exit/streams changed: err=%v stdout=%q stderr=%q", err, out.String(), diagnostic.String())
	}
	if !reflect.DeepEqual(f.prepareIDs, []string{claim.CloudID}) || len(f.keys) != 1 {
		t.Fatalf("exec did not reuse its exact lease: prepare=%v creates=%v", f.prepareIDs, f.keys)
	}
	assertClaimRetained(t, claim)
}

func TestBoatRepositoryStopRejectsFormerOwnerAndReplaysReceipt(t *testing.T) {
	b, f, req, _ := fixedBoxFixture(t)
	lease, err := b.Acquire(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := core.ReadLeaseClaim(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	transferred := core.CloneLeaseClaim(claim)
	transferred.RepoRoot = t.TempDir()
	if _, err := core.ReplaceLeaseClaimIfUnchangedDurableAfter(claim.LeaseID, claim, transferred, nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	f.getHook = func(string) (boxData, error) { calls++; return f.box, nil }
	if err := b.StopForRepository(t.Context(), core.StopRequest{ID: claim.LeaseID}, req.Repo.Root); err == nil {
		t.Fatal("former repository owner deleted the lease")
	}
	if calls != 0 || f.deleted {
		t.Fatal("former repository owner reached provider cleanup")
	}
	f.getHook = nil
	if err := b.StopForRepository(t.Context(), core.StopRequest{ID: claim.LeaseID}, transferred.RepoRoot); err != nil {
		t.Fatal(err)
	}
	if err := b.StopForRepository(t.Context(), core.StopRequest{ID: claim.LeaseID}, transferred.RepoRoot); err != nil {
		t.Fatal(err)
	}
	if len(f.deletedIDs) != 1 {
		t.Fatalf("terminal replay repeated deletion: %v", f.deletedIDs)
	}
}

func TestBoatRepositoryStopWaitsForExecFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, f, req, _ := fixedBoxFixture(t)
		lease, err := b.Acquire(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		claim, _ := core.ReadLeaseClaim(lease.LeaseID)
		held, finish, execDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			execDone <- core.WithLeaseClaimUnchangedShared(t.Context(), claim.LeaseID, claim, func() error {
				_, err := b.ResolveExecLeaseUnderClaim(t.Context(), core.ResolveRequest{ID: claim.LeaseID, Repo: req.Repo}, claim)
				close(held)
				<-finish
				return err
			})
		}()
		<-held
		stopCtx, cancel := context.WithCancel(t.Context())
		stopped := make(chan error, 1)
		go func() { stopped <- b.StopForRepository(stopCtx, core.StopRequest{ID: claim.LeaseID}, req.Repo.Root) }()
		synctest.Wait()
		if f.deleted {
			t.Fatal("stop deleted a running execution")
		}
		cancel()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting stop did not cancel: %v", err)
		}
		close(finish)
		if err := <-execDone; err != nil {
			t.Fatal(err)
		}
		if err := b.StopForRepository(t.Context(), core.StopRequest{ID: claim.LeaseID}, req.Repo.Root); err != nil {
			t.Fatal(err)
		}
		if !f.deleted || len(f.deletedIDs) != 1 {
			t.Fatal("completed execution did not allow exact release")
		}
	})
}

func TestBoatRepositoryStopKeepsCheckpointSource(t *testing.T) {
	b, f, req, _ := fixedBoxFixture(t)
	lease, err := b.Acquire(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := core.ReadLeaseClaim(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	held := core.CloneLeaseClaim(claim)
	held.CheckpointCapture = &core.CheckpointCaptureBinding{ID: "chk_held"}
	if _, err := core.ReplaceLeaseClaimIfUnchangedDurableAfter(claim.LeaseID, claim, held, nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	f.getHook = func(string) (boxData, error) { calls++; return boxData{}, errors.New("unexpected provider access") }
	if err := b.StopForRepository(t.Context(), core.StopRequest{ID: claim.LeaseID}, req.Repo.Root); err == nil {
		t.Fatal("checkpoint source was released")
	}
	if calls != 0 || f.deleted {
		t.Fatal("checkpoint source reached native cleanup")
	}
}

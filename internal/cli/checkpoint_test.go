package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProvisionCheckpointForkReleasesWithFreshContextWhenCanceled(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := store.Reserve(checkpointRecord{ID: "chk_cancel_release", Kind: checkpointKindArchive, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	record, paths, err := store.Read(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	backend := newWatchTestBackend()
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg := Config{Provider: "watch-test"}
	_, provisionErr := app.provisionCheckpointFork(ctx, cfg, backend, backend, Repo{Root: t.TempDir(), Name: "my-app"}, record, paths, false, false, "", "", true)
	if provisionErr == nil {
		t.Fatal("provision succeeded under canceled context")
	}
	acquires, _, releases := backend.counts()
	if acquires != 1 || releases != 1 {
		t.Fatalf("acquire=%d release=%d, want 1/1", acquires, releases)
	}
	backend.mu.Lock()
	releaseCtx := backend.releaseCtx
	backend.mu.Unlock()
	if releaseCtx == nil || releaseCtx.Err() != nil {
		t.Fatalf("release used the canceled context: %v", releaseCtx)
	}
}

func TestCheckpointForkReleaseClaimOwnership(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(t *testing.T, leaseID string, acquired leaseClaim, path string, server *Server)
		wantDeletes int
		wantRefusal bool
		wantCarried bool // authorized successor was carried into the snapshot
	}{
		{
			name: "authorized same-owner update releases and deletes",
			mutate: func(t *testing.T, leaseID string, acquired leaseClaim, _ string, server *Server) {
				t.Helper()
				next := acquired
				next.Labels = map[string]string{"run": "kept"}
				updated, err := ReplaceLeaseClaimIfUnchangedDurableReturning(leaseID, acquired, next)
				if err != nil {
					t.Fatal(err)
				}
				// Authorized run update carries the exact successor generation
				// into cleanup (refresh never adopts a different revision).
				SetServerLeaseClaimSnapshot(server, updated, true)
			},
			wantDeletes: 1,
			wantCarried: true,
		},
		{
			name: "claim reassigned to another repo refuses and never deletes",
			mutate: func(t *testing.T, leaseID string, acquired leaseClaim, _ string, _ *Server) {
				t.Helper()
				next := acquired
				next.RepoRoot = filepath.Join(t.TempDir(), "hijacked")
				next.ClaimedAt = time.Now().UTC().Add(time.Second).Format(time.RFC3339)
				if _, err := ReplaceLeaseClaimIfUnchangedDurableReturning(leaseID, acquired, next); err != nil {
					t.Fatal(err)
				}
			},
			wantRefusal: true,
		},
		{
			name: "reassigned away and back with new generation refuses",
			mutate: func(t *testing.T, leaseID string, acquired leaseClaim, _ string, _ *Server) {
				t.Helper()
				foreign := acquired
				foreign.RepoRoot = filepath.Join(t.TempDir(), "hijacked")
				foreign.ClaimedAt = time.Now().UTC().Add(time.Second).Format(time.RFC3339)
				if _, err := ReplaceLeaseClaimIfUnchangedDurableReturning(leaseID, acquired, foreign); err != nil {
					t.Fatal(err)
				}
				current, err := ReadLeaseClaim(leaseID)
				if err != nil {
					t.Fatal(err)
				}
				back := acquired
				back.ClaimedAt = time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339)
				back.Labels = map[string]string{"run": "aba"}
				if _, err := ReplaceLeaseClaimIfUnchangedDurableReturning(leaseID, current, back); err != nil {
					t.Fatal(err)
				}
			},
			wantRefusal: true,
		},
		{
			name: "revoked claim refuses and never deletes",
			mutate: func(t *testing.T, leaseID string, acquired leaseClaim, _ string, _ *Server) {
				t.Helper()
				revoked := acquired
				revoked.CloudID = ""
				revoked.ClaimedAt = time.Now().UTC().Add(time.Second).Format(time.RFC3339)
				if _, err := ReplaceLeaseClaimIfUnchangedDurableReturning(leaseID, acquired, revoked); err != nil {
					t.Fatal(err)
				}
			},
			wantRefusal: true,
		},
		{
			name: "same-second reclaim refuses and never deletes",
			mutate: func(t *testing.T, leaseID string, acquired leaseClaim, _ string, _ *Server) {
				t.Helper()
				// Reclaim keeps the same whole-second ClaimedAt but mints a new
				// revision. Stale cleanup must not adopt that replacement.
				next := acquired
				next.ClaimedAt = acquired.ClaimedAt
				next.Labels = map[string]string{"run": "reclaimed"}
				updated, err := ReplaceLeaseClaimIfUnchangedDurableReturning(leaseID, acquired, next)
				if err != nil {
					t.Fatal(err)
				}
				if updated.ClaimedAt != acquired.ClaimedAt {
					t.Fatalf("ClaimedAt=%q, want same-second %q", updated.ClaimedAt, acquired.ClaimedAt)
				}
				if updated.Revision == acquired.Revision {
					t.Fatal("reclaim kept acquisition revision")
				}
			},
			wantRefusal: true,
		},
		{
			name: "missing claim uses carried snapshot and releases",
			mutate: func(t *testing.T, _ string, _ leaseClaim, path string, _ *Server) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			},
			wantDeletes: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			const leaseID = "cbx_forkrelease01"
			repoRoot := t.TempDir()
			acquired := leaseClaim{
				LeaseID: leaseID, Revision: "gen-1", Provider: "aws", ProviderScope: "us-east-1",
				CloudID: "i-123", RepoRoot: repoRoot, Slug: "fork-claim",
				// Whole-second RFC3339, matching claimLeaseForRepo formatting.
				ClaimedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339),
			}
			path, err := leaseClaimPath(leaseID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeLeaseClaimAtomic(path, acquired); err != nil {
				t.Fatal(err)
			}
			server := Server{Provider: "aws", CloudID: "i-123"}
			SetServerLeaseClaimSnapshot(&server, acquired, true)
			tc.mutate(t, leaseID, acquired, path, &server)
			backend := &checkpointForkReleaseBackend{leaseID: leaseID}
			var stderr bytes.Buffer
			app := App{Stdout: io.Discard, Stderr: &stderr}
			releaseLease := LeaseTarget{Server: server, LeaseID: leaseID}
			// Mirrors provisionCheckpointForkWithoutClaim's release gate, then the
			// fenced provider delete path (RemoveLeaseClaimIfUnchangedAfter /
			// CleanupLeaseClaimIfUnchangedAfter).
			if err := RefreshAuthorizedForkReleaseClaim(&releaseLease.Server, leaseID); err != nil {
				fmt.Fprintf(&stderr, "warning: refusing release for lease %s: %v\n", leaseID, err)
				if !errors.Is(err, ErrReleaseLeaseOwnershipChanged) {
					t.Fatalf("err=%v, want ownership-changed sentinel", err)
				}
			} else if err := app.releaseBackendLeaseBestEffort(context.Background(), backend, Config{Provider: "aws"}, releaseLease); err != nil {
				t.Fatalf("release: %v", err)
			}
			if backend.releaseCount != tc.wantDeletes {
				t.Fatalf("provider deletes=%d, want %d stderr=%s", backend.releaseCount, tc.wantDeletes, stderr.String())
			}
			got, exists, set := ServerLeaseClaimSnapshot(releaseLease.Server)
			if tc.wantRefusal {
				if !set || !exists || got.RepoRoot != repoRoot || got.Revision != acquired.Revision {
					t.Fatalf("snapshot adopted foreign/revoked generation: %#v", got)
				}
				if !strings.Contains(stderr.String(), "refusing release") || !strings.Contains(stderr.String(), "ownership changed") {
					t.Fatalf("stderr missing ownership refusal:\n%s", stderr.String())
				}
				return
			}
			if !set || !exists || got.RepoRoot != repoRoot {
				t.Fatalf("snapshot=%#v", got)
			}
			if tc.wantCarried {
				if got.Labels["run"] != "kept" || got.Revision == acquired.Revision {
					t.Fatalf("snapshot=%#v, want carried authorized successor", got)
				}
				return
			}
			if got.Revision != acquired.Revision || got.Labels["run"] != "" {
				t.Fatalf("snapshot=%#v, want unchanged carried acquisition claim", got)
			}
		})
	}
}

// TestCheckpointForkReleaseBindingsReadsResolvedTarget ensures release-time
// cleanup sees the post-resolveNetworkTarget SSH address (e.g. Tailscale), not
// the public IP captured when bindings were constructed.
func TestCheckpointForkReleaseBindingsReadsResolvedTarget(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const leaseID = "cbx_forkresolve01"
	acquired := leaseClaim{
		LeaseID: leaseID, Revision: "gen-1", Provider: "aws", ProviderScope: "us-east-1",
		CloudID: "i-123", RepoRoot: t.TempDir(), Slug: "fork-resolve",
		ClaimedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Format(time.RFC3339),
	}
	path, err := leaseClaimPath(leaseID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeLeaseClaimAtomic(path, acquired); err != nil {
		t.Fatal(err)
	}
	server := Server{Provider: "aws", CloudID: "i-123"}
	SetServerLeaseClaimSnapshot(&server, acquired, true)
	target := SSHTarget{User: "crabbox", Host: "203.0.113.10", Port: "22", TargetOS: targetLinux}
	cfg := Config{Provider: "aws"}
	backend := &recordingForkReleaseSSHBackend{checkpointForkReleaseBackend: checkpointForkReleaseBackend{leaseID: leaseID}}
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	release, _ := app.checkpointForkReleaseBindings(&server, &target, leaseID, nil, backend, &cfg)
	// Simulate resolveNetworkTarget for --network tailscale after bindings exist.
	target = SSHTarget{User: "crabbox", Host: "100.64.1.2", Port: "22", TargetOS: targetLinux}
	// cfg is also pointer-captured so applyResolvedServerConfig stays visible.
	cfg.WorkRoot = "/mnt/work-resolved"
	release(context.Background())
	if backend.releaseCount != 1 {
		t.Fatalf("provider deletes=%d, want 1", backend.releaseCount)
	}
	if backend.releaseSSH.Host != "100.64.1.2" {
		t.Fatalf("cleanup SSH host=%q, want resolved Tailscale address 100.64.1.2 (not public 203.0.113.10)", backend.releaseSSH.Host)
	}
}

type recordingForkReleaseSSHBackend struct {
	checkpointForkReleaseBackend
	releaseSSH SSHTarget
}

// Skip pre-release remote SSH hygiene so the test observes the resolved host
// without waiting on unreachable Tailscale logout / egress timeouts.
func (b *recordingForkReleaseSSHBackend) ReleaseLeaseConnectionCleanupSafe() bool {
	return false
}

func (b *recordingForkReleaseSSHBackend) ReleaseLease(ctx context.Context, req ReleaseLeaseRequest) error {
	b.releaseSSH = req.Lease.SSH
	return b.checkpointForkReleaseBackend.ReleaseLease(ctx, req)
}

func TestValidateCheckpointID(t *testing.T) {
	if got, err := validateCheckpointID("chk_abc-123_DEF"); err != nil || got != "chk_abc-123_DEF" {
		t.Fatalf("valid id got=%q err=%v", got, err)
	}
	for _, id := range []string{"", "abc", "chk_", "../chk_bad", "chk_bad/slash", "chk_bad space"} {
		t.Run(id, func(t *testing.T) {
			if _, err := validateCheckpointID(id); err == nil {
				t.Fatalf("expected %q to fail", id)
			}
		})
	}
}

func TestCheckpointCreateAppliesAzureSnapshotSKUFlag(t *testing.T) {
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	err := (App{Stdout: io.Discard, Stderr: io.Discard}).checkpointCreate(context.Background(), []string{
		"--provider", "azure",
		"--id", "cbx_missing",
		"--azure-snapshot-sku", "not-a-sku",
	})
	if err == nil || !strings.Contains(err.Error(), "azure.snapshotSKU") {
		t.Fatalf("checkpoint create error=%v, want Azure snapshot SKU validation", err)
	}
}

func TestCheckpointCreateJSONPrintsCheckpointRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointForkReleaseBackend{leaseID: "cbx_abcdef123456"}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointCreate(context.Background(), []string{
		"--provider", "aws", "--id", backend.leaseID, "--recipe-only", "--json",
	}); err != nil {
		t.Fatal(err)
	}

	var record map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &record); err != nil {
		t.Fatalf("invalid checkpoint JSON %q: %v", stdout.String(), err)
	}
	if id, ok := record["id"].(string); !ok || !strings.HasPrefix(id, checkpointIDPrefix) {
		t.Fatalf("checkpoint id=%#v", record["id"])
	}
	if record["kind"] != checkpointKindRecipe || record["leaseId"] != backend.leaseID || record["provider"] != "aws" {
		t.Fatalf("checkpoint record=%#v", record)
	}
	if _, ok := record["captureEstablished"]; ok {
		t.Fatal("metadata-only recipe attests a capture")
	}
	if workdir, ok := record["workdir"].(string); !ok || !strings.Contains(workdir, backend.leaseID) {
		t.Fatalf("checkpoint workdir=%#v", record["workdir"])
	}
	if _, ok := record["native"].(map[string]any); !ok {
		t.Fatalf("checkpoint native record=%#v", record["native"])
	}
	if strings.Contains(stdout.String(), "checkpoint created") {
		t.Fatalf("JSON output contains human progress: %q", stdout.String())
	}
}

func TestCheckpointRecordRoundTripAndListOrder(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	first := checkpointRecord{
		ID:        "chk_first",
		Kind:      checkpointKindArchive,
		CreatedAt: "2026-05-13T10:00:00Z",
		Workdir:   "/work/cbx_1/my-app",
	}
	first.Repo.Name = "my-app"
	second := first
	second.ID = "chk_second"
	second.CreatedAt = "2026-05-13T11:00:00Z"
	if _, _, err := store.Reserve(first); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve(second); err != nil {
		t.Fatal(err)
	}
	records, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].ID != "chk_second" || records[1].ID != "chk_first" {
		t.Fatalf("unexpected order: %#v", records)
	}
	got, _, err := store.Read("chk_first")
	if err != nil {
		t.Fatal(err)
	}
	if got.Workdir != first.Workdir || got.Repo.Name != "my-app" {
		t.Fatalf("round trip got=%#v", got)
	}
}

func TestCleanupUncommittedCheckpointDirOnCreateError(t *testing.T) {
	dir := t.TempDir()
	if err := cleanupUncommittedCheckpointDir(dir, false, io.ErrUnexpectedEOF); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("partial checkpoint dir still exists: err=%v", err)
	}

	committedDir := t.TempDir()
	if err := cleanupUncommittedCheckpointDir(committedDir, true, io.ErrUnexpectedEOF); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(committedDir); err != nil {
		t.Fatalf("committed checkpoint dir removed: %v", err)
	}
}

func TestCleanupUncommittedCheckpointDirReportsRemovalFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, []byte("retain"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanupUncommittedCheckpointDir(filepath.Join(file, "checkpoint"), false, io.ErrUnexpectedEOF); err == nil {
		t.Fatal("inaccessible reservation cleanup was reported successful")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "retain" {
		t.Fatalf("cleanup changed the unrelated file: %q %v", data, err)
	}
}

func TestCreateCheckpointArchiveCleansCreatedDirOnFailure(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "chk_partial")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := createCheckpointArchive(ctx, SSHTarget{User: "nobody", Host: "127.0.0.1", Port: "1", TargetOS: targetLinux}, "/work/missing", filepath.Join(dir, checkpointArchive))
	if err == nil {
		t.Fatal("expected archive failure")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("partial archive dir still exists: err=%v", err)
	}
}

func TestCheckpointInspectMissingRecord(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantJSON bool
	}{
		{name: "verified JSON", args: []string{"chk_missing", "--verify", "--json"}, wantJSON: true},
		{name: "JSON", args: []string{"chk_missing", "--json"}, wantJSON: true},
		{name: "human", args: []string{"chk_missing"}},
		{name: "verified human", args: []string{"chk_missing", "--verify"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			err := app.checkpointInspect(context.Background(), tc.args)
			if !tc.wantJSON {
				var exitErr ExitError
				if !AsExitError(err, &exitErr) || exitErr.Code != 2 || exitErr.Message != "checkpoint chk_missing not found" {
					t.Fatalf("err=%v, want unchanged exit-2 missing checkpoint error", err)
				}
				if stdout.Len() != 0 {
					t.Fatalf("stdout=%q, want empty", stdout.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var audit map[string]string
			if err := json.Unmarshal(stdout.Bytes(), &audit); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"id":            "chk_missing",
				"localState":    "missing",
				"providerState": "missing",
				"nextAction":    "forget",
			}
			if !reflect.DeepEqual(audit, want) {
				t.Fatalf("audit=%#v, want %#v", audit, want)
			}
		})
	}
}

func TestCheckpointInspectJSONPreservesRecordErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		id       string
		metadata string
		want     string
	}{
		{name: "invalid checkpoint ID", id: "missing", want: "checkpoint id must start with chk_"},
		{name: "corrupt metadata", id: "chk_corrupt", metadata: "{", want: "parse checkpoint chk_corrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			if tc.metadata != "" {
				dir, err := checkpointDir(tc.id)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, checkpointMetaFile), []byte(tc.metadata), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			if err := app.checkpointInspect(context.Background(), []string{tc.id, "--verify", "--json"}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout=%q, want empty", stdout.String())
			}
		})
	}
}

func TestCheckpointDeleteMissingRecordIsIdempotent(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "delete", args: []string{"chk_missing"}},
		{name: "local only", args: []string{"chk_missing", "--local-only"}},
		{name: "dry run", args: []string{"chk_missing", "--dry-run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			if err := app.checkpointDelete(context.Background(), tc.args); err != nil {
				t.Fatal(err)
			}
			if got, want := stdout.String(), "checkpoint absent id=chk_missing\n"; got != want {
				t.Fatalf("stdout=%q, want %q", got, want)
			}
		})
	}
}

func TestCheckpointDeleteKeepsCorruptRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := checkpointDir("chk_corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, checkpointMetaFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointDelete(context.Background(), []string{"chk_corrupt"}); err == nil {
		t.Fatal("expected corrupt checkpoint delete to fail")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("corrupt checkpoint dir removed: %v", err)
	}
}

func TestCheckpointDeleteDryRunKeepsRecordedCheckpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_delete_dryrun", Kind: checkpointKindArchive, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointDelete(context.Background(), []string{record.ID, "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "would delete checkpoint") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if _, _, err := store.Read(record.ID); err != nil {
		t.Fatalf("dry-run deleted checkpoint: %v", err)
	}
}

func TestCheckpointRestoreDryRunDoesNotResolveLease(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T10:00:00Z"
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_restore_dryrun", Kind: checkpointKindArchive, CreatedAt: "2026-05-13T10:00:00Z", LastUsedAt: lastUsedAt, Workdir: "/work/cbx_old/my-app"})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointRestore(context.Background(), []string{record.ID, "--id", "cbx_missing", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "would restore checkpoint") || !strings.Contains(stdout.String(), "cbx_missing") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	assertCheckpointLastUsedAt(t, store, record.ID, lastUsedAt)
}

func TestCheckpointRestoreDryRunUsesStoredLeaseTarget(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example-org/restore-target.git")
	t.Chdir(repo)
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T11:00:00Z"
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_restore_windows_dryrun", Kind: checkpointKindArchive, CreatedAt: "2026-05-13T11:00:00Z", LastUsedAt: lastUsedAt, Workdir: "/work/cbx_old/my-app"})
	if err != nil {
		t.Fatal(err)
	}
	leaseID := "cbx_windows_dryrun"
	cfg := defaultConfig()
	cfg.Provider = "aws"
	server := Server{Provider: "aws", CloudID: "i-windows", Labels: map[string]string{
		"provider":     "aws",
		"target":       targetWindows,
		"windows_mode": windowsModeNormal,
		"work_root":    `C:\crabbox`,
	}}
	if err := ClaimLeaseTargetForRepoConfig(leaseID, "windows-dryrun", cfg, server, SSHTarget{}, repo, time.Minute, false); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointRestore(context.Background(), []string{record.ID, "--id", leaseID, "--provider", "aws", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), `workdir=C:\crabbox\`+leaseID+`\restore-target`) {
		t.Fatalf("stdout=%q", stdout.String())
	}
	assertCheckpointLastUsedAt(t, store, record.ID, lastUsedAt)
}

func TestCheckpointRestoreUpdatesLastUsedAtOnSuccess(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("POSIX fake SSH helper")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	tools := t.TempDir()
	writeExecutable(t, filepath.Join(tools, "ssh"), "#!/bin/sh\ncat >/dev/null\n")
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))

	backend := &checkpointForkReleaseBackend{leaseID: "cbx_restore_success"}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })

	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T11:30:00Z"
	record, _, err := store.Reserve(checkpointRecord{
		ID:          "chk_restore_success",
		Kind:        checkpointKindArchive,
		CreatedAt:   "2026-05-13T11:30:00Z",
		LastUsedAt:  lastUsedAt,
		ArchivePath: checkpointArchive,
		Workdir:     "/work/cbx_source/my-app",
	})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := store.Paths(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Archive, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointRestore(context.Background(), []string{record.ID, "--id", backend.leaseID, "--provider", "aws"}); err != nil {
		t.Fatal(err)
	}
	stored, _, err := store.Read(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastUsedAt == lastUsedAt {
		t.Fatal("successful restore did not update lastUsedAt")
	}
}

// TestCheckpointRestoreDockerCommitDoesNotPointAtFork is the round-10 regression:
func TestCheckpointRestoreDockerCommitPointsAtFork(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{ID: "chk_dc_restore", Kind: checkpointKindDockerCommit, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	record.Native.ImageID = "sha256:deadbeef"
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err = app.checkpointRestore(context.Background(), []string{record.ID, "--id", "cbx_x"})
	if err == nil {
		t.Fatal("expected restore of a docker-commit checkpoint to be unsupported")
	}
	msg := err.Error()
	if !strings.Contains(msg, "checkpoint fork") {
		t.Fatalf("docker-commit restore guidance should point at fork, got %q", msg)
	}
	if strings.Contains(msg, "VM image") {
		t.Fatalf("docker-commit image must not be called a VM image, got %q", msg)
	}
	// Must point at commands that actually exist: `inspect <id> --verify` and
	// `delete <id>` (there is no `checkpoint verify` subcommand).
	if !strings.Contains(msg, "checkpoint inspect") || !strings.Contains(msg, "--verify") {
		t.Fatalf("guidance should point at `checkpoint inspect <id> --verify`, got %q", msg)
	}
	if !strings.Contains(msg, "checkpoint delete") {
		t.Fatalf("guidance should point at `checkpoint delete <id>`, got %q", msg)
	}
}

func TestCheckpointForkDryRunDoesNotAcquireLease(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T12:00:00Z"
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_fork_dryrun", Kind: checkpointKindArchive, CreatedAt: "2026-05-13T12:00:00Z", LastUsedAt: lastUsedAt})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointFork(context.Background(), []string{record.ID, "--provider", "local-container", "--dry-run", "--slug", "fork-dryrun"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "would fork checkpoint") || !strings.Contains(stdout.String(), "fork-dryrun") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	assertCheckpointLastUsedAt(t, store, record.ID, lastUsedAt)
}

func TestCheckpointForkArchiveDryRunRequiresProviderIntent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_fork_no_provider", Kind: checkpointKindArchive, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	err = (App{Stdout: io.Discard, Stderr: io.Discard}).checkpointFork(context.Background(), []string{record.ID, "--dry-run"})
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 2 || exitErr.Message != providerSelectionRequiredDiagnostic {
		t.Fatalf("error=%v, want exit 2 %q", err, providerSelectionRequiredDiagnostic)
	}
}

func TestCheckpointForkNativeDryRunUsesRecordedProvider(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T13:00:00Z"
	record := checkpointRecord{ID: "chk_native_recorded_provider", Kind: checkpointKindDockerCommit, CreatedAt: "2026-05-13T13:00:00Z", LastUsedAt: lastUsedAt, TargetOS: targetLinux}
	record.Native.ImageID = "sha256:checkpoint"
	record.Native.Direct = true
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{record.ID, "--dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "provider=local-container") {
		t.Fatalf("stdout=%q", stdout.String())
	}
	assertCheckpointLastUsedAt(t, store, record.ID, lastUsedAt)
}

func TestCheckpointForkParallelsTemplateDryRunConfigMarksProviderIntent(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	defaults := defaultConfig()
	fs := newFlagSet("checkpoint fork parallels dry run", io.Discard)
	leaseFlags := registerLeaseCreateFlags(fs, defaults)
	_ = fs.String("parallels-template", "", "")
	if err := parseFlags(fs, []string{"--parallels-template", "win"}); err != nil {
		t.Fatal(err)
	}
	*leaseFlags.Provider = "parallels"
	cfg, err := loadCheckpointForkParallelsConfig(fs, leaseFlags)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "parallels" || cfg.providerSelectionSource != providerSelectionFlag || !providerSelectionIsActionable(cfg) {
		t.Fatalf("provider=%q source=%q", cfg.Provider, cfg.providerSelectionSource)
	}
}

func TestCheckpointForkDryRunFansOutRequestedSlug(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T14:00:00Z"
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_fork_fanout", Kind: checkpointKindArchive, CreatedAt: "2026-05-13T14:00:00Z", LastUsedAt: lastUsedAt})
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointFork(context.Background(), []string{record.ID, "--provider", "local-container", "--dry-run", "--count", "3", "--slug", "Fork Smoke"}); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{
		"slug=fork-smoke-1 keep=true index=1/3",
		"slug=fork-smoke-2 keep=true index=2/3",
		"slug=fork-smoke-3 keep=true index=3/3",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "would fork checkpoint"); got != 3 {
		t.Fatalf("dry-run fork lines=%d, want 3:\n%s", got, out)
	}
	assertCheckpointLastUsedAt(t, store, record.ID, lastUsedAt)
}

func TestCheckpointForkDryRunFansOutCommand(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	const lastUsedAt = "2026-05-14T15:00:00Z"
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_fork_run_fanout", Kind: checkpointKindArchive, CreatedAt: "2026-05-13T15:00:00Z", LastUsedAt: lastUsedAt})
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	err = app.checkpointFork(context.Background(), []string{
		record.ID, "--provider", "local-container", "--dry-run", "--count", "2", "--slug", "Fanout",
		"--", "pnpm", "test", "--", "--shard", "{{index}}/{{total}}", "--lease", "{{lease}}", "--slug", "{{slug}}",
	})
	if err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{
		`slug=fanout-1 keep=true index=1/2 command="pnpm test -- --shard 1/2 --lease '' --slug fanout-1"`,
		`slug=fanout-2 keep=true index=2/2 command="pnpm test -- --shard 2/2 --lease '' --slug fanout-2"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out)
		}
	}
	assertCheckpointLastUsedAt(t, store, record.ID, lastUsedAt)
}

func TestCheckpointForkRejectsInvalidCount(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err := app.checkpointFork(context.Background(), []string{"chk_missing", "--count", "0"})
	if err == nil || !strings.Contains(err.Error(), "--count must be at least 1") {
		t.Fatalf("err=%v", err)
	}
}

func TestCheckpointForkRejectsInvalidFlagCombinations(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "fixed lease cannot fan out",
			args: []string{"chk_missing", "--lease-id", "cbx_abcdef123456", "--count", "2"},
			want: "--lease-id cannot be combined with --count greater than 1",
		},
		{
			name: "fixed lease must remain retained",
			args: []string{"chk_missing", "--lease-id", "cbx_abcdef123456", "--keep=false"},
			want: "--lease-id cannot be combined with --keep=false",
		},
		{
			name: "fixed lease must be canonical",
			args: []string{"chk_missing", "--lease-id", "cbx_NOT_CANONICAL"},
			want: "--lease-id must match cbx_<12 lowercase hex characters>",
		},
		{
			name: "explicitly empty fixed lease fails closed",
			args: []string{"chk_missing", "--lease-id="},
			want: "--lease-id must match cbx_<12 lowercase hex characters>",
		},
		{
			name: "whitespace-only fixed lease fails closed",
			args: []string{"chk_missing", "--lease-id", "   "},
			want: "--lease-id must match cbx_<12 lowercase hex characters>",
		},
		{
			name: "direct parallels snapshots reject fixed leases",
			args: []string{"--provider", "parallels", "--id", "source-vm", "--snapshot", "baseline", "--lease-id", "cbx_abcdef123456"},
			want: "provider=parallels does not support --lease-id fork with a direct snapshot",
		},
		{
			name: "fixed leases reject side-effecting fork commands",
			args: []string{"chk_missing", "--lease-id", "cbx_abcdef123456", "--", "npm", "test"},
			want: "--lease-id cannot be combined with checkpoint fork commands",
		},
		{
			name: "fixed leases reject unbound workdir overrides",
			args: []string{"chk_missing", "--lease-id", "cbx_abcdef123456", "--workdir", "/tmp/another-workdir"},
			want: "--lease-id cannot be combined with --workdir",
		},
		{
			name: "JSON dry runs have no resulting lease",
			args: []string{"chk_missing", "--json", "--dry-run"},
			want: "--json cannot be combined with --dry-run",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			err := app.checkpointFork(context.Background(), tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("usage failure wrote stdout: %q", stdout.String())
			}
		})
	}
}

func TestCheckpointForkFixedLeaseRejectsUnsupportedBackend(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointForkReleaseBackend{leaseID: "cbx_abcdef123456"}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	record := createCheckpointForkTestRecord(t, "chk_unsupported_fixed", backend.leaseID)

	var stdout bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{
		record.ID, "--lease-id", backend.leaseID, "--json",
	})
	if err == nil || !strings.Contains(err.Error(), "provider=aws does not support --lease-id fork") {
		t.Fatalf("error=%v", err)
	}
	if backend.acquireCalls != 0 {
		t.Fatalf("unsupported provider acquired %d leases", backend.acquireCalls)
	}
	if stdout.Len() != 0 {
		t.Fatalf("unsupported provider wrote stdout: %q", stdout.String())
	}
}

func TestCheckpointForkFixedLeaseRejectsNonNativeCheckpoints(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		want string
	}{
		{name: "archive", kind: checkpointKindArchive, want: "archive checkpoints do not support --lease-id"},
		{name: "recipe", kind: checkpointKindRecipe, want: "checkpoint kind=recipe does not support --lease-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			store, err := defaultCheckpointStore()
			if err != nil {
				t.Fatal(err)
			}
			record, _, err := store.Reserve(checkpointRecord{ID: "chk_fixed_" + tc.name, Kind: tc.kind})
			if err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			err = (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{
				record.ID, "--lease-id", "cbx_abcdef123456", "--json",
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v", err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("non-native rejection wrote stdout: %q", stdout.String())
			}
		})
	}
}

func TestCheckpointForkJSONAndFixedLeaseReplay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count       int
		fixedID     string
		replay      bool
		wantCreates int
	}{
		{name: "single fixed lease adopts on replay", count: 1, fixedID: "cbx_abcdef123456", replay: true, wantCreates: 1},
		{name: "fanout returns JSON array", count: 2, wantCreates: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
			t.Setenv("CRABBOX_COORDINATOR", "")
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
			backend := &checkpointFixedForkBackend{checkpointForkReleaseBackend: &checkpointForkReleaseBackend{}}
			testAWSBackendOverride = backend
			t.Cleanup(func() { testAWSBackendOverride = nil })
			record := createCheckpointForkTestRecord(t, "chk_json_fork", "")

			args := []string{record.ID, "--json", "--slug", "fork-smoke"}
			if tc.count > 1 {
				args = append(args, "--count", strconv.Itoa(tc.count))
			}
			if tc.fixedID != "" {
				args = append(args, "--lease-id", tc.fixedID)
			}
			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			if err := app.checkpointFork(context.Background(), args); err != nil {
				t.Fatal(err)
			}
			first := append([]byte(nil), stdout.Bytes()...)
			assertCheckpointForkJSON(t, first, record.ID, tc.count, tc.fixedID)
			if tc.replay {
				stdout.Reset()
				if err := app.checkpointFork(context.Background(), args); err != nil {
					t.Fatalf("fixed lease replay failed: %v", err)
				}
				assertCheckpointForkJSON(t, stdout.Bytes(), record.ID, tc.count, tc.fixedID)
				if !bytes.Equal(first, stdout.Bytes()) {
					t.Fatalf("fixed replay changed output:\nfirst: %sreplay: %s", first, stdout.Bytes())
				}
			}
			if backend.creates != tc.wantCreates {
				t.Fatalf("created %d provider resources, want %d", backend.creates, tc.wantCreates)
			}
			if strings.Contains(stdout.String(), "checkpoint forked") {
				t.Fatalf("JSON output contains human progress: %q", stdout.String())
			}
		})
	}
}

func TestCheckpointForkNativeWindowsJSONHasNoManagedWorkdir(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointFixedForkBackend{checkpointForkReleaseBackend: &checkpointForkReleaseBackend{}}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	record := createCheckpointForkTestRecord(t, "chk_windows_json", "")
	record.TargetOS = targetWindows
	record.WindowsMode = windowsModeNormal
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(record); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{
		record.ID, "--lease-id", "cbx_abcdef123456", "--json",
	}); err != nil {
		t.Fatal(err)
	}
	var result checkpointForkResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("invalid native Windows JSON %q: %v", stdout.String(), err)
	}
	if result.CheckpointID != record.ID || result.Workdir != "" {
		t.Fatalf("native Windows fork result=%#v", result)
	}
}

func TestCheckpointForkFixedLeaseRejectsDifferentCheckpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointFixedForkBackend{checkpointForkReleaseBackend: &checkpointForkReleaseBackend{}}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	first := createCheckpointForkTestRecord(t, "chk_fixed_first", "")
	second := createCheckpointForkTestRecord(t, "chk_fixed_second", "")
	const leaseID = "cbx_abcdef123456"
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointFork(context.Background(), []string{first.ID, "--lease-id", leaseID, "--slug", "fixed-fork"}); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{
		second.ID, "--lease-id", leaseID, "--slug", "fixed-fork", "--json",
	})
	if err == nil || !strings.Contains(err.Error(), first.ID) || !strings.Contains(err.Error(), second.ID) {
		t.Fatalf("checkpoint mismatch error=%v", err)
	}
	if backend.creates != 1 || backend.releaseCount != 0 {
		t.Fatalf("mismatched fork creates=%d releases=%d, want 1/0", backend.creates, backend.releaseCount)
	}
	if stdout.Len() != 0 {
		t.Fatalf("checkpoint mismatch wrote stdout: %q", stdout.String())
	}
}

func TestCheckpointForkFixedLeaseReplayPreservesRelocatedWorkdir(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("POSIX fake SSH helper")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	workRoot := filepath.Join(t.TempDir(), "work")
	t.Setenv("CRABBOX_WORK_ROOT", workRoot)
	tools := t.TempDir()
	writeExecutable(t, filepath.Join(tools, "ssh"), "#!/bin/sh\nfor arg; do remote=\"$arg\"; done\nexec /bin/sh -c \"$remote\"\n")
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	backend := &checkpointFixedForkBackend{checkpointForkReleaseBackend: &checkpointForkReleaseBackend{}}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	record := createCheckpointForkTestRecord(t, "chk_relocated_replay", "")
	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(workRoot, "cbx_source", repo.Name)
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "state.txt"), []byte("checkpoint state"), 0o600); err != nil {
		t.Fatal(err)
	}
	record.Workdir = source
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(record); err != nil {
		t.Fatal(err)
	}
	const leaseID = "cbx_abcdef123456"
	args := []string{record.ID, "--lease-id", leaseID, "--slug", "relocated", "--json"}
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointFork(context.Background(), args); err != nil {
		t.Fatalf("initial native fork failed: %v", err)
	}
	destination := filepath.Join(workRoot, leaseID, repo.Name)
	payloadPath := filepath.Join(destination, "state.txt")
	if err := os.WriteFile(payloadPath, []byte("work completed after initial fork"), 0o600); err != nil {
		t.Fatalf("initial fork did not relocate workdir: %v", err)
	}
	stdout.Reset()
	if err := app.checkpointFork(context.Background(), args); err != nil {
		t.Fatalf("native fork replay failed after source relocation: %v", err)
	}
	data, err := os.ReadFile(payloadPath)
	if err != nil || string(data) != "work completed after initial fork" {
		t.Fatalf("replay changed existing work: data=%q err=%v", data, err)
	}
	if backend.creates != 1 {
		t.Fatalf("provider resources created=%d, want 1", backend.creates)
	}
	var result checkpointForkResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.Workdir != destination {
		t.Fatalf("replay JSON result=%#v err=%v", result, err)
	}
}

func TestFixedLeaseCreateIntentBindsCheckpointIdentity(t *testing.T) {
	for _, tc := range []struct {
		name             string
		firstCheckpoint  string
		replayCheckpoint string
		wantError        bool
	}{
		{name: "same checkpoint adopts", firstCheckpoint: "chk_first", replayCheckpoint: "chk_first"},
		{name: "different checkpoint fails closed", firstCheckpoint: "chk_first", replayCheckpoint: "chk_second", wantError: true},
		{name: "ordinary warmup cannot adopt checkpoint fork", firstCheckpoint: "chk_first", wantError: true},
		{name: "checkpoint fork cannot adopt ordinary warmup", replayCheckpoint: "chk_second", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			const leaseID = "cbx_abcdef123456"
			kind := FixedLeaseKind{ClaimProvider: "checkpoint-test-fixed", IntentVersion: 1, Label: "checkpoint test"}
			opts := FixedAcquireOptions{
				Kind: kind, LeaseID: leaseID, CheckpointID: tc.firstCheckpoint,
				RepoRoot: t.TempDir(), TargetOS: targetLinux,
			}
			creates := 0
			prepare := func(context.Context, *LeaseClaim, bool) (FixedLeaseBinding, error) {
				return FixedLeaseBinding{ProviderScope: "checkpoint-test-scope", Fingerprint: "fixed-test-fingerprint", Slug: "fixed-test"}, nil
			}
			acquire := func(_ context.Context, _ *LeaseClaim, intent *FixedCreateIntent, _ func() error) (LeaseTarget, error) {
				if intent.State == "prepared" {
					creates++
				}
				return LeaseTarget{
					LeaseID: leaseID,
					Server:  Server{Provider: "checkpoint-test", CloudID: "server-fixed", Labels: map[string]string{"slug": "fixed-test"}},
					SSH:     SSHTarget{Host: "checkpoint.example.test", Port: "22"},
				}, nil
			}
			first, err := AcquireFixedLease(opts, prepare, acquire, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			claim, err := ReadLeaseClaim(leaseID)
			if err != nil || claim.FixedCreateIntent == nil || claim.FixedCreateIntent.CheckpointID != tc.firstCheckpoint {
				t.Fatalf("durable checkpoint intent=%#v err=%v", claim.FixedCreateIntent, err)
			}
			snapshot, exists, set := ServerLeaseClaimSnapshot(first.Server)
			if !set || !exists || !reflect.DeepEqual(snapshot, claim) {
				t.Fatalf("acquisition did not carry its committed claim: set=%t exists=%t", set, exists)
			}
			opts.CheckpointID = tc.replayCheckpoint
			replayed, err := AcquireFixedLease(opts, prepare, acquire, context.Background())
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), blank(tc.firstCheckpoint, "<none>")) || !strings.Contains(err.Error(), blank(tc.replayCheckpoint, "<none>")) {
					t.Fatalf("checkpoint mismatch error=%v", err)
				}
			} else if err != nil || replayed.Server.CloudID != first.Server.CloudID {
				t.Fatalf("replayed=%#v err=%v", replayed, err)
			}
			if creates != 1 {
				t.Fatalf("provider resources created=%d, want 1", creates)
			}
		})
	}
}

func TestCheckpointForkJSONReportsAcquiredLeasesWhenFanoutFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointFixedForkBackend{
		checkpointForkReleaseBackend: &checkpointForkReleaseBackend{},
		failOnAcquire:                2,
	}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	record := createCheckpointForkTestRecord(t, "chk_partial_json_fork", "")

	var stdout bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{
		record.ID, "--json", "--count", "2", "--slug", "fork-smoke",
	})
	if err == nil || !strings.Contains(err.Error(), "second provider acquisition failed") {
		t.Fatalf("fanout error=%v", err)
	}
	var records []map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &records); err != nil {
		t.Fatalf("invalid partial fork JSON %q: %v", stdout.String(), err)
	}
	if len(records) != 1 || records[0]["checkpointId"] != record.ID || records[0]["leaseId"] != "cbx_000000000001" {
		t.Fatalf("partial fork records=%#v", records)
	}
	if backend.creates != 1 {
		t.Fatalf("created %d provider resources, want 1", backend.creates)
	}
}

func TestCheckpointForkJSONReportsLeaseWhenArchiveRestoreFails(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointFixedForkBackend{checkpointForkReleaseBackend: &checkpointForkReleaseBackend{}}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_missing_archive", Kind: checkpointKindArchive})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err = (App{Stdout: &stdout, Stderr: io.Discard}).checkpointFork(context.Background(), []string{
		record.ID, "--provider", "aws", "--json", "--slug", "archive-fork",
	})
	if err == nil || !strings.Contains(err.Error(), "read checkpoint archive") {
		t.Fatalf("archive restore error=%v", err)
	}
	var result checkpointForkResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("invalid recoverable fork JSON %q: %v", stdout.String(), err)
	}
	if result.CheckpointID != record.ID || result.LeaseID != "cbx_000000000001" || result.Provider != "aws" {
		t.Fatalf("recoverable fork result=%#v", result)
	}
	if backend.releaseCount != 1 {
		t.Fatalf("archive rollback releases=%d, want 1", backend.releaseCount)
	}
}

func TestCheckpointForkFailedFixedLeaseReplayPreservesAdoptedLease(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointFixedForkBackend{checkpointForkReleaseBackend: &checkpointForkReleaseBackend{}}
	testAWSBackendOverride = backend
	t.Cleanup(func() { testAWSBackendOverride = nil })
	const leaseID = "cbx_abcdef123456"
	record := createCheckpointForkTestRecord(t, "chk_preserve_fixed_replay", "")
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointFork(context.Background(), []string{
		record.ID, "--lease-id", leaseID, "--slug", "preserve-replay",
	}); err != nil {
		t.Fatal(err)
	}
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, paths, err := store.Read(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	failingRoot := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(failingRoot, []byte("block checkpoint metadata writes"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Provider = "aws"
	results := []checkpointForkResult{}
	err = app.checkpointForkRecordOnce(
		context.Background(), cfg, backend, backend, repo, checkpointStore{root: failingRoot},
		&record, paths, true, false, leaseID, "preserve-replay", "", true, checkpointForkRunOptions{JSON: true, Results: &results},
	)
	if err == nil {
		t.Fatal("fixed lease replay succeeded despite checkpoint metadata failure")
	}
	if backend.creates != 1 || backend.releaseCount != 0 {
		t.Fatalf("fixed lease creates=%d releases=%d, want 1/0", backend.creates, backend.releaseCount)
	}
	if _, exists, err := ReadLeaseClaimWithPresence(leaseID); err != nil || !exists {
		t.Fatalf("adopted fixed lease claim exists=%t err=%v", exists, err)
	}
	if len(results) != 1 || results[0].LeaseID != leaseID || results[0].CheckpointID != record.ID {
		t.Fatalf("retained fixed lease was not reported for recovery: %#v", results)
	}
}

func createCheckpointForkTestRecord(t *testing.T, checkpointID, workdirLeaseID string) checkpointRecord {
	t.Helper()
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{
		ID:          checkpointID,
		Kind:        checkpointKindAWSAMI,
		TargetOS:    targetLinux,
		WindowsMode: windowsModeNormal,
	}
	if workdirLeaseID != "" {
		record.Workdir = remoteJoin(defaultConfig(), workdirLeaseID, repo.Name)
	}
	record.Native.ImageID = "ami-12345678"
	record, _, err = store.Reserve(record)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func assertCheckpointForkJSON(t *testing.T, data []byte, checkpointID string, count int, fixedID string) {
	t.Helper()
	var records []map[string]any
	if count == 1 {
		var record map[string]any
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatalf("invalid single-fork JSON %q: %v", data, err)
		}
		records = []map[string]any{record}
	} else if err := json.Unmarshal(data, &records); err != nil {
		t.Fatalf("invalid fork-array JSON %q: %v", data, err)
	}
	if len(records) != count {
		t.Fatalf("fork records=%d, want %d", len(records), count)
	}
	for i, record := range records {
		if record["checkpointId"] != checkpointID || record["provider"] != "aws" {
			t.Fatalf("fork record=%#v", record)
		}
		leaseID, ok := record["leaseId"].(string)
		if !ok || !canonicalLeaseIDPattern.MatchString(leaseID) || fixedID != "" && leaseID != fixedID {
			t.Fatalf("fork lease id=%#v, fixed id=%q", record["leaseId"], fixedID)
		}
		wantSlug := checkpointForkFanoutSlug("fork-smoke", i+1, count)
		if record["slug"] != wantSlug {
			t.Fatalf("fork slug=%#v, want %q", record["slug"], wantSlug)
		}
		if workdir, ok := record["workdir"].(string); !ok || !strings.Contains(workdir, leaseID) {
			t.Fatalf("fork workdir=%#v", record["workdir"])
		}
	}
}

func TestSplitCheckpointForkRunArgs(t *testing.T) {
	forkArgs, runArgs := splitCheckpointForkRunArgs([]string{"chk_123", "--count", "2", "--", "pnpm", "test", "--grep", "slow"})
	if got, want := strings.Join(forkArgs, " "), "chk_123 --count 2"; got != want {
		t.Fatalf("fork args=%q, want %q", got, want)
	}
	if got, want := strings.Join(runArgs, " "), "pnpm test --grep slow"; got != want {
		t.Fatalf("run args=%q, want %q", got, want)
	}
}

func TestCheckpointForkRunCommandExpandsPlaceholders(t *testing.T) {
	got := checkpointForkRunCommand(
		[]string{"pnpm", "test", "--shard", "{{index}}/{{total}}", "--lease", "{{lease}}", "--slug", "{{slug}}"},
		checkpointForkRunContext{Index: 3, Total: 12, LeaseID: "cbx_abc123", Slug: "fanout-03"},
	)
	want := []string{"pnpm", "test", "--shard", "3/12", "--lease", "cbx_abc123", "--slug", "fanout-03"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("command=%q, want %q", got, want)
	}
}

func TestCheckpointForkFanoutSlugTruncatesToLeaseLimit(t *testing.T) {
	base := strings.Repeat("a", maxRequestedLeaseSlugLength)
	got := checkpointForkFanoutSlug(base, 12, 12)
	if len(got) > maxRequestedLeaseSlugLength {
		t.Fatalf("slug length=%d, want <= %d", len(got), maxRequestedLeaseSlugLength)
	}
	if !strings.HasSuffix(got, "-12") {
		t.Fatalf("slug=%q, want -12 suffix", got)
	}
}

func TestCheckpointDeleteParallelsSnapshotRejectsLocalOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err := app.checkpointDelete(context.Background(), []string{
		"--provider", "parallels",
		"--id", "Ubuntu 25.10",
		"--snapshot", "fresh",
		"--local-only",
	})
	if err == nil || !strings.Contains(err.Error(), "--local-only applies only to recorded checkpoints") {
		t.Fatalf("err=%v", err)
	}
}

func TestParallelsSnapshotCheckpointViewMarksForkablePoweroffOnly(t *testing.T) {
	poweredOff := parallelsSnapshotCheckpointView("vm1", ParallelsSnapshot{
		ID:      "{snap1}",
		Name:    "known-good",
		Date:    "2026-03-12 13:55:00",
		State:   "poweroff",
		Current: true,
		Parent:  "{parent}",
	})
	if !poweredOff.Forkable || poweredOff.Reason != "" || poweredOff.Source != "vm1" {
		t.Fatalf("poweredOff=%#v", poweredOff)
	}

	poweredOn := parallelsSnapshotCheckpointView("vm1", ParallelsSnapshot{ID: "{snap2}", Name: "live", State: "poweron"})
	if poweredOn.Forkable || !strings.Contains(poweredOn.Reason, "power-off") {
		t.Fatalf("poweredOn=%#v", poweredOn)
	}
}

func TestDirectParallelsCheckpointRefusesRunningVMWithNoReboot(t *testing.T) {
	runner := &checkpointParallelsRunner{vmState: "running", snapshotState: "poweroff"}
	_, err := (directParallelsCheckpointDriver{Runner: runner}).Create(context.Background(), NativeCheckpointCreateRequest{
		Config:   Config{Provider: "parallels"},
		Server:   Server{CloudID: "vm1", Labels: map[string]string{}},
		LeaseID:  "cbx_123",
		RepoName: "my-app",
		NoReboot: true,
	})
	if err == nil || !strings.Contains(err.Error(), "require a powered-off VM") {
		t.Fatalf("err=%v", err)
	}
	if runner.called("stop") || runner.called("snapshot") {
		t.Fatalf("unexpected mutating command: %#v", runner.commands)
	}
}

func TestDirectParallelsCheckpointStopsAndRestartsForForkableSnapshot(t *testing.T) {
	runner := &checkpointParallelsRunner{vmState: "running", snapshotState: "poweroff"}
	image, err := (directParallelsCheckpointDriver{Runner: runner}).Create(context.Background(), NativeCheckpointCreateRequest{
		Config:   Config{Provider: "parallels"},
		Server:   Server{CloudID: "vm1", Labels: map[string]string{}},
		LeaseID:  "cbx_123",
		RepoName: "my-app",
		NoReboot: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if image.ID != "{snap1}" || image.State != "poweroff" {
		t.Fatalf("image=%#v", image)
	}
	for _, want := range []string{"stop", "snapshot", "snapshot-list", "start"} {
		if !runner.called(want) {
			t.Fatalf("missing %s command: %#v", want, runner.commands)
		}
	}
}

func TestParallelsSnapshotCheckpointViewsTreeAndFilters(t *testing.T) {
	snapshots := []ParallelsSnapshot{
		{ID: "{child}", Name: "child", Parent: "{root}", Date: "2026-01-02", State: "poweroff"},
		{ID: "{root}", Name: "root", Date: "2026-01-01", State: "poweron"},
		{ID: "{sibling}", Name: "sibling", Parent: "{root}", Date: "2026-01-03", State: "poweron", Current: true},
	}
	views := parallelsSnapshotCheckpointViews("vm1", snapshots, checkpointParallelsListOptions{Tree: true})
	if len(views) != 3 || views[0].Name != "root" || views[1].Name != "child" || views[1].Depth != 1 {
		t.Fatalf("views=%#v", views)
	}
	views = parallelsSnapshotCheckpointViews("vm1", snapshots, checkpointParallelsListOptions{Tree: true, ForkableOnly: true})
	if len(views) != 1 || views[0].Name != "child" {
		t.Fatalf("forkable views=%#v", views)
	}
	views = parallelsSnapshotCheckpointViews("vm1", snapshots, checkpointParallelsListOptions{Tree: true, CurrentOnly: true})
	if len(views) != 1 || views[0].Name != "sibling" {
		t.Fatalf("current views=%#v", views)
	}
}

func TestApplyParallelsCheckpointHostConfigPreservesFleetHostAuth(t *testing.T) {
	cfg := baseConfig()
	cfg.Provider = "ssh"
	cfg.Parallels.Hosts = []ParallelsHostConfig{{
		Name:       "mac-fleet-1",
		Host:       "mac-host.example.net",
		User:       "builder",
		Key:        "~/.ssh/mac-host",
		VMRoot:     "/Users/builder/Parallels",
		hostSource: credentialSourceTrustedFile,
		keySource:  credentialSourceTrustedFile,
	}}
	record := checkpointRecord{Kind: checkpointKindParallels}
	record.Native.Region = "mac-host.example.net"

	applyParallelsCheckpointHostConfig(&cfg, record)
	if cfg.Provider != "parallels" || cfg.Parallels.Host != "mac-host.example.net" || cfg.Parallels.HostUser != "builder" || cfg.Parallels.HostKey != "~/.ssh/mac-host" || cfg.Parallels.VMRoot != "/Users/builder/Parallels" || cfg.Parallels.SelectedHost != "mac-fleet-1" {
		t.Fatalf("cfg=%#v", cfg.Parallels)
	}
	if got := parallelsHostRefForConfig(cfg); got != "mac-fleet-1" {
		t.Fatalf("host ref=%q", got)
	}
	if cfg.credentialProvenance.parallelsHost != credentialSourceTrustedFile || cfg.credentialProvenance.parallelsHostKey != credentialSourceTrustedFile {
		t.Fatalf("provenance=%#v", cfg.credentialProvenance)
	}
}

func TestApplyParallelsCheckpointHostConfigPreservesRepositoryProvenance(t *testing.T) {
	cfg := baseConfig()
	cfg.Parallels.Hosts = []ParallelsHostConfig{{
		Name:       "repo-fleet",
		Host:       "repo.example.test",
		hostSource: credentialSourceRepository,
	}}
	record := checkpointRecord{Kind: checkpointKindParallels}
	record.Native.Region = "repo-fleet"

	applyParallelsCheckpointHostConfig(&cfg, record)
	if err := validateProviderCredentialDestination(cfg); err == nil || !strings.Contains(err.Error(), "parallels.host") {
		t.Fatalf("repository checkpoint host error=%v", err)
	}
}

func TestCheckpointInspectVerifyArchiveStates(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := store.Reserve(checkpointRecord{
		ID:          "chk_archive",
		Kind:        checkpointKindArchive,
		CreatedAt:   "2026-05-13T10:00:00Z",
		ArchivePath: checkpointArchive,
	})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := store.Paths(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Archive, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointInspect(context.Background(), []string{record.ID, "--verify", "--json"}); err != nil {
		t.Fatal(err)
	}
	var audit checkpointAudit
	if err := json.Unmarshal(stdout.Bytes(), &audit); err != nil {
		t.Fatal(err)
	}
	if audit.LocalState != "available" || audit.ProviderState != "not_applicable" || audit.NextAction != "restore_or_fork" {
		t.Fatalf("audit=%#v", audit)
	}

	if err := os.Remove(paths.Archive); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := app.checkpointInspect(context.Background(), []string{record.ID, "--verify", "--json"}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &audit); err != nil {
		t.Fatal(err)
	}
	if audit.LocalState != "missing_archive" || audit.NextAction != "delete_or_recreate" {
		t.Fatalf("missing archive audit=%#v", audit)
	}
}

func TestCheckpointPruneDryRunAndDelete(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	oldRecord, _, err := store.Reserve(checkpointRecord{
		ID:        "chk_old",
		Kind:      checkpointKindArchive,
		CreatedAt: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve(checkpointRecord{
		ID:        "chk_new",
		Kind:      checkpointKindArchive,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointPrune(context.Background(), []string{"--older-than", "24h", "--kind", "archive", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "would delete id=chk_old") {
		t.Fatalf("dry-run stdout=%q", stdout.String())
	}
	if _, _, err := store.Read(oldRecord.ID); err != nil {
		t.Fatalf("dry-run deleted checkpoint: %v", err)
	}

	stdout.Reset()
	if err := app.checkpointPrune(context.Background(), []string{"--older-than", "24h", "--kind", "archive"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "checkpoint pruned id=chk_old") {
		t.Fatalf("prune stdout=%q", stdout.String())
	}
	if _, _, err := store.Read(oldRecord.ID); err == nil {
		t.Fatal("old checkpoint still exists")
	}
	if _, _, err := store.Read("chk_new"); err != nil {
		t.Fatalf("new checkpoint removed: %v", err)
	}
}

func TestCheckpointPruneUnusedForComposesWithAgeAndKind(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	records := []checkpointRecord{
		{ID: "chk_old_unused_archive", Kind: checkpointKindArchive, CreatedAt: now.Add(-96 * time.Hour).Format(time.RFC3339), LastUsedAt: now.Add(-72 * time.Hour).Format(time.RFC3339)},
		{ID: "chk_old_used_archive", Kind: checkpointKindArchive, CreatedAt: now.Add(-96 * time.Hour).Format(time.RFC3339), LastUsedAt: now.Add(-2 * time.Hour).Format(time.RFC3339)},
		{ID: "chk_new_archive", Kind: checkpointKindArchive, CreatedAt: now.Add(-12 * time.Hour).Format(time.RFC3339), LastUsedAt: now.Add(-12 * time.Hour).Format(time.RFC3339)},
		{ID: "chk_old_unused_native", Kind: checkpointKindAzureOS, CreatedAt: now.Add(-96 * time.Hour).Format(time.RFC3339), LastUsedAt: now.Add(-72 * time.Hour).Format(time.RFC3339)},
	}
	for _, record := range records {
		if _, _, err := store.Reserve(record); err != nil {
			t.Fatal(err)
		}
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointPrune(context.Background(), []string{
		"--older-than", "48h",
		"--unused-for", "24h",
		"--kind", "archive",
		"--dry-run",
	}); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	if !strings.Contains(out, "would delete id=chk_old_unused_archive") || !strings.Contains(out, "last_used=") {
		t.Fatalf("dry-run stdout=%q", out)
	}
	for _, excluded := range []string{"chk_old_used_archive", "chk_new_archive", "chk_old_unused_native"} {
		if strings.Contains(out, excluded) {
			t.Fatalf("dry-run unexpectedly selected %s: %q", excluded, out)
		}
	}
	for _, record := range records {
		if _, _, err := store.Read(record.ID); err != nil {
			t.Fatalf("dry-run removed %s: %v", record.ID, err)
		}
	}
}

func TestCheckpointPruneUnusedForUsesCreatedAtFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	paths, err := store.Paths("chk_legacy_unused")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	createdAt := time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339)
	legacy := fmt.Sprintf(`{"id":"chk_legacy_unused","kind":"workspace-archive","createdAt":%q,"repo":{}}`+"\n", createdAt)
	if err := os.WriteFile(paths.Meta, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointPrune(context.Background(), []string{"--unused-for", "24h", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "would delete id=chk_legacy_unused") || !strings.Contains(stdout.String(), "last_used="+createdAt) {
		t.Fatalf("stdout=%q", stdout.String())
	}
	data, err := os.ReadFile(paths.Meta)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "lastUsedAt") {
		t.Fatalf("dry-run migrated legacy metadata: %s", data)
	}
}

func TestCheckpointPruneProviderDeleteFailureRetainsRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "provider delete failed", http.StatusBadGateway)
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin")

	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{
		ID:         "chk_provider_delete_failure",
		Kind:       checkpointKindAzureOS,
		CreatedAt:  time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339),
		LastUsedAt: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339),
	}
	record.Native.Provider = "azure"
	record.Native.Resource = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/snapshots/checkpoint"
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}

	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointPrune(context.Background(), []string{"--unused-for", "24h"}); err == nil {
		t.Fatal("prune succeeded despite provider deletion failure")
	}
	if _, _, err := store.Read(record.ID); err != nil {
		t.Fatalf("provider deletion failure removed local record: %v", err)
	}
}

func TestCheckpointForkUseTimestampChangesOnlyAfterConsumption(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := store.Reserve(checkpointRecord{
		ID:         "chk_fork_use",
		Kind:       checkpointKindAWSEBS,
		CreatedAt:  "2026-05-01T10:00:00Z",
		LastUsedAt: "2026-05-01T10:00:00Z",
		TargetOS:   targetWindows,
	})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := store.Paths(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	backend := newWatchTestBackend()
	backend.acquireErr = errors.New("acquire failed")
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	cfg := Config{Provider: "watch-test"}
	repo := Repo{Root: t.TempDir(), Name: "my-app"}
	if err := app.checkpointForkRecordOnce(context.Background(), cfg, backend, backend, repo, store, &record, paths, true, false, "", "", "", true, checkpointForkRunOptions{}); err == nil {
		t.Fatal("failed checkpoint consumption succeeded")
	}
	stored, _, err := store.Read(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastUsedAt != "2026-05-01T10:00:00Z" {
		t.Fatalf("failed consumption updated lastUsedAt=%q", stored.LastUsedAt)
	}

	backend.acquireErr = nil
	if err := app.checkpointForkRecordOnce(context.Background(), cfg, backend, backend, repo, store, &record, paths, true, false, "", "", "", true, checkpointForkRunOptions{}); err != nil {
		t.Fatal(err)
	}
	stored, _, err = store.Read(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastUsedAt == "2026-05-01T10:00:00Z" {
		t.Fatal("successful consumption did not update lastUsedAt")
	}
}

func TestCheckpointForkMetadataWriteFailureReleasesProvisionedLease(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := store.Reserve(checkpointRecord{
		ID:         "chk_fork_write_failure",
		Kind:       checkpointKindAWSEBS,
		CreatedAt:  "2026-05-01T11:00:00Z",
		LastUsedAt: "2026-05-01T11:00:00Z",
		TargetOS:   targetWindows,
	})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := store.Paths(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	backend := newWatchTestBackend()
	backend.resolveErr = errors.New("release refresher unavailable")
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	cfg := Config{Provider: "watch-test"}
	repo := Repo{Root: t.TempDir(), Name: "my-app"}
	failingRoot := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(failingRoot, []byte("block checkpoint metadata writes"), 0o600); err != nil {
		t.Fatal(err)
	}
	failingStore := checkpointStore{root: failingRoot}
	if err := app.checkpointForkRecordOnce(context.Background(), cfg, backend, backend, repo, failingStore, &record, paths, true, false, "", "", "", true, checkpointForkRunOptions{}); err == nil {
		t.Fatal("checkpoint fork succeeded despite metadata write failure")
	}
	_, _, releases := backend.counts()
	if releases != 1 {
		t.Fatalf("metadata write failure releases=%d, want 1", releases)
	}
	snapshot, exists, set := ServerLeaseClaimSnapshot(backend.releaseLease.Server)
	current, claimErr := ReadLeaseClaim(backend.releaseLease.LeaseID)
	if claimErr != nil || !set || !exists || !reflect.DeepEqual(snapshot, current) {
		t.Fatalf("rollback snapshot=%#v current=%#v exists=%t set=%t err=%v", snapshot, current, exists, set, claimErr)
	}
	if stdout.Len() != 0 {
		t.Fatalf("metadata write failure printed an untracked fork: %q", stdout.String())
	}
	assertCheckpointLastUsedAt(t, store, record.ID, "2026-05-01T11:00:00Z")
}

func assertCheckpointLastUsedAt(t *testing.T, store checkpointStore, id, want string) {
	t.Helper()
	record, _, err := store.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if record.LastUsedAt != want {
		t.Fatalf("checkpoint %s lastUsedAt=%q, want %q", id, record.LastUsedAt, want)
	}
}

func TestCheckpointPruneRejectsOperands(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve(checkpointRecord{
		ID:        "chk_old",
		Kind:      checkpointKindArchive,
		CreatedAt: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointPrune(context.Background(), []string{"chk_old", "--older-than", "24h"}); err == nil {
		t.Fatal("expected unexpected operand error")
	}
	if _, _, err := store.Read("chk_old"); err != nil {
		t.Fatalf("checkpoint removed after invalid prune command: %v", err)
	}
	if err := app.checkpointPrune(context.Background(), nil); err == nil {
		t.Fatal("expected prune without an age filter to fail")
	}
}

func TestNewCheckpointRecordUsesResolvedVersion(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	oldVersion := version
	version = "v1.2.3"
	t.Cleanup(func() { version = oldVersion })

	record, _, err := newCheckpointRecord(
		Repo{Name: "my-app"},
		defaultConfig(),
		Server{CloudID: "i-1234567890abcdef0", Provider: "aws"},
		SSHTarget{TargetOS: targetLinux},
		"cbx_123",
		"/work/cbx_123/my-app",
		"test checkpoint",
	)
	if err != nil {
		t.Fatal(err)
	}
	if record.CrabboxVersion != "1.2.3" {
		t.Fatalf("CrabboxVersion=%q, want 1.2.3", record.CrabboxVersion)
	}
}

func TestNewCheckpointRecordStoresHostPinAndServerType(t *testing.T) {
	cfg := baseConfig()
	cfg.Provider = "aws"
	cfg.TargetOS = targetMacOS
	cfg.HostID = "h-000000000001"
	cfg.ServerType = "mac2-m2pro.metal"

	record, _, err := newCheckpointRecord(
		Repo{Name: "my-app"},
		cfg,
		Server{CloudID: "i-1234567890abcdef0", Provider: "aws", HostID: "h-000000000002"},
		SSHTarget{TargetOS: targetMacOS},
		"cbx_123",
		"/Users/ec2-user/crabbox/cbx_123/my-app",
		"test checkpoint",
	)
	if err != nil {
		t.Fatal(err)
	}
	if record.HostID != "h-000000000002" {
		t.Fatalf("HostID=%q, want h-000000000002", record.HostID)
	}
	if record.ServerType != "mac2-m2pro.metal" {
		t.Fatalf("ServerType=%q, want mac2-m2pro.metal", record.ServerType)
	}
}

func TestNewCheckpointRecordStoresDesktopCapabilityFromLease(t *testing.T) {
	cfg := baseConfig()
	cfg.Provider = "azure"
	cfg.TargetOS = targetWindows
	record, _, err := newCheckpointRecord(
		Repo{Name: "my-app"},
		cfg,
		Server{Provider: "azure", Labels: map[string]string{"desktop": "true"}},
		SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal},
		"cbx_123",
		`C:\crabbox\cbx_123\my-app`,
		"desktop checkpoint",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Desktop {
		t.Fatal("Desktop=false, want source lease desktop capability persisted")
	}
}

func TestDefaultCheckpointRestoreWorkdirUsesTargetLease(t *testing.T) {
	cfg := defaultConfig()
	cfg.WorkRoot = "/work"
	got := defaultCheckpointRestoreWorkdir(cfg, "cbx_new", "my-app", "/work/cbx_old/my-app")
	if got != "/work/cbx_new/my-app" {
		t.Fatalf("restore workdir = %q, want target lease workdir", got)
	}
}

func TestCheckpointRestoreWorkdirUsesResolvedLeaseConfig(t *testing.T) {
	cfg := defaultConfig()
	applyResolvedServerConfig(&cfg, Server{Labels: map[string]string{
		"target":       targetWindows,
		"windows_mode": windowsModeNormal,
		"work_root":    `C:\crabbox`,
	}})

	got := checkpointRestoreWorkdir(cfg, "cbx_new", "my-app", "/work/cbx_old/my-app", "")
	if got != `C:\crabbox\cbx_new\my-app` {
		t.Fatalf("restore workdir = %q, want resolved Windows lease workdir", got)
	}
}

func TestCheckpointCreateModePrefersDiskSnapshotLinuxNative(t *testing.T) {
	cfg := baseConfig()
	cfg.Provider = "hetzner"
	cfg.Coordinator = "https://coordinator.example"
	cfg.TargetOS = targetLinux
	server := Server{Provider: "aws", CloudID: "i-123"}
	target := SSHTarget{TargetOS: targetLinux}
	if got := checkpointCreateMode("auto", "", cfg, server, target, false); got != checkpointKindAWSEBS {
		t.Fatalf("mode=%q", got)
	}
	if got := checkpointCreateMode("native", "image", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("image strategy mode=%q", got)
	}
	if got := checkpointCreateMode("image", "", cfg, server, target, false); got != checkpointKindAWSAMI || checkpointStrategyForKind(got) != checkpointStrategyImage {
		t.Fatalf("legacy image mode=%q strategy=%q", got, checkpointStrategyForKind(got))
	}
}

func TestCheckpointCreateModeSupportsAWSMacOSAMIBackedCheckpoints(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = "https://coordinator.example"
	cfg.TargetOS = targetMacOS
	cfg.Capacity.Market = "on-demand"
	server := Server{Provider: "aws", CloudID: "i-123"}
	target := SSHTarget{TargetOS: targetMacOS}

	if got := checkpointCreateMode("auto", "", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("mode=%q, want %q", got, checkpointKindAWSAMI)
	}
	if got := checkpointCreateMode("native", "image", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("image strategy mode=%q, want %q", got, checkpointKindAWSAMI)
	}
	if got := checkpointCreateMode("snapshot", "", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("snapshot mode=%q, want %q", got, checkpointKindAWSAMI)
	}
}

func TestCheckpointCreateModeSupportsAzureAndGCPNative(t *testing.T) {
	cfg := defaultConfig()
	cfg.Coordinator = "https://coordinator.example"
	cfg.TargetOS = targetLinux
	target := SSHTarget{TargetOS: targetLinux}
	for _, tc := range []struct {
		provider string
		want     string
	}{
		{provider: "azure", want: checkpointKindAzureOS},
		{provider: "gcp", want: checkpointKindGCPDisk},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			server := Server{Provider: tc.provider, CloudID: "vm-123"}
			if got := checkpointCreateMode("auto", "", cfg, server, target, false); got != tc.want {
				t.Fatalf("mode=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckpointCreateModeAutoFallsBackForDirectAWS(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = ""
	cfg.TargetOS = targetLinux
	server := Server{Provider: "aws", CloudID: "i-123"}
	target := SSHTarget{TargetOS: targetLinux}
	if got := checkpointCreateMode("auto", "", cfg, server, target, false); got != checkpointKindArchive {
		t.Fatalf("mode=%q, want archive", got)
	}
}

func TestCheckpointCreateModeNativeSupportsDirectAWSAMI(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = ""
	cfg.TargetOS = targetMacOS
	server := Server{Provider: "aws", CloudID: "i-123"}
	target := SSHTarget{TargetOS: targetMacOS}

	if got := checkpointCreateMode("native", "", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("native mode=%q, want %q", got, checkpointKindAWSAMI)
	}
	if got := checkpointCreateMode("native", "image", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("native image mode=%q, want %q", got, checkpointKindAWSAMI)
	}
	if got := checkpointCreateMode("auto", "image", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("auto image mode=%q, want %q", got, checkpointKindAWSAMI)
	}
	if got := checkpointCreateMode("image", "", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("image mode=%q, want %q", got, checkpointKindAWSAMI)
	}
	if got := checkpointCreateMode("snapshot", "", cfg, server, target, false); got != checkpointKindAWSAMI {
		t.Fatalf("snapshot mode=%q, want %q", got, checkpointKindAWSAMI)
	}
}

func TestCheckpointCreateModeSupportsAWSWindowsAMI(t *testing.T) {
	server := Server{Provider: "aws", CloudID: "i-123"}
	target := SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}
	for _, coordinator := range []string{"", "https://coordinator.example"} {
		t.Run(map[bool]string{true: "direct", false: "brokered"}[coordinator == ""], func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Provider = "aws"
			cfg.Coordinator = coordinator
			cfg.TargetOS = targetWindows
			cfg.WindowsMode = windowsModeNormal

			if got := checkpointCreateMode("native", checkpointStrategyImage, cfg, server, target, false); got != checkpointKindAWSAMI {
				t.Fatalf("native image mode=%q, want %q", got, checkpointKindAWSAMI)
			}
			if got := checkpointCreateMode("native", checkpointStrategyAuto, cfg, server, target, false); got != checkpointKindAWSAMI {
				t.Fatalf("native automatic mode=%q, want %q", got, checkpointKindAWSAMI)
			}
			if got := checkpointCreateMode("snapshot", checkpointStrategyDiskSnapshot, cfg, server, target, false); got != "unsupported" {
				t.Fatalf("disk snapshot mode=%q, want unsupported", got)
			}
		})
	}
}

func TestCheckpointCreateModeParallelsRejectsImageStrategy(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "parallels"
	server := Server{Provider: "parallels", CloudID: "vm-123"}
	target := SSHTarget{TargetOS: targetMacOS}
	if got := checkpointCreateMode("native", checkpointStrategyImage, cfg, server, target, false); got != "unsupported" {
		t.Fatalf("native image mode=%q, want unsupported", got)
	}
	if got := checkpointCreateMode("native", checkpointStrategyDiskSnapshot, cfg, server, target, false); got != checkpointKindParallels {
		t.Fatalf("native disk snapshot mode=%q, want %q", got, checkpointKindParallels)
	}
}

func TestCheckpointCreateModeLocalContainerNativeUsesDockerCommit(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "local-container"
	server := Server{Provider: "local-container", CloudID: "abc123"}
	target := SSHTarget{TargetOS: targetLinux}
	// auto keeps the existing workspace-archive default; docker-commit is opt-in via --mode native.
	if got := checkpointCreateMode("auto", "", cfg, server, target, false); got != checkpointKindArchive {
		t.Fatalf("auto mode=%q, want %q", got, checkpointKindArchive)
	}
	if got := checkpointCreateMode("native", "", cfg, server, target, false); got != checkpointKindDockerCommit {
		t.Fatalf("native mode=%q, want %q", got, checkpointKindDockerCommit)
	}
	for _, strategy := range []string{checkpointStrategyImage, checkpointStrategyDiskSnapshot, "disk", "snapshot"} {
		if got := checkpointCreateMode("native", strategy, cfg, server, target, false); got != "unsupported" {
			t.Fatalf("native strategy=%q mode=%q, want unsupported", strategy, got)
		}
	}
}

func TestCheckpointDockerCommitUsesImageStrategy(t *testing.T) {
	if got := checkpointStrategyForKind(checkpointKindDockerCommit); got != checkpointStrategyImage {
		t.Fatalf("strategy=%q, want %q", got, checkpointStrategyImage)
	}
}

func TestNativeCheckpointForkRecordCarriesNameAndMetadata(t *testing.T) {
	metadata := map[string]string{"runtime": "docker"}
	record := checkpointRecord{Kind: checkpointKindDockerCommit, Desktop: true}
	record.Native.ImageID = "sha256:123"
	record.Native.Name = "crabbox-checkpoint-demo-123"
	record.Native.Metadata = metadata
	got := nativeCheckpointForkRecord(record)
	if got.Name != "crabbox-checkpoint-demo-123" || got.Metadata["runtime"] != "docker" || !got.Desktop {
		t.Fatalf("fork record=%#v", got)
	}
}

func TestCheckpointCreateModeLocalContainerRequiresCloudID(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "local-container"
	server := Server{Provider: "local-container"}
	target := SSHTarget{TargetOS: targetLinux}
	if got := checkpointCreateMode("auto", "", cfg, server, target, false); got != checkpointKindArchive {
		t.Fatalf("no cloud ID auto mode=%q, want %q", got, checkpointKindArchive)
	}
}

func TestDirectAWSCheckpointConfigUsesDirectMarker(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "crabbox.yaml")
	if err := os.WriteFile(cfgPath, []byte("provider: aws\naws:\n  region: us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRABBOX_CONFIG", cfgPath)
	record := checkpointRecord{
		Kind:     checkpointKindAWSAMI,
		Provider: "aws",
	}
	record.Native.Provider = "aws"
	record.Native.Region = "eu-west-1"
	record.Native.Direct = true

	cfg, ok := directAWSCheckpointConfig(record)
	if !ok {
		t.Fatal("direct AWS checkpoint config not detected")
	}
	if cfg.AWSRegion != "eu-west-1" {
		t.Fatalf("AWSRegion=%q, want record region", cfg.AWSRegion)
	}
	if cfg.providerSelectionSource != providerSelectionRecordedRun {
		t.Fatalf("provider source=%q want %q", cfg.providerSelectionSource, providerSelectionRecordedRun)
	}

	if err := os.WriteFile(cfgPath, []byte("provider: aws\ncoordinator: https://coordinator.example\naws:\n  region: us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, ok = directAWSCheckpointConfig(record)
	if !ok {
		t.Fatal("direct AWS checkpoint should still use direct cleanup when a coordinator is configured later")
	}
	if cfg.Coordinator == "" {
		t.Fatal("expected loaded config to preserve coordinator for unrelated settings")
	}

	if err := os.WriteFile(cfgPath, []byte("provider: aws\naws:\n  region: us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record.Native.Direct = false
	if _, ok := directAWSCheckpointConfig(record); ok {
		t.Fatal("brokered AWS checkpoint should not use direct AWS cleanup")
	}
}

func TestVerifyDirectAWSCheckpointRefusesAccountMismatchBeforeNotFound(t *testing.T) {
	var describeHits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		switch action := r.Form.Get("Action"); action {
		case "GetCallerIdentity":
			writeSTSXML(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>999999999999</Account><Arn>arn:aws:iam::999999999999:user/test</Arn><UserId>AIDAEXAMPLE</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
		case "DescribeImages":
			describeHits++
			writeEC2Error(w, "InvalidAMIID.NotFound", "image not found", http.StatusBadRequest)
		default:
			writeEC2Error(w, "Unexpected", action, http.StatusBadRequest)
		}
	}))
	defer server.Close()

	audit := verifyDirectAWSCheckpointWithClient(context.Background(), checkpointAudit{}, testAWSClient(server.URL), "ami-12345678", "123456789012")
	if audit.ProviderState != "unknown" || audit.NextAction != "check_auth_or_provider" {
		t.Fatalf("audit=%#v, want account mismatch auth/provider state", audit)
	}
	if !strings.Contains(audit.Error, "account mismatch") {
		t.Fatalf("error=%q, want account mismatch", audit.Error)
	}
	if describeHits != 0 {
		t.Fatalf("DescribeImages called %d time(s), want zero", describeHits)
	}
}

func TestCreateDirectAWSAMICheckpointValidatesConfigBeforePreparingSource(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = ""
	cfg.AWSRegion = ""
	target := SSHTarget{User: "nobody", Host: "127.0.0.1", Port: "1", TargetOS: targetMacOS}

	_, err := (directAWSAMICheckpointDriver{}).Create(context.Background(), NativeCheckpointCreateRequest{
		Config:      cfg,
		Server:      Server{Provider: "aws", CloudID: "i-123"},
		Target:      target,
		LeaseID:     "cbx_test",
		RepoName:    "repo",
		WaitTimeout: time.Minute,
		Stderr:      io.Discard,
	})
	if err == nil {
		t.Fatal("expected missing AWS region error")
	}
	if !strings.Contains(err.Error(), "CRABBOX_AWS_REGION or AWS_REGION is required") {
		t.Fatalf("err=%v, want AWS config validation before source preparation", err)
	}
	var unsubmitted NativeCheckpointNotSubmittedError
	if !errors.As(err, &unsubmitted) {
		t.Fatalf("configuration failure lost non-submission certainty: %v", err)
	}
	if strings.Contains(err.Error(), "prepare native checkpoint source") {
		t.Fatalf("source was prepared before AWS config validation: %v", err)
	}
}

func TestWaitForDirectAWSImagePreservesAccountID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if action := r.Form.Get("Action"); action != "DescribeImages" {
			writeEC2Error(w, "Unexpected", action, http.StatusBadRequest)
			return
		}
		writeEC2XML(w, `<DescribeImagesResponse><imagesSet><item><imageId>ami-12345678</imageId><name>checkpoint</name><imageState>available</imageState></item></imagesSet></DescribeImagesResponse>`)
	}))
	defer server.Close()

	image, err := waitForDirectAWSImage(context.Background(), testAWSClient(server.URL), "ami-12345678", "123456789012", time.Second, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if image.AccountID != "123456789012" {
		t.Fatalf("AccountID=%q, want preserved caller account", image.AccountID)
	}
}

func TestApplyNativeImageCheckpointRecordPersistsSnapshotIDs(t *testing.T) {
	store := checkpointStore{root: t.TempDir()}
	record, _, err := store.Reserve(checkpointRecord{ID: "chk_progress", Kind: checkpointKindArchive, Provider: "aws"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNativeProgress(&record, NativeCheckpointCreateResult{Image: NativeCheckpointImage{
		ID:          "ami-12345678",
		Name:        "checkpoint",
		State:       "available",
		Provider:    "aws",
		Kind:        checkpointKindAWSAMI,
		Region:      "eu-west-1",
		AccountID:   "123456789012",
		ResourceID:  "ami-12345678",
		SnapshotIDs: []string{"snap-1", "snap-2"},
		Direct:      true,
	}}, true); err != nil {
		t.Fatal(err)
	}
	record, _, err = store.Read(record.ID)
	if err != nil {
		t.Fatal(err)
	}

	if record.Kind != checkpointKindAWSAMI {
		t.Fatalf("Kind=%q, want %q", record.Kind, checkpointKindAWSAMI)
	}
	if got := strings.Join(record.Native.SnapshotIDs, ","); got != "snap-1,snap-2" {
		t.Fatalf("snapshot IDs=%q, want snap-1,snap-2", got)
	}
	if record.Native.AccountID != "123456789012" {
		t.Fatalf("AccountID=%q, want caller account", record.Native.AccountID)
	}
	if !record.Native.Direct {
		t.Fatal("direct marker was not persisted")
	}
}

func TestCheckpointCreateModeNativeUsesResolvedProvider(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.TargetOS = targetLinux
	server := Server{Provider: "hetzner", CloudID: "123"}
	if got := checkpointCreateMode("native", "", cfg, server, SSHTarget{TargetOS: targetLinux}, false); got != "unsupported" {
		t.Fatalf("mode=%q, want unsupported", got)
	}
}

func TestCheckpointCreateModeDirectAWSMacOSDiskSnapshotUsesAMI(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = ""
	cfg.TargetOS = targetMacOS
	server := Server{Provider: "aws", CloudID: "i-1234567890abcdef0"}
	target := SSHTarget{TargetOS: targetMacOS}

	for _, mode := range []string{"native", "snapshot"} {
		if got := checkpointCreateMode(mode, checkpointStrategyDiskSnapshot, cfg, server, target, false); got != checkpointKindAWSAMI {
			t.Fatalf("mode=%s got %q, want %q", mode, got, checkpointKindAWSAMI)
		}
	}
}

func TestCheckpointCreateModeFallsBackToArchiveForSSH(t *testing.T) {
	cfg := defaultConfig()
	cfg.Provider = "ssh"
	cfg.TargetOS = targetLinux
	if got := checkpointCreateMode("auto", "", cfg, Server{Provider: "ssh"}, SSHTarget{TargetOS: targetLinux}, false); got != checkpointKindArchive {
		t.Fatalf("mode=%q", got)
	}
}

func TestCreateAWSAMICheckpointRejectsMissingBrokerAuthBeforeCloudInit(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "https://coordinator.example")
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "")
	t.Setenv("CRABBOX_ADMIN_TOKEN", "")
	cfg := baseConfig()
	cfg.Coordinator = "https://coordinator.example"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := (App{Stdout: io.Discard, Stderr: io.Discard}).createNativeCheckpointRequest(ctx, NativeCheckpointCreateRequest{
		Config:   cfg,
		Server:   Server{Provider: "aws", CloudID: "cbx_123"},
		Target:   SSHTarget{TargetOS: targetLinux},
		LeaseID:  "cbx_123",
		RepoName: "repo",
		Strategy: checkpointStrategyImage,
		NoReboot: true,
		Stderr:   io.Discard,
	})
	var exitErr ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(err.Error(), "broker authentication") {
		t.Fatalf("err=%v, want missing broker authentication before cloud-init", err)
	}
}

func TestCreateNativeCheckpointRejectsAzureImageBeforeAdminAndCloudInit(t *testing.T) {
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "https://coordinator.example")
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "")
	t.Setenv("CRABBOX_ADMIN_TOKEN", "")
	cfg := baseConfig()
	cfg.Coordinator = "https://coordinator.example"
	cfg.TargetOS = targetLinux

	_, _, err := (App{Stdout: io.Discard, Stderr: io.Discard}).createNativeCheckpointRequest(context.Background(), NativeCheckpointCreateRequest{
		Config: cfg, Server: Server{Provider: "azure", CloudID: "crabbox-source"},
		Target: SSHTarget{TargetOS: targetLinux}, CheckpointID: "chk_test", LeaseID: "cbx_123",
		RepoName: "repo", Strategy: checkpointStrategyImage, NoReboot: true, Stderr: io.Discard,
	})
	if err == nil {
		t.Fatal("expected Azure image strategy to fail")
	}
	if !strings.Contains(err.Error(), "Azure managed images require") {
		t.Fatalf("err=%v", err)
	}
}

func TestDirectAzureWindowsCheckpointRejectsImageStrategy(t *testing.T) {
	t.Parallel()
	_, err := (directAzureOSDiskCheckpointDriver{}).Create(context.Background(), NativeCheckpointCreateRequest{
		Strategy: checkpointStrategyImage,
	})
	if err == nil || !strings.Contains(err.Error(), "require --strategy disk-snapshot") {
		t.Fatalf("err=%v", err)
	}
}

func TestDirectAzureWindowsCheckpointRequiresRebootOptIn(t *testing.T) {
	t.Parallel()
	_, err := (directAzureOSDiskCheckpointDriver{}).Create(context.Background(), NativeCheckpointCreateRequest{
		Strategy: checkpointStrategyDiskSnapshot,
		NoReboot: true,
	})
	if err == nil || !strings.Contains(err.Error(), "--no-reboot=false") {
		t.Fatalf("err=%v", err)
	}
}

func TestAzureOSDiskSnapshotNamePreservesTimestampWithinProviderLimit(t *testing.T) {
	t.Parallel()
	name, err := azureOSDiskSnapshotName("", "cbx_"+strings.Repeat("a", 80), strings.Repeat("repository", 20))
	if err != nil {
		t.Fatal(err)
	}
	if len(name) > azureSnapshotNameMaxLength {
		t.Fatalf("snapshot name length=%d want <=%d: %q", len(name), azureSnapshotNameMaxLength, name)
	}
	parts := strings.Split(name, "-")
	if len(parts) < 3 || len(parts[len(parts)-2]) != 8 || len(parts[len(parts)-1]) != 6 {
		t.Fatalf("snapshot name lost timestamp suffix: %q", name)
	}
}

func TestDirectAzureWindowsCheckpointRejectsInvalidSnapshotName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{strings.Repeat("a", azureSnapshotNameMaxLength+1), "snapshot with spaces"} {
		_, err := (directAzureOSDiskCheckpointDriver{}).Create(context.Background(), NativeCheckpointCreateRequest{
			Strategy: checkpointStrategyDiskSnapshot,
			Name:     name,
		})
		if err == nil || !strings.Contains(err.Error(), "Azure snapshot name") {
			t.Fatalf("name=%q err=%v", name, err)
		}
	}
}

func TestApplyAWSAMIImageCheckpointRecord(t *testing.T) {
	record := checkpointRecord{Kind: checkpointKindArchive}
	record.applyNativeImage(CoordinatorImage{
		ID:     "ami-12345678",
		Name:   "checkpoint",
		State:  "pending",
		Region: "us-east-2",
	}, true)

	if record.Kind != checkpointKindAWSAMI || record.Native.Provider != "aws" {
		t.Fatalf("kind/provider not applied: %#v", record)
	}
	if record.Native.ImageID != "ami-12345678" || record.Native.Region != "us-east-2" || !record.Native.NoReboot {
		t.Fatalf("native image not applied: %#v", record.Native)
	}
}

func TestNativeCheckpointForkWorkdirHonorsOverride(t *testing.T) {
	cfg := defaultConfig()
	cfg.WorkRoot = "/work"
	if got := nativeCheckpointForkWorkdir(cfg, "cbx_new", "my-app", " /tmp/repro "); got != "/tmp/repro" {
		t.Fatalf("workdir=%q, want override", got)
	}
	if got := nativeCheckpointForkWorkdir(cfg, "cbx_new", "my-app", ""); got != "/work/cbx_new/my-app" {
		t.Fatalf("workdir=%q, want default lease workdir", got)
	}
}

type checkpointCommandReleaseBackend struct{ *checkpointForkReleaseBackend }

func (*checkpointCommandReleaseBackend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

func (*checkpointCommandReleaseBackend) Touch(_ context.Context, req TouchRequest) (Server, error) {
	return req.Lease.Server, nil
}

func TestCheckpointForkCommandReleasesSuccessorClaim(t *testing.T) {
	for _, failCommand := range []bool{false, true} {
		t.Run(strconv.FormatBool(failCommand), func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			isolateRunTestUserDirs(t, dir)
			originalPath := os.Getenv("PATH")
			repoDir := filepath.Join(dir, "repo")
			if out, err := exec.Command("git", "init", "-q", repoDir).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, out)
			}
			t.Chdir(repoDir)
			if err := os.WriteFile("README.md", []byte("checkpoint command fixture\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			installRecordingSSH(t, dir)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+originalPath)
			writeExecutable(t, filepath.Join(dir, "rsync"), "#!/bin/sh\nexit 0\n")

			t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
			t.Setenv("CRABBOX_FAKE_SSH_PORT", "22")
			t.Setenv("CRABBOX_FAKE_SSH_PROXY", "1")
			backend := &checkpointCommandReleaseBackend{&checkpointForkReleaseBackend{leaseID: "cbx_fork_command"}}
			testAWSBackendOverride = backend
			t.Cleanup(func() { testAWSBackendOverride = nil })
			record := createCheckpointForkTestRecord(t, "chk_command_cleanup", "")
			var stderr bytes.Buffer
			app := App{Stdout: io.Discard, Stderr: &stderr,
				sshReadinessWaiter: func(context.Context, *SSHTarget, io.Writer, string, time.Duration) error { return nil },
			}
			if failCommand {
				app.workspaceOwnerAcquirer = func(context.Context, SSHTarget, string, io.Writer) (*workspaceOwner, error) {
					return nil, errors.New("synthetic command setup failure")
				}
			}
			err := app.checkpointFork(context.Background(), []string{record.ID, "--keep=false", "--", "echo", "checkpoint-command-smoke"})
			if failCommand && (err == nil || !strings.Contains(err.Error(), "synthetic command setup failure")) || !failCommand && err != nil {
				t.Fatalf("failCommand=%v error=%v stderr=%s", failCommand, err, stderr.String())
			}
			if backend.releaseCount != 1 {
				t.Fatalf("releases=%d want=1 stderr=%s", backend.releaseCount, stderr.String())
			}
			if _, exists, err := ReadLeaseClaimWithPresence(backend.leaseID); err != nil || exists {
				t.Fatalf("claim retained exists=%v err=%v", exists, err)
			}
		})
	}
}

func TestCheckpointForkReleasesLeaseWhenKeepFalse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	backend := &checkpointForkReleaseBackend{leaseID: "cbx_fork_keep_false"}
	testAWSBackendOverride = backend
	defer func() { testAWSBackendOverride = nil }()

	repo, err := findRepo()
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	record := checkpointRecord{
		ID:          "chk_keep_false",
		Kind:        checkpointKindAWSAMI,
		TargetOS:    targetLinux,
		WindowsMode: windowsModeNormal,
		Workdir:     remoteJoin(cfg, backend.leaseID, repo.Name),
	}
	record.Native.ImageID = "ami-12345678"
	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointFork(context.Background(), []string{record.ID, "--keep=false", "--slug", "Fork Smoke"}); err != nil {
		t.Fatal(err)
	}
	if backend.acquireKeep {
		t.Fatal("acquire Keep=true, want false")
	}
	if backend.acquireSlug != "fork-smoke" {
		t.Fatalf("acquire slug=%q, want fork-smoke", backend.acquireSlug)
	}
	if backend.releaseCount != 1 {
		t.Fatalf("releaseCount=%d, want 1", backend.releaseCount)
	}
}

func TestCheckpointForkRejectsPendingNativeCheckpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{
		ID:        "chk_pending_native",
		Kind:      checkpointKindAWSEBS,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		TargetOS:  targetLinux,
	}
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}

	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err = app.checkpointFork(context.Background(), []string{record.ID})
	if err == nil {
		t.Fatal("expected pending native checkpoint fork to fail")
	}
	if !strings.Contains(err.Error(), "pending") {
		t.Fatalf("err=%v, want pending checkpoint error", err)
	}
}

func TestCheckpointInspectVerifyResourceOnlyNativeDoesNotUseCoordinator(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	t.Setenv("CRABBOX_COORDINATOR", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{
		ID:        "chk_resource_only",
		Kind:      checkpointKindGCPDisk,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		TargetOS:  targetLinux,
	}
	record.Native.Resource = "projects/proj/global/snapshots/checkpoint"
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointInspect(context.Background(), []string{record.ID, "--verify", "--json"}); err != nil {
		t.Fatal(err)
	}
	var audit checkpointAudit
	if err := json.Unmarshal(stdout.Bytes(), &audit); err != nil {
		t.Fatal(err)
	}
	if audit.ProviderState != "unverified_ref" || audit.NextAction != "fork_or_delete_local" {
		t.Fatalf("audit=%#v", audit)
	}
}

func TestCheckpointInspectVerifyDirectAWSUsesLocalPathBeforeCoordinator(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_AWS_REGION", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")

	var coordinatorHits, providerHits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/" {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			if r.Form.Get("Action") == "DescribeImages" && r.Form.Get("ImageId.1") == "ami-12345678" {
				providerHits++
				writeEC2Error(w, "UnauthorizedOperation", "fixture image inspection denied", http.StatusForbidden)
				return
			}
		}
		coordinatorHits++
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()
	t.Setenv("AWS_ENDPOINT_URL_EC2", server.URL)
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", server.URL)
	// The routing contract needs an EC2 error, not host credential discovery.
	for key, value := range map[string]string{
		"AWS_ACCESS_KEY_ID": "fixture", "AWS_SECRET_ACCESS_KEY": "fixture", "AWS_SESSION_TOKEN": "",
		"AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "",
		"AWS_CONFIG_FILE": filepath.Join(t.TempDir(), "config"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(t.TempDir(), "credentials"),
	} {
		t.Setenv(key, value)
	}
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin")
	cfgPath := filepath.Join(t.TempDir(), "crabbox.yaml")
	if err := os.WriteFile(cfgPath, []byte("provider: aws\ncoordinator: "+server.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRABBOX_CONFIG", cfgPath)

	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{
		ID:        "chk_direct_aws",
		Kind:      checkpointKindAWSAMI,
		Provider:  "aws",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		TargetOS:  targetMacOS,
	}
	record.Native.Provider = "aws"
	record.Native.ImageID = "ami-12345678"
	record.Native.Region = "eu-west-1"
	record.Native.Direct = true
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.checkpointInspect(context.Background(), []string{record.ID, "--verify", "--json"}); err != nil {
		t.Fatal(err)
	}
	var audit checkpointAudit
	if err := json.Unmarshal(stdout.Bytes(), &audit); err != nil {
		t.Fatal(err)
	}
	if coordinatorHits != 0 || providerHits != 1 {
		t.Fatalf("direct AWS verification: coordinator/metadata requests=%d provider requests=%d; want one local provider request", coordinatorHits, providerHits)
	}
	if audit.ProviderState != "unknown" || audit.NextAction != "check_auth_or_provider" {
		t.Fatalf("audit=%#v", audit)
	}
	if !strings.Contains(audit.Error, "UnauthorizedOperation") {
		t.Fatalf("expected local AWS verification error, got %q", audit.Error)
	}
}

func TestCheckpointDeleteResourceOnlyNativeDeletesProviderResource(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))

	var deleteRequest string
	var deleteProvider string
	var deleteKind string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deleteRequest = r.Method + " " + r.RequestURI
		deleteProvider = r.URL.Query().Get("provider")
		deleteKind = r.URL.Query().Get("kind")
		_, _ = w.Write([]byte(`{"deleted":true}`))
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin")

	store, err := defaultCheckpointStore()
	if err != nil {
		t.Fatal(err)
	}
	record := checkpointRecord{
		ID:        "chk_resource_delete",
		Kind:      checkpointKindAzureOS,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		TargetOS:  targetLinux,
	}
	record.Native.Resource = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/snapshots/checkpoint"
	if _, _, err := store.Reserve(record); err != nil {
		t.Fatal(err)
	}

	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.checkpointDelete(context.Background(), []string{record.ID}); err != nil {
		t.Fatal(err)
	}
	if deleteProvider != "azure" {
		t.Fatalf("provider query=%q", deleteProvider)
	}
	if deleteKind != "azure-os-disk-snapshot" {
		t.Fatalf("kind query=%q", deleteKind)
	}
	if !strings.HasPrefix(deleteRequest, "DELETE /v1/images/%2Fsubscriptions%2Fsub%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.Compute%2Fsnapshots%2Fcheckpoint?") {
		t.Fatalf("delete request=%q", deleteRequest)
	}
	if _, _, err := store.Read(record.ID); err == nil {
		t.Fatal("delete kept checkpoint")
	}
}

func TestCheckpointDeleteCoordinatorProviderAbsence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deleteStatus int
		deleteBody   string
		verifyStatus int
		verifyBody   string
		wantError    bool
		wantRequests int
	}{
		{
			name:         "missing provider resource confirmed by deletion",
			deleteStatus: http.StatusNotFound,
			deleteBody:   `{"error":"not_found","message":"image snapshot-missing not found"}`,
			wantRequests: 1,
		},
		{
			name:         "missing provider resource confirmed by verification",
			deleteStatus: http.StatusNotFound,
			deleteBody:   "Not Found",
			verifyStatus: http.StatusNotFound,
			verifyBody:   `{"error":"not_found","message":"image snapshot-missing not found"}`,
			wantRequests: 2,
		},
		{
			name:         "ambiguous coordinator route",
			deleteStatus: http.StatusNotFound,
			deleteBody:   "Not Found",
			verifyStatus: http.StatusNotFound,
			verifyBody:   `{"error":"not_found"}`,
			wantError:    true,
			wantRequests: 2,
		},
		{
			name:         "different missing provider resource",
			deleteStatus: http.StatusNotFound,
			deleteBody:   `{"error":"not_found","message":"image snapshot-other not found"}`,
			verifyStatus: http.StatusNotFound,
			verifyBody:   `{"error":"not_found","message":"image snapshot-other not found"}`,
			wantError:    true,
			wantRequests: 2,
		},
		{
			name:         "provider resource still exists",
			deleteStatus: http.StatusNotFound,
			deleteBody:   "Not Found",
			verifyStatus: http.StatusOK,
			verifyBody:   `{"image":{"id":"snapshot-missing"}}`,
			wantError:    true,
			wantRequests: 2,
		},
		{name: "provider failure", deleteStatus: http.StatusInternalServerError, wantError: true, wantRequests: 1},
		{name: "authorization failure", deleteStatus: http.StatusForbidden, wantError: true, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))

			var requests int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				var statusCode int
				var body string
				switch r.Method {
				case http.MethodDelete:
					statusCode, body = tc.deleteStatus, tc.deleteBody
				case http.MethodGet:
					statusCode, body = tc.verifyStatus, tc.verifyBody
				default:
					t.Errorf("unexpected method=%q", r.Method)
					return
				}
				w.WriteHeader(statusCode)
				if _, err := io.WriteString(w, firstNonBlank(body, http.StatusText(statusCode))); err != nil {
					t.Errorf("write coordinator response: %v", err)
				}
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin")

			store, err := defaultCheckpointStore()
			if err != nil {
				t.Fatal(err)
			}
			record := checkpointRecord{
				ID:        "chk_provider_missing",
				Kind:      checkpointKindGCPDisk,
				CreatedAt: time.Now().UTC().Format(time.RFC3339),
				TargetOS:  targetLinux,
			}
			record.Native.ImageID = "snapshot-missing"
			if _, _, err := store.Reserve(record); err != nil {
				t.Fatal(err)
			}

			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			err = app.checkpointDelete(context.Background(), []string{record.ID})
			if tc.wantError {
				if err == nil || coordinatorStatusCode(err) != tc.deleteStatus {
					t.Fatalf("err=%v, want coordinator HTTP %d", err, tc.deleteStatus)
				}
				if _, _, err := store.Read(record.ID); err != nil {
					t.Fatalf("provider failure removed local checkpoint: %v", err)
				}
				if stdout.Len() != 0 {
					t.Fatalf("stdout=%q, want empty", stdout.String())
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got, want := stdout.String(), "checkpoint deleted id="+record.ID+"\n"; got != want {
					t.Fatalf("stdout=%q, want %q", got, want)
				}
				if _, _, err := store.Read(record.ID); !isCheckpointNotFound(err) {
					t.Fatalf("local checkpoint remains after confirmed provider absence: %v", err)
				}
			}
			if requests != tc.wantRequests {
				t.Fatalf("coordinator requests=%d, want %d", requests, tc.wantRequests)
			}
		})
	}
}

func TestNativeCheckpointResourceIDAllowsAzureGCPResourceOnlyRecords(t *testing.T) {
	aws := checkpointRecord{Kind: checkpointKindAWSAMI}
	aws.Native.Resource = "ami-resource-only"
	if got := aws.nativeResourceID(); got != "" {
		t.Fatalf("aws resource-only ref=%q, want empty", got)
	}
	aws.Native.ImageID = "ami-12345678"
	if got := aws.nativeResourceID(); got != "ami-12345678" {
		t.Fatalf("aws ref=%q", got)
	}

	azure := checkpointRecord{Kind: checkpointKindAzureOS}
	azure.Native.Resource = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/snapshots/checkpoint"
	if got := azure.nativeResourceID(); got != azure.Native.Resource {
		t.Fatalf("azure ref=%q", got)
	}

	gcp := checkpointRecord{Kind: checkpointKindGCPDisk}
	gcp.Native.Resource = "projects/proj/global/snapshots/checkpoint"
	if got := gcp.nativeResourceID(); got != gcp.Native.Resource {
		t.Fatalf("gcp ref=%q", got)
	}
}

type checkpointForkReleaseBackend struct {
	leaseID      string
	acquireCalls int
	acquireKeep  bool
	acquireSlug  string
	releaseCount int
}

func (b *checkpointForkReleaseBackend) Spec() ProviderSpec {
	return testAWSProvider{}.Spec()
}

func (b *checkpointForkReleaseBackend) Acquire(_ context.Context, req AcquireRequest) (LeaseTarget, error) {
	b.acquireCalls++
	b.acquireKeep = req.Keep
	b.acquireSlug = req.RequestedSlug
	return LeaseTarget{
		Server:  Server{Provider: "aws", CloudID: "i-123", Labels: map[string]string{}},
		SSH:     SSHTarget{User: "crabbox", Host: "checkpoint.example.test", Port: "22", TargetOS: targetLinux},
		LeaseID: b.leaseID,
	}, nil
}

func (b *checkpointForkReleaseBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	return b.Acquire(context.Background(), AcquireRequest{})
}

func (b *checkpointForkReleaseBackend) List(context.Context, ListRequest) ([]LeaseView, error) {
	return nil, nil
}

func (b *checkpointForkReleaseBackend) ReleaseLease(_ context.Context, req ReleaseLeaseRequest) error {
	leaseID := strings.TrimSpace(req.Lease.LeaseID)
	if leaseID == "" {
		leaseID = b.leaseID
	}
	deleteExact := func() error {
		b.releaseCount++
		return nil
	}
	snapshot, exists, set := ServerLeaseClaimSnapshot(req.Lease.Server)
	if !set {
		return deleteExact()
	}
	_, diskExists, err := ReadLeaseClaimWithPresence(leaseID)
	if err != nil {
		return err
	}
	// Missing claim file: carried acquisition still authorizes provider delete
	// (CleanupLeaseClaimIfUnchangedAfter with expectedExists=false).
	if exists && !diskExists {
		return CleanupLeaseClaimIfUnchangedAfter(leaseID, leaseClaim{}, false, deleteExact)
	}
	if !exists {
		return fmt.Errorf("release lease %s: missing acquisition claim snapshot", leaseID)
	}
	return RemoveLeaseClaimIfUnchangedAfter(leaseID, snapshot, deleteExact)
}

func (b *checkpointForkReleaseBackend) Touch(context.Context, TouchRequest) (Server, error) {
	return Server{Provider: "aws", Labels: map[string]string{}}, nil
}

type checkpointFixedForkBackend struct {
	*checkpointForkReleaseBackend
	creates       int
	failOnAcquire int
	leases        map[string]string
	checkpoints   map[string]string
}

func (b *checkpointFixedForkBackend) SupportsRequestedLeaseID() bool { return true }

func (b *checkpointFixedForkBackend) SupportsRequestedCheckpointID() bool { return true }

func (b *checkpointFixedForkBackend) Acquire(_ context.Context, req AcquireRequest) (LeaseTarget, error) {
	b.acquireCalls++
	if b.acquireCalls == b.failOnAcquire {
		return LeaseTarget{}, errors.New("second provider acquisition failed")
	}
	b.acquireKeep = req.Keep
	b.acquireSlug = req.RequestedSlug
	leaseID := req.RequestedLeaseID
	if leaseID == "" {
		leaseID = fmt.Sprintf("cbx_%012x", b.acquireCalls)
	}
	if b.leases == nil {
		b.leases = make(map[string]string)
		b.checkpoints = make(map[string]string)
	}
	cloudID, exists := b.leases[leaseID]
	if exists && b.checkpoints[leaseID] != req.RequestedCheckpointID {
		return LeaseTarget{}, Exit(4, "lease_id_conflict: lease %s is bound to checkpoint %s, not checkpoint %s", leaseID, b.checkpoints[leaseID], req.RequestedCheckpointID)
	}
	if !exists {
		b.creates++
		cloudID = fmt.Sprintf("i-fixed-%d", b.creates)
		b.leases[leaseID] = cloudID
		b.checkpoints[leaseID] = req.RequestedCheckpointID
	}
	return LeaseTarget{
		Server: Server{
			Provider: "aws",
			CloudID:  cloudID,
			Labels:   map[string]string{"lease": leaseID, "slug": req.RequestedSlug},
		},
		SSH:     SSHTarget{User: "crabbox", Host: "checkpoint.example.test", Port: "22", TargetOS: targetLinux},
		LeaseID: leaseID,
	}, nil
}

func TestApplyAWSAMICheckpointForkConfigRecomputesServerType(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	cfg := defaultConfig()
	cfg.Provider = "hetzner"
	cfg.Class = "beast"
	cfg.ServerType = "ccx63"
	cfg.ServerTypeExplicit = true
	cfg.CoordAdminToken = "admin-token"
	record := checkpointRecord{Kind: checkpointKindAWSAMI, TargetOS: targetLinux, WindowsMode: windowsModeNormal}
	record.Native.ImageID = "ami-12345678"
	record.Native.Region = "eu-west-1"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}

	if cfg.Provider != "aws" || cfg.AWSAMI != "ami-12345678" || cfg.AWSRegion != "eu-west-1" {
		t.Fatalf("aws config not applied: %#v", cfg)
	}
	if cfg.CoordToken != "admin-token" {
		t.Fatalf("coord token=%q, want admin token for native checkpoint fork", cfg.CoordToken)
	}
	if cfg.ServerTypeExplicit {
		t.Fatal("ServerTypeExplicit=true, want false")
	}
	if cfg.ServerType != "c7a.48xlarge" {
		t.Fatalf("ServerType=%q, want AWS beast default", cfg.ServerType)
	}
}

func TestApplyAWSAMICheckpointForkConfigKeepsDirectRecordsOffCoordinator(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = "https://coordinator.example"
	cfg.CoordToken = "user-token"
	cfg.CoordAdminToken = "admin-token"
	record := checkpointRecord{Kind: checkpointKindAWSAMI, TargetOS: targetLinux, WindowsMode: windowsModeNormal}
	record.Native.Provider = "aws"
	record.Native.ImageID = "ami-12345678"
	record.Native.Region = "eu-west-1"
	record.Native.Direct = true

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}
	if cfg.Coordinator != "" || cfg.CoordToken != "" {
		t.Fatalf("direct checkpoint fork kept coordinator: coordinator=%q token=%q", cfg.Coordinator, cfg.CoordToken)
	}
	if cfg.AWSAMI != "ami-12345678" || cfg.AWSRegion != "eu-west-1" {
		t.Fatalf("direct AWS image config not applied: %#v", cfg)
	}
}

func TestApplyAWSAMICheckpointForkConfigPreservesDirectMacHostPin(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	_ = fs.String("market", "spot", "capacity market")
	cfg := defaultConfig()
	cfg.Provider = "aws"
	cfg.Coordinator = "https://coordinator.example"
	cfg.TargetOS = targetLinux
	record := checkpointRecord{
		Kind:        checkpointKindAWSAMI,
		TargetOS:    targetMacOS,
		WindowsMode: windowsModeNormal,
		ServerType:  "mac2.metal",
		HostID:      "h-000000000001",
	}
	record.Native.Provider = "aws"
	record.Native.ImageID = "ami-12345678"
	record.Native.Region = "eu-west-1"
	record.Native.Direct = true

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}

	if cfg.Coordinator != "" {
		t.Fatalf("direct checkpoint fork kept coordinator: %q", cfg.Coordinator)
	}
	if cfg.HostID != "h-000000000001" || cfg.AWSMacHostID != "h-000000000001" {
		t.Fatalf("host pin not preserved: hostID=%q awsMacHostID=%q", cfg.HostID, cfg.AWSMacHostID)
	}
	if cfg.Capacity.Market != "on-demand" {
		t.Fatalf("market=%q, want on-demand", cfg.Capacity.Market)
	}
}

func TestApplyAWSAMICheckpointForkConfigHonorsClassOverride(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	class := fs.String("class", "standard", "provider class")
	_ = fs.String("type", "", "provider type")
	if err := parseFlags(fs, []string{"--class", "beast"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Provider = "hetzner"
	cfg.Class = *class
	cfg.ServerType = "ccx63"
	cfg.ServerTypeExplicit = true
	record := checkpointRecord{
		Kind:        checkpointKindAWSAMI,
		TargetOS:    targetLinux,
		WindowsMode: windowsModeNormal,
		ServerType:  "c7a.4xlarge",
	}
	record.Native.ImageID = "ami-12345678"
	record.Native.Region = "eu-west-1"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}

	if cfg.Provider != "aws" || cfg.AWSAMI != "ami-12345678" || cfg.AWSRegion != "eu-west-1" {
		t.Fatalf("aws config not applied: %#v", cfg)
	}
	if cfg.ServerTypeExplicit {
		t.Fatal("ServerTypeExplicit=true, want false")
	}
	if cfg.ServerType != "c7a.48xlarge" {
		t.Fatalf("ServerType=%q, want AWS beast default instead of checkpoint source type", cfg.ServerType)
	}
}

func TestApplyAWSAMICheckpointForkConfigPreservesExplicitTypeFlag(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	serverType := fs.String("type", "", "provider type")
	if err := parseFlags(fs, []string{"--type", "c7a.4xlarge"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Provider = "hetzner"
	cfg.ServerType = *serverType
	cfg.ServerTypeExplicit = true
	record := checkpointRecord{Kind: checkpointKindAWSAMI, TargetOS: targetLinux, WindowsMode: windowsModeNormal}
	record.Native.ImageID = "ami-12345678"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}

	if cfg.ServerType != "c7a.4xlarge" || !cfg.ServerTypeExplicit {
		t.Fatalf("explicit type not preserved: type=%q explicit=%t", cfg.ServerType, cfg.ServerTypeExplicit)
	}
}

func TestApplyAWSMacOSCheckpointForkConfigPreservesTypeWithoutHostPin(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	_ = fs.String("market", "spot", "capacity market")
	cfg := defaultConfig()
	cfg.Provider = "hetzner"
	cfg.Class = "standard"
	cfg.Capacity.Market = "spot"
	record := checkpointRecord{
		Kind:        checkpointKindAWSEBS,
		TargetOS:    targetMacOS,
		WindowsMode: windowsModeNormal,
		ServerType:  "mac2-m2pro.metal",
		HostID:      "h-000000000001",
	}
	record.Native.ImageID = "snap-000000000001"
	record.Native.Region = "eu-west-1"

	applyNativeCheckpointForkConfig(&cfg, fs, record)

	if cfg.Provider != "aws" || cfg.TargetOS != targetMacOS || cfg.AWSSnapshot != "snap-000000000001" {
		t.Fatalf("aws macOS snapshot config not applied: %#v", cfg)
	}
	if cfg.providerSelectionSource != providerSelectionRecordedRun {
		t.Fatalf("provider source=%q want %q", cfg.providerSelectionSource, providerSelectionRecordedRun)
	}
	if cfg.HostID != "" || cfg.AWSMacHostID != "" {
		t.Fatalf("host pin carried into fork: hostID=%q awsMacHostID=%q", cfg.HostID, cfg.AWSMacHostID)
	}
	if cfg.ServerType != "mac2-m2pro.metal" || !cfg.ServerTypeExplicit {
		t.Fatalf("server type not preserved: type=%q explicit=%t", cfg.ServerType, cfg.ServerTypeExplicit)
	}
	if cfg.Capacity.Market != "on-demand" {
		t.Fatalf("market=%q, want on-demand", cfg.Capacity.Market)
	}
	if cfg.WorkRoot != defaultMacOSWorkRoot {
		t.Fatalf("WorkRoot=%q, want %q", cfg.WorkRoot, defaultMacOSWorkRoot)
	}
}

func TestApplyNativeCheckpointForkConfigForAzureAndGCP(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record checkpointRecord
		check  func(t *testing.T, cfg Config)
	}{
		{
			name: "azure",
			record: func() checkpointRecord {
				record := checkpointRecord{Kind: checkpointKindAzure, TargetOS: targetLinux}
				record.Native.ImageID = "checkpoint-azure"
				record.Native.Resource = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/images/checkpoint-azure"
				record.Native.Region = "eastus"
				return record
			}(),
			check: func(t *testing.T, cfg Config) {
				if cfg.Provider != "azure" || cfg.Azure.Location != "eastus" || cfg.Azure.Image == "" {
					t.Fatalf("azure config not applied: %#v", cfg)
				}
			},
		},
		{
			name: "azure disk snapshot",
			record: func() checkpointRecord {
				record := checkpointRecord{Kind: checkpointKindAzureOS, TargetOS: targetLinux}
				record.Native.ImageID = "checkpoint-azure"
				record.Native.Resource = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/snapshots/checkpoint-azure"
				record.Native.Region = "eastus"
				return record
			}(),
			check: func(t *testing.T, cfg Config) {
				if cfg.Provider != "azure" || cfg.Azure.Location != "eastus" || cfg.Azure.Snapshot == "" {
					t.Fatalf("azure snapshot config not applied: %#v", cfg)
				}
			},
		},
		{
			name: "gcp",
			record: func() checkpointRecord {
				record := checkpointRecord{Kind: checkpointKindGCP, TargetOS: targetLinux}
				record.Native.ImageID = "checkpoint-gcp"
				record.Native.Resource = "projects/proj/global/machineImages/checkpoint-gcp"
				record.Native.Region = "us-central1-a"
				record.Native.Project = "proj"
				return record
			}(),
			check: func(t *testing.T, cfg Config) {
				if cfg.Provider != "gcp" || cfg.GCP.Zone != "us-central1-a" || cfg.GCP.Project != "proj" || cfg.GCP.MachineImage == "" || !cfg.GCP.projectExplicit {
					t.Fatalf("gcp config not applied: %#v", cfg)
				}
			},
		},
		{
			name: "gcp disk snapshot",
			record: func() checkpointRecord {
				record := checkpointRecord{Kind: checkpointKindGCPDisk, TargetOS: targetLinux}
				record.Native.ImageID = "checkpoint-gcp"
				record.Native.Resource = "projects/proj/global/snapshots/checkpoint-gcp"
				record.Native.Region = "us-central1-a"
				record.Native.Project = "proj"
				return record
			}(),
			check: func(t *testing.T, cfg Config) {
				if cfg.Provider != "gcp" || cfg.GCP.Zone != "us-central1-a" || cfg.GCP.Project != "proj" || cfg.GCP.Snapshot == "" || !cfg.GCP.projectExplicit {
					t.Fatalf("gcp snapshot config not applied: %#v", cfg)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFlagSet("checkpoint fork", io.Discard)
			_ = fs.String("type", "", "provider type")
			cfg := defaultConfig()
			cfg.Provider = "hetzner"
			cfg.Class = "standard"
			if err := applyNativeCheckpointForkConfig(&cfg, fs, tc.record); err != nil {
				t.Fatal(err)
			}
			tc.check(t, cfg)
			if cfg.ServerTypeExplicit {
				t.Fatal("ServerTypeExplicit=true, want false")
			}
		})
	}
}

func TestApplyNativeCheckpointForkConfigPreservesDesktopCapability(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	cfg := defaultConfig()
	cfg.Desktop = false
	record := checkpointRecord{Kind: checkpointKindAzureOS, TargetOS: targetWindows, WindowsMode: windowsModeNormal, Desktop: true}
	record.Native.ImageID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/snapshots/checkpoint-azure"
	record.Native.Region = "eastus"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}
	if !cfg.Desktop {
		t.Fatal("Desktop=false, want checkpoint desktop capability preserved for credential rotation")
	}
}

func TestApplyNativeCheckpointForkConfigForParallelsPreservesCloneModeSelection(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	_ = fs.String("parallels-clone-mode", "", "Parallels clone mode")
	cfg := baseConfig()
	cfg.Provider = "hetzner"
	record := checkpointRecord{Kind: checkpointKindParallels, TargetOS: targetMacOS}
	record.Native.ImageID = "{snap1}"
	record.Native.Resource = "vm1"
	record.Native.State = "poweron"
	record.Native.Region = "mac-host"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "parallels" || cfg.Parallels.SourceID != "vm1" || cfg.Parallels.SourceSnapshotID != "{snap1}" || cfg.Parallels.Host != "mac-host" {
		t.Fatalf("parallels config not applied: %#v", cfg)
	}
	if cfg.Parallels.CloneMode != "" {
		t.Fatalf("snapshot forks should defer the default until host selection, got %q", cfg.Parallels.CloneMode)
	}

	cfg = baseConfig()
	cfg.Provider = "hetzner"
	cfg.Parallels.CloneMode = "linked"
	fs = newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	_ = fs.String("parallels-clone-mode", "", "Parallels clone mode")
	if err := parseFlags(fs, []string{"--parallels-clone-mode", "linked"}); err != nil {
		t.Fatal(err)
	}
	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}
	if cfg.Parallels.CloneMode != "linked" {
		t.Fatalf("explicit clone mode should be preserved, got %q", cfg.Parallels.CloneMode)
	}
}

func TestApplyNativeCheckpointForkConfigHonorsAzureOSDiskFlagAfterProviderRewrite(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	_ = fs.String("azure-os-disk", AzureOSDiskManaged, "Azure OS disk mode")
	if err := parseFlags(fs, []string{"--azure-os-disk", "ephemeral"}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Provider = "hetzner"
	cfg.Azure.OSDisk = AzureOSDiskManaged
	record := checkpointRecord{Kind: checkpointKindAzureOS, TargetOS: targetLinux}
	record.Native.ImageID = "checkpoint-azure"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "azure" {
		t.Fatalf("Provider=%q", cfg.Provider)
	}
	if cfg.Azure.OSDisk != AzureOSDiskEphemeral || !cfg.Azure.OSDiskExplicit {
		t.Fatalf("AzureOSDisk=%q explicit=%t", cfg.Azure.OSDisk, cfg.Azure.OSDiskExplicit)
	}
}

func TestApplyNativeCheckpointForkConfigHonorsEmptyAzureOSDiskFlag(t *testing.T) {
	fs := newFlagSet("checkpoint fork", io.Discard)
	_ = fs.String("type", "", "provider type")
	_ = fs.String("azure-os-disk", AzureOSDiskManaged, "Azure OS disk mode")
	if err := parseFlags(fs, []string{"--azure-os-disk="}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Provider = "hetzner"
	cfg.Azure.OSDisk = AzureOSDiskEphemeral
	cfg.Azure.OSDiskExplicit = true
	record := checkpointRecord{Kind: checkpointKindAzureOS, TargetOS: targetLinux}
	record.Native.ImageID = "checkpoint-azure"

	if err := applyNativeCheckpointForkConfig(&cfg, fs, record); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "azure" {
		t.Fatalf("Provider=%q", cfg.Provider)
	}
	if cfg.Azure.OSDisk != AzureOSDiskManaged || !cfg.Azure.OSDiskExplicit {
		t.Fatalf("AzureOSDisk=%q explicit=%t", cfg.Azure.OSDisk, cfg.Azure.OSDiskExplicit)
	}
}

func TestApplyNativeCheckpointForkConfigReappliesFinalProviderFlags(t *testing.T) {
	defaults := defaultConfig()
	fs := newFlagSet("checkpoint fork", io.Discard)
	leaseFlags := registerLeaseCreateFlags(fs, defaults)
	if err := parseInterspersedFlags(fs, []string{
		"chk_local",
		"--local-container-volume", "/host/data:/mnt/data:ro",
	}); err != nil {
		t.Fatal(err)
	}
	cfg := defaults
	cfg.Provider = "hetzner"
	record := checkpointRecord{Kind: checkpointKindDockerCommit, TargetOS: targetLinux}
	record.Native.Direct = true
	record.Native.ImageID = "sha256:checkpoint"
	record.Native.Name = "crabbox-checkpoint"
	record.Native.Metadata = map[string]string{
		"runtime":             "docker",
		"container_user":      "runner",
		"container_work_root": "/workspace/crabbox",
	}

	if err := applyNativeCheckpointForkConfigAndFlags(&cfg, fs, record, leaseFlags.ProviderFlags); err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "local-container" {
		t.Fatalf("Provider=%q, want local-container", cfg.Provider)
	}
	if len(cfg.LocalContainer.Volumes) != 1 || cfg.LocalContainer.Volumes[0] != "/host/data:/mnt/data:ro" {
		t.Fatalf("Volumes=%#v, want explicit fork bind mount", cfg.LocalContainer.Volumes)
	}
}

func TestApplyNativeCheckpointForkConfigDoesNotReapplyIdentityFlags(t *testing.T) {
	defaults := defaultConfig()
	fs := newFlagSet("checkpoint fork", io.Discard)
	leaseFlags := registerLeaseCreateFlags(fs, defaults)
	if err := parseInterspersedFlags(fs, []string{
		"chk_local",
		"--local-container-image", "ubuntu:latest",
		"--local-container-docker-socket",
		"--local-container-volume", "/host/data:/mnt/data:ro",
	}); err != nil {
		t.Fatal(err)
	}
	cfg := defaults
	cfg.Provider = "hetzner"
	record := checkpointRecord{Kind: checkpointKindDockerCommit, TargetOS: targetLinux}
	record.Native.Direct = true
	record.Native.ImageID = "sha256:checkpoint"
	record.Native.Name = "crabbox-checkpoint"
	record.Native.Metadata = map[string]string{
		"runtime":             "docker",
		"container_user":      "runner",
		"container_work_root": "/workspace/crabbox",
	}

	if err := applyNativeCheckpointForkConfigAndFlags(&cfg, fs, record, leaseFlags.ProviderFlags); err != nil {
		t.Fatal(err)
	}
	if cfg.LocalContainer.Image != "sha256:checkpoint" {
		t.Fatalf("Image=%q, want checkpoint identity", cfg.LocalContainer.Image)
	}
	if cfg.LocalContainer.DockerSocket {
		t.Fatal("DockerSocket=true, want checkpoint fork invariant preserved")
	}
	if len(cfg.LocalContainer.Volumes) != 1 {
		t.Fatalf("Volumes=%#v, want fork-safe bind mount", cfg.LocalContainer.Volumes)
	}
}

type checkpointWorkdirValidatorBackend struct {
	testSSHBackend
	gotLease    LeaseTarget
	gotWorkdirs []string
	err         error
}

func (b *checkpointWorkdirValidatorBackend) ValidateCheckpointForkWorkdir(_ context.Context, lease LeaseTarget, workdir string) error {
	b.gotLease = lease
	b.gotWorkdirs = append(b.gotWorkdirs, workdir)
	return b.err
}

func TestValidateCheckpointForkWorkdirUsesProviderHook(t *testing.T) {
	backend := &checkpointWorkdirValidatorBackend{
		testSSHBackend: testSSHBackend{spec: ProviderSpec{Name: "local-container"}},
	}
	lease := LeaseTarget{LeaseID: "cbx_checkpoint", Server: Server{CloudID: "container123"}}

	if err := validateCheckpointForkWorkdirs(context.Background(), backend, lease, "/source/work", "/destination/work"); err != nil {
		t.Fatal(err)
	}
	if backend.gotLease.LeaseID != lease.LeaseID || len(backend.gotWorkdirs) != 2 || backend.gotWorkdirs[0] != "/source/work" || backend.gotWorkdirs[1] != "/destination/work" {
		t.Fatalf("validation request lease=%#v workdirs=%#v", backend.gotLease, backend.gotWorkdirs)
	}
}

func TestParseInterspersedFlagsPreservesArguments(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{args: []string{"chk_123", "--id", "cbx_123", "--clear=false"}, want: []string{"chk_123"}},
		{args: []string{"--id", "cbx_123", "--clear=false", "--", "--help"}, want: []string{"--help"}},
		{args: []string{"chk_123", "--id", "cbx_123", "--clear=false", "--", "--help"}, want: []string{"chk_123", "--help"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			fs := newFlagSet("checkpoint restore", io.Discard)
			id := fs.String("id", "", "lease id")
			clear := fs.Bool("clear", true, "clear")
			if err := parseInterspersedFlags(fs, tc.args); err != nil {
				t.Fatal(err)
			}
			if *id != "cbx_123" || *clear {
				t.Fatalf("flags id=%q clear=%t", *id, *clear)
			}
			if !reflect.DeepEqual(fs.Args(), tc.want) {
				t.Fatalf("args=%q, want %q", fs.Args(), tc.want)
			}
		})
	}
}

func TestParseInterspersedFlagsRejectsTrailingValueFlagWithoutValue(t *testing.T) {
	fs := newFlagSet("checkpoint restore", io.Discard)
	id := fs.String("id", "", "lease id")
	fs.Bool("clear", true, "clear")
	for _, args := range [][]string{
		{"chk_123", "--clear=false", "--id"},
		{"chk_123", "--id", "--clear=false"},
	} {
		*id = ""
		err := parseInterspersedFlags(fs, args)
		if err == nil || !strings.Contains(err.Error(), "flag needs an argument: -id") {
			t.Fatalf("args=%q err=%v id=%q, want missing --id value", args, err, *id)
		}
	}
}

func TestRemoteCheckpointArchiveCommand(t *testing.T) {
	cmd := remoteCheckpointArchiveCommand("/work/cbx_123/my app")
	for _, want := range []string{
		"test -d",
		"/work/cbx_123/my app",
		"tar -C",
		"--exclude",
		"./.crabbox/env",
		"./.crabbox/scripts",
		"-czf - .",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command missing %q: %s", want, cmd)
		}
	}
}

func TestRemoteCheckpointRestoreCommandClearsWorkdir(t *testing.T) {
	cmd := remoteCheckpointRestoreCommand("/work/repo", true)
	for _, want := range []string{
		"mktemp /tmp/crabbox-checkpoint.XXXXXX",
		"trap cleanup EXIT INT TERM",
		"cat > \"$tmp\"",
		"mkdir -p",
		"/work/repo",
		"find",
		"-mindepth 1 -maxdepth 1 -exec rm -rf -- {} +",
		"tar -C",
		"-xzf",
		"rm -f --",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command missing %q: %s", want, cmd)
		}
	}
}

func TestRemoteRelocateNativeCheckpointWorkdirCommand(t *testing.T) {
	cmd := remoteRelocateNativeCheckpointWorkdirCommand("/work/cbx_old/app", "/work/cbx_new/app")
	for _, want := range []string{
		"/work/cbx_old/app",
		"/work/cbx_new/app",
		"test -d",
		"mkdir -p",
		"mv",
		"elif ! test -e \"$src\" && test -d \"$dst\"",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command missing %q: %s", want, cmd)
		}
	}
	if got := remoteRelocateNativeCheckpointWorkdirCommand("/work/app", "/work/app"); got != "" {
		t.Fatalf("same workdir command=%q, want empty", got)
	}
}

type checkpointParallelsRunner struct {
	vmState       string
	snapshotState string
	snapshotName  string
	commands      []string
}

func (r *checkpointParallelsRunner) Run(_ context.Context, req LocalCommandRequest) (LocalCommandResult, error) {
	if len(req.Args) == 0 {
		return LocalCommandResult{}, nil
	}
	r.commands = append(r.commands, req.Args[0])
	switch req.Args[0] {
	case "list":
		return LocalCommandResult{Stdout: `[{"ID":"vm1","Name":"test-vm","State":"` + r.vmState + `"}]`}, nil
	case "snapshot":
		for i, arg := range req.Args {
			if arg == "--name" && i+1 < len(req.Args) {
				r.snapshotName = req.Args[i+1]
				break
			}
		}
		return LocalCommandResult{}, nil
	case "snapshot-list":
		return LocalCommandResult{Stdout: `{"{snap1}":{"name":"` + r.snapshotName + `","state":"` + r.snapshotState + `"}}`}, nil
	default:
		return LocalCommandResult{}, nil
	}
}

func (r *checkpointParallelsRunner) called(name string) bool {
	for _, command := range r.commands {
		if command == name {
			return true
		}
	}
	return false
}

func TestNativeCreateNotSubmittedResolvesVerifiedRollbackOnly(t *testing.T) {
	unsub := NativeCheckpointNotSubmittedError{Cause: errors.New("rolled back")}
	if !nativeCreateNotSubmitted(CoordinatorImage{}, unsub, checkpointRecord{}) {
		t.Fatal("verified rollback must resolve the pending reservation")
	}
	if nativeCreateNotSubmitted(CoordinatorImage{ID: "img"}, unsub, checkpointRecord{}) {
		t.Fatal("a returned image must keep the record")
	}
	if nativeCreateNotSubmitted(CoordinatorImage{}, errors.New("unverified cleanup"), checkpointRecord{}) {
		t.Fatal("plain error must not attest non-submission")
	}
}

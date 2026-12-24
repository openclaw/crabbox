package platinum

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

func TestLifecycleWarmupStatusRunListStop(t *testing.T) {
	fake := newFakePlatinum(t)
	fake.createState = "provisioning"
	b := newTestBackend(t, fake)
	var stdout, stderr bytes.Buffer
	b.rt.Stdout, b.rt.Stderr = &stdout, &stderr
	repo := tempGitRepo(t)

	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "my-app", Root: repo}, Keep: true, RequestedSlug: "blue-crab"}); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	if len(fake.created) != 1 {
		t.Fatalf("created=%#v", fake.created)
	}
	created := fake.created[0]
	if created.Template != "pt-base" || created.TTLSeconds != 1800 || !strings.HasPrefix(created.Name, "crabbox-my-app-") {
		t.Fatalf("create request=%#v", created)
	}
	if created.Metadata[metadataProviderKey] != providerName || created.Metadata[metadataEndpointKey] != platinumEndpointScope(fake.server.URL) || created.Metadata[metadataNameKey] != created.Name {
		t.Fatalf("create metadata=%#v", created.Metadata)
	}
	if fake.provisionGets != 1 {
		t.Fatalf("warmup did not wait for running: provisionGets=%d", fake.provisionGets)
	}
	sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
	leaseID := leasePrefix + sandboxID
	if !strings.Contains(stdout.String(), "leased "+leaseID+" slug=blue-crab provider=platinum sandbox="+sandboxID) {
		t.Fatalf("warmup stdout=%q", stdout.String())
	}
	claim, err := core.ReadLeaseClaim(leaseID)
	if err != nil {
		t.Fatal(err)
	}
	if claim.Provider != providerName || claim.Slug != "blue-crab" || claimOrganization(claim) != testOrgID || created.Metadata[metadataScopeKey] != claim.ProviderScope {
		t.Fatalf("claim=%#v metadata=%#v", claim, created.Metadata)
	}
	if strings.Contains(mustReadClaimJSON(t, leaseID), testAPIKey) || strings.Contains(stdout.String()+stderr.String(), testAPIKey) {
		t.Fatal("API key leaked into claim or output")
	}

	view, err := b.Status(context.Background(), core.StatusRequest{ID: "blue-crab", Wait: true, WaitTimeout: time.Minute})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !view.Ready || view.State != "running" || view.ID != leaseID || view.ServerID != sandboxID || view.Labels["region"] != "eu-west" {
		t.Fatalf("status=%#v", view)
	}

	fake.onCommand = func(source string, req processRequest) fakeCommandResult {
		if source == "exec 'go' 'test' './...'" {
			return fakeCommandResult{stdout: "ok  example.test/my-app\n", stderr: "warn\n"}
		}
		return fakeCommandResult{}
	}
	stdout.Reset()
	stderr.Reset()
	result, err := b.Run(context.Background(), core.RunRequest{
		Repo:    core.Repo{Name: "my-app", Root: repo},
		ID:      "blue-crab",
		Command: []string{"go", "test", "./..."},
	})
	if err != nil {
		t.Fatalf("Run: %v stderr=%s", err, stderr.String())
	}
	if result.ExitCode != 0 || result.LeaseID != leaseID || result.Session == nil || !result.Session.Reused || !result.Session.Kept || !result.SyncDelegated {
		t.Fatalf("result=%#v session=%#v", result, result.Session)
	}
	if stdout.String() != "ok  example.test/my-app\n" || !strings.Contains(stderr.String(), "warn\n") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if len(fake.uploads) != 1 || !strings.HasPrefix(fake.uploads[0].path, "/tmp/crabbox-sync-") || fake.uploads[0].size == 0 || fake.uploads[0].contentLength != int64(fake.uploads[0].size) {
		t.Fatalf("uploads=%#v", fake.uploads)
	}
	sources := processSources(fake.processRequests())
	if !containsAll(sources, "mkdir -p", defaultWorkdir) || !containsAll(sources, "tar -xzf", fake.uploads[0].path) || !containsAll(sources, "rm -f", fake.uploads[0].path) {
		t.Fatalf("workspace commands=%#v", sources)
	}
	last := fake.processRequests()[len(fake.processRequests())-1]
	if last.Cwd != defaultWorkdir {
		t.Fatalf("command cwd=%q", last.Cwd)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("reused sandbox was deleted: %#v", fake.deleted)
	}

	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if source == "exec 'false'" {
			return fakeCommandResult{stdout: "failing\n", exitCode: 23}
		}
		return fakeCommandResult{}
	}
	stdout.Reset()
	result, err = b.Run(context.Background(), core.RunRequest{Repo: core.Repo{Name: "my-app", Root: repo}, ID: leaseID, NoSync: true, Command: []string{"false"}})
	var exitErr core.ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 23 || result.ExitCode != 23 || stdout.String() != "failing\n" {
		t.Fatalf("nonzero run err=%v result=%#v stdout=%q", err, result, stdout.String())
	}

	views, err := b.List(context.Background(), core.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(views) != 1 || views[0].CloudID != sandboxID || views[0].Labels["slug"] != "blue-crab" || views[0].Labels["lease"] != leaseID || views[0].Status != "running" {
		t.Fatalf("views=%#v", views)
	}

	stderr.Reset()
	if err := b.Stop(context.Background(), core.StopRequest{ID: "blue-crab"}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != sandboxID || !strings.Contains(stderr.String(), "released lease="+leaseID) {
		t.Fatalf("deleted=%#v stderr=%q", fake.deleted, stderr.String())
	}
	if claim, err := core.ReadLeaseClaim(leaseID); err != nil || claim.LeaseID != "" {
		t.Fatalf("claim retained after stop: %#v err=%v", claim, err)
	}
	if views, err := b.List(context.Background(), core.ListRequest{}); err != nil || len(views) != 0 {
		t.Fatalf("inventory after stop=%#v err=%v", views, err)
	}
}

func TestRunOneShotDeletesSandboxAndStripsProviderKey(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	var stdout, stderr bytes.Buffer
	b.rt.Stdout, b.rt.Stderr = &stdout, &stderr
	fake.onCommand = func(string, processRequest) fakeCommandResult { return fakeCommandResult{stdout: "hi\n"} }

	result, err := b.Run(context.Background(), core.RunRequest{
		Repo:      core.Repo{Name: "my-app", Root: t.TempDir()},
		NoSync:    true,
		ShellMode: true,
		Command:   []string{"echo hi && pwd"},
		Env:       map[string]string{"PLATINUM_API_KEY": "secret-value", "CRABBOX_PLATINUM_API_KEY": "secret-value", "CI": "1"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.Session == nil || result.Session.Kept || result.Session.Reused {
		t.Fatalf("session=%#v", result.Session)
	}
	if len(fake.deleted) != 1 || stdout.String() != "hi\n" {
		t.Fatalf("deleted=%#v stdout=%q", fake.deleted, stdout.String())
	}
	if claim, err := core.ReadLeaseClaim(result.LeaseID); err != nil || claim.LeaseID != "" {
		t.Fatalf("one-shot claim retained: %#v err=%v", claim, err)
	}
	requests := fake.processRequests()
	command := requests[len(requests)-1]
	if command.Cmd[4] != "echo hi && pwd" || command.Env["CI"] != "1" || command.Env["PLATINUM_API_KEY"] != "" || command.Env["CRABBOX_PLATINUM_API_KEY"] != "" {
		t.Fatalf("command=%#v", command)
	}
	if !strings.Contains(stderr.String(), "did not forward provider authentication variables: CRABBOX_PLATINUM_API_KEY,PLATINUM_API_KEY") || strings.Contains(stderr.String(), "secret-value") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestRunStreamReconnectResumesAtOffsets(t *testing.T) {
	fake := newFakePlatinum(t)
	fake.dropStreams = 1
	b := newTestBackend(t, fake)
	var stdout bytes.Buffer
	b.rt.Stdout = &stdout
	fake.onCommand = func(string, processRequest) fakeCommandResult {
		return fakeCommandResult{stdout: "first half|second half\n", exitCode: 0}
	}
	if _, err := b.Run(context.Background(), core.RunRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, NoSync: true, Command: []string{"true"}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stdout.String() != "first half|second half\n" {
		t.Fatalf("stdout=%q, want each byte once", stdout.String())
	}
	if fake.streams < 3 {
		t.Fatalf("streams=%d, want reconnect after the dropped stream", fake.streams)
	}
}

func TestRunCancellationStopsRemoteProcess(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if strings.HasPrefix(source, "exec ") {
			fake.mu.Lock()
			fake.hangStreams = true
			fake.streamStarted = make(chan string, 1)
			started := fake.streamStarted
			fake.mu.Unlock()
			go func() {
				<-started
				cancel()
			}()
		}
		return fakeCommandResult{}
	}
	_, err := b.Run(ctx, core.RunRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, NoSync: true, Command: []string{"sleep", "600"}})
	if err == nil {
		t.Fatal("cancelled run succeeded")
	}
	fake.mu.Lock()
	killed := append([]string(nil), fake.killed...)
	deleted := append([]string(nil), fake.deleted...)
	fake.mu.Unlock()
	if len(killed) != 1 || len(deleted) != 1 {
		t.Fatalf("killed=%v deleted=%v", killed, deleted)
	}
}

func TestCreateFailureRollsBackSandbox(t *testing.T) {
	fake := newFakePlatinum(t)
	fake.createState = "provisioning"
	fake.readyState = "failed-provision"
	b := newTestBackend(t, fake)
	err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true})
	if err == nil || !strings.Contains(err.Error(), `entered state "failed-provision"`) {
		t.Fatalf("err=%v", err)
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("failed create not rolled back: %#v", fake.deleted)
	}
	claims, err := listPlatinumLeaseClaims()
	if err != nil || len(claims) != 0 {
		t.Fatalf("claims=%#v err=%v", claims, err)
	}
}

func TestReadinessFailureAfterAllocationRollsBackSandbox(t *testing.T) {
	fake := newFakePlatinum(t)
	fake.failGets = 1
	b := newTestBackend(t, fake)
	var stderr bytes.Buffer
	b.rt.Stderr = &stderr
	err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true})
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err=%v", err)
	}
	if len(fake.created) != 1 || len(fake.deleted) != 1 || len(fake.sandboxes) != 0 {
		t.Fatalf("created=%d deleted=%v remaining=%d", len(fake.created), fake.deleted, len(fake.sandboxes))
	}
	if !strings.Contains(stderr.String(), "created provider=platinum sandbox="+fake.deleted[0]) {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if claims, _ := listPlatinumLeaseClaims(); len(claims) != 0 {
		t.Fatalf("claims=%#v", claims)
	}
}

func TestCancellationDuringCreateStillRollsBackAllocatedSandbox(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.onCreate = func() {
		cancel()
		time.Sleep(50 * time.Millisecond)
	}
	_, err := b.Run(ctx, core.RunRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, NoSync: true, Command: []string{"true"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.created) != 1 || len(fake.deleted) != 1 || len(fake.sandboxes) != 0 || len(fake.processes) != 0 {
		t.Fatalf("created=%d deleted=%v remaining=%d processes=%d", len(fake.created), fake.deleted, len(fake.sandboxes), len(fake.processes))
	}
	if claims, _ := listPlatinumLeaseClaims(); len(claims) != 0 {
		t.Fatalf("claims=%#v", claims)
	}
}

func TestStopForgetsMissingSandboxOnlyForSameOrganization(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true, RequestedSlug: "gone"}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	for id := range fake.sandboxes {
		delete(fake.sandboxes, id)
	}
	fake.orgID = "org_other"
	fake.mu.Unlock()
	if err := b.Stop(context.Background(), core.StopRequest{ID: "gone"}); err == nil || !strings.Contains(err.Error(), "different organization") {
		t.Fatalf("stop with another organization's key err=%v", err)
	}
	if claims, _ := listPlatinumLeaseClaims(); len(claims) != 1 {
		t.Fatalf("claim removed under the wrong organization: %#v", claims)
	}
	fake.mu.Lock()
	fake.orgID = testOrgID
	fake.mu.Unlock()
	if err := b.Stop(context.Background(), core.StopRequest{ID: "gone"}); err != nil {
		t.Fatalf("stop of absent sandbox: %v", err)
	}
	if claims, _ := listPlatinumLeaseClaims(); len(claims) != 0 {
		t.Fatalf("claim retained: %#v", claims)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("absent sandbox deleted: %#v", fake.deleted)
	}
}

func TestStopRefusesSandboxWithForeignOwnership(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true, RequestedSlug: "mine"}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	for _, sb := range fake.sandboxes {
		sb.Metadata[metadataScopeKey] = "someone-else"
	}
	fake.mu.Unlock()
	if err := b.Stop(context.Background(), core.StopRequest{ID: "mine"}); err == nil || !strings.Contains(err.Error(), "ownership metadata does not match") {
		t.Fatalf("err=%v", err)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("deleted=%#v", fake.deleted)
	}
}

func TestCleanupHonorsDryRunExpiryAndOrganization(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	for _, slug := range []string{"stale", "fresh", "missing"} {
		if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true, RequestedSlug: slug}); err != nil {
			t.Fatal(err)
		}
	}
	claims, err := listPlatinumLeaseClaims()
	if err != nil || len(claims) != 3 {
		t.Fatalf("claims=%#v err=%v", claims, err)
	}
	bySlug := map[string]core.LeaseClaim{}
	for _, claim := range claims {
		bySlug[claim.Slug] = claim
	}
	for _, slug := range []string{"stale", "missing"} {
		claim := bySlug[slug]
		claim.LastUsedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		claim.IdleTimeoutSeconds = 60
		writeClaimFixture(t, claim)
	}
	foreign := bySlug["fresh"]
	foreign.LeaseID = leasePrefix + "sbx_FOREIGN"
	foreign.Slug = "foreign"
	foreign.ProviderScope = platinumEndpointScope(fake.server.URL) + scopeOrgMarker + "org_other" + scopeOwnershipMarker + "00"
	foreign.LastUsedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	writeClaimFixture(t, foreign)
	fake.mu.Lock()
	delete(fake.sandboxes, sandboxIDForLease(bySlug["missing"].LeaseID))
	fake.mu.Unlock()

	var stdout, stderr bytes.Buffer
	b.rt.Stdout, b.rt.Stderr = &stdout, &stderr
	if err := b.Cleanup(context.Background(), core.CleanupRequest{DryRun: true}); err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	staleID := sandboxIDForLease(bySlug["stale"].LeaseID)
	if !strings.Contains(stdout.String(), "would delete sandbox="+staleID) || !strings.Contains(stdout.String(), "would remove claim lease="+bySlug["missing"].LeaseID) {
		t.Fatalf("dry-run stdout=%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "skip lease="+foreign.LeaseID+" reason=different-organization") {
		t.Fatalf("dry-run stderr=%q", stderr.String())
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("dry-run deleted %#v", fake.deleted)
	}
	if left, _ := listPlatinumLeaseClaims(); len(left) != 4 {
		t.Fatalf("dry-run changed claims: %#v", left)
	}

	stdout.Reset()
	if err := b.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != staleID {
		t.Fatalf("deleted=%#v", fake.deleted)
	}
	left, _ := listPlatinumLeaseClaims()
	slugs := map[string]bool{}
	for _, claim := range left {
		slugs[claim.Slug] = true
	}
	if len(left) != 2 || !slugs["fresh"] || !slugs["foreign"] {
		t.Fatalf("claims after cleanup=%#v", left)
	}
	if !strings.Contains(stdout.String(), "platinum cleanup removed=1 claims_removed=1 checked=3") {
		t.Fatalf("summary=%q", stdout.String())
	}
}

func TestListSkipsForeignInventoryAndPagesThroughResults(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true, RequestedSlug: "ours"}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	for i := 0; i < platinumListPageSize+5; i++ {
		id := "sbx_OTHER" + strings.Repeat("0", 3) + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		fake.sandboxes[id] = &fakeSandbox{ID: id, State: "running", OrgID: testOrgID, Metadata: map[string]any{"res": map[string]any{"cpuPct": 1.5}}}
	}
	fake.sandboxes["sbx_ZZOTHERENDPOINT"] = &fakeSandbox{ID: "sbx_ZZOTHERENDPOINT", State: "running", OrgID: testOrgID, Metadata: map[string]any{metadataProviderKey: providerName, metadataEndpointKey: "endpoint-sha256:other"}}
	fake.mu.Unlock()
	views, err := b.List(context.Background(), core.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(views) != 1 || views[0].Labels["slug"] != "ours" {
		t.Fatalf("views=%#v", views)
	}
}

func TestDoctorChecksIdentityAndInventoryWithoutMutation(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	if _, err := b.Doctor(context.Background(), core.DoctorRequest{}); err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if fake.identities != 1 || len(fake.created) != 0 || len(fake.deleted) != 0 {
		t.Fatalf("identities=%d created=%d deleted=%d", fake.identities, len(fake.created), len(fake.deleted))
	}
	t.Setenv("PLATINUM_API_KEY", "")
	if _, err := b.Doctor(context.Background(), core.DoctorRequest{}); err == nil || !strings.Contains(err.Error(), "needs an API key") {
		t.Fatalf("missing key err=%v", err)
	}
}

func processSources(reqs []processRequest) []string {
	out := make([]string, 0, len(reqs))
	for _, req := range reqs {
		if len(req.Cmd) == 5 {
			out = append(out, req.Cmd[4])
		}
	}
	return out
}

func containsAll(sources []string, needles ...string) bool {
	for _, source := range sources {
		matched := true
		for _, needle := range needles {
			if !strings.Contains(source, needle) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func tempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/my-app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func mustReadClaimJSON(t *testing.T, leaseID string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "crabbox", "claims", leaseID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeClaimFixture(t *testing.T, claim core.LeaseClaim) {
	t.Helper()
	data, err := json.MarshalIndent(claim, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "crabbox", "claims", claim.LeaseID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCancellationDuringProcessStartStopsAdmittedProcess(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if strings.HasPrefix(source, "exec ") {
			// Platinum admits the process, but the caller is cancelled before the start response arrives.
			cancel()
			time.Sleep(50 * time.Millisecond)
		}
		return fakeCommandResult{}
	}
	_, err := b.Run(ctx, core.RunRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, NoSync: true, Command: []string{"sleep", "600"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.killed) != 1 {
		t.Fatalf("the admitted process was not stopped: killed=%v processes=%d", fake.killed, len(fake.processes))
	}
}

func TestStopAndCleanupAcceptAnInheritedCreationTTLAboveTheCap(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	repo := tempGitRepo(t)
	t.Chdir(repo)
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "my-app", Root: repo}, Keep: true, RequestedSlug: "kept-crab"}); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
	t.Setenv("CRABBOX_TTL", "25h")
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", fake.server.URL)
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	if err := app.Run(context.Background(), []string{"cleanup", "--provider", "platinum", "--dry-run"}); err != nil {
		t.Errorf("cleanup --dry-run with CRABBOX_TTL=25h: %v\n%s", err, out.String())
	}
	if err := app.Run(context.Background(), []string{"stop", "--provider", "platinum", "kept-crab"}); err != nil {
		t.Fatalf("stop with CRABBOX_TTL=25h: %v\n%s", err, out.String())
	}
	fake.mu.Lock()
	deleted := append([]string(nil), fake.deleted...)
	fake.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != sandboxID {
		t.Fatalf("stop did not release the sandbox: deleted=%v output=%s", deleted, out.String())
	}
	if claims, _ := listPlatinumLeaseClaims(); len(claims) != 0 {
		t.Fatalf("claim retained after stop: %#v", claims)
	}
}

func TestCreationStillRejectsALifetimeAboveThePlatinumCap(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	b.cfg.TTL = 25 * time.Hour
	err := b.Warmup(context.Background(), core.WarmupRequest{Repo: core.Repo{Name: "app", Root: t.TempDir()}, Keep: true})
	if err == nil || !strings.Contains(err.Error(), "must not exceed 86400") {
		t.Fatalf("Warmup with a 25h lifetime err=%v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.created) != 0 || fake.identities != 0 {
		t.Fatalf("rejected creation reached the API: created=%d identities=%d", len(fake.created), fake.identities)
	}
}

func TestRunReportsAProcessKilledAtItsDeadlineAsATimeout(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	var stdout, stderr bytes.Buffer
	b.rt.Stdout, b.rt.Stderr = &stdout, &stderr
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if source == "exec 'sleep' '30'" {
			return fakeCommandResult{stdout: "started\n", exitCode: 137, signal: 9, timedOut: true}
		}
		return fakeCommandResult{}
	}
	result, err := b.Run(context.Background(), core.RunRequest{
		Repo: core.Repo{Name: "app", Root: t.TempDir()}, NoSync: true, TimingJSON: true, Command: []string{"sleep", "30"},
	})
	want := shared.FinalizeDelegatedCommandOutcome(137, context.DeadlineExceeded)
	if result.Status != core.RunStatusTimedOut || result.ErrorKind != core.RunErrorTimeout || result.ExitCode != want.ExitCode {
		t.Fatalf("outcome status=%s kind=%s exit=%d, want %s/%s exit=%d (err=%v)", result.Status, result.ErrorKind, result.ExitCode, want.Status, want.ErrorKind, want.ExitCode, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || core.ExitCodeForError(err, 0) != result.ExitCode || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err=%v exit=%d, want a timeout with exit %d", err, core.ExitCodeForError(err, 0), result.ExitCode)
	}
	var timing struct {
		ExitCode  int    `json:"exitCode"`
		RunStatus string `json:"runStatus"`
		ErrorKind string `json:"errorKind"`
	}
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(line, "{") {
			if jsonErr := json.Unmarshal([]byte(line), &timing); jsonErr != nil {
				t.Fatalf("timing line %q: %v", line, jsonErr)
			}
		}
	}
	if timing.RunStatus != string(core.RunStatusTimedOut) || timing.ErrorKind != string(core.RunErrorTimeout) || timing.ExitCode != result.ExitCode {
		t.Fatalf("timing=%+v stderr=%s", timing, stderr.String())
	}
	if stdout.String() != "started\n" {
		t.Fatalf("output before the timeout was lost: %q", stdout.String())
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deleted) != 1 || result.Session == nil || result.Session.Kept {
		t.Fatalf("one-shot sandbox not released after the timeout: deleted=%v session=%#v", fake.deleted, result.Session)
	}
}

func TestCreationRefusesALifetimeCeilingBelowPlatinumsMinimum(t *testing.T) {
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	t.Chdir(tempGitRepo(t))
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", fake.server.URL)
	t.Setenv("CRABBOX_MAX_TTL", "30s")
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	err := app.Run(context.Background(), []string{"run", "--provider", "platinum", "--no-sync", "--", "true"})
	if err == nil || !strings.Contains(err.Error(), "below Platinum's 60-second minimum") || core.ExitCodeForError(err, 0) != 2 {
		t.Errorf("run with CRABBOX_MAX_TTL=30s: err=%v\n%s", err, out.String())
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, created := range fake.created {
		t.Errorf("sandbox requested with ttl_seconds=%d above the 30s lifetime ceiling", created.TTLSeconds)
	}
	if fake.identities != 0 {
		t.Errorf("the refusal reached the API: identities=%d", fake.identities)
	}
}

func TestCreateWithAnUncertainOutcomeNamesTheSandbox(t *testing.T) {
	for _, tc := range []struct {
		outcome  string
		original string
		hint     bool
	}{
		{"lost", "platinum POST", true},
		{"unavailable", "503 Service Unavailable: upstream timed out", true},
		{"rejected", "403 Forbidden: api key lacks sandbox access", false},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			fake := newFakePlatinum(t)
			fake.createOutcome = tc.outcome
			b := newTestBackend(t, fake)
			repo := core.Repo{Name: "my-app", Root: t.TempDir()}
			warmupErr := b.Warmup(context.Background(), core.WarmupRequest{Repo: repo, Keep: true})
			_, runErr := b.Run(context.Background(), core.RunRequest{Repo: repo, NoSync: true, Command: []string{"true"}})
			fake.mu.Lock()
			created := append([]createSandboxRequest(nil), fake.created...)
			fake.mu.Unlock()
			for i, err := range []error{warmupErr, runErr} {
				if err == nil || !strings.Contains(err.Error(), tc.original) {
					t.Fatalf("attempt %d: err=%v, want the original %q", i, err, tc.original)
				}
				if !tc.hint {
					if strings.Contains(err.Error(), "may have created") || len(created) != 0 {
						t.Fatalf("explicit rejection got a recovery hint: err=%v created=%d", err, len(created))
					}
					continue
				}
				if len(created) != 2 || !strings.HasPrefix(created[i].Name, "crabbox-my-app-") {
					t.Fatalf("create requests=%#v", created)
				}
				want := "Platinum may have created sandbox " + created[i].Name + " before the response was lost; check the Platinum dashboard or GET " + fake.server.URL + "/v1/sandboxes and delete it"
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("attempt %d: err=%v\nwant hint %q", i, err, want)
				}
			}
			var apiErr *platinumAPIError
			if tc.outcome != "lost" && (!errors.As(warmupErr, &apiErr) || core.ExitCodeForError(warmupErr, 0) != 5) {
				t.Fatalf("original API error not preserved: %v (exit %d)", warmupErr, core.ExitCodeForError(warmupErr, 0))
			}
			if claims, _ := listPlatinumLeaseClaims(); len(claims) != 0 {
				t.Fatalf("claims=%#v", claims)
			}
		})
	}
}

func TestWorkloadAdmissionIsMarkedOnlyForTheWorkload(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	var stderr bytes.Buffer
	b.rt.Stderr = &stderr
	if _, err := b.Run(context.Background(), core.RunRequest{Repo: core.Repo{Name: "my-app", Root: tempGitRepo(t)}, Command: []string{"true"}}); err != nil {
		t.Fatalf("Run: %v\n%s", err, stderr.String())
	}
	fake.mu.Lock()
	processes := len(fake.processes)
	fake.mu.Unlock()
	workload := fmt.Sprintf("p_%016d", processes)
	if processes < 2 || strings.Count(stderr.String(), "platinum workload started handle=") != 1 ||
		!strings.Contains(stderr.String(), "platinum workload started handle="+workload+"\n") {
		t.Fatalf("want one admission marker for the workload %s among %d processes:\n%s", workload, processes, stderr.String())
	}
}

func TestProcessStartDeadlineIsNotAnAdmittedWorkload(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	b.cleanupTimeoutOverride = 100 * time.Millisecond
	var stderr bytes.Buffer
	b.rt.Stderr = &stderr
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if source == "exec 'sleep' '30'" {
			time.Sleep(400 * time.Millisecond)
		}
		return fakeCommandResult{}
	}
	result, err := b.Run(context.Background(), core.RunRequest{
		Repo: core.Repo{Name: "app", Root: t.TempDir()}, NoSync: true, TimingJSON: true, Command: []string{"sleep", "30"},
	})
	if !errors.Is(err, context.DeadlineExceeded) || result.ErrorKind != core.RunErrorTimeout || result.Command <= 0 {
		t.Fatalf("err=%v kind=%s command=%s, want a start deadline timed with the command", err, result.ErrorKind, result.Command)
	}
	if strings.Contains(stderr.String(), "platinum workload started") {
		t.Fatalf("a start request that never returned a handle was reported as admitted:\n%s", stderr.String())
	}
}

func TestRetainedRunWithALostProcessHandleExplainsRecovery(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	repo := core.Repo{Name: "app", Root: t.TempDir()}
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: repo, Keep: true, RequestedSlug: "kept-crab"}); err != nil {
		t.Fatal(err)
	}
	sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
	leaseID := leasePrefix + sandboxID
	b.cleanupTimeoutOverride = 100 * time.Millisecond
	slowStart := func(source string, _ processRequest) fakeCommandResult {
		if source == "exec 'sleep' '30'" {
			time.Sleep(400 * time.Millisecond)
		}
		return fakeCommandResult{}
	}
	fake.onCommand = slowStart
	result, err := b.Run(context.Background(), core.RunRequest{Repo: repo, ID: "kept-crab", NoSync: true, Command: []string{"sleep", "30"}})
	for _, want := range []string{
		"the start outcome is unknown", "lease " + leaseID, "slug kept-crab", "sandbox " + sandboxID,
		"`crabbox stop --provider platinum --platinum-base-url '" + fake.server.URL + "' --id 'kept-crab'`",
		"GET " + fake.server.URL + "/v1/sandboxes/" + sandboxID + "/processes",
		"DELETE " + fake.server.URL + "/v1/sandboxes/" + sandboxID + "/processes/<handle>",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("retained run err=%v\nwant %q", err, want)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) || result.ErrorKind != core.RunErrorTimeout || result.Session == nil || !result.Session.Kept {
		t.Fatalf("kind=%s session=%#v err=%v", result.ErrorKind, result.Session, err)
	}

	_, err = b.Run(context.Background(), core.RunRequest{Repo: repo, NoSync: true, Command: []string{"sleep", "30"}})
	if err == nil || strings.Contains(err.Error(), "start outcome is unknown") {
		t.Fatalf("a one-shot sandbox is deleted, so it needs no recovery hint: %v", err)
	}

	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if source == "exec 'sleep' '30'" {
			return fakeCommandResult{startStatus: http.StatusTooManyRequests}
		}
		return fakeCommandResult{}
	}
	_, err = b.Run(context.Background(), core.RunRequest{Repo: repo, ID: "kept-crab", NoSync: true, Command: []string{"sleep", "30"}})
	if err == nil || !strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "start outcome is unknown") {
		t.Fatalf("an explicit 4xx means nothing started, so no recovery hint: %v", err)
	}
}

func TestCancelledRetainedRunWithALostHandleKeepsCancellationAndRecovery(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	repo := core.Repo{Name: "app", Root: t.TempDir()}
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: repo, Keep: true, RequestedSlug: "kept-crab"}); err != nil {
		t.Fatal(err)
	}
	b.cleanupTimeoutOverride = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if source == "exec 'sleep' '30'" {
			// Ctrl-C while Platinum admits the process, and its answer then misses the bounded start deadline.
			cancel()
			time.Sleep(400 * time.Millisecond)
		}
		return fakeCommandResult{}
	}
	result, err := b.Run(ctx, core.RunRequest{Repo: repo, ID: "kept-crab", NoSync: true, Command: []string{"sleep", "30"}})
	if !errors.Is(err, context.Canceled) || result.ErrorKind != core.RunErrorCanceled {
		t.Fatalf("err=%v kind=%s, want the cancellation", err, result.ErrorKind)
	}
	for _, want := range []string{"the start outcome is unknown", "`crabbox stop --provider platinum --platinum-base-url '" + fake.server.URL + "' --id 'kept-crab'`", "/processes/<handle>"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("cancelled retained run lost the recovery %q: %v", want, err)
		}
	}
}

func TestRetainedSyncWithALostExtractionHandleExplainsRecovery(t *testing.T) {
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	repo := core.Repo{Name: "my-app", Root: tempGitRepo(t)}
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: repo, Keep: true, RequestedSlug: "kept-crab"}); err != nil {
		t.Fatal(err)
	}
	sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
	b.cleanupTimeoutOverride = 100 * time.Millisecond
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if strings.HasPrefix(source, "tar -xzf ") {
			time.Sleep(400 * time.Millisecond)
		}
		return fakeCommandResult{}
	}
	result, err := b.Run(context.Background(), core.RunRequest{Repo: repo, ID: "kept-crab", Command: []string{"true"}})
	for _, want := range []string{"the start outcome is unknown", "lease " + leasePrefix + sandboxID, "`crabbox stop --provider platinum --platinum-base-url '" + fake.server.URL + "' --id 'kept-crab'`", "/v1/sandboxes/" + sandboxID + "/processes"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("retained sync err=%v\nwant %q", err, want)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) || result.ErrorKind != core.RunErrorTimeout || result.Session == nil || !result.Session.Kept {
		t.Fatalf("classification changed: kind=%s session=%#v err=%v", result.ErrorKind, result.Session, err)
	}
	for _, source := range processSources(fake.processRequests()) {
		if strings.HasPrefix(source, "exec ") {
			t.Fatalf("the workload started after the sync failed: %q", source)
		}
	}

	_, err = b.Run(context.Background(), core.RunRequest{Repo: repo, Command: []string{"true"}})
	if err == nil || strings.Contains(err.Error(), "start outcome is unknown") {
		t.Fatalf("a one-shot sandbox is deleted, so it needs no recovery hint: %v", err)
	}
}

func TestCancelledRetainedRunWhoseStopFailsExplainsRecovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		code           string
		stillRunning   bool
		warningPrinted bool
	}{
		{"stop refused with 503", http.StatusServiceUnavailable, "unavailable", true, true},
		{"process already gone", http.StatusNotFound, platinumProcessMissing, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakePlatinum(t)
			b := newTestBackend(t, fake)
			var stderr strings.Builder
			b.rt.Stderr = &stderr
			repo := core.Repo{Name: "app", Root: t.TempDir()}
			if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: repo, Keep: true, RequestedSlug: "kept-crab"}); err != nil {
				t.Fatal(err)
			}
			sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake.mu.Lock()
			fake.killStatus, fake.killCode = tc.status, tc.code
			fake.mu.Unlock()
			fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
				if source == "exec 'sleep' '600'" {
					fake.mu.Lock()
					fake.hangStreams = true
					fake.streamStarted = make(chan string, 1)
					started := fake.streamStarted
					fake.mu.Unlock()
					go func() {
						<-started
						cancel()
					}()
				}
				return fakeCommandResult{}
			}
			result, err := b.Run(ctx, core.RunRequest{Repo: repo, ID: "kept-crab", NoSync: true, Command: []string{"sleep", "600"}})
			if !errors.Is(err, context.Canceled) || result.ErrorKind != core.RunErrorCanceled || result.Session == nil || !result.Session.Kept {
				t.Fatalf("err=%v kind=%s session=%#v, want the cancellation on a kept session", err, result.ErrorKind, result.Session)
			}
			fake.mu.Lock()
			handle := fmt.Sprintf("p_%016d", len(fake.processes))
			fake.mu.Unlock()
			recovery := []string{
				"process " + handle + " may still be running in lease " + leasePrefix + sandboxID, "Platinum did not confirm stopping it",
				"`crabbox stop --provider platinum --platinum-base-url '" + fake.server.URL + "' --id 'kept-crab'`", "DELETE " + fake.server.URL + "/v1/sandboxes/" + sandboxID + "/processes/" + handle,
			}
			for _, want := range recovery {
				if strings.Contains(err.Error(), want) != tc.stillRunning {
					t.Fatalf("cancelled run: %v\nrecovery text %q present=%t, want %t", err, want, !tc.stillRunning, tc.stillRunning)
				}
			}
			if strings.Contains(stderr.String(), "could not stop process "+handle) != tc.warningPrinted {
				t.Fatalf("stderr=%q, want the stop warning only when the stop failed", stderr.String())
			}
		})
	}
}

// TestStreamFailureKeepsItsTrailerWhenTheStopAlsoFails: the workload's output stream fails with 503 unavailable and
// the process stop then gets 429 rate_limited. The run error must carry only the stream's provider trailer (the live
// smoke reads the last one on the line and must classify a 503 stream failure as diagnostic_only, not a 429 quota
// block), keep the lease recovery, and leave the stop's answer to the warning line, without a trailer. The
// transcript is checked against testdata/stream-503-stop-429.stderr, which scripts/live-platinum-smoke.test.js
// replays through the smoke.
func TestStreamFailureKeepsItsTrailerWhenTheStopAlsoFails(t *testing.T) {
	previous := platinumStreamRetryDelay
	platinumStreamRetryDelay = 0
	defer func() { platinumStreamRetryDelay = previous }()
	fake := newFakePlatinum(t)
	b := newTestBackend(t, fake)
	var stderr strings.Builder
	b.rt.Stderr = &stderr
	repo := core.Repo{Name: "app", Root: t.TempDir()}
	if err := b.Warmup(context.Background(), core.WarmupRequest{Repo: repo, Keep: true, RequestedSlug: "kept-crab"}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.streamStatus, fake.streamCode, fake.streamMatch = http.StatusServiceUnavailable, "unavailable", "'sleep' '600'"
	fake.killStatus, fake.killCode = http.StatusTooManyRequests, "rate_limited"
	fake.mu.Unlock()
	result, err := b.Run(context.Background(), core.RunRequest{Repo: repo, ID: "kept-crab", NoSync: true, Command: []string{"sleep", "600"}})
	if err == nil {
		t.Fatal("the run succeeded although its output stream failed")
	}
	// The CLI prints this error as the run's last stderr line, which the smoke reads first.
	line := err.Error()
	if !strings.HasPrefix(line, "platinum run failed: ") {
		t.Fatalf("run error=%q, want the platinum run failed line", line)
	}
	// The live smoke's provider_trailer_re.
	trailer := regexp.MustCompile(`\(platinum status=[0-9]{3} code=[a-z0-9_]*\)`)
	if got := trailer.FindAllString(line, -1); len(got) != 1 || got[0] != "(platinum status=503 code=unavailable)" {
		t.Fatalf("run error trailers=%q, want only the stream's 503 unavailable:\n%s", got, line)
	}
	sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
	fake.mu.Lock()
	handle := fmt.Sprintf("p_%016d", len(fake.processes))
	fake.mu.Unlock()
	for _, want := range []string{"process " + handle + " may still be running in lease " + leasePrefix + sandboxID, "`crabbox stop --provider platinum --platinum-base-url '" + fake.server.URL + "' --id 'kept-crab'`", "/v1/sandboxes/" + sandboxID + "/processes/" + handle} {
		if !strings.Contains(line, want) {
			t.Fatalf("run error lacks %q:\n%s", want, line)
		}
	}
	transcript := ""
	for _, l := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(l, "platinum workload started handle=") || strings.HasPrefix(l, "warning: platinum could not stop process") {
			transcript += l + "\n"
		}
	}
	if !strings.Contains(transcript, "warning: platinum could not stop process "+handle+" in sandbox "+sandboxID+": stop failed: HTTP 429, code rate_limited: ") || trailer.MatchString(transcript) {
		t.Fatalf("stop warning must give the 429 without a provider trailer:\n%s", transcript)
	}
	transcript = strings.ReplaceAll(transcript+line+"\n", fake.server.URL, "https://platinum.example.test")
	golden := filepath.Join("testdata", "stream-503-stop-429.stderr")
	if os.Getenv("PLATINUM_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(golden, []byte(transcript), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil || string(want) != transcript {
		t.Fatalf("transcript differs from %s (err %v; PLATINUM_UPDATE_GOLDEN=1 rewrites it):\n%s", golden, err, transcript)
	}
	if result.ErrorKind != core.RunErrorProvider {
		t.Fatalf("errorKind=%s, want %s", result.ErrorKind, core.RunErrorProvider)
	}
}

// TestRetainedSandboxStaysReachableWithInvalidRepoSandboxSettings: a kept sandbox created while flags overrode an
// invalid repo-config workdir and region can still be listed, inspected, stopped and cleaned up with the repo config
// unchanged. Those commands need only the endpoint, the API key and the claim; run still refuses the invalid
// workdir when no flag overrides it.
func TestRetainedSandboxStaysReachableWithInvalidRepoSandboxSettings(t *testing.T) {
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	repo := tempGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".crabbox.yaml"), []byte("platinum:\n  workdir: app\n  region: EU West\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", fake.server.URL)
	var cwd []string
	fake.onCommand = func(source string, req processRequest) fakeCommandResult {
		if source == "exec 'true'" {
			cwd = append(cwd, req.Cwd)
		}
		return fakeCommandResult{}
	}
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	run := func(args ...string) error {
		t.Helper()
		out.Reset()
		return app.Run(context.Background(), args)
	}
	if err := run("run", "--provider", "platinum", "--keep", "--slug", "kept-wd", "--platinum-workdir", "/workspace/app", "--platinum-region", "eu-west", "--no-sync", "--", "true"); err != nil {
		t.Fatalf("run with flag overrides: %v\n%s", err, out.String())
	}
	if len(cwd) != 1 || cwd[0] != "/workspace/app" {
		t.Fatalf("workload cwd=%q, want the --platinum-workdir override", cwd)
	}
	if err := run("run", "--provider", "platinum", "--id", "kept-wd", "--no-sync", "--", "true"); err == nil || !strings.Contains(err.Error(), "platinum workdir") {
		t.Fatalf("run without the override: err=%v, want the workdir diagnostic\n%s", err, out.String())
	}
	for _, args := range [][]string{
		{"list", "--provider", "platinum"},
		{"status", "--provider", "platinum", "--id", "kept-wd"},
		{"cleanup", "--provider", "platinum"},
		{"stop", "--provider", "platinum", "kept-wd"},
	} {
		if err := run(args...); err != nil {
			t.Fatalf("%v with workdir: app and region: EU West in the repo config: %v\n%s", args, err, out.String())
		}
	}
	sandboxID := "sbx_TEST" + strings.Repeat("0", 21) + "1"
	fake.mu.Lock()
	deleted := append([]string(nil), fake.deleted...)
	fake.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != sandboxID {
		t.Fatalf("stop did not delete the kept sandbox: deleted=%v", deleted)
	}
	if claims, _ := listPlatinumLeaseClaims(); len(claims) != 0 {
		t.Fatalf("claim retained after stop: %#v", claims)
	}
}

// TestEveryPrintedStopCommandCarriesAFlagOnlyEndpoint: with the endpoint given only by --platinum-base-url, every
// command the adapter prints (the lease output's cleanupCommand, the unknown-start recovery and the failed-stop
// recovery) names that endpoint and no credential, and the printed recovery, run verbatim, deletes the sandbox.
func TestEveryPrintedStopCommandCarriesAFlagOnlyEndpoint(t *testing.T) {
	previous := platinumStreamRetryDelay
	platinumStreamRetryDelay = 0
	defer func() { platinumStreamRetryDelay = previous }()
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", "")
	t.Setenv("PLATINUM_BASE_URL", "")
	t.Chdir(tempGitRepo(t))
	endpoint := fake.server.URL
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if strings.Contains(source, "START_LOST") {
			return fakeCommandResult{startStatus: http.StatusServiceUnavailable}
		}
		return fakeCommandResult{}
	}
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	run := func(args ...string) error {
		t.Helper()
		out.Reset()
		return app.Run(context.Background(), args)
	}
	printed := func(err error) string {
		t.Helper()
		if err == nil {
			t.Fatal("the run succeeded, want a recovery")
		}
		_, rest, found := strings.Cut(err.Error(), "`crabbox stop")
		command, _, closed := strings.Cut(rest, "`")
		if !found || !closed {
			t.Fatalf("no crabbox stop command in: %v", err)
		}
		return "crabbox stop" + command
	}
	leaseFile := filepath.Join(t.TempDir(), "lease.json")
	if err := run("run", "--provider", "platinum", "--platinum-base-url", endpoint, "--keep", "--slug", "flag-ep", "--no-sync", "--lease-output", leaseFile, "--", "true"); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	data, err := os.ReadFile(leaseFile)
	if err != nil {
		t.Fatal(err)
	}
	var lease struct {
		LeaseID        string `json:"leaseId"`
		CleanupCommand string `json:"cleanupCommand"`
	}
	if err := json.Unmarshal(data, &lease); err != nil {
		t.Fatalf("lease output %s: %v", data, err)
	}
	commands := map[string]string{"lease output cleanupCommand": lease.CleanupCommand}
	commands["unknown-start recovery"] = printed(run("run", "--provider", "platinum", "--platinum-base-url", endpoint, "--id", "flag-ep", "--no-sync", "--", "echo", "START_LOST"))
	fake.mu.Lock()
	fake.streamStatus, fake.streamCode, fake.streamMatch = http.StatusServiceUnavailable, "unavailable", "STREAM_FAILS"
	fake.killStatus, fake.killCode = http.StatusTooManyRequests, "rate_limited"
	fake.mu.Unlock()
	commands["failed-stop recovery"] = printed(run("run", "--provider", "platinum", "--platinum-base-url", endpoint, "--id", "flag-ep", "--no-sync", "--", "echo", "STREAM_FAILS"))
	want := map[string]string{
		"lease output cleanupCommand": "crabbox stop --provider platinum --platinum-base-url '" + endpoint + "' --id '" + lease.LeaseID + "'",
		"unknown-start recovery":      "crabbox stop --provider platinum --platinum-base-url '" + endpoint + "' --id 'flag-ep'",
		"failed-stop recovery":        "crabbox stop --provider platinum --platinum-base-url '" + endpoint + "' --id 'flag-ep'",
	}
	for name, command := range commands {
		if command != want[name] || strings.Contains(command, testAPIKey) {
			t.Fatalf("%s=%q, want %q", name, command, want[name])
		}
	}
	// Run the printed recovery verbatim (shell words: plain or single-quoted).
	var words []string
	for _, word := range regexp.MustCompile(`'[^']*'|\S+`).FindAllString(commands["failed-stop recovery"], -1) {
		words = append(words, strings.Trim(word, "'"))
	}
	if err := run(words[1:]...); err != nil {
		t.Fatalf("printed command %q: %v\n%s", commands["failed-stop recovery"], err, out.String())
	}
	fake.mu.Lock()
	deleted := append([]string(nil), fake.deleted...)
	fake.mu.Unlock()
	if len(deleted) != 1 || leasePrefix+deleted[0] != lease.LeaseID {
		t.Fatalf("the printed command did not delete the sandbox: deleted=%v lease=%s", deleted, lease.LeaseID)
	}
}

func TestStopCommandAlwaysNamesTheResolvedEndpoint(t *testing.T) {
	for _, tc := range []struct{ baseURL, want string }{
		{"", "crabbox stop --provider platinum --platinum-base-url 'https://api.platinum.dev' --id 'quiet-river'"},
		{defaultBaseURL, "crabbox stop --provider platinum --platinum-base-url 'https://api.platinum.dev' --id 'quiet-river'"},
		{defaultBaseURL + "/", "crabbox stop --provider platinum --platinum-base-url 'https://api.platinum.dev' --id 'quiet-river'"},
		{"https://platinum.example.test/", "crabbox stop --provider platinum --platinum-base-url 'https://platinum.example.test' --id 'quiet-river'"},
		{"http://127.0.0.1:8080", "crabbox stop --provider platinum --platinum-base-url 'http://127.0.0.1:8080' --id 'quiet-river'"},
	} {
		if got := platinumStopCommand(tc.baseURL, "quiet-river"); got != tc.want {
			t.Errorf("platinumStopCommand(%q)=%q, want %q", tc.baseURL, got, tc.want)
		}
	}
}

// TestPrintedStopCommandPinsTheDefaultEndpointAgainstTheEnvironment: CRABBOX_PLATINUM_BASE_URL names another
// endpoint while the run selects the default one with the flag. The printed commands must still name the default
// endpoint, and the lease output's command, run verbatim with that environment still set, stops the sandbox. The
// default host is routed to a TLS fake API for this test; every other host is refused.
func TestPrintedStopCommandPinsTheDefaultEndpointAgainstTheEnvironment(t *testing.T) {
	previousDelay := platinumStreamRetryDelay
	platinumStreamRetryDelay = 0
	defer func() { platinumStreamRetryDelay = previousDelay }()
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	api := httptest.NewTLSServer(http.HandlerFunc(fake.serve))
	defer api.Close()
	previousTransport := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test-only TLS fake for the default host
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "api.platinum.dev:443" {
				return nil, fmt.Errorf("test transport refuses %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, api.Listener.Addr().String())
		},
	}
	defer func() { http.DefaultTransport = previousTransport }()
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", "https://platinum.example.test")
	t.Chdir(tempGitRepo(t))
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if strings.Contains(source, "START_LOST") {
			return fakeCommandResult{startStatus: http.StatusServiceUnavailable}
		}
		return fakeCommandResult{}
	}
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	run := func(args ...string) error {
		t.Helper()
		out.Reset()
		return app.Run(context.Background(), args)
	}
	leaseFile := filepath.Join(t.TempDir(), "lease.json")
	if err := run("run", "--provider", "platinum", "--platinum-base-url", defaultBaseURL, "--keep", "--slug", "pinned", "--no-sync", "--lease-output", leaseFile, "--", "true"); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	data, err := os.ReadFile(leaseFile)
	if err != nil {
		t.Fatal(err)
	}
	var lease struct {
		LeaseID        string `json:"leaseId"`
		CleanupCommand string `json:"cleanupCommand"`
	}
	if err := json.Unmarshal(data, &lease); err != nil {
		t.Fatalf("lease output %s: %v", data, err)
	}
	if want := "crabbox stop --provider platinum --platinum-base-url 'https://api.platinum.dev' --id '" + lease.LeaseID + "'"; lease.CleanupCommand != want {
		t.Fatalf("cleanupCommand=%q, want %q", lease.CleanupCommand, want)
	}
	err = run("run", "--provider", "platinum", "--platinum-base-url", defaultBaseURL, "--id", "pinned", "--no-sync", "--", "echo", "START_LOST")
	if want := "`crabbox stop --provider platinum --platinum-base-url 'https://api.platinum.dev' --id 'pinned'`"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("unknown-start recovery: %v\nwant %s", err, want)
	}
	var words []string
	for _, word := range regexp.MustCompile(`'[^']*'|\S+`).FindAllString(lease.CleanupCommand, -1) {
		words = append(words, strings.Trim(word, "'"))
	}
	if err := run(words[1:]...); err != nil {
		t.Fatalf("printed command %q with CRABBOX_PLATINUM_BASE_URL set elsewhere: %v\n%s", lease.CleanupCommand, err, out.String())
	}
	fake.mu.Lock()
	deleted := append([]string(nil), fake.deleted...)
	fake.mu.Unlock()
	if len(deleted) != 1 || leasePrefix+deleted[0] != lease.LeaseID {
		t.Fatalf("the printed command did not delete the sandbox: deleted=%v lease=%s", deleted, lease.LeaseID)
	}
}

// TestAccessCommandsIgnoreEveryInvalidProvisioningSetting sets each provisioning setting (core.PlatinumConfig's
// platinumSettingScopes, plus the core lifetime) to an invalid value in the environment, the user config and the
// repo config, after a retained sandbox was created. Run still refuses each one; list, status, doctor, cleanup and
// stop, which need only the endpoint, the API key and the claim, all succeed against the fake API.
func TestAccessCommandsIgnoreEveryInvalidProvisioningSetting(t *testing.T) {
	// mentions: a lowercase word that run's refusal must contain, so it refuses for this setting.
	type setting struct{ name, env, envValue, file, mentions string }
	settings := []setting{
		{"template", "", "", "platinum: {template: [a]}", "template"},
		{"region", "CRABBOX_PLATINUM_REGION", "EU West", "platinum: {region: EU West}", "region"},
		{"cpu", "CRABBOX_PLATINUM_CPU", "oops", "platinum: {cpu: oops}", "cpu"},
		{"ramMb", "CRABBOX_PLATINUM_RAM_MB", "-1", "platinum: {ramMb: -1}", "ram"},
		{"diskGb", "CRABBOX_PLATINUM_DISK_GB", "1.5", "platinum: {diskGb: [1]}", "disk"},
		{"workdir", "CRABBOX_PLATINUM_WORKDIR", "app", "platinum: {workdir: /}", "workdir"},
		{"ttl", "CRABBOX_TTL", "30s", "ttl: 30s", "lifetime"},
		{"repeated cpu", "", "", "platinum: {cpu: 2, cpu: 4}", "cpu"},
		{"repeated unknown key", "", "", "platinum: {x-note: a, x-note: b}", "repeated"},
		{"repeated cpu in a merge", "", "", "platinum: {<<: {cpu: 2, cpu: 4}}", "merge"},
		{"repeated cpu in a nested merge", "", "", "platinum: {<<: {<<: {cpu: 2, cpu: 4}}}", "merge"},
		{"bad cpu in a merge", "", "", "platinum: {<<: {cpu: oops}}", "cpu"},
		{"bad template in a merge sequence", "", "", "platinum: {<<: [{diskGb: 1}, {template: [a]}]}", "template"},
		{"merge that is not a mapping", "", "", "platinum: {<<: 5}", "merge"},
	}
	for _, s := range settings {
		for _, source := range []string{"env", "user", "repo"} {
			if source == "env" && s.env == "" {
				continue // no environment value makes this setting invalid (any string is a template; YAML-only shapes)
			}
			t.Run(s.name+"/"+source, func(t *testing.T) {
				fake := newFakePlatinum(t)
				newTestBackend(t, fake)
				repo := tempGitRepo(t)
				t.Chdir(repo)
				t.Setenv("CRABBOX_PLATINUM_BASE_URL", fake.server.URL)
				t.Setenv("CRABBOX_CONFIG", "")
				dir, err := os.UserConfigDir()
				if err != nil {
					t.Fatal(err)
				}
				userConfig := filepath.Join(dir, "crabbox", "config.yaml")
				if err := os.MkdirAll(filepath.Dir(userConfig), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(userConfig) })
				var out strings.Builder
				app := core.App{Stdout: &out, Stderr: &out}
				run := func(args ...string) error {
					t.Helper()
					out.Reset()
					return app.Run(context.Background(), args)
				}
				if err := run("run", "--provider", "platinum", "--keep", "--slug", "kept-sz", "--no-sync", "--", "true"); err != nil {
					t.Fatalf("creating the retained sandbox: %v\n%s", err, out.String())
				}
				switch source {
				case "env":
					t.Setenv(s.env, s.envValue)
				case "user":
					if err := os.WriteFile(userConfig, []byte(s.file+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "repo":
					if err := os.WriteFile(filepath.Join(repo, ".crabbox.yaml"), []byte(s.file+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				fake.mu.Lock()
				created := len(fake.created)
				fake.mu.Unlock()
				if err := run("run", "--provider", "platinum", "--no-sync", "--", "true"); err == nil || core.ExitCodeForError(err, 0) != 2 || !strings.Contains(strings.ToLower(err.Error()), s.mentions) {
					t.Fatalf("run accepted the invalid %s from %s: err=%v\n%s", s.name, source, err, out.String())
				}
				fake.mu.Lock()
				createdAfter := len(fake.created)
				fake.mu.Unlock()
				if createdAfter != created {
					t.Fatalf("run with an invalid %s from %s reached the create API", s.name, source)
				}
				for _, args := range [][]string{
					{"list", "--provider", "platinum"},
					{"status", "--provider", "platinum", "--id", "kept-sz"},
					{"doctor", "--provider", "platinum"},
					{"cleanup", "--provider", "platinum"},
					{"stop", "--provider", "platinum", "--id", "kept-sz"},
				} {
					if err := run(args...); err != nil {
						t.Fatalf("%v with an invalid %s from %s: %v\n%s", args, s.name, source, err, out.String())
					}
				}
				fake.mu.Lock()
				deleted := len(fake.deleted)
				fake.mu.Unlock()
				if deleted != 1 {
					t.Fatalf("stop deleted %d sandboxes, want 1", deleted)
				}
			})
		}
	}
}

// TestAMergedEndpointIsAnAccessError: the endpoint counts only as a direct key of the platinum section, so a merge
// that supplies it fails every Platinum command, access commands included, before any API request.
func TestAMergedEndpointIsAnAccessError(t *testing.T) {
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	repo := tempGitRepo(t)
	t.Chdir(repo)
	t.Setenv("CRABBOX_CONFIG", "")
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	userConfig := filepath.Join(dir, "crabbox", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(userConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(userConfig) })
	if err := os.WriteFile(userConfig, []byte("platinum: {<<: {baseUrl: "+fake.server.URL+"}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	for _, args := range [][]string{
		{"list", "--provider", "platinum"},
		{"stop", "--provider", "platinum", "--id", "any"},
		{"run", "--provider", "platinum", "--no-sync", "--", "true"},
	} {
		out.Reset()
		err := app.Run(context.Background(), args)
		if err == nil || core.ExitCodeForError(err, 0) != 2 || !strings.Contains(err.Error(), "platinum.baseUrl must be written directly in the platinum section") {
			t.Fatalf("%v with a merged endpoint: err=%v, want the access diagnostic", args, err)
		}
	}
	fake.mu.Lock()
	requests := len(fake.created) + len(fake.deleted)
	fake.mu.Unlock()
	if requests != 0 {
		t.Fatalf("a merged endpoint reached the API %d times", requests)
	}
}

// TestARepoConfigEndpointIsDiscarded: the repo config may not set the endpoint, so whatever endpoint it supplies,
// literal or through a merge, valid or not, is discarded without an error, and the explicit trusted endpoint
// reaches the retained sandbox. The same merge in the user config is TestAMergedEndpointIsAnAccessError.
func TestARepoConfigEndpointIsDiscarded(t *testing.T) {
	for _, tc := range []struct{ name, section string }{
		{"merge", "{<<: {baseUrl: https://other.example.test}}"},
		{"nested merge", "{<<: {<<: {baseUrl: https://other.example.test}}}"},
		{"literal", "{baseUrl: https://other.example.test}"},
		{"repeated", "{baseUrl: https://a.example.test, baseUrl: https://b.example.test}"},
		{"wrong type", "{baseUrl: [https://other.example.test]}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakePlatinum(t)
			newTestBackend(t, fake)
			repo := tempGitRepo(t)
			t.Chdir(repo)
			t.Setenv("CRABBOX_CONFIG", "")
			t.Setenv("CRABBOX_PLATINUM_BASE_URL", "")
			var out strings.Builder
			app := core.App{Stdout: &out, Stderr: &out}
			run := func(args ...string) error {
				t.Helper()
				out.Reset()
				return app.Run(context.Background(), args)
			}
			if err := run("run", "--provider", "platinum", "--platinum-base-url", fake.server.URL, "--keep", "--slug", "repo-ep", "--no-sync", "--", "true"); err != nil {
				t.Fatalf("creating the retained sandbox: %v\n%s", err, out.String())
			}
			if err := os.WriteFile(filepath.Join(repo, ".crabbox.yaml"), []byte("platinum: "+tc.section+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"list", "--provider", "platinum", "--platinum-base-url", fake.server.URL},
				{"stop", "--provider", "platinum", "--platinum-base-url", fake.server.URL, "--id", "repo-ep"},
			} {
				if err := run(args...); err != nil {
					t.Fatalf("%v with a repo-config endpoint (%s): %v\n%s", args, tc.name, err, out.String())
				}
			}
			fake.mu.Lock()
			deleted := len(fake.deleted)
			fake.mu.Unlock()
			if deleted != 1 {
				t.Fatalf("stop deleted %d sandboxes through the explicit endpoint, want 1", deleted)
			}
		})
	}
}

// TestKeepOnFailureHintsCarryAFlagOnlyEndpoint: with the endpoint given only by --platinum-base-url, a failed run
// kept by --keep-on-failure prints rerun and stop commands from the adapter's formatter. The printed rerun and stop,
// run verbatim, reach the sandbox. Every crabbox command that any command prints for the retained lease (run,
// warmup, status, list, doctor, inspect, ssh, cleanup) must name the endpoint.
func TestKeepOnFailureHintsCarryAFlagOnlyEndpoint(t *testing.T) {
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", "")
	t.Setenv("PLATINUM_BASE_URL", "")
	t.Chdir(tempGitRepo(t))
	endpoint := fake.server.URL
	fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
		if strings.Contains(source, "exit 23") {
			return fakeCommandResult{exitCode: 23}
		}
		return fakeCommandResult{}
	}
	var out, all strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	run := func(args ...string) error {
		t.Helper()
		out.Reset()
		err := app.Run(context.Background(), args)
		all.WriteString(out.String())
		if err != nil {
			all.WriteString(err.Error() + "\n")
		}
		return err
	}
	err := run("run", "--provider", "platinum", "--platinum-base-url", endpoint, "--keep-on-failure", "--slug", "kof", "--no-sync", "--", "sh", "-c", "exit 23")
	if core.ExitCodeForError(err, 0) != 23 {
		t.Fatalf("run: err=%v, want exit 23\n%s", err, out.String())
	}
	hints := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if name, command, ok := strings.Cut(line, ": "); ok && (name == "rerun" || name == "stop") {
			hints[name] = command
		}
	}
	want := map[string]string{
		"rerun": "crabbox run --provider platinum --platinum-base-url '" + endpoint + "' --id 'kof' -- <command>",
		"stop":  "crabbox stop --provider platinum --platinum-base-url '" + endpoint + "' --id 'kof'",
	}
	for name := range want {
		if hints[name] != want[name] {
			t.Fatalf("keep-on-failure %s hint=%q, want %q\n%s", name, hints[name], want[name], out.String())
		}
	}
	words := func(command string) []string {
		var words []string
		for _, word := range regexp.MustCompile(`'[^']*'|\S+`).FindAllString(command, -1) {
			words = append(words, strings.Trim(word, "'"))
		}
		return words[1:]
	}
	if err := run(words(strings.Replace(hints["rerun"], "<command>", "true", 1))...); err != nil {
		t.Fatalf("printed rerun: %v\n%s", err, out.String())
	}
	for _, args := range [][]string{
		{"warmup", "--provider", "platinum", "--platinum-base-url", endpoint, "--keep", "--slug", "kof-warm"},
		{"status", "--provider", "platinum", "--platinum-base-url", endpoint, "--id", "kof"},
		{"list", "--provider", "platinum", "--platinum-base-url", endpoint},
		{"doctor", "--provider", "platinum", "--platinum-base-url", endpoint},
		{"inspect", "--provider", "platinum", "--platinum-base-url", endpoint, "--id", "kof"},
		{"ssh", "--provider", "platinum", "--platinum-base-url", endpoint, "--id", "kof"},
		{"cleanup", "--provider", "platinum", "--platinum-base-url", endpoint, "--dry-run"},
		{"stop", "--provider", "platinum", "--platinum-base-url", endpoint, "--id", "kof-warm"},
	} {
		_ = run(args...)
	}
	printed := regexp.MustCompile(`crabbox [a-z-]+ --provider platinum[^\n`+"`"+`]*`).FindAllString(all.String(), -1)
	t.Logf("commands printed for the lease: %q", printed)
	for _, command := range printed {
		if !strings.Contains(command, "--platinum-base-url '"+endpoint+"'") {
			t.Fatalf("printed a command without the endpoint: %q\n--- all output:\n%s", command, all.String())
		}
	}
	if err := run(words(hints["stop"])...); err != nil {
		t.Fatalf("printed stop %q: %v\n%s", hints["stop"], err, out.String())
	}
	fake.mu.Lock()
	deleted := len(fake.deleted)
	fake.mu.Unlock()
	if deleted != 2 {
		t.Fatalf("deleted %d sandboxes, want the warmed one and the kept one", deleted)
	}
}

// TestPrewarmProbeGetsRunValidationBeforeAllocation keeps #1553's prewarm contract for Platinum: the probe is a run,
// so its projected configuration (which drops creation-only flags such as --platinum-region) gets the run's
// validation before warmup allocates, in a dry run too. A creation flag that hides an invalid repo region fails with
// no create request; a valid region in both places warms and probes; stop still ignores the invalid region.
func TestPrewarmProbeGetsRunValidationBeforeAllocation(t *testing.T) {
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	repo := tempGitRepo(t)
	t.Chdir(repo)
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", fake.server.URL)
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	run := func(args ...string) error {
		t.Helper()
		out.Reset()
		return app.Run(context.Background(), args)
	}
	writeRepo := func(region string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, ".crabbox.yaml"), []byte("platinum: {region: \""+region+"\"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	created := func() int {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.created)
	}
	writeRepo("EU West")
	const want = "prewarm probe configuration is invalid: platinum region must be lowercase letters, digits, and dashes"
	var diagnostics []string
	for _, dryRun := range []bool{true, false} {
		args := []string{"prewarm", "--provider", "platinum", "--platinum-region", "eu-west", "--probe-command", "true"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		err := run(args...)
		if err == nil || core.ExitCodeForError(err, 0) != 2 || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "EU West") {
			t.Fatalf("prewarm (dry run %t) with a creation flag over an invalid repo region: err=%v, want exit 2 %q without the value\n%s", dryRun, err, want, out.String())
		}
		diagnostics = append(diagnostics, err.Error())
	}
	if diagnostics[0] != diagnostics[1] {
		t.Fatalf("dry run and real prewarm differ:\n%s\n%s", diagnostics[0], diagnostics[1])
	}
	if n := created(); n != 0 {
		t.Fatalf("prewarm reached the create API %d times before refusing", n)
	}
	writeRepo("eu-west")
	if err := run("prewarm", "--provider", "platinum", "--platinum-region", "eu-west", "--probe-command", "true"); err != nil {
		t.Fatalf("prewarm with a valid region in both places: %v\n%s", err, out.String())
	}
	if n := created(); n != 1 {
		t.Fatalf("valid prewarm created %d sandboxes, want 1", n)
	}
	lease := regexp.MustCompile(`prewarm complete id=(\S+)`).FindStringSubmatch(out.String())
	if lease == nil {
		t.Fatalf("no prewarm completion line:\n%s", out.String())
	}
	writeRepo("EU West")
	if err := run("stop", "--provider", "platinum", "--id", lease[1]); err != nil {
		t.Fatalf("stop with an invalid repo region: %v\n%s", err, out.String())
	}
	fake.mu.Lock()
	deleted := len(fake.deleted)
	fake.mu.Unlock()
	if deleted != 1 {
		t.Fatalf("stop deleted %d sandboxes, want 1", deleted)
	}
}

// TestUnremovableClaimFailsStopAndOneShotCleanup: when the claims directory is not writable, the sandbox is deleted
// but its claim cannot be removed. Stop and a one-shot run's cleanup must then fail (never "released"), name the
// claim file, and keep the claim; once the directory is writable, a retried stop removes it.
func TestUnremovableClaimFailsStopAndOneShotCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	fake := newFakePlatinum(t)
	newTestBackend(t, fake)
	repo := tempGitRepo(t)
	t.Chdir(repo)
	t.Setenv("CRABBOX_PLATINUM_BASE_URL", fake.server.URL)
	stateDir, err := core.CrabboxStateDir()
	if err != nil {
		t.Fatal(err)
	}
	claims := filepath.Join(stateDir, "claims")
	lock := func(locked bool) {
		t.Helper()
		mode := os.FileMode(0o700)
		if locked {
			mode = 0o500
		}
		if err := os.Chmod(claims, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(claims, 0o700) })
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	run := func(args ...string) error {
		t.Helper()
		out.Reset()
		return app.Run(context.Background(), args)
	}
	present := func(leaseID string) bool {
		t.Helper()
		_, ok, err := core.ReadLeaseClaimWithPresence(leaseID)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	deleted := func() int {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.deleted)
	}

	t.Run("stop", func(t *testing.T) {
		if err := run("run", "--provider", "platinum", "--keep", "--slug", "ro-stop", "--no-sync", "--", "true"); err != nil {
			t.Fatalf("run: %v\n%s", err, out.String())
		}
		leaseID := leasePrefix + "sbx_TEST" + strings.Repeat("0", 21) + "1"
		lock(true)
		err := run("stop", "--provider", "platinum", "--id", "ro-stop")
		lock(false)
		if err == nil || !strings.Contains(err.Error(), "its lease claim "+filepath.Join(claims, leaseID+".json")+" could not be removed") ||
			strings.Contains(out.String(), "released") || deleted() != 1 || !present(leaseID) {
			t.Fatalf("stop with an unwritable claims directory: err=%v deleted=%d claim kept=%t\n%s", err, deleted(), present(leaseID), out.String())
		}
		if err := run("stop", "--provider", "platinum", "--id", "ro-stop"); err != nil || !strings.Contains(out.String(), "released lease="+leaseID) || present(leaseID) {
			t.Fatalf("retried stop: err=%v claim kept=%t\n%s", err, present(leaseID), out.String())
		}
	})

	t.Run("one-shot run", func(t *testing.T) {
		before := deleted()
		fake.onCommand = func(source string, _ processRequest) fakeCommandResult {
			if source == "exec 'true'" {
				lock(true)
			}
			return fakeCommandResult{}
		}
		err := run("run", "--provider", "platinum", "--no-sync", "--", "true")
		lock(false)
		fake.onCommand = nil
		leaseID := leasePrefix + "sbx_TEST" + strings.Repeat("0", 21) + "2"
		if err == nil || !strings.Contains(err.Error(), "platinum cleanup failed") || !strings.Contains(err.Error(), "its lease claim "+filepath.Join(claims, leaseID+".json")+" could not be removed") ||
			deleted() != before+1 || !present(leaseID) {
			t.Fatalf("one-shot run with an unwritable claims directory at cleanup: err=%v deleted=%d claim kept=%t\n%s", err, deleted()-before, present(leaseID), out.String())
		}
		if err := run("stop", "--provider", "platinum", "--id", leaseID); err != nil || present(leaseID) {
			t.Fatalf("stop after the failed cleanup: err=%v claim kept=%t\n%s", err, present(leaseID), out.String())
		}
	})
}

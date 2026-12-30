package tenki

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestTenkiFixedPreRebrandClaimsReuseAndRelease(t *testing.T) {
	for _, fixture := range []string{"default-tenki", "explicit-luxor"} {
		for _, cli := range []string{"", "luxor", "tenki", "/opt/luxor/bin/luxor"} {
			t.Run(fixture+"/cli="+cli, func(t *testing.T) {
				b, f, req := newFixedTenkiTest(t)
				b.cfg.Tenki.CLIPath = cli
				claim, session := installPreRebrandFixture(t, "testdata/fixed-lease-v0.85.1-"+fixture+".json")
				f.sessions[session.ID] = session
				req.Repo.Root = claim.RepoRoot
				claimedAt, err := time.Parse(time.RFC3339, claim.ClaimedAt)
				if err != nil {
					t.Fatal(err)
				}
				oldNow := tenkiNow
				tenkiNow = func() time.Time { return claimedAt.Add(time.Minute) }
				t.Cleanup(func() { tenkiNow = oldNow })

				lease, err := b.Acquire(context.Background(), req)
				if cli == "/opt/luxor/bin/luxor" {
					requireFixedConflict(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				after := requireFixedClaim(t)
				if lease.Server.CloudID != session.ID || f.calls["create"] != 0 ||
					after.FixedCreateIntent.Fingerprint != claim.FixedCreateIntent.Fingerprint ||
					after.Labels[tenkiFixedRouteLabel] != claim.Labels[tenkiFixedRouteLabel] ||
					lease.Server.Labels[tenkiFixedRouteLabel] != claim.Labels[tenkiFixedRouteLabel] {
					t.Fatalf("pre-rebrand claim not reused under its identity: lease=%+v claim=%+v calls=%v", lease.Server, after, f.calls)
				}
				outcome, err := b.ReleaseLeaseWithOutcome(context.Background(), core.ReleaseLeaseRequest{Lease: requireFixedReleaseTarget(t, b)})
				if err != nil || !outcome.Terminal || f.calls["terminate"] != 1 || requireFixedClaim(t).FixedCreateIntent.State != "released" {
					t.Fatalf("release outcome=%+v err=%v calls=%v", outcome, err, f.calls)
				}
			})
		}
	}
}

func TestTenkiProductionEndpointChangeKeepsClaims(t *testing.T) {
	for _, fixture := range []string{"legacy-endpoint", "luxor-endpoint"} {
		for endpoint, conflict := range map[string]bool{
			"https://api.tenki.cloud":  false,
			"https://api.luxor.ai/":    false,
			"":                         true,
			"https://api.example.test": true,
		} {
			t.Run(fixture+"/endpoint="+endpoint, func(t *testing.T) {
				b, f, req := newFixedTenkiTest(t)
				b.cfg.Tenki.Endpoint = endpoint
				claim, session := installPreRebrandFixture(t, "testdata/fixed-lease-v0.85.1-"+fixture+".json")
				f.sessions[session.ID] = session
				req.Repo.Root = claim.RepoRoot
				claimedAt, err := time.Parse(time.RFC3339, claim.ClaimedAt)
				if err != nil {
					t.Fatal(err)
				}
				oldNow := tenkiNow
				tenkiNow = func() time.Time { return claimedAt.Add(time.Minute) }
				t.Cleanup(func() { tenkiNow = oldNow })

				lease, err := b.Acquire(context.Background(), req)
				if conflict {
					requireFixedConflict(t, err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				cfg := b.configForRun()
				if err := core.ClaimLeaseTargetForRepoConfig(claim.LeaseID, claim.Slug, cfg, lease.Server, lease.SSH, claim.RepoRoot, cfg.IdleTimeout, false); err != nil {
					t.Fatal(err)
				}
				after := requireFixedClaim(t)
				if f.calls["create"] != 0 || after.ProviderScope != claim.ProviderScope || after.FixedCreateIntent.Fingerprint != claim.FixedCreateIntent.Fingerprint {
					t.Fatalf("claim identity changed: %+v calls=%v", after, f.calls)
				}
				outcome, err := b.ReleaseLeaseWithOutcome(context.Background(), core.ReleaseLeaseRequest{Lease: requireFixedReleaseTarget(t, b)})
				if err != nil || !outcome.Terminal || f.calls["terminate"] != 1 {
					t.Fatalf("release outcome=%+v err=%v calls=%v", outcome, err, f.calls)
				}
			})
		}
	}
}

func TestTenkiProductionEndpointChangeKeepsOrdinaryClaimBinding(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const leaseID = "cbx_abcdef123456"
	for _, recorded := range []string{tenkiProductionAPI, tenkiLegacyProductionAPI} {
		scope := "endpoint:" + recorded + "|workspace:|project:"
		if err := core.ClaimLeaseForRepoProviderScope(leaseID, "blue", tenkiProvider, scope, t.TempDir(), time.Hour, true); err != nil {
			t.Fatal(err)
		}
		for endpoint, want := range map[string]bool{tenkiProductionAPI: true, tenkiLegacyProductionAPI: true, "": false, "https://api.example.test": false} {
			b := &tenkiBackend{cfg: core.Config{Tenki: core.TenkiConfig{Endpoint: endpoint}}}
			if got := b.claimBinding(leaseID, "blue", "session-1").ProviderScope == scope; got != want {
				t.Errorf("claim recorded under %s accepted with endpoint %q = %t, want %t", recorded, endpoint, got, want)
			}
		}
	}
}

func installPreRebrandFixture(t *testing.T, path string) (core.LeaseClaim, tenkiSession) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Claim   json.RawMessage `json:"claim"`
		Session tenkiSession    `json:"session"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	var claim core.LeaseClaim
	if err := json.Unmarshal(fixture.Claim, &claim); err != nil {
		t.Fatal(err)
	}
	dir, err := core.CrabboxStateDir()
	if err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(dir, "claims", claim.LeaseID+".json")
	if err := os.MkdirAll(filepath.Dir(claimPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claimPath, fixture.Claim, 0600); err != nil {
		t.Fatal(err)
	}
	return claim, fixture.Session
}

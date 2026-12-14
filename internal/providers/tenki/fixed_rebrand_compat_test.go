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

// The fixtures were written by v0.85.1 with its default tenki CLI and with an
// explicit luxor CLI. Both must stay reusable and releasable after the rename.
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

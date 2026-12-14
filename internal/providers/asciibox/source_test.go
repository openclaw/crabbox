package asciibox

import (
	"flag"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestSourceFlags(t *testing.T) {
	cfg := testConfig()
	fs := flag.NewFlagSet("fixture", flag.ContinueOnError)
	values := RegisterAsciiBoxProviderFlags(fs, cfg)
	if err := fs.Parse([]string{"--ascii-box-from=my-app-base", "--ascii-box-environment=ci"}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyAsciiBoxProviderFlags(&cfg, fs, values); err != nil {
		t.Fatal(err)
	}
	if cfg.AsciiBox.From != "my-app-base" || cfg.AsciiBox.Environment != "ci" {
		t.Fatalf("flags: %+v", cfg.AsciiBox)
	}
	for _, args := range [][]string{{"--ascii-box-from=-x"}, {"--ascii-box-environment= core"}, {"--ascii-box-environment=ci", "--ascii-box-no-env"}} {
		next := testConfig()
		fs := flag.NewFlagSet("fixture", flag.ContinueOnError)
		values := RegisterAsciiBoxProviderFlags(fs, next)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if err := ApplyAsciiBoxProviderFlags(&next, fs, values); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestSourceReachesNativeCLI(t *testing.T) {
	home := t.TempDir()
	runner := &fakeCommandRunner{configPath: home + "/config.json"}
	c := &client{apiKey: "synthetic-key", apiURL: "https://ascii.dev", cliPath: "box", org: "team_fixture", home: home, runner: runner}
	if _, err := c.CreateBox(t.Context(), createRequest{From: "my-app-base", Environment: "ci"}); err != nil {
		t.Fatal(err)
	}
	if !containsCommand(runner.commands, "box --no-update --json --org team_fixture --api-url https://ascii.dev new --from my-app-base --environment ci") {
		t.Fatalf("native creation lost source: %v", runner.commands)
	}
}

func TestSourceAcquisitionAndReuse(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		for _, reported := range []string{"ci", "", "base"} {
			name := "ordinary/" + reported
			if fixed {
				name = "fixed/" + reported
			}
			t.Run(name, func(t *testing.T) {
				b, f, req, _ := fixedBoxFixture(t)
				f.box = testBox()
				if !fixed {
					req.RequestedLeaseID = ""
					withFakeAPI(t, &f.fakeAPI)
				}
				b.cfg.AsciiBox.From = "my-app-base"
				b.cfg.AsciiBox.Environment = "ci"
				f.box.Environment = reported
				lease, err := b.Acquire(t.Context(), req)
				if reported == "base" {
					if err == nil || !strings.Contains(err.Error(), "reports environment") || len(f.prepareIDs) != 0 {
						t.Fatalf("mismatched environment reached SSH: %v %v", f.prepareIDs, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if f.createReq.From != "my-app-base" || f.createReq.Environment != "ci" {
					t.Fatalf("request lost source: %+v", f.createReq)
				}
				claim, err := core.ReadLeaseClaim(lease.LeaseID)
				if err != nil || claim.Labels[boxFromRequestLabel] != "my-app-base" || claim.Labels[boxEnvironmentRequestLabel] != "ci" {
					t.Fatalf("request receipt: %+v %v", claim.Labels, err)
				}
				f.prepareIDs = nil
				b.cfg.AsciiBox.From = "my-app-base-android"
				if fixed {
					if _, err := b.Acquire(t.Context(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
						t.Fatalf("fixed replay changed snapshot: %v", err)
					}
				}
				if _, err := b.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID}); err == nil || !strings.Contains(err.Error(), "different snapshot or environment") || len(f.prepareIDs) != 0 {
					t.Fatalf("reuse changed snapshot: %v %v", f.prepareIDs, err)
				}
				owned, err := b.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, ReleaseOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				if err := b.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: owned}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

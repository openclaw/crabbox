package cli

import (
	"context"
	"testing"
	"time"
)

type recordedScopeTestBackend struct {
	Backend
	lease   LeaseTarget
	refresh func() error
}

func (recordedScopeTestBackend) Spec() ProviderSpec { return ProviderSpec{Name: "aws"} }

func (b recordedScopeTestBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	if b.refresh != nil {
		if err := b.refresh(); err != nil {
			return LeaseTarget{}, err
		}
	}
	return b.lease, nil
}

func (recordedScopeTestBackend) RecordedClaimScope(recorded string) string {
	if recorded == "old" {
		return recorded
	}
	return "new"
}

func TestRecordedClaimScopeAdmitsEquivalentClaims(t *testing.T) {
	const leaseID = "cbx_abcdef123456"
	for recorded, want := range map[string]bool{"old": true, "new": true, "other": false} {
		t.Run(recorded, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			server := Server{Provider: "aws", CloudID: "session-1", Labels: map[string]string{"provider": "aws"}}
			claim, err := ClaimLeaseForRepoProviderScopePondWithLabels(leaseID, "blue", "aws", recorded, "", t.TempDir(), time.Hour, server.Labels)
			if err != nil {
				t.Fatal(err)
			}
			if err := UpdateLeaseClaimEndpoint(leaseID, server, SSHTarget{}); err != nil {
				t.Fatal(err)
			}
			backend := recordedScopeTestBackend{lease: LeaseTarget{LeaseID: leaseID, Server: server}}
			if _, ok, err := statusLeaseExactClaim(context.Background(), backend, backend.lease, "aws", "new"); err != nil || ok != want {
				t.Fatalf("touch claim admitted=%t err=%v, want %t", ok, err, want)
			}
			for _, refresh := range []func() error{nil, func() error {
				return ClaimLeaseForRepoProviderScope(leaseID, "blue", "aws", "new", claim.RepoRoot, time.Hour, false)
			}} {
				backend.refresh = refresh
				lease, err := resolveSSHLeaseTarget(context.Background(), backend, ResolveRequest{ID: leaseID, Repo: Repo{Root: claim.RepoRoot}, Options: LeaseOptions{ProviderScope: "new"}})
				if err != nil {
					t.Fatal(err)
				}
				current, err := ReadLeaseClaim(leaseID)
				if err != nil {
					t.Fatal(err)
				}
				snapshot, exists, _ := ServerLeaseClaimSnapshot(lease.Server)
				if attached := exists && snapshot.Revision == current.Revision; refresh == nil && attached != want || refresh != nil && want && !attached {
					t.Fatalf("refreshed=%t: current claim attached=%t, want %t", refresh != nil, attached, want)
				}
			}
		})
	}
}

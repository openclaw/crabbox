package asciibox

import (
	"context"
	"fmt"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

// Core holds the shared claim fence through execution. Resolve and Touch cannot
// be used here because their claim transactions need the exclusive fence.
func (b *backend) ResolveExecLeaseUnderClaim(ctx context.Context, req core.ResolveRequest, claim core.LeaseClaim) (core.LeaseTarget, error) {
	if err := ctx.Err(); err != nil {
		return core.LeaseTarget{}, err
	}
	if req.ID != claim.LeaseID || !core.IsCanonicalLeaseID(req.ID) || req.Repo.Root == "" || claim.RepoRoot == "" ||
		req.Options.TargetOS != "" && req.Options.TargetOS != core.TargetLinux ||
		req.Reclaim || req.ReleaseOnly || req.StatusOnly ||
		!fixedBoxKind.IsFixedClaim(claim) || claim.FixedCreateIntent.State != "acquired" {
		return core.LeaseTarget{}, core.Exit(4, "Boat exec requires a completed fixed-ID lease")
	}
	cfg, err := b.configForRun()
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if err := validateFixedBoxClaim(cfg, claim); err != nil {
		return core.LeaseTarget{}, err
	}
	if err := core.CheckFixedAttemptActive(claim, "idempotency_key", "deletion_operation_id", "deletion_completed"); err != nil {
		return core.LeaseTarget{}, err
	}
	if err := shared.AuthorizeClaimActivity(claim); err != nil {
		return core.LeaseTarget{}, err
	}
	if err := core.CheckLeaseClaimRepositoryOwner(claim.LeaseID, claim, req.Repo.Root, false, req.Repo.LegacyRoot); err != nil {
		return core.LeaseTarget{}, err
	}
	for _, key := range []string{boxDeletionLabel, boxDeletionOperationLabel, boxDeletionOperationBindingLabel} {
		if _, exists := claim.Labels[key]; exists {
			return core.LeaseTarget{}, core.Exit(4, "Boat lease %s has entered cleanup; retry stop", claim.LeaseID)
		}
	}
	client, err := newAPI(cfg, b.rt)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	box, err := client.GetBox(ctx, claim.CloudID)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if err := validateBoxIdentity(box, boxData{ID: claim.CloudID, CreatedAt: claim.CloudImmutableID}); err != nil {
		return core.LeaseTarget{}, err
	}
	box.claimCreatedAt = claim.CloudImmutableID
	lease, err := b.prepareFixedBox(ctx, cfg, client, claim, box)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	core.SetServerLeaseClaimSnapshot(&lease.Server, claim, true)
	return lease, nil
}

func (b *backend) StopForRepository(ctx context.Context, req core.StopRequest, repoRoot string) error {
	if repoRoot == "" || !core.IsCanonicalLeaseID(req.ID) {
		return core.Exit(2, "repository-scoped stop requires a current repository and canonical fixed lease ID")
	}
	claim, exists, err := core.ResolveLeaseClaimForProviderContext(ctx, req.ID, providerName)
	if err != nil {
		return err
	}
	if !exists || !fixedBoxKind.IsFixedClaim(claim) {
		return core.Exit(4, "Boat stop --current-repo requires its existing fixed-ID claim")
	}
	cfg, err := b.configForRun()
	if err != nil {
		return err
	}
	client, err := newAPI(cfg, b.rt)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, boxReleaseTimeout)
	defer cancel()
	if _, err := b.releaseFixed(withBoxCleanupProgress(ctx, b.rt.Stderr), cfg, client, claim, repoRoot, nil); err != nil {
		return err
	}
	fmt.Fprintf(b.rt.Stderr, "released fixed lease=%s\n", claim.LeaseID)
	return nil
}

package boxcraft

import (
	"context"
	"errors"
	"fmt"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const cleanupLockWait = 2 * time.Second

// ReleaseLeaseConnectionCleanupSafe defers guest teardown to ReleaseLease,
// which verifies ownership first.
func (*backend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

type releaseRequest struct {
	claim        core.LeaseClaim
	claimExists  bool
	checkpointID string
	teardown     func(context.Context, core.LeaseTarget)
}

func (b *backend) ReleaseLease(ctx context.Context, req core.ReleaseLeaseRequest) error {
	r, unlock, err := b.lockLease(ctx, req.Lease.LeaseID)
	if err != nil {
		return err
	}
	defer unlock()
	if req.Lease.Server.Provider != providerName || req.Lease.Server.CloudID != r.MachineID {
		return core.Exit(4, "BoxCraft release target does not match the ownership record of lease %s", r.LeaseID)
	}
	if err := core.ValidateLeaseTargetProviderIdentity(req.Lease, req.ExpectedProviderIdentity); err != nil {
		return err
	}
	claim, exists, resolved := core.ServerLeaseClaimSnapshot(req.Lease.Server)
	if !resolved && r.State == stateReady {
		return core.Exit(4, "BoxCraft lease %s must be resolved again before release", r.LeaseID)
	}
	unlockLibrary, err := lockLibrary(ctx)
	if err != nil {
		return err
	}
	defer unlockLibrary()
	return b.releaseLocked(ctx, &r, releaseRequest{claim: claim, claimExists: exists, checkpointID: req.CheckpointID, teardown: req.GuardedRemoteCleanup})
}

func (b *backend) releaseLocked(ctx context.Context, r *record, req releaseRequest) error {
	if r.MachineID == "" {
		if err := b.resolvePendingClone(ctx, r); err != nil {
			return err
		}
	}
	if req.claimExists {
		if !b.claimMatches(req.claim, *r) {
			return core.Exit(4, "BoxCraft lease %s does not match its claim; refusing release", r.LeaseID)
		}
		if err := core.AuthorizeCheckpointRelease(req.claim, req.checkpointID); err != nil {
			return err
		}
	}
	if err := core.CleanupLeaseClaimIfUnchangedAfterContext(ctx, r.LeaseID, req.claim, req.claimExists, func() error {
		return b.destroy(ctx, r, req.teardown)
	}); err != nil {
		return err
	}
	if err := core.RemoveStoredTestboxConnectionArtifactsContext(ctx, r.LeaseID); err != nil {
		return err
	}
	return removeRecord(r.LeaseID)
}

// boxcraft-cli clone can outlive a Crabbox process that was killed, so a missing
// machine is conclusive only after the longest time a clone may take.
func cloneDeadline(r record) time.Time { return r.Created.Add(cloneTimeout) }

func (b *backend) resolvePendingClone(ctx context.Context, r *record) error {
	machines, err := b.machines(ctx)
	if err != nil {
		return err
	}
	if clone, found := machineNamed(machines, r.OwnedName); found {
		if clone.ID == r.Template {
			return core.Exit(5, "BoxCraft template %s has the name reserved for lease %s", r.Template, r.LeaseID)
		}
		r.MachineID = clone.ID
		return saveRecord(*r)
	}
	if deadline := cloneDeadline(*r); core.ClockNow(b.rt.Clock).Before(deadline) {
		return core.Exit(5, "BoxCraft clone for lease %s may still be running; retry after %s", r.LeaseID, deadline.Format(time.RFC3339))
	}
	fmt.Fprintf(b.rt.Stderr, "warning: BoxCraft lease=%s was interrupted while cloning and registered no machine; check boxcraft-cli kept-disks for leftover files\n", r.LeaseID)
	return nil
}

func (b *backend) destroy(ctx context.Context, r *record, teardown func(context.Context, core.LeaseTarget)) error {
	if r.MachineID == "" {
		return nil
	}
	machines, err := b.machines(ctx)
	if err != nil {
		return err
	}
	owned, err := ownedMachine(*r, machines)
	if err != nil {
		return err
	}
	if owned != nil {
		state, err := b.machineState(ctx, r.MachineID)
		if err != nil {
			return err
		}
		if teardown != nil && r.State == stateReady && state == "running" {
			lease, err := b.connectedTarget(*r, stateReady)
			if err != nil {
				return err
			}
			teardown(ctx, lease)
		}
		r.State = stateDeleting
		r.Labels["state"] = stateDeleting
		if err := saveRecord(*r); err != nil {
			return err
		}
		if err := b.powerOff(ctx, r.MachineID); err != nil {
			return err
		}
		if err := b.box(ctx, nil, boxCommand{args: []string{"remove", r.MachineID, "--delete-files", "--confirm"}, ownGroup: true}); err != nil {
			return err
		}
	}
	if err := b.deleteKeptFolder(ctx, *r); err != nil {
		return err
	}
	machines, err = b.machines(ctx)
	if err != nil {
		return err
	}
	if _, present := findMachine(machines, r.MachineID); present {
		return core.Exit(5, "BoxCraft machine %s is still in the library after removal", r.MachineID)
	}
	return nil
}

// boxcraft-cli remove exits 0 when it dropped the definition but could not
// delete the machine's files.
func (b *backend) deleteKeptFolder(ctx context.Context, r record) error {
	folder, found, err := b.keptFolder(ctx, r.MachineID)
	if err != nil || !found {
		return err
	}
	if folder.Name != nil && *folder.Name != r.OwnedName {
		return core.Exit(5, "BoxCraft kept folder %s belongs to %q, not lease %s", r.MachineID, *folder.Name, r.LeaseID)
	}
	return b.box(ctx, nil, boxCommand{args: []string{"kept-disks", "--delete", r.MachineID, "--confirm"}, ownGroup: true})
}

func (b *backend) Cleanup(ctx context.Context, req core.CleanupRequest) error {
	records, err := b.records()
	if err != nil {
		return err
	}
	var failures []error
	for _, r := range records {
		if err := b.cleanupLease(ctx, r, req.DryRun); err != nil {
			failures = append(failures, fmt.Errorf("BoxCraft lease=%s: %w", r.LeaseID, err))
		}
	}
	return errors.Join(failures...)
}

func (b *backend) cleanupLease(ctx context.Context, r record, dryRun bool) error {
	lockCtx, cancel := context.WithTimeout(ctx, cleanupLockWait)
	defer cancel()
	unlock, err := shared.LockLeaseOperation(lockCtx, providerName, r.LeaseID)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			b.skipCleanup(r, "operation in progress")
			return nil
		}
		return err
	}
	defer unlock()
	records, err := b.records()
	if err != nil {
		return err
	}
	current, found := recordFor(records, r.LeaseID)
	if !found {
		b.skipCleanup(r, "already released")
		return nil
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(current.LeaseID)
	if err != nil {
		return err
	}
	eligible, reason := b.cleanupEligible(current)
	if !eligible {
		b.skipCleanup(current, reason)
		return nil
	}
	if dryRun {
		fmt.Fprintf(b.rt.Stderr, "would remove BoxCraft lease=%s machine=%s reason=%s\n", current.LeaseID, core.Blank(current.MachineID, "unresolved"), reason)
		return nil
	}
	unlockLibrary, err := lockLibrary(ctx)
	if err != nil {
		return err
	}
	defer unlockLibrary()
	if err := b.releaseLocked(ctx, &current, releaseRequest{claim: claim, claimExists: exists}); err != nil {
		return err
	}
	fmt.Fprintf(b.rt.Stderr, "removed BoxCraft lease=%s machine=%s reason=%s\n", current.LeaseID, core.Blank(current.MachineID, "none"), reason)
	return nil
}

func (b *backend) skipCleanup(r record, reason string) {
	fmt.Fprintf(b.rt.Stderr, "skip BoxCraft lease=%s reason=%s\n", r.LeaseID, reason)
}

func recordFor(records []record, leaseID string) (record, bool) {
	for _, r := range records {
		if r.LeaseID == leaseID {
			return r, true
		}
	}
	return record{}, false
}

func (b *backend) cleanupEligible(r record) (bool, string) {
	if r.MachineID == "" && core.ClockNow(b.rt.Clock).Before(cloneDeadline(r)) {
		return false, "clone may still be running"
	}
	if r.State != stateReady && !r.Keep {
		return true, "incomplete acquisition"
	}
	return core.ShouldCleanupServer(b.server(r, r.State), core.ClockNow(b.rt.Clock).UTC())
}

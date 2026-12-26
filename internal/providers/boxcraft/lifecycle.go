package boxcraft

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// verifyRelease changes nothing, so cleanup --dry-run reports the same ownership
// refusals as a removal.
func (b *backend) verifyRelease(ctx context.Context, r record, req releaseRequest) error {
	if r.MachineID == "" {
		if b.cloneMayRun(r) {
			return core.Exit(5, "BoxCraft clone for lease %s may still be running; retry after %s", r.LeaseID, cloneDeadline(r).Format(time.RFC3339))
		}
		if err := b.requireNoCloneRemains(ctx, r); err != nil {
			return err
		}
	} else {
		machines, err := b.machines(ctx)
		if err != nil {
			return err
		}
		owned, err := ownedMachine(r, machines)
		if err != nil {
			return err
		}
		if owned == nil {
			if _, err := b.ownsKeptFolder(ctx, r); err != nil {
				return err
			}
		}
	}
	if !req.claimExists {
		return nil
	}
	if !b.claimMatches(req.claim, r) {
		return core.Exit(4, "BoxCraft lease %s does not match its claim; refusing release", r.LeaseID)
	}
	return core.AuthorizeCheckpointRelease(req.claim, req.checkpointID)
}

func (b *backend) releaseLocked(ctx context.Context, r *record, req releaseRequest) error {
	if err := b.verifyRelease(ctx, *r, req); err != nil {
		return err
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

func (b *backend) cloneMayRun(r record) bool {
	return r.State == stateCloning && core.ClockNow(b.rt.Clock).Before(cloneDeadline(r))
}

// requireNoCloneRemains fails while the library holds anything an unconfirmed
// clone could have left. boxcraft-cli clone builds the disk in one folder,
// publishes it as another and then registers the machine, and none of these
// proves that this lease created it.
func (b *backend) requireNoCloneRemains(ctx context.Context, r record) error {
	machines, err := b.machines(ctx)
	if err != nil {
		return err
	}
	library := core.ShellQuote(b.cfg.BoxCraft.Library)
	if m, found := machineNamed(machines, r.OwnedName); found {
		return core.Exit(5, "BoxCraft never confirmed the clone for lease %s, so Crabbox will not delete machine %s by its name %s; inspect it, remove it with boxcraft-cli --library %s remove %s --delete-files --confirm if it is the leftover clone, then stop the lease again", r.LeaseID, m.ID, r.OwnedName, library, m.ID)
	}
	folders, err := b.keptFolders(ctx)
	if err != nil {
		return err
	}
	for _, folder := range folders {
		if slices.Contains(r.KnownFolders, folder.ID) || folder.Name != nil && *folder.Name != r.OwnedName {
			continue
		}
		return core.Exit(5, "BoxCraft folder %s appeared after lease %s began cloning and may hold its disk; inspect it with boxcraft-cli --library %s kept-disks, delete it with kept-disks --delete %s --confirm if it is the leftover clone, then stop the lease again", folder.ID, r.LeaseID, library, folder.ID)
	}
	copies, err := b.unfinishedCopies()
	if err != nil {
		return err
	}
	for _, folder := range copies {
		if !slices.Contains(r.KnownFolders, folder) {
			return core.Exit(5, "unfinished BoxCraft disk copy %s appeared after lease %s began cloning; if no BoxCraft process is using it and it is the leftover clone, delete that folder, then stop the lease again", folder, r.LeaseID)
		}
	}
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
			if lease, err := b.connectedTarget(*r, stateReady); err != nil {
				fmt.Fprintf(b.rt.Stderr, "warning: skipped guest cleanup for BoxCraft lease=%s: %v\n", r.LeaseID, err)
			} else {
				teardown(ctx, lease)
			}
		}
		if err := recordDeletion(r); err != nil {
			return err
		}
		if err := b.powerOff(ctx, r.MachineID); err != nil {
			return err
		}
		if err := b.box(ctx, nil, boxCommand{args: []string{"remove", r.MachineID, "--delete-files", "--confirm"}, ownGroup: true}); err != nil {
			return err
		}
	}
	if err := b.deleteKeptFolder(ctx, r); err != nil {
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

func recordDeletion(r *record) error {
	r.State = stateDeleting
	r.Labels["state"] = stateDeleting
	return saveRecord(*r)
}

// boxcraft-cli remove saves the machine's name in a folder it keeps, but only on a
// best-effort basis, and an interrupted deletion can lose it. A nameless folder
// therefore counts as owned only once Crabbox itself began the removal:
// https://github.com/storytold/boxcraft/blob/a296a6abb796e333ca1233fda41bb17fed84f96b/crates/engine/src/storage.rs
func (b *backend) ownsKeptFolder(ctx context.Context, r record) (bool, error) {
	folder, found, err := b.keptFolder(ctx, r.MachineID)
	if err != nil || !found {
		return false, err
	}
	name := "no saved name"
	if folder.Name != nil {
		name = fmt.Sprintf("the name %q", *folder.Name)
	}
	if folder.Name != nil && *folder.Name == r.OwnedName || folder.Name == nil && r.State == stateDeleting {
		return true, nil
	}
	return false, core.Exit(5, "BoxCraft kept folder %s has %s, so Crabbox cannot confirm that it belongs to lease %s; inspect it, delete it with boxcraft-cli --library %s kept-disks --delete %s --confirm if you no longer need it, then stop the lease again", r.MachineID, name, r.LeaseID, core.ShellQuote(b.cfg.BoxCraft.Library), r.MachineID)
}

// boxcraft-cli remove exits 0 when it dropped the definition but could not
// delete the machine's files.
func (b *backend) deleteKeptFolder(ctx context.Context, r *record) error {
	owned, err := b.ownsKeptFolder(ctx, *r)
	if err != nil || !owned {
		return err
	}
	if err := recordDeletion(r); err != nil {
		return err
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
	release := releaseRequest{claim: claim, claimExists: exists}
	if dryRun {
		if err := b.verifyRelease(ctx, current, release); err != nil {
			return err
		}
		fmt.Fprintf(b.rt.Stderr, "would remove BoxCraft lease=%s machine=%s reason=%s checked=ownership,eligibility\n", current.LeaseID, core.Blank(current.MachineID, "unresolved"), reason)
		return nil
	}
	unlockLibrary, err := lockLibrary(ctx)
	if err != nil {
		return err
	}
	defer unlockLibrary()
	if err := b.releaseLocked(ctx, &current, release); err != nil {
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
	if b.cloneMayRun(r) {
		return false, "clone may still be running"
	}
	if r.State != stateReady && !r.Keep {
		return true, "incomplete acquisition"
	}
	return core.ShouldCleanupServer(b.server(r, r.State), core.ClockNow(b.rt.Clock).UTC())
}

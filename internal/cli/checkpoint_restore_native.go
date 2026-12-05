package cli

import (
	"context"
	"flag"
	"fmt"
	"time"
)

// Optional native in-place restore is deliberately independent of native fork.
// Keep the checkpoint lock through the effect so deletion cannot race restoration.
func (a App) restoreNativeCheckpoint(ctx context.Context, fs *flag.FlagSet, selected string, targetFlags targetFlagValues, networkFlags networkModeFlagValues, providerFlags providerFlagValues, store checkpointStore, record checkpointRecord, id string, reclaim, dryRun bool) (bool, error) {
	if !isNativeCheckpointKind(record.Kind) {
		return false, nil
	}
	provider, err := ProviderFor(record.nativeProvider())
	if err != nil {
		return true, err
	}
	restorer, ok := provider.(NativeCheckpointRestoreProvider)
	if !ok {
		return false, nil
	}
	if flagWasSet(fs, "workdir") || flagWasSet(fs, "clear") {
		return true, Exit(2, "native in-place restore replaces VM state; --workdir and --clear are unsupported")
	}
	if selected == "" {
		selected = record.nativeProvider()
	}
	cfg, err := loadLeaseTargetConfig(fs, selected, targetFlags, networkFlags, leaseTargetConfigOptions{LeaseID: id})
	if err != nil {
		return true, err
	}
	if cfg.Provider != record.nativeProvider() {
		return true, Exit(2, "checkpoint provider=%s does not match target provider=%s", record.nativeProvider(), cfg.Provider)
	}
	if _, usesForkConfig := provider.(NativeCheckpointForkProvider); usesForkConfig {
		if err = applyNativeCheckpointForkConfigAndFlags(&cfg, fs, record, providerFlags); err != nil {
			return true, err
		}
	}
	if err = requireLeaseID(id, "crabbox checkpoint restore <checkpoint-id> --id <lease-id-or-slug>", cfg); err != nil {
		return true, err
	}
	if err = applyProviderFlags(&cfg, fs, providerFlags); err != nil {
		return true, err
	}
	repo, err := findCommandRepo(&cfg)
	if err != nil {
		return true, err
	}
	err = store.withRecord(record.ID, true, func(current checkpointRecord) error {
		if current.nativeProvider() != record.nativeProvider() || current.Kind != record.Kind || unresolvedCheckpoint(current) {
			return Exit(2, "checkpoint identity or capture changed before restore")
		}
		leaseID := id
		if claim, exists, err := ResolveLeaseClaimForProvider(id, cfg.Provider); err != nil {
			return err
		} else if exists {
			leaseID = claim.LeaseID
		}
		result, err := restorer.RestoreNativeCheckpoint(ctx, NativeCheckpointRestoreRequest{
			Config: cfg, Runtime: runtimeForApp(a), Repo: repo, LeaseID: leaseID,
			Record: nativeCheckpointForkRecord(current), Resource: nativeCheckpointResourceRequest(current),
			Reclaim: reclaim, DryRun: dryRun,
		})
		if err != nil {
			return err
		}
		if dryRun {
			_, err = fmt.Fprintf(a.Stdout, "would restore checkpoint id=%s lease=%s snapshot=%s\n", current.ID, leaseID, current.Native.ImageID)
			return err
		}
		if result.Lease.LeaseID != leaseID {
			return Exit(4, "native restore returned a different lease identity")
		}
		current.LastUsedAt = time.Now().UTC().Format(time.RFC3339)
		if err = store.Write(current); err != nil {
			return err
		}
		_, err = fmt.Fprintf(a.Stdout, "checkpoint restored id=%s lease=%s snapshot=%s\n", current.ID, leaseID, current.Native.ImageID)
		return err
	})
	return true, err
}

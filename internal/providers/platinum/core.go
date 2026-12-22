package platinum

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const (
	providerName   = "platinum"
	leasePrefix    = "pt_"
	namePrefix     = "crabbox-"
	defaultBaseURL = core.PlatinumConfigDefaultBaseURL
	defaultWorkdir = core.PlatinumConfigDefaultWorkdir
	targetLinux    = core.TargetLinux

	minSandboxTTL = time.Minute
	maxSandboxTTL = 24 * time.Hour
)

func listPlatinumLeaseClaims() ([]core.LeaseClaim, error) {
	return core.ListLeaseClaimsWithPrefix(leasePrefix)
}

func platinumCleanupCommand(leaseID string) string {
	return "crabbox stop --provider " + providerName + " --id " + core.ShellQuote(leaseID)
}

func sandboxIDForLease(leaseID string) string {
	return strings.TrimPrefix(leaseID, leasePrefix)
}

func lockPlatinumLeaseOperation(ctx context.Context, leaseID string) (func(), error) {
	if !strings.HasPrefix(leaseID, leasePrefix) || strings.TrimPrefix(leaseID, leasePrefix) == "" ||
		filepath.Base(leaseID) != leaseID || leaseID == "." {
		return nil, core.Exit(2, "invalid platinum lease id %q", leaseID)
	}
	return shared.LockLeaseOperation(ctx, providerName, leaseID)
}

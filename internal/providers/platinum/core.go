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

// platinumStopCommand is the one formatter for every crabbox command the adapter prints: the lease output's
// cleanupCommand and the recovery in run errors. target is a lease id or slug. A lease claim is bound to its
// endpoint, so the command names the resolved endpoint with --platinum-base-url whenever it is not the default,
// however it was chosen (flag, environment or user config). It never carries a credential: the API key is read
// from the environment, and a valid endpoint has no userinfo, query or fragment.
func platinumStopCommand(baseURL, target string) string {
	command := "crabbox stop --provider " + providerName
	if endpoint, err := validatePlatinumBaseURL(baseURL); err == nil {
		if standard, _ := validatePlatinumBaseURL(defaultBaseURL); endpoint != standard {
			command += " --platinum-base-url " + core.ShellQuote(endpoint)
		}
	}
	return command + " --id " + core.ShellQuote(target)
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

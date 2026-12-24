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

// platinumCommand is the one formatter for every crabbox command the adapter prints for a lease: the lease output's
// cleanupCommand, the recovery in run errors, and the keep-on-failure rerun and stop hints. target is a lease id or
// slug. A lease claim is bound to its endpoint, and the environment or the user config can select another one when
// the command runs, so the command always names the resolved endpoint with --platinum-base-url, the default
// included. It never carries a credential: the API key is read from the environment, and a valid endpoint has no
// userinfo, query or fragment.
func platinumCommand(verb, baseURL, target string) string {
	endpoint, err := validatePlatinumBaseURL(baseURL)
	if err != nil {
		// Unreachable in practice (every caller holds a validated endpoint); the default constant always validates.
		endpoint, _ = validatePlatinumBaseURL(defaultBaseURL)
	}
	return "crabbox " + verb + " --provider " + providerName + " --platinum-base-url " + core.ShellQuote(endpoint) + " --id " + core.ShellQuote(target)
}

// platinumStopCommand stops the lease's sandbox.
func platinumStopCommand(baseURL, target string) string {
	return platinumCommand("stop", baseURL, target)
}

// platinumRerunCommand reruns a command in the lease's sandbox.
func platinumRerunCommand(baseURL, target string) string {
	return platinumCommand("run", baseURL, target) + " -- <command>"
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

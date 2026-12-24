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

func platinumCommand(verb, baseURL, target string) string {
	endpoint, err := validatePlatinumBaseURL(baseURL)
	if err != nil {

		endpoint, _ = validatePlatinumBaseURL(defaultBaseURL)
	}
	return "crabbox " + verb + " --provider " + providerName + " --platinum-base-url " + core.ShellQuote(endpoint) + " --id " + core.ShellQuote(target)
}

func platinumStopCommand(baseURL, target string) string {
	return platinumCommand("stop", baseURL, target)
}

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

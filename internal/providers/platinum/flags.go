package platinum

import (
	"flag"
	"regexp"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

var platinumRegionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func RegisterPlatinumProviderFlags(fs *flag.FlagSet, defaults core.Config) any {
	return core.RegisterPlatinumConfigFlags(fs, defaults.Platinum)
}

func ApplyPlatinumProviderFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	if strings.EqualFold(strings.TrimSpace(cfg.Provider), providerName) {
		if err := shared.RejectExplicitMachineSizingFlags(fs, providerName,
			"use --platinum-cpu, --platinum-ram-mb, and --platinum-disk-gb",
			"use --platinum-template"); err != nil {
			return err
		}
	}
	if ok, err := core.ApplyProviderConfigFlags[core.PlatinumConfigFlagValues](cfg, fs, values, &cfg.Platinum, providerName); !ok || err != nil {
		return err
	}
	return validatePlatinumAccess(*cfg)
}

// validatePlatinumAccess checks only the access inputs (core.PlatinumConfig's platinumSettingScopes): a deferred
// access error (an untrusted platinum: section or an invalid endpoint; no flag can override it) and the endpoint.
// Stop, cleanup, list, status and doctor need only these, the API key and the lease claim, so no provisioning
// setting, wherever it is set and however invalid, can keep them from reaching a retained sandbox.
func validatePlatinumAccess(cfg core.Config) error {
	if err := cfg.Platinum.InputError; err != nil {
		return err
	}
	_, err := validatePlatinumBaseURL(cfg.Platinum.BaseURL)
	return err
}

// validatePlatinumSandboxConfig checks every setting: the access inputs, then the provisioning settings (a deferred
// provisioning error, workdir, region and sizing; the lifetime is checked when the sandbox is created). Only run
// and warmup use them.
func validatePlatinumSandboxConfig(cfg core.Config) error {
	if err := validatePlatinumAccess(cfg); err != nil {
		return err
	}
	if err := cfg.Platinum.ProvisioningInputError; err != nil {
		return err
	}
	if _, err := platinumWorkdir(cfg); err != nil {
		return err
	}
	if region := strings.TrimSpace(cfg.Platinum.Region); region != "" && !platinumRegionPattern.MatchString(region) {
		return core.Exit(2, "platinum region must be lowercase letters, digits, and dashes; fix platinum.region, CRABBOX_PLATINUM_REGION or --platinum-region")
	}
	if cfg.Platinum.CPU < 0 || cfg.Platinum.RAMMB < 0 || cfg.Platinum.DiskGB < 0 {
		return core.Exit(2, "platinum cpu, ramMb, and diskGb must be non-negative")
	}
	return nil
}

func validatePlatinumBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = defaultBaseURL
	}
	// url.Parse drops an empty query ("https://host/?") or fragment ("https://host/#"), so check the markers.
	if strings.ContainsAny(raw, "?#") {
		return "", core.Exit(2, "provider=platinum base URL must not contain userinfo, query parameters, or a fragment")
	}
	return shared.NormalizeHTTPSBaseURL(raw, shared.EndpointURLErrors{
		Invalid:    core.Exit(2, "provider=platinum base URL must be an absolute URL"),
		Components: core.Exit(2, "provider=platinum base URL must not contain userinfo, query parameters, or a fragment"),
		Insecure:   core.Exit(2, "provider=platinum base URL must use HTTPS except for loopback development endpoints"),
	})
}

// Roots Platinum refuses as workdirs in addition to the shared broad system roots; /workspace is the parent of the
// default workdir.
var platinumReservedWorkdirRoots = []string{"/boot", "/run", "/srv", "/workspace"}

func platinumWorkdir(cfg core.Config) (string, error) {
	workdir := strings.TrimSpace(cfg.Platinum.Workdir)
	if workdir == "" {
		workdir = defaultWorkdir
	}
	return shared.CleanPOSIXWorkspacePath("platinum workdir", workdir, platinumReservedWorkdirRoots...)
}

// Rounded down and never raised to Platinum's minimum, so ttl_seconds stays within the clamped lease lifetime.
func platinumSandboxTTLSeconds(cfg core.Config) (int, error) {
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = min(core.BaseConfig().TTL, core.EffectiveMaxTTL(cfg))
	}
	if ttl > maxSandboxTTL {
		return 0, core.Exit(2, "platinum sandbox lifetime must not exceed %d seconds (24 hours); lower --ttl", int(maxSandboxTTL/time.Second))
	}
	seconds := int(ttl / time.Second)
	if seconds < int(minSandboxTTL/time.Second) {
		return 0, core.Exit(2, "platinum sandbox lifetime %s is below Platinum's %d-second minimum; set --ttl and maxTTL (CRABBOX_MAX_TTL) to at least %s",
			ttl, int(minSandboxTTL/time.Second), minSandboxTTL)
	}
	return seconds, nil
}

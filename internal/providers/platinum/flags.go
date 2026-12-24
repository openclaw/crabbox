package platinum

import (
	"flag"
	"path"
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
	return validatePlatinumConfig(*cfg)
}

func validatePlatinumConfig(cfg core.Config) error {
	if err := cfg.Platinum.EnvironmentError; err != nil {
		return err
	}
	if _, err := validatePlatinumBaseURL(cfg.Platinum.BaseURL); err != nil {
		return err
	}
	if _, err := platinumWorkdir(cfg); err != nil {
		return err
	}
	if region := strings.TrimSpace(cfg.Platinum.Region); region != "" && !platinumRegionPattern.MatchString(region) {
		return core.Exit(2, "platinum region %q must be lowercase letters, digits, and dashes", region)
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

func platinumWorkdir(cfg core.Config) (string, error) {
	workdir := strings.TrimSpace(cfg.Platinum.Workdir)
	if workdir == "" {
		workdir = defaultWorkdir
	}
	if !path.IsAbs(workdir) {
		return "", core.Exit(2, "platinum workdir must be absolute")
	}
	clean := path.Clean(workdir)
	switch clean {
	case "/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64", "/opt", "/proc", "/root", "/run", "/sbin", "/srv", "/sys", "/tmp", "/usr", "/var", "/workspace":
		return "", core.Exit(2, "platinum workdir %q is too broad; choose a dedicated subdirectory", clean)
	}
	return clean, nil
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

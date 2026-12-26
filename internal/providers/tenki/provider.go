package tenki

import (
	"flag"
	"slices"
	"strings"

	core "github.com/openclaw/crabbox/internal/cli"
)

func init() {
	core.RegisterProvider(Provider{})
}

type Provider struct{}

func (Provider) BackendCapabilities() core.Backend { return &tenkiBackend{} }

func (Provider) ClaimScope(cfg core.Config) string {
	// Workspace and project no longer select Tenki CLI inventory. Keep them in
	// the local claim identity so older scoped leases can still be resolved and
	// released without weakening their original ownership fence.
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Tenki.Endpoint), "/")
	if endpoint == "" {
		endpoint = "default"
	}
	return "endpoint:" + endpoint + "|workspace:" + strings.TrimSpace(cfg.Tenki.Workspace) + "|project:" + strings.TrimSpace(cfg.Tenki.Project)
}

// Both production URLs reach the same service, so a claim recorded under either
// one stays valid when the configured URL changes to the other.
func tenkiClaimScopes(cfg core.Config) []string {
	scopes := []string{(Provider{}).ClaimScope(cfg)}
	switch strings.TrimRight(strings.TrimSpace(cfg.Tenki.Endpoint), "/") {
	case tenkiProductionAPI:
		cfg.Tenki.Endpoint = tenkiLegacyProductionAPI
	case tenkiLegacyProductionAPI:
		cfg.Tenki.Endpoint = tenkiProductionAPI
	default:
		return scopes
	}
	return append(scopes, (Provider{}).ClaimScope(cfg))
}

func tenkiRecordedScope(cfg core.Config, recorded string) string {
	scopes := tenkiClaimScopes(cfg)
	if slices.Contains(scopes, recorded) {
		return recorded
	}
	return scopes[0]
}

func (Provider) Spec() core.ProviderSpec {
	auth := core.DirectProviderAuthentication(core.ProviderAuthenticationCLI)
	auth[0].Description = "Luxor SSH credentials currently expire after about 10 minutes (server policy; the signed validity window includes clock tolerance). Crabbox refreshes them before new connections; established commands can continue beyond expiry."
	return core.ProviderSpec{
		Authentication: auth,
		// Tenki rebranded to Luxor. The canonical name stays, because leases and
		// claims persist it.
		Name:             tenkiProvider,
		Aliases:          []string{"luxor"},
		Family:           tenkiProvider,
		Kind:             core.ProviderKindSSHLease,
		Targets:          []core.TargetSpec{{OS: core.TargetLinux}},
		Features:         core.FeatureSet{core.FeatureSSH, core.FeatureCrabboxSync},
		Coordinator:      core.CoordinatorNever,
		ClassDisposition: core.ProviderClassDispositionUnmapped,
	}
}

func (Provider) RegisterFlags(fs *flag.FlagSet, defaults core.Config) any {
	return RegisterTenkiProviderFlags(fs, defaults)
}

func (Provider) ApplyFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	return ApplyTenkiProviderFlags(cfg, fs, values)
}

func (p Provider) Configure(cfg core.Config, rt core.Runtime) (core.Backend, error) {
	return NewTenkiBackend(p.Spec(), cfg, rt)
}

func (Provider) ServerTypeForConfig(cfg core.Config) string {
	if cfg.Tenki.Image != "" {
		return cfg.Tenki.Image
	}
	if cfg.Tenki.Snapshot != "" {
		return "snapshot"
	}
	return "sandbox"
}

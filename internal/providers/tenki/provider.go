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
	endpoint := tenkiScopeEndpoint(cfg)
	if endpoint == tenkiProductionAPI {
		endpoint = tenkiLegacyProductionAPI
	}
	return tenkiClaimScope(cfg, endpoint)
}

func tenkiScopeEndpoint(cfg core.Config) string {
	return core.Blank(strings.TrimRight(strings.TrimSpace(cfg.Tenki.Endpoint), "/"), "default")
}

// Both production URLs reach the same service, so a claim recorded under either
// one stays valid when the configured URL changes to the other.
func tenkiClaimScopes(cfg core.Config) []string {
	scopes := []string{(Provider{}).ClaimScope(cfg)}
	switch tenkiScopeEndpoint(cfg) {
	case tenkiProductionAPI, tenkiLegacyProductionAPI:
		scopes = append(scopes, tenkiClaimScope(cfg, tenkiProductionAPI))
	}
	return scopes
}

func tenkiRecordedScope(cfg core.Config, recorded string) string {
	scopes := tenkiClaimScopes(cfg)
	if slices.Contains(scopes, recorded) {
		return recorded
	}
	return scopes[0]
}

func tenkiClaimScope(cfg core.Config, endpoint string) string {
	return "endpoint:" + endpoint + "|workspace:" + strings.TrimSpace(cfg.Tenki.Workspace) + "|project:" + strings.TrimSpace(cfg.Tenki.Project)
}

func (Provider) Spec() core.ProviderSpec {
	auth := core.DirectProviderAuthentication(core.ProviderAuthenticationCLI)
	auth[0].Description = "Tenki SSH credentials currently expire after about 10 minutes (server policy; the signed validity window includes clock tolerance). Crabbox refreshes them before new connections; established commands can continue beyond expiry."
	return core.ProviderSpec{
		Authentication:   auth,
		Name:             tenkiProvider,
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

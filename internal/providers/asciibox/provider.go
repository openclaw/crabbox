package asciibox

import (
	"flag"

	core "github.com/openclaw/crabbox/internal/cli"
)

func init() {
	core.RegisterProvider(Provider{})
}

type Provider struct{}

func (Provider) BackendCapabilities() core.Backend { return &backend{} }

func (Provider) Spec() core.ProviderSpec {
	return core.ProviderSpec{
		// ASCII renamed its Box product to Boat in September 2026. Keep the
		// existing canonical provider identity for durable lease/claim
		// compatibility while accepting the current product name at the CLI.
		Aliases:          []string{"boat", "ascii", "asciibox"},
		Authentication:   core.DirectProviderAuthentication(core.ProviderAuthenticationAPIKey),
		Name:             providerName,
		Kind:             core.ProviderKindSSHLease,
		Targets:          []core.TargetSpec{{OS: core.TargetLinux}},
		Features:         core.FeatureSet{core.FeatureSSH, core.FeatureClaimExec, core.FeatureFixedCurrentRepoStop, core.FeatureCrabboxSync},
		Coordinator:      core.CoordinatorNever,
		ClassDisposition: core.ProviderClassDispositionMapped,
	}
}

func (Provider) RegisterFlags(fs *flag.FlagSet, defaults core.Config) any {
	return RegisterAsciiBoxProviderFlags(fs, defaults)
}

func (Provider) ApplyFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	return ApplyAsciiBoxProviderFlags(cfg, fs, values)
}

func (p Provider) Configure(cfg core.Config, rt core.Runtime) (core.Backend, error) {
	return NewBackend(p.Spec(), cfg, rt), nil
}

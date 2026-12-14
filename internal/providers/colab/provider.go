package colab

import (
	"flag"
	"strings"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const providerName = "colab"

func init() {
	core.RegisterProvider(Provider{})
}

type Provider struct{}

func (Provider) Spec() core.ProviderSpec {
	return core.ProviderSpec{
		Name:                       providerName,
		Family:                     providerName,
		Authentication:             core.DirectProviderAuthentication(core.ProviderAuthenticationCLI),
		Kind:                       core.ProviderKindDelegatedRun,
		Targets:                    []core.TargetSpec{{OS: core.TargetLinux}},
		Features:                   core.FeatureSet{core.FeatureArchiveSync, core.FeatureRunSession},
		Coordinator:                core.CoordinatorNever,
		ClassDisposition:           core.ProviderClassDispositionUnmapped,
		SyncGuardrailFullCandidate: true,
	}
}

func (Provider) ServerTypeForConfig(core.Config) string { return "" }

func (Provider) RegisterFlags(fs *flag.FlagSet, defaults core.Config) any {
	return core.RegisterColabConfigFlags(fs, defaults.Colab)
}

func (p Provider) ApplyFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	if cfg.Provider == providerName {
		if err := shared.RejectExplicitMachineSizingFlags(fs, providerName, "use --colab-gpu", "use --colab-gpu"); err != nil {
			return err
		}
	}
	ok, err := core.ApplyProviderConfigFlags[core.ColabConfigFlagValues](cfg, fs, values, &cfg.Colab, providerName)
	if !ok || err != nil || !core.FlagWasSet(fs, "colab-gpu") {
		return err
	}
	if cfg.Provider != providerName {
		return core.Exit(2, "--colab-gpu requires --provider colab")
	}
	return p.ValidateConfig(*cfg)
}

func gpu(cfg core.Config) string {
	return strings.ToUpper(strings.TrimSpace(cfg.Colab.GPU))
}

func (Provider) ValidateConfig(cfg core.Config) error {
	if cfg.TargetOS != "" && cfg.TargetOS != core.TargetLinux {
		return core.Exit(2, "colab supports target=linux only")
	}
	switch gpu(cfg) {
	case "", "T4", "L4", "A100", "H100", "G4":
		return nil
	default:
		return core.Exit(2, "--colab-gpu must be T4, L4, A100, H100, or G4")
	}
}

func (p Provider) Configure(cfg core.Config, rt core.Runtime) (core.Backend, error) {
	if err := p.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return NewColabBackend(p.Spec(), cfg, rt), nil
}

package platinum

import (
	"flag"
	"os"
	"strconv"

	core "github.com/openclaw/crabbox/internal/cli"
)

func init() {
	core.RegisterProvider(Provider{})
}

type Provider struct{}

func (Provider) DiagnosticSecrets(core.Config) []string {
	return []string{
		os.Getenv("CRABBOX_PLATINUM_API_KEY"),
		os.Getenv("PLATINUM_API_KEY"),
	}
}

func (Provider) ServerTypeForConfig(cfg core.Config) string {
	return core.Blank(cfg.Platinum.Template, core.PlatinumConfigDefaultTemplate)
}

func (Provider) Spec() core.ProviderSpec {
	return core.ProviderSpec{
		ClaimExpiryBound:           maxSandboxTTL,
		Authentication:             core.DirectProviderAuthentication(core.ProviderAuthenticationAPIKey),
		SyncGuardrailFullCandidate: true,
		Name:                       providerName,
		Family:                     providerName,
		Kind:                       core.ProviderKindDelegatedRun,
		Targets:                    []core.TargetSpec{{OS: core.TargetLinux}},
		Features:                   core.FeatureSet{core.FeatureArchiveSync, core.FeatureCleanup, core.FeatureRunSession},
		Coordinator:                core.CoordinatorNever,
		ClassDisposition:           core.ProviderClassDispositionUnmapped,
	}
}

func (Provider) RegisterFlags(fs *flag.FlagSet, defaults core.Config) any {
	return RegisterPlatinumProviderFlags(fs, defaults)
}

func (Provider) ApplyFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	return ApplyPlatinumProviderFlags(cfg, fs, values)
}

func (Provider) CreationOnlyFlagNames() []string {
	return []string{"platinum-template", "platinum-region", "platinum-cpu", "platinum-ram-mb", "platinum-disk-gb"}
}

// ValidateConfig checks only the access settings, which every Platinum command needs, so stop, cleanup, list, status
// and doctor tolerate an invalid provisioning setting.
func (Provider) ValidateConfig(cfg core.Config) error {
	return validatePlatinumAccess(cfg)
}

// ValidateRunConfig checks every setting a run uses (the backend's run and warmup preflight), for a configuration
// that core validates before it runs anything, such as a prewarm probe's projected configuration.
func (Provider) ValidateRunConfig(cfg core.Config) error {
	return validatePlatinumSandboxConfig(cfg)
}

func (p Provider) Configure(cfg core.Config, rt core.Runtime) (core.Backend, error) {
	if err := p.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return NewPlatinumBackend(p.Spec(), cfg, rt), nil
}

func (Provider) ConfigShowSection(cfg core.Config) core.ProviderConfigShowSection {
	c := cfg.Platinum
	// Show the endpoint the client will actually call (validated and normalized, e.g. without trailing slashes), so
	// tools that read config show reach the same URLs; an invalid value keeps the redacted display form.
	baseURL := core.ConfigShowURL(c.BaseURL)
	if normalized, err := validatePlatinumBaseURL(c.BaseURL); err == nil {
		baseURL = normalized
	}
	section := core.ProviderConfigShowSection{
		JSONKey: "platinum", TextLabel: "platinum", Providers: []string{providerName},
		Fields: []core.ProviderConfigShowField{
			{JSONName: "baseUrl", JSONValue: baseURL, TextName: "base_url", TextValue: baseURL},
			{JSONName: "template", JSONValue: c.Template, TextName: "template", TextValue: c.Template},
			{JSONName: "region", JSONValue: c.Region, TextName: "region", TextValue: c.Region},
			{JSONName: "cpu", JSONValue: c.CPU, TextName: "cpu", TextValue: strconv.Itoa(c.CPU)},
			{JSONName: "ramMb", JSONValue: c.RAMMB, TextName: "ram_mb", TextValue: strconv.Itoa(c.RAMMB)},
			{JSONName: "diskGb", JSONValue: c.DiskGB, TextName: "disk_gb", TextValue: strconv.Itoa(c.DiskGB)},
			{JSONName: "workdir", JSONValue: c.Workdir, TextName: "workdir", TextValue: c.Workdir},
		},
	}
	// A rejected setting is never applied, so the fields above never show its value; the error says what failed,
	// and every source of it is value-free.
	if c.InputError != nil {
		section.Fields = append(section.Fields, core.ProviderConfigShowField{
			JSONName: "inputError", JSONValue: c.InputError.Error(), TextName: "input_error", TextValue: c.InputError.Error(),
		})
	}
	if c.ProvisioningInputError != nil {
		section.Fields = append(section.Fields, core.ProviderConfigShowField{
			JSONName: "provisioningInputError", JSONValue: c.ProvisioningInputError.Error(),
			TextName: "provisioning_input_error", TextValue: c.ProvisioningInputError.Error(),
		})
	}
	return section
}

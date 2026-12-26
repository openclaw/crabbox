// Package boxcraft leases disposable clones of a prepared Linux VM through the
// BoxCraft CLI on a local Linux x86-64 KVM host.
package boxcraft

import (
	"flag"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	core "github.com/openclaw/crabbox/internal/cli"
)

const providerName = "boxcraft"

var validPOSIXUser = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

func init() { core.RegisterProvider(Provider{}) }

type Provider struct{}

func (Provider) Spec() core.ProviderSpec {
	return core.ProviderSpec{
		Name:                     providerName,
		Family:                   providerName,
		Kind:                     core.ProviderKindSSHLease,
		Authentication:           core.DirectProviderAuthentication(core.ProviderAuthenticationLocalContext),
		Targets:                  []core.TargetSpec{{OS: core.TargetLinux}},
		Features:                 core.FeatureSet{core.FeatureSSH, core.FeatureCrabboxSync, core.FeatureCleanup},
		Coordinator:              core.CoordinatorNever,
		ClassDisposition:         core.ProviderClassDispositionUnmapped,
		ActionsRunnerUnsupported: true,
	}
}

func (Provider) RegisterFlags(fs *flag.FlagSet, defaults core.Config) any {
	return core.RegisterBoxCraftConfigFlags(fs, defaults.BoxCraft)
}

func (Provider) ApplyFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	_, err := core.ApplyProviderConfigFlags[core.BoxCraftConfigFlagValues](cfg, fs, values, &cfg.BoxCraft, providerName)
	return err
}

func (Provider) ApplyConfigDefaults(cfg *core.Config) error {
	if !core.IsArchitectureExplicit(*cfg) {
		cfg.Architecture = core.ArchitectureAMD64
	}
	if !core.IsTargetExplicit(cfg) {
		cfg.TargetOS = core.TargetLinux
	}
	cfg.SSHUser = cfg.BoxCraft.User
	cfg.WorkRoot = cfg.BoxCraft.WorkRoot
	return nil
}

func (Provider) SupportsArchitecture(cfg core.Config, architecture string) bool {
	return cfg.TargetOS == core.TargetLinux && architecture == core.ArchitectureAMD64
}

func (Provider) ClaimScope(cfg core.Config) string {
	return providerName + ":" + libraryPath(cfg)
}

func libraryPath(cfg core.Config) string {
	if cfg.BoxCraft.Library == "" {
		return ""
	}
	return filepath.Clean(core.ExpandUserPath(cfg.BoxCraft.Library))
}

func (p Provider) Configure(cfg core.Config, rt core.Runtime) (core.Backend, error) {
	if cfg.TargetOS != "" && cfg.TargetOS != core.TargetLinux {
		return nil, core.Exit(2, "provider=boxcraft supports target=linux only")
	}
	if cfg.Tailscale.Enabled || string(cfg.Network) == "tailscale" {
		return nil, core.Exit(2, "provider=boxcraft uses a loopback SSH forward; Tailscale is unsupported")
	}
	if cfg.Desktop || cfg.Browser || cfg.Code {
		return nil, core.Exit(2, "provider=boxcraft does not support desktop, browser or code capabilities")
	}
	settings := cfg.BoxCraft
	settings.Library = libraryPath(cfg)
	if !filepath.IsAbs(settings.Library) {
		return nil, core.Exit(2, "boxcraft.library must be the absolute path of a dedicated BoxCraft library file")
	}
	settings.CLIPath = core.ExpandUserPath(settings.CLIPath)
	if !filepath.IsAbs(settings.CLIPath) && (settings.CLIPath == "" || strings.ContainsAny(settings.CLIPath, `/\`)) {
		return nil, core.Exit(2, "boxcraft.cliPath must be an absolute path or a command name found on PATH, not %q", settings.CLIPath)
	}
	settings.Template = strings.ToLower(settings.Template)
	if !validPOSIXUser.MatchString(settings.User) {
		return nil, core.Exit(2, "boxcraft.user %q is not a valid POSIX account name", settings.User)
	}
	settings.WorkRoot = path.Clean(settings.WorkRoot)
	if !path.IsAbs(settings.WorkRoot) || settings.WorkRoot == "/" {
		return nil, core.Exit(2, "boxcraft.workRoot must be an absolute guest directory below /")
	}
	settings.SSHKey = templateKey(cfg)
	cfg.Provider = providerName
	cfg.TargetOS = core.TargetLinux
	cfg.BoxCraft = settings
	cfg.SSHUser = settings.User
	cfg.SSHKey = settings.SSHKey
	cfg.WorkRoot = settings.WorkRoot
	cfg.SSHFallbackPorts = []string{}
	return &backend{cfg: cfg, rt: rt, hostOS: runtime.GOOS, hostArch: runtime.GOARCH}, nil
}

func templateKey(cfg core.Config) string {
	key := cfg.BoxCraft.SSHKey
	if key == "" && !core.IsSSHKeyFromRepository(&cfg) {
		key = cfg.SSHKey
	}
	return core.ExpandUserPath(key)
}

func (Provider) ConfigShowSection(cfg core.Config) core.ProviderConfigShowSection {
	c := cfg.BoxCraft
	return core.ProviderConfigShowSection{
		JSONKey: providerName, TextLabel: providerName, Providers: []string{providerName},
		Fields: []core.ProviderConfigShowField{
			{JSONName: "cliPath", JSONValue: c.CLIPath, TextName: "cli", TextValue: c.CLIPath},
			{JSONName: "library", JSONValue: c.Library, TextName: "library", TextValue: core.Blank(c.Library, "-")},
			{JSONName: "template", JSONValue: c.Template, TextName: "template", TextValue: core.Blank(c.Template, "-")},
			{JSONName: "user", JSONValue: c.User, TextName: "user", TextValue: c.User},
			{JSONName: "sshKey", JSONValue: c.SSHKey, TextName: "ssh_key", TextValue: core.Blank(c.SSHKey, "-")},
			{JSONName: "workRoot", JSONValue: c.WorkRoot, TextName: "work_root", TextValue: c.WorkRoot},
			{JSONName: "startupTimeout", JSONValue: c.StartupTimeout.String(), TextName: "startup_timeout", TextValue: c.StartupTimeout.String()},
		},
	}
}

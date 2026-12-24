package platinum

import (
	"context"
	"flag"
	"io"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestProviderSpecIsDelegatedLinuxWithoutAliases(t *testing.T) {
	spec := (Provider{}).Spec()
	if spec.Name != providerName || spec.Family != providerName || len(spec.Aliases) != 0 {
		t.Fatalf("identity=%#v", spec)
	}
	if spec.Kind != core.ProviderKindDelegatedRun || spec.Coordinator != core.CoordinatorNever {
		t.Fatalf("kind=%q coordinator=%q", spec.Kind, spec.Coordinator)
	}
	if !slices.Equal(spec.Targets, []core.TargetSpec{{OS: core.TargetLinux}}) {
		t.Fatalf("targets=%#v", spec.Targets)
	}
	for _, feature := range []core.Feature{core.FeatureArchiveSync, core.FeatureCleanup, core.FeatureRunSession} {
		if !spec.Features.Has(feature) {
			t.Fatalf("features=%v missing %s", spec.Features, feature)
		}
	}
	for _, feature := range []core.Feature{core.FeatureSSH, core.FeatureCrabboxSync, core.FeatureDesktop, core.FeatureTailscale, core.FeatureURLBridge, core.FeatureRunDownloads, core.FeatureRunArtifacts} {
		if spec.Features.Has(feature) {
			t.Fatalf("features=%v must not advertise %s", spec.Features, feature)
		}
	}
	if spec.ClaimExpiryBound != 24*time.Hour {
		t.Fatalf("claim expiry bound=%s, want Platinum's 24h ttl_seconds cap", spec.ClaimExpiryBound)
	}
	if core.BaseConfig().Provider == providerName {
		t.Fatal("platinum must be opt-in")
	}
}

func TestProviderForResolvesCanonicalNameOnly(t *testing.T) {
	got, err := core.ProviderFor("platinum")
	if err != nil || got.Spec().Name != providerName {
		t.Fatalf("ProviderFor(platinum)=%v err=%v", got, err)
	}
	for _, alias := range []string{"pt", "platinum-dev", "platinum.dev"} {
		if got, err := core.ProviderFor(alias); err == nil && got.Spec().Name == providerName {
			t.Fatalf("%q unexpectedly resolves to platinum", alias)
		}
	}
}

func TestApplyFlagsUpdatesConfigOnlyWhenVisited(t *testing.T) {
	cfg := testConfig()
	cfg.Platinum.Region = "us-east"
	fs := newContractFlagSet()
	values := (Provider{}).RegisterFlags(fs, cfg)
	if err := fs.Parse([]string{
		"--platinum-base-url", "https://api-dev.example.test/",
		"--platinum-template", "py313",
		"--platinum-cpu", "2",
		"--platinum-ram-mb", "2048",
		"--platinum-disk-gb", "8",
		"--platinum-workdir", "/srv/app/checkout",
	}); err != nil {
		t.Fatal(err)
	}
	if err := (Provider{}).ApplyFlags(&cfg, fs, values); err != nil {
		t.Fatalf("ApplyFlags: %v", err)
	}
	p := cfg.Platinum
	if p.BaseURL != "https://api-dev.example.test/" || p.Template != "py313" || p.CPU != 2 || p.RAMMB != 2048 || p.DiskGB != 8 || p.Workdir != "/srv/app/checkout" {
		t.Fatalf("cfg=%#v", p)
	}
	if p.Region != "us-east" {
		t.Fatalf("unvisited region flag overwrote config: %#v", p)
	}
}

func TestApplyFlagsRejectsGenericSizingOnlyWhenSelected(t *testing.T) {
	for _, flagName := range []string{"class", "type"} {
		cfg := testConfig()
		fs := newContractFlagSet()
		values := (Provider{}).RegisterFlags(fs, cfg)
		if err := fs.Parse([]string{"--" + flagName, "large"}); err != nil {
			t.Fatal(err)
		}
		err := (Provider{}).ApplyFlags(&cfg, fs, values)
		if err == nil || !strings.Contains(err.Error(), "--"+flagName+" is not supported for provider=platinum") {
			t.Fatalf("%s err=%v", flagName, err)
		}
		cfg.Provider = "aws"
		if err := (Provider{}).ApplyFlags(&cfg, fs, values); err != nil {
			t.Fatalf("unselected provider rejected --%s: %v", flagName, err)
		}
	}
}

func TestValidatePlatinumConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*core.Config)
		want   string
		// sandboxOnly: only run and warmup check it; stop, cleanup, list and status (validatePlatinumAccess) do not.
		sandboxOnly bool
	}{
		{"defaults", func(*core.Config) {}, "", false},
		{"loopback http", func(c *core.Config) { c.Platinum.BaseURL = "http://127.0.0.1:8080" }, "", false},
		{"plain http", func(c *core.Config) { c.Platinum.BaseURL = "http://api.example.test" }, "must use HTTPS", false},
		{"query", func(c *core.Config) { c.Platinum.BaseURL = "https://api.example.test/?token=x" }, "must not contain userinfo", false},
		{"deferred input error", func(c *core.Config) { c.Platinum.InputError = core.Exit(2, "parse config: platinum.cpu: bad") }, "platinum.cpu", false},
		{"relative workdir", func(c *core.Config) { c.Platinum.Workdir = "work" }, "must resolve to an absolute path", true},
		{"broad workdir", func(c *core.Config) { c.Platinum.Workdir = "/workspace/" }, "too broad", true},
		{"region", func(c *core.Config) { c.Platinum.Region = "EU West" }, "lowercase letters", true},
		{"negative size", func(c *core.Config) { c.Platinum.RAMMB = -1 }, "non-negative", true},
		{"creation ttl above cap is not a release error", func(c *core.Config) { c.TTL = 25 * time.Hour }, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			tc.mutate(&cfg)
			err := validatePlatinumSandboxConfig(cfg)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("run and warmup: err=%v want %q", err, tc.want)
			}
			err = validatePlatinumAccess(cfg)
			if wantAccess := tc.want != "" && !tc.sandboxOnly; (err != nil) != wantAccess {
				t.Fatalf("stop, cleanup, list and status: err=%v, want an error: %t", err, wantAccess)
			}
		})
	}
}

func TestSandboxTTLSecondsNeverExceedsTheEffectiveLifetime(t *testing.T) {
	for _, tc := range []struct {
		ttl     time.Duration
		want    int
		wantErr string
	}{
		{0, 1800, ""},
		{time.Minute, 60, ""},
		{30*time.Minute + 500*time.Millisecond, 1800, ""},
		{24 * time.Hour, 86400, ""},
		{30 * time.Second, 0, "below Platinum's 60-second minimum"},
		{time.Minute - time.Millisecond, 0, "below Platinum's 60-second minimum"},
		{25 * time.Hour, 0, "must not exceed 86400"},
	} {
		cfg := testConfig()
		cfg.TTL = tc.ttl
		got, err := platinumSandboxTTLSeconds(cfg)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || core.ExitCodeForError(err, 0) != 2 {
				t.Errorf("ttl=%s got=%d err=%v, want exit 2 %q", tc.ttl, got, err, tc.wantErr)
			}
			continue
		}
		ceiling := tc.ttl
		if ceiling == 0 {
			ceiling = core.BaseConfig().TTL
		}
		if err != nil || got != tc.want || time.Duration(got)*time.Second > ceiling {
			t.Errorf("ttl=%s got=%d err=%v, want %d within %s", tc.ttl, got, err, tc.want, ceiling)
		}
	}
}

func TestConfigShowSectionAndDiagnosticSecrets(t *testing.T) {
	t.Setenv("CRABBOX_PLATINUM_API_KEY", "primary-secret")
	t.Setenv("PLATINUM_API_KEY", "fallback-secret")
	cfg := testConfig()
	cfg.Platinum.Region = "eu-west"
	section := (Provider{}).ConfigShowSection(cfg)
	if section.JSONKey != "platinum" || section.TextLabel != "platinum" || !slices.Equal(section.Providers, []string{providerName}) {
		t.Fatalf("section=%#v", section)
	}
	for _, field := range section.Fields {
		if strings.Contains(field.TextValue, "secret") {
			t.Fatalf("config show exposed a secret: %#v", field)
		}
	}
	if got := (Provider{}).DiagnosticSecrets(cfg); !slices.Equal(got, []string{"primary-secret", "fallback-secret"}) {
		t.Fatalf("secrets=%v", got)
	}
	if got := (Provider{}).ServerTypeForConfig(cfg); got != "pt-base" {
		t.Fatalf("server type=%q", got)
	}
}

func TestConfigureRejectsInvalidConfigBeforeClient(t *testing.T) {
	cfg := testConfig()
	cfg.Platinum.BaseURL = "http://api.example.test"
	if _, err := (Provider{}).Configure(cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard}); err == nil {
		t.Fatal("Configure accepted a plain-HTTP endpoint")
	}
	// A sandbox-only setting does not stop Configure, so stop and cleanup still work; run and warmup refuse it
	// before any API request.
	cfg = testConfig()
	cfg.Platinum.Workdir = "/"
	configured, err := (Provider{}).Configure(cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatalf("Configure refused a root workdir that only run and warmup use: %v", err)
	}
	if err := configured.(*backend).Warmup(context.Background(), core.WarmupRequest{}); err == nil || !strings.Contains(err.Error(), "platinum workdir") {
		t.Fatalf("Warmup with a root workdir: err=%v, want the workdir diagnostic", err)
	}
}

func TestCreationOnlyFlagsAreRegistered(t *testing.T) {
	fs := newContractFlagSet()
	(Provider{}).RegisterFlags(fs, testConfig())
	for _, name := range (Provider{}).CreationOnlyFlagNames() {
		if fs.Lookup(name) == nil {
			t.Fatalf("creation-only flag %q is not registered", name)
		}
	}
	for _, name := range []string{"platinum-base-url", "platinum-workdir"} {
		if slices.Contains((Provider{}).CreationOnlyFlagNames(), name) {
			t.Fatalf("%q also applies to reused sandboxes", name)
		}
	}
}

func newContractFlagSet() *flag.FlagSet {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.String("class", "", "")
	fs.String("type", "", "")
	return fs
}

func TestConfigShowReportsTheNormalizedEndpoint(t *testing.T) {
	for raw, want := range map[string]string{
		"https://platinum.example.test/gateway///": "https://platinum.example.test/gateway",
		"HTTPS://Platinum.Example.Test:443/":       "https://platinum.example.test",
		"":                                         defaultBaseURL,
	} {
		cfg := testConfig()
		cfg.Platinum.BaseURL = raw
		got := ""
		for _, field := range (Provider{}).ConfigShowSection(cfg).Fields {
			if field.JSONName == "baseUrl" {
				got, _ = field.JSONValue.(string)
			}
		}
		if got != want {
			t.Fatalf("baseUrl for %q = %q, want %q", raw, got, want)
		}
		if client, err := validatePlatinumBaseURL(raw); err != nil || client != got {
			t.Fatalf("config show %q differs from the client endpoint %q (err %v)", got, client, err)
		}
	}
}

// legacyPlatinumWorkdir is the adapter's own validator before it moved to shared.CleanPOSIXWorkspacePath.
func legacyPlatinumWorkdir(cfg core.Config) (string, error) {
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

func TestWorkdirMatchesTheLegacyValidator(t *testing.T) {
	inputs := []string{
		"", "   ", "/workspace/crabbox", " /workspace/crabbox/ ", "/workspace", "/workspace/", "/workspace/.", "/workspace/app/..",
		"/srv", "/srv/app", "/boot", "/boot/efi", "/run", "/run/user/1000", "/", "//", "/./", "/..", "/etc", "/etc/app",
		"/tmp", "/tmp/build", "/tmp/../etc", "/home", "/home/dev/project", "/var", "/var/lib/app", "/opt/", "/usr/local",
		"/lib64", "/proc/1", "/root/x", "/sbin", "/sys/", "/dev", "/bin", "/lib", "/workspace/crabbox/../..",
		"work", "./work", "../work", "~/work", "workspace/crabbox", "/a/b/../../workspace", "/data/checkout",
	}
	for _, input := range inputs {
		cfg := testConfig()
		cfg.Platinum.Workdir = input
		got, gotErr := platinumWorkdir(cfg)
		want, wantErr := legacyPlatinumWorkdir(cfg)
		if got != want || (gotErr == nil) != (wantErr == nil) {
			t.Errorf("workdir %q: shared=(%q, %v) legacy=(%q, %v)", input, got, gotErr, want, wantErr)
			continue
		}
		if gotErr != nil {
			if core.ExitCodeForError(gotErr, 0) != 2 || !strings.HasPrefix(gotErr.Error(), "platinum workdir") {
				t.Errorf("workdir %q: error %v, want exit 2 naming the platinum workdir", input, gotErr)
			}
			if strings.Contains(wantErr.Error(), "too broad") && gotErr.Error() != wantErr.Error() {
				t.Errorf("workdir %q: broad-root message changed: %q, was %q", input, gotErr, wantErr)
			}
		}
	}
}

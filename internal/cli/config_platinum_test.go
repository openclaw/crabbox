package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func readPlatinumTestConfig(t *testing.T, source string) (fileConfig, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := readFileConfig(path)
	if err != nil {
		t.Fatalf("a platinum section stopped the file from loading: %v", err)
	}
	return file, path
}

func TestPlatinumFileSectionDefersErrors(t *testing.T) {
	for _, tc := range []struct {
		name, section, want string
		// provisioning: the error fails only run and warmup (ProvisioningInputError), and the section's other
		// settings still apply; otherwise it fails every Platinum command (InputError).
		provisioning bool
	}{
		{"type", "{template: py313, cpu: abc}", "parse config: platinum.cpu: expected a non-negative integer, found a string (line 2); set platinum.cpu to a non-negative integer", true},
		{"shape", "oops", "parse config: platinum: expected a mapping of Platinum settings, found a string (line 2)", false},
		{"value", "{template: py313, cpu: -1}", "platinum cpu must be non-negative", true},
		{"valid", "{template: py313, cpu: 2}", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, _ := readPlatinumTestConfig(t, "ttl: 45m\nplatinum: "+tc.section+"\nidleTimeout: 12m\n")
			if file.TTL != "45m" || file.IdleTimeout != "12m" || file.Platinum == nil {
				t.Fatalf("rest of the file lost: ttl=%q idle=%q platinum=%v", file.TTL, file.IdleTimeout, file.Platinum)
			}
			cfg := baseConfig()
			if err := applyFileConfig(&cfg, file); err != nil {
				t.Fatalf("applyFileConfig returned the Platinum error: %v", err)
			}
			if tc.want == "" {
				if cfg.Platinum.InputError != nil || cfg.Platinum.CPU != 2 || cfg.Platinum.Template != "py313" {
					t.Fatalf("valid section: %#v", cfg.Platinum)
				}
				return
			}
			got, other := cfg.Platinum.InputError, cfg.Platinum.ProvisioningInputError
			if tc.provisioning {
				got, other = other, got
				if cfg.Platinum.Template != "py313" {
					t.Fatalf("a provisioning error kept template from applying: %#v", cfg.Platinum)
				}
			}
			if got == nil || other != nil || !strings.Contains(got.Error(), tc.want) || ExitCodeForError(got, 0) != 2 {
				t.Fatalf("deferred error=%v (other scope %v), want exit 2 %q", got, other, tc.want)
			}
		})
	}
}

func TestPlatinumInputErrorKeepsTheFirstFailure(t *testing.T) {
	t.Setenv("CRABBOX_PLATINUM_CPU", "")
	t.Setenv("CRABBOX_PLATINUM_RAM_MB", "abc")
	file, _ := readPlatinumTestConfig(t, "platinum: {cpu: -1}\n")
	cfg := baseConfig()
	if err := applyFileConfig(&cfg, file); err != nil {
		t.Fatal(err)
	}
	if err := applyPlatinumEnvironmentConfig(&cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Platinum.ProvisioningInputError; got == nil || !strings.Contains(got.Error(), "platinum cpu must be non-negative") {
		t.Fatalf("a later valid or failing source replaced the first error: %v", got)
	}
}

func TestPlatinumRewriteWritesOnlyALiteralValidSection(t *testing.T) {
	for _, tc := range []struct {
		name, source, warning, kept string
	}{
		{"valid literal section", "ttl: 45m\nplatinum: {template: py313, cpu: 2}\n", "", "cpu: 2"},
		{"valid literal section with aliases inside it", "ttl: 45m\nplatinum: {template: &t py313, region: *t, cpu: &n 2, diskGb: *n}\n", "", "diskGb: 2"},
		{"invalid type", "ttl: 45m\nplatinum: {cpu: abc}\n", "section was invalid (parse config: platinum.cpu:", ""},
		{"invalid value", "ttl: 45m\nplatinum: {cpu: -1}\n", "section was invalid (platinum cpu must be non-negative)", ""},
		{"valid field aliasing another section", "ttl: &t 45m\nplatinum: {template: *t}\n", "section was invalid (parse config: platinum.template must be set in the platinum section, not referenced from elsewhere in the config (line 2))", ""},
		{"merge from another section into platinum", "ttl: 45m\nbase: &b {template: py313}\nplatinum: {<<: *b}\n", "section was invalid (parse config: platinum: the merge at line 3 brings settings in from elsewhere in the config", ""},
		{"whole section is an alias", "ttl: 45m\nbase: &b {template: py313}\nplatinum: *b\n", "section was invalid (parse config: platinum must be written as a literal mapping under the top-level platinum: key", ""},
		{"root merge supplies platinum", "ttl: 45m\ndefaults: &d {platinum: {template: py313}}\n<<: *d\n", "section was invalid (parse config: platinum must be written as a literal mapping under the top-level platinum: key", ""},
		{"aliased key names platinum", "ttl: 45m\nx-name: &k platinum\n*k : {template: py313}\n", "section was invalid (parse config: platinum must be written as a literal mapping under the top-level platinum: key", ""},
		{"unknown key aliasing another section", "ttl: &t 45m\nplatinum: {template: py313, x-note: *t}\n", "section was invalid (parse config: platinum: the value at line 2 references a node outside the platinum section", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, path := readPlatinumTestConfig(t, tc.source)
			if file.Platinum == nil {
				t.Fatalf("the platinum section was not decoded from:\n%s", tc.source)
			}
			out, err := yaml.Marshal(file)
			if err != nil {
				t.Fatal(err)
			}
			var warning strings.Builder
			warnUnwrittenPlatinumSection(&warning, file)
			if tc.kept != "" {
				if !strings.Contains(string(out), "platinum:") || !strings.Contains(string(out), tc.kept) || warning.Len() != 0 {
					t.Fatalf("valid literal section not kept (warning %q):\n%s", warning.String(), out)
				}
			} else if strings.Contains(string(out), "platinum") || !strings.Contains(warning.String(), tc.warning) || !strings.Contains(warning.String(), "was not written; set it again") {
				t.Fatalf("section written or warning %q missing %q:\n%s", warning.String(), tc.warning, out)
			}
			if err := os.WriteFile(path, out, 0o600); err != nil {
				t.Fatal(err)
			}
			again, err := readFileConfig(path)
			if err != nil || again.TTL != "45m" {
				t.Fatalf("rewritten config does not load: err=%v ttl=%q\n%s", err, again.TTL, out)
			}
		})
	}
}

func TestPlatinumRewriteNeverCopiesOutsideData(t *testing.T) {
	for _, tc := range []struct{ name, source string }{
		{"alias to the document root", "&root\nttl: 45m\nbroker: {url: https://broker.example.test, token: OLD-BROKER-TOKEN, adminToken: OLD-ADMIN-TOKEN}\nplatinum: {cpu: abc, up: *root}\n"},
		{"field aliasing another section", "ttl: 45m\nbroker: &b {url: https://broker.example.test, token: OLD-BROKER-TOKEN}\nplatinum: {cpu: *b}\n"},
		{"valid field aliasing a credential", "ttl: 45m\nbroker: {url: https://broker.example.test, token: &tok OLD-BROKER-TOKEN}\nplatinum: {template: *tok}\n"},
		{"merge key from another section", "ttl: 45m\nbroker: &b {token: OLD-BROKER-TOKEN, cpu: abc}\nplatinum: {<<: *b, template: py313}\n"},
		{"alias as a key", "ttl: 45m\nx-note: &k OLD-SECRET-KEY\nplatinum: {*k : 1, cpu: abc}\n"},
		{"the whole section is an alias", "ttl: 45m\nbroker: &b {token: OLD-BROKER-TOKEN, cpu: abc}\nplatinum: *b\n"},
		{"root merge carrying the broker", "ttl: 45m\nshared: &s {broker: {url: https://broker.example.test, token: OLD-BROKER-TOKEN}, platinum: {cpu: abc}}\n<<: *s\n"},
		{"aliased platinum key", "ttl: 45m\nbroker: &b {url: https://broker.example.test, token: OLD-BROKER-TOKEN, cpu: abc}\nx-name: &k platinum\n*k : *b\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, path := readPlatinumTestConfig(t, tc.source)
			for round := 1; round <= 2; round++ {
				if file.Broker != nil {
					file.Broker.Token, file.Broker.AdminToken = "NEW-BROKER-TOKEN", "NEW-ADMIN-TOKEN"
				}
				out, err := yaml.Marshal(file)
				if err != nil {
					t.Fatalf("rewrite %d: %v", round, err)
				}
				if strings.Contains(string(out), "OLD-") {
					t.Fatalf("rewrite %d kept outside data:\n%s", round, out)
				}
				if err := os.WriteFile(path, out, 0o600); err != nil {
					t.Fatal(err)
				}
				if file, err = readFileConfig(path); err != nil || file.TTL != "45m" {
					t.Fatalf("rewrite %d does not load: err=%v\n%s", round, err, out)
				}
			}
		})
	}
}

func TestPlatinumRewriteWarningNeverQuotesConfigValues(t *testing.T) {
	const secret = "Zq7xV9lM2kP4wD8r"
	source := "ttl: 45m\nbroker: {url: https://broker.example.test, token: &tok " + secret + "}\nplatinum: {cpu: *tok}\n"
	path := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("CRABBOX_CONFIG", path)
	for name, write := range map[string]func(io.Writer) error{
		// azure login writes the loaded config with writeUserFileConfig after its az and Entra checks.
		"azure login writer": func(w io.Writer) error {
			file, err := readFileConfig(path)
			if err != nil {
				return err
			}
			_, err = writeUserFileConfig(file, w)
			return err
		},
		"broker login writer": func(w io.Writer) error {
			_, _, err := writeBrokerLogin("https://broker.example.test", "new-broker-token", "aws", BrokerModeManaged, w)
			return err
		},
	} {
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		var warning strings.Builder
		if err := write(&warning); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(warning.String(), "platinum.cpu must be set in the platinum section, not referenced from elsewhere in the config (line 3)") {
			t.Fatalf("%s: warning %q", name, warning.String())
		}
		for i := 0; i+4 <= len(secret); i++ {
			if strings.Contains(warning.String(), secret[i:i+4]) {
				t.Fatalf("%s quoted %q from a config value: %q", name, secret[i:i+4], warning.String())
			}
		}
	}
}

func TestPlatinumSettingsMustBeWrittenInTheSection(t *testing.T) {
	for _, tc := range []struct {
		name, source, wantErr, template, region string
	}{
		{"value aliasing another section", "broker: {url: https://broker.example.test, token: &tok OLD-TOKEN}\nplatinum: {template: *tok}\n", "platinum.template must be set in the platinum section, not referenced from elsewhere in the config (line 2)", "pt-base", ""},
		{"key aliasing another section", "x-name: &k template\nplatinum: {*k : py313}\n", "platinum: the key at line 2 references a node outside the platinum section", "pt-base", ""},
		{"merge from another section", "base: &b {template: OLD-TOKEN}\nplatinum: {<<: *b}\n", "platinum: the merge at line 2 brings settings in from elsewhere", "pt-base", ""},
		{"whole section aliasing another section", "base: &b {template: OLD-TOKEN}\nplatinum: *b\n", "platinum must be written as a literal mapping under the top-level platinum: key", "pt-base", ""},
		{"root merge", "x-defaults: &d {platinum: {template: OLD-TOKEN}}\n<<: *d\n", "platinum must be written as a literal mapping under the top-level platinum: key", "pt-base", ""},
		{"aliases inside the section", "platinum: {template: &t py313, region: *t}\n", "", "py313", "py313"},
		{"merge inside the section", "platinum: {x-defaults: &d {template: py313}, <<: *d}\n", "", "py313", ""},
		{"unknown key aliasing another section", "x-note: &n OLD-TOKEN\nplatinum: {template: py313, x-note: *n}\n", "platinum: the value at line 2 references a node outside the platinum section", "pt-base", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, _ := readPlatinumTestConfig(t, tc.source)
			cfg := baseConfig()
			if err := applyFileConfig(&cfg, file); err != nil {
				t.Fatal(err)
			}
			if tc.wantErr == "" {
				if cfg.Platinum.InputError != nil {
					t.Fatalf("rejected: %v", cfg.Platinum.InputError)
				}
			} else if cfg.Platinum.InputError == nil || !strings.Contains(cfg.Platinum.InputError.Error(), tc.wantErr) || ExitCodeForError(cfg.Platinum.InputError, 0) != 2 {
				t.Fatalf("error=%v, want %q", cfg.Platinum.InputError, tc.wantErr)
			}
			if cfg.Platinum.Template != tc.template || cfg.Platinum.Region != tc.region || strings.Contains(cfg.Platinum.Template+cfg.Platinum.Region, "OLD-") {
				t.Fatalf("applied template=%q region=%q, want %q %q", cfg.Platinum.Template, cfg.Platinum.Region, tc.template, tc.region)
			}
		})
	}
}

// TestPlatinumSectionDecodesOnlyASanitizedCopy spells keys every way YAML allows (tags including !!binary, quotes,
// escapes, aliases) and brings outside values in through merges, nested sequences and whole-section aliases. The
// section is decoded only from a copy whose outside references were replaced, so no spelling applies an outside
// value: each case fails Platinum with a value-free diagnostic, and nothing of the credential is applied or written.
func TestPlatinumSectionDecodesOnlyASanitizedCopy(t *testing.T) {
	const token = "Zq7xV9lM2kP4wD8r"
	head := "ttl: 45m\nbroker: {url: https://broker.example.test, token: &tok " + token + "}\nx-src: &src {template: *tok}\nx-key: &key template\n"
	for _, tc := range []struct{ name, tail, wantErr string }{
		{"binary-tagged key", "platinum: {!!binary dGVtcGxhdGU=: *tok}", "platinum.template must be set in the platinum section, not referenced from elsewhere in the config (line 5)"},
		{"str-tagged key", "platinum: {!!str region: *tok}", "platinum.region must be set in the platinum section"},
		{"double-quoted key with an escape", `platinum: {"work\x64ir": *tok}`, "platinum.workdir must be set in the platinum section"},
		{"single-quoted key", "platinum: {'baseUrl': *tok}", "platinum.baseUrl must be set in the platinum section"},
		{"block key with a tag", "platinum:\n  ? !!binary cmVnaW9u\n  : *tok", "platinum.region must be set in the platinum section"},
		{"key aliased from outside", "platinum: {*key : *tok}", "platinum: the key at line 5 references a node outside the platinum section"},
		{"key aliased from inside", "platinum: {x-name: &k template, *k : *tok}", "platinum.template must be set in the platinum section"},
		{"merge", "platinum: {<<: *src}", "platinum: the merge at line 5 brings settings in from elsewhere"},
		{"tagged merge", "platinum: {!!merge <<: *src}", "platinum: the merge at line 5 brings settings in from elsewhere"},
		{"merge sequence with an outside source", "platinum: {x-in: &in {cpu: 2}, <<: [*in, *src]}", "platinum: the merge at line 5 brings settings in from elsewhere"},
		{"inline merge holding an alias", "platinum: {<<: {template: *tok}}", "platinum.template must be set in the platinum section"},
		{"nested sequences", "platinum: {template: [[*tok]]}", "platinum: the value at line 5 references a node outside the platinum section"},
		{"unknown key", "platinum: {template: py313, x-note: [*tok]}", "platinum: the value at line 5 references a node outside the platinum section"},
		{"aliased whole section", "platinum: *src", "platinum must be written as a literal mapping under the top-level platinum: key"},
		{"tagged root key over an alias", "!!str platinum: *src", "platinum must be written as a literal mapping under the top-level platinum: key"},
		{"binary-tagged root key", "!!binary cGxhdGludW0=: {template: *tok}", "platinum.template must be set in the platinum section"},
		{"root merge", "x-root: &r {platinum: {template: *tok}}\n<<: *r", "platinum must be written as a literal mapping under the top-level platinum: key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, _ := readPlatinumTestConfig(t, head+tc.tail+"\n")
			if file.Platinum == nil {
				t.Fatal("the platinum section was not decoded")
			}
			cfg := baseConfig()
			if err := applyFileConfig(&cfg, file); err != nil {
				t.Fatal(err)
			}
			got := cfg.Platinum.InputError
			if got == nil || !strings.Contains(got.Error(), tc.wantErr) || ExitCodeForError(got, 0) != 2 {
				t.Fatalf("error=%v, want %q", got, tc.wantErr)
			}
			rewritten, err := yaml.Marshal(file)
			if err != nil {
				t.Fatal(err)
			}
			section, err := yaml.Marshal(file.Platinum.filePlatinumConfig)
			if err != nil {
				t.Fatal(err)
			}
			applied := fmt.Sprintf("%s|%s|%s|%s", cfg.Platinum.Template, cfg.Platinum.Region, cfg.Platinum.Workdir, cfg.Platinum.BaseURL)
			for i := 0; i+4 <= len(token); i++ {
				for where, text := range map[string]string{"diagnostic": got.Error(), "applied settings": applied, "decoded section": string(section)} {
					if strings.Contains(text, token[i:i+4]) {
						t.Fatalf("%s carried %q from the credential: %s", where, token[i:i+4], text)
					}
				}
			}
			if cfg.Platinum.Template != PlatinumConfigDefaultTemplate || cfg.Platinum.Region != "" || strings.Contains(string(rewritten), "platinum") {
				t.Fatalf("applied template=%q region=%q, rewrite:\n%s", cfg.Platinum.Template, cfg.Platinum.Region, rewritten)
			}
		})
	}
}

// TestEveryPlatinumSettingHasAScope keeps platinumSettingScopes complete: a new setting must be classified as access
// (checked by every Platinum command) or provisioning (checked only by run and warmup).
func TestEveryPlatinumSettingHasAScope(t *testing.T) {
	settings := platinumConfigSettings()
	if len(settings) != len(platinumSettingScopes) {
		t.Fatalf("%d settings, %d classified", len(settings), len(platinumSettingScopes))
	}
	for _, field := range settings {
		if _, ok := platinumSettingScopes[field.Name]; !ok {
			t.Fatalf("setting %s has no scope", field.Name)
		}
	}
	if platinumSettingScopes["BaseURL"] != platinumAccess {
		t.Fatal("the endpoint must be an access setting")
	}
}

// TestInvalidProvisioningSettingsNeverBlockAccessSettings: each setting applies on its own, so an invalid
// provisioning value in the environment or a config section is recorded as a provisioning error while the access
// settings (and the other valid settings) still apply.
func TestInvalidProvisioningSettingsNeverBlockAccessSettings(t *testing.T) {
	t.Run("environment", func(t *testing.T) {
		t.Setenv("CRABBOX_PLATINUM_BASE_URL", "https://platinum.example.test")
		t.Setenv("CRABBOX_PLATINUM_CPU", "oops")
		t.Setenv("CRABBOX_PLATINUM_DISK_GB", "40")
		cfg := baseConfig()
		if err := applyPlatinumEnvironmentConfig(&cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Platinum.InputError != nil || cfg.Platinum.ProvisioningInputError == nil || !strings.Contains(cfg.Platinum.ProvisioningInputError.Error(), "CRABBOX_PLATINUM_CPU") {
			t.Fatalf("access error=%v provisioning error=%v", cfg.Platinum.InputError, cfg.Platinum.ProvisioningInputError)
		}
		if cfg.Platinum.BaseURL != "https://platinum.example.test" || cfg.Platinum.DiskGB != 40 {
			t.Fatalf("baseUrl=%q diskGb=%d, want both applied", cfg.Platinum.BaseURL, cfg.Platinum.DiskGB)
		}
	})
	for _, tc := range []struct{ name, section, wantErr string }{
		{"type error", "{baseUrl: https://platinum.example.test, cpu: oops, diskGb: 40}", "platinum.cpu: expected a non-negative integer, found a string (line 1)"},
		{"negative value", "{baseUrl: https://platinum.example.test, cpu: -1, diskGb: 40}", "platinum cpu must be non-negative"},
		{"repeated key", "{baseUrl: https://platinum.example.test, cpu: 2, cpu: 4, diskGb: 40}", "platinum.cpu is set more than once (line 1)"},
		{"bad value from an inside merge", "{x-sizes: &s {cpu: oops}, <<: *s, baseUrl: https://platinum.example.test, diskGb: 40}", "platinum.cpu: a merge in the section (line 1) sets it to something other than a non-negative integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, _ := readPlatinumTestConfig(t, "platinum: "+tc.section+"\n")
			cfg := baseConfig()
			if err := applyFileConfig(&cfg, file); err != nil {
				t.Fatal(err)
			}
			if cfg.Platinum.InputError != nil || cfg.Platinum.ProvisioningInputError == nil || !strings.Contains(cfg.Platinum.ProvisioningInputError.Error(), tc.wantErr) {
				t.Fatalf("access error=%v provisioning error=%v, want %q", cfg.Platinum.InputError, cfg.Platinum.ProvisioningInputError, tc.wantErr)
			}
			if cfg.Platinum.BaseURL != "https://platinum.example.test" || cfg.Platinum.DiskGB != 40 || cfg.Platinum.CPU != 0 {
				t.Fatalf("baseUrl=%q diskGb=%d cpu=%d, want the valid settings applied and cpu left out", cfg.Platinum.BaseURL, cfg.Platinum.DiskGB, cfg.Platinum.CPU)
			}
		})
	}
	t.Run("a repeated unknown key is a provisioning error", func(t *testing.T) {
		file, _ := readPlatinumTestConfig(t, "platinum: {baseUrl: https://platinum.example.test, x-note: a, x-note: b}\n")
		cfg := baseConfig()
		if err := applyFileConfig(&cfg, file); err != nil {
			t.Fatal(err)
		}
		if cfg.Platinum.InputError != nil || cfg.Platinum.ProvisioningInputError == nil || !strings.Contains(cfg.Platinum.ProvisioningInputError.Error(), "the key at line 1 is repeated") || cfg.Platinum.BaseURL != "https://platinum.example.test" {
			t.Fatalf("access error=%v provisioning error=%v baseUrl=%q", cfg.Platinum.InputError, cfg.Platinum.ProvisioningInputError, cfg.Platinum.BaseURL)
		}
	})
	t.Run("a repeated endpoint stays an access error", func(t *testing.T) {
		file, _ := readPlatinumTestConfig(t, "platinum: {baseUrl: https://a.example.test, baseUrl: https://b.example.test}\n")
		cfg := baseConfig()
		if err := applyFileConfig(&cfg, file); err != nil {
			t.Fatal(err)
		}
		if cfg.Platinum.InputError == nil || !strings.Contains(cfg.Platinum.InputError.Error(), "platinum.baseUrl is set more than once") {
			t.Fatalf("access error=%v", cfg.Platinum.InputError)
		}
	})
	t.Run("an untrusted section stays an access error", func(t *testing.T) {
		file, _ := readPlatinumTestConfig(t, "x: &t 2\nplatinum: {cpu: *t}\n")
		cfg := baseConfig()
		if err := applyFileConfig(&cfg, file); err != nil {
			t.Fatal(err)
		}
		if cfg.Platinum.InputError == nil {
			t.Fatal("a section referencing outside nodes must fail every Platinum command")
		}
	})
}

// TestMergedSettingsAreProvisioningExceptTheEndpoint: the endpoint counts only as a direct key of the section, so a
// merge that supplies it is an access error; anything else a merge supplies, including a repeated key or a bad value
// inside merged content, at any depth, is a provisioning error, and the direct endpoint still applies.
func TestMergedSettingsAreProvisioningExceptTheEndpoint(t *testing.T) {
	const endpoint = "baseUrl: https://platinum.example.test"
	for _, tc := range []struct {
		name, section, wantErr string
		access                 bool
	}{
		{"repeated key in a merge", "{" + endpoint + ", <<: {cpu: 2, cpu: 4}}", "the merge at line 1 cannot be read", false},
		{"repeated key in a nested merge", "{" + endpoint + ", <<: {<<: {cpu: 2, cpu: 4}}}", "the merge at line 1 cannot be read", false},
		{"repeated key in an aliased inside merge", "{x-in: &s {cpu: 2, cpu: 4}, " + endpoint + ", <<: *s}", "the merge at line 1 cannot be read", false},
		{"bad type in a merge", "{" + endpoint + ", <<: {cpu: oops}}", "platinum.cpu: a merge in the section (line 1) sets it to something other than a non-negative integer", false},
		{"bad type in a merge sequence", "{" + endpoint + ", <<: [{diskGb: 1}, {cpu: [x]}]}", "platinum.cpu: a merge in the section", false},
		{"merge value that is not a mapping", "{" + endpoint + ", <<: 5}", "the merge at line 1 cannot be read", false},
		{"merge supplies the endpoint", "{<<: {baseUrl: https://other.example.test}}", "platinum.baseUrl must be written directly in the platinum section, not supplied by the merge at line 1", true},
		{"nested merge supplies the endpoint", "{template: py313, <<: {<<: {baseUrl: https://other.example.test}}}", "platinum.baseUrl must be written directly in the platinum section", true},
		{"merge repeats a direct endpoint", "{" + endpoint + ", <<: {baseUrl: https://other.example.test}}", "platinum.baseUrl must be written directly in the platinum section", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, _ := readPlatinumTestConfig(t, "platinum: "+tc.section+"\n")
			cfg := baseConfig()
			if err := applyFileConfig(&cfg, file); err != nil {
				t.Fatal(err)
			}
			got, other := cfg.Platinum.ProvisioningInputError, cfg.Platinum.InputError
			if tc.access {
				got, other = other, got
			}
			if got == nil || other != nil || !strings.Contains(got.Error(), tc.wantErr) || ExitCodeForError(got, 0) != 2 {
				t.Fatalf("error=%v (other scope %v), want %q", got, other, tc.wantErr)
			}
			if !tc.access && cfg.Platinum.BaseURL != "https://platinum.example.test" {
				t.Fatalf("a provisioning problem kept the direct endpoint from applying: baseUrl=%q", cfg.Platinum.BaseURL)
			}
		})
	}
}

// TestEndpointErrorsCountOnlyForSourcesThatMaySetIt: the endpoint's source grant is user, env and flag. From the
// repo config it is discarded, literal or merged, valid or not, with no error; from the trusted user config an
// invalid, repeated or merged endpoint is an access error.
func TestEndpointErrorsCountOnlyForSourcesThatMaySetIt(t *testing.T) {
	for _, tc := range []struct{ name, section, wantErr string }{
		{"merge supplies the endpoint", "{<<: {baseUrl: https://other.example.test}, cpu: 2}", "platinum.baseUrl must be written directly in the platinum section"},
		{"nested merge supplies the endpoint", "{<<: {<<: {baseUrl: https://other.example.test}}, cpu: 2}", "platinum.baseUrl must be written directly in the platinum section"},
		{"repeated endpoint", "{baseUrl: https://a.example.test, baseUrl: https://b.example.test, cpu: 2}", "platinum.baseUrl is set more than once"},
		{"endpoint of the wrong type", "{baseUrl: [https://a.example.test], cpu: 2}", "platinum.baseUrl: expected a string, found a sequence"},
		{"literal endpoint", "{baseUrl: https://other.example.test, cpu: 2}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, _ := readPlatinumTestConfig(t, "platinum: "+tc.section+"\n")
			repo := baseConfig()
			if err := applyFileConfigWithTrust(&repo, file, false); err != nil {
				t.Fatal(err)
			}
			if repo.Platinum.InputError != nil || repo.Platinum.ProvisioningInputError != nil || repo.Platinum.BaseURL != PlatinumConfigDefaultBaseURL || repo.Platinum.CPU != 2 {
				t.Fatalf("repo config: access error=%v provisioning error=%v baseUrl=%q cpu=%d, want the endpoint discarded silently and cpu applied", repo.Platinum.InputError, repo.Platinum.ProvisioningInputError, repo.Platinum.BaseURL, repo.Platinum.CPU)
			}
			user := baseConfig()
			if err := applyFileConfigWithTrust(&user, file, true); err != nil {
				t.Fatal(err)
			}
			if tc.wantErr == "" {
				if user.Platinum.InputError != nil || user.Platinum.BaseURL != "https://other.example.test" {
					t.Fatalf("user config: access error=%v baseUrl=%q", user.Platinum.InputError, user.Platinum.BaseURL)
				}
				return
			}
			if user.Platinum.InputError == nil || !strings.Contains(user.Platinum.InputError.Error(), tc.wantErr) {
				t.Fatalf("user config: access error=%v, want %q", user.Platinum.InputError, tc.wantErr)
			}
		})
	}
}

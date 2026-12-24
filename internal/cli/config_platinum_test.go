package cli

import (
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
	}{
		{"type", "{template: py313, cpu: abc}", "parse config: platinum.cpu: expected a non-negative integer, found a string (line 2); set platinum.cpu to a non-negative integer"},
		{"shape", "oops", "parse config: platinum: expected a mapping of Platinum settings, found a string (line 2)"},
		{"value", "{template: py313, cpu: -1}", "platinum cpu must be non-negative"},
		{"valid", "{template: py313, cpu: 2}", ""},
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
			} else if cfg.Platinum.InputError == nil || !strings.Contains(cfg.Platinum.InputError.Error(), tc.want) || ExitCodeForError(cfg.Platinum.InputError, 0) != 2 {
				t.Fatalf("deferred error=%v, want exit 2 %q", cfg.Platinum.InputError, tc.want)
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
	if cfg.Platinum.InputError == nil || !strings.Contains(cfg.Platinum.InputError.Error(), "platinum cpu must be non-negative") {
		t.Fatalf("a later valid or failing source replaced the first error: %v", cfg.Platinum.InputError)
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
		{"unknown key aliasing another section", "ttl: &t 45m\nplatinum: {template: py313, x-note: *t}\n", "section has a key that references a node outside the section", ""},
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
		if !strings.Contains(warning.String(), "platinum.cpu: expected a non-negative integer, found a string") {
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
		{"key aliasing another section", "x-name: &k template\nplatinum: {*k : py313}\n", "platinum.template must be set in the platinum section", "pt-base", ""},
		{"merge from another section", "base: &b {template: OLD-TOKEN}\nplatinum: {<<: *b}\n", "platinum: the merge at line 2 brings settings in from elsewhere", "pt-base", ""},
		{"whole section aliasing another section", "base: &b {template: OLD-TOKEN}\nplatinum: *b\n", "platinum must be written as a literal mapping under the top-level platinum: key", "pt-base", ""},
		{"root merge", "x-defaults: &d {platinum: {template: OLD-TOKEN}}\n<<: *d\n", "platinum must be written as a literal mapping under the top-level platinum: key", "pt-base", ""},
		{"aliases inside the section", "platinum: {template: &t py313, region: *t}\n", "", "py313", "py313"},
		{"merge inside the section", "platinum: {x-defaults: &d {template: py313}, <<: *d}\n", "", "py313", ""},
		{"unknown key aliasing another section", "x-note: &n OLD-TOKEN\nplatinum: {template: py313, x-note: *n}\n", "", "py313", ""},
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

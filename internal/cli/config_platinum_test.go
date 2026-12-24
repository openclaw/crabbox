package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPlatinumFileSectionDefersErrorsAndRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		name, section, want, rewritten string
	}{
		{"type", "{template: py313, cpu: abc}", "parse config: platinum.cpu: line 2: cannot unmarshal !!str `abc` into int", "cpu: abc"},
		{"shape", "oops", "parse config: platinum: line 2: cannot unmarshal !!str `oops`", "platinum: oops"},
		{"value", "{template: py313, cpu: -1}", "platinum cpu must be non-negative", "cpu: -1"},
		{"valid", "{template: py313, cpu: 2}", "", "cpu: 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "ttl: 45m\nplatinum: " + tc.section + "\nidleTimeout: 12m\n"
			var file fileConfig
			if err := yaml.Unmarshal([]byte(source), &file); err != nil {
				t.Fatalf("a platinum section stopped the file from decoding: %v", err)
			}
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
			out, err := yaml.Marshal(file)
			if err != nil {
				t.Fatal(err)
			}
			var again fileConfig
			if err := yaml.Unmarshal(out, &again); err != nil || again.Platinum == nil || !strings.Contains(string(out), tc.rewritten) {
				t.Fatalf("platinum section not preserved by a rewrite (err %v):\n%s", err, out)
			}
			if (again.Platinum.decodeErr != nil) != (file.Platinum.decodeErr != nil) {
				t.Fatalf("rewrite changed the decode outcome:\n%s", out)
			}
		})
	}
}

func TestPlatinumInputErrorKeepsTheFirstFailure(t *testing.T) {
	t.Setenv("CRABBOX_PLATINUM_CPU", "")
	t.Setenv("CRABBOX_PLATINUM_RAM_MB", "abc")
	var file fileConfig
	if err := yaml.Unmarshal([]byte("platinum: {cpu: -1}\n"), &file); err != nil {
		t.Fatal(err)
	}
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

func TestPlatinumRawSectionRewriteIsSelfContained(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
	}{
		{"alias to an anchor outside the section", "ttl: &duration 45m\nplatinum: {cpu: *duration}\n", "platinum.cpu:"},
		{"merge key from outside the section", "ttl: 45m\nbase: &base {cpu: abc}\nplatinum:\n  <<: *base\n  template: py313\n", "platinum.<<:"},
		{"alias inside the section", "ttl: 45m\nplatinum: {template: &t py313, region: *t, cpu: abc}\n", "platinum.cpu:"},
		{"recursive alias inside the section", "ttl: 45m\nplatinum: &p {cpu: abc, self: *p}\n", "platinum.cpu:"},
		{"recursive alias in a known field", "ttl: 45m\nplatinum: &p {cpu: *p}\n", "platinum.cpu:"},
		{"cycle through another section", "ttl: 45m\nother: &o {deep: &d {back: *o}}\nplatinum: {cpu: *d, keep: *o}\n", "platinum.cpu:"},
		{"cycle through the document root", "&root\nttl: 45m\nplatinum: {cpu: abc, up: *root}\n", "platinum.cpu:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var file fileConfig
			if err := yaml.Unmarshal([]byte(tc.source), &file); err != nil || file.Platinum == nil || file.Platinum.decodeErr == nil {
				t.Fatalf("decode: err=%v section=%#v", err, file.Platinum)
			}
			text := string(tc.source)
			for round := 1; round <= 2; round++ {
				out, err := yaml.Marshal(file)
				if err != nil {
					t.Fatalf("rewrite %d of\n%s\nfailed: %v", round, text, err)
				}
				var again fileConfig
				if err := yaml.Unmarshal(out, &again); err != nil {
					t.Fatalf("rewrite %d does not load: %v\n%s", round, err, out)
				}
				if again.TTL != "45m" || again.Platinum == nil || again.Platinum.decodeErr == nil || !strings.Contains(again.Platinum.decodeErr.Error(), tc.want) {
					t.Fatalf("after rewrite %d ttl=%q section=%#v, want the deferred %q\n%s", round, again.TTL, again.Platinum, tc.want, out)
				}
				file, text = again, string(out)
			}
		})
	}
}

func TestPlatinumRewriteNeverCopiesOutsideData(t *testing.T) {
	for _, tc := range []struct{ name, source string }{
		{"alias to the document root", "&root\nttl: 45m\nbroker: {url: https://broker.example.test, token: OLD-BROKER-TOKEN, adminToken: OLD-ADMIN-TOKEN}\nplatinum: {cpu: abc, up: *root}\n"},
		{"field aliasing another section", "ttl: 45m\nbroker: &b {url: https://broker.example.test, token: OLD-BROKER-TOKEN}\nplatinum: {cpu: *b}\n"},
		{"merge key from another section", "ttl: 45m\nbroker: &b {token: OLD-BROKER-TOKEN, cpu: abc}\nplatinum: {<<: *b, template: py313}\n"},
		{"alias as a key", "ttl: 45m\nx-note: &k OLD-SECRET-KEY\nplatinum: {*k : 1, cpu: abc}\n"},
		{"the whole section is an alias", "ttl: 45m\nbroker: &b {token: OLD-BROKER-TOKEN, cpu: abc}\nplatinum: *b\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
				t.Fatal(err)
			}
			file, err := readFileConfig(path)
			if err != nil || file.Platinum == nil || file.Platinum.decodeErr == nil {
				t.Fatalf("read: err=%v section=%#v", err, file.Platinum)
			}
			for round := 1; round <= 2; round++ {
				if file.Broker != nil {
					file.Broker.Token, file.Broker.AdminToken = "NEW-BROKER-TOKEN", "NEW-ADMIN-TOKEN"
				}
				out, err := yaml.Marshal(file)
				if err != nil {
					t.Fatalf("rewrite %d: %v", round, err)
				}
				if strings.Contains(string(out), "OLD-") {
					t.Fatalf("rewrite %d copied outside data into the file:\n%s", round, out)
				}
				if err := os.WriteFile(path, out, 0o600); err != nil {
					t.Fatal(err)
				}
				if file, err = readFileConfig(path); err != nil || file.TTL != "45m" {
					t.Fatalf("rewrite %d does not load: err=%v ttl=%q\n%s", round, err, file.TTL, out)
				}
				if file.Platinum == nil || file.Platinum.decodeErr == nil || !strings.Contains(file.Platinum.decodeErr.Error(), "platinum") {
					t.Fatalf("rewrite %d made the invalid section valid:\n%s", round, out)
				}
			}
		})
	}
}

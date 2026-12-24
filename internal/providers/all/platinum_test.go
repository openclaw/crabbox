package all

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

func TestPlatinumEnvironmentErrorsFailOnlyPlatinum(t *testing.T) {
	testutil.IsolateUserDirs(t)
	t.Chdir(t.TempDir())
	t.Setenv("CRABBOX_CONFIG", "")
	t.Setenv("CRABBOX_PROVIDER", "")
	for _, tc := range []struct{ value, want string }{
		{"-1", "CRABBOX_PLATINUM_CPU must be non-negative"},
		{"abc", "CRABBOX_PLATINUM_CPU must be an integer"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("CRABBOX_PLATINUM_CPU", tc.value)
			var out strings.Builder
			app := core.App{Stdout: &out, Stderr: &out}
			for _, provider := range []string{"local-container", "hetzner"} {
				out.Reset()
				if err := app.Run(t.Context(), []string{"config", "show", "--provider", provider, "--json"}); err != nil {
					t.Errorf("config show --provider %s with CRABBOX_PLATINUM_CPU=%s: %v\n%s", provider, tc.value, err, out.String())
				}
			}
			// cpu is a provisioning setting: config show reports it, and only run and warmup fail on it.
			out.Reset()
			if err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"}); err != nil || !strings.Contains(out.String(), `"provisioningInputError":"`+tc.want) {
				t.Errorf("config show --provider platinum with CRABBOX_PLATINUM_CPU=%s: err=%v, want provisioningInputError %q\n%s", tc.value, err, tc.want, out.String())
			}
			for _, args := range [][]string{
				{"run", "--provider", "platinum", "--no-sync", "--", "true"},
				{"warmup", "--provider", "platinum"},
			} {
				err := app.Run(t.Context(), args)
				if err == nil || !strings.Contains(err.Error(), tc.want) || core.ExitCodeForError(err, 0) != 2 {
					t.Errorf("%v with CRABBOX_PLATINUM_CPU=%s: err=%v, want exit 2 %q", args, tc.value, err, tc.want)
				}
			}
		})
	}
}

func TestPlatinumConfigFileErrorsFailOnlyPlatinum(t *testing.T) {
	for _, location := range []string{"user", "repo"} {
		for _, tc := range []struct {
			name, section, want string
			// provisioning: config show reports the error and only run fails; otherwise every Platinum command fails.
			provisioning bool
		}{
			{"value", "{cpu: -1}", "platinum cpu must be non-negative", true},
			{"type", "{template: py313, cpu: abc}", "platinum.cpu: expected a non-negative integer, found a string (line 3)", true},
			{"shape", "oops", "platinum: expected a mapping of Platinum settings, found a string (line 3)", false},
		} {
			t.Run(location+"/"+tc.name, func(t *testing.T) {
				testutil.IsolateUserDirs(t)
				repo := t.TempDir()
				if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
					t.Fatalf("git init: %v %s", err, out)
				}
				t.Chdir(repo)
				t.Setenv("CRABBOX_CONFIG", "")
				t.Setenv("CRABBOX_PROVIDER", "")
				path := filepath.Join(repo, ".crabbox.yaml")
				if location == "user" {
					dir, err := os.UserConfigDir()
					if err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(dir, "crabbox", "config.yaml")
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("ttl: 45m\nidleTimeout: 12m\nplatinum: "+tc.section+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				app := core.App{Stdout: &out, Stderr: &out}
				if err := app.Run(t.Context(), []string{"config", "show", "--provider", "local-container", "--json"}); err != nil {
					t.Fatalf("config show --provider local-container with platinum: %s in %s config: %v\n%s", tc.section, location, err, out.String())
				}
				var shown struct {
					TTL         string `json:"ttl"`
					IdleTimeout string `json:"idleTimeout"`
				}
				if err := json.Unmarshal([]byte(out.String()), &shown); err != nil || shown.TTL != "45m0s" || shown.IdleTimeout != "12m0s" {
					t.Fatalf("the rest of the %s config was not applied: %+v err=%v\n%s", location, shown, err, out.String())
				}
				out.Reset()
				err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"})
				if tc.provisioning {
					if err != nil || !strings.Contains(out.String(), `"provisioningInputError":"parse config: `+tc.want) && !strings.Contains(out.String(), `"provisioningInputError":"`+tc.want) {
						t.Fatalf("config show --provider platinum: err=%v, want provisioningInputError %q\n%s", err, tc.want, out.String())
					}
					err = app.Run(t.Context(), []string{"run", "--provider", "platinum", "--no-sync", "--", "true"})
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) || core.ExitCodeForError(err, 0) != 2 {
					t.Fatalf("Platinum command: err=%v, want exit 2 %q", err, tc.want)
				}
			})
		}
	}
}

func TestPlatinumConfigRewriteDropsAnInvalidSectionWithAWarning(t *testing.T) {
	testutil.IsolateUserDirs(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	t.Chdir(repo)
	t.Setenv("CRABBOX_CONFIG", "")
	t.Setenv("CRABBOX_PROVIDER", "")
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "crabbox", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("ttl: &duration 45m\nplatinum: {cpu: *duration}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	showTTL := func(step string) {
		t.Helper()
		out.Reset()
		if err := app.Run(t.Context(), []string{"config", "show", "--provider", "local-container", "--json"}); err != nil {
			data, _ := os.ReadFile(path)
			t.Fatalf("%s: config show --provider local-container: %v\nconfig:\n%s", step, err, data)
		}
		var shown struct {
			TTL string `json:"ttl"`
		}
		if err := json.Unmarshal([]byte(out.String()), &shown); err != nil || shown.TTL != "45m0s" {
			t.Fatalf("%s: ttl=%q err=%v\n%s", step, shown.TTL, err, out.String())
		}
	}
	showTTL("first load")
	out.Reset()
	if err := app.Run(t.Context(), []string{"config", "set-broker", "--url", "https://broker.example.test"}); err != nil {
		t.Fatalf("config set-broker: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "warning: platinum: section was invalid (parse config: platinum.cpu must be set in the platinum section") || !strings.Contains(out.String(), "was not written; set it again") {
		t.Fatalf("config set-broker dropped the invalid section without the warning:\n%s", out.String())
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "platinum") {
		t.Fatalf("the invalid section was written back:\n%s", data)
	}
	showTTL("load after set-broker")
	if err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"}); err != nil {
		t.Fatalf("Platinum after the invalid section was dropped: %v", err)
	}
}

func TestPlatinumDiagnosticsNeverQuoteConfigValues(t *testing.T) {
	const secret = "Zq7xV9lM2kP4wD8r"
	leaks := func(text string) string {
		for i := 0; i+4 <= len(secret); i++ {
			if strings.Contains(text, secret[i:i+4]) {
				return secret[i : i+4]
			}
		}
		return ""
	}
	for _, tc := range []struct{ name, platinum string }{
		{"field aliasing a token", "{cpu: *tok}"},
		{"sequence holding a token", "{template: [*tok]}"},
		{"whole section aliasing a token", "*tok"},
		{"merge of a token", "{<<: *tok}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			repo := t.TempDir()
			if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			t.Chdir(repo)
			t.Setenv("CRABBOX_CONFIG", "")
			t.Setenv("CRABBOX_PROVIDER", "")
			dir, err := os.UserConfigDir()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "crabbox", "config.yaml")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			source := "ttl: 45m\nbroker: {url: https://broker.example.test, token: &tok " + secret + "}\nplatinum: " + tc.platinum + "\n"
			for _, command := range []struct {
				args  []string
				stdin string
			}{
				{[]string{"config", "show", "--provider", "platinum", "--json"}, ""},
				{[]string{"run", "--provider", "platinum", "--no-sync", "--", "true"}, ""},
				{[]string{"config", "set-broker", "--url", "https://broker.example.test"}, ""},
				{[]string{"login", "--url", "http://127.0.0.1:9", "--token-stdin"}, "new-broker-token"},
				{[]string{"logout"}, ""},
			} {
				if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
					t.Fatal(err)
				}
				var out strings.Builder
				app := core.App{Stdin: strings.NewReader(command.stdin), Stdout: &out, Stderr: &out}
				err := app.Run(t.Context(), command.args)
				text := out.String()
				if err != nil {
					text += "\n" + err.Error()
				}
				if leaked := leaks(text); leaked != "" {
					t.Fatalf("%v printed %q from a config value:\n%s", command.args, leaked, text)
				}
				if !strings.Contains(text, "platinum") {
					t.Fatalf("%v gave no Platinum diagnostic or warning:\n%s", command.args, text)
				}
			}
		})
	}
}

func TestPlatinumCredentialReferencesNeverReachDisplayOrAPI(t *testing.T) {
	const brokerToken, adminToken = "Xk4Rq9Lw2Vz7Pt3B", "Hm6Ty1Nc8Js5Gd0F"
	leak := func(text string) string {
		for _, secret := range []string{brokerToken, adminToken} {
			for i := 0; i+4 <= len(secret); i++ {
				if strings.Contains(text, secret[i:i+4]) {
					return secret[i : i+4]
				}
			}
		}
		return ""
	}
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		if found := leak(string(body)); found != "" {
			t.Errorf("%s %s carried %q from a credential", r.Method, r.URL.Path, found)
		}
		http.Error(w, `{"error":"unexpected request","code":"unexpected"}`, http.StatusInternalServerError)
	}))
	defer api.Close()
	setup := func(t *testing.T, tail string) {
		t.Helper()
		testutil.IsolateUserDirs(t)
		repo := t.TempDir()
		if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		t.Chdir(repo)
		t.Setenv("CRABBOX_CONFIG", "")
		t.Setenv("CRABBOX_PROVIDER", "")
		t.Setenv("CRABBOX_PLATINUM_BASE_URL", api.URL)
		t.Setenv("PLATINUM_API_KEY", "pt_test_dummy_key")
		dir, err := os.UserConfigDir()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "crabbox", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		source := "ttl: 45m\nbroker: {url: https://broker.example.test, token: &tok " + brokerToken + ", adminToken: &adm " + adminToken + "}\n" +
			"x-src: &src {template: *tok, region: *adm}\nx-key: &key workdir\n" + tail + "\n"
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"template", "region", "workdir", "baseUrl"} {
		for _, alias := range []string{"*tok", "*adm"} {
			t.Run(field+"="+alias, func(t *testing.T) {
				setup(t, "platinum: {"+field+": "+alias+"}")
				for _, command := range []struct {
					args     []string
					platinum bool
				}{
					{[]string{"config", "show", "--provider", "local-container", "--json"}, false},
					{[]string{"config", "show", "--provider", "local-container"}, false},
					{[]string{"config", "show", "--provider", "platinum", "--json"}, true},
					{[]string{"config", "show", "--provider", "platinum"}, true},
					{[]string{"run", "--provider", "platinum", "--no-sync", "--", "true"}, true},
				} {
					before := requests.Load()
					var out strings.Builder
					err := (core.App{Stdout: &out, Stderr: &out}).Run(t.Context(), command.args)
					text := out.String()
					if err != nil {
						text += "\n" + err.Error()
					}
					if found := leak(text); found != "" {
						t.Fatalf("%v printed %q from a credential:\n%s", command.args, found, text)
					}
					if command.platinum != (err != nil) {
						t.Fatalf("%v err=%v, want an error only for Platinum commands", command.args, err)
					}
					if err != nil && (!strings.Contains(err.Error(), "platinum."+field+" must be set in the platinum section") || core.ExitCodeForError(err, 0) != 2) {
						t.Fatalf("%v err=%v, want the value-free Platinum diagnostic", command.args, err)
					}
					if requests.Load() != before {
						t.Fatalf("%v reached the Platinum API", command.args)
					}
				}
			})
		}
	}
	// Every key spelling and indirection: the sanitized copy never carries a credential, whichever field the
	// decoder would have matched, so each shape fails only Platinum, value-free, and reaches no API.
	for name, tail := range map[string]string{
		"binary-tagged key":             "platinum: {!!binary dGVtcGxhdGU=: *tok}",
		"str-tagged key":                "platinum: {!!str region: *adm}",
		"quoted key with an escape":     `platinum: {"base\x55rl": *tok}`,
		"single-quoted key":             "platinum: {'workdir': *adm}",
		"key aliased from outside":      "platinum: {*key : *tok}",
		"key aliased from inside":       "platinum: {x-name: &k template, *k : *adm}",
		"merge":                         "platinum: {<<: *src}",
		"tagged merge":                  "platinum: {!!merge <<: *src}",
		"merge sequence":                "platinum: {x-in: &in {cpu: 2}, <<: [*in, *src]}",
		"inline merge holding an alias": "platinum: {<<: {region: *tok}}",
		"nested sequences":              "platinum: {template: [[*adm]]}",
		"aliased whole section":         "platinum: *src",
		"tagged root key over an alias": "!!str platinum: *src",
		"binary-tagged root key":        "!!binary cGxhdGludW0=: {template: *tok}",
		"root merge":                    "x-root: &r {platinum: {template: *tok}}\n<<: *r",
	} {
		t.Run(name, func(t *testing.T) {
			setup(t, tail)
			for _, command := range []struct {
				args     []string
				platinum bool
			}{
				{[]string{"config", "show", "--provider", "local-container", "--json"}, false},
				{[]string{"config", "show", "--provider", "local-container"}, false},
				{[]string{"config", "show", "--provider", "platinum", "--json"}, true},
				{[]string{"config", "show", "--provider", "platinum"}, true},
				{[]string{"run", "--provider", "platinum", "--no-sync", "--", "true"}, true},
			} {
				before := requests.Load()
				var out strings.Builder
				err := (core.App{Stdout: &out, Stderr: &out}).Run(t.Context(), command.args)
				text := out.String()
				if err != nil {
					text += "\n" + err.Error()
				}
				if found := leak(text); found != "" {
					t.Fatalf("%v printed %q from a credential:\n%s", command.args, found, text)
				}
				if command.platinum != (err != nil) || err != nil && (!strings.Contains(err.Error(), "parse config: platinum") || core.ExitCodeForError(err, 0) != 2) {
					t.Fatalf("%v err=%v, want a value-free Platinum diagnostic only for Platinum commands", command.args, err)
				}
				if requests.Load() != before {
					t.Fatalf("%v reached the Platinum API", command.args)
				}
			}
		})
	}
	t.Run("aliases inside the section", func(t *testing.T) {
		setup(t, "platinum: {template: &t py313, region: *t}")
		var out strings.Builder
		if err := (core.App{Stdout: &out, Stderr: &out}).Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"}); err != nil {
			t.Fatalf("internal aliases rejected: %v", err)
		}
		if !strings.Contains(out.String(), `"template":"py313"`) || !strings.Contains(out.String(), `"region":"py313"`) {
			t.Fatalf("config show=%s", out.String())
		}
	})
}

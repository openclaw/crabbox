package all

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
			for _, args := range [][]string{
				{"config", "show", "--provider", "platinum", "--json"},
				{"run", "--provider", "platinum", "--no-sync", "--", "true"},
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
		for _, tc := range []struct{ name, section, want string }{
			{"value", "{cpu: -1}", "platinum cpu must be non-negative"},
			{"type", "{template: py313, cpu: abc}", "platinum.cpu: line 3: cannot unmarshal !!str `abc` into int"},
			{"shape", "oops", "platinum: line 3: cannot unmarshal !!str `oops`"},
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
				err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"})
				if err == nil || !strings.Contains(err.Error(), tc.want) || core.ExitCodeForError(err, 0) != 2 {
					t.Fatalf("config show --provider platinum: err=%v, want exit 2 %q", err, tc.want)
				}
			})
		}
	}
}

func TestPlatinumConfigRewriteKeepsAnInvalidSectionReadable(t *testing.T) {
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
	showTTL("load after set-broker")
	err = app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"})
	if err == nil || !strings.Contains(err.Error(), "platinum.cpu:") || !strings.Contains(err.Error(), "cannot unmarshal !!str `45m` into int") || core.ExitCodeForError(err, 0) != 2 {
		t.Fatalf("Platinum after the rewrite: err=%v, want the field-specific exit 2", err)
	}
}

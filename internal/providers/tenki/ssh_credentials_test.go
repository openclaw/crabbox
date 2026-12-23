package tenki

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestTenkiNativeCredentialPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		wantKey string
	}{
		{name: "stored", wantKey: "tk_test_stored"},
		{name: "API key overrides stored", env: map[string]string{"TENKI_API_KEY": "tk_test_api"}, wantKey: "tk_test_api"},
		{name: "auth token overrides API key", env: map[string]string{"TENKI_AUTH_TOKEN": "tk_test_auth", "TENKI_API_KEY": "tk_test_api"}, wantKey: "tk_test_auth"},
		{name: "empty auth preserves stored", env: map[string]string{"TENKI_AUTH_TOKEN": ""}, wantKey: "tk_test_stored"},
		{name: "empty auth allows API key", env: map[string]string{"TENKI_AUTH_TOKEN": "", "TENKI_API_KEY": "tk_test_api"}, wantKey: "tk_test_api"},
		{name: "whitespace auth allows API key", env: map[string]string{"TENKI_AUTH_TOKEN": " \t", "TENKI_API_KEY": "tk_test_api"}, wantKey: "tk_test_api"},
		{name: "empty API key preserves stored", env: map[string]string{"TENKI_API_KEY": ""}, wantKey: "tk_test_stored"},
		{name: "whitespace API key preserves stored", env: map[string]string{"TENKI_API_KEY": " \t"}, wantKey: "tk_test_stored"},
		{name: "Luxor API key overrides Tenki auth token", env: map[string]string{"LUXOR_API_KEY": "lx_test_api", "TENKI_AUTH_TOKEN": "tk_test_auth"}, wantKey: "lx_test_api"},
		{name: "Luxor auth token overrides Luxor API key", env: map[string]string{"LUXOR_AUTH_TOKEN": "lx_test_auth", "LUXOR_API_KEY": "lx_test_api"}, wantKey: "lx_test_auth"},
		{name: "blank Luxor values fall back to Tenki", env: map[string]string{"LUXOR_AUTH_TOKEN": " ", "LUXOR_API_KEY": "", "TENKI_API_KEY": "tk_test_api"}, wantKey: "tk_test_api"},
		{name: "invalid Luxor auth token is not skipped", env: map[string]string{"LUXOR_AUTH_TOKEN": "invalid_test_key", "TENKI_API_KEY": "tk_test_api"}},
		{name: "mining pool key is not a sandbox credential", env: map[string]string{"LUXOR_API_KEY": "invalid_test_key", "TENKI_API_KEY": "tk_test_api"}, wantKey: "tk_test_api"},
		{name: "retired Luxor prefix is ignored", env: map[string]string{"LUXORAI_API_KEY": "lx_test_retired"}, wantKey: "tk_test_stored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := tenkiCredentialTestHome(t)
			writeTenkiCredentialTestConfig(t, home, "config.yaml", "auth_token: tk_test_stored\n")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
			if tc.wantKey == "" {
				assertTenkiCredentialFailure(t, got, err, 3, "tk_test_stored", "tk_test_api", "invalid_test_key")
				return
			}
			if err != nil || got.key != tc.wantKey || got.endpoint == nil || got.endpoint.String() != tenkiProductionAPI {
				t.Fatalf("credential context: key=%q endpoint=%v err=%v", got.key, got.endpoint, err)
			}
		})
	}
}

func TestTenkiNativeCredentialConfigSelection(t *testing.T) {
	t.Run("native home ignores XDG", func(t *testing.T) {
		home := tenkiCredentialTestHome(t)
		writeTenkiCredentialTestConfig(t, home, "config.yaml", "auth_token: tk_test_native\napi_endpoint: https://native.example.test\n")
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if err := os.MkdirAll(filepath.Join(xdg, "tenki"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(xdg, "tenki", "config.yaml"), []byte("auth_token: tk_test_wrong_home\napi_endpoint: https://wrong.example.test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
		if err != nil || got.key != "tk_test_native" || got.endpoint == nil || got.endpoint.String() != "https://native.example.test" {
			t.Fatalf("native config not selected: key=%q endpoint=%v err=%v", got.key, got.endpoint, err)
		}
	})
	t.Run("custom basename", func(t *testing.T) {
		home := tenkiCredentialTestHome(t)
		writeTenkiCredentialTestConfig(t, home, "config.yaml", "auth_token: tk_test_default\n")
		writeTenkiCredentialTestConfig(t, home, "custom.yaml", "auth_token: tk_test_custom\napi_endpoint: https://custom.example.test/api\n")
		t.Setenv("TENKI_CONFIG_FILE", "custom.yaml")
		got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
		if err != nil || got.key != "tk_test_custom" || got.endpoint == nil || got.endpoint.String() != "https://custom.example.test/api" {
			t.Fatalf("custom config not selected: key=%q endpoint=%v err=%v", got.key, got.endpoint, err)
		}
	})
	t.Run("missing selected config does not fall back", func(t *testing.T) {
		home := tenkiCredentialTestHome(t)
		writeTenkiCredentialTestConfig(t, home, "config.yaml", "auth_token: tk_test_default\napi_endpoint: https://default.example.test\n")
		t.Setenv("TENKI_CONFIG_FILE", "missing.yaml")
		got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
		assertTenkiCredentialFailure(t, got, err, 3, "tk_test_default")
		t.Setenv("TENKI_API_KEY", "tk_test_environment")
		got, err = tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
		if err != nil || got.key != "tk_test_environment" || got.endpoint == nil || got.endpoint.String() != tenkiProductionAPI {
			t.Fatalf("missing custom config fell back: key=%q endpoint=%v err=%v", got.key, got.endpoint, err)
		}
	})
	t.Run("missing default config", func(t *testing.T) {
		tenkiCredentialTestHome(t)
		got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
		assertTenkiCredentialFailure(t, got, err, 3)
	})
	for _, name := range []string{".", "..", "/absolute.yaml", "nested/config.yaml", `nested\config.yaml`, "config\r.yaml", "config\n.yaml"} {
		t.Run("reject filename "+name, func(t *testing.T) {
			tenkiCredentialTestHome(t)
			t.Setenv("TENKI_CONFIG_FILE", name)
			t.Setenv("TENKI_API_KEY", "tk_test_environment")
			got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
			assertTenkiCredentialFailure(t, got, err, 2, "tk_test_environment")
		})
	}
}

func TestTenkiNativeCredentialMalformedConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{name: "invalid YAML", data: "auth_token: tk_test_malformed\nprivate_fixture: [unterminated\n"},
		{name: "wrong credential type", data: "auth_token: [tk_test_malformed]\n"},
		{name: "duplicate credential", data: "auth_token: tk_test_malformed\nauth_token: tk_test_other\n"},
		{name: "oversize", data: "auth_token: tk_test_malformed\n#" + strings.Repeat("x", 1<<20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := tenkiCredentialTestHome(t)
			writeTenkiCredentialTestConfig(t, home, "config.yaml", tc.data)
			t.Setenv("TENKI_API_KEY", "tk_test_environment")
			got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
			assertTenkiCredentialFailure(t, got, err, 2, "tk_test_malformed", "tk_test_environment", "private_fixture")
		})
	}
	t.Run("directory instead of config", func(t *testing.T) {
		home := tenkiCredentialTestHome(t)
		if err := os.MkdirAll(filepath.Join(home, ".config", "tenki", "config.yaml"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TENKI_API_KEY", "tk_test_environment")
		got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
		assertTenkiCredentialFailure(t, got, err, 2, "tk_test_environment")
	})
}

func TestTenkiNativeCredentialEndpointPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      map[string]string
		override string
		want     string
	}{
		{name: "stored endpoint", want: "https://stored.example.test"},
		{name: "environment endpoint", env: map[string]string{"TENKI_API_ENDPOINT": "https://environment.example.test"}, want: "https://environment.example.test"},
		{name: "empty environment preserves stored", env: map[string]string{"TENKI_API_ENDPOINT": ""}, want: "https://stored.example.test"},
		{name: "Luxor environment overrides Tenki", env: map[string]string{"LUXOR_API_ENDPOINT": "https://luxor.example.test", "TENKI_API_ENDPOINT": "https://environment.example.test"}, want: "https://luxor.example.test"},
		{name: "blank Luxor environment falls back to Tenki", env: map[string]string{"LUXOR_API_ENDPOINT": " ", "TENKI_API_ENDPOINT": "https://environment.example.test"}, want: "https://environment.example.test"},
		{name: "SDK API URL ignored", env: map[string]string{"TENKI_API_URL": "https://wrong.example.test"}, want: "https://stored.example.test"},
		{name: "explicit endpoint overrides both", env: map[string]string{"TENKI_API_ENDPOINT": "https://environment.example.test", "TENKI_API_URL": "https://wrong.example.test"}, override: "https://explicit.example.test/api/", want: "https://explicit.example.test/api/"},
		{name: "explicit endpoint overrides malformed environment", env: map[string]string{"TENKI_API_ENDPOINT": " "}, override: "https://explicit.example.test", want: "https://explicit.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := tenkiCredentialTestHome(t)
			writeTenkiCredentialTestConfig(t, home, "config.yaml", "auth_token: tk_test_stored\napi_endpoint: https://stored.example.test\n")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			got, err := tenkiNativeCredentialContext(core.Config{Tenki: core.TenkiConfig{Endpoint: tc.override}}, tenkiCurrentTestCLI)
			if err != nil || got.key != "tk_test_stored" || got.endpoint == nil || got.endpoint.String() != tc.want {
				t.Fatalf("endpoint precedence: key=%q endpoint=%v err=%v", got.key, got.endpoint, err)
			}
		})
	}
}

func TestTenkiNativeCredentialRejectsUnsafeEndpoints(t *testing.T) {
	for _, endpoint := range []string{
		"http://api.example.test", "//api.example.test", "https:///path", "https://",
		"https://private-user:private-password@api.example.test", "https://api.example.test?private_query=value",
		"https://api.example.test#private_fragment", "https://api.example.test/%zz",
	} {
		t.Run(endpoint, func(t *testing.T) {
			tenkiCredentialTestHome(t)
			t.Setenv("TENKI_API_KEY", "tk_test_environment")
			t.Setenv("TENKI_API_ENDPOINT", endpoint)
			got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
			assertTenkiCredentialFailure(t, got, err, 2, "tk_test_environment", "api.example.test", "private-user", "private-password", "private_query", "private_fragment")
		})
	}
}

func TestTenkiNativeCredentialRejectsInvalidKeysWithoutEcho(t *testing.T) {
	for _, key := range []string{"legacy-private-token", "tk_test_private token", "tk_test_private\r\nInjected: value"} {
		t.Run("invalid key", func(t *testing.T) {
			tenkiCredentialTestHome(t)
			t.Setenv("TENKI_API_KEY", key)
			got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
			assertTenkiCredentialFailure(t, got, err, 3, key, "private", "Injected")
		})
	}
}

func tenkiCredentialTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, name := range []string{
		"LUXOR_CONFIG_FILE", "LUXOR_AUTH_TOKEN", "LUXOR_API_KEY", "LUXOR_API_ENDPOINT", "LUXOR_API_URL",
		"LUXORAI_CONFIG_FILE", "LUXORAI_AUTH_TOKEN", "LUXORAI_API_KEY", "LUXORAI_API_ENDPOINT", "LUXORAI_API_URL",
		"TENKI_CONFIG_FILE", "TENKI_AUTH_TOKEN", "TENKI_API_KEY", "TENKI_API_ENDPOINT", "TENKI_API_URL", "XDG_CONFIG_HOME",
	} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func writeTenkiCredentialTestConfig(t *testing.T, home, name, data string) {
	t.Helper()
	writeTenkiCredentialTestConfigIn(t, home, "tenki", name, data)
}

func writeTenkiCredentialTestConfigIn(t *testing.T, home, dirName, name, data string) {
	t.Helper()
	dir := filepath.Join(home, ".config", dirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertTenkiCredentialFailure(t *testing.T, got tenkiCredentialContext, err error, code int, concealed ...string) {
	t.Helper()
	if err == nil || core.ExitCodeForError(err, 0) != code {
		t.Fatalf("want exit code %d; got %v", code, err)
	}
	if got.key != "" || got.endpoint != nil {
		t.Fatal("failure returned partial credential context")
	}
	for _, value := range concealed {
		if strings.Contains(err.Error(), value) {
			t.Fatal("error exposed credential or endpoint details")
		}
	}
}

func TestTenkiNativeCredentialConfigDirectory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		luxor   string
		marker  bool
		tenki   string
		wantKey string
	}{
		{name: "Luxor directory", luxor: "lx_test_luxor", wantKey: "lx_test_luxor"},
		{name: "Luxor preferred over legacy", luxor: "lx_test_luxor", tenki: "tk_test_legacy", wantKey: "lx_test_luxor"},
		{name: "legacy before migration", tenki: "tk_test_legacy", wantKey: "tk_test_legacy"},
		{name: "legacy while Luxor directory lacks config", luxor: "-", tenki: "tk_test_legacy", wantKey: "tk_test_legacy"},
		{name: "migrated Luxor logout ignores legacy", luxor: "-", marker: true, tenki: "tk_test_legacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := tenkiCredentialTestHome(t)
			if tc.luxor != "" {
				if err := os.MkdirAll(filepath.Join(home, ".config", "luxor"), 0o700); err != nil {
					t.Fatal(err)
				}
				if tc.luxor != "-" {
					writeTenkiCredentialTestConfigIn(t, home, "luxor", "config.yaml", "auth_token: "+tc.luxor+"\n")
				}
			}
			if tc.marker {
				writeTenkiCredentialTestConfigIn(t, home, "luxor", ".migrated-from-tenki", "")
			}
			if tc.tenki != "" {
				writeTenkiCredentialTestConfig(t, home, "config.yaml", "auth_token: "+tc.tenki+"\n")
			}
			got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
			if tc.wantKey == "" {
				assertTenkiCredentialFailure(t, got, err, 3, "tk_test_legacy")
				return
			}
			if err != nil || got.key != tc.wantKey {
				t.Fatalf("credential context: key=%q err=%v", got.key, err)
			}
		})
	}
}

func TestTenkiNativeCredentialLuxorConfigFile(t *testing.T) {
	home := tenkiCredentialTestHome(t)
	writeTenkiCredentialTestConfigIn(t, home, "luxor", "config.yaml", "auth_token: lx_test_default\n")
	writeTenkiCredentialTestConfigIn(t, home, "luxor", "luxor.yaml", "auth_token: lx_test_luxor_file\n")
	writeTenkiCredentialTestConfigIn(t, home, "luxor", "tenki.yaml", "auth_token: tk_test_tenki_file\n")
	t.Setenv("TENKI_CONFIG_FILE", "tenki.yaml")
	t.Setenv("LUXOR_CONFIG_FILE", "luxor.yaml")
	got, err := tenkiNativeCredentialContext(core.Config{}, tenkiCurrentTestCLI)
	if err != nil || got.key != "lx_test_luxor_file" {
		t.Fatalf("credential context: key=%q err=%v", got.key, err)
	}
}

var tenkiCurrentTestCLI = tenkiCLIGeneration{envPrefix: "LUXOR_", api: tenkiProductionAPI}

func TestTenkiCLIGenerationFor(t *testing.T) {
	for _, tc := range []struct{ stdout, stderr, prefix, api string }{
		{stdout: "tenki version v2.9.3\n", api: tenkiLegacyProductionAPI},
		{stdout: "v2.9.3\n", api: tenkiLegacyProductionAPI},
		{stderr: "2.9.3\r\n", api: tenkiLegacyProductionAPI},
		{stdout: "tenki v2.9.3 (wrapped)", api: tenkiLegacyProductionAPI},
		{stdout: "v2.29.0", prefix: "LUXOR_", api: tenkiProductionAPI},
		{stdout: "tenki version v1.40.0", api: tenkiLegacyProductionAPI},
		{stderr: "warning: wrapped\ntenki version v2.9.3\n", api: tenkiLegacyProductionAPI},
		{stdout: "tenki version v2.9.3\n", stderr: "luxor version v2.31.0 is available", api: tenkiLegacyProductionAPI},
		{stdout: "tenki version v2.10.0", prefix: "LUXORAI_", api: tenkiLegacyProductionAPI},
		{stdout: "luxor version v2.12.0", prefix: "LUXORAI_", api: tenkiProductionAPI},
		{stdout: "luxor version v2.13.0", prefix: "LUXOR_", api: tenkiProductionAPI},
		{stdout: "tenki version 2.29.0", prefix: "LUXOR_", api: tenkiProductionAPI},
		{stdout: "luxor version v3.0.0", prefix: "LUXOR_", api: tenkiProductionAPI},
		{stdout: "luxor version dev", prefix: "LUXOR_", api: tenkiProductionAPI},
	} {
		got, err := tenkiCLIGenerationFor(core.LocalCommandResult{Stdout: tc.stdout, Stderr: tc.stderr})
		if err != nil || got.envPrefix != tc.prefix || got.api != tc.api {
			t.Errorf("generation for %q/%q = %+v err=%v", tc.stdout, tc.stderr, got, err)
		}
	}
	for _, output := range []string{"", "wrapper 2.29.0", "luxor version unknown", "v2.31.0 is available", "10.2.9.3"} {
		if got, err := tenkiCLIGenerationFor(core.LocalCommandResult{Stdout: output}); err == nil {
			t.Errorf("unrecognized version %q accepted as %+v", output, got)
		}
	}
}

func TestTenkiMissingKeyNamesSettingTheCLIReads(t *testing.T) {
	for version, want := range map[string]string{"v2.9.0": "TENKI_API_KEY", "v2.11.0": "LUXORAI_API_KEY", "v2.29.0": "LUXOR_API_KEY"} {
		tenkiCredentialTestHome(t)
		cli, err := tenkiCLIGenerationFor(core.LocalCommandResult{Stdout: "tenki version " + version})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tenkiNativeCredentialContext(core.Config{}, cli); err == nil || !strings.HasSuffix(err.Error(), "set "+want) {
			t.Errorf("%s remedy = %v, want %s", version, err, want)
		}
	}
}

func TestTenkiCredentialContextFollowsExecutedCLI(t *testing.T) {
	const legacyKey, luxorKey = "tk_test_legacy", "lx_test_luxor"
	for _, tc := range []struct {
		name, cli, version string
		missing            string
		versionOnStderr    bool
		env                map[string]string
		wantKey, wantAPI   string
	}{
		{name: "explicit pre-rebrand tenki", cli: "tenki", version: "tenki version v2.9.0", wantKey: legacyKey, wantAPI: "https://legacy.example.test"},
		{name: "default keeps pre-rebrand tenki beside luxor", version: "tenki version v2.9.0", wantKey: legacyKey, wantAPI: "https://legacy.example.test"},
		{name: "default falls back to luxor", missing: "tenki", version: "luxor version v2.29.0", wantKey: luxorKey, wantAPI: "https://luxor.example.test"},
		{name: "wrapper reports its version on stderr", cli: "/opt/wrapper", version: "tenki version v2.9.0", versionOnStderr: true, wantKey: legacyKey, wantAPI: "https://legacy.example.test"},
		{name: "pre-rebrand tenki ignores Luxor environment", cli: "tenki", version: "tenki version v2.9.0", env: map[string]string{"LUXOR_API_KEY": "lx_test_env", "LUXORAI_API_KEY": "lx_test_env", "LUXOR_API_ENDPOINT": "https://wrong.example.test"}, wantKey: legacyKey, wantAPI: "https://legacy.example.test"},
		{name: "pre-rebrand empty endpoint selects its production", cli: "tenki", version: "tenki version v2.9.0", env: map[string]string{"TENKI_API_ENDPOINT": ""}, wantKey: legacyKey, wantAPI: tenkiLegacyProductionAPI},
		{name: "pre-rebrand empty auth token clears stored key", cli: "tenki", version: "tenki version v2.9.0", env: map[string]string{"TENKI_AUTH_TOKEN": ""}},
		{name: "Luxor CLI under the tenki name", cli: "tenki", version: "tenki version v2.29.0", wantKey: luxorKey, wantAPI: "https://luxor.example.test"},
		{name: "luxor", cli: "luxor", version: "luxor version v2.29.0", wantKey: luxorKey, wantAPI: "https://luxor.example.test"},
		{name: "first Luxor releases read LUXORAI", cli: "luxor", version: "luxor version v2.11.0", env: map[string]string{"LUXORAI_API_KEY": "lx_test_env", "LUXOR_API_KEY": "lx_test_wrong"}, wantKey: "lx_test_env", wantAPI: "https://luxor.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := tenkiCredentialTestHome(t)
			writeTenkiCredentialTestConfigIn(t, home, "tenki", "config.yaml", "auth_token: "+legacyKey+"\napi_endpoint: https://legacy.example.test\n")
			writeTenkiCredentialTestConfigIn(t, home, "luxor", "config.yaml", "auth_token: "+luxorKey+"\napi_endpoint: https://luxor.example.test\n")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			runner := &fakeRunner{run: func(req core.LocalCommandRequest) (core.LocalCommandResult, error) {
				if req.Name == tc.missing {
					return core.LocalCommandResult{ExitCode: 1}, &exec.Error{Name: req.Name, Err: exec.ErrNotFound}
				}
				if tc.versionOnStderr {
					return core.LocalCommandResult{Stderr: tc.version}, nil
				}
				return core.LocalCommandResult{Stdout: tc.version}, nil
			}}
			cfg := core.Config{Tenki: core.TenkiConfig{CLIPath: tc.cli}}
			backend := &tenkiBackend{cfg: cfg, rt: core.Runtime{Exec: runner}}
			got, err := backend.nativeCredentialContext(context.Background(), cfg)
			if tc.wantKey == "" {
				assertTenkiCredentialFailure(t, got, err, 3, legacyKey, luxorKey)
				return
			}
			if err != nil || got.key != tc.wantKey || got.endpoint.String() != tc.wantAPI {
				t.Fatalf("credential context: key=%q endpoint=%v err=%v", got.key, got.endpoint, err)
			}
		})
	}
}

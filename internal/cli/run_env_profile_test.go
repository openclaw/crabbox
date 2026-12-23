package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestParseEnvProfileRedactedLiveSecrets(t *testing.T) {
	got := parseEnvProfile([]byte(`
# comment
export OPENAI_API_KEY='sk-test'
PLAIN=value # trailing
HASH=abc#def
URL=https://example.test/callback#fragment
SPACED="hello world"
IGNORED=$(op read secret)
BAD-NAME=value
`))
	if got["OPENAI_API_KEY"] != "sk-test" {
		t.Fatalf("OPENAI_API_KEY=%q", got["OPENAI_API_KEY"])
	}
	if got["PLAIN"] != "value" {
		t.Fatalf("PLAIN=%q", got["PLAIN"])
	}
	if got["HASH"] != "abc#def" {
		t.Fatalf("HASH=%q", got["HASH"])
	}
	if got["URL"] != "https://example.test/callback#fragment" {
		t.Fatalf("URL=%q", got["URL"])
	}
	if got["SPACED"] != "hello world" {
		t.Fatalf("SPACED=%q", got["SPACED"])
	}
	if _, ok := got["IGNORED"]; ok {
		t.Fatal("command substitution must not be parsed")
	}
	if _, ok := got["BAD-NAME"]; ok {
		t.Fatal("invalid env name parsed")
	}
}

func TestFormatShellEnvFileQuotesValues(t *testing.T) {
	got := formatShellEnvFile(map[string]string{
		"API_TOKEN": "abc#def",
		"QUOTE":     "it's ok",
	})
	if !containsAll(got, "export API_TOKEN='abc#def'\n", "export QUOTE='it'\\''s ok'\n") {
		t.Fatalf("env file=%q", got)
	}
}

func TestFormatPlainEnvFileForWindowsProfileHandoff(t *testing.T) {
	got := formatPlainEnvFile(map[string]string{"API_TOKEN": "abc#def"})
	if got != "API_TOKEN=abc#def\n" {
		t.Fatalf("plain env file=%q", got)
	}
}

func TestWindowsRemoteUploadRunEnvProfileWritesUTF8BOMBytes(t *testing.T) {
	got := windowsRemoteUploadUTF8BOMFileCommand(`C:\crabbox\repo`, `.crabbox\env\run.env`)
	decoded := decodePowerShellCommand(t, got)
	for _, want := range []string{
		`Set-Location -LiteralPath 'C:\crabbox\repo'`,
		`$stdin = [Console]::OpenStandardInput()`,
		`$stdin.CopyTo($memory)`,
		`[byte[]](0xEF, 0xBB, 0xBF)`,
		`$fullPath = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($path)`,
		`[System.IO.File]::WriteAllBytes($fullPath, $out)`,
	} {
		if !strings.Contains(decoded, want) {
			t.Fatalf("windows env upload command missing %q in %q", want, decoded)
		}
	}
	if strings.Contains(decoded, "ReadToEnd()") || strings.Contains(decoded, "WriteAllText") {
		t.Fatalf("windows env upload command should preserve bytes, got %q", decoded)
	}
}

func TestRemoteProbeRunEnvProfileRedactsSecretValues(t *testing.T) {
	got := remoteProbeRunEnvProfileCommand("/work/repo", ".crabbox/env/live.env", []string{"OPENAI_API_KEY", "CI"})
	for _, want := range []string{
		".crabbox/env/live.env",
		"OPENAI_API_KEY",
		"secret=true",
		"%s=set",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("remote probe missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "sk-") {
		t.Fatalf("remote probe should not contain secret values: %q", got)
	}
}

func TestFormatRunEnvHelperSourcesProfileAndExecsCommand(t *testing.T) {
	got := formatRunEnvHelper(".crabbox/env/live.env")
	for _, want := range []string{
		"profile='.crabbox/env/live.env'",
		". \"$profile\"",
		"exec \"$@\"",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("env helper missing %q in %q", want, got)
		}
	}
}

func TestSafeEnvHelperNameRejectsPaths(t *testing.T) {
	if _, err := safeEnvHelperName("live"); err != nil {
		t.Fatalf("safe helper rejected: %v", err)
	}
	if _, err := safeEnvHelperName("../live"); err == nil {
		t.Fatal("path helper name accepted")
	}
}

func containsAll(s string, values ...string) bool {
	for _, value := range values {
		if !strings.Contains(s, value) {
			return false
		}
	}
	return true
}

func allowedEnvFromProfiles(allow []string, profileEnv map[string]string) map[string]string {
	out := allowedEnv(allow)
	for key, value := range profileEnv {
		if ValidShellEnvName(key) && envAllowed(key, allow) {
			out[key] = value
		}
	}
	return out
}

func TestAllowedEnvFromProfilesOnlyForAllowlist(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "ambient")
	t.Setenv("CI", "1")
	env := allowedEnvFromProfiles([]string{"OPENAI_API_KEY", "CI"}, map[string]string{
		"OPENAI_API_KEY": "profile",
		"UNLISTED":       "secret",
	})
	if env["OPENAI_API_KEY"] != "profile" {
		t.Fatalf("profile value should override ambient allowlisted value: %#v", env)
	}
	if env["CI"] != "1" {
		t.Fatalf("ambient allowlisted value missing: %#v", env)
	}
	if _, ok := env["UNLISTED"]; ok {
		t.Fatalf("unlisted profile secret forwarded: %#v", env)
	}
}

func TestIsRunExecutionMetadataEnvName(t *testing.T) {
	for _, name := range []string{"CRABBOX_LEASE_ID", "CRABBOX_RUN_ID", "CRABBOX_SLUG", "crabbox_run_id", "CrAbBoX_SlUg"} {
		if !IsRunExecutionMetadataEnvName(name) {
			t.Errorf("framework-owned name not recognized: %q", name)
		}
	}
	for _, name := range []string{"", "FOO", "CRABBOX_CUSTOM", "CRABBOX_RUN_ID_EXTRA", "PREFIX_CRABBOX_RUN_ID", "CRABBOX_SLUG_PREFIX", "CRABBOX_LEASE_ID_SUFFIX", " CRABBOX_RUN_ID", "CRABBOX_RUN_ID "} {
		if IsRunExecutionMetadataEnvName(name) {
			t.Errorf("nonreserved name treated as framework-owned: %q", name)
		}
	}
}

func TestRunExecutionMetadataOverridesForwardedValues(t *testing.T) {
	selection := runEnvSelection{
		Profile: map[string]string{
			"CRABBOX_LEASE_ID": "profile-lease",
			"crabbox_run_id":   "profile-run",
			"CRABBOX_SLUG":     "profile-slug",
			"PROFILE_VALUE":    "preserved",
		},
		Inline: map[string]string{
			"CRABBOX_LEASE_ID": "inline-lease",
			"crabbox_run_id":   "inline-run",
			"CRABBOX_SLUG":     "inline-slug",
			"INLINE_VALUE":     "preserved",
		},
		Effective: map[string]string{
			"CRABBOX_LEASE_ID": "effective-lease",
			"crabbox_run_id":   "effective-run",
			"CRABBOX_SLUG":     "effective-slug",
			"PROFILE_VALUE":    "preserved",
			"INLINE_VALUE":     "preserved",
		},
	}

	applyRunExecutionMetadata(&selection, " cbx_abcdef123456 ", " run_123456abcdef ", " blue-lobster ")

	want := map[string]string{
		runEnvLeaseID: "cbx_abcdef123456",
		runEnvRunID:   "run_123456abcdef",
		runEnvSlug:    "blue-lobster",
	}
	for name, value := range want {
		if selection.Inline[name] != value || selection.Effective[name] != value {
			t.Fatalf("reserved %s did not win: inline=%#v effective=%#v", name, selection.Inline, selection.Effective)
		}
	}
	for name := range selection.Profile {
		for _, reserved := range reservedRunEnvNames {
			if strings.EqualFold(name, reserved) {
				t.Fatalf("profile retained reserved name %q: %#v", name, selection.Profile)
			}
		}
	}
	for _, values := range []map[string]string{selection.Inline, selection.Effective} {
		if _, found := values["crabbox_run_id"]; found {
			t.Fatalf("case-insensitive override survived: %#v", values)
		}
	}
	if selection.Profile["PROFILE_VALUE"] != "preserved" || selection.Inline["INLINE_VALUE"] != "preserved" {
		t.Fatalf("unrelated environment changed: %#v", selection)
	}
}

func TestExternalDesktopPasswordNeverEntersRunEnvironmentForAnyTarget(t *testing.T) {
	t.Setenv("SCREEN_SHARING_PASSWORD", "operator-secret")
	t.Setenv("SCREEN_SAFE_VALUE", "preserved")
	for _, targetOS := range []string{targetLinux, targetMacOS, targetWindows} {
		t.Run(targetOS, func(t *testing.T) {
			profile := map[string]string{
				"SCREEN_SHARING_PASSWORD": "profile-secret",
				"SCREEN_SAFE_VALUE":       "profile-safe",
			}
			selection := runEnvSelection{
				Profile:   allowedProfileEnv([]string{"SCREEN_*"}, profile),
				Inline:    allowedEnvWithoutProfileKeys([]string{"SCREEN_*"}, profile),
				Effective: allowedEnvFromProfiles([]string{"SCREEN_*"}, profile),
			}
			selection.Inline["SCREEN_SHARING_PASSWORD"] = "expanded-secret"
			selection.Effective["SCREEN_SHARING_PASSWORD"] = "expanded-secret"
			cfg := Config{Provider: "external", TargetOS: targetOS}
			cfg.External.Connection.Desktop.PasswordEnv = "SCREEN_SHARING_PASSWORD"
			selection.remove(externalDesktopChildEnvDenylist(cfg, cfg.TargetOS)...)
			for name, values := range map[string]map[string]string{"profile": selection.Profile, "inline": selection.Inline, "effective": selection.Effective} {
				if _, found := values["SCREEN_SHARING_PASSWORD"]; found {
					t.Fatalf("%s environment retained desktop password: %#v", name, values)
				}
			}
			if selection.Effective["SCREEN_SAFE_VALUE"] != "profile-safe" {
				t.Fatalf("unrelated allowed environment lost: %#v", selection.Effective)
			}
		})
	}
}

func TestTrustedExternalDesktopPasswordStaysLocalAfterProviderSwitch(t *testing.T) {
	t.Setenv("OPERATOR_ARD_PASSWORD", "operator-secret")
	t.Setenv("SAFE_REMOTE_VALUE", "preserved")
	cfg := Config{
		Provider: "aws",
		TargetOS: targetLinux,
		EnvAllow: []string{"OPERATOR_ARD_PASSWORD", "SAFE_REMOTE_VALUE"},
	}
	cfg.External.Connection.Desktop.PasswordEnv = "OPERATOR_ARD_PASSWORD"
	cfg.credentialProvenance.externalDesktopEnv = credentialSourceTrustedFile

	values := allowedRemoteEnv(cfg)
	if _, found := values["OPERATOR_ARD_PASSWORD"]; found {
		t.Fatalf("provider switch forwarded trusted desktop password: %#v", values)
	}
	if values["SAFE_REMOTE_VALUE"] != "preserved" {
		t.Fatalf("provider switch removed unrelated value: %#v", values)
	}
}

func TestResolvedTargetPasswordStaysOutOfRunAndCacheEnvironment(t *testing.T) {
	t.Setenv("ROUTED_SCREEN_PASSWORD", "operator-secret")
	t.Setenv("SAFE_REMOTE_VALUE", "preserved")
	cfg := Config{EnvAllow: []string{"ROUTED_SCREEN_PASSWORD", "SAFE_REMOTE_VALUE"}}
	selection := runEnvSelection{
		Profile:   allowedEnv(cfg.EnvAllow),
		Inline:    allowedEnv(cfg.EnvAllow),
		Effective: allowedEnv(cfg.EnvAllow),
	}
	target := SSHTarget{ChildEnvDenylist: []string{"ROUTED_SCREEN_PASSWORD"}}
	selection.remove(target.ChildEnvDenylist...)
	for name, values := range map[string]map[string]string{"profile": selection.Profile, "inline": selection.Inline, "effective": selection.Effective} {
		if _, ok := values["ROUTED_SCREEN_PASSWORD"]; ok {
			t.Fatalf("%s retained resolved credential: %#v", name, values)
		}
	}
	values := allowedRemoteEnvForTarget(cfg, target)
	if _, ok := values["ROUTED_SCREEN_PASSWORD"]; ok || values["SAFE_REMOTE_VALUE"] != "preserved" {
		t.Fatalf("resolved cache environment=%#v", values)
	}
}

func TestPlainRunRejectsSelectedCredentialPlaceholder(t *testing.T) {
	probe := setupProbeAdmission(t, nil)
	isolateRunTestUserDirs(t, t.TempDir())
	const placeholder = "oc-sent-v2.synthetic_fixture.end"
	t.Setenv("TEST_JOB_KEY", placeholder)
	t.Setenv("TEST_JOB_LABEL", "oc-sent-v2.ordinary.text.end")
	t.Setenv("UNSELECTED_KEY", placeholder)
	var output bytes.Buffer
	app := App{Stdout: &output, Stderr: &output}
	args := []string{"run", "--provider", probe.Spec().Name, "--no-sync", "--no-hydrate", "--allow-env", "TEST_JOB_*", "--", "true"}
	err := app.Run(t.Context(), args)
	assertExitCode(t, err, 2)
	if !strings.Contains(err.Error(), "TEST_JOB_KEY") || !strings.Contains(err.Error(), "crabbox egress run") || strings.Contains(output.String()+err.Error(), placeholder) {
		t.Fatal("expected a name-only error directing the caller to protected egress")
	}
	if len(probe.admissions) != 0 || probe.configured != 0 || probe.ran != 0 {
		t.Fatal("plain run reached the provider with a protected placeholder")
	}
	t.Setenv("TEST_JOB_KEY", "ordinary")
	if err := app.Run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	if env := probe.execution.req.Env; env["TEST_JOB_KEY"] != "ordinary" || env["TEST_JOB_LABEL"] != "oc-sent-v2.ordinary.text.end" {
		t.Fatal("plain run did not forward ordinary selected values")
	}
}

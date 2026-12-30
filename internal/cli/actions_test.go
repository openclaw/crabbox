package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type exitCodeSelectionAsError struct{ code int }

func (e exitCodeSelectionAsError) Error() string { return "adapted public exit" }

func (e exitCodeSelectionAsError) As(target any) bool {
	public, ok := target.(*ExitError)
	if ok {
		*public = ExitError{Code: e.code, Message: e.Error()}
	}
	return ok
}

// Preserve the behavior characterized before moving the selector to its shared owner.
func TestExitCodeForErrorCompatibility(t *testing.T) {
	public := ExitError{Code: 69, Message: "typed public exit"}
	zero := ExitError{Code: 0, Message: "zero public exit"}
	signed := ExitError{Code: -1, Message: "signed public exit"}
	ordinary := errors.New("ordinary error")
	var nilPublic *ExitError
	for _, tc := range []struct {
		name           string
		err            error
		fallback, want int
	}{
		{name: "nil with zero fallback", fallback: 0, want: 0},
		{name: "nil with nonzero fallback", fallback: 7, want: 7},
		{name: "ordinary error", err: ordinary, fallback: 7, want: 7},
		{name: "signed fallback", err: ordinary, fallback: -9, want: -9},
		{name: "nonzero value", err: public, fallback: 1, want: 69},
		{name: "signed value", err: signed, fallback: 1, want: -1},
		{name: "zero value", err: zero, fallback: 7, want: 7},
		{name: "zero value with zero fallback", err: zero, fallback: 0, want: 0},
		{name: "wrapped value", err: fmt.Errorf("wrapped: %w", public), fallback: 1, want: 69},
		{name: "wrapped zero value", err: fmt.Errorf("wrapped: %w", zero), fallback: 7, want: 7},
		{name: "pointer is not a value target", err: &public, fallback: 7, want: 7},
		{name: "wrapped pointer is not a value target", err: fmt.Errorf("wrapped: %w", &public), fallback: 7, want: 7},
		{name: "typed nil pointer", err: nilPublic, fallback: 7, want: 7},
		{name: "custom As", err: exitCodeSelectionAsError{code: 69}, fallback: 1, want: 69},
		{name: "wrapped custom As", err: fmt.Errorf("wrapped: %w", exitCodeSelectionAsError{code: 69}), fallback: 1, want: 69},
		{name: "zero custom As", err: exitCodeSelectionAsError{}, fallback: 7, want: 7},
		{name: "joined first public value", err: errors.Join(ExitError{Code: 23}, public), fallback: 1, want: 23},
		{name: "joined first zero does not search later values", err: errors.Join(zero, public), fallback: 7, want: 7},
		{name: "joined ordinary then public value", err: errors.Join(ordinary, public), fallback: 1, want: 69},
		{name: "joined signed first value", err: errors.Join(signed, public), fallback: 1, want: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExitCodeForError(tc.err, tc.fallback); got != tc.want {
				t.Fatalf("ExitCodeForError fallback=%d: got %d, want %d", tc.fallback, got, tc.want)
			}
		})
	}
}

func TestParseGitHubRepo(t *testing.T) {
	tests := map[string]string{
		"openclaw/crabbox":                         "openclaw/crabbox",
		"https://github.com/openclaw/crabbox.git":  "openclaw/crabbox",
		"git@github.com:openclaw/crabbox.git":      "openclaw/crabbox",
		"ssh://git@github.com/openclaw/crabbox":    "openclaw/crabbox",
		"https://github.com/openclaw/crabbox/pull": "openclaw/crabbox",
	}
	for input, want := range tests {
		got, err := parseGitHubRepo(input)
		if err != nil {
			t.Fatalf("parseGitHubRepo(%q): %v", input, err)
		}
		if got.Slug() != want {
			t.Fatalf("parseGitHubRepo(%q)=%q want %q", input, got.Slug(), want)
		}
	}
}

func TestExternalGHChildrenScrubDesktopPasswordAcrossTargets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell gh fixture")
	}
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "${TEST_ARD_PASSWORD+x}" = x ]; then echo leaked >&2; exit 89; fi
if [ "$GH_TOKEN" != github-token ]; then echo missing-token >&2; exit 90; fi
if [ "$GH_CONFIG_DIR" != gh-config ]; then echo missing-config >&2; exit 91; fi
if [ "$CRABBOX_TEST_KEEP" != preserved ]; then echo missing-unrelated >&2; exit 92; fi
printf '[]'
`
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_ARD_PASSWORD", "must-not-reach-gh")
	t.Setenv("GH_TOKEN", "github-token")
	t.Setenv("GH_CONFIG_DIR", "gh-config")
	t.Setenv("CRABBOX_TEST_KEEP", "preserved")

	for _, target := range []struct {
		name        string
		targetOS    string
		windowsMode string
	}{
		{name: "Linux", targetOS: targetLinux},
		{name: "native Windows", targetOS: targetWindows, windowsMode: windowsModeNormal},
	} {
		t.Run(target.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Provider = "external"
			cfg.TargetOS = target.targetOS
			cfg.WindowsMode = target.windowsMode
			cfg.External.Connection.Desktop.PasswordEnv = "TEST_ARD_PASSWORD"
			resolvedTarget := targetWithConfigDefaults(SSHTarget{
				TargetOS:    target.targetOS,
				WindowsMode: target.windowsMode,
			}, cfg)
			if len(resolvedTarget.ChildEnvDenylist) != 1 || resolvedTarget.ChildEnvDenylist[0] != "TEST_ARD_PASSWORD" {
				t.Fatalf("child environment denylist=%v", resolvedTarget.ChildEnvDenylist)
			}
			out, err := ghOutputWithChildEnvironment(context.Background(), "", resolvedTarget.ChildEnvDenylist, "version")
			if err != nil {
				t.Fatal(err)
			}
			if out != "[]" {
				t.Fatalf("gh output=%q", out)
			}
			if _, err := externalRunnerGitHubRuns(context.Background(), cfg, GitHubRepo{Owner: "example-org", Name: "my-app"}, "hydrate.yml", "main"); err != nil {
				t.Fatalf("pool gh child: %v", err)
			}
		})
	}
}

func TestUntrustedExternalPasswordEnvCannotStripGitHubAuth(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell gh fixture")
	}
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	script := "#!/bin/sh\n[ \"$GH_TOKEN\" = github-token ] || exit 89\nprintf '[]'\n"
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "github-token")

	cfg := Config{Provider: "external", TargetOS: targetLinux}
	cfg.External.Connection.Desktop.PasswordEnv = "GH_TOKEN"
	cfg.credentialProvenance.externalDesktopEnv = credentialSourceRepository
	denied := externalDesktopChildEnvDenylist(cfg, cfg.TargetOS)
	if len(denied) != 0 {
		t.Fatalf("untrusted desktop environment entered denylist: %v", denied)
	}
	out, err := ghOutputWithChildEnvironment(context.Background(), "", denied, "workflow", "run", "ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if out != "[]" {
		t.Fatalf("gh output=%q", out)
	}
}

func TestActionsHydrateFieldsIncludesExpectedJob(t *testing.T) {
	got := strings.Join(actionsHydrateFields("cbx_123", "crabbox-cbx-123", "hydrate", 90, []string{"extra=value"}), "\n")
	for _, want := range []string{
		"crabbox_id=cbx_123",
		"crabbox_runner_label=crabbox-cbx-123",
		"crabbox_keep_alive_minutes=90",
		"crabbox_job=hydrate",
		"extra=value",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("hydrate fields missing %q in %q", want, got)
		}
	}
}

func TestActionsHydrateFieldsOmitsEmptyJobForOldWorkflows(t *testing.T) {
	got := strings.Join(actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 90, nil), "\n")
	if strings.Contains(got, "crabbox_job=") {
		t.Fatalf("hydrate fields should not send undeclared job input to older workflows: %q", got)
	}
}

func TestMergeWorkflowInputFieldsLetsFlagsOverrideConfig(t *testing.T) {
	got := mergeWorkflowInputFields(
		[]string{"crabbox_docker_cache=false", "crabbox_prepare_images=1"},
		[]string{"crabbox_docker_cache=true", "custom=value"},
	)
	want := []string{"crabbox_docker_cache=true", "crabbox_prepare_images=1", "custom=value"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("fields=%#v want %#v", got, want)
	}
}

func TestFilterWorkflowInputsDropsUndeclaredOptionalInputs(t *testing.T) {
	fields := actionsHydrateFields("cbx_123", "crabbox-cbx-123", "hydrate", 90, []string{"custom=value"})
	filtered, dropped := filterWorkflowInputs(fields, map[string]bool{
		"crabbox_id":                 true,
		"crabbox_runner_label":       true,
		"crabbox_keep_alive_minutes": true,
	})
	joined := strings.Join(filtered, "\n")
	if strings.Contains(joined, "crabbox_job=") || strings.Contains(joined, "custom=value") {
		t.Fatalf("unexpected undeclared fields kept: %q", joined)
	}
	if len(dropped) != 2 || !workflowFieldsContain(dropped, "crabbox_job") {
		t.Fatalf("unexpected dropped fields: %v", dropped)
	}
}

func TestParseWorkflowDispatchInputs(t *testing.T) {
	data := []byte(`name: Crabbox
on:
  workflow_dispatch:
    inputs:
      crabbox_id:
        required: true
      crabbox_runner_label:
        required: true
      crabbox_keep_alive_minutes:
        required: false
      suite:
        required: false
        default: smoke
      token:
        required: true
`)
	inputs, ok, err := parseWorkflowDispatchInputs(data)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !inputs["crabbox_id"] || !inputs["crabbox_runner_label"] || !inputs["crabbox_keep_alive_minutes"] {
		t.Fatalf("unexpected inputs ok=%t inputs=%v", ok, inputs)
	}
	if inputs["crabbox_job"] {
		t.Fatal("unexpected crabbox_job input")
	}
	_, defaults, required, ok, err := parseWorkflowDispatchInputSpec(data)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || defaults["suite"] != "smoke" || !required["token"] {
		t.Fatalf("unexpected input spec ok=%t defaults=%v required=%v", ok, defaults, required)
	}
}

func TestGitHubActionsRunnerLabels(t *testing.T) {
	cfg := baseConfig()
	cfg.Profile = "Project Check"
	cfg.Class = "beast"
	cfg.Actions.RunnerLabels = []string{"linux-large", "crabbox"}
	got := githubActionsRunnerLabels(cfg, "cbx_123", "blue-lobster", []string{"extra"})
	joined := strings.Join(got, ",")
	for _, want := range []string{
		"crabbox",
		"crabbox-cbx-123",
		"crabbox-blue-lobster",
		"crabbox-profile-project-check",
		"crabbox-class-beast",
		"linux-large",
		"extra",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("labels %q missing %q", joined, want)
		}
	}
	if strings.Count(joined, "crabbox") < 1 {
		t.Fatalf("labels should keep crabbox label: %q", joined)
	}
}

func TestGitHubActionsRunnerInstallScriptUsesOfficialRunner(t *testing.T) {
	release := actionsRunnerRelease{version: "2.337.0", arch: "x64", archive: "actions-runner-linux-x64-2.337.0.tar.gz", digest: strings.Repeat("a", 64)}
	got := githubActionsRunnerInstallScript(release, true)
	if strings.Contains(got, "api.github.com") {
		t.Fatal("guest still requests release metadata")
	}
	for _, want := range []string{
		release.archive, release.digest,
		"https://github.com/actions/runner/releases/download/",
		"sha256sum \"$archive\"",
		"runner archive checksum mismatch",
		"RUNNER_ALLOW_RUNASROOT=1",
		"grep -qi microsoft /proc/version",
		"sudo rm -rf /var/lib/apt/lists/*",
		"sudo apt-get update >/tmp/crabbox-actions-runner-apt-update.log",
		"sudo mkdir -p \"$HOME/.cache/node/corepack/v1\"",
		"sudo chown -R \"$(id -u):$(id -g)\" \"$HOME/.cache\"",
		"./config.sh --unattended --ephemeral",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("install script missing %q", want)
		}
	}
	checksum := strings.Index(got, "actual_sha=")
	clearRunner := strings.Index(got, "rm -rf ./*")
	extract := strings.Index(got, "tar xzf")
	if checksum < 0 || clearRunner < checksum || extract < clearRunner {
		t.Fatalf("runner installer must verify checksum before replacing/extracting: checksum=%d clear=%d extract=%d", checksum, clearRunner, extract)
	}
}

func TestGitHubActionsRunnerInstallPowerShellScriptUsesOfficialWindowsRunner(t *testing.T) {
	release := testWindowsRunnerRelease()
	got := githubActionsRunnerInstallScriptForTarget(release, true, SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal})
	if strings.Contains(got, "api.github.com") {
		t.Fatal("Windows guest still requests release metadata")
	}
	for _, want := range []string{
		release.archive, release.digest,
		"https://github.com/actions/runner/releases/download/",
		"Get-FileHash -LiteralPath $zip -Algorithm SHA256",
		"runner archive checksum mismatch",
		".\\config.cmd",
		"--ephemeral",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("windows install script missing %q", want)
		}
	}
	if strings.Contains(got, "Start-ScheduledTask") || strings.Contains(got, "Start-Process") || strings.Contains(got, "--replace") {
		t.Fatal("installer can activate or replace a runner before durable ownership")
	}
	start := decodePowerShellCommand(t, githubActionsRunnerStartScript(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}))
	for _, want := range []string{"New-ScheduledTaskAction", "Start-ScheduledTask", `C:\ProgramData\crabbox\windows.password`, "Start-Process", "run-crabbox.ps1"} {
		if !strings.Contains(start, want) {
			t.Fatalf("Windows activation missing %q", want)
		}
	}
	if strings.Contains(start, "New-ScheduledTaskTrigger") {
		t.Fatal("runner task may not acquire an independent startup timer")
	}
	checksum := strings.Index(got, "Get-FileHash")
	clearRunner := strings.Index(got, "Get-ChildItem -Force -LiteralPath $runnerDir | Remove-Item")
	extract := strings.Index(got, "Expand-Archive")
	if checksum < 0 || clearRunner < checksum || extract < clearRunner {
		t.Fatalf("Windows runner installer must verify checksum before replacing/extracting: checksum=%d clear=%d extract=%d", checksum, clearRunner, extract)
	}
}

func TestGitHubActionsRunnerInstallScriptRejectsChecksumMismatchBeforeExtraction(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	commands := map[string]string{
		"curl": `#!/bin/sh
out=
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then shift; out="$1"; fi
  shift
done
if [ -n "$out" ]; then printf archive >"$out"; else printf '{}'; fi
`,
		"sha256sum": `#!/bin/sh
printf 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  %s\n' "$1"
`,
		"tar": `#!/bin/sh
touch "$TAR_CALLED"
exit 99
`,
	}
	for name, script := range commands {
		commandPath := filepath.Join(binDir, name)
		if err := os.WriteFile(commandPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tarCalled := filepath.Join(root, "tar-called")
	cmd := exec.Command("bash", "-c", githubActionsRunnerInstallScript(actionsRunnerRelease{
		version: "2.335.1", arch: "x64", archive: "actions-runner-linux-x64-2.335.1.tar.gz", digest: strings.Repeat("a", 64),
	}, true))
	cmd.Env = append(os.Environ(),
		"HOME="+root,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RUNNER_REPO=example-org/my-app",
		"RUNNER_NAME=test-runner",
		"RUNNER_TOKEN=test-token",
		"RUNNER_LABELS=test",
		"TAR_CALLED="+tarCalled,
	)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "runner archive checksum mismatch") {
		t.Fatalf("install err=%v output=%q, want checksum rejection", err, output)
	}
	if _, err := os.Stat(tarCalled); !os.IsNotExist(err) {
		t.Fatalf("archive extraction ran before checksum rejection: %v", err)
	}
}

func TestGitHubActionsRunnerSeedsOnlyOwnedDefaultToolCache(t *testing.T) {
	for _, name := range []string{"bash", "python3", "tar"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " is required")
		}
	}
	cases := []struct {
		name             string
		env              map[string]string
		dotEnv           string
		workFolder       string
		registration     string
		fresh            bool
		change           string
		managerEnv       string
		wantNode, wantGo bool
	}{
		{name: "default", fresh: true, wantNode: true, wantGo: true},
		{name: "BOM registration", registration: "bom", fresh: true, wantNode: true, wantGo: true},
		{name: "group writable runner home", change: "home-writable"},
		{name: "writable existing dotenv", change: "dotenv-writable", dotEnv: "LANG=C\n"},
		{name: "malformed registration", registration: "malformed"},
		{name: "malformed BOM registration", registration: "malformed-bom"},
		{name: "custom work folder", workFolder: "custom"},
		{name: "inherited root", env: map[string]string{"RUNNER_TOOL_CACHE": "/custom"}},
		{name: "legacy runner root", env: map[string]string{"RUNNER_TOOLSDIRECTORY": "/custom"}},
		{name: "legacy agent root", env: map[string]string{"AGENT_TOOLSDIRECTORY": "/custom"}},
		{name: "legacy dotted root", env: map[string]string{"agent.ToolsDirectory": "/custom"}},
		{name: "dotenv overrides inherited", env: map[string]string{"RUNNER_TOOL_CACHE": "DEFAULT"}, dotEnv: "RUNNER_TOOL_CACHE=/custom\n"},
		{name: "dotenv removes inherited", env: map[string]string{"RUNNER_TOOL_CACHE": "/custom"}, dotEnv: "RUNNER_TOOL_CACHE=\n", wantNode: true, wantGo: true},
		{name: "dotenv is not shell", dotEnv: "RUNNER_TOOL_CACHE=$(touch should-not-exist)\n"},
		{name: "dotenv preserves vertical tab", dotEnv: "RUNNER_TOOL_CACHE=/custom\vRUNNER_TOOL_CACHE=\n"},
		{name: "higher precedence wins", env: map[string]string{"RUNNER_TOOL_CACHE": "DEFAULT", "AGENT_TOOLSDIRECTORY": "/custom"}, wantNode: true, wantGo: true},
		{name: "dotenv legacy root", dotEnv: "agent.ToolsDirectory=/custom\n"},
		{name: "duplicate dotenv last wins", dotEnv: "RUNNER_TOOL_CACHE=\nRUNNER_TOOL_CACHE=/custom\n"},
		{name: "runner busy", change: "busy"},
		{name: "service busy", change: "active"},
		{name: "service environment", change: "service-env"},
		{name: "service environment file", change: "service-env-file"},
		{name: "service pass environment", change: "service-pass-env"},
		{name: "manager unrelated environment", managerEnv: `"LANG=en_US.UTF-8" "PATH=/usr/bin:/bin"`, wantNode: true, wantGo: true},
		{name: "manager runner cache", managerEnv: "RUNNER_TOOL_CACHE=/custom"},
		{name: "manager legacy runner cache", managerEnv: "RUNNER_TOOLSDIRECTORY=/custom"},
		{name: "manager legacy agent cache", managerEnv: "AGENT_TOOLSDIRECTORY=/custom"},
		{name: "manager legacy dotted cache", managerEnv: `"agent.ToolsDirectory=/custom cache"`},
		{name: "manager missing response", change: "manager-missing"},
		{name: "manager query failure", change: "manager-failed"},
		{name: "service dropin", change: "dropin"},
		{name: "foreign writable cache", change: "writable"},
		{name: "symlink cache", change: "symlink"},
		{name: "existing slot preserved", change: "existing", wantNode: true},
		{name: "incomplete image slot", change: "incomplete", wantNode: true},
		{name: "tampered archive", change: "archive", wantNode: true},
		{name: "tampered tree", change: "tree", wantNode: true},
		{name: "extra tree file", change: "extra", wantNode: true},
		{name: "foreign image link", change: "link", wantNode: true},
		{name: "wrong executable mode", change: "mode", wantNode: true},
		{name: "wrong root mode", change: "root-mode", wantNode: true},
		{name: "wrong Node Yarn target", change: "node-yarn", wantGo: true},
		{name: "extra Node entry", change: "node-extra", wantGo: true},
		{name: "arm runner", change: "arm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			homeMode := os.FileMode(0o700)
			if tc.change == "home-writable" {
				homeMode = 0o770
			}
			if err := os.Chmod(root, homeMode); err != nil {
				t.Fatal(err)
			}
			runner := filepath.Join(root, "actions-runner")
			cache := filepath.Join(runner, "_work", "_tool")
			image := filepath.Join(root, "image")
			archives := filepath.Join(root, "archives")
			bin := filepath.Join(root, "bin")
			write := func(p, value string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(value), mode); err != nil {
					t.Fatal(err)
				}
			}
			link := func(target, p string) {
				t.Helper()
				if err := os.Symlink(target, p); err != nil {
					t.Fatal(err)
				}
			}
			for _, dir := range []string{runner, cache, image, archives, bin} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			pack := func(tool, version, archiveName string) string {
				t.Helper()
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				tw := tar.NewWriter(gz)
				slot := filepath.Join(image, tool, version, "x64")
				if err := os.MkdirAll(filepath.Join(slot, "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				for _, dir := range []string{tool + "/", tool + "/bin/"} {
					if err := tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
						t.Fatal(err)
					}
				}
				body := "#!/bin/sh\nprintf 'fixture only\\n'\n"
				if err := tw.WriteHeader(&tar.Header{Name: tool + "/bin/" + tool, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write([]byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := tw.Close(); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(slot, "bin", tool), body, 0o755)
				// Archive fixture modes must not depend on the caller's umask.
				for _, path := range []string{slot, filepath.Join(slot, "bin"), filepath.Join(slot, "bin", tool)} {
					if err := os.Chmod(path, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if tool == "node" {
					for _, name := range []string{"pnpm", "pnpx", "yarn", "yarnpkg"} {
						link("../lib/node_modules/corepack/dist/"+name+".js", filepath.Join(slot, "bin", name))
					}
				}
				write(slot+".complete", "", 0o644)
				write(filepath.Join(archives, archiveName), buf.String(), 0o644)
				return fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
			}
			nodeDigest := pack("node", "24.22.3", "node-v24.22.3-linux-x64.tar.xz")
			goDigest := pack("go", "1.27.4", "go1.27.4.linux-amd64.tar.gz")
			nodeSlot := filepath.Join(image, "node", "24.22.3", "x64")
			goSlot := filepath.Join(image, "go", "1.27.4", "x64")
			destGo := filepath.Join(cache, "go", "1.27.4", "x64")
			workFolder := tc.workFolder
			if workFolder == "" {
				workFolder = "_work"
			}
			configuration := "{\"workFolder\":\"" + workFolder + "\"}\n"
			if strings.HasPrefix(tc.registration, "malformed") {
				configuration = "{invalid\n"
			}
			// Runner's IOUtil.SaveObject emits UTF-8 with a BOM.
			if strings.HasSuffix(tc.registration, "bom") {
				configuration = "\ufeff" + configuration
			}
			// Like Runner's env.sh and IOUtil.SaveObject, creation inherits the installer's mask.
			configScript := "#!/bin/sh\n[ -f .env ] || touch .env\nprintf '%s\\n' \"$PATH\" >.path\n" +
				"if [ \"${1:-}\" = remove ]; then rm -f .runner .credentials .credentials_rsaparams; printf 'removed\\n' >>\"$HOME/order\"; exit 0; fi\n" +
				"printf '%s' " + shellQuote(configuration) + " >.runner\nprintf '{}' >.credentials\nprintf '{}' >.credentials_rsaparams\nprintf 'configured\\n' >>\"$HOME/order\"\n"
			write(filepath.Join(runner, "config.sh"), configScript, 0o755)
			if tc.dotEnv != "" {
				write(filepath.Join(runner, ".env"), tc.dotEnv, 0o600)
			}
			runnerDigest := strings.Repeat("a", 64)
			if tc.fresh {
				// A real tiny archive exercises extraction and the installer's marker creation.
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				tw := tar.NewWriter(gz)
				if err := tw.WriteHeader(&tar.Header{Name: "config.sh", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(configScript))}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write([]byte(configScript)); err != nil {
					t.Fatal(err)
				}
				if err := tw.Close(); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(root, "runner.tar.gz"), buf.String(), 0o600)
				runnerDigest = fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
			}
			runnerArch := map[bool]string{true: "arm64", false: "x64"}[tc.change == "arm"]
			versionMarker := ".crabbox-runner-version-2.337.0-" + runnerArch + "-sha256-" + runnerDigest
			if !tc.fresh {
				write(filepath.Join(runner, versionMarker), "", 0o644)
			}
			write(filepath.Join(bin, "curl"), "#!/bin/sh\nout=\nwhile [ \"$#\" -gt 0 ]; do\n  if [ \"$1\" = -o ]; then shift; out=\"$1\"; fi\n  shift\ndone\nif [ -n \"$out\" ]; then cp \"$HOME/runner.tar.gz\" \"$out\"; else printf '{}'; fi\n", 0o755)
			write(filepath.Join(bin, "sha256sum"), "#!/usr/bin/env python3\nimport hashlib\nimport sys\nwith open(sys.argv[1], 'rb') as archive:\n    print(hashlib.sha256(archive.read()).hexdigest() + '  ' + sys.argv[1])\n", 0o755)
			write(filepath.Join(bin, "uname"), "#!/bin/sh\nprintf '"+map[bool]string{true: "aarch64", false: "x86_64"}[tc.change == "arm"]+"\\n'\n", 0o755)
			// Nothing privileged or networked runs: only the generated owner's filesystem logic.
			write(filepath.Join(bin, "sudo"), "#!/bin/sh\nif [ \"$1\" = tee ]; then cat >/dev/null; elif [ \"$1\" = systemctl ]; then shift; exec systemctl \"$@\"; fi\n", 0o755)
			write(filepath.Join(bin, "pgrep"), "#!/bin/sh\nexit "+map[bool]string{true: "0", false: "1"}[tc.change == "busy"]+"\n", 0o755)
			unitState := "LoadState=not-found\\nActiveState=inactive\\nEnvironment=\\nEnvironmentFiles=\\nDropInPaths=\\n"
			switch tc.change {
			case "dotenv-writable":
				if err := os.Chmod(filepath.Join(runner, ".env"), 0o664); err != nil {
					t.Fatal(err)
				}
			case "active":
				unitState = "LoadState=loaded\\nActiveState=active\\n"
			case "service-env":
				unitState = "LoadState=loaded\\nActiveState=inactive\\nEnvironment=RUNNER_TOOL_CACHE=/custom\\n"
			case "service-env-file":
				unitState = "LoadState=loaded\\nActiveState=inactive\\nEnvironmentFiles=/custom.env\\n"
			case "service-pass-env":
				unitState = "LoadState=loaded\\nActiveState=inactive\\nPassEnvironment=RUNNER_TOOL_CACHE\\n"
			case "dropin":
				unitState = "LoadState=loaded\\nActiveState=inactive\\nDropInPaths=/custom.conf\\n"
			case "writable":
				if err := os.Chmod(cache, 0o777); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Remove(cache); err != nil {
					t.Fatal(err)
				}
				foreign := filepath.Join(root, "foreign")
				if err := os.Mkdir(foreign, 0o755); err != nil {
					t.Fatal(err)
				}
				link(foreign, cache)
			case "existing":
				write(filepath.Join(destGo, "keep"), "operator", 0o644)
			case "incomplete":
				if err := os.Remove(goSlot + ".complete"); err != nil {
					t.Fatal(err)
				}
			case "archive":
				write(filepath.Join(archives, "go1.27.4.linux-amd64.tar.gz"), "tampered", 0o644)
			case "tree":
				write(filepath.Join(goSlot, "bin", "go"), "tampered", 0o755)
			case "extra":
				write(filepath.Join(goSlot, "extra"), "unexpected", 0o644)
			case "link":
				if err := os.Remove(filepath.Join(goSlot, "bin", "go")); err != nil {
					t.Fatal(err)
				}
				link("/foreign", filepath.Join(goSlot, "bin", "go"))
			case "mode":
				if err := os.Chmod(filepath.Join(goSlot, "bin", "go"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "root-mode":
				if err := os.Chmod(goSlot, 0o777); err != nil {
					t.Fatal(err)
				}
			case "node-yarn":
				yarn := filepath.Join(nodeSlot, "bin", "yarn")
				if err := os.Remove(yarn); err != nil {
					t.Fatal(err)
				}
				link("../lib/node_modules/corepack/dist/pnpm.js", yarn)
			case "node-extra":
				write(filepath.Join(nodeSlot, "bin", "extra"), "unexpected", 0o644)
			}
			managerResponse := "printf '%s\\n' " + shellQuote("Environment="+tc.managerEnv)
			switch tc.change {
			case "manager-missing":
				managerResponse = ":"
			case "manager-failed":
				managerResponse += "; exit 7"
			}
			// Manager properties differ from unit properties; unknown filters return no output.
			write(filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$1" in
show)
  case "$2" in
    --property=Environment) `+managerResponse+` ;;
    --property=*) exit 0 ;;
    crabbox-actions-runner.service) printf '`+unitState+`' ;;
    *) exit 2 ;;
  esac
  ;;
enable)
  printf 'started\n' >>"$HOME/order"
  find "$HOME/actions-runner" -name '*.complete' >"$HOME/started-slots"
  ;;
esac
`, 0o755)
			script := strings.NewReplacer(
				"/opt/hostedtoolcache", image,
				"/opt/crabbox/toolchain-archives", archives,
				"4f2b175a6d53a5c617a80dba2676238a0688cef28c6da4eba35c7d844e66fcfb", nodeDigest,
				"7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840", goDigest,
			).Replace(githubActionsRunnerInstallScript(actionsRunnerRelease{
				version: "2.337.0", arch: runnerArch, archive: "actions-runner-linux-" + runnerArch + "-2.337.0.tar.gz", digest: runnerDigest,
			}, true) + "\n" + githubActionsRunnerStartScript(SSHTarget{TargetOS: targetLinux}))
			// The installer runs in its own shell and must not alter the caller's umask.
			cmd := exec.Command("bash", "-c", "umask 002; bash -c \"$1\"; result=$?; [ \"$(umask)\" = 0002 ] || exit 99; exit \"$result\"", "fixture", script)
			cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + root,
				"RUNNER_REPO=example-org/my-app", "RUNNER_NAME=fixture", "RUNNER_TOKEN=fixture",
				"RUNNER_LABELS=fixture"}
			for k, v := range tc.env {
				if v == "DEFAULT" {
					v = cache
				}
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("installer failed: %v\n%s", err, output)
			}
			gotConfiguration, err := os.ReadFile(filepath.Join(runner, ".runner"))
			if err != nil || string(gotConfiguration) != configuration {
				t.Fatalf("registration changed: %v", err)
			}
			modes := map[string]os.FileMode{
				".runner": 0o600, ".env": 0o600, ".path": 0o600,
				".credentials": 0o600, ".credentials_rsaparams": 0o600, "run-crabbox.sh": 0o700,
			}
			if tc.fresh {
				modes[versionMarker] = 0o600
			}
			if tc.change == "home-writable" && !strings.Contains(string(output), "runner-toolcache: skipped nonowned runner configuration") {
				t.Fatalf("group writable home was not rejected: %s", output)
			}
			if tc.change == "dotenv-writable" {
				modes[".env"] = 0o664
				if !strings.Contains(string(output), "runner-toolcache: skipped nonowned runner environment") {
					t.Fatalf("unsafe environment was not rejected: %s", output)
				}
			}
			for name, want := range modes {
				info, err := os.Stat(filepath.Join(runner, name))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if info.Mode().Perm() != want {
					t.Fatalf("%s mode=%#o want %#o", name, info.Mode().Perm(), want)
				}
			}
			gotEnv, err := os.ReadFile(filepath.Join(runner, ".env"))
			if err != nil || string(gotEnv) != tc.dotEnv {
				t.Fatalf("existing environment changed: %v", err)
			}
			for _, expected := range []struct {
				tool, version string
				present       bool
			}{
				{"node", "24.22.3", tc.wantNode}, {"go", "1.27.4", tc.wantGo},
			} {
				slot := filepath.Join(cache, expected.tool, expected.version, "x64")
				_, err := os.Stat(slot + ".complete")
				if (err == nil) != expected.present {
					t.Fatalf("%s completion=%v want %v\n%s", expected.tool, err, expected.present, output)
				}
				if expected.present {
					want, _ := os.ReadFile(filepath.Join(image, expected.tool, expected.version, "x64", "bin", expected.tool))
					got, err := os.ReadFile(filepath.Join(slot, "bin", expected.tool))
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("copied bytes: %v", err)
					}
					if expected.tool == "node" {
						for _, name := range []string{"pnpm", "pnpx", "yarn", "yarnpkg"} {
							target, err := os.Readlink(filepath.Join(slot, "bin", name))
							if err != nil || target != "../lib/node_modules/corepack/dist/"+name+".js" {
								t.Fatalf("copied %s target=%q: %v", name, target, err)
							}
						}
					}
					// The destination owns an independent copy, not a hardlink or image-root redirect.
					write(filepath.Join(slot, "bin", expected.tool), "local mutation", 0o755)
					after, _ := os.ReadFile(filepath.Join(image, expected.tool, expected.version, "x64", "bin", expected.tool))
					if !bytes.Equal(after, want) {
						t.Fatal("runner mutation reached image seed")
					}
					started, _ := os.ReadFile(filepath.Join(root, "started-slots"))
					if !strings.Contains(string(started), slot+".complete") {
						t.Fatal("seed published after service start")
					}
				} else if expected.tool == "node" {
					for _, absent := range []string{slot, slot + ".complete"} {
						if _, err := os.Lstat(absent); !os.IsNotExist(err) {
							t.Fatalf("rejected Node path still present: %s: %v", absent, err)
						}
					}
				}
			}
			if tc.change == "existing" {
				got, _ := os.ReadFile(filepath.Join(destGo, "keep"))
				if string(got) != "operator" {
					t.Fatal("existing slot changed")
				}
			}
			if _, err := os.Stat(filepath.Join(runner, "should-not-exist")); !os.IsNotExist(err) {
				t.Fatal("dotenv executed")
			}
			if tc.wantGo && !strings.Contains(string(output), "copy_ms=") {
				t.Fatalf("missing copy cost: %s", output)
			}
			order, _ := os.ReadFile(filepath.Join(root, "order"))
			wantOrder := "configured\nstarted\n"
			if string(order) != wantOrder {
				t.Fatalf("lifecycle order %q", order)
			}
		})
	}
}

func TestGitHubActionsRunnerInstallTransportKeepsValuesOffRemoteCommand(t *testing.T) {
	values := []string{"example-org/my-app", "runner name", "linux,x64", "sentinel-registration-token"}
	script := "printf transport-ok\\n"
	input := githubActionsRunnerInstallInput(values[0], values[1], values[2], values[3], script)
	parts := strings.SplitN(input, "\n", 5)
	if len(parts) != 5 || parts[4] != script {
		t.Fatalf("install input framing failed: %#v", parts)
	}
	for i, encoded := range parts[:4] {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("decode field %d: %v", i, err)
		}
		if string(decoded) != values[i] {
			t.Fatalf("field %d=%q, want %q", i, decoded, values[i])
		}
	}

	for _, target := range []SSHTarget{
		{TargetOS: targetLinux},
		{TargetOS: targetWindows, WindowsMode: windowsModeWSL2},
		{TargetOS: targetWindows, WindowsMode: windowsModeNormal},
	} {
		remote := githubActionsRunnerInstallRemoteCommand(target)
		for _, value := range values {
			if strings.Contains(remote, value) {
				t.Fatalf("target=%#v remote command leaked %q: %s", target, value, remote)
			}
		}
	}
}

func TestGitHubActionsRunnerInstallTransportExecutesLinuxPayload(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is required")
	}
	if _, err := exec.LookPath("base64"); err != nil {
		t.Skip("base64 is required")
	}
	script := `printf 'repo=%s\nname=%s\nlabels=%s\ntoken=%s\n' "$RUNNER_REPO" "$RUNNER_NAME" "$RUNNER_LABELS" "$RUNNER_TOKEN"`
	input := githubActionsRunnerInstallInput("example-org/my-app", "runner name", "linux,x64", "sentinel-registration-token", script)
	cmd := exec.Command("bash", "-c", githubActionsRunnerInstallRemoteCommand(SSHTarget{TargetOS: targetLinux}))
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("execute install transport: %v\n%s", err, out)
	}
	want := "repo=example-org/my-app\nname=runner name\nlabels=linux,x64\ntoken=sentinel-registration-token\n"
	if string(out) != want {
		t.Fatalf("transport output=%q, want %q", out, want)
	}
}

func TestActionsHydrateTargetSupport(t *testing.T) {
	tests := map[string]struct {
		target     SSHTarget
		wantLocal  bool
		wantGitHub bool
	}{
		"default":        {target: SSHTarget{}, wantLocal: true, wantGitHub: true},
		"linux":          {target: SSHTarget{TargetOS: targetLinux}, wantLocal: true, wantGitHub: true},
		"windows wsl2":   {target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}, wantLocal: true, wantGitHub: true},
		"windows native": {target: SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, wantLocal: false, wantGitHub: true},
		"macos":          {target: SSHTarget{TargetOS: targetMacOS}, wantLocal: false, wantGitHub: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := supportsLocalActionsHydrateTarget(tt.target); got != tt.wantLocal {
				t.Fatalf("supportsLocalActionsHydrateTarget(%#v)=%t want %t", tt.target, got, tt.wantLocal)
			}
			if got := supportsGitHubActionsRunnerTarget(tt.target); got != tt.wantGitHub {
				t.Fatalf("supportsGitHubActionsRunnerTarget(%#v)=%t want %t", tt.target, got, tt.wantGitHub)
			}
		})
	}
}

func TestShouldSkipBlacksmithActionsHydrateForTestboxID(t *testing.T) {
	skipped, id, err := shouldSkipBlacksmithActionsHydrate("tbx_123", "aws")
	if err != nil {
		t.Fatal(err)
	}
	if !skipped || id != "tbx_123" {
		t.Fatalf("skipped=%t id=%q", skipped, id)
	}
}

func TestShouldSkipBlacksmithActionsHydrateForProvider(t *testing.T) {
	skipped, id, err := shouldSkipBlacksmithActionsHydrate("blue-lobster", "blacksmith-testbox")
	if err != nil {
		t.Fatal(err)
	}
	if !skipped || id != "blue-lobster" {
		t.Fatalf("skipped=%t id=%q", skipped, id)
	}
}

func TestGitHubRunnerRegistrationPermissionError(t *testing.T) {
	err := Exit(3, "gh api: exit status 1\n%s", "You must have repository write permissions or have the repository runners fine-grained permission. (HTTP 403)")
	if !isGitHubRunnerRegistrationPermissionError(err) {
		t.Fatalf("permission error not detected: %v", err)
	}
}

func TestValidateActionsRunnerCapabilityAllowsWSL2(t *testing.T) {
	backend := testSSHBackend{}
	if err := validateActionsRunnerCapability(backend, Config{TargetOS: targetLinux}); err != nil {
		t.Fatalf("linux actions runner rejected: %v", err)
	}
	if err := validateActionsRunnerCapability(backend, Config{TargetOS: targetWindows, WindowsMode: windowsModeWSL2}); err != nil {
		t.Fatalf("wsl2 actions runner rejected: %v", err)
	}
	if err := validateActionsRunnerCapability(backend, Config{TargetOS: targetWindows, WindowsMode: windowsModeNormal}); err != nil {
		t.Fatalf("native windows actions runner rejected: %v", err)
	}
}

func TestValidateActionsRunnerCapabilityUsesSpec(t *testing.T) {
	for _, name := range []string{"example", "local-container", "apple-container", "multipass"} {
		for _, unsupported := range []bool{false, true} {
			backend := testSSHBackend{spec: ProviderSpec{Name: name, ActionsRunnerUnsupported: unsupported}}
			err := validateActionsRunnerCapability(backend, Config{Provider: name, TargetOS: targetLinux})
			if !unsupported {
				if err != nil {
					t.Fatalf("provider=%s ignored supported metadata: %v", name, err)
				}
			} else if err == nil || err.Error() != fmt.Sprintf("--actions-runner is not supported for provider=%s; use normal crabbox run or a remote SSH provider", name) {
				t.Fatalf("provider=%s restriction error=%v", name, err)
			}
		}
	}
}

func TestValidateActionsRunnerCapabilityPreservesAdmissionOrder(t *testing.T) {
	spec := ProviderSpec{Name: "example", ActionsRunnerUnsupported: true}
	cfg := Config{TargetOS: targetMacOS}
	if err := validateActionsRunnerCapability(testDelegatedBackend{spec: spec}, cfg); err == nil || err.Error() != "--actions-runner requires an SSH lease provider" {
		t.Fatalf("non-SSH admission error=%v", err)
	}
	if err := validateActionsRunnerCapability(testSSHBackend{spec: spec}, cfg); err == nil || !strings.Contains(err.Error(), "is not supported for provider=example") {
		t.Fatalf("provider restriction must precede target admission: %v", err)
	}
}

func TestLocalActionsWorkflowPathRequiresRepoWorkflowFile(t *testing.T) {
	root := t.TempDir()
	workflow := filepath.Join(root, ".github", "workflows", "hydrate.yml")
	if err := os.MkdirAll(filepath.Dir(workflow), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workflow, []byte("name: hydrate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := localActionsWorkflowPath(root, ".github/workflows/hydrate.yml")
	if err != nil {
		t.Fatal(err)
	}
	if got != workflow {
		t.Fatalf("workflow path=%q want %q", got, workflow)
	}
	got, err = localActionsWorkflowPath(root, "hydrate")
	if err != nil {
		t.Fatal(err)
	}
	if got != workflow {
		t.Fatalf("bare workflow path=%q want %q", got, workflow)
	}
	if _, err := localActionsWorkflowPath(root, "missing.yml"); err == nil {
		t.Fatal("missing bare workflow accepted")
	}
	if _, err := localActionsWorkflowPath(root, ".github/workflows/../../hydrate.yml"); err == nil {
		t.Fatal("workflow traversal accepted")
	}
}

func TestSelectLocalHydrateJobPrefersHydrateOverMarkerJob(t *testing.T) {
	workflow := localHydrateWorkflow{Jobs: map[string]localHydrateJob{
		"hydrate": {Name: "Hydrate"},
		"smoke":   {Name: "Smoke"},
	}}
	name, job, err := selectLocalHydrateJob(workflow, "smoke")
	if err != nil {
		t.Fatal(err)
	}
	if name != "hydrate" || job.Name != "Hydrate" {
		t.Fatalf("selected job %q %#v, want hydrate", name, job)
	}
}

func TestSelectLocalHydrateJobAllowsSingleJobWorkflow(t *testing.T) {
	workflow := localHydrateWorkflow{Jobs: map[string]localHydrateJob{
		"setup": {Name: "Setup"},
	}}
	name, job, err := selectLocalHydrateJob(workflow, "")
	if err != nil {
		t.Fatal(err)
	}
	if name != "setup" || job.Name != "Setup" {
		t.Fatalf("selected job %q %#v, want setup", name, job)
	}
}

func TestSyncLocalActionsWorkspaceUsesGitCoherenceFinalizer(t *testing.T) {
	f := newGitCoherenceFixture(t)
	runGit(t, f.source, "checkout", "--detach", f.b)
	workdir := f.workspace(t, f.a, true)
	fingerprint := filepath.Join(coherenceMetaDir(t, workdir), "sync-fingerprint")
	mustWriteTestFile(t, fingerprint, "stale")
	// Stage the transferred bytes, then execute the real generated SSH commands
	// and finalizer against the older Git index and HEAD.
	mustWriteTestFile(t, filepath.Join(workdir, "tracked.txt"), "B\n")
	tools := t.TempDir()
	sshScript := `#!/bin/sh
last=
for arg do last="$arg"; done
exec bash -lc "$last"
`
	if err := os.WriteFile(filepath.Join(tools, "ssh"), []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := baseConfig()
	cfg.Sync.Fingerprint = true
	cfg.Sync.BaseRef = "main"
	repo := Repo{Root: f.source, Name: "repo", RemoteURL: f.origin, Head: f.b, BaseRef: "main"}
	var stderr bytes.Buffer
	app := App{Stdout: io.Discard, Stderr: &stderr}
	_, err := app.syncLocalActionsWorkspace(context.Background(), cfg, repo, SSHTarget{
		User: "crabbox", Host: "example.test", Port: "22", TargetOS: targetLinux,
	}, workdir, false)
	if err != nil {
		t.Fatalf("sync local Actions workspace: %v (%d diagnostic bytes)", err, stderr.Len())
	}
	requireGitOutput(t, workdir, f.b, "rev-parse", "HEAD")
	requireGitOutput(t, workdir, gitOutput(f.source, "rev-parse", f.b+"^{tree}"), "write-tree")
	if data, err := os.ReadFile(filepath.Join(workdir, "tracked.txt")); err != nil || string(data) != "B\n" {
		t.Fatalf("coherence finalization changed transferred bytes: %v", err)
	}
	if _, err := os.Lstat(fingerprint); !os.IsNotExist(err) {
		t.Fatalf("Actions setup must not retain a reusable fingerprint: %v", err)
	}
}

func TestSyncLocalActionsWorkspaceIsolatesNonForwardableOrigin(t *testing.T) {
	f := newGitCoherenceFixture(t)
	tools := t.TempDir()
	logPath := filepath.Join(tools, "ssh.log")
	sshScript := `#!/bin/sh
last=
for arg do last="$arg"; done
printf '%s\n' "$last" >> "$CRABBOX_ACTIONS_SSH_LOG"
cat >/dev/null
`
	if err := os.WriteFile(filepath.Join(tools, "ssh"), []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_ACTIONS_SSH_LOG", logPath)

	cfg := baseConfig()
	cfg.Sync.Fingerprint = true
	cfg.Sync.BaseRef = "main"
	repo := Repo{Root: f.source, Name: "repo", RemoteURL: "git@example.test:repo.git", Head: f.b, BaseRef: "main"}
	var stderr bytes.Buffer
	_, err := (App{Stdout: io.Discard, Stderr: &stderr}).syncLocalActionsWorkspace(context.Background(), cfg, repo, SSHTarget{
		User: "crabbox", Host: "example.test", Port: "22", TargetOS: targetLinux,
	}, "/work/repo", true)
	if err != nil {
		t.Fatalf("sync local Actions workspace: %v\n%s", err, stderr.String())
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(logData)
	for _, forbidden := range []string{"git clone ", "git fetch ", "git ls-files -z", "repair_origin", "base_tmp=", "refs/remotes/origin/"} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("Actions plain manifest ran forbidden Git path %q:\n%s", forbidden, log)
		}
	}
	for _, want := range []string{"/usr/bin/env -i PATH=/usr/bin:/bin LANG=C LC_ALL=C BASH_ENV=/dev/null ENV=/dev/null /bin/sh -c", "plain_git", "protocol.allow=never"} {
		if !strings.Contains(log, want) {
			t.Fatalf("Actions plain manifest missing %q:\n%s", want, log)
		}
	}
}

func TestLocalActionsHydrateScriptTranslatesCoreSteps(t *testing.T) {
	cfg := defaultConfig()
	cfg.Actions.Ref = "main"
	cfg.Actions.Repo = "example-org/configured"
	repo := Repo{
		Name:      "my-app",
		RemoteURL: "https://github.com/example-org/my-app.git",
		Head:      "abc123",
	}
	workflow := localHydrateWorkflow{
		Env: map[string]string{"WORKFLOW_ENV": "${{github.workspace}}"},
	}
	job := localHydrateJob{
		Env: map[string]string{"JOB_ENV": "${{inputs.crabbox_id}}"},
		Steps: []localHydrateStep{
			{Name: "Checkout", Uses: "actions/checkout@v4"},
			{Name: "Node", Uses: "actions/setup-node@v4", With: map[string]string{"node-version": "22"}},
			{Name: "Install", Env: map[string]string{"STEP_ENV": "${{env.JOB_ENV}}", "STEP_TEMP": "${{ runner.temp }}"}, Run: "echo ${{inputs.crabbox_id}}\necho ${{ runner.temp }}\nprintf 'NEXT=1\\n' >> \"$GITHUB_ENV\""},
			{Name: "Skipped", If: "${{ false }}", Run: "exit 99"},
		},
	}
	workdir := "/work/cbx_123/my-app"
	got, err := renderLocalActionsTestScript(cfg, repo, workflow, job, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "hydrate", 0, nil), workdir)
	if err != nil {
		t.Fatal(err)
	}
	runnerRoot := path.Join(path.Dir(workdir), ".crabbox-local-actions", localActionsRunnerRootName("cbx_123"))
	for _, want := range []string{
		"export GITHUB_ACTIONS='true'",
		"export GITHUB_JOB='hydrate'",
		"export GITHUB_REF='refs/heads/main'",
		"export GITHUB_REF_NAME='main'",
		"export GITHUB_REPOSITORY='example-org/configured'",
		"export GITHUB_WORKSPACE='/work/cbx_123/my-app'",
		"export INPUT_CRABBOX_ID='cbx_123'",
		"rm -rf " + shellQuote(runnerRoot),
		"chmod 700 " + shellQuote(runnerRoot),
		"$(stat -c %u " + shellQuote(runnerRoot) + ")",
		"export RUNNER_TEMP=" + shellQuote(runnerRoot+"/tmp"),
		"export RUNNER_TOOL_CACHE=" + shellQuote(runnerRoot+"/tools"),
		"x86_64|amd64) export RUNNER_ARCH='X64'",
		"aarch64|arm64) export RUNNER_ARCH='ARM64'",
		"# actions/checkout handled by Crabbox sync/git seed",
		"__crabbox_setup_node '22'",
		"__crabbox_run_bash '/work/cbx_123/my-app'",
		"echo cbx_123",
		"echo " + runnerRoot + "/tmp",
		"printf 'NEXT=1\\n' >> \"$GITHUB_ENV\"",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local hydrate script missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "exit 99") {
		t.Fatalf("skipped step emitted:\n%s", got)
	}
	if strings.Contains(got, "'$HOME/.crabbox") {
		t.Fatalf("runner paths should not be exported as literal HOME paths:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptTracksCacheRestoreOutputs(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{
		{ID: "deps", Uses: "actions/cache/restore@v5"},
		{Name: "Install on miss", If: "steps.deps.outputs.cache-hit == 'false'", Run: "echo install"},
		{Name: "Skip on hit", If: "steps.deps.outputs.cache-hit != 'false'", Run: "exit 99"},
		{Name: "Report", Run: "echo ${{ steps.deps.outputs.cache-hit }}"},
	}}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"printf 'cache-hit=false\\ncache-matched-key=\\n' >> \"$GITHUB_OUTPUT\"",
		"echo install",
		"echo false",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local hydrate script missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "exit 99") || strings.Contains(got, "${{ steps.deps.outputs.cache-hit }}") {
		t.Fatalf("cache output condition or interpolation failed:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptExpandsLocalCompositeActions(t *testing.T) {
	root := t.TempDir()
	actionDir := filepath.Join(root, ".github", "actions", "setup-node-env")
	if err := os.MkdirAll(actionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	action := []byte(`name: Setup Node
inputs:
  node-version:
    default: "24.x"
  install-bun:
    default: "true"
outputs:
  cache-hit:
    value: ${{ steps.pnpm-cache-restore.outputs.cache-hit }}
runs:
  using: composite
  steps:
    - name: Setup Node.js
      uses: actions/setup-node@v6
      with:
        node-version: ${{ inputs.node-version }}
    - name: Cache restore
      id: pnpm-cache-restore
      if: inputs.install-bun == 'false'
      uses: actions/cache/restore@v5
      with:
        key: ${{ hashFiles('pnpm-lock.yaml') }}
    - name: Skipped Bun
      if: inputs.install-bun == 'true'
      run: exit 99
      shell: bash
    - name: Install
      env:
        NODE_VERSION: ${{ inputs.node-version }}
        ACTION_SCRIPT: ${{ github.action_path }}/setup.sh
      run: |
        echo "$GITHUB_ACTION_PATH"
        echo "$ACTION_SCRIPT"
        echo "$NODE_VERSION"
        printf 'NEXT=1\n' >> "$GITHUB_ENV"
      shell: bash
`)
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), action, 0o644); err != nil {
		t.Fatal(err)
	}
	job := localHydrateJob{Steps: []localHydrateStep{
		{ID: "setup", Uses: "./.github/actions/setup-node-env", With: map[string]string{"install-bun": "false"}},
		{If: "steps.setup.outputs.cache-hit == 'false'", Run: "echo outer install"},
	}}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Root: root, Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export INPUT_NODE_VERSION='24.x'",
		"__crabbox_setup_node '24'",
		"printf 'cache-hit=false\\ncache-matched-key=\\n' >> \"$GITHUB_OUTPUT\"",
		"export GITHUB_ACTION_PATH='/work/cbx_123/repo/.github/actions/setup-node-env'",
		"export ACTION_SCRIPT='/work/cbx_123/repo/.github/actions/setup-node-env/setup.sh'",
		"echo \"$GITHUB_ACTION_PATH\"",
		"echo \"$NODE_VERSION\"",
		"echo outer install",
		"printf 'NEXT=1\\n' >> \"$GITHUB_ENV\"",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local composite script missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "exit 99") || strings.Contains(got, "${{") {
		t.Fatalf("local composite script kept skipped or unresolved content:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptTracksCompositeRunStepOutputs(t *testing.T) {
	root := t.TempDir()
	actionDir := filepath.Join(root, ".github", "actions", "pnpm-cache")
	if err := os.MkdirAll(actionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	action := []byte(`name: pnpm cache
inputs:
  use-actions-cache:
    default: "true"
outputs:
  cache-enabled:
    value: ${{ steps.config.outputs.enabled }}
  primary-key:
    value: ${{ steps.config.outputs.primary-key }}
runs:
  using: composite
  steps:
    - name: Resolve cache keys
      id: config
      shell: bash
      env:
        CACHE_KEY_SUFFIX: node24-pnpm11
      run: |
        echo "enabled=$INPUT_USE_ACTIONS_CACHE" >> "$GITHUB_OUTPUT"
        echo "primary-key=${RUNNER_OS}-pnpm-store-${CACHE_KEY_SUFFIX}" >> "$GITHUB_OUTPUT"
`)
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), action, 0o644); err != nil {
		t.Fatal(err)
	}
	job := localHydrateJob{Steps: []localHydrateStep{
		{ID: "cache", Uses: "./.github/actions/pnpm-cache"},
		{If: "steps.cache.outputs.cache-enabled == 'true'", Run: "echo cache is enabled"},
		{Run: "echo ${{ steps.cache.outputs.primary-key }}"},
	}}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Root: root, Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`echo "enabled=$INPUT_USE_ACTIONS_CACHE" >> "$GITHUB_OUTPUT"`,
		"echo cache is enabled",
		"echo Linux-pnpm-store-node24-pnpm11",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local composite run output script missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "${{") {
		t.Fatalf("local composite run output script kept unresolved content:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptRejectsDynamicCompositeRunStepOutputs(t *testing.T) {
	root := t.TempDir()
	actionDir := filepath.Join(root, ".github", "actions", "dynamic-output")
	if err := os.MkdirAll(actionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	action := []byte(`name: dynamic output
outputs:
  value:
    value: ${{ steps.config.outputs.value }}
runs:
  using: composite
  steps:
    - id: config
      shell: bash
      run: |
        value=computed-at-runtime
        echo "value=$value" >> "$GITHUB_OUTPUT"
`)
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), action, 0o644); err != nil {
		t.Fatal(err)
	}
	job := localHydrateJob{Steps: []localHydrateStep{
		{ID: "dynamic", Uses: "./.github/actions/dynamic-output"},
		{Run: "echo ${{ steps.dynamic.outputs.value }}"},
	}}
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Root: root, Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil || !strings.Contains(err.Error(), "--github-runner") {
		t.Fatalf("dynamic composite output should require GitHub fallback: %v", err)
	}
}

func TestLocalActionsHydrateScriptRejectsConditionalCompositeRunStepOutputs(t *testing.T) {
	root := t.TempDir()
	actionDir := filepath.Join(root, ".github", "actions", "conditional-output")
	if err := os.MkdirAll(actionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	action := []byte(`name: conditional output
outputs:
  enabled:
    value: ${{ steps.config.outputs.enabled }}
runs:
  using: composite
  steps:
    - id: config
      shell: bash
      run: |
        if [ "$INPUT_ENABLED" = true ]; then
          echo "enabled=true" >> "$GITHUB_OUTPUT"
        fi
`)
	if err := os.WriteFile(filepath.Join(actionDir, "action.yml"), action, 0o644); err != nil {
		t.Fatal(err)
	}
	job := localHydrateJob{Steps: []localHydrateStep{
		{ID: "conditional", Uses: "./.github/actions/conditional-output"},
		{If: "steps.conditional.outputs.enabled == 'true'", Run: "echo enabled"},
	}}
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Root: root, Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil || !strings.Contains(err.Error(), "--github-runner") {
		t.Fatalf("conditional composite output should require GitHub fallback: %v", err)
	}
}

func TestInferLocalRunStepOutputsPreservesSingleQuotedPayload(t *testing.T) {
	got := inferLocalRunStepOutputs(`echo 'value=$FOO' >> "$GITHUB_OUTPUT"`, map[string]string{"FOO": "expanded"})
	if got["value"] != "$FOO" {
		t.Fatalf("single-quoted output expanded unexpectedly: %#v", got)
	}
}

func TestInferLocalRunStepOutputsRejectsParameterExpansion(t *testing.T) {
	got := inferLocalRunStepOutputs(`echo "value=${FOO:-fallback}" >> "$GITHUB_OUTPUT"`, map[string]string{"FOO": "expanded"})
	if len(got) != 0 {
		t.Fatalf("parameter expansion inferred unexpectedly: %#v", got)
	}
}

func TestInferLocalRunStepOutputsRejectsEscapedDollar(t *testing.T) {
	got := inferLocalRunStepOutputs(`echo "value=\$FOO" >> "$GITHUB_OUTPUT"`, map[string]string{"FOO": "expanded"})
	if len(got) != 0 {
		t.Fatalf("escaped dollar inferred unexpectedly: %#v", got)
	}
}

func TestInferLocalRunStepOutputsRejectsUnmodeledOverwrite(t *testing.T) {
	got := inferLocalRunStepOutputs(`echo "enabled=false" >> "$GITHUB_OUTPUT"
echo "enabled=$RUNTIME_VALUE" >> "$GITHUB_OUTPUT"`, nil)
	if len(got) != 0 {
		t.Fatalf("unmodeled overwrite inferred unexpectedly: %#v", got)
	}
}

func TestLocalActionsHydrateScriptAllowsEmptySecrets(t *testing.T) {
	job := localHydrateJob{Env: map[string]string{
		"OPENAI_API_KEY": "${{ secrets.OPENAI_API_KEY }}",
	}, Steps: []localHydrateStep{
		{Run: "test -z \"$OPENAI_API_KEY\""},
	}}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "export OPENAI_API_KEY=''") || strings.Contains(got, "${{") {
		t.Fatalf("local hydrate script did not empty secret expression:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptRejectsUnknownStepOutputs(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{
			{ID: "build", Run: "printf 'artifact=app\\n' >> \"$GITHUB_OUTPUT\""},
			{Run: "echo ${{ steps.build.outputs.artifact }}"},
		},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("runtime step output expression accepted")
	}
	if !strings.Contains(err.Error(), "steps.build.outputs.artifact") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLocalActionsHashFilesMatchesRecursiveGlobs(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"pnpm-lock.yaml", filepath.Join("packages", "app", "pnpm-lock.yaml")} {
		path := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hash, ok := localActionsHashFiles("hashFiles('**/pnpm-lock.yaml')", root)
	if !ok || hash == "" {
		t.Fatalf("recursive hashFiles did not match: ok=%v hash=%q", ok, hash)
	}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Root: root, Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Run: "echo ${{ hashFiles('**/pnpm-lock.yaml') }}"}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "echo "+hash) {
		t.Fatalf("recursive hash not interpolated:\n%s", got)
	}
}

func TestLocalActionsHashFilesSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "outside-lock.yaml")
	if err := os.WriteFile(target, []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "pnpm-lock.yaml")); err != nil {
		t.Fatal(err)
	}
	hash, ok := localActionsHashFiles("hashFiles('pnpm-lock.yaml')", root)
	if !ok {
		t.Fatal("hashFiles expression was not handled")
	}
	if hash != "" {
		t.Fatalf("symlink was hashed: %q", hash)
	}
}

func TestLocalActionsHydrateScriptUsesFullGitHubRef(t *testing.T) {
	cfg := defaultConfig()
	cfg.Actions.Ref = "refs/tags/v1.2.3"
	got, err := renderLocalActionsTestScript(cfg, Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{}, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "hydrate", 0, nil), "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export GITHUB_REF='refs/tags/v1.2.3'",
		"export GITHUB_REF_NAME='v1.2.3'",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local hydrate script missing %q in:\n%s", want, got)
		}
	}
}

func TestLocalActionsHydrateScriptInterpolatesSetupInputs(t *testing.T) {
	job := localHydrateJob{
		Steps: []localHydrateStep{
			{Uses: "actions/setup-node@v4", With: map[string]string{"node-version": "${{ inputs.node }}"}},
			{Uses: "actions/setup-go@v5", With: map[string]string{"go-version-file": "${{ inputs.go_file }}"}},
			{Uses: "actions/setup-python@v5", With: map[string]string{"python-version": "${{ env.PYTHON_VERSION }}"}, Env: map[string]string{"PYTHON_VERSION": "${{ inputs.python }}"}},
		},
	}
	fields := actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, []string{"node=24", "go_file=go.mod", "python=3.12"})
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", fields, "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"__crabbox_setup_node '24'",
		"__crabbox_setup_go 'go.mod'",
		"__crabbox_setup_python '3.12'",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local hydrate script missing %q in:\n%s", want, got)
		}
	}
}

func TestLocalActionsHydrateScriptDoesNotDefaultSetupNodeVersion(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{{Uses: "actions/setup-node@v4"}}}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "__crabbox_setup_node ''") {
		t.Fatalf("setup-node without a version should not default to Node 22:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptRejectsUnsupportedSetupNodeVersion(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{{Uses: "actions/setup-node@v4", With: map[string]string{"node-version": "lts/*"}}}}
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("expected unsupported setup-node version to fail")
	}
}

func TestLocalActionsHydrateScriptRejectsUnsupportedSetupNodeOptions(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{{Uses: "actions/setup-node@v4", With: map[string]string{"node-version": "22", "registry-url": "https://registry.npmjs.org"}}}}
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("expected unsupported setup-node option to fail")
	}
	if !strings.Contains(err.Error(), "--github-runner") {
		t.Fatalf("unsupported setup-node option error should suggest GitHub fallback: %v", err)
	}
}

func TestLocalActionsHydrateScriptAllowsSetupNodeCheckLatest(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{{Uses: "actions/setup-node@v4", With: map[string]string{"node-version": "22", "check-latest": "true"}}}}
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err != nil {
		t.Fatalf("setup-node check-latest should be allowed: %v", err)
	}
	if !strings.Contains(got, "__crabbox_setup_node '22'") {
		t.Fatalf("setup-node script missing version:\n%s", got)
	}
	if !strings.Contains(got, "xz-utils") {
		t.Fatalf("setup-node script should ensure xz-utils:\n%s", got)
	}
}

func TestLocalActionsSetupNodeVerifiesArchiveBeforeExtraction(t *testing.T) {
	got := localActionsRuntimeShell()
	for _, want := range []string{
		`SHASUMS256.txt`,
		`Node release checksums did not contain a valid digest`,
		`Node archive checksum mismatch`,
		`.crabbox-node-sha256`,
		`tar -xJf "$tmp" -C "$extract"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("setup-node runtime missing %q", want)
		}
	}
	checksum := strings.Index(got, `actual="$(sha256sum "$tmp"`)
	extract := strings.Index(got, `tar -xJf "$tmp"`)
	if checksum < 0 || extract < checksum {
		t.Fatalf("setup-node must verify the archive before extraction: checksum=%d extract=%d", checksum, extract)
	}
}

func TestLocalActionsSetupNodeRejectsMissingOrMismatchedChecksum(t *testing.T) {
	for _, tc := range []struct {
		name      string
		checksums string
		want      string
	}{
		{name: "missing", checksums: "", want: "did not contain a valid digest"},
		{name: "mismatch", checksums: strings.Repeat("a", 64) + "  node-v88.0.0-linux-x64.tar.xz\n", want: "checksum mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binDir := filepath.Join(root, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			commands := map[string]string{
				"curl": `#!/bin/sh
out=
url=
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then shift; out="$1"; else url="$1"; fi
  shift
done
case "$url" in
  */index.tab) printf 'version\n%s\n' 'v88.0.0' ;;
  */SHASUMS256.txt) printf '%s' "$TEST_CHECKSUMS" >"$out" ;;
  *) printf archive >"$out" ;;
esac
`,
				"sha256sum": `#!/bin/sh
printf '%s  %s\n' 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' "$1"
`,
				"tar": `#!/bin/sh
touch "$TAR_CALLED"
exit 99
`,
				"node":  "#!/bin/sh\nprintf '22.0.0\\n'\n",
				"uname": "#!/bin/sh\nprintf 'x86_64\\n'\n",
			}
			for name, script := range commands {
				if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			tarCalled := filepath.Join(root, "tar-called")
			script := localActionsRuntimeShell() + "\n__crabbox_setup_node 88\n"
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(),
				"GITHUB_WORKSPACE="+root,
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"RUNNER_TEMP="+filepath.Join(root, "tmp"),
				"RUNNER_TOOL_CACHE="+filepath.Join(root, "tools"),
				"TAR_CALLED="+tarCalled,
				"TEST_CHECKSUMS="+tc.checksums,
			)
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), tc.want) {
				t.Fatalf("setup-node err=%v output=%q, want %q", err, output, tc.want)
			}
			if _, err := os.Stat(tarCalled); !os.IsNotExist(err) {
				t.Fatalf("archive extraction ran before checksum rejection: %v", err)
			}
		})
	}
}

func TestLocalActionsHydrateScriptKeepsToolCacheOffWorkRoot(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{{Uses: "actions/setup-node@v4", With: map[string]string{"node-version": "22"}}}}
	workdir := "/work/cbx_123/repo"
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "cbx_123", nil, workdir)
	if err != nil {
		t.Fatal(err)
	}
	runnerRoot := path.Join(path.Dir(workdir), ".crabbox-local-actions", localActionsRunnerRootName("cbx_123"))
	for _, want := range []string{
		"rm -rf " + shellQuote(runnerRoot),
		"chmod 700 " + shellQuote(runnerRoot),
		"$(stat -c %u " + shellQuote(runnerRoot) + ")",
		"export RUNNER_TEMP=" + shellQuote(runnerRoot+"/tmp"),
		"export RUNNER_TOOL_CACHE=" + shellQuote(runnerRoot+"/tools"),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local hydrate script missing %q in:\n%s", want, got)
		}
	}
	for _, notWant := range []string{
		"RUNNER_TEMP='/tmp/",
		"RUNNER_TOOL_CACHE='/tmp/",
		"RUNNER_TEMP='/work/cbx_123/repo/",
		"RUNNER_TOOL_CACHE='/work/cbx_123/repo/",
	} {
		if strings.Contains(got, notWant) {
			t.Fatalf("local hydrate script should not place runner cache under work root %q:\n%s", notWant, got)
		}
	}
}

func TestLocalActionsHydrateScriptUsesSafeRunnerRootName(t *testing.T) {
	job := localHydrateJob{Steps: []localHydrateStep{{Run: "echo ok"}}}
	workdir := "/work/cbx_123/repo"
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, job, "hydrate", "../cbx_123/../../bad", nil, workdir)
	if err != nil {
		t.Fatal(err)
	}
	runnerRoot := path.Join(path.Dir(workdir), ".crabbox-local-actions", localActionsRunnerRootName("../cbx_123/../../bad"))
	for _, want := range []string{
		"rm -rf " + shellQuote(runnerRoot),
		"mkdir -p " + shellQuote(runnerRoot),
		"export RUNNER_TEMP=" + shellQuote(runnerRoot+"/tmp"),
		"export RUNNER_TOOL_CACHE=" + shellQuote(runnerRoot+"/tools"),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("local hydrate script missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, ".crabbox-local-actions/..") {
		t.Fatalf("local hydrate script used raw lease id for runner root:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptRejectsMalformedFields(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Run: "echo ok"}},
	}, "hydrate", "cbx_123", []string{"node"}, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("malformed field accepted")
	}
	if !strings.Contains(err.Error(), "workflow input must be key=value") {
		t.Fatalf("unexpected malformed field error: %v", err)
	}
}

func TestLocalActionsHydrateScriptRestoresStepEnvBeforeApplyingGITHUBENV(t *testing.T) {
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Env: map[string]string{"FLAG": "job"},
		Steps: []localHydrateStep{
			{Env: map[string]string{"FLAG": "step"}, Run: "printf 'FLAG=next\\n' >> \"$GITHUB_ENV\""},
			{Run: "echo \"$FLAG\""},
		},
	}, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	save := strings.Index(got, "__crabbox_save_step_env 'FLAG'")
	exportStep := strings.Index(got, "export FLAG='step'")
	restore := strings.Index(got, "__crabbox_restore_step_env 'FLAG'")
	apply := -1
	if restore >= 0 {
		if relative := strings.Index(got[restore:], "__crabbox_apply_step_files"); relative >= 0 {
			apply = restore + relative
		}
	}
	if save < 0 || exportStep < 0 || restore < 0 || apply < 0 {
		t.Fatalf("script missing scoped step env handling:\n%s", got)
	}
	if !(save < exportStep && exportStep < restore && restore < apply) {
		t.Fatalf("step env should be restored before applying GITHUB_ENV:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptClearsMissingOptionalInputs(t *testing.T) {
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Run: "job=\"${{inputs.crabbox_job}}\"\necho \"job=$job\""}},
	}, "hydrate", "cbx_123", actionsHydrateFields("cbx_123", "crabbox-cbx-123", "", 0, nil), "/work/cbx_123/repo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "${{") {
		t.Fatalf("unresolved Actions expression emitted:\n%s", got)
	}
	if !strings.Contains(got, "job=\"\"") {
		t.Fatalf("missing optional input should become empty string:\n%s", got)
	}
}

func TestApplyWorkflowInputDefaultsPreservesExplicitFields(t *testing.T) {
	fields := applyWorkflowInputDefaults([]string{"suite=full"}, map[string]string{"suite": "smoke", "node": "22"})
	joined := strings.Join(fields, "\n")
	if !strings.Contains(joined, "suite=full") || !strings.Contains(joined, "node=22") || strings.Contains(joined, "suite=smoke") {
		t.Fatalf("unexpected fields with defaults: %v", fields)
	}
}

func TestMissingRequiredWorkflowInputs(t *testing.T) {
	missing := missingRequiredWorkflowInputs([]string{"suite=full"}, map[string]bool{"suite": true, "token": true})
	if len(missing) != 1 || missing[0] != "token" {
		t.Fatalf("missing=%v, want token", missing)
	}
}

func TestPrepareLocalActionsHydrationFreezesDispatchInputsAndScript(t *testing.T) {
	root := t.TempDir()
	workflowPath := filepath.Join(root, ".github", "workflows", "hydrate.yml")
	if err := os.MkdirAll(filepath.Dir(workflowPath), 0o755); err != nil {
		t.Fatal(err)
	}
	workflow := `name: Hydrate
on:
  workflow_dispatch:
    inputs:
      crabbox_id:
        required: true
      crabbox_runner_label:
        required: true
      crabbox_keep_alive_minutes:
        required: true
      suite:
        default: smoke
jobs:
  build:
    steps:
      - run: echo "${{ inputs.suite }}"
`
	if err := os.WriteFile(workflowPath, []byte(workflow), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
	repo := Repo{Root: root, Name: "repo", Head: strings.Repeat("a", 40)}
	fields := actionsHydrateFields("cbx_123", "crabbox-cbx-123", "legacy", 0, []string{"extra=value"})
	plan, err := prepareLocalActionsHydration(t.Context(), cfg, repo, SSHTarget{}, "cbx_123", "legacy", fields)
	if err != nil {
		t.Fatal(err)
	}
	if plan.leaseID != "cbx_123" || plan.jobName != "build" || plan.expectedJob != "" {
		t.Fatalf("unexpected plan identity: %#v", plan)
	}
	if want := remoteJoin(cfg, "cbx_123", "repo"); plan.workdir != want {
		t.Fatalf("workdir=%q want %q", plan.workdir, want)
	}
	script := plan.script
	for _, want := range []string{"export INPUT_SUITE='smoke'", "does not declare input crabbox_job", "does not declare input extra"} {
		if !strings.Contains(script+plan.warnings, want) {
			t.Fatalf("prepared plan missing %q:\nscript=%s\nwarnings=%s", want, script, plan.warnings)
		}
	}
	if strings.Contains(script, "${{") {
		t.Fatalf("prepared script retained expression:\n%s", script)
	}
}

func TestPrepareLocalActionsHydrationRejectsUnsupportedRenderedWorkflow(t *testing.T) {
	tests := []struct {
		name      string
		step      string
		actionYML string
		want      string
	}{
		{name: "expression", step: `run: echo "${{ matrix.node }}"`, want: "does not support expression"},
		{name: "non-composite local action", step: "uses: ./action", actionYML: "runs:\n  using: node20\n", want: "only supports repo-local composite actions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			workflowPath := filepath.Join(root, ".github", "workflows", "hydrate.yml")
			if err := os.MkdirAll(filepath.Dir(workflowPath), 0o755); err != nil {
				t.Fatal(err)
			}
			workflow := "jobs:\n  hydrate:\n    steps:\n      - " + tt.step + "\n"
			if err := os.WriteFile(workflowPath, []byte(workflow), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.actionYML != "" {
				actionPath := filepath.Join(root, "action", "action.yml")
				if err := os.MkdirAll(filepath.Dir(actionPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(actionPath, []byte(tt.actionYML), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := defaultConfig()
			cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
			_, err := prepareLocalActionsHydration(t.Context(), cfg, Repo{Root: root, Name: "repo"}, SSHTarget{}, "cbx_123", "", nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error=%v want %q", err, tt.want)
			}
		})
	}
}

func TestExecuteLocalActionsHydrationNormalizesConfigDerivedWSL2Target(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh")
	logPath := filepath.Join(dir, "ssh.log")
	hydratedPath := filepath.Join(dir, "hydrated")
	stagedCommandPath := filepath.Join(dir, "staged-command")
	probeLog := filepath.Join(dir, "prerequisites")
	sshScript := "#!/bin/sh\n" + recordLegacyBashProbeShell(t, probeLog) + `remote=""
for arg do remote="$arg"; done
decoded="$remote"
decode_base64() {
  if [ "$(/usr/bin/uname -s)" = Darwin ]; then
    /usr/bin/base64 -D
  else
    /usr/bin/base64 -d
  fi
}
case "$remote" in
  *"FromBase64String('"*)
    encoded=$(printf '%s\n' "$remote" | /usr/bin/sed -n "s/.*FromBase64String('\([^']*\)').*/\1/p")
    decoded=$(printf '%s' "$encoded" | decode_base64)
    ;;
  *" -EncodedCommand "*)
    encoded=${remote##* }
    outer=$(printf '%s' "$encoded" | decode_base64 | /usr/bin/iconv -f UTF-16LE -t UTF-8)
    nested=$(printf '%s\n' "$outer" | /usr/bin/sed -n 's/.*FromBase64String("\([^"]*\)").*/\1/p' | /usr/bin/head -1)
    if [ -n "$nested" ]; then
      decoded=$(printf '%s' "$nested" | decode_base64)
    else
      decoded="$outer"
    fi
    ;;
esac
if [ -s "$CRABBOX_FAKE_STAGED_COMMAND" ]; then
  decoded=$(/bin/cat "$CRABBOX_FAKE_STAGED_COMMAND")
fi
printf '%s\n---\n' "$decoded" >> "$CRABBOX_FAKE_SSH_LOG"
case "$decoded" in
  *"nohup"*) exit 42 ;;
  *"timeout --signal=TERM"*) : > "$CRABBOX_FAKE_HYDRATED"; exit 0 ;;
  *"cat"*".crabbox/actions/cbx_123.env"*)
    if [ -e "$CRABBOX_FAKE_HYDRATED" ]; then
      printf '%s\n' \
        'WORKSPACE=/work/cbx_123/repo' \
        'ENV_FILE=/home/crabbox/.crabbox/actions/cbx_123.env.sh'
    fi
    ;;
esac
/bin/cat >/dev/null || true
exit 0
`
	if err := os.WriteFile(sshPath, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_HYDRATED", hydratedPath)
	t.Setenv("CRABBOX_FAKE_STAGED_COMMAND", stagedCommandPath)
	captureWSLStage(t, strings.Repeat("a", 32), func(_ *wslStageSpool, target *SSHTarget, _ wslStageTiming, raw []byte) {
		_, _, command, _ := decodeWSLStage(t, raw)
		if err := os.WriteFile(stagedCommandPath, []byte(command), 0o600); err != nil {
			t.Fatal(err)
		}
		target.NoControlMaster = true
	})
	cfg := defaultConfig()
	cfg.TargetOS = targetWindows
	cfg.WindowsMode = windowsModeWSL2
	plan := localActionsHydrationPlan{
		leaseID: "cbx_123",
		workdir: "/work/cbx_123/repo",
		jobName: "hydrate",
		script:  "echo ok\n",
	}
	target := SSHTarget{User: "crabbox", Host: "127.0.0.1", Port: "22"}
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if _, err := app.executeLocalActionsHydration(context.Background(), cfg, Repo{Name: "repo"}, target, plan, time.Minute, false, false, false, nil); err != nil {
		logData, _ := os.ReadFile(logPath)
		t.Fatalf("%v\n%s", err, logData)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logData)
	if !strings.Contains(logText, "timeout --signal=TERM") || strings.Contains(logText, "nohup") {
		t.Fatalf("config-derived WSL2 target used the wrong hydration path:\n%s", logText)
	}
	if strings.Contains(logText, "CRABBOX_LOCAL_ACTIONS_NODE_PATH") {
		t.Fatal("hydration producer sourced the environment before consumer verification")
	}
	if probes, err := os.ReadFile(probeLog); err != nil || len(probes) == 0 {
		t.Fatalf("WSL2 fixture did not observe the Bash prerequisite: %q %v", probes, err)
	}
}

func TestExecuteLocalActionsHydrationUsesCallerPlainManifestMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	tests := []struct {
		name           string
		remoteURL      string
		syncBefore     bool
		wantPlain      bool
		deriveMode     bool
		fallback       string
		fallbackReason string
		wantError      string
	}{
		{name: "empty origin", wantPlain: true},
		{name: "SCP origin", remoteURL: "git@example.test:repo.git", wantPlain: true},
		{name: "promoted safe HTTP origin", remoteURL: "https://example.test/repo.git", syncBefore: true},
		{name: "production filesystem seed fallback", syncBefore: true, deriveMode: true, fallback: "seed", fallbackReason: "origin_unavailable"},
		{name: "production private HTTPS finalize fallback", syncBefore: true, deriveMode: true, fallback: "finalize-auth", fallbackReason: "origin_auth_required"},
		{name: "production HTTPS transport finalize fallback", syncBefore: true, deriveMode: true, fallback: "finalize-transport", fallbackReason: "origin_unavailable"},
		{name: "production non-auth HTTP seed failure", syncBefore: true, deriveMode: true, fallback: "seed-http-error", wantError: "remote git seed failed"},
		{name: "production marker spoof seed failure", syncBefore: true, deriveMode: true, fallback: "seed-marker", wantError: "remote git seed failed"},
		{name: "production missing branch finalize failure", syncBefore: true, deriveMode: true, fallback: "finalize-missing-branch", wantError: "remote sync finalize failed"},
		{name: "production marker spoof finalize failure", syncBefore: true, deriveMode: true, fallback: "finalize-marker", wantError: "remote sync finalize failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tools := filepath.Join(dir, "tools")
			hostile := filepath.Join(dir, "hostile")
			for _, path := range []string{tools, hostile} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			sshPath := filepath.Join(tools, "ssh")
			logPath := filepath.Join(dir, "ssh.log")
			countPath := filepath.Join(dir, "invalidations")
			hydratedPath := filepath.Join(dir, "hydrated")
			hostileMarker := filepath.Join(dir, "hostile-ran")
			hostileProfile := filepath.Join(dir, "hostile-profile")
			hostileGitConfig := filepath.Join(dir, "hostile.gitconfig")
			workRoot := filepath.Join(dir, "work")
			workdir := filepath.Join(workRoot, "cbx_123", "repo")
			fingerprint := filepath.Join(workdir, ".crabbox", "sync-fingerprint")
			if err := os.MkdirAll(filepath.Dir(fingerprint), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fingerprint, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			hostileScript := "#!/bin/sh\n: > \"$CRABBOX_HOSTILE_MARKER\"\nexit 97\n"
			for _, name := range []string{"bash", "git", "rm"} {
				if err := os.WriteFile(filepath.Join(hostile, name), []byte(hostileScript), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(hostileProfile, []byte(": > \"$CRABBOX_HOSTILE_MARKER\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hostileGitConfig, []byte("[broken\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			sshScript := `#!/bin/sh
remote=""
for arg do remote="$arg"; done
decoded="$remote"
decode_base64() {
  if [ "$(/usr/bin/uname -s)" = Darwin ]; then
    /usr/bin/base64 -D
  else
    /usr/bin/base64 -d
  fi
}
case "$remote" in
  *" -EncodedCommand "*)
    encoded=${remote##* }
    outer=$(printf '%s' "$encoded" | decode_base64 | /usr/bin/iconv -f UTF-16LE -t UTF-8)
    nested=$(printf '%s\n' "$outer" | /usr/bin/sed -n 's/.*FromBase64String("\([^"]*\)").*/\1/p' | /usr/bin/head -1)
    if [ -n "$nested" ]; then
      decoded=$(printf '%s' "$nested" | decode_base64)
    else
      decoded="$outer"
    fi
    ;;
esac
printf '%s\n---\n' "$decoded" >> "$CRABBOX_FAKE_SSH_LOG"
case "$decoded" in
  *"nohup sh -c"*) : > "$CRABBOX_FAKE_HYDRATED"; printf '123\n'; exit 0 ;;
  *"origin_git clone"*)
    case "$CRABBOX_FAKE_ORIGIN_FALLBACK" in
      seed)
        printf '%s\n' 'fatal: unable to access: Could not resolve host: example.test' >&2
        exit 78
        ;;
      seed-http-error)
        printf '%s\n' 'fatal: unable to access: The requested URL returned error: 500' >&2
        exit 78
        ;;
      seed-marker)
        printf '%s\n' 'CRABBOX_GIT_ORIGIN_FALLBACK:origin_unavailable' >&2
        exit 78
        ;;
    esac
    ;;
  *"origin_git fetch"*)
    case "$CRABBOX_FAKE_ORIGIN_FALLBACK" in
      finalize-auth)
        printf '%s\n' 'fatal: Authentication failed' >&2
        exit 78
        ;;
      finalize-transport)
        printf '%s\n' 'fatal: unable to access: Failed to connect to example.test' >&2
        exit 78
        ;;
      finalize-missing-branch)
        printf '%s\n' "fatal: couldn't find remote ref absent" >&2
        exit 78
        ;;
      finalize-marker)
        printf '%s\n' 'CRABBOX_GIT_ORIGIN_FALLBACK:origin_auth_required' >&2
        exit 78
        ;;
    esac
    ;;
  *"/bin/rm -f --"*sync-fingerprint*)
    count=0
    if [ -f "$CRABBOX_INVALIDATION_COUNT" ]; then
      count=$(/bin/cat "$CRABBOX_INVALIDATION_COUNT")
    fi
    count=$((count + 1))
    printf '%s\n' "$count" > "$CRABBOX_INVALIDATION_COUNT"
    case "$decoded" in
      *"/usr/bin/env -i PATH=/usr/bin:/bin"*)
        PATH="$CRABBOX_HOSTILE_PATH"
        BASH_ENV="$CRABBOX_HOSTILE_PROFILE"
        ENV="$CRABBOX_HOSTILE_PROFILE"
        GIT_CONFIG_GLOBAL="$CRABBOX_HOSTILE_GIT_CONFIG"
        export PATH BASH_ENV ENV GIT_CONFIG_GLOBAL
        ;;
    esac
    eval "$decoded" || exit $?
    if [ "$count" -eq 1 ]; then
      printf stale > "$CRABBOX_FINGERPRINT"
    fi
    exit 0
    ;;
  *"timeout --signal=TERM"*)
    : > "$CRABBOX_FAKE_HYDRATED"
    exit 0
    ;;
  *"cat"*".crabbox/actions/cbx_123.env"*)
    if [ -e "$CRABBOX_FAKE_HYDRATED" ]; then
      printf '%s\n' \
        "WORKSPACE=$CRABBOX_WORKDIR" \
        'ENV_FILE=/home/crabbox/.crabbox/actions/cbx_123.env.sh'
    fi
    ;;
esac
/bin/cat >/dev/null || true
exit 0
`
			if err := os.WriteFile(sshPath, []byte(sshScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tools, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
			t.Setenv("CRABBOX_INVALIDATION_COUNT", countPath)
			t.Setenv("CRABBOX_FAKE_HYDRATED", hydratedPath)
			t.Setenv("CRABBOX_HOSTILE_PATH", hostile)
			t.Setenv("CRABBOX_HOSTILE_PROFILE", hostileProfile)
			t.Setenv("CRABBOX_HOSTILE_GIT_CONFIG", hostileGitConfig)
			t.Setenv("CRABBOX_HOSTILE_MARKER", hostileMarker)
			t.Setenv("CRABBOX_FINGERPRINT", fingerprint)
			t.Setenv("CRABBOX_WORKDIR", workdir)
			t.Setenv("CRABBOX_FAKE_ORIGIN_FALLBACK", tt.fallback)

			root := filepath.Join(dir, "source")
			repo := Repo{Root: root, Name: "repo", RemoteURL: tt.remoteURL}
			if tt.deriveMode {
				fixture := newGitCoherenceFixture(t)
				root = fixture.source
				remoteURL := fixture.origin + ".missing"
				if tt.fallback != "seed" {
					remoteURL = "https://example.test/private.git"
				}
				repo = Repo{Root: root, Name: "repo", RemoteURL: remoteURL, Head: fixture.c, BaseRef: "main"}
				workflowPath := filepath.Join(root, ".github", "workflows", "hydrate.yml")
				if err := os.MkdirAll(filepath.Dir(workflowPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(workflowPath, []byte("jobs:\n  hydrate:\n    steps:\n      - run: echo ok\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.MkdirAll(root, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("content\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.syncBefore && !tt.deriveMode {
				for _, args := range [][]string{
					{"init"},
					{"config", "user.name", "Test"},
					{"config", "user.email", "test@example.test"},
					{"add", "tracked.txt"},
					{"commit", "-m", "test"},
				} {
					if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
						t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
					}
				}
				runGit(t, root, "update-ref", "refs/remotes/origin/main", gitOutput(root, "rev-parse", "HEAD"))
			}
			cfg := defaultConfig()
			cfg.TargetOS = targetLinux
			cfg.WorkRoot = workRoot
			if tt.deriveMode {
				cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
			} else if tt.syncBefore {
				repo.Head = gitOutput(root, "rev-parse", "HEAD")
				repo.BaseRef = "main"
			}
			plan := localActionsHydrationPlan{
				leaseID: "cbx_123",
				workdir: workdir,
				jobName: "hydrate",
				script:  "echo ok\n",
			}
			target := SSHTarget{User: "crabbox", Host: "127.0.0.1", Port: "22"}
			var stderr bytes.Buffer
			app := App{Stdout: io.Discard, Stderr: &stderr}
			plainManifest := classifyGitOrigin(repo.RemoteURL) != gitOriginRemoteAttemptSafe
			if plainManifest != tt.wantPlain {
				t.Fatalf("plain manifest=%t want=%t", plainManifest, tt.wantPlain)
			}
			if plainManifest {
				t.Setenv("CRABBOX_EXPECT_PLAIN", "1")
			} else {
				t.Setenv("CRABBOX_EXPECT_PLAIN", "0")
			}
			var hydrateErr error
			if tt.deriveMode {
				_, hydrateErr = app.hydrateActionsLocally(context.Background(), cfg, repo, target, "cbx_123", "", nil, time.Minute, false, true, nil)
			} else {
				_, hydrateErr = app.executeLocalActionsHydration(context.Background(), cfg, repo, target, plan, time.Minute, false, tt.syncBefore, plainManifest, nil)
			}
			if tt.wantError != "" {
				if hydrateErr == nil || !strings.Contains(hydrateErr.Error(), tt.wantError) {
					t.Fatalf("error=%v want containing %q", hydrateErr, tt.wantError)
				}
				return
			}
			if hydrateErr != nil {
				logData, _ := os.ReadFile(logPath)
				t.Fatalf("%v\n%s", hydrateErr, logData)
			}
			count, err := os.ReadFile(countPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(count)) != "2" {
				t.Fatalf("fingerprint invalidations=%q want 2", count)
			}
			if _, err := os.Stat(fingerprint); !os.IsNotExist(err) {
				t.Fatalf("fingerprint survived second invalidation: %v", err)
			}
			if _, err := os.Stat(hostileMarker); !os.IsNotExist(err) {
				t.Fatalf("hostile command or profile ran: %v", err)
			}
			logData, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(logData)
			wantHermeticInvalidations := 0
			if plainManifest {
				wantHermeticInvalidations = 2
			} else if tt.deriveMode {
				wantHermeticInvalidations = 1
			}
			if strings.Count(log, "/usr/bin/env -i PATH=/usr/bin:/bin") < wantHermeticInvalidations {
				t.Fatalf("fingerprint invalidations were not hermetic:\n%s", log)
			}
			if tt.deriveMode {
				if !strings.Contains(stderr.String(), "git origin fallback reason="+tt.fallbackReason) {
					t.Fatalf("production caller did not observe runtime fallback: %s", stderr.String())
				}
				if !strings.Contains(log, "protocol.allow=never") {
					t.Fatalf("production caller did not promote plain manifest mode:\n%s", log)
				}
			} else if tt.syncBefore {
				if plainManifest {
					for _, forbidden := range []string{"git clone ", "git fetch ", "git ls-files -z", "repair_origin", "refs/remotes/origin/"} {
						if strings.Contains(log, forbidden) {
							t.Fatalf("caller plain mode reached Git path %q:\n%s", forbidden, log)
						}
					}
					if !strings.Contains(log, "sync-manifest.") || !strings.Contains(log, "protocol.allow=never") {
						t.Fatalf("caller plain mode did not reach Actions sync:\n%s", log)
					}
				} else {
					for _, want := range []string{"git clone ", tt.remoteURL, "refs/remotes/origin/"} {
						if !strings.Contains(log, want) {
							t.Fatalf("eligible origin did not reach Git hydration %q:\n%s", want, log)
						}
					}
				}
			}
		})
	}
}

func TestHydrateActionsWithGitHubRunnerInvalidatesPrivateOriginHermetically(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	tools := filepath.Join(dir, "tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "ssh.log")
	dispatchedPath := filepath.Join(dir, "dispatched")
	sshScript := `#!/bin/sh
remote=""
for arg do remote="$arg"; done
printf '%s\n---\n' "$remote" >> "$CRABBOX_FAKE_SSH_LOG"
case "$remote" in
  *"systemctl show crabbox-actions-runner.service"*)
    printf '%s\n' '{"settings":{"agentId":19,"agentName":"crabbox-cbx-gh","gitHubUrl":"https://github.com/example/repo","poolName":"Default","ephemeral":true},"active":true}'
    ;;
  *"exact_git_root || exit 2"*"git remote get-url origin"*)
    printf '%s\n' 'https://github.com/example/repo.git'
    ;;
  *"cat"*".crabbox/actions/cbx_gh.env"*)
    if [ -e "$CRABBOX_FAKE_DISPATCHED" ]; then
      printf '%s\n' 'WORKSPACE=/work/cbx_gh/repo'
    fi
    ;;
esac
/bin/cat >/dev/null || true
exit 0
`
	ghScript := `#!/bin/sh
case "$*" in
  *registration-token*) printf '%s\n' test-token ;;
  *"actions/runners/19"*) printf '%s\n' '{"id":19,"name":"crabbox-cbx-gh","status":"online","busy":false,"labels":[{"name":"crabbox","type":"custom"},{"name":"crabbox-cbx-gh","type":"custom"},{"name":"crabbox-profile-default","type":"custom"},{"name":"crabbox-class-beast","type":"custom"}]}' ;;
  *"workflow run"*) : > "$CRABBOX_FAKE_DISPATCHED" ;;
esac
`
	if err := os.WriteFile(filepath.Join(tools, "ssh"), []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tools, "gh"), []byte(ghScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_LOG", logPath)
	t.Setenv("CRABBOX_FAKE_DISPATCHED", dispatchedPath)

	cfg := defaultConfig()
	cfg.Actions.Workflow = "hydrate.yml"
	repo := Repo{Root: dir, Name: "repo", RemoteURL: "ssh://git@example.test/repo.git"}
	target := SSHTarget{User: "crabbox", Host: "example.test", Port: "22", TargetOS: targetLinux}
	if err := ClaimLeaseForRepoProvider("cbx_gh", "", "aws", repo.Root, time.Minute, false); err != nil {
		t.Fatal(err)
	}
	inspections := 0
	owner := &workspaceOwner{
		key: workspaceOwnerKey("cbx_gh"), token: strings.Repeat("a", 64),
		transport: workspaceOwnerTransportFunc(func(_ context.Context, req workspaceOwnerRemoteRequest) (string, error) {
			if req.Action != workspaceOwnerInspect {
				t.Fatalf("unexpected owner action %s", req.Action)
			}
			claim, err := ReadLeaseClaim("cbx_gh")
			if err != nil || claim.ActionsWorkspace != nil {
				t.Fatalf("hydration consent published before child join: %v", err)
			}
			log, err := os.ReadFile(logPath)
			if err != nil || strings.Contains(string(log), "exact_git_root || exit 2") {
				t.Fatalf("origin probed before child join: %v", err)
			}
			inspections++
			if inspections == 1 {
				return "CHILD", nil
			}
			return "OWNED", nil
		}),
	}
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if _, err := app.hydrateActionsWithGitHubRunner(context.Background(), cfg, repo, target, "cbx_gh", "", GitHubRepo{Owner: "example", Name: "repo"}, "crabbox-cbx-gh", "main", nil, time.Minute, owner); err != nil {
		logData, _ := os.ReadFile(logPath)
		t.Fatalf("%v\n%s", err, logData)
	}
	bound, err := ReadLeaseClaim("cbx_gh")
	if err != nil || inspections != 2 || bound.ActionsRunner == nil || bound.ActionsRunner.RunnerID != 19 || bound.ActionsWorkspace == nil || bound.ActionsWorkspace.Origin != "https://github.com/example/repo" {
		t.Fatalf("verified producer did not bind after child join: inspections=%d err=%v", inspections, err)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	invalidations := 0
	for _, command := range strings.Split(string(logData), "---\n") {
		if strings.Contains(command, "/bin/rm -f --") && strings.Contains(command, "sync-fingerprint") {
			invalidations++
			for _, want := range []string{remoteJoin(cfg, "cbx_gh", "repo"), "/usr/bin/env -i PATH=/usr/bin:/bin LANG=C LC_ALL=C BASH_ENV=/dev/null ENV=/dev/null /bin/sh -c", "plain_git", "protocol.allow=never"} {
				if !strings.Contains(command, want) {
					t.Fatalf("GitHub runner invalidation missing %q:\n%s", want, command)
				}
			}
		}
	}
	if invalidations != 1 {
		t.Fatalf("GitHub runner fingerprint invalidations=%d want 1:\n%s", invalidations, logData)
	}
}

func TestLocalActionsHydrateScriptRejectsUnsupportedUses(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Uses: "docker/login-action@v3"}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("unsupported uses step accepted")
	}
}

func TestLocalActionsHydrateScriptRejectsUnsupportedCheckoutOptions(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Uses: "actions/checkout@v4", With: map[string]string{"submodules": "true"}}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("unsupported checkout option accepted")
	}
	if !strings.Contains(err.Error(), "--github-runner") {
		t.Fatalf("unsupported checkout option error should suggest GitHub fallback: %v", err)
	}
}

func TestLocalActionsHydrateScriptIgnoresCheckoutRefExpression(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Uses: "actions/checkout@v4", With: map[string]string{"ref": "${{ inputs.ref || github.ref }}"}}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err != nil {
		t.Fatalf("checkout ref expression should be ignored locally: %v", err)
	}
}

func TestLocalActionsHydrateScriptRejectsUnsupportedIf(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{If: "${{ inputs.enabled }}", Run: "echo nope"}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("unsupported if expression accepted")
	}
}

func TestLocalActionsHydrateScriptRejectsEnvIf(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{
			{Run: "printf 'RUN_TESTS=true\\n' >> \"$GITHUB_ENV\""},
			{If: "env.RUN_TESTS == 'true'", Run: "echo nope"},
		},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("env if expression accepted")
	}
}

func TestLocalActionsHydrateScriptEmptiesSecretsExpressions(t *testing.T) {
	got, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Run: "echo '${{ secrets.NPM_TOKEN }}' '${{ secrets.MISSING_TOKEN }}'"}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err != nil {
		t.Fatalf("secret expression should render empty locally: %v", err)
	}
	if strings.Contains(got, "${{") || !strings.Contains(got, "echo '' ''") {
		t.Fatalf("local hydrate script did not empty secret expressions:\n%s", got)
	}
}

func TestLocalActionsHydrateScriptRejectsComplexSecretsExpressions(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Run: "echo '${{ secrets.NPM_TOKEN != '' }}'"}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil || !strings.Contains(err.Error(), "--github-runner") {
		t.Fatalf("complex secret expression should require GitHub fallback: %v", err)
	}
}

func TestLocalActionsHydrateScriptRejectsUnsupportedExpression(t *testing.T) {
	_, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, localHydrateJob{
		Steps: []localHydrateStep{{Run: "echo '${{ matrix.node }}'"}},
	}, "hydrate", "cbx_123", nil, "/work/cbx_123/repo")
	if err == nil {
		t.Fatal("unsupported expression accepted")
	}
	if !strings.Contains(err.Error(), "--github-runner") {
		t.Fatalf("unsupported expression error should suggest GitHub fallback: %v", err)
	}
}

func TestLocalActionsHydrateScriptRejectsServicesAndContainers(t *testing.T) {
	serviceJob := localHydrateJob{
		Services: map[string]yaml.Node{"postgres": {}},
		Steps:    []localHydrateStep{{Run: "echo ok"}},
	}
	if _, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, serviceJob, "hydrate", "cbx_123", nil, "/work/cbx_123/repo"); err == nil {
		t.Fatal("service container job accepted")
	}
	containerJob := localHydrateJob{
		Container: yaml.Node{Kind: yaml.ScalarNode, Value: "node:22"},
		Steps:     []localHydrateStep{{Run: "echo ok"}},
	}
	if _, err := renderLocalActionsTestScript(defaultConfig(), Repo{Name: "repo"}, localHydrateWorkflow{}, containerJob, "hydrate", "cbx_123", nil, "/work/cbx_123/repo"); err == nil {
		t.Fatal("container job accepted")
	}
}

func TestAppendLocalHydrateRunStepAvoidsHeredocDelimiterCollision(t *testing.T) {
	var b strings.Builder
	if err := appendLocalHydrateRunStep(&b, "bash", "/work/repo", "cat <<'CRABBOX_STEP'\nhello\nCRABBOX_STEP"); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if !strings.Contains(got, "<<'CRABBOX_STEP_2'") {
		t.Fatalf("expected alternate heredoc delimiter in:\n%s", got)
	}
}

func TestLocalActionsRuntimeValidatesGoAndPythonVersions(t *testing.T) {
	got := localActionsRuntimeShell()
	for _, want := range []string{
		`awk '$1 == "go" { print $2; exit }' "$GITHUB_WORKSPACE/$requested"`,
		`case "$actual" in "go${major}.${minor}.${patch}") return 0 ;; esac`,
		`1) case "$actual" in "$want"|"$want".*) corepack enable >/dev/null 2>&1 || true; return 0 ;; esac ;;`,
		`found == "" && ($1 == selector || index($1, selector)==1) { found=$1 } END { if (found != "") print found }`,
		"actions/setup-go requested ${requested}, but installed",
		"actions/setup-python requested ${requested}, but installed",
		"rerun with --github-runner",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("runtime shell missing %q", want)
		}
	}
}

func TestParseActionsHydrationState(t *testing.T) {
	got := parseActionsHydrationState("WORKSPACE=/home/runner/work/repo/repo\nCOMMIT=0123456789abcdef0123456789abcdef01234567\nRUN_ID=123\nJOB=hydrate\nENV_FILE=/home/runner/.crabbox/actions/cbx-123.env.sh\nSERVICES_FILE=/home/runner/.crabbox/actions/cbx-123.services\nREADY_AT=2026-05-01T00:00:00Z\n")
	if got.Workspace != "/home/runner/work/repo/repo" || got.Commit != "0123456789abcdef0123456789abcdef01234567" || got.RunID != "123" || got.Job != "hydrate" || got.EnvFile == "" || got.ServicesFile == "" || got.ReadyAt == "" {
		t.Fatalf("unexpected hydration state: %#v", got)
	}
}

func TestNormalizeActionsHydrationStateForNativeWindows(t *testing.T) {
	got := normalizeActionsHydrationStateForTarget(SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}, actionsHydrationState{
		Workspace:    "/c/Users/runner/actions-runner/_work/openclaw/openclaw",
		EnvFile:      "/c/Users/runner/.crabbox/actions/cbx-123.env.sh",
		ServicesFile: "/c/Users/runner/.crabbox/actions/cbx-123.services",
	})
	if got.Workspace != `C:\Users\runner\actions-runner\_work\openclaw\openclaw` || got.EnvFile != `C:\Users\runner\.crabbox\actions\cbx-123.env.sh` || got.ServicesFile != `C:\Users\runner\.crabbox\actions\cbx-123.services` {
		t.Fatalf("unexpected normalized state: %#v", got)
	}
}

func TestActionsHydrationStatePathMatchesWorkflowInput(t *testing.T) {
	got := actionsHydrationStatePath("cbx_123")
	if got != ".crabbox/actions/cbx_123.env" {
		t.Fatalf("state path=%q", got)
	}
}

func TestRemoteClearActionsHydrationStateRemovesReadyAndStop(t *testing.T) {
	got := remoteClearActionsHydrationState("cbx_123")
	for _, want := range []string{
		".crabbox/actions/cbx_123.env",
		".crabbox/actions/cbx_123.env.sh",
		".crabbox/actions/cbx_123.services",
		".crabbox/actions/cbx_123.stop",
		".crabbox/actions/cbx_123.local.sh",
		".crabbox/actions/cbx_123.local.log",
		".crabbox/actions/cbx_123.local.exit",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("clear command %q missing %q", got, want)
		}
	}
}

func TestRemoteInvalidateActionsHydrationMarkerPreservesBookkeeping(t *testing.T) {
	leaseID := "cbx_123"
	bookkeepingPaths := []string{
		actionsHydrationEnvPath(leaseID),
		actionsHydrationServicesPath(leaseID),
		actionsHydrationStopPath(leaseID),
		actionsHydrationLocalScriptPath(leaseID),
		actionsHydrationLocalLogPath(leaseID),
		actionsHydrationLocalExitPath(leaseID),
	}
	t.Run("posix", func(t *testing.T) {
		got := remoteInvalidateActionsHydrationMarkerForTarget(SSHTarget{TargetOS: targetLinux}, leaseID)
		if !strings.Contains(got, actionsHydrationStatePath(leaseID)) {
			t.Fatalf("invalidate command missing readiness marker:\n%s", got)
		}
		for _, path := range bookkeepingPaths {
			if strings.Contains(got, path) {
				t.Fatalf("invalidate command removes bookkeeping path %q:\n%s", path, got)
			}
		}
	})
	t.Run("windows", func(t *testing.T) {
		target := SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}
		got := decodePowerShellCommand(t, remoteInvalidateActionsHydrationMarkerForTarget(target, leaseID))
		if !strings.Contains(got, windowsActionsHydrationPath(actionsHydrationStatePath(leaseID))) {
			t.Fatalf("invalidate command missing readiness marker:\n%s", got)
		}
		for _, want := range []string{`$ErrorActionPreference = "Stop"`, "Test-Path -LiteralPath $path", "Remove-Item -LiteralPath $path -Force -ErrorAction Stop"} {
			if !strings.Contains(got, want) {
				t.Fatalf("invalidate command missing fail-closed operation %q:\n%s", want, got)
			}
		}
		for _, path := range bookkeepingPaths {
			if strings.Contains(got, windowsActionsHydrationPath(path)) {
				t.Fatalf("invalidate command removes bookkeeping path %q:\n%s", path, got)
			}
		}
	})
}

func TestRemoteWriteActionsHydrationStopMatchesWorkflowInput(t *testing.T) {
	got := remoteWriteActionsHydrationStop("cbx_123")
	for _, want := range []string{
		".crabbox/actions",
		".crabbox/actions/cbx_123.stop",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stop command %q missing %q", got, want)
		}
	}
}

func TestWindowsActionsHydrationMarkerCommandsUseProgramData(t *testing.T) {
	target := targetWithConfigDefaults(SSHTarget{}, Config{TargetOS: targetWindows, WindowsMode: windowsModeNormal})
	for name, command := range map[string]string{
		"read":       remoteReadActionsHydrationStateForTarget(target, "cbx_123"),
		"invalidate": remoteInvalidateActionsHydrationMarkerForTarget(target, "cbx_123"),
		"clear":      remoteClearActionsHydrationStateForTarget(target, "cbx_123"),
		"stop":       remoteWriteActionsHydrationStopForTarget(target, "cbx_123"),
	} {
		decoded := decodePowerShellCommand(t, command)
		for _, want := range []string{`C:\ProgramData\crabbox\actions`, `cbx_123`} {
			if !strings.Contains(decoded, want) {
				t.Fatalf("%s command missing %q in:\n%s", name, want, decoded)
			}
		}
		if strings.Contains(decoded, `$HOME`) {
			t.Fatalf("%s command should not use profile-relative HOME paths:\n%s", name, decoded)
		}
	}
}

func TestActionsHydrationStopIsWrittenForNativeWindowsTargets(t *testing.T) {
	target := SSHTarget{Host: "203.0.113.10", TargetOS: targetWindows, WindowsMode: windowsModeNormal}
	if !shouldWriteActionsHydrationStop("cbx_123", target) {
		t.Fatal("native Windows hydrated runners must receive the stop marker")
	}
	if shouldWriteActionsHydrationStop("", target) {
		t.Fatal("empty lease id should not write a stop marker")
	}
	target.Host = ""
	if shouldWriteActionsHydrationStop("cbx_123", target) {
		t.Fatal("missing SSH target should not write a stop marker")
	}
}

func TestLocalActionsRemoteCommandsQuoteLeasePaths(t *testing.T) {
	leaseID := "lease id;touch nope"
	for name, tc := range map[string]struct {
		got  string
		want string
	}{
		"install":    {remoteInstallLocalActionsHydrateScript(leaseID), "\"$HOME\"/" + shellQuote(actionsHydrationLocalScriptPath(leaseID))},
		"foreground": {remoteRunLocalActionsHydrateScriptForeground(leaseID, time.Minute), "\"$HOME\"/" + shellQuote(actionsHydrationLocalLogPath(leaseID))},
		"status":     {remoteLocalActionsHydrateStatus(leaseID, "123"), "\"$HOME\"/" + shellQuote(actionsHydrationLocalExitPath(leaseID))},
	} {
		if strings.Contains(tc.got, "$HOME/.crabbox") {
			t.Fatalf("%s command should quote HOME-relative paths:\n%s", name, tc.got)
		}
		if !strings.Contains(tc.got, tc.want) {
			t.Fatalf("%s command missing quoted path %q:\n%s", name, tc.want, tc.got)
		}
	}
	payload := remoteLocalActionsHydrateBackgroundPayload(leaseID)
	wantLog := "\"$HOME\"/" + shellQuote(actionsHydrationLocalLogPath(leaseID))
	if !strings.Contains(payload, wantLog) || !strings.Contains(remoteStartLocalActionsHydrateScript(leaseID), shellQuote(payload)) {
		t.Fatalf("background hydrate command did not preserve nested path quoting:\npayload=%s\nstart=%s", payload, remoteStartLocalActionsHydrateScript(leaseID))
	}
}

func TestActionsHydrationOwnerMonitorGeneration(t *testing.T) {
	leaseID := "cbx_123"
	ownerA := &workspaceOwner{key: strings.Repeat("a", 64), token: strings.Repeat("b", 64)}
	ownerB := &workspaceOwner{key: ownerA.key, token: strings.Repeat("c", 64)}
	markerA := actionsHydrationOwnerMonitorStopPath(leaseID, ownerA.token)
	markerB := actionsHydrationOwnerMonitorStopPath(leaseID, ownerB.token)
	if markerA == markerB {
		t.Fatal("Actions owner monitor stop markers must be generation-specific")
	}

	posix := remoteActionsHydrationMonitorForTarget(SSHTarget{TargetOS: targetLinux}, leaseID, 90*time.Second, ownerB)
	for _, want := range []string{actionsHydrationStatePath(leaseID), markerB, ownerB.key + ".owner", "state_expiry", "systemctl stop crabbox-actions-runner.service", "[R]unner.Worker", "exit 125"} {
		if !strings.Contains(posix, want) {
			t.Fatalf("POSIX owner monitor missing %q:\n%s", want, posix)
		}
	}
	if strings.Contains(posix, markerA) {
		t.Fatalf("POSIX generation B monitor watches generation A cancellation:\n%s", posix)
	}
	if cancelA := remoteCancelActionsHydrationMonitorForTarget(SSHTarget{TargetOS: targetLinux}, leaseID, ownerA); !strings.Contains(cancelA, markerA) || strings.Contains(cancelA, markerB) {
		t.Fatalf("POSIX generation A cancellation is not isolated:\n%s", cancelA)
	}
	if prepareB := remotePrepareActionsHydrationMonitorForTarget(SSHTarget{TargetOS: targetLinux}, leaseID, ownerB); !strings.Contains(prepareB, markerB) || strings.Contains(prepareB, markerA) {
		t.Fatalf("POSIX generation B preparation is not isolated:\n%s", prepareB)
	}

	windowsTarget := SSHTarget{TargetOS: targetWindows, WindowsMode: windowsModeNormal}
	windows := decodePowerShellCommand(t, remoteActionsHydrationMonitorForTarget(windowsTarget, leaseID, 90*time.Second, ownerB))
	for _, want := range []string{windowsActionsHydrationPath(actionsHydrationStatePath(leaseID)), windowsActionsHydrationPath(markerB), ownerB.key + ".owner", "Stop-CrabboxRunner", "Runner.Worker", "ToUnixTimeSeconds()", "exit 125"} {
		if !strings.Contains(windows, want) {
			t.Fatalf("Windows owner monitor missing %q:\n%s", want, windows)
		}
	}
	if strings.Contains(windows, windowsActionsHydrationPath(markerA)) {
		t.Fatalf("Windows generation B monitor watches generation A cancellation:\n%s", windows)
	}
	windowsCancelA := decodePowerShellCommand(t, remoteCancelActionsHydrationMonitorForTarget(windowsTarget, leaseID, ownerA))
	if !strings.Contains(windowsCancelA, windowsActionsHydrationPath(markerA)) || strings.Contains(windowsCancelA, windowsActionsHydrationPath(markerB)) {
		t.Fatalf("Windows generation A cancellation is not isolated:\n%s", windowsCancelA)
	}
	windowsPrepareB := decodePowerShellCommand(t, remotePrepareActionsHydrationMonitorForTarget(windowsTarget, leaseID, ownerB))
	if !strings.Contains(windowsPrepareB, windowsActionsHydrationPath(markerB)) || strings.Contains(windowsPrepareB, windowsActionsHydrationPath(markerA)) {
		t.Fatalf("Windows generation B preparation is not isolated:\n%s", windowsPrepareB)
	}
	if clear := remoteClearActionsHydrationState(leaseID); strings.Contains(clear, "owner-monitor-stop") {
		t.Fatalf("broad POSIX hydration cleanup removed generation-specific monitor state:\n%s", clear)
	}
	if clear := decodePowerShellCommand(t, remoteClearActionsHydrationStateForTarget(windowsTarget, leaseID)); strings.Contains(clear, "owner-monitor-stop") {
		t.Fatalf("broad Windows hydration cleanup removed generation-specific monitor state:\n%s", clear)
	}
}

func TestRemoteRunLocalActionsHydrateScriptForegroundUsesTimeoutAndLog(t *testing.T) {
	got := remoteRunLocalActionsHydrateScriptForeground("cbx_123", 90*time.Second)
	for _, want := range []string{
		"timeout --signal=TERM --kill-after=10s \"$1\"",
		"'90s'",
		"tee",
		"PIPESTATUS",
		actionsHydrationLocalLogPath("cbx_123"),
		actionsHydrationLocalExitPath("cbx_123"),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("foreground hydrate command missing %q:\n%s", want, got)
		}
	}
}

func TestRemoteEnsureLocalActionsRunEnvPersistsNodePath(t *testing.T) {
	got := remoteEnsureLocalActionsRunEnv("cbx_123", "/home/crabbox/.crabbox/actions/cbx_123.env.sh")
	for _, want := range []string{
		"CRABBOX_LOCAL_ACTIONS_NODE_PATH",
		`export PATH="${RUNNER_TOOL_CACHE}/node/bin:$PATH"`,
		"/home/crabbox/.crabbox/actions/cbx_123.env.sh",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("ensure env command missing %q:\n%s", want, got)
		}
	}
}

func TestActionsRunURLIgnoresLocalRunIDs(t *testing.T) {
	repo := GitHubRepo{Owner: "example-org", Name: "my-app"}
	if got := actionsRunURL(repo, "local-cbx_123"); got != "" {
		t.Fatalf("actionsRunURL(local)=%q, want empty", got)
	}
	if got := actionsRunURL(repo, "123456"); got != "https://github.com/example-org/my-app/actions/runs/123456" {
		t.Fatalf("actionsRunURL=%q", got)
	}
}

func TestClearActionsHydrationStateRetriesTransientSSHTransportFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh")
	callsPath := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf 'call\n' >> "$CRABBOX_FAKE_SSH_CALLS"
if [ "$(wc -l < "$CRABBOX_FAKE_SSH_CALLS")" -eq 1 ]; then
  printf 'gateway temporarily unavailable\n' >&2
  exit 255
fi
exit 0
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_CALLS", callsPath)
	originalDelay := idempotentSSHRetryDelay
	idempotentSSHRetryDelay = 0
	t.Cleanup(func() { idempotentSSHRetryDelay = originalDelay })

	err := clearActionsHydrationState(context.Background(), SSHTarget{
		User: "crabbox",
		Host: "gateway.example",
		Port: "22",
	}, "cbx_123")
	if err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(calls), "call\n"); got != 2 {
		t.Fatalf("ssh calls=%d want 2", got)
	}
}

func TestClearActionsHydrationStateBoundsRetryAndRedactsDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh")
	callsPath := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf 'call\n' >> "$CRABBOX_FAKE_SSH_CALLS"
printf 'permission denied for opaque-access-token@gateway.example\n' >&2
exit 255
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_SSH_CALLS", callsPath)
	originalDelay := idempotentSSHRetryDelay
	idempotentSSHRetryDelay = 0
	t.Cleanup(func() { idempotentSSHRetryDelay = originalDelay })

	err := clearActionsHydrationState(context.Background(), SSHTarget{
		User:       "opaque-access-token",
		Host:       "gateway.example",
		Port:       "22",
		AuthSecret: true,
	}, "cbx_123")
	if err == nil {
		t.Fatal("expected persistent transport failure")
	}
	if got := err.Error(); strings.Contains(got, "opaque-access-token") ||
		!strings.Contains(got, "[redacted]@gateway.example") ||
		!strings.Contains(got, "exit status 255") {
		t.Fatalf("error=%q", got)
	}
	calls, readErr := os.ReadFile(callsPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := strings.Count(string(calls), "call\n"); got != 2 {
		t.Fatalf("ssh calls=%d want 2", got)
	}
}

func TestActionsHydrationWaitsHonorCancellationDuringBackoff(t *testing.T) {
	// Prove cancel is observed during the inter-attempt backoff, not only at
	// the top of the loop. Fake ssh always fails so wait enters the sleep.
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	sshPath := filepath.Join(dir, "ssh")
	script := `#!/bin/sh
exit 255
`
	if err := os.WriteFile(sshPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	target := SSHTarget{User: "crabbox", Host: "private.example", Port: "22"}

	tests := []struct {
		name string
		wait func(context.Context, io.Writer) error
	}{
		{
			name: "remote",
			wait: func(ctx context.Context, stderr io.Writer) error {
				_, err := waitForActionsHydration(ctx, target, "cbx_123", "", time.Minute, stderr)
				return err
			},
		},
		{
			name: "local",
			wait: func(ctx context.Context, stderr io.Writer) error {
				_, err := waitForLocalActionsHydration(ctx, target, "cbx_123", "", "1", time.Minute, stderr)
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			progress := &sshWaitProgressSignal{ready: make(chan struct{})}
			errCh := make(chan error, 1)
			go func() {
				errCh <- test.wait(ctx, progress)
			}()

			select {
			case <-progress.ready:
				// Progress is written after the failed probe and immediately before backoff.
			case err := <-errCh:
				t.Fatalf("hydration wait returned before backoff: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("hydration wait did not reach the backoff")
			}
			cancel()

			select {
			case err := <-errCh:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("hydration wait returned %v, want context.Canceled", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("hydration wait did not return within 3s after cancel; still blocked on bare sleep")
			}
		})
	}
}

func TestActionsWorkflowHelperSelectors(t *testing.T) {
	for _, surface := range []struct {
		name     string
		register func(*flag.FlagSet) actionsWorkflowFlagValues
		names    []string
	}{
		{"hydrate", registerActionsHydrateWorkflowFlags, []string{"repo", "workflow", "job", "ref"}},
		{"dispatch", registerActionsDispatchWorkflowFlags, []string{"repo", "workflow", "ref"}},
		{"register", func(fs *flag.FlagSet) actionsWorkflowFlagValues {
			return actionsWorkflowFlagValues{Repo: registerActionsRepoFlag(fs)}
		}, []string{"repo"}},
	} {
		for _, raw := range []*string{nil, new(""), new("prior"), new(" raw ")} {
			for _, synthesized := range []bool{false, true} {
				cfg := baseConfig()
				cfg.Actions.Repo = "prior"
				cfg.Actions.Workflow = "prior"
				cfg.Actions.Job = "prior"
				cfg.Actions.Ref = "prior"
				cfg.Actions.Fields = []string{"config=1"}
				markSynthesizedFlagInputs(&cfg, synthesized)
				want := cfg
				fs := flag.NewFlagSet("fixture", flag.ContinueOnError)
				values := surface.register(fs)
				var names []string
				fs.VisitAll(func(f *flag.Flag) {
					names = append(names, f.Name)
					if f.DefValue != "" || f.Value.(flag.Getter).Get() != "" {
						t.Fatal("selector did not register empty default")
					}
				})
				if len(names) != len(surface.names) {
					t.Fatal("surface gained flags")
				}
				for _, name := range surface.names {
					if fs.Lookup(name) == nil {
						t.Fatal("missing selector")
					}
					if raw != nil {
						if err := fs.Set(name, *raw); err != nil {
							t.Fatal(err)
						}
					}
					if raw != nil && *raw != "" {
						switch name {
						case "repo":
							want.Actions.Repo = *raw
						case "workflow":
							want.Actions.Workflow = *raw
						case "job":
							want.Actions.Job = *raw
						case "ref":
							want.Actions.Ref = *raw
						}
					}
				}
				recordConfigInput(&want, configInputGeneric, configInputFlag, raw != nil && *raw != "")
				values.Apply(&cfg)
				if !reflect.DeepEqual(cfg, want) {
					t.Fatalf("%s raw=%v synthesized=%v", surface.name, raw, synthesized)
				}
			}
		}
	}
}

func TestActionsWorkflowHelperFieldAliases(t *testing.T) {
	fs := flag.NewFlagSet("fields", flag.ContinueOnError)
	fields := registerActionsInputFields(fs)
	if fields == nil || *fields == nil || fs.Lookup("f").Value != fs.Lookup("field").Value {
		t.Fatal("aliases/storage shape")
	}
	cfg := baseConfig()
	cfg.Actions.Fields = []string{"a=config", "keep=1"}
	before := append([]string(nil), cfg.Actions.Fields...)
	if err := fs.Parse([]string{"-f", "a=cli", "--field", " raw,field ", "-f", "", "--field", "a=last"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"a=cli", " raw,field ", "", "a=last"}
	if !reflect.DeepEqual([]string(*fields), want) {
		t.Fatal("raw aliases changed")
	}
	if !reflect.DeepEqual(cfg.Actions.Fields, before) {
		t.Fatal("parsing merged into configuration")
	}
	hydrated := mergeWorkflowInputFields(cfg.Actions.Fields, *fields)
	if !reflect.DeepEqual(hydrated, []string{"a=last", "keep=1", " raw,field ", ""}) {
		t.Fatalf("hydration merge=%#v", hydrated)
	}
	// Standalone dispatch's boundary remains the raw list, without invoking the command.
	if !reflect.DeepEqual([]string(*fields), want) {
		t.Fatal("hydration mutated standalone input")
	}
	copy := fs.Lookup("field").Value.(flag.Getter).Get().([]string)
	copy[0] = "changed"
	if (*fields)[0] != "a=cli" {
		t.Fatal("Getter shares")
	}
}

func renderLocalActionsTestScript(cfg Config, repo Repo, workflow localHydrateWorkflow, job localHydrateJob, jobName, leaseID string, fields []string, workdir string) (string, error) {
	if err := validateLocalHydrateJob(job); err != nil {
		return "", err
	}
	prepareLocalActionsSources(repo.Root, &workflow, &job)
	return localActionsHydrateScript(cfg, repo, workflow, job, jobName, leaseID, fields, workdir)
}

func TestPrepareLocalActionsHydrationBindsBeforeBranchSelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native POSIX SSH fixture")
	}
	tests := []struct {
		name     string
		initial  string
		inverse  bool
		absolute bool
		wantErr  string
	}{
		{name: "newly-true-valid", initial: "valid"},
		{name: "newly-true-missing", initial: "missing", wantErr: "not readable"},
		{name: "newly-true-malformed", initial: "malformed", wantErr: "yaml:"},
		{name: "newly-false-missing", initial: "missing", inverse: true},
		{name: "absolute-skipped-missing", initial: "missing", absolute: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			remoteHome := filepath.Join(root, "remote ")
			if err := os.Mkdir(remoteHome, 0o700); err != nil {
				t.Fatal(err)
			}
			remoteHome, err := filepath.EvalSymlinks(remoteHome)
			if err != nil {
				t.Fatal(err)
			}
			cfg := baseConfig()
			cfg.WorkRoot = "work"
			if tt.absolute {
				cfg.WorkRoot = filepath.Join(remoteHome, "work")
			}
			cfg.Actions.Repo = "example/repo"
			cfg.Actions.Workflow = ".github/workflows/hydrate.yml"
			cfg.Actions.Job = "hydrate"
			const leaseID = "cbx_prepared"
			repo := Repo{Root: filepath.Join(root, "source"), Name: "repo", Head: strings.Repeat("a", 40)}
			workdir := remoteJoin(cfg, leaseID, repo.Name)
			condition := "steps.pick.outputs.where != '" + workdir + "'"
			if tt.inverse {
				condition = "steps.pick.outputs.where == '" + workdir + "'"
			} else if tt.absolute {
				condition = "false"
			}
			workflow := fmt.Sprintf(`jobs:
  hydrate:
    steps:
      - id: pick
        run: echo "where=${{ github.workspace }}" >> "$GITHUB_OUTPUT"
      - if: %q
        uses: ./conditional
      - if: "false"
        uses: ./cycle
`, condition)
			mustWriteTestFile(t, filepath.Join(repo.Root, cfg.Actions.Workflow), workflow)
			mustWriteTestFile(t, filepath.Join(repo.Root, "cycle", "action.yml"), "runs:\n  using: composite\n  steps:\n    - uses: ./cycle\n")
			mustWriteTestFile(t, filepath.Join(repo.Root, "proof.lock"), "original lock\n")
			actionPath := filepath.Join(repo.Root, "conditional", "action.yml")
			switch tt.initial {
			case "valid":
				mustWriteTestFile(t, actionPath, "runs:\n  using: composite\n  steps:\n    - run: echo original-${{ hashFiles('proof.lock') }}\n")
			case "malformed":
				mustWriteTestFile(t, actionPath, "runs: [\n")
			}
			changed := installActionsSourceMutationSSH(t, remoteHome, repo.Root)
			target := SSHTarget{User: "fixture", Host: "127.0.0.1", Port: "22", TargetOS: targetLinux, NoControlMaster: true}
			plan, err := prepareLocalActionsHydration(t.Context(), cfg, repo, target, leaseID, "hydrate", nil)
			if !tt.absolute {
				workdir = remoteHome + "/" + workdir
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("selected source lost its captured error after late repair: error=%v, want=%q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Errorf("bound branch selection failed: %v", err)
			} else {
				if plan.workdir != workdir {
					t.Errorf("workspace=%q, want=%q", plan.workdir, workdir)
				}
				if tt.initial == "valid" {
					want := "original-71f9ede0b30ceb06be7311abdc774e38756c24180b2b5f88fedfe4694024c977"
					if !strings.Contains(plan.script, want) || strings.Contains(plan.script, "mutated") {
						t.Errorf("bound renderer did not retain prepared source %q", want)
					}
				} else if strings.Contains(plan.script, "local actions: ./conditional") {
					t.Error("bound renderer retained an unselected action")
				}
			}
			if tt.absolute {
				if _, statErr := os.Stat(changed); !os.IsNotExist(statErr) {
					t.Errorf("absolute workspace unexpectedly ran a binding probe: %v", statErr)
				}
			} else {
				requireWorkspaceFile(t, changed, "changed\n")
			}
		})
	}
}

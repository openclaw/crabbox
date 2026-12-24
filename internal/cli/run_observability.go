package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func maybePrintEnvForwardingSummary(w io.Writer, provider, behavior string, allow []string, env map[string]string) {
	if strings.TrimSpace(os.Getenv("CRABBOX_ENV_ALLOW")) == "" {
		return
	}
	printEnvForwardingSummary(w, provider, behavior, allow, env)
}

func printEnvForwardingSummary(w io.Writer, provider, behavior string, allow []string, env map[string]string) {
	if w == nil {
		return
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]string, 0, len(names))
	for _, name := range names {
		entries = append(entries, envMetadata(name, env[name]))
	}
	if len(entries) == 0 {
		fmt.Fprintf(w, "env forwarding provider=%s behavior=%s matched=none allow=%s\n", provider, behavior, strings.Join(allow, ","))
		return
	}
	fmt.Fprintf(w, "env forwarding provider=%s behavior=%s vars=%s\n", provider, behavior, strings.Join(entries, ","))
}

func PrintEnvForwardingSummary(w io.Writer, provider, behavior string, allow []string, env map[string]string) {
	printEnvForwardingSummary(w, provider, behavior, allow, env)
}

func envMetadata(name, value string) string {
	state := "set"
	if value == "" {
		state = "empty"
	}
	if envNameLooksSecret(name) {
		return fmt.Sprintf("%s=%s len=%d secret=true", name, state, len(value))
	}
	return fmt.Sprintf("%s=%s", name, state)
}

func envNameLooksSecret(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASS", "CREDENTIAL", "AUTH"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

func printRunContextSummary(w io.Writer, coord *CoordinatorClient, cfg Config, server Server, target SSHTarget, leaseID, runID, historyRunID, workdir string, hydrated bool, actionsURL string) {
	if w == nil {
		return
	}
	workspace := "raw"
	if hydrated {
		workspace = "actions-hydrated"
	}
	fmt.Fprintln(w, "run context:")
	fmt.Fprintf(w, "  run=%s portal=%s logs=%s\n", blank(runID, "-"), runPortalURL(coord, historyRunID), runLogsURL(coord, historyRunID))
	fmt.Fprintf(w, "  lease=%s slug=%s provider=%s target=%s type=%s\n", leaseID, blank(ServerSlug(server), "-"), cfg.Provider, blank(target.TargetOS, cfg.TargetOS), server.ServerType.Name)
	printImageEvidence(w, server.ImageEvidence)
	fmt.Fprintf(w, "  ssh=%s@%s:%s ip=%s\n", redactedSSHUser(cfg, server, target), target.Host, target.Port, blank(server.PublicNet.IPv4.IP, target.Host))
	fmt.Fprintf(w, "  workdir=%s workspace=%s actions=%s\n", workdir, workspace, blank(actionsURL, "-"))
}

func printKeepOnFailureSSHHint(w io.Writer, cfg Config, leaseID string, server Server, target SSHTarget) {
	if w == nil {
		return
	}
	id := firstNonBlank(ServerSlug(server), leaseID)
	expires := blank(LeaseLabelTimeDisplay(server.Labels["expires_at"]), server.Labels["expires_at"])
	if expires == "" {
		expires = "idle/ttl"
	}
	fmt.Fprintf(w, "keep-on-failure: kept lease=%s slug=%s expires=%s idle_timeout=%s ttl=%s\n", leaseID, blank(ServerSlug(server), "-"), expires, cfg.IdleTimeout, cfg.TTL)
	fmt.Fprintf(w, "inspect: crabbox inspect --provider %s --id %s\n", displayShellArg(cfg.Provider), displayShellArg(id))
	fmt.Fprintf(w, "ssh: crabbox ssh --provider %s --id %s\n", displayShellArg(cfg.Provider), displayShellArg(id))
	if target.Host != "" && !target.AuthSecret {
		fmt.Fprintf(w, "ssh-direct: %s\n", sshCommandLine(target, false))
	}
	if target.AuthSecret {
		fmt.Fprintf(w, "ssh-direct: crabbox ssh --provider %s --id %s --show-secret\n", displayShellArg(cfg.Provider), displayShellArg(id))
	}
	fmt.Fprintf(w, "stop: crabbox stop --provider %s %s\n", displayShellArg(cfg.Provider), displayShellArg(id))
}

// DelegatedRunHints are provider-formatted commands printed for a sandbox kept after a failed delegated run, for a
// provider whose commands need more than the provider and id (an endpoint-bound lease, for example). An empty field
// prints the generic command.
type DelegatedRunHints struct {
	// Rerun is the full rerun command, ending with "-- <command>".
	Rerun string
	// Stop is the full stop command.
	Stop string
}

func printKeepOnFailureDelegatedHint(w io.Writer, provider, leaseID, slug string, idleTimeout, ttl time.Duration, hints DelegatedRunHints) {
	if w == nil {
		return
	}
	id := firstNonBlank(slug, leaseID)
	fmt.Fprintf(w, "keep-on-failure: kept lease=%s slug=%s expires=idle/ttl idle_timeout=%s ttl=%s\n", leaseID, blank(slug, "-"), idleTimeout, ttl)
	if hints.Rerun != "" {
		fmt.Fprintf(w, "rerun: %s\n", hints.Rerun)
	} else {
		fmt.Fprintf(w, "rerun: crabbox run --provider %s --id %s -- <command>\n", displayShellArg(provider), displayShellArg(id))
	}
	if hints.Stop != "" {
		fmt.Fprintf(w, "stop: %s\n", hints.Stop)
	} else {
		fmt.Fprintf(w, "stop: crabbox stop --provider %s %s\n", displayShellArg(provider), displayShellArg(id))
	}
}

func HandleDelegatedRunFailure(w io.Writer, req RunRequest, provider, leaseID, slug string, idleTimeout, ttl time.Duration, acquired bool, shouldStop *bool) {
	HandleDelegatedRunFailureWithHints(w, req, provider, leaseID, slug, idleTimeout, ttl, acquired, shouldStop, DelegatedRunHints{})
}

// HandleDelegatedRunFailureWithHints is HandleDelegatedRunFailure with the provider's own rerun and stop commands.
func HandleDelegatedRunFailureWithHints(w io.Writer, req RunRequest, provider, leaseID, slug string, idleTimeout, ttl time.Duration, acquired bool, shouldStop *bool, hints DelegatedRunHints) {
	if !req.KeepOnFailure {
		return
	}
	if acquired && !req.Keep && shouldStop != nil {
		*shouldStop = false
	}
	printKeepOnFailureDelegatedHint(w, provider, leaseID, slug, idleTimeout, ttl, hints)
}

func displayShellArg(value string) string {
	words := readableShellWords([]string{value})
	if len(words) == 0 {
		return "''"
	}
	return words[0]
}

func runPortalURL(coord *CoordinatorClient, runID string) string {
	if coord == nil || coord.BaseURL == "" || runID == "" {
		return "-"
	}
	return strings.TrimRight(redactedConfigURL(coord.BaseURL), "/") + "/portal/runs/" + url.PathEscape(runID)
}

func runLogsURL(coord *CoordinatorClient, runID string) string {
	if coord == nil || coord.BaseURL == "" || runID == "" {
		return "-"
	}
	return strings.TrimRight(redactedConfigURL(coord.BaseURL), "/") + "/v1/runs/" + url.PathEscape(runID) + "/logs"
}

func printRemoteCapabilityPreflight(ctx context.Context, w io.Writer, cfg Config, server Server, target SSHTarget, leaseID, workdir string, envFiles []string, hydrated bool, actionsURL string, hydrateSupported bool, env map[string]string) error {
	if w == nil {
		return nil
	}
	for _, line := range remotePreflightWorkspaceLines(cfg, target, leaseID, workdir, hydrated, actionsURL, hydrateSupported) {
		fmt.Fprintln(w, line)
	}
	tools := preflightToolsForTarget(target, cfg.Run.PreflightTools)
	platformRequested := false
	for _, tool := range tools {
		platformRequested = platformRequested || tool == macOSPlatformPreflightTool
	}
	if cfg.architectureExplicit && !platformRequested {
		if architecture := strings.TrimSpace(server.Labels["architecture"]); architecture != "" {
			fmt.Fprintf(w, "remote preflight architecture=%s\n", architecture)
		}
	}
	if len(tools) == 0 {
		return nil
	}
	baseTools := make([]string, 0, len(tools))
	rawSocketRequested := false
	venvRequested := false
	for _, tool := range tools {
		if isMacOSPreflightTool(tool) {
			continue
		}
		if tool == pythonVenvPreflightTool {
			venvRequested = true
			continue
		}
		if tool == rawSocketPreflightTool {
			rawSocketRequested = true
			continue
		}
		baseTools = append(baseTools, tool)
	}
	if len(baseTools) > 0 {
		var out string
		var err error
		if isWindowsNativeTarget(target) {
			out, err = runWindowsRemoteCapabilityPreflight(ctx, target, workdir, env, envFiles, baseTools)
		} else if isWindowsWSL2Target(target) {
			out, err = runWSL2RemoteCapabilityPreflight(ctx, target, workdir, env, envFiles, baseTools)
		} else {
			out, err = runSSHCombinedOutput(ctx, target, remoteCapabilityPreflightCommand(workdir, env, envFiles, baseTools))
		}
		if err != nil {
			fmt.Fprintf(w, "remote preflight failed: %v\n", err)
			if strings.TrimSpace(out) != "" {
				fmt.Fprintf(w, "remote preflight output: %s\n", strings.TrimSpace(out))
			}
		} else {
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if strings.TrimSpace(line) != "" {
					fmt.Fprintf(w, "remote preflight %s\n", strings.TrimSpace(line))
				}
			}
		}
	}
	if err := printMacOSCapabilityPreflight(ctx, w, target, workdir, env, envFiles, tools); err != nil {
		return err
	}
	if venvRequested {
		completion, err := runOwnedFunctionalPreflight(ctx, target, workdir, env, envFiles)
		err = functionalPreflightWithOwnerError(ctx, err)
		fmt.Fprintf(w, "remote preflight %s\n", functionalPreflightDiagnostic(ctx, completion, err))
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if !completion.WorkerQuiesced || !completion.ScratchRemoved || !completion.StageRetired {
			return errors.New("functional preflight cleanup unconfirmed")
		}
	}
	if rawSocketRequested {
		state := runRawSocketCapabilityPreflight(ctx, target, workdir, env, envFiles)
		fmt.Fprintf(w, "remote preflight %s=%s\n", rawSocketPreflightTool, state)
	}
	return nil
}

func printDelegatedPreflightUnsupported(w io.Writer, provider string) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, "remote preflight provider=%s delegated unsupported; provider owns workspace and command transport\n", provider)
}

func remotePreflightWorkspaceLines(cfg Config, target SSHTarget, leaseID, workdir string, hydrated bool, actionsURL string, hydrateSupported bool) []string {
	workspace := "raw"
	if hydrated {
		workspace = "actions-hydrated"
	}
	lines := []string{fmt.Sprintf("remote preflight workspace=%s workdir=%s hydrate_supported=%t", workspace, workdir, hydrateSupported)}
	if actionsURL != "" {
		lines = append(lines, "remote preflight actions="+actionsURL)
	}
	if !hydrated && strings.TrimSpace(cfg.Actions.Workflow) != "" {
		lines = append(lines, "remote preflight hydrate_suggestion="+hydrateCommandSuggestion(cfg, target, leaseID, hydrateSupported))
	}
	return lines
}

func hydrateCommandSuggestion(cfg Config, target SSHTarget, leaseID string, supported bool) string {
	args := []string{"crabbox", "actions", "hydrate", "--id", leaseID}
	if cfg.Provider != "" {
		args = append(args, "--provider", cfg.Provider)
	}
	targetOS := firstNonBlank(target.TargetOS, cfg.TargetOS)
	if targetOS != "" {
		args = append(args, "--target", targetOS)
	}
	windowsMode := firstNonBlank(target.WindowsMode, cfg.WindowsMode)
	if targetOS == targetWindows && windowsMode != "" {
		args = append(args, "--windows-mode", windowsMode)
	}
	if cfg.Actions.Workflow != "" {
		args = append(args, "--workflow", cfg.Actions.Workflow)
	}
	if cfg.Actions.Job != "" {
		args = append(args, "--job", cfg.Actions.Job)
	}
	if !supportsLocalActionsHydrateTarget(SSHTarget{TargetOS: targetOS, WindowsMode: windowsMode}) && supportsGitHubActionsRunnerTarget(SSHTarget{TargetOS: targetOS, WindowsMode: windowsMode}) {
		args = append(args, "--github-runner")
	}
	command := strings.Join(readableShellWords(args), " ")
	if !supported {
		command += " (unsupported for this provider/target)"
	}
	return command
}

func probeMissingRemoteTools(ctx context.Context, target SSHTarget, tools []string) ([]string, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	command := remoteMissingToolsCommand(tools)
	if isWindowsNativeTarget(target) {
		command = windowsRemoteMissingToolsCommand(tools)
	} else if isWindowsWSL2Target(target) {
		out, err := runWSL2ControlCombinedOutput(ctx, target, command)
		if err != nil {
			return nil, err
		}
		return parseMissingRemoteToolsOutput(out), nil
	}
	out, err := runSSHCombinedOutput(ctx, target, command)
	if err != nil {
		return nil, err
	}
	return parseMissingRemoteToolsOutput(out), nil
}

const missingRemoteToolPrefix = "__crabbox_missing_tool__:"

func remoteMissingToolsCommand(tools []string) string {
	var b strings.Builder
	b.WriteString("for tool in")
	for _, tool := range tools {
		b.WriteString(" ")
		b.WriteString(shellQuote(tool))
	}
	b.WriteString(`; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    printf '` + missingRemoteToolPrefix + `%s\n' "$tool"
  fi
done
`)
	return remotePortableShellInvocation(b.String())
}

func runWSL2RemoteCapabilityPreflight(ctx context.Context, target SSHTarget, workdir string, env map[string]string, envFiles []string, tools []string) (string, error) {
	return runWSL2ControlCombinedOutput(ctx, target, remoteCapabilityPreflightCommand(workdir, env, envFiles, tools))
}

func runWSL2ControlCombinedOutput(ctx context.Context, target SSHTarget, remote string) (string, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := runWSL2ControlScriptCombinedOutput(commandCtx, target, remote, 15*time.Second, "2", "1")
	if commandCtx.Err() == context.DeadlineExceeded {
		return out, Exit(7, "WSL2 control SSH probe timed out after 30s")
	}
	return out, err
}

func windowsRemoteMissingToolsCommand(tools []string) string {
	var b strings.Builder
	b.WriteString("foreach ($tool in @(")
	for i, tool := range tools {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(psQuote(tool))
	}
	b.WriteString(`)) {
  if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) {
    Write-Output (` + psQuote(missingRemoteToolPrefix) + ` + $tool)
  }
}
`)
	return PowershellCommand(b.String())
}

func parseMissingRemoteToolsOutput(value string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, missingRemoteToolPrefix) {
			continue
		}
		line = strings.TrimPrefix(line, missingRemoteToolPrefix)
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		out = append(out, line)
	}
	return out
}

func rawJSRuntimeMissingError(cfg Config, missing []string, command []string, shellMode bool, hydrateSuggestion string) error {
	parts := []string{
		fmt.Sprintf("remote raw workspace missing JS runtime tool(s): %s", strings.Join(missing, ",")),
		fmt.Sprintf("command starts with %q and would fail before project code runs", commandStartForMessage(command, shellMode)),
	}
	if hydrateSuggestion != "" {
		parts = append(parts, "hydrate first: "+hydrateSuggestion)
	} else if strings.TrimSpace(cfg.Actions.Workflow) == "" {
		parts = append(parts, "configure actions.workflow and hydrate the lease first")
	}
	parts = append(parts, "or include Node/Corepack/package-manager setup before the command")
	parts = append(parts, "or choose a provider/image with the JS toolchain")
	return Exit(5, "%s", strings.Join(parts, "; "))
}

func printCommandNotFoundHint(w io.Writer, cfg Config, target SSHTarget, leaseID string, command []string, shellMode bool, exitCode int, hydrated bool, hydrateSuggestion string) {
	if w == nil || exitCode != 127 || hydrated {
		return
	}
	tools := commandRuntimePreflightTools(command, shellMode)
	if len(tools) == 0 {
		return
	}
	suggestion := ""
	if strings.TrimSpace(cfg.Actions.Workflow) != "" && hydrateSuggestion != "" {
		suggestion = "; hydrate first: " + hydrateSuggestion
	}
	fmt.Fprintf(w, "hint: exit 127 usually means command not found; JS runtime tool(s) needed: %s%s; or include runtime setup before the command\n", strings.Join(tools, ","), suggestion)
}

func commandStartForMessage(command []string, shellMode bool) string {
	tools := commandRuntimePreflightTools(command, shellMode)
	if len(tools) > 0 {
		return tools[0]
	}
	words := commandWords(command, shellMode)
	if len(words) == 0 {
		return ""
	}
	return commandBase(cleanCommandWord(words[0]))
}

func remoteCapabilityPreflightCommand(workdir string, env map[string]string, envFiles []string, tools []string) string {
	script := `printf 'user=%s\n' "$(id -un 2>/dev/null || whoami 2>/dev/null || printf unknown)"
printf 'cwd=%s\n' "$(pwd -P 2>/dev/null || pwd)"
preflight_cmd() {
  label="$1"; shift
  exe="$1"; shift
  if command -v "$exe" >/dev/null 2>&1; then
    # Bound retained bytes before line parsing, but drain so verbose tools can finish.
    out="$("$@" 2>&1 | { head -c 4096; cat >/dev/null; } | sed -n '1p')"
    if [ -z "$out" ]; then out=present; fi
    printf '%s=%s\n' "$label" "$out"
  else
    printf '%s=missing\n' "$label"
  fi
}
`
	for _, tool := range tools {
		script += posixPreflightProbe(tool)
	}
	return remotePortableWorkloadCommand(workdir, env, envFiles, script, nil)
}

func windowsRemoteCapabilityPreflightCommand(workdir string, env map[string]string, envFiles []string, tools []string) string {
	return PowershellCommand(windowsRemoteCapabilityPreflightScript(workdir, env, envFiles, tools))
}

func runWindowsRemoteCapabilityPreflight(ctx context.Context, target SSHTarget, workdir string, env map[string]string, envFiles []string, tools []string) (string, error) {
	script := windowsRemoteCapabilityPreflightScript(workdir, env, envFiles, tools)
	remotePath := windowsRemoteCapabilityPreflightPath(script)
	cleanup := func() (string, error) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return runSSHCombinedOutput(cleanupCtx, target, windowsRemoteRemoveCapabilityPreflightCommand(workdir, remotePath))
	}
	var stdout, stderr bytes.Buffer
	if err := runSSHInput(ctx, target, windowsRemoteUploadUTF8BOMFileCommand(workdir, remotePath), strings.NewReader(script), &stdout, &stderr); err != nil {
		cleanupOut, cleanupErr := cleanup()
		detail := trimFailureDetail(strings.TrimSpace(stdout.String() + "\n" + stderr.String()))
		if detail != "" {
			if cleanupErr != nil {
				return "", fmt.Errorf("upload preflight %s: %w: %s; cleanup preflight: %v: %s", remotePath, err, detail, cleanupErr, strings.TrimSpace(cleanupOut))
			}
			return "", fmt.Errorf("upload preflight %s: %w: %s", remotePath, err, detail)
		}
		if cleanupErr != nil {
			return "", fmt.Errorf("upload preflight %s: %w; cleanup preflight: %v: %s", remotePath, err, cleanupErr, strings.TrimSpace(cleanupOut))
		}
		return "", fmt.Errorf("upload preflight %s: %w", remotePath, err)
	}
	out, err := runSSHCombinedOutput(ctx, target, windowsRemoteRunCapabilityPreflightCommand(workdir, remotePath))
	cleanupOut, cleanupErr := cleanup()
	if cleanupErr != nil {
		cleanupDetail := strings.TrimSpace(cleanupOut)
		if err != nil {
			if cleanupDetail != "" {
				return out, fmt.Errorf("run preflight: %w; cleanup preflight %s: %v: %s", err, remotePath, cleanupErr, cleanupDetail)
			}
			return out, fmt.Errorf("run preflight: %w; cleanup preflight %s: %v", err, remotePath, cleanupErr)
		}
		if cleanupDetail != "" {
			return out, fmt.Errorf("cleanup preflight %s: %w: %s", remotePath, cleanupErr, cleanupDetail)
		}
		return out, fmt.Errorf("cleanup preflight %s: %w", remotePath, cleanupErr)
	}
	return out, err
}

func windowsRemoteCapabilityPreflightPath(script string) string {
	sum := sha256.Sum256([]byte(script))
	return ".crabbox/preflight/" + safeScriptName("preflight.ps1", hex.EncodeToString(sum[:])[:12])
}

func windowsRemoteRunCapabilityPreflightCommand(workdir, remotePath string) string {
	return PowershellCommand(`$ErrorActionPreference = "Stop"
Set-Location -LiteralPath ` + psQuote(workdir) + `
$__crabboxPreflight = ` + psQuote(remotePath) + `
& powershell.exe -NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $__crabboxPreflight
exit $LASTEXITCODE
`)
}

func windowsRemoteRemoveCapabilityPreflightCommand(workdir, remotePath string) string {
	return PowershellCommand(`$ErrorActionPreference = "Stop"
Set-Location -LiteralPath ` + psQuote(workdir) + `
$__crabboxPreflight = ` + psQuote(remotePath) + `
if (Test-Path -LiteralPath $__crabboxPreflight) {
  Remove-Item -LiteralPath $__crabboxPreflight -Force -ErrorAction Stop
}
`)
}

func windowsRemoteCapabilityPreflightScript(workdir string, env map[string]string, envFiles []string, tools []string) string {
	var b bytes.Buffer
	writeWindowsRemotePrefix(&b, workdir, env, envFiles)
	b.WriteString(`function Test-Value($Label, $ScriptBlock) {
  try {
    $value = & $ScriptBlock
    if ($null -eq $value -or "$value" -eq "") { $value = "unknown" }
    Write-Output ($Label + "=" + (($value | Select-Object -First 1) -join ""))
  } catch {
    Write-Output ($Label + "=error:" + $_.Exception.Message)
  }
}
function Test-Tool($Label, $Exe, $Arguments, $ProbeEnvironment = @{}) {
  $cmd = Get-Command $Exe -ErrorAction SilentlyContinue
  if (-not $cmd) {
    Write-Output ($Label + "=missing")
    return
  }
  $savedEnvironment = @{}
  try {
    foreach ($name in $ProbeEnvironment.Keys) {
      $savedEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
      [Environment]::SetEnvironmentVariable($name, $ProbeEnvironment[$name], 'Process')
    }
    $value = & $Exe @Arguments 2>&1 | Select-Object -First 1
    if ($null -eq $value -or "$value" -eq "") { $value = "present" }
    Write-Output ($Label + "=" + $value)
  } catch {
    Write-Output ($Label + "=error:" + $_.Exception.Message)
  } finally {
    foreach ($name in $savedEnvironment.Keys) {
      [Environment]::SetEnvironmentVariable($name, $savedEnvironment[$name], 'Process')
    }
  }
}
Test-Value "user" { whoami }
Test-Value "cwd" { (Get-Location).Path }
`)
	for _, tool := range tools {
		b.WriteString(windowsPreflightProbe(tool))
	}
	return b.String()
}

type preflightToolSpec struct {
	Posix   []string
	Windows []string
	OS      map[string]bool
}

const (
	rawSocketPreflightTool    = "raw_socket"
	rawSocketPreflightTimeout = 30 * time.Second
	rawSocketProbePrefix      = "__crabbox_raw_socket_v1__:"
	rawSocketProbeDirect      = rawSocketProbePrefix + "direct"
	rawSocketProbeSudo        = rawSocketProbePrefix + "sudo"
	rawSocketProbeUnavailable = rawSocketProbePrefix + "unavailable"
	rawSocketProbeMissing     = rawSocketProbePrefix + "probe_missing"
)

const rawSocketPythonProbe = `import sys
sys.path = [entry for entry in sys.path if entry not in ("", ".")]
import errno
import socket
try:
    probe = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_RAW)
    probe.close()
except socket.error as exc:
    if getattr(exc, "errno", None) in (errno.EPERM, errno.EACCES):
        sys.exit(77)
    sys.exit(78)
except BaseException:
    sys.exit(78)`

var preflightToolRegistry = map[string]preflightToolSpec{
	macOSPlatformPreflightTool: {OS: map[string]bool{"macos": true}},
	"swift":                    {Posix: []string{"swift", "--version"}, OS: map[string]bool{"macos": true}},
	"xcodebuild":               {Posix: []string{"xcodebuild", "-version"}, OS: map[string]bool{"macos": true}},
	"brew":                     {Posix: []string{"brew", "--version"}, OS: map[string]bool{"macos": true}},
	"apt":                      {Posix: []string{"apt-get", "--version"}, OS: map[string]bool{"linux": true}},
	"bash":                     {Posix: []string{"bash", "--version"}, OS: map[string]bool{"linux": true, "macos": true}},
	"bubblewrap":               {Posix: []string{"bwrap", "--version"}, OS: map[string]bool{"linux": true}},
	"bun":                      {Posix: []string{"bun", "--version"}, Windows: []string{"bun", "--version"}},
	"bwrap":                    {Posix: []string{"bwrap", "--version"}, OS: map[string]bool{"linux": true}},
	"cargo":                    {Posix: []string{"cargo", "--version"}, Windows: []string{"cargo", "--version"}},
	"cmake":                    {Posix: []string{"cmake", "--version"}, Windows: []string{"cmake", "--version"}},
	"corepack":                 {Posix: []string{"corepack", "--version"}, Windows: []string{"corepack", "--version"}},
	"docker":                   {Posix: []string{"docker", "--version"}, Windows: []string{"docker", "--version"}},
	"execution_policy":         {Windows: []string{"Get-ExecutionPolicy -Scope Process"}, OS: map[string]bool{"windows": true}},
	"git":                      {Posix: []string{"git", "--version"}, Windows: []string{"git", "--version"}},
	"go":                       {Posix: []string{"go", "version"}, Windows: []string{"go", "version"}},
	"longpaths":                {Windows: []string{"git config --global --get core.longpaths"}, OS: map[string]bool{"windows": true}},
	"make":                     {Posix: []string{"make", "--version"}},
	"node":                     {Posix: []string{"node", "--version"}, Windows: []string{"node", "--version"}},
	"npm":                      {Posix: []string{"npm", "--version"}, Windows: []string{"npm", "--version"}},
	"pnpm":                     {Posix: []string{"pnpm", "--version"}, Windows: []string{"pnpm", "--version"}},
	"powershell":               {Windows: []string{"$PSVersionTable.PSVersion.ToString()"}, OS: map[string]bool{"windows": true}},
	"python":                   {Posix: []string{"python", "--version"}, Windows: []string{"python", "--version"}},
	"python3":                  {Posix: []string{"python3", "--version"}, Windows: []string{"python3", "--version"}},
	pythonVenvPreflightTool:    {OS: map[string]bool{"linux": true, "macos": true}},
	"pwsh":                     {Windows: []string{"pwsh", "--version"}, OS: map[string]bool{"windows": true}},
	rawSocketPreflightTool:     {OS: map[string]bool{"linux": true}},
	"sudo":                     {OS: map[string]bool{"linux": true, "macos": true}},
	"tar":                      {Posix: []string{"tar", "--version"}, Windows: []string{"tar", "--version"}},
	"temp":                     {Windows: []string{"$env:TEMP"}, OS: map[string]bool{"windows": true}},
	"uv":                       {Posix: []string{"uv", "--version"}, Windows: []string{"uv", "--version"}},
	"yarn":                     {Posix: []string{"yarn", "--version"}, Windows: []string{"yarn", "--version"}},
}

const rawSocketSudoPATH = "/usr/local/bin:/usr/bin:/bin:/run/current-system/sw/bin:/nix/var/nix/profiles/default/bin:/run/current-system/profile/bin"

func rawSocketPreflightScript() string {
	return rawSocketPreflightScriptWithSudoEnvironment([]string{
		"/usr/bin/sudo",
		"/bin/sudo",
		"/usr/local/bin/sudo",
		"/run/wrappers/bin/sudo",
		"/run/setuid-programs/sudo",
	}, rawSocketSudoPATH)
}

func rawSocketPreflightScriptWithSudoEnvironment(sudoExecutables []string, sudoPath string) string {
	probe := shellQuote(rawSocketPythonProbe)
	sudoCandidates := make([]string, 0, len(sudoExecutables))
	for _, sudo := range sudoExecutables {
		sudoCandidates = append(sudoCandidates, shellQuote(sudo))
	}
	if len(sudoCandidates) == 0 {
		sudoCandidates = append(sudoCandidates, "__crabbox_no_trusted_sudo__")
	}
	sudoProbe := shellQuote(`PATH=` + shellQuote(sudoPath) + `
export PATH
case "$1" in
  python3|python) ;;
  *) exit 79 ;;
esac
command -v "$1" >/dev/null 2>&1 || exit 79
exec "$1" -B -E -S -c "$2"`)
	return `found_interpreter=0
for interpreter_name in python3 python; do
  interpreter="$(command -v "$interpreter_name" 2>/dev/null || true)"
  if [ -z "$interpreter" ] || [ ! -x "$interpreter" ]; then
    continue
  fi
  found_interpreter=1
  direct_status=0
  "$interpreter" -B -E -S -c ` + probe + ` >/dev/null 2>&1 || direct_status=$?
  if [ "$direct_status" -eq 0 ]; then
    printf '` + rawSocketProbeDirect + `\n'
    exit 0
  fi
  if [ "$direct_status" -ne 77 ]; then
    continue
  fi
  # Resolve the same interpreter name only inside a fixed root-side PATH, never the workload PATH.
  for sudo_executable in ` + strings.Join(sudoCandidates, " ") + `; do
    if [ ! -x "$sudo_executable" ]; then
      continue
    fi
    if "$sudo_executable" -n -- /bin/sh -c ` + sudoProbe + ` crabbox-raw-socket "$interpreter_name" ` + probe + ` >/dev/null 2>&1; then
      printf '` + rawSocketProbeSudo + `\n'
      exit 0
    fi
  done
done
if [ "$found_interpreter" -eq 0 ]; then
  printf '` + rawSocketProbeMissing + `\n'
else
  printf '` + rawSocketProbeUnavailable + `\n'
fi
`
}

func runRawSocketCapabilityPreflight(ctx context.Context, target SSHTarget, workdir string, env map[string]string, envFiles []string) string {
	command := rawSocketCapabilityPreflightCommand(workdir, env, envFiles)
	return runRawSocketCapabilityPreflightWithRunner(ctx, rawSocketPreflightTimeout, func(probeCtx context.Context) (string, error) {
		if isWindowsWSL2Target(target) {
			return runWSL2ControlCombinedOutput(probeCtx, target, command)
		}
		return runSSHCombinedOutput(probeCtx, target, command)
	})
}

func rawSocketCapabilityPreflightCommand(workdir string, env map[string]string, envFiles []string) string {
	return remoteShellCommandWithEnvFiles(workdir, env, envFiles, rawSocketPreflightScript())
}

func runRawSocketCapabilityPreflightWithRunner(ctx context.Context, timeout time.Duration, runner func(context.Context) (string, error)) string {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := runner(probeCtx)
	if err != nil || probeCtx.Err() != nil {
		return "unavailable"
	}
	return parseRawSocketProbeOutput(out)
}

func parseRawSocketProbeOutput(out string) string {
	state := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, rawSocketProbePrefix) {
			continue
		}
		var next string
		switch line {
		case rawSocketProbeDirect:
			next = "direct"
		case rawSocketProbeSudo:
			next = "sudo"
		case rawSocketProbeMissing:
			next = "probe_missing"
		case rawSocketProbeUnavailable:
			next = "unavailable"
		default:
			return "unavailable"
		}
		if state != "" {
			return "unavailable"
		}
		state = next
	}
	if state == "" {
		return "unavailable"
	}
	return state
}

var defaultPreflightToolNames = []string{"git", "tar", "node", "npm", "corepack", "pnpm", "yarn", "bun", "docker", "sudo", "apt", "bubblewrap", "powershell", "execution_policy", "longpaths", "temp", "pwsh", macOSPlatformPreflightTool}

func normalizePreflightToolNames(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range splitCommaList(value) {
			name := strings.ToLower(strings.TrimSpace(part))
			if name == "" {
				continue
			}
			if name == preflightDefaultSelector || name == preflightDefaultsAlias {
				out = appendUniqueStrings(out, defaultPreflightToolNames...)
				continue
			}
			out = appendUniqueStrings(out, name)
		}
	}
	return out
}

func validatePreflightTools(tools []string) error {
	for _, tool := range normalizePreflightToolNames(tools) {
		if tool == preflightNoneSelector {
			continue
		}
		if _, ok := preflightToolRegistry[tool]; !ok {
			return Exit(2, "unknown preflight tool %q; run 'crabbox preflight-tools' to list supported names", tool)
		}
	}
	return nil
}

func parsePreflightToolsOverride(value string) []string {
	tools := normalizePreflightToolNames(splitCommaList(value))
	// Empty CSV overrides have always selected defaults, unlike YAML [].
	if len(tools) == 0 {
		return nil
	}
	return tools
}

func preflightToolsForTarget(target SSHTarget, configured []string) []string {
	tools := normalizePreflightToolNames(configured)
	// Only omission selects defaults; an explicit empty list disables probes.
	if configured == nil {
		tools = defaultPreflightToolNames
	}
	if len(tools) == 1 && tools[0] == preflightNoneSelector {
		return nil
	}
	kind := preflightOSKind(target)
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		if spec, ok := preflightToolRegistry[tool]; ok && spec.supports(kind) {
			out = append(out, tool)
		}
	}
	return out
}

func (spec preflightToolSpec) supports(kind string) bool {
	if len(spec.OS) > 0 && !spec.OS[kind] {
		return false
	}
	if kind == "windows" {
		return len(spec.Windows) > 0 || spec.OS[kind]
	}
	return len(spec.Posix) > 0 || spec.OS[kind]
}

func preflightOSKind(target SSHTarget) string {
	if isWindowsNativeTarget(target) {
		return "windows"
	}
	if target.TargetOS == targetMacOS {
		return "macos"
	}
	return "linux"
}

type preflightProbeEnv struct {
	name  string
	value string
}

func preflightProbeEnvironment(tool string) []preflightProbeEnv {
	switch tool {
	case "npm", "pnpm", "yarn":
	default:
		return nil
	}
	// Corepack shims can bootstrap a package manager even for --version.
	policy := []preflightProbeEnv{
		{"COREPACK_ENABLE_NETWORK", "0"},
		{"COREPACK_DEFAULT_TO_LATEST", "0"},
		{"COREPACK_ENABLE_AUTO_PIN", "0"},
		{"COREPACK_ENABLE_DOWNLOAD_PROMPT", "0"},
	}
	if tool == "pnpm" {
		// pnpm 12 can synchronize its own environment lockfile before --version.
		policy = append(policy, preflightProbeEnv{"PNPM_CONFIG_PM_ON_FAIL", "ignore"})
	}
	return policy
}

func posixPreflightProbe(tool string) string {
	switch tool {
	case "sudo":
		return `if command -v sudo >/dev/null 2>&1; then
  if sudo -n true >/dev/null 2>&1; then printf 'sudo=yes\n'; else printf 'sudo=no-password-required-failed\n'; fi
else
  printf 'sudo=missing\n'
fi
`
	case "apt":
		return "preflight_cmd apt apt-get apt-get --version\n"
	case "bubblewrap":
		return "preflight_cmd bubblewrap bwrap bwrap --version\n"
	}
	spec := preflightToolRegistry[tool]
	if len(spec.Posix) == 0 {
		return ""
	}
	command := "preflight_cmd " + shellQuote(tool) + " " + shellQuote(spec.Posix[0]) + " " + strings.Join(readableShellWords(spec.Posix), " ")
	if policy := preflightProbeEnvironment(tool); len(policy) > 0 {
		var assignments []string
		for _, setting := range policy {
			assignments = append(assignments, setting.name+"="+shellQuote(setting.value))
		}
		return "(export " + strings.Join(assignments, " ") + "; " + command + ")\n"
	}
	return command + "\n"
}

func windowsPreflightProbe(tool string) string {
	switch tool {
	case "execution_policy":
		return `Test-Value "execution_policy" { Get-ExecutionPolicy -Scope Process }` + "\n"
	case "longpaths":
		return `Test-Value "longpaths" { git config --global --get core.longpaths }` + "\n"
	case "powershell":
		return `Test-Value "powershell" { $PSVersionTable.PSVersion.ToString() }` + "\n"
	case "temp":
		return `Test-Value "temp" { $env:TEMP }` + "\n"
	}
	spec := preflightToolRegistry[tool]
	if len(spec.Windows) == 0 {
		return ""
	}
	command := "Test-Tool " + psQuote(tool) + " " + psQuote(spec.Windows[0]) + " @(" + psArrayLiteral(spec.Windows[1:]) + ")"
	if policy := preflightProbeEnvironment(tool); len(policy) > 0 {
		var assignments []string
		for _, setting := range policy {
			assignments = append(assignments, psQuote(setting.name)+"="+psQuote(setting.value))
		}
		command += " @{" + strings.Join(assignments, "; ") + "}"
	}
	return command + "\n"
}

func psArrayLiteral(values []string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, psQuote(value))
	}
	return strings.Join(parts, ", ")
}

type FailureCaptureMetadata struct {
	Provider       string
	LeaseID        string
	Slug           string
	RunID          string
	CommandDisplay string
	Workdir        string
	ExitCode       int
	ActionsRunURL  string
	Timing         timingReport
	EnvAllow       []string
	Env            map[string]string
	Config         Config
	StdoutPath     string
	StderrPath     string
	CaptureFlagSet bool
	// RemoteScriptPath is the current successful upload, generated by loadRunScript.
	RemoteScriptPath string
}

func openFailureStreamBundleFile(label, explicitPath string) (*os.File, string, func(), error) {
	if explicitPath != "" {
		return nil, explicitPath, func() {}, nil
	}
	file, err := os.CreateTemp("", "crabbox-failure-*."+label+".log")
	if err != nil {
		return nil, "", func() {}, Exit(2, "failure bundle %s temp: %v", label, err)
	}
	path := file.Name()
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(path)
	}
	return file, path, cleanup, nil
}

func captureFailureArtifacts(ctx context.Context, target SSHTarget, workdir, leaseID, runID string, meta FailureCaptureMetadata) (local string, bytes int, err error) {
	if isWindowsNativeTarget(target) {
		return "", 0, Exit(2, "capture-on-fail is not supported for native Windows targets")
	}
	name := safeCaptureName(firstNonBlank(runID, leaseID, "run")) + "-" + time.Now().UTC().Format("20060102T150405Z") + ".tar.gz"
	remotePath := ".crabbox/" + name
	out, prepareErr := runSSHCombinedOutput(ctx, target, remoteFailureCaptureCommand(workdir, remotePath, meta.RemoteScriptPath))
	if prepareErr != nil {
		if remoteFailureCaptureOwned(out, remotePath) {
			cleanupOut, cleanupErr := cleanupRemoteFailureCapture(ctx, target, workdir, remotePath, runSSHCombinedOutput)
			if cleanupErr != nil {
				out = strings.TrimSpace(out) + "; remote cleanup: " + cleanupErr.Error() + ": " + strings.TrimSpace(cleanupOut)
			}
		}
		local, bytes, bundleErr := writeLocalFailureBundle(name, "", meta)
		if bundleErr != nil {
			return local, bytes, Exit(7, "capture-on-fail prepare: %v: %s; local bundle: %v", prepareErr, strings.TrimSpace(out), bundleErr)
		}
		return local, bytes, Exit(7, "capture-on-fail prepare: %v: %s", prepareErr, strings.TrimSpace(out))
	}
	defer func() {
		if out, cleanupErr := cleanupRemoteFailureCapture(ctx, target, workdir, remotePath, runSSHCombinedOutput); cleanupErr != nil && err == nil {
			err = Exit(7, "capture-on-fail remote cleanup: %v: %s", cleanupErr, strings.TrimSpace(out))
		}
	}()
	remoteLocalPath := filepath.Join(os.TempDir(), safeCaptureName(firstNonBlank(runID, leaseID, "run"))+"-remote-"+name)
	_, remoteLocal, downloadErr := downloadRemoteFileWithLimits(ctx, target, workdir, remotePath+"="+remoteLocalPath, failureCaptureDownloadLimits)
	if downloadErr != nil {
		local, bytes, bundleErr := writeLocalFailureBundle(name, "", meta)
		if bundleErr != nil {
			return local, bytes, Exit(7, "capture-on-fail download: %v; local bundle: %v", downloadErr, bundleErr)
		}
		return local, bytes, downloadErr
	}
	defer os.Remove(remoteLocal)
	return writeLocalFailureBundle(name, remoteLocal, meta)
}

func CaptureLocalFailureBundle(nameSeed string, meta FailureCaptureMetadata) (string, int, error) {
	name := safeCaptureName(firstNonBlank(nameSeed, meta.RunID, meta.LeaseID, "run")) + "-" + time.Now().UTC().Format("20060102T150405Z") + ".tar.gz"
	return writeLocalFailureBundle(name, "", meta)
}

func captureFailureBundle(ctx context.Context, target SSHTarget, workdir, leaseID, runID string, meta FailureCaptureMetadata) (string, int, error) {
	if isWindowsNativeTarget(target) {
		return CaptureLocalFailureBundle(firstNonBlank(runID, leaseID, "run"), meta)
	}
	return captureFailureArtifacts(ctx, target, workdir, leaseID, runID, meta)
}

func writeLocalFailureBundle(name, remoteTarPath string, meta FailureCaptureMetadata) (string, int, error) {
	file, localPath, err := openFailureBundleDestination(name, CrabboxStateDir, openFailureBundleOutput)
	if err != nil {
		return localPath, 0, err
	}
	counting := &countingWriteCloser{WriteCloser: file}
	gzipWriter := gzip.NewWriter(counting)
	tarWriter := tar.NewWriter(gzipWriter)
	closeErr := func(success bool) error {
		file.published = success
		if err := tarWriter.Close(); err != nil {
			file.published = false
			return errors.Join(err, gzipWriter.Close(), counting.Close())
		}
		if err := gzipWriter.Close(); err != nil {
			file.published = false
			return errors.Join(err, counting.Close())
		}
		return counting.Close()
	}
	if err := addFailureBundleMetadata(tarWriter, meta); err != nil {
		err = errors.Join(err, closeErr(false))
		return localPath, int(counting.N), err
	}
	if err := addFailureBundleFile(tarWriter, "crabbox-artifacts/stdout.log", meta.StdoutPath); err != nil {
		err = errors.Join(err, closeErr(false))
		return localPath, int(counting.N), err
	}
	if err := addFailureBundleFile(tarWriter, "crabbox-artifacts/stderr.log", meta.StderrPath); err != nil {
		err = errors.Join(err, closeErr(false))
		return localPath, int(counting.N), err
	}
	if remoteTarPath != "" {
		if err := appendRemoteFailureTar(tarWriter, remoteTarPath, "crabbox-artifacts/remote/"); err != nil {
			err = errors.Join(err, closeErr(false))
			return localPath, int(counting.N), err
		}
	}
	if err := closeErr(true); err != nil {
		return localPath, int(counting.N), Exit(2, "failure bundle close %s: %v", localPath, err)
	}
	return localPath, int(counting.N), nil
}

func openFailureBundleDestination(name string, stateDir func() (string, error), openFile func(string) (*failureBundleOutput, error)) (*failureBundleOutput, string, error) {
	if name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return nil, "", Exit(2, "invalid failure bundle name %q", name)
	}
	localPath := filepath.Join(".crabbox", "captures", name)
	file, err := openFile(localPath)
	if err == nil {
		return file, localPath, nil
	}
	if !failureBundleDestinationUnwritable(err) {
		return nil, localPath, Exit(2, "failure bundle create %s: %v", localPath, err)
	}
	state, stateErr := stateDir()
	if stateErr != nil {
		return nil, localPath, Exit(2, "failure bundle create %s: %v; resolve user state fallback: %v", localPath, err, stateErr)
	}
	fallbackPath := filepath.Join(state, "captures", name)
	file, fallbackErr := openFile(fallbackPath)
	if fallbackErr != nil {
		return nil, fallbackPath, Exit(2, "failure bundle create %s: %v; fallback %s: %v", localPath, err, fallbackPath, fallbackErr)
	}
	return file, fallbackPath, nil
}

func openFailureBundleOutput(localPath string) (*failureBundleOutput, error) {
	dir := filepath.Dir(localPath)
	// Reject links in Crabbox's managed directories before mkdir or a write probe.
	for _, path := range []string{filepath.Dir(dir), dir, localPath} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || (path != localPath && !info.IsDir()) || (path == localPath && !info.Mode().IsRegular()) {
			return nil, fmt.Errorf("unsafe failure bundle destination %s", path)
		}
	}
	output, err := prepareFailureBundleDir(dir)
	if err != nil {
		return nil, err
	}
	if err := output.createTemp(filepath.Base(localPath)); err != nil {
		return nil, errors.Join(err, output.Close())
	}
	if err := output.publish(filepath.Base(localPath)); err != nil {
		return nil, errors.Join(err, output.Close())
	}
	return output, nil
}

func addFailureBundleMetadata(tw *tar.Writer, meta FailureCaptureMetadata) error {
	commandSecrets := configuredDiagnosticSecrets(meta.Config)
	for _, value := range meta.Env {
		if strings.TrimSpace(value) != "" {
			commandSecrets = append(commandSecrets, value)
		}
	}
	run := map[string]any{
		"provider":          meta.Provider,
		"leaseId":           meta.LeaseID,
		"slug":              meta.Slug,
		"runId":             meta.RunID,
		"command":           RedactDiagnosticSecrets(meta.CommandDisplay, commandSecrets...),
		"workdir":           meta.Workdir,
		"exitCode":          meta.ExitCode,
		"actionsRunUrl":     meta.ActionsRunURL,
		"captureOnFailFlag": meta.CaptureFlagSet,
	}
	runJSON, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return err
	}
	timingJSON, err := json.MarshalIndent(meta.Timing, "", "  ")
	if err != nil {
		return err
	}
	entries := map[string]string{
		"crabbox-artifacts/crabbox-run.json":    string(runJSON) + "\n",
		"crabbox-artifacts/timings.json":        string(timingJSON) + "\n",
		"crabbox-artifacts/env.redacted.txt":    failureEnvSummary(meta.EnvAllow, meta.Env),
		"crabbox-artifacts/config.redacted.txt": failureConfigSummary(meta.Config),
		"crabbox-artifacts/README.txt": "Failure bundle files are local-only and not fully redacted. " +
			"Review before sharing. Secret values are not intentionally written by Crabbox metadata.\n",
	}
	for name, content := range entries {
		if err := addFailureBundleBytes(tw, name, []byte(content)); err != nil {
			return err
		}
	}
	return nil
}

func addFailureBundleBytes(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: time.Now()}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func addFailureBundleFile(tw *tar.Writer, name, path string) error {
	if strings.TrimSpace(path) == "" {
		return addFailureBundleBytes(tw, name, nil)
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return addFailureBundleBytes(tw, name, nil)
		}
		return Exit(2, "failure bundle stat %s: %v", path, err)
	}
	if !info.Mode().IsRegular() {
		return Exit(2, "failure bundle read %s: not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return Exit(2, "failure bundle open %s: %v", path, err)
	}
	defer file.Close()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
		return err
	}
	if _, err := io.Copy(tw, file); err != nil {
		return Exit(2, "failure bundle stream %s: %v", path, err)
	}
	return nil
}

func appendRemoteFailureTar(tw *tar.Writer, remoteTarPath, prefix string) error {
	file, err := os.Open(remoteTarPath)
	if err != nil {
		return Exit(2, "failure bundle open remote tar %s: %v", remoteTarPath, err)
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return Exit(2, "failure bundle read remote tar %s: %v", remoteTarPath, err)
	}
	defer gzipReader.Close()
	tr := tar.NewReader(gzipReader)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return Exit(2, "failure bundle read remote tar %s: %v", remoteTarPath, err)
		}
		cleanName, ok := cleanRemoteFailureTarPath(header.Name)
		if !ok {
			continue
		}
		next := *header
		next.Name = prefix + cleanName
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir:
		case tar.TypeSymlink:
			if !remoteFailureSymlinkTargetSafe(cleanName, header.Linkname) {
				continue
			}
			next.Linkname = strings.ReplaceAll(header.Linkname, `\`, "/")
		case tar.TypeLink:
			cleanLink, ok := cleanRemoteFailureTarPath(header.Linkname)
			if !ok {
				continue
			}
			next.Linkname = prefix + cleanLink
		default:
			continue
		}
		if err := tw.WriteHeader(&next); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA {
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	}
}

func cleanRemoteFailureTarPath(name string) (string, bool) {
	name = strings.ReplaceAll(name, `\`, "/")
	if name == "" || remoteFailureTarPathRooted(name) {
		return "", false
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func remoteFailureSymlinkTargetSafe(name, linkname string) bool {
	linkname = strings.ReplaceAll(linkname, `\`, "/")
	if linkname == "" || remoteFailureTarPathRooted(linkname) {
		return false
	}
	_, ok := cleanRemoteFailureTarPath(path.Join(path.Dir(name), linkname))
	return ok
}

func remoteFailureTarPathRooted(name string) bool {
	if path.IsAbs(name) {
		return true
	}
	return len(name) >= 2 && name[1] == ':' && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z'))
}

func failureEnvSummary(allowed []string, values map[string]string) string {
	if len(allowed) == 0 && len(values) == 0 {
		return "env_allow=empty\n"
	}
	names := append([]string(nil), allowed...)
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	names = compactSortedStrings(names)
	var b strings.Builder
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			continue
		}
		value, ok := values[name]
		if !ok {
			fmt.Fprintf(&b, "%s=missing\n", name)
			continue
		}
		if envNameLooksSecret(name) {
			fmt.Fprintf(&b, "%s=present len=%d secret=true\n", name, len(value))
		} else {
			fmt.Fprintf(&b, "%s=present\n", name)
		}
	}
	return b.String()
}

func compactSortedStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := values[:0]
	last := ""
	for _, value := range values {
		if value == "" || value == last {
			continue
		}
		out = append(out, value)
		last = value
	}
	return out
}

func failureConfigSummary(cfg Config) string {
	var b strings.Builder
	fmt.Fprintf(&b, "provider=%s\n", blank(cfg.Provider, "-"))
	fmt.Fprintf(&b, "target=%s\n", blank(cfg.TargetOS, "-"))
	fmt.Fprintf(&b, "windows_mode=%s\n", blank(cfg.WindowsMode, "-"))
	fmt.Fprintf(&b, "class=%s\n", blank(cfg.Class, "-"))
	fmt.Fprintf(&b, "server_type=%s\n", blank(cfg.ServerType, "-"))
	fmt.Fprintf(&b, "idle_timeout=%s\n", cfg.IdleTimeout)
	fmt.Fprintf(&b, "ttl=%s\n", cfg.TTL)
	fmt.Fprintf(&b, "work_root=%s\n", blank(cfg.WorkRoot, "-"))
	fmt.Fprintf(&b, "sync_base_ref=%s\n", blank(cfg.Sync.BaseRef, "-"))
	return b.String()
}

func safeCaptureName(value string) string {
	value = strings.TrimSpace(value)
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '_' || r == '-':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

func remoteFailureCaptureCommand(workdir, remotePath, scriptPath string) string {
	return remoteFailureCaptureCommandWithLimits(workdir, remotePath, scriptPath, failureCaptureDownloadLimits)
}

func remoteFailureCaptureCommandWithLimits(workdir, remotePath, scriptPath string, limits runDownloadLimits) string {
	return remotePortableShellInvocation(remoteFailureCaptureScript(workdir, remotePath, scriptPath, limits))
}

func remoteFailureCaptureScript(workdir, remotePath, scriptPath string, limits runDownloadLimits) string {
	var script bytes.Buffer
	script.WriteString("set -eu\n")
	script.WriteString("cd " + shellPathQuote(workdir) + "\n")
	script.WriteString("mkdir -p .crabbox\n")
	script.WriteString("out=" + shellQuote(remotePath) + "\n")
	script.WriteString("script=" + shellQuote(scriptPath) + "\n")
	script.WriteString("capture_max_bytes=" + strconv.FormatInt(limits.MaxBytes, 10) + "\n")
	script.WriteString("capture_reserve_bytes=" + strconv.FormatInt(limits.DiskReserveBytes, 10) + "\n")
	script.WriteString(`if [ -e "$out" ] || [ -L "$out" ]; then
  printf 'failure capture destination already exists: %s\n' "$out" >&2
  exit 7
fi
if [ "$capture_max_bytes" -le 0 ] || [ $((capture_max_bytes % 1024)) -ne 0 ] || [ "$capture_reserve_bytes" -lt 0 ]; then
  printf 'invalid failure capture limits: max=%s reserve=%s\n' "$capture_max_bytes" "$capture_reserve_bytes" >&2
  exit 7
fi
out_dir=$(dirname "$out")
# Stage on the output disk; /tmp may be a small memory-backed filesystem.
scratch=$(mktemp -d "$out_dir/crabbox-failure-capture.XXXXXX")
cleanup_capture_scratch() {
  status=$?
  trap - EXIT HUP INT TERM
  if [ "$status" -ne 0 ]; then rm -f -- "$out" || true; fi
  rm -rf -- "$scratch" || true
}
trap cleanup_capture_scratch EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
printf '` + remoteFailureCaptureOwnedPrefix + `%s\n' "$out"
capture_required_blocks=$(((capture_reserve_bytes + 2 * capture_max_bytes + 1023) / 1024))
capture_require_space() {
  label=$1
  path=$2
  if ! blocks=$(LC_ALL=C df -Pk "$path" 2>/dev/null | awk 'NR == 2 && $4 ~ /^[0-9]+$/ { print $4; found=1; exit } END { if (!found) exit 1 }'); then
    printf 'failure capture disk availability unknown: %s path=%s\n' "$label" "$path" >&2
    return 7
  fi
  if [ "$blocks" -lt "$capture_required_blocks" ]; then
    printf 'failure capture disk reserve unavailable: %s path=%s available_blocks=%s required_blocks=%s\n' "$label" "$path" "$blocks" "$capture_required_blocks" >&2
    return 7
  fi
}
capture_read_file_limit() {
  if ! inherited=$(ulimit -Sf 2>/dev/null); then
    printf 'failure capture file limit unavailable\n' >&2
    return 7
  fi
  case "$inherited" in
    unlimited) ;;
    ''|*[!0-9]*)
      printf 'failure capture file limit unknown: %s\n' "$inherited" >&2
      return 7
      ;;
    0)
      printf 'failure capture inherited file limit is lower: inherited=0\n' >&2
      return 7
      ;;
  esac
}
capture_prepare_file_limit() {
  capture_read_file_limit || return $?
  # File-limit units differ between POSIX shells and older macOS Bash.
  # Calibrate only in a child; never lower the parent's inherited limit.
  capture_probe="$scratch/file-limit-unit"
  capture_probe_result=0
  {
    (
      ulimit -c 0 || exit 7
      ulimit -f 1 || exit 7
      dd if=/dev/zero of="$capture_probe" bs=2048 count=1
    ) >/dev/null 2>&1 || capture_probe_result=$?
  } 2>/dev/null
  capture_probe_signal=$(kill -l "$capture_probe_result" 2>/dev/null) || capture_probe_signal=
  case "$capture_probe_signal" in
    XFSZ|SIGXFSZ) ;;
    *) printf 'failure capture file-limit unit unavailable\n' >&2; return 7 ;;
  esac
  if [ ! -f "$capture_probe" ]; then
    printf 'failure capture file-limit unit unavailable\n' >&2
    return 7
  fi
  capture_unit=$(wc -c < "$capture_probe") || return 7
  capture_unit=$(printf '%s' "$capture_unit" | tr -d '[:space:]') || return 7
  rm -f -- "$capture_probe" || return 7
  case "$capture_unit" in
    512|1024) capture_file_blocks=$((capture_max_bytes / capture_unit)) ;;
    *) printf 'failure capture file-limit unit unknown: %s\n' "$capture_unit" >&2; return 7 ;;
  esac
}
capture_apply_file_limit() {
  capture_read_file_limit || return $?
  case "$inherited" in
    unlimited) ;;
    *)
      if [ "$inherited" -lt "$capture_file_blocks" ]; then
        printf 'failure capture inherited file limit is lower: inherited=%s required=%s\n' "$inherited" "$capture_file_blocks" >&2
        return 7
      fi
      ;;
  esac
  ulimit -f "$capture_file_blocks"
}
capture_require_space scratch "$scratch"
capture_require_space output "$out_dir"
mkdir -p "$scratch/.crabbox"
manifest="$scratch/.crabbox/capture-manifest.txt"
files="$scratch/capture-files.txt"
{
  printf 'captured_at=%s\n' "$(date -Is 2>/dev/null || date)"
  printf 'host=%s\n' "$(hostname 2>/dev/null || printf unknown)"
  printf 'pwd=%s\n' "$(pwd -P 2>/dev/null || pwd)"
  printf 'note=%s\n' 'local-only failure capture; caller owns redaction before sharing'
} > "$manifest"
gateway_tail="$scratch/.crabbox/gateway-log-tail.txt"
for path in /tmp/crabbox-gateway.log /tmp/gateway.log gateway.log logs/gateway.log .crabbox/gateway.log; do
  if [ -f "$path" ]; then
    tail -n 400 "$path" > "$gateway_tail" 2>/dev/null || true
    break
  fi
done
: > "$files"
if [ -n "$script" ] && [ -f "$script" ] && [ ! -L "$script" ]; then
  printf '%s\n' "$script" >> "$files"
fi
for path in test-results playwright-report coverage junit.xml results.xml; do
  if [ -e "$path" ]; then printf '%s\n' "$path" >> "$files"; fi
done
find . -maxdepth 3 -path './.crabbox/scripts' -prune -o \
  -type f \( -name '*.log' -o -name 'junit*.xml' -o -name 'TEST-*.xml' \) \
  ! -path './test-results/*' \
  ! -path './playwright-report/*' \
  ! -path './coverage/*' \
  -print 2>/dev/null | sed 's#^\./##' >> "$files" || true
sort -u "$files" > "$files.sorted"
archive_list="$scratch/archive-files.txt"
checkout=$(pwd -P 2>/dev/null || pwd)
while IFS= read -r path; do
  printf '%s\0' "$path"
done < "$files.sorted" > "$archive_list"
set -- .crabbox/capture-manifest.txt
if [ -f "$gateway_tail" ]; then set -- "$@" .crabbox/gateway-log-tail.txt; fi
capture_require_space scratch "$scratch"
capture_require_space output "$out_dir"
capture_prepare_file_limit
raw_archive="$scratch/capture.tar"
(
  capture_apply_file_limit
  COPYFILE_DISABLE=1 tar -cf "$raw_archive" -C "$checkout" --null -T "$archive_list" 2>/dev/null
)
(
  capture_apply_file_limit
  COPYFILE_DISABLE=1 tar -rf "$raw_archive" -C "$scratch" "$@" 2>/dev/null
)
(
  capture_apply_file_limit
  gzip -c "$raw_archive"
) > "$out"
printf '%s\n' "$out"
`)
	return script.String()
}

func remoteRemoveFailureCaptureCommand(workdir, remotePath string) string {
	script := "set -eu\ncd " + shellPathQuote(workdir) + "\nrm -f -- " + shellQuote(remotePath)
	return remotePortableShellInvocation(script)
}

const (
	remoteFailureCaptureOwnedPrefix = "CRABBOX_FAILURE_CAPTURE_OWNED="
	remoteFailureCaptureCleanupTime = 10 * time.Second
)

type remoteFailureCaptureRunner func(context.Context, SSHTarget, string) (string, error)

func remoteFailureCaptureOwned(output, remotePath string) bool {
	want := remoteFailureCaptureOwnedPrefix + remotePath
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

func cleanupRemoteFailureCapture(ctx context.Context, target SSHTarget, workdir, remotePath string, run remoteFailureCaptureRunner) (string, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteFailureCaptureCleanupTime)
	defer cancel()
	return run(cleanupCtx, target, remoteRemoveFailureCaptureCommand(workdir, remotePath))
}

func printFailureTail(w io.Writer, label string, tail *streamTailBuffer, capturedPath string) {
	if w == nil {
		return
	}
	if capturedPath != "" {
		fmt.Fprintf(w, "%s tail: captured at %s\n", label, capturedPath)
		return
	}
	lines := tail.Lines()
	if len(lines) == 0 {
		fmt.Fprintf(w, "%s tail: empty\n", label)
		return
	}
	if redacted, ok := RedactKnownFailureBody(strings.Join(lines, "\n")); ok {
		fmt.Fprintf(w, "%s tail redacted: %s\n", label, redacted)
		return
	}
	fmt.Fprintf(w, "%s tail last %d lines:\n", label, len(lines))
	for _, line := range lines {
		fmt.Fprintf(w, "%s\n", line)
	}
}

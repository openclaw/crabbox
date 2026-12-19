package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type RunScriptSpec struct {
	Source     string
	Data       []byte
	RemotePath string
	Shebang    bool
}

func loadRunScript(path string, stdin bool, input io.Reader) (*RunScriptSpec, error) {
	if path != "" && stdin {
		return nil, Exit(2, "--script and --script-stdin are mutually exclusive")
	}
	if path == "" && !stdin {
		return nil, nil
	}
	source := path
	var data []byte
	var err error
	if stdin {
		source = "stdin"
		if input == nil {
			input = os.Stdin
		}
		data, err = io.ReadAll(input)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, Exit(2, "read script %s: %v", source, err)
	}
	if len(data) == 0 {
		return nil, Exit(2, "script %s is empty", source)
	}
	sum := sha256.Sum256(data)
	name := safeScriptName(source, hex.EncodeToString(sum[:])[:12])
	return &RunScriptSpec{
		Source:     source,
		Data:       data,
		RemotePath: ".crabbox/scripts/" + name,
		Shebang:    bytes.HasPrefix(data, []byte("#!")),
	}, nil
}

func safeScriptName(source, prefix string) string {
	base := "script.sh"
	if source != "" && source != "stdin" {
		base = filepath.Base(source)
	}
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		b.WriteString("script.sh")
	}
	return prefix + "-" + b.String()
}

func runScriptForTarget(spec *RunScriptSpec, target SSHTarget) *RunScriptSpec {
	if spec == nil || !isWindowsNativeTarget(target) {
		return spec
	}
	updated := *spec
	if !strings.EqualFold(filepath.Ext(updated.RemotePath), ".ps1") {
		updated.RemotePath += ".ps1"
	}
	return &updated
}

func uploadRunScript(ctx context.Context, target SSHTarget, workdir string, spec *RunScriptSpec) error {
	return uploadRunScriptAfter(ctx, target, workdir, spec, "")
}

func uploadRunScriptAfter(ctx context.Context, target SSHTarget, workdir string, spec *RunScriptSpec, prepare string) error {
	if spec == nil {
		return nil
	}
	remote := remoteUploadRunScriptCommand(workdir, spec.RemotePath)
	if isWindowsNativeTarget(target) {
		remote = windowsRemoteUploadRunScriptCommand(workdir, spec.RemotePath)
	}
	if prepare != "" {
		// Preparation previously had no stdin; login hooks must not consume script bytes.
		remote = "( " + prepare + " ) </dev/null && " + remote
	}
	var stdout, stderr bytes.Buffer
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		stdout.Reset()
		stderr.Reset()
		err = runSSHInputStream(ctx, target, remote, bytes.NewReader(spec.Data), &stdout, &stderr)
		if err == nil || !shouldRetrySSHPort(err) || attempt == 1 {
			break
		}
		// Preparation and overwriting the same script are safe to repeat.
		if err = sleepContext(ctx, idempotentSSHRetryDelay); err != nil {
			break
		}
	}
	if err != nil {
		detail := trimFailureDetail(strings.TrimSpace(stdout.String() + "\n" + stderr.String()))
		if detail != "" {
			return Exit(7, "upload script %s: %v: %s", spec.RemotePath, err, detail)
		}
		return Exit(7, "upload script %s: %v", spec.RemotePath, err)
	}
	return nil
}

func remoteUploadRunScriptCommand(workdir, remotePath string) string {
	dir := filepath.ToSlash(filepath.Dir(remotePath))
	script := "set -eu\numask 077\n" +
		"cd " + shellPathQuote(workdir) + "\n" +
		"mkdir -p " + shellQuote(dir) + "\n" +
		"cat > " + shellQuote(remotePath) + "\n" +
		"chmod 700 " + shellQuote(remotePath) + "\n"
	return remotePOSIXControlCommand(script)
}

func windowsRemoteUploadRunScriptCommand(workdir, remotePath string) string {
	return windowsRemoteUploadUTF8BOMFileCommand(workdir, remotePath)
}

func windowsRemoteUploadUTF8BOMFileCommand(workdir, remotePath string) string {
	script := `$ErrorActionPreference = "Stop"
Set-Location -LiteralPath ` + psQuote(workdir) + `
$path = ` + psQuote(remotePath) + `
$dir = Split-Path -Parent $path
if ($dir) { New-Item -ItemType Directory -Force -Path $dir | Out-Null }
$fullPath = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($path)
$stdin = [Console]::OpenStandardInput()
$memory = New-Object System.IO.MemoryStream
$stdin.CopyTo($memory)
$bytes = $memory.ToArray()
$hasBom = $false
if ($bytes.Length -ge 3 -and $bytes[0] -eq 0xEF -and $bytes[1] -eq 0xBB -and $bytes[2] -eq 0xBF) { $hasBom = $true }
if ($bytes.Length -ge 2 -and (($bytes[0] -eq 0xFF -and $bytes[1] -eq 0xFE) -or ($bytes[0] -eq 0xFE -and $bytes[1] -eq 0xFF))) { $hasBom = $true }
if ($hasBom) {
  [System.IO.File]::WriteAllBytes($fullPath, $bytes)
} else {
  $bom = [byte[]](0xEF, 0xBB, 0xBF)
  [byte[]]$out = $bom + $bytes
  [System.IO.File]::WriteAllBytes($fullPath, $out)
}
`
	return PowershellCommand(script)
}

func remoteRunScriptCommandWithEnvFiles(workdir string, env map[string]string, envFiles []string, script *RunScriptSpec, args []string, startup ...sshCommandStartup) string {
	var b strings.Builder
	writeRemoteCommandPrefix(&b, workdir, env, envFiles)
	body := `exec "$@"`
	if !script.Shebang {
		body = `exec bash "$@"`
	}
	if len(startup) > 0 {
		body = commandWithStartup(SSHTarget{TargetOS: targetLinux}, body, startup[0])
	}
	// Uploaded scripts retain their login startup directory semantics.
	if script.Shebang {
		b.WriteString(remotePortableShellInvocation(body, nil))
	} else {
		b.WriteString("bash -lc ")
		b.WriteString(shellQuote(body))
		b.WriteString(" bash")
	}
	b.WriteByte(' ')
	if !strings.HasPrefix(script.RemotePath, "/") {
		// Use the workspace captured before env files or login startup change cwd.
		b.WriteString(`"$1"/`)
	}
	b.WriteString(shellQuote(script.RemotePath))
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(shellQuote(arg))
	}
	return b.String() + ")"
}

func windowsRemoteRunScriptCommandWithEnvFiles(workdir string, env map[string]string, envFiles []string, script *RunScriptSpec, args []string, startup ...sshCommandStartup) string {
	var b bytes.Buffer
	writeWindowsRemotePrefix(&b, workdir, env, envFiles)
	command := []string{"powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script.RemotePath}
	writeWindowsCommandInvocation(&b, append(command, args...), startup...)
	return PowershellCommand(b.String())
}

func runScriptDisplay(script *RunScriptSpec, args []string) string {
	if script == nil {
		return strings.Join(args, " ")
	}
	words := append([]string{fmt.Sprintf("--script=%s", script.Source)}, args...)
	return strings.Join(readableShellWords(words), " ")
}

func runScriptRecordCommand(script *RunScriptSpec, args []string) []string {
	if script == nil {
		return args
	}
	if script.Source == "stdin" {
		return append([]string{"--script-stdin"}, args...)
	}
	return append([]string{"--script", script.Source}, args...)
}

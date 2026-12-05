package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRemotePruneSyncManifestFallsBackToPerlWithPythonShims(t *testing.T) {
	requirePOSIXToolProbe(t)
	for _, plain := range []bool{false, true} {
		name := "legacy"
		if plain {
			name = "plain"
		}
		t.Run(name, func(t *testing.T) {
			workdir, tools := t.TempDir(), t.TempDir()
			const token = "0123456789abcdef0123456789abcdef"
			mustWriteTestFile(t, filepath.Join(workdir, ".crabbox", "sync-manifest"), "keep.txt\x00stale.txt\x00")
			mustWriteTestFile(t, filepath.Join(workdir, ".crabbox", remoteSyncPendingManifestName(token)), "keep.txt\x00")
			mustWriteTestFile(t, filepath.Join(workdir, ".crabbox", remoteSyncPendingDeletedName(token)), "")
			for _, file := range []string{"keep.txt", "stale.txt", "unmanaged.txt"} {
				mustWriteTestFile(t, filepath.Join(workdir, file), file)
			}
			for _, name := range []string{"cat", "dirname", "rm", "rmdir", "mktemp", "od", "perl"} {
				mustWriteTestCommandWrapper(t, tools, name)
			}
			mustWriteTestFailingCommand(t, tools, "python3", 1)
			mustWriteTestFailingCommand(t, tools, "python", 1)
			command := remotePruneSyncManifestForTargetMode(SSHTarget{TargetOS: targetMacOS}, workdir, token, plain)
			// Inject only the test tool directory into the otherwise hermetic
			// plain command, so both paths see discoverable installation shims.
			if plain {
				command = strings.Replace(command, "PATH=/usr/bin:/bin", "PATH="+shellQuote(tools), 1)
			}
			cmd := exec.Command("/bin/sh", "-c", command)
			cmd.Env = []string{"PATH=" + tools}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("prune with Python shims: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(workdir, "stale.txt")); !os.IsNotExist(err) {
				t.Fatalf("managed stale file remains: %v", err)
			}
			for _, file := range []string{"keep.txt", "unmanaged.txt"} {
				if _, err := os.Stat(filepath.Join(workdir, file)); err != nil {
					t.Fatalf("retained file %s: %v", file, err)
				}
			}
		})
	}
}

func TestLocalActionsSetupPythonRejectsShims(t *testing.T) {
	requirePOSIXToolProbe(t)
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "unusable", true: "working python fallback"}[fallback], func(t *testing.T) {
			tools := t.TempDir()
			mustWriteTestFailingCommand(t, tools, "python3", 1)
			if fallback {
				writeExecutable(t, filepath.Join(tools, "python"), "#!/bin/sh\nexit 0\n")
			}
			cmd := exec.Command("/bin/bash", "-c", "set -e\n"+localActionsRuntimeShell()+"\n__crabbox_setup_python ''\n")
			cmd.Env = []string{"PATH=" + tools}
			out, err := cmd.CombinedOutput()
			if fallback && err != nil || !fallback && exitCode(err) != 2 {
				t.Fatalf("fallback=%t: %v\n%s", fallback, err, out)
			}
		})
	}
}

func TestOptionalRunnerToolCacheSkipsPythonShim(t *testing.T) {
	requirePOSIXToolProbe(t)
	tools := t.TempDir()
	mustWriteTestFailingCommand(t, tools, "python3", 1)
	cmd := exec.Command("/bin/bash", "-c", "set -e\nrunner_arch=x64\n"+githubActionsRunnerToolCacheSeedScript())
	cmd.Env = []string{"PATH=" + tools}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("optional cache seeding must skip unusable Python: %v\n%s", err, out)
	}
}

func TestPythonVenvPreflightRejectsPythonShimAsMissing(t *testing.T) {
	requirePOSIXToolProbe(t)
	tools := t.TempDir()
	mustWriteTestFailingCommand(t, tools, "python3", 1)
	cmd := exec.Command("/bin/sh", "-c", pythonVenvPreflightWorker(t.TempDir()))
	cmd.Env = []string{"PATH=" + tools}
	if out, err := cmd.CombinedOutput(); exitCode(err) != pythonVenvMissingInterpreter {
		t.Fatalf("shim must be a missing interpreter: %v\n%s", err, out)
	}
}

func TestRemoteGitSeedRejectsGitShimBeforePreparation(t *testing.T) {
	requirePOSIXToolProbe(t)
	tools := t.TempDir()
	mustWriteTestFailingCommand(t, tools, "git", 1)
	for _, branch := range []string{"main", ""} {
		t.Run("branch="+branch, func(t *testing.T) {
			command := remoteGitSeed(filepath.Join(t.TempDir(), "repo"), gitCoherencePlan{
				RemoteURL: "https://example.com/repo.git", Target: strings.Repeat("a", 40), Tree: strings.Repeat("b", 40), Branch: branch,
			})
			// Ensure a broken prerequisite can never reach real Git/network IO.
			command = strings.ReplaceAll(command, "/usr/bin/git", filepath.Join(tools, "git"))
			cmd := exec.Command("/bin/sh", "-c", command)
			cmd.Env = []string{"PATH=" + tools}
			out, err := cmd.CombinedOutput()
			wantCode := 127
			if branch == "" {
				wantCode = gitOriginRuntimeFallbackExitCode
			}
			if exitCode(err) != wantCode || strings.Contains(string(out), "phase=prepare") {
				t.Fatalf("Git shim reached preparation: %v\n%s", err, out)
			}
		})
	}
}

func requirePOSIXToolProbe(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX guest script")
	}
}

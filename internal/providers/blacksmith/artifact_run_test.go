package blacksmith

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func requireBlacksmithArtifactShell(t *testing.T) {
	t.Helper()
	for _, command := range []string{"/bin/sh", "bash", "timeout", "sha256sum"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("synthetic Blacksmith shell fixtures require %s: %v", command, err)
		}
	}
}

func testWriteBlacksmithFile(t *testing.T, root, name, text string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func syntheticBlacksmithCommand(t *testing.T, req core.LocalCommandRequest) string {
	t.Helper()
	args := req.Args
	if len(args) >= 2 && args[0] == "--org" {
		args = args[2:]
	}
	if len(args) >= 2 && args[0] == "testbox" && args[1] == "run" {
		for args = args[2:]; len(args) > 0; {
			switch args[0] {
			case "--id", "--ssh-private-key", "--wait-timeout":
				if len(args) < 2 {
					t.Fatal("missing native option value")
				}
				args = args[2:]
			case "--debug":
				args = args[1:]
			default:
				return args[0]
			}
		}
	}
	t.Fatal("missing native run command")
	return ""
}

// Synthetic native transport only: execute Crabbox's actual command inside the
// status/activity wrapper observed in Blacksmith CLI 0.4.60. No native CLI,
// credentials, sync, or lease exists; callers isolate HOME before execution.
func runSyntheticBlacksmithCommand(t *testing.T, ctx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
	t.Helper()
	if req.Stdin != nil || !req.DisableOutputCapture || (req.Dir != "" && req.CancelGracePeriod <= 0) {
		t.Errorf("unbounded or changed native request: dir=%q stdin=%v capture=%t grace=%s", req.Dir, req.Stdin != nil, req.DisableOutputCapture, req.CancelGracePeriod)
	}
	command := fmt.Sprintf("cd %s && (touch ~/.testbox-last-activity || true) && %s; __ec=$?; touch ~/.testbox-last-activity; exit $__ec", core.ShellQuote("."), syntheticBlacksmithCommand(t, req))
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = req.Dir, req.Stdout, req.Stderr
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + t.TempDir()}
	cmd.Env = append(cmd.Env, req.Env...)
	err := cmd.Run()
	code := 0
	if err != nil {
		code = 1
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			code = ee.ExitCode()
		}
	}
	return core.LocalCommandResult{ExitCode: code}, err
}

func readBlacksmithArchive(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[header.Name] = string(data)
	}
}

func testPreparedBlacksmithArtifactRoot(t *testing.T, nativeRoot string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "prepared artifact's workspace")
	for _, dir := range []string{root, filepath.Join(nativeRoot, ".git")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(root, filepath.Join(nativeRoot, ".git/crabbox-artifact-root")); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestBlacksmithArtifactRunShellAndTerminalExit(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, workspace := range []string{"native", "prepared"} {
		for _, tt := range []struct {
			name, command, stdout, stderr, directory string
			argv                                     []string
			code                                     int
		}{
			{name: "zero", command: "printf original > report; printf out; printf err >&2", stdout: "out", stderr: "err"},
			{name: "backslash-workdir", directory: `working\directory`, command: "printf original > report"},
			{name: "newline-workdir", directory: "working\ndirectory", command: "printf original > report"},
			{name: "trailing-newline-workdir", directory: "working\n", command: "printf original > report"},
			{name: "trailing-newlines-workdir", directory: "working\n\n", command: "printf original > report"},
			{name: "one", command: "printf original > report; exit 1", code: 1},
			{name: "explicit-exit", command: "printf original > report; exit 23; printf BAD", code: 23},
			{name: "exec", command: "printf original > report; exec bash -c 'exit 23'", code: 23},
			{name: "errexit", command: "set -e\nprintf original > report\nfalse\nprintf BAD", code: 1},
			{name: "trap-cd", command: "trap 'printf trapped' EXIT; printf original > report; mkdir child; cd child; printf wrong > report; exit 23", code: 23, stdout: "trapped"},
			{name: "argv", argv: []string{"printf", "%s", "a b", "'quoted'", "$HOME"}, stdout: "a b'quoted'$HOME"},
			{name: "env", argv: []string{"VALUE=a b", "bash", "-c", `printf '%s' "$VALUE"`}, stdout: "a b"},
			{name: "multiline", command: "printf 'line1\\nline2\\n'\nprintf original > report", stdout: "line1\nline2\n"},
			{name: "terminal-heredoc", command: "cat <<'DATA'\nliteral $HOME and 'quotes'\nDATA", stdout: "literal $HOME and 'quotes'\n"},
			{name: "escaped-trailing-space", command: "printf '%s' tail\\ ", stdout: "tail "},
			{name: "literal-control-bytes", command: "printf 'out\\036bytes\\037tail'; printf 'err\\036bytes\\037tail' >&2; printf original > report", stdout: "out\x1ebytes\x1ftail", stderr: "err\x1ebytes\x1ftail"},
			{name: "literal-control-bytes-failure", command: "printf 'out\\036bytes\\037tail'; printf 'err\\036bytes\\037tail' >&2; printf original > report; exit 23", stdout: "out\x1ebytes\x1ftail", stderr: "err\x1ebytes\x1ftail", code: 23},
			{name: "stdin", command: "read value; printf 'read=%s' $?; printf original > report", stdout: "read=1"},
			{name: "signal-like", command: "printf original > report; exit 137", code: 137},
			{name: "signal", command: "printf original > report; kill -TERM $$", code: 143},
		} {
			t.Run(workspace+"/"+tt.name, func(t *testing.T) {
				isolateArtifactOwnership(t)
				repo := t.TempDir()
				if tt.directory != "" {
					repo = filepath.Join(repo, tt.directory)
					if err := os.Mkdir(repo, 0700); err != nil {
						t.Fatal(err)
					}
				}
				t.Chdir(repo)
				testWriteBlacksmithFile(t, repo, "report", "original")
				if workspace == "prepared" {
					artifactRoot := testPreparedBlacksmithArtifactRoot(t, repo)
					testWriteBlacksmithFile(t, artifactRoot, "report", "original")
					testWriteBlacksmithFile(t, repo, "report", "stale transport")
					testWriteBlacksmithFile(t, repo, "transport-input", "uploaded")
				}
				const id = "tbx_supervisor"
				prepareBlacksmithGuestKey(t, id)
				testOwnedBlacksmithClaim(t, id, "jade-krill", repo)
				runs := 0
				runner := &blacksmithFuncRunner{fn: func(req core.LocalCommandRequest) (core.LocalCommandResult, error) {
					runs++
					if req.Dir != repo {
						t.Error("native sync cwd changed")
					}
					return runSyntheticBlacksmithCommand(t, t.Context(), req)
				}}
				backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
				var stdout, stderr bytes.Buffer
				backend.rt.Stdout, backend.rt.Stderr = &stdout, &stderr
				command, shell := tt.argv, false
				if command == nil {
					command, shell = []string{tt.command}, true
				}
				if workspace == "prepared" {
					command = []string{"test -f transport-input || exit 90\ncd -P ./.git/crabbox-artifact-root || exit 91\n" + blacksmithCommandString(command, shell)}
					shell = true
				}
				result, err := backend.Run(t.Context(), core.RunRequest{ID: id, Repo: core.Repo{Root: repo}, Command: command, ShellMode: shell, ArtifactGlobs: []string{"report"}, RequiredArtifactGlobs: []string{"report"}, TimingJSON: true})
				if result.ExitCode != tt.code || (err == nil) != (tt.code == 0) || runs != 1 || result.CommandText != blacksmithCommandString(command, shell) {
					t.Fatalf("code=%d err=%v runs=%d text=%q", result.ExitCode, err, runs, result.CommandText)
				}
				if stdout.String() != tt.stdout || !strings.Contains(stderr.String(), tt.stderr) {
					t.Fatalf("streams stdout=%q stderr=%q", stdout.String(), stderr.String())
				}
				if strings.Contains(stdout.String()+stderr.String()+result.LogExcerpt, "__CRABBOX_ARTIFACT_") || strings.Contains(stdout.String()+stderr.String()+result.LogExcerpt, "\x1eCRABBOX_BS_") {
					t.Fatal("protocol leaked")
				}
				if tt.code >= 128 {
					assertArtifactTransferCalls(t, runner.calls, 0)
					if len(result.Artifacts) != 0 {
						t.Fatal("signal-like exit published")
					}
					return
				}
				assertArtifactTransferCalls(t, runner.calls, 1)
				if len(result.Artifacts) != 1 || readBlacksmithArchive(t, result.Artifacts[0].Path)["report"] != "original" {
					t.Fatalf("wrong archive: %+v", result.Artifacts)
				}
				info, err := os.Stat(result.Artifacts[0].Path)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("archive is not private")
				}
				if tt.code != 0 {
					bundles, _ := filepath.Glob(filepath.Join(repo, ".crabbox/captures/*.tar.gz"))
					if len(bundles) != 1 {
						t.Fatalf("failure bundles=%v", bundles)
					}
					for name, data := range readBlacksmithArchive(t, bundles[0]) {
						if strings.Contains(data, "\x1eCRABBOX_BS_") || strings.Contains(data, "__CRABBOX_ARTIFACT_") || strings.Contains(data, "H4sI") {
							t.Fatalf("payload leaked to %s", name)
						}
					}
				}
			})
		}
	}
}

func TestBlacksmithArtifactRunBoundsNonRecursiveEnumeration(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	find, err := exec.LookPath("find")
	if err != nil {
		t.Fatal(err)
	}
	find, err = filepath.Abs(find)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"tar", "tee"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name, glob string
		want       []string
		overDepth  []string
	}{
		{
			name: "literal directory", glob: "reports/data/*.json",
			want:      []string{"reports/data/summary.json"},
			overDepth: []string{"reports/data/deep/hidden.json"},
		},
		{
			name: "wildcard directory", glob: "reports/run.*/diagnostics/*.json",
			want:      []string{"reports/run.a/diagnostics/start.json", "reports/run.b/diagnostics/end.json"},
			overDepth: []string{"reports/run.a/diagnostics/deep/hidden.json", "reports/runtime/lib/node_modules/pkg/package.json"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolateArtifactOwnership(t)
			// Reproduce Bash's remote-shell startup heuristic, which can skip
			// BASH_ENV. Enumeration observation must not depend on startup files.
			t.Setenv("SSH_CLIENT", "192.0.2.1 1234 22")
			t.Setenv("SHLVL", "0")
			repo := t.TempDir()
			t.Chdir(repo)
			root := testPreparedBlacksmithArtifactRoot(t, repo)
			for _, name := range []string{
				"reports/data/summary.json", "reports/data/note.txt",
				"reports/data/deep/hidden.json",
				"reports/run.a/diagnostics/start.json", "reports/run.b/diagnostics/end.json",
				"reports/run.a/diagnostics/deep/hidden.json",
				"reports/runtime/lib/node_modules/pkg/package.json",
				"reports/.git/private.json", "reports/.crabbox/private.json",
			} {
				testWriteBlacksmithFile(t, root, name, name+"\n")
			}
			traceDir := t.TempDir()
			// Observe the real find output separately for every enumeration;
			// neither the supervisor, collector nor protocol is substituted.
			bin := t.TempDir()
			observer := "#!/bin/bash\nset -euo pipefail\n" +
				"trace=$(mktemp " + core.ShellQuote(filepath.Join(traceDir, "find.XXXXXX")) + ")\n" +
				"printf '%s\\0' \"$@\" > \"$trace.argv\"\n" +
				core.ShellQuote(find) + " \"$@\" | tee \"$trace.paths\"\n"
			if err := os.WriteFile(filepath.Join(bin, "find"), []byte(observer), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			const id = "tbx_globdepth"
			prepareBlacksmithGuestKey(t, id)
			testOwnedBlacksmithClaim(t, id, "fixture-run", repo)
			var nativeOutput, stdout, stderr bytes.Buffer
			runs := 0
			runner := &blacksmithFuncRunner{fn: func(req core.LocalCommandRequest) (core.LocalCommandResult, error) {
				runs++
				req.Stdout = io.MultiWriter(req.Stdout, &nativeOutput)
				return runSyntheticBlacksmithCommand(t, t.Context(), req)
			}}
			provider, err := core.ProviderFor("blacksmith-testbox")
			if err != nil {
				t.Fatal(err)
			}
			backend, err := provider.Configure(core.BaseConfig(), core.Runtime{
				Stdout: &stdout, Stderr: &stderr, Clock: testClock{}, Exec: runner,
			})
			if err != nil {
				t.Fatal(err)
			}
			delegated, ok := backend.(core.DelegatedRunBackend)
			if !ok {
				t.Fatal("registered provider does not support delegated runs")
			}
			result, err := delegated.Run(t.Context(), core.RunRequest{
				ID: id, Repo: core.Repo{Root: repo}, Command: []string{":"}, ShellMode: true,
				ArtifactGlobs: []string{tt.glob}, RequiredArtifactGlobs: []string{tt.glob},
			})
			if err != nil || result.ExitCode != 0 || runs != 1 || len(result.Artifacts) != 1 {
				t.Fatalf("registered run/publication failed: result=%+v runs=%d err=%v", result, runs, err)
			}
			assertArtifactTransferCalls(t, runner.calls, 1)
			archive := result.Artifacts[0]
			info, err := os.Stat(archive.Path)
			if err != nil || info.Mode().Perm() != 0600 || info.Size() != int64(archive.Bytes) {
				t.Fatalf("archive publication metadata changed: info=%v err=%v", info, err)
			}
			files := readBlacksmithArchive(t, archive.Path)
			if len(files) != len(tt.want) {
				t.Fatalf("archive membership changed: %v", files)
			}
			for _, name := range tt.want {
				got, ok := files[name]
				if !ok || sha256.Sum256([]byte(got)) != sha256.Sum256([]byte(name+"\n")) {
					t.Fatalf("archive content changed for %s", name)
				}
			}
			required := fmt.Sprintf("required artifact %s matched=%d\n", tt.glob, len(tt.want))
			if strings.Count(nativeOutput.String(), required) != 1 {
				t.Fatalf("required membership changed: want %q", required)
			}
			if strings.Contains(stdout.String()+stderr.String()+result.LogExcerpt, "\x1eCRABBOX_BS_") {
				t.Fatal("native protocol leaked")
			}
			t.Logf("registered run: protocol/publication/required matches/archive bytes/content hashes PASS; members=%q bytes=%d", tt.want, archive.Bytes)
			traces, err := filepath.Glob(filepath.Join(traceDir, "*.paths"))
			if err != nil || len(traces) == 0 {
				t.Fatalf("missing real enumeration traces: %v", err)
			}
			var allPaths []byte
			for _, path := range traces {
				paths, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				argv, err := os.ReadFile(strings.TrimSuffix(path, ".paths") + ".argv")
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("find argv=%q output=%q", argv, paths)
				allPaths = append(allPaths, paths...)
			}
			for _, name := range tt.want {
				if bytes.Count(allPaths, []byte(name+"\x00")) != 3 {
					t.Fatalf("expected real required and two collection enumerations for %s: %q", name, allPaths)
				}
			}
			for _, name := range tt.overDepth {
				if bytes.Contains(allPaths, []byte(name+"\x00")) {
					t.Errorf("over-depth find enumeration despite correct published archive: %s", name)
				}
			}
		})
	}
}

func TestBlacksmithArtifactPreflightsSCPBeforeWorkload(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{name: "missing"},
		{name: "non-executable", mode: 0o600},
		{name: "setuid", mode: 0o700 | os.ModeSetuid},
		{name: "setgid", mode: 0o700 | os.ModeSetgid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateArtifactOwnership(t)
			childPATH := os.Getenv("PATH")
			prepareBlacksmithGuestKey(t, "tbx_preflight")
			parentBin := t.TempDir()
			for _, name := range []string{"blacksmith", "ps", "ssh"} {
				path, err := exec.LookPath(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(parentBin, name)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mode != 0 {
				path := filepath.Join(parentBin, "scp")
				if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if tc.mode&os.ModeSetgid != 0 {
					if err := os.Chown(path, -1, os.Getegid()); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chmod(path, tc.mode); err != nil {
					t.Fatal(err)
				}
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid) != tc.mode {
					t.Fatalf("fixture mode=%v, want %v", info.Mode(), tc.mode)
				}
			}
			t.Setenv("PATH", parentBin)
			repo := t.TempDir()
			runs := 0
			runner := artifactTestRunner(t, func(ctx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
				runs++
				// Keep shell tools available without masking the missing local helper.
				req.Env = append(req.Env, "PATH="+childPATH)
				return runSyntheticBlacksmithCommand(t, ctx, req)
			})
			backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
			outcome, ended, artifacts, err := backend.runArtifactTestbox(t.Context(), core.RunRequest{
				Repo: core.Repo{Root: repo}, Command: []string{"printf started > workload-started; printf payload > report"}, ShellMode: true,
				ArtifactGlobs: []string{"report"}, RequiredArtifactGlobs: []string{"report"},
			}, "tbx_preflight", nil, nil, nil, time.Second)
			code := outcome.code
			_, markerErr := os.Stat(filepath.Join(repo, "workload-started"))
			if err == nil || !strings.Contains(err.Error(), "scp") || code == 0 || !ended.IsZero() || len(artifacts) != 0 || runs != 0 || !errors.Is(markerErr, os.ErrNotExist) {
				t.Fatalf("invalid helper reached workload: code=%d ended=%v artifacts=%v runs=%d marker=%v err=%v", code, ended, artifacts, runs, markerErr, err)
			}
		})
	}
}

func TestBlacksmithPreparedArtifactWorkspaceCapability(t *testing.T) {
	for _, name := range []string{"blacksmith-testbox", "blacksmith"} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := core.App{Stdout: &stdout, Stderr: &stderr}
			if err := app.Run(t.Context(), []string{"providers", "describe", name, "--json"}); err != nil {
				t.Fatalf("describe: %v: %s", err, stderr.String())
			}
			var description struct {
				SchemaVersion int
				Provider      struct{ Canonical string }
				Capabilities  struct{ Features []string }
			}
			if err := json.Unmarshal(stdout.Bytes(), &description); err != nil {
				t.Fatal(err)
			}
			if description.SchemaVersion != 2 || description.Provider.Canonical != "blacksmith-testbox" || !containsString(description.Capabilities.Features, "prepared-artifact-workspace") {
				t.Fatalf("prepared artifact capability missing from public description: %+v", description)
			}
		})
	}
}

func TestBlacksmithArtifactWorkspaceBinding(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, mode := range []string{"relative", "retarget", "replace-directory", "created-by-workload", "file", "directory", "dangling", "file-target", "loop"} {
		t.Run(mode, func(t *testing.T) {
			repo := t.TempDir()
			root := testPreparedBlacksmithArtifactRoot(t, repo)
			binding := filepath.Join(repo, ".git/crabbox-artifact-root")
			testWriteBlacksmithFile(t, repo, "report", "stale transport")
			testWriteBlacksmithFile(t, root, "report", "before workload")
			command := "printf started > workload-started\ncd -P ./.git/crabbox-artifact-root || exit 91\nprintf prepared > report\n"
			invalid := false
			switch mode {
			case "relative":
				relative, err := filepath.Rel(filepath.Dir(binding), root)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(binding); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(relative, binding); err != nil {
					t.Fatal(err)
				}
			case "retarget", "created-by-workload":
				other := t.TempDir()
				testWriteBlacksmithFile(t, other, "report", "wrong binding")
				retarget := "rm -f " + core.ShellQuote(binding) + "\nln -s " + core.ShellQuote(other) + " " + core.ShellQuote(binding) + "\n"
				if mode == "created-by-workload" {
					if err := os.Remove(binding); err != nil {
						t.Fatal(err)
					}
					command = "printf prepared > report\n" + retarget
				} else {
					command += retarget
				}
			case "replace-directory":
				command += "mv " + core.ShellQuote(root) + " " + core.ShellQuote(root+"-moved") + "\nmkdir " + core.ShellQuote(root) + "\nprintf replacement > " + core.ShellQuote(filepath.Join(root, "report")) + "\n"
			default:
				invalid = true
				if err := os.Remove(binding); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "file":
					testWriteBlacksmithFile(t, repo, ".git/crabbox-artifact-root", root)
				case "directory":
					if err := os.Mkdir(binding, 0700); err != nil {
						t.Fatal(err)
					}
				default:
					target := filepath.Join(root, "missing")
					if mode == "file-target" {
						target = filepath.Join(root, "report")
					} else if mode == "loop" {
						target = binding
					}
					if err := os.Symlink(target, binding); err != nil {
						t.Fatal(err)
					}
				}
			}
			receipt, err := newBlacksmithArtifactReceipt(time.Now)
			if err != nil {
				t.Fatal(err)
			}
			receipt.output = io.Discard
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			protocol := blacksmithControlDemux{data: receipt.data, record: receipt.record, cancel: cancel}
			req := core.RunRequest{Command: []string{command}, ShellMode: true, ArtifactGlobs: []string{"report"}, RequiredArtifactGlobs: []string{"report"}}
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", receipt.command(req, blacksmithCollectionTimeout))
			var stderr bytes.Buffer
			cmd.Dir, cmd.Stdout, cmd.Stderr = repo, &protocol, &stderr
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}
			err = cmd.Run()
			protocol.finish()
			archive := filepath.Join(repo, receipt.remotePath())
			if invalid {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 || receipt.stage != 0 || protocol.err != nil ||
					!strings.Contains(stderr.String(), "invalid prepared artifact workspace") {
					t.Fatalf("invalid binding was not rejected before workload: stage=%d err=%v protocol=%v stderr=%q", receipt.stage, err, protocol.err, &stderr)
				}
				if _, err := os.Stat(filepath.Join(repo, "workload-started")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid binding allowed workload side effect: %v", err)
				}
				if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid binding allowed archive creation: %v", err)
				}
				return
			}
			if err != nil || protocol.err != nil || receipt.stage != 3 || receipt.code != 0 {
				t.Fatalf("supervisor did not complete cleanly: stage=%d workload=%d err=%v protocol=%v stderr=%q", receipt.stage, receipt.code, err, protocol.err, &stderr)
			}
			if err := receipt.validateArchiveReceipt(); err != nil {
				t.Fatal(err)
			}
			if got := readBlacksmithArchive(t, archive)["report"]; got != "prepared" {
				t.Fatalf("collected %q instead of the captured artifact workspace", got)
			}
		})
	}
}

func TestBlacksmithArtifactRunCollectionFailurePreservesWorkload(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, kind := range []string{"required", "files", "compressed-bytes", "local-write", "remote-timeout"} {
		for _, code := range []int{0, 1, 23} {
			t.Run(fmt.Sprintf("%s/%d", kind, code), func(t *testing.T) {
				isolateArtifactOwnership(t)
				repo := t.TempDir()
				t.Chdir(repo)
				const id = "tbx_collectfailure"
				prepareBlacksmithGuestKey(t, id)
				testOwnedBlacksmithClaim(t, id, "jade-krill", repo)
				req := core.RunRequest{ID: id, Repo: core.Repo{Root: repo}, Command: []string{fmt.Sprintf("exit %d", code)}, ArtifactGlobs: []string{"reports/**"}}
				switch kind {
				case "required":
					req.RequiredArtifactGlobs = []string{"reports/missing"}
				case "files":
					for i := 0; i <= core.DelegatedRunArtifactDefaultMaxFiles; i++ {
						testWriteBlacksmithFile(t, repo, fmt.Sprintf("reports/%d", i), "x")
					}
				case "compressed-bytes":
					testWriteBlacksmithFile(t, repo, "reports/report", "small fixture")
				case "local-write":
					testWriteBlacksmithFile(t, repo, ".crabbox/runs", "not a directory")
				}
				runs := 0
				runner := &blacksmithFuncRunner{fn: func(native core.LocalCommandRequest) (core.LocalCommandResult, error) {
					runs++
					if kind == "compressed-bytes" {
						// The collector's small-limit tests own archive construction;
						// this boundary preserves workload status when metadata exceeds its cap.
						start, exit, end := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, native), code)
						metadata, _ := testBlacksmithArtifactMetadata(t, native, makeTarGz(t, map[string]string{"reports/report": "small fixture"}))
						metadata = regexp.MustCompile(`:bytes:[0-9]+`).ReplaceAllString(metadata, fmt.Sprintf(":bytes:%d", core.DelegatedRunArtifactDefaultMaxBytes+1))
						fmt.Fprint(native.Stdout, start+exit+metadata+end)
						return core.LocalCommandResult{}, nil
					}
					if kind == "remote-timeout" {
						start, exit, end := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, native), code)
						fmt.Fprint(native.Stdout, start+exit+strings.Replace(end, ":end:0", ":end:124", 1))
						return core.LocalCommandResult{}, nil
					}
					return runSyntheticBlacksmithCommand(t, t.Context(), native)
				}}
				backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
				var stderr bytes.Buffer
				backend.rt.Stderr = &stderr
				result, err := backend.Run(t.Context(), req)
				want := code
				if code == 0 {
					want = 7
					if kind == "local-write" {
						want = 2
					}
				}
				var ee core.ExitError
				if !errors.As(err, &ee) || ee.Code != want || result.ExitCode != want || len(result.Artifacts) != 0 {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if kind == "remote-timeout" && (runs != 1 || !strings.Contains(stderr.String(), "blacksmith artifact retrieval failed: collection exited 124\n")) {
					t.Fatalf("remote collection timeout not reported: runs=%d stderr=%q", runs, stderr.String())
				}
				wantDownloads := 0
				if kind == "local-write" {
					wantDownloads = 1
				}
				assertArtifactTransferCalls(t, runner.calls, wantDownloads)
			})
		}
	}
}

func testBlacksmithReceiptFrames(t *testing.T, command string, code int) (string, string, string) {
	t.Helper()
	match := regexp.MustCompile(`CRABBOX_BS_([0-9a-f]{64}):`).FindStringSubmatch(command)
	if len(match) != 2 {
		t.Fatal("no nonce")
	}
	prefix := "\x1eCRABBOX_BS_" + match[1] + ":"
	return prefix + "start\x1f", fmt.Sprintf("%sexit:%d\x1f", prefix, code), prefix + "end:0\x1f"
}

func TestBlacksmithArtifactReceiptAdversarial(t *testing.T) {
	archive := makeTarGz(t, map[string]string{"report": "synthetic"})
	for _, kind := range []string{"valid", "missing-start", "missing-exit", "missing-end", "stale", "duplicate-start", "duplicate-exit", "duplicate-end", "order", "truncated", "malformed", "oversized-record", "partial-archive", "duplicate-archive", "native-before", "native-after", "nil-error-nonzero", "zero-code-error", "cancel", "overflow", "diagnostics-overflow", "wrong-stream"} {
		t.Run(kind, func(t *testing.T) {
			isolateArtifactOwnership(t)
			repo := t.TempDir()
			t.Chdir(repo)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stdout, stderr bytes.Buffer
			runner := artifactTestRunner(t, func(runCtx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
				start, exit, end := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, req), 0)
				contents := archive
				if kind == "duplicate-archive" {
					contents = append(append([]byte(nil), archive...), archive...)
				}
				payload, archivePath := testBlacksmithArtifactMetadata(t, req, contents)
				output := start + "ordinary\n" + exit + payload + end
				switch kind {
				case "missing-start":
					output = exit + payload + end
				case "missing-exit":
					output = start + payload + end
				case "missing-end":
					output = start + exit + payload
				case "stale":
					nonce := strings.TrimSuffix(strings.TrimPrefix(start, "\x1eCRABBOX_BS_"), ":start\x1f")
					stale := "0" + nonce[1:]
					if nonce[0] == '0' {
						stale = "1" + nonce[1:]
					}
					output = strings.ReplaceAll(output, nonce, stale)
				case "duplicate-start":
					output = start + output
				case "duplicate-exit":
					output = start + exit + exit + payload + end
				case "duplicate-end":
					output += end
				case "order":
					output = exit + start + payload + end
				case "truncated":
					output = start + exit + payload + end[:len(end)-1]
				case "malformed":
					output = start + strings.Replace(exit, "exit:0", "exit:00", 1) + payload + end
				case "oversized-record":
					output = start[:len(start)-1] + strings.Repeat("x", 129-len(start)+2) + payload
				case "partial-archive":
					if err := os.WriteFile(archivePath, archive[:len(archive)/2], 0o600); err != nil {
						t.Fatal(err)
					}
				case "native-before":
					return core.LocalCommandResult{ExitCode: 1}, errors.New("transport lost")
				case "overflow":
					output = start + exit + regexp.MustCompile(`:bytes:[0-9]+`).ReplaceAllString(payload, fmt.Sprintf(":bytes:%d", core.DelegatedRunArtifactDefaultMaxBytes+1)) + end
				case "diagnostics-overflow":
					output = start + exit + strings.Repeat("x", int(blacksmithArtifactDiagnosticCaptureBytes)+1)
				}
				writer := req.Stdout
				if kind == "wrong-stream" {
					writer = req.Stderr
				}
				chunk := 7
				if len(output) > 10000 {
					chunk = 8192
				}
				for len(output) > 0 {
					n := min(chunk, len(output))
					_, _ = io.WriteString(writer, output[:n])
					output = output[n:]
				}
				if kind == "overflow" || kind == "diagnostics-overflow" {
					if runCtx.Err() == nil {
						t.Error("overflow did not cancel")
					}
				}
				if kind == "cancel" {
					cancel()
				}
				if kind == "native-after" {
					return core.LocalCommandResult{ExitCode: 1}, errors.New("late transport loss")
				}
				if kind == "nil-error-nonzero" {
					return core.LocalCommandResult{ExitCode: 23}, nil
				}
				if kind == "zero-code-error" {
					return core.LocalCommandResult{}, errors.New("late transport loss")
				}
				return core.LocalCommandResult{}, nil
			})
			backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
			backend.rt.Stdout, backend.rt.Stderr = &stdout, &stderr
			prepareBlacksmithGuestKey(t, "tbx_receipt")
			outcome, _, collected, err := backend.runArtifactTestbox(ctx, core.RunRequest{Repo: core.Repo{Root: repo}, Command: []string{"true"}, ArtifactGlobs: []string{"report"}}, "tbx_receipt", nil, nil, nil, time.Second)
			code := outcome.code
			if kind == "valid" {
				if err != nil || code != 0 || len(collected) != 1 {
					t.Fatalf("code=%d collected=%+v err=%v", code, collected, err)
				}
			} else if code == 0 && err == nil || len(collected) != 0 {
				t.Fatalf("accepted %s code=%d err=%v", kind, code, err)
			}
			if strings.Contains(stdout.String()+stderr.String(), "CRABBOX_") || bytes.Contains(append(stdout.Bytes(), stderr.Bytes()...), archive[:min(len(archive), 20)]) || strings.Contains(stdout.String()+stderr.String(), "\x1e") {
				t.Fatal("payload leaked")
			}
		})
	}
}

func TestBlacksmithArtifactRunBudgets(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, kind := range []string{"workload-outlives-budget", "local-collection-stall", "remote-collection-timeout", "sync-stall", "startup-failure", "missing-timeout", "unsupported-timeout"} {
		for _, code := range []int{0, 1, 23} {
			runTest := func(t *testing.T) {
				isolateArtifactOwnership(t)
				repo := t.TempDir()
				t.Chdir(repo)
				testWriteBlacksmithFile(t, testPreparedBlacksmithArtifactRoot(t, repo), "report", "synthetic")
				if kind == "startup-failure" {
					testWriteBlacksmithFile(t, repo, "bash-env", "exit 9\n")
				}
				if kind == "sync-stall" {
					t.Setenv("CRABBOX_BLACKSMITH_SYNC_TIMEOUT_MS", "20")
				}
				budget := 100 * time.Millisecond
				workloadWait := "0.2"
				if kind == "workload-outlives-budget" {
					budget, workloadWait = 3*time.Second, "3.2"
				}
				runner := artifactTestRunner(t, func(runCtx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
					if kind == "startup-failure" {
						req.Env = []string{"BASH_ENV=" + filepath.Join(repo, "bash-env")}
					}
					switch kind {
					case "local-collection-stall":
						start, exit, _ := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, req), code)
						fmt.Fprint(req.Stdout, start+exit)
						<-runCtx.Done()
						return core.LocalCommandResult{ExitCode: 1}, runCtx.Err()
					case "sync-stall":
						fmt.Fprintln(req.Stdout, "Syncing from repo root: /synthetic")
						<-runCtx.Done()
						return core.LocalCommandResult{ExitCode: 1}, runCtx.Err()
					case "remote-collection-timeout":
						// Buffer receipts until the real remote timeout finishes so
						// the equal local budget starts only after native completion.
						for i, arg := range req.Args {
							if arg == syntheticBlacksmithCommand(t, req) {
								req.Args[i] = strings.Replace(arg, "set -euo pipefail", "sleep 1; set -euo pipefail", 1)
							}
						}
						stdout, stderr := req.Stdout, req.Stderr
						var out, errout bytes.Buffer
						req.Stdout, req.Stderr = &out, &errout
						native, err := runSyntheticBlacksmithCommand(t, t.Context(), req)
						_, _, end := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, req), code)
						if err != nil || native.ExitCode != 0 || !strings.HasSuffix(out.String(), strings.Replace(end, ":end:0", ":end:124", 1)) {
							t.Errorf("remote timeout did not complete cleanly: code=%d err=%v", native.ExitCode, err)
						}
						_, _ = stdout.Write(out.Bytes())
						_, _ = stderr.Write(errout.Bytes())
						return native, err
					case "missing-timeout":
						for i, arg := range req.Args {
							req.Args[i] = strings.Replace(arg, "timeout --kill-after=1s", "crabbox_nonexistent_timeout --kill-after=1s", 1)
						}
					case "unsupported-timeout":
						dir := t.TempDir()
						if err := os.WriteFile(filepath.Join(dir, "timeout"), []byte("#!/bin/sh\nexit 125\n"), 0o700); err != nil {
							t.Fatal(err)
						}
						req.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
					}
					return runSyntheticBlacksmithCommand(t, runCtx, req)
				})
				backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
				begin := time.Now()
				runReq := core.RunRequest{Repo: core.Repo{Root: repo}, Command: []string{fmt.Sprintf("sleep %s; exit %d", workloadWait, code)}, ArtifactGlobs: []string{"report"}}
				if kind == "unsupported-timeout" {
					runReq.Command = []string{fmt.Sprintf("printf started > workload-started; exit %d", code)}
					runReq.ShellMode = true
				}
				prepareBlacksmithGuestKey(t, "tbx_budget")
				outcome, ended, artifacts, err := backend.runArtifactTestbox(t.Context(), runReq, "tbx_budget", nil, nil, nil, budget)
				got := outcome.code
				if kind == "unsupported-timeout" {
					if got != 7 || !ended.IsZero() {
						t.Errorf("unsupported timeout reached workload: code=%d ended=%v", got, ended)
					}
					if _, statErr := os.Stat(filepath.Join(repo, "workload-started")); !errors.Is(statErr, os.ErrNotExist) {
						t.Errorf("unsupported timeout allowed workload side effect: %v", statErr)
					}
				}
				if kind == "workload-outlives-budget" {
					if err != nil || got != code || len(artifacts) != 1 || ended.Sub(begin) < budget {
						t.Fatalf("workload was bounded: code=%d err=%v", got, err)
					}
				} else if kind == "remote-collection-timeout" {
					var ee core.ExitError
					if got != code || ended.IsZero() || !errors.As(err, &ee) || ee.Code != 7 || ee.Message != "collection exited 124" || len(artifacts) != 0 {
						t.Fatalf("remote collection timeout result: code=%d ended=%v artifacts=%+v err=%v", got, ended, artifacts, err)
					}
					assertNoBlacksmithArtifactPublication(t, repo, "tbx_budget")
				} else {
					var ee core.ExitError
					if !errors.As(err, &ee) || ee.Code != 7 || len(artifacts) != 0 {
						t.Fatalf("unconfirmed success code=%d err=%v", got, err)
					}
					want := 7
					observedExit := kind == "local-collection-stall"
					if ee.Message != "native run did not complete a clean artifact protocol; artifacts withheld" || got == 0 {
						t.Fatalf("unexpected protocol failure code=%d err=%v", got, err)
					}
					switch kind {
					case "local-collection-stall":
						want = 1 // The mock native runner returns 1 on cancellation.
					case "sync-stall":
						want = 124
					case "startup-failure":
						// Cancellation may kill the shell before its normal exit 0.
						if got == 1 {
							want = 1
						}
					}
					if observedExit && code != 0 {
						want = code
					}
					if got != want || ended.IsZero() == observedExit {
						t.Fatalf("code=%d want=%d observed exit=%t want=%t err=%v", got, want, !ended.IsZero(), observedExit, err)
					}
					if kind == "local-collection-stall" && code != 0 && got != code {
						t.Fatalf("lost workload exit %d: %d", code, got)
					}
					if kind == "sync-stall" && got != 124 {
						t.Fatalf("sync code=%d", got)
					}
				}
				if time.Since(begin) > budget+3*time.Second {
					t.Fatal("unbounded collection wait")
				}
			}
			t.Run(fmt.Sprintf("%s/%d", kind, code), func(t *testing.T) {
				if kind == "remote-collection-timeout" {
					// Buffered receipt replay must finish before the local timer,
					// independent of host scheduling and native launcher cleanup.
					// The subprocess still exercises the real remote timeout.
					synctest.Test(t, runTest)
					return
				}
				runTest(t)
			})
		}
	}
}

func TestBlacksmithArtifactCollectionTimeoutReceipt(t *testing.T) {
	for _, boundary := range []string{"helper", "public"} {
		for _, code := range []int{0, 1, 23} {
			t.Run(fmt.Sprintf("%s/%d", boundary, code), func(t *testing.T) {
				isolateArtifactOwnership(t)
				repo := t.TempDir()
				t.Chdir(repo)
				const id = "tbx_collecttimeout"
				prepareBlacksmithGuestKey(t, id)
				if boundary == "public" {
					testOwnedBlacksmithClaim(t, id, "jade-krill", repo)
				}
				archive := makeTarGz(t, map[string]string{"report": "synthetic"})
				// Deliver complete metadata before local timers can fire, even when
				// the failed collector finalized an otherwise valid archive.
				synctest.Test(t, func(t *testing.T) {
					runs := 0
					runner := &blacksmithFuncRunner{fn: func(req core.LocalCommandRequest) (core.LocalCommandResult, error) {
						runs++
						start, workloadExit, end := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, req), code)
						payload, _ := testBlacksmithArtifactMetadata(t, req, archive)
						fmt.Fprint(req.Stdout, start+workloadExit+payload+strings.Replace(end, "end:0", "end:124", 1))
						return core.LocalCommandResult{}, nil
					}}
					backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
					req := core.RunRequest{ID: id, Repo: core.Repo{Root: repo}, Command: []string{fmt.Sprintf("exit %d", code)}, ArtifactGlobs: []string{"report"}}
					var ee core.ExitError
					if boundary == "helper" {
						outcome, ended, collected, err := backend.runArtifactTestbox(t.Context(), req, id, nil, nil, nil, 100*time.Millisecond)
						got := outcome.code
						if got != code || ended.IsZero() || !errors.As(err, &ee) || ee.Code != 7 || ee.Message != "collection exited 124" || len(collected) != 0 {
							t.Fatalf("code=%d want=%d ended=%v collected=%+v err=%v", got, code, ended, collected, err)
						}
					} else {
						result, err := backend.Run(t.Context(), req)
						want := code
						if want == 0 {
							want = 7
						}
						if result.ExitCode != want || !errors.As(err, &ee) || ee.Code != want {
							t.Fatalf("code=%d want=%d err=%v", result.ExitCode, want, err)
						}
						for _, artifact := range result.Artifacts {
							if artifact.Kind == "artifact-glob" {
								t.Fatal("failed collector published an artifact")
							}
						}
					}
					if runs != 1 {
						t.Fatalf("native runs=%d want=1", runs)
					}
					assertArtifactTransferCalls(t, runner.calls, 0)
					assertNoBlacksmithArtifactPublication(t, repo, id)
				})
			})
		}
	}
}

func TestBlacksmithArtifactRunInitialSourceAndTiming(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	isolateArtifactOwnership(t)
	repo := t.TempDir()
	t.Chdir(repo)
	const id = "tbx_source"
	prepareBlacksmithGuestKey(t, id)
	testOwnedBlacksmithClaim(t, id, "jade-krill", repo)
	runs := 0
	runner := &blacksmithFuncRunner{fn: func(req core.LocalCommandRequest) (core.LocalCommandResult, error) {
		runs++
		// A second synthetic native sync would overwrite this workload file.
		testWriteBlacksmithFile(t, req.Dir, "report", "local-sync-bytes")
		for i, arg := range req.Args {
			if arg == syntheticBlacksmithCommand(t, req) {
				req.Args[i] = strings.Replace(arg, "set -euo pipefail", "sleep 0.2; set -euo pipefail", 1)
			}
		}
		return runSyntheticBlacksmithCommand(t, t.Context(), req)
	}}
	backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
	result, err := backend.Run(t.Context(), core.RunRequest{ID: id, Repo: core.Repo{Root: repo}, Command: []string{"printf workload-bytes > report"}, ArtifactGlobs: []string{"report"}})
	if err != nil || runs != 1 || len(result.Artifacts) != 1 {
		t.Fatalf("result=%+v runs=%d err=%v", result, runs, err)
	}
	assertArtifactTransferCalls(t, runner.calls, 1)
	if readBlacksmithArchive(t, result.Artifacts[0].Path)["report"] != "workload-bytes" {
		t.Fatal("native re-sync overwrote artifact")
	}
	if result.Total-result.Command < 200*time.Millisecond {
		t.Fatalf("collection included in command: command=%s total=%s", result.Command, result.Total)
	}
}

func TestBlacksmithArtifactRunProtectedAndRequiredPaths(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, required := range []string{"report", "dangling", "directory-link/file", ".git/private", ".crabbox/private"} {
		t.Run(required, func(t *testing.T) {
			isolateArtifactOwnership(t)
			repo := t.TempDir()
			t.Chdir(repo)
			root := testPreparedBlacksmithArtifactRoot(t, repo)
			for _, name := range []string{"report", "directory/file", ".git/private", ".crabbox/private"} {
				testWriteBlacksmithFile(t, root, name, "synthetic")
			}
			for name, target := range map[string]string{"dangling": "missing", "directory-link": "directory", "leaf-link": "report"} {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			runner := artifactTestRunner(t, func(ctx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
				return runSyntheticBlacksmithCommand(t, ctx, req)
			})
			backend := newTestBlacksmithBackend(core.BaseConfig(), runner)
			prepareBlacksmithGuestKey(t, "tbx_protected")
			_, _, result, err := backend.runArtifactTestbox(t.Context(), core.RunRequest{Repo: core.Repo{Root: repo}, Command: []string{"true"}, ArtifactGlobs: []string{"**"}, RequiredArtifactGlobs: []string{required}}, "tbx_protected", nil, nil, nil, time.Second)
			if required != "report" {
				if err == nil || len(result) != 0 {
					t.Fatal("required path bypassed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			files := readBlacksmithArchive(t, result[0].Path)
			for name := range files {
				if strings.Contains(name, ".git/") || strings.Contains(name, ".crabbox/") || strings.HasPrefix(name, "directory-link/") || name == "dangling" {
					t.Fatalf("unsafe archive member %s", name)
				}
			}
			if _, ok := files["leaf-link"]; !ok {
				t.Fatal("regular leaf symlink contract changed")
			}
		})
	}
}

func TestBlacksmithArtifactRunClaimFence(t *testing.T) {
	for _, mode := range []string{"writer", "stop", "replacement-before-run"} {
		t.Run(mode, func(t *testing.T) {
			isolateArtifactOwnership(t)
			repo := t.TempDir()
			t.Chdir(repo)
			const id = "tbx_artifactfence"
			prepareBlacksmithGuestKey(t, id)
			claim := testOwnedBlacksmithClaim(t, id, "jade-krill", repo)
			route, _, _ := blacksmithClaimBinding(claim)
			entered, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
			archive := makeTarGz(t, map[string]string{"report": "synthetic"})
			var publishedPath string
			cfg := core.BaseConfig()
			backend := newTestBlacksmithBackend(cfg, artifactTestRunner(t, func(ctx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
				switch req.Args[1] {
				case "status":
					state := "ready"
					select {
					case <-stopped:
						state = "completed"
					default:
					}
					return core.LocalCommandResult{Stdout: testBlacksmithStatus(id, state)}, nil
				case "stop":
					close(stopped)
					return core.LocalCommandResult{}, nil
				case "run":
					start, exit, end := testBlacksmithReceiptFrames(t, syntheticBlacksmithCommand(t, req), 23)
					metadata, archivePath := testBlacksmithArtifactMetadata(t, req, archive)
					nonce := strings.TrimPrefix(filepath.Base(filepath.Dir(archivePath)), "blacksmith-artifact-")
					publishedPath = core.LocalRunArtifactPath(repo, "", id, filepath.Join(nonce, "blacksmith-artifacts.tgz"))
					fmt.Fprint(req.Stdout, start+exit)
					close(entered)
					select {
					case <-release:
					case <-stopped:
						return core.LocalCommandResult{ExitCode: 1}, errors.New("stopped transport")
					case <-ctx.Done():
						return core.LocalCommandResult{ExitCode: 1}, ctx.Err()
					}
					fmt.Fprint(req.Stdout, metadata+end)
					return core.LocalCommandResult{}, nil
				}
				t.Errorf("unexpected native action %s", req.Args[1])
				return core.LocalCommandResult{}, errors.New("unexpected")
			}))
			backend.route, backend.claim = &route, &claim
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if mode == "replacement-before-run" {
				replacement := claim
				replacement.RepoRoot = "/different"
				if err := core.ReplaceLeaseClaimIfUnchanged(id, claim, replacement); err != nil {
					t.Fatal(err)
				}
				if err := backend.withOwnedTestbox(ctx, claim, func() error { t.Error("replaced claim reached workload"); return nil }); err == nil {
					t.Fatal("replacement accepted")
				}
				return
			}
			done := make(chan error, 1)
			go func() {
				done <- backend.withOwnedTestbox(ctx, claim, func() error {
					outcome, _, result, err := backend.runArtifactTestbox(ctx, core.RunRequest{Repo: core.Repo{Root: repo}, Command: []string{"exit 23"}, ArtifactGlobs: []string{"report"}}, id, nil, nil, nil, time.Second)
					code := outcome.code
					if code != 23 || (mode == "writer" && (err != nil || len(result) != 1)) || (mode == "stop" && (err == nil || len(result) != 0)) {
						return fmt.Errorf("code=%d artifact count=%d err=%v", code, len(result), err)
					}
					return nil
				})
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("run never entered")
			}
			other := make(chan error, 1)
			if mode == "writer" {
				go func() {
					other <- core.WithDurableLeaseClaimLockContext(ctx, id, func(current *core.LeaseClaim, exists bool, save func() error) error {
						if _, err := os.Stat(publishedPath); err != nil {
							return fmt.Errorf("writer crossed publication fence: %w", err)
						}
						current.RepoRoot = "/replacement"
						return save()
					})
				}()
				select {
				case err := <-other:
					t.Fatalf("writer entered before publication: %v", err)
				case <-time.After(30 * time.Millisecond):
				}
				close(release)
			} else {
				go func() { other <- backend.stopClaimedTestbox(ctx, id, claim) }()
				select {
				case <-stopped:
				case <-ctx.Done():
					t.Fatal("shared fence blocked stop")
				}
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := <-other; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBlacksmithArtifactFailureCleanupAndClassification(t *testing.T) {
	requireBlacksmithArtifactShell(t)
	for _, mode := range []string{"collector-cleanup", "collector-diagnostic", "lease-cleanup"} {
		for _, code := range []int{0, 1, 23} {
			t.Run(fmt.Sprintf("%s/%d", mode, code), func(t *testing.T) {
				isolateArtifactOwnership(t)
				repo := t.TempDir()
				t.Chdir(repo)
				testWriteBlacksmithFile(t, repo, "report", "synthetic")
				const id = "tbx_failureprecedence"
				runner := &blacksmithFuncRunner{fn: func(req core.LocalCommandRequest) (core.LocalCommandResult, error) {
					switch req.Args[1] {
					case "warmup":
						return core.LocalCommandResult{Stdout: id + "\n"}, nil
					case "stop":
						if mode == "lease-cleanup" {
							return core.LocalCommandResult{ExitCode: 49}, errors.New("synthetic cleanup failure")
						}
						return core.LocalCommandResult{}, nil
					case "run":
						for i, arg := range req.Args {
							if arg == syntheticBlacksmithCommand(t, req) {
								switch mode {
								case "collector-cleanup":
									// Run the original EXIT cleanup before reporting failure,
									// including when finalization already moved the temporary file.
									req.Args[i] = strings.Replace(arg, "set -euo pipefail", "set -euo pipefail\ntrap() { builtin trap \"$1; exit 9\" \"$2\"; }", 1)
								case "collector-diagnostic":
									req.Args[i] = strings.Replace(arg, "set -euo pipefail", "echo out of memory CRABBOX_PHASE:install; exit 9\nset -euo pipefail", 1)
								}
							}
						}
						return runSyntheticBlacksmithCommand(t, t.Context(), req)
					}
					return core.LocalCommandResult{}, nil
				}}
				cfg := core.BaseConfig()
				cfg.Blacksmith.Workflow = ".github/workflows/testbox.yml"
				backend := newTestBlacksmithBackend(cfg, runner)
				var stderr bytes.Buffer
				backend.rt.Stderr = &stderr
				result, err := backend.Run(t.Context(), core.RunRequest{Repo: core.Repo{Root: repo}, Command: []string{fmt.Sprintf("printf 'CRABBOX_PHASE:test\\n'; exit %d", code)}, ArtifactGlobs: []string{"report"}, TimingJSON: true})
				want := code
				if code == 0 {
					want = 7
					if mode == "lease-cleanup" {
						want = 1
					}
				}
				var ee core.ExitError
				if !errors.As(err, &ee) || ee.Code != want || result.ExitCode != want {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				wantKind := core.RunErrorCommandExit
				if code == 0 {
					wantKind = core.RunErrorProvider
				}
				if result.Status != core.RunStatusFailed || result.ErrorKind != wantKind {
					t.Errorf("collection/cleanup replaced observed workload outcome: %+v", result)
				}
				if mode == "lease-cleanup" {
					assertArtifactTransferCalls(t, runner.calls, 1)
					if len(result.Artifacts) != 1 || !result.Session.Kept {
						t.Fatal("cleanup changed evidence or retention")
					}
				} else {
					assertArtifactTransferCalls(t, runner.calls, 0)
					if len(result.Artifacts) != 0 {
						t.Fatal("failed collector published")
					}
				}
				for _, line := range strings.Split(stderr.String(), "\n") {
					if !strings.HasPrefix(line, "{") {
						continue
					}
					var report core.TimingReport
					if err := json.Unmarshal([]byte(line), &report); err != nil {
						t.Fatal(err)
					}
					if report.ExitCode != want || report.CommandMs != result.Command.Milliseconds() || report.TotalMs != result.Total.Milliseconds() {
						t.Fatalf("timing changed: %+v", report)
					}
					stage, retry := "test", "unknown"
					if code == 0 {
						stage = "unknown"
						if mode == "lease-cleanup" {
							stage, retry = "cleanup", "true"
						}
					}
					if report.BlockedStage != stage || report.ResourceExhaustion != "" || report.RetryLikely != retry {
						t.Fatalf("collector changed failure attribution: %+v, want stage=%s retry=%s", report, stage, retry)
					}
				}
				if strings.Contains(stderr.String(), "out of memory") || strings.Contains(stderr.String(), "H4sI") {
					t.Fatal("collector leaked to diagnostics")
				}
			})
		}
	}
}

func TestBlacksmithArtifactReceiptEverySplit(t *testing.T) {
	r, err := newBlacksmithArtifactReceipt(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	start, exit, end := testBlacksmithReceiptFrames(t, r.command(core.RunRequest{Command: []string{"true"}}, time.Second), 23)
	prefix := strings.TrimSuffix(start, "start\x1f")
	metadata := prefix + "bytes:1\x1f" + prefix + "digest0:" + strings.Repeat("a", 32) + "\x1f" + prefix + "digest1:" + strings.Repeat("b", 32) + "\x1f"
	wire := "before" + start + "during" + exit + "private" + metadata + end
	for split := 0; split <= len(wire); split++ {
		var visible bytes.Buffer
		receipt := &blacksmithArtifactReceipt{nonce: r.nonce, now: time.Now, output: &visible}
		ctx, cancel := context.WithCancelCause(t.Context())
		demux := blacksmithControlDemux{data: receipt.data, record: receipt.record, cancel: cancel}
		_, _ = demux.Write([]byte(wire[:split]))
		_, _ = demux.Write([]byte(wire[split:]))
		demux.finish()
		if demux.err != nil || ctx.Err() != nil || receipt.stage != 3 || receipt.validateArchiveReceipt() != nil || receipt.code != 23 || receipt.payload.String() != "private" || visible.String() != "beforeduring" {
			t.Fatalf("split %d failed", split)
		}
		cancel(nil)
	}
}

func TestBlacksmithArtifactLiteralControlBytes(t *testing.T) {
	for _, tt := range []struct{ name, output string }{
		{"record-separator", "\x1e"},
		{"unit-separator", "\x1f"},
		{"binary", "\x00A\x1eB\x1f\xffC"},
		{"repeated-separators", "\x1e\x1e\x1f"},
		{"partial-prefix", "\x1eCRABBOX_BS"},
		{"prefix-mismatch", "\x1eCRABBOX_BX_body\x1f"},
		{"nested-prefix", "\x1eC\x1eCRABBOX_OLD_body\x1f"},
		{"long-literal", "\x1e" + strings.Repeat("x", 1024) + "\x1f"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for chunk := 1; chunk <= len(tt.output); chunk++ {
				var visible bytes.Buffer
				receipt := &blacksmithArtifactReceipt{nonce: strings.Repeat("a", 64), stage: 1, output: &visible}
				ctx, cancel := context.WithCancelCause(t.Context())
				demux := blacksmithControlDemux{data: receipt.data, record: receipt.record, cancel: cancel}
				for remaining := tt.output; len(remaining) > 0; {
					n := min(chunk, len(remaining))
					_, _ = demux.Write([]byte(remaining[:n]))
					remaining = remaining[n:]
				}
				demux.finish()
				canceled := ctx.Err()
				cancel(nil)
				if demux.err != nil || canceled != nil || visible.String() != tt.output {
					t.Fatalf("chunk=%d err=%v canceled=%v output=%q want=%q", chunk, demux.err, canceled, visible.String(), tt.output)
				}
			}
		})
	}
}

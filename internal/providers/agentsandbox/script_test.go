package agentsandbox

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestFixedLeaseScriptStdin(t *testing.T) {
	b, fake, claim := fixedRegressionFixture(t)
	req := core.RunRequest{
		ID: claim.LeaseID, Repo: core.Repo{Root: claim.RepoRoot}, NoSync: true, Keep: true,
		ScriptRequested: true, Script: &core.RunScriptSpec{Source: "stdin", Data: []byte("echo setup")},
	}
	if err := core.RejectDelegatedSyncOptionsForSpec(b.Spec(), req); err != nil {
		t.Fatal(err)
	}
	fake.execErrs = []error{nil, testExitError{code: 37}}
	result, err := b.Run(t.Context(), req)
	if err == nil || result.ExitCode != 37 || result.Session == nil || !result.Session.Reused || !result.Session.Kept {
		t.Fatalf("fixed script result=%+v err=%v", result, err)
	}
	if len(fake.execInput) != 1 || !bytes.Contains(fake.execInput[0], req.Script.Data) || fake.creates != 1 || fake.deletes != 0 {
		t.Fatal("expected one script execution on the original claim")
	}
	if err := b.StopFixed(t.Context(), core.FixedStopRequest{
		StopRequest: core.StopRequest{ID: claim.LeaseID},
		ExpectedProviderIdentity: core.ProviderIdentityExpectation{
			LeaseID: claim.LeaseID, AttemptLeaseID: claim.LeaseID, Slug: claim.Slug, ResourceID: claim.CloudImmutableID,
		},
	}); err != nil || fake.foreground != 1 {
		t.Fatalf("foreground deletes=%d err=%v", fake.foreground, err)
	}
}

func TestScriptRejectsNULBeforeAcquisition(t *testing.T) {
	cfg := testAgentSandboxConfig(t)
	fake := readyFakeClient(cfg)
	b := testBackend(cfg, fake, nil, nil)
	_, err := b.Run(t.Context(), core.RunRequest{Script: &core.RunScriptSpec{Data: []byte("exit 0\x00exit 1")}})
	if err == nil || !strings.Contains(err.Error(), "NUL") || fake.creates != 0 || len(fake.execs) != 0 {
		t.Fatalf("malformed script: err=%v creates=%d execs=%d", err, fake.creates, len(fake.execs))
	}
}

func TestScriptPodExec(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("POSIX pod shell")
	}
	for _, tc := range []struct {
		source, prefix string
		code           int
	}{
		{"stdin", "[[ -n $BASH_VERSION ]] || exit 1\n#" + strings.Repeat("x", 150000) + "\n", 0},
		{"check.sh", "#!/bin/sh -e\n", 23},
	} {
		t.Run(tc.source, func(t *testing.T) {
			cfg := testAgentSandboxConfig(t)
			fake := readyFakeClient(cfg)
			b := testBackend(cfg, fake, nil, nil)
			ready, err := sandboxReadinessOnce(t.Context(), fake, cfg.AgentSandbox.Namespace, "claim-a", fakeClaimIdentity(cfg))
			if err != nil {
				t.Fatal(err)
			}
			workdir := filepath.Join(t.TempDir(), "worker's dir")
			if err := os.Mkdir(workdir, 0o700); err != nil {
				t.Fatal(err)
			}
			const value = "example-secret ' $HOME\nsecond line"
			const arg = "a'b $(echo expanded)"
			script := tc.prefix + `printf '%s\n' "$PWD" "$TOKEN" "$#" "$1" "$2" "$3"
printf 'script marker' >&2`
			if tc.code != 0 {
				script += "\n(exit 23)\nexit 0"
			}
			req := core.RunRequest{
				Script:  &core.RunScriptSpec{Source: tc.source, Data: []byte(script), Shebang: strings.HasPrefix(script, "#!")},
				Command: []string{arg, ";", ""}, Env: map[string]string{"TOKEN": value, "file": "not-the-script"},
			}
			if _, err := b.runCommand(t.Context(), fake, ready, req, workdir); err != nil {
				t.Fatal(err)
			}
			if len(fake.execs) != 1 || len(fake.execInput) != 1 {
				t.Fatal("expected a single pod exec with stdin")
			}
			argv := fake.execs[0].Command
			if strings.Contains(strings.Join(argv, " "), "example-secret") || strings.Contains(strings.Join(argv, " "), "script marker") {
				t.Fatal("script or environment leaked into pod exec argv")
			}
			truncated := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
			truncated.Stdin = bytes.NewReader(bytes.TrimSuffix(fake.execInput[0], []byte("}\n")))
			if out, err := truncated.Output(); err == nil || len(out) != 0 {
				t.Fatal("incomplete input ran the script")
			}
			cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + workdir}
			cmd.Stdin = bytes.NewReader(fake.execInput[0])
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || stdout.String() != workdir+"\n"+value+"\n3\n"+arg+"\n;\n\n" || stderr.String() != "script marker" {
				t.Fatalf("run=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			if entries, err := os.ReadDir(workdir); err != nil || len(entries) != 0 {
				t.Fatalf("workspace after script: %v err=%v", entries, err)
			}
		})
	}
}

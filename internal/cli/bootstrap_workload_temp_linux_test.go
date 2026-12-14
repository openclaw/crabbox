package cli

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestAWSLinuxWorkloadTemp(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig()
	cfg.SSHUser = current.Username
	cfg.WorkRoot = filepath.Join(t.TempDir(), "lease's disk")
	if err := os.Mkdir(cfg.WorkRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		WriteFiles []struct{ Path, Content string } `yaml:"write_files"`
	}
	if err := yaml.Unmarshal([]byte(awsUserData(cfg, "ssh-ed25519 fixture")), &doc); err != nil {
		t.Fatal(err)
	}
	var profile string
	for _, file := range doc.WriteFiles {
		if file.Path == "/etc/profile.d/crabbox-workload-tmp.sh" {
			profile = file.Content
		}
	}
	if profile == "" {
		t.Fatal("AWS user data does not install the workload profile")
	}
	startup := filepath.Join(t.TempDir(), "profile.sh")
	if err := os.WriteFile(startup, []byte("umask 0002\n"+profile), 0o600); err != nil {
		t.Fatal(err)
	}
	script := &RunScriptSpec{RemotePath: "probe.sh", Shebang: true}
	if err := os.WriteFile(filepath.Join(cfg.WorkRoot, script.RemotePath), []byte("#!/bin/sh\ntest \"$(umask)\" = 0002 || exit 1\nexec mktemp -d\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, filepath.Join(cfg.WorkRoot, ".crabbox/runs/tmp")},
		{"explicit override", map[string]string{"TMPDIR": filepath.Dir(startup)}, filepath.Dir(startup)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := remoteRunScriptCommandWithEnvFiles(cfg.WorkRoot, tc.env, nil, script, nil)
			cmd := exec.Command("/bin/sh", "-c", command)
			// Load the emitted profile during shell startup without touching the host's /etc.
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + cfg.WorkRoot, "BASH_ENV=" + startup}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run uploaded script: %v: %s", err, out)
			}
			if got := filepath.Dir(strings.TrimSpace(string(out))); got != tc.want {
				t.Fatalf("mktemp used %q, want %q", got, tc.want)
			}
		})
	}
	for _, path := range []string{".crabbox", ".crabbox/runs", ".crabbox/runs/tmp"} {
		if dir, err := os.Stat(filepath.Join(cfg.WorkRoot, path)); err != nil || dir.Mode().Perm() != 0o700 {
			t.Errorf("%s is not private: %v, %v", path, dir, err)
		}
	}
}

func TestAWSLinuxWorkloadTempPreservesColdGitSeed(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	f := newGitCoherenceFixture(t)
	target := actionsWorkspaceTestSSH(t, `exec /bin/sh -c "$remote"`)
	for _, tc := range []struct {
		name     string
		retained bool
		symlink  string
	}{
		{name: "fresh"},
		{name: "after-resource-probe"},
		{name: "retained-scratch-file", retained: true},
		{name: "symlinked-crabbox", symlink: ".crabbox"},
		{name: "symlinked-runs", symlink: ".crabbox/runs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.SSHUser = current.Username
			cfg.WorkRoot = filepath.Join(t.TempDir(), "lease root")
			workdir := filepath.Join(cfg.WorkRoot, "workspace")
			if err := os.MkdirAll(workdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.name != "fresh" {
				var doc struct {
					WriteFiles []struct{ Path, Content string } `yaml:"write_files"`
				}
				if err := yaml.Unmarshal([]byte(awsUserData(cfg, "ssh-ed25519 fixture")), &doc); err != nil {
					t.Fatal(err)
				}
				var profile string
				for _, file := range doc.WriteFiles {
					if file.Path == "/etc/profile.d/crabbox-workload-tmp.sh" {
						profile = file.Content
					}
				}
				if profile == "" {
					t.Fatal("AWS user data does not install the workload profile")
				}
				cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", profile+"\nnproc; free -m\n")
				cmd.Dir = workdir
				cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + cfg.WorkRoot}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("resource probe: %v: %s", err, out)
				}
			}
			preservedFile := filepath.Join(workdir, ".crabbox/runs/tmp/preserve.txt")
			if tc.retained {
				mustWriteTestFile(t, preservedFile, "scratch\x00bytes\n")
			}
			var outside, outsideTmp string
			if tc.symlink != "" {
				outside = filepath.Join(t.TempDir(), "scaffold")
				link := filepath.Join(workdir, tc.symlink)
				if err := os.Rename(link, outside); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, link); err != nil {
					t.Fatal(err)
				}
				outsideTmp = filepath.Join(outside, "tmp")
				if tc.symlink == ".crabbox" {
					outsideTmp = filepath.Join(outside, "runs/tmp")
				}
			}
			plan := f.plan(t, f.b)
			cmd := exec.Command("/bin/sh", "-c", remoteGitSeed(workdir, plan))
			out, err := cmd.CombinedOutput()
			if tc.retained || tc.symlink != "" {
				if reason, fallback := gitSeedRuntimeFallbackResult(plan, string(out), err); !fallback || reason != "raw_workspace" {
					t.Errorf("seed did not preserve raw workspace: err=%v output=%s reason=%q", err, out, reason)
				}
				if tc.retained {
					if got, err := os.ReadFile(preservedFile); err != nil || string(got) != "scratch\x00bytes\n" {
						t.Errorf("seed changed scratch file: data=%q err=%v", got, err)
					}
				}
				if tc.symlink != "" {
					if got, err := os.Readlink(filepath.Join(workdir, tc.symlink)); err != nil || got != outside {
						t.Errorf("seed changed scaffold symlink: target=%q err=%v", got, err)
					}
					if info, err := os.Stat(outsideTmp); err != nil || !info.IsDir() {
						t.Errorf("seed removed external empty scratch directory: %v", err)
					}
				}
				if _, err := os.Lstat(filepath.Join(workdir, ".git")); !os.IsNotExist(err) {
					t.Errorf("raw workspace gained Git metadata: %v", err)
				}
				return
			}
			if err != nil {
				reason, _ := gitSeedRuntimeFallbackResult(plan, string(out), err)
				t.Fatalf("published checkout could not be seeded: %v, reason=%s: %s", err, reason, out)
			}
			requireGitOutput(t, workdir, f.b, "rev-parse", "HEAD")
			if err := verifyActionsWorkspace(t.Context(), target, Repo{RemoteURL: f.origin}, actionsHydrationState{Workspace: workdir}); err != nil {
				t.Fatalf("seeded workspace cannot be adopted for Actions: %v", err)
			}
		})
	}
}

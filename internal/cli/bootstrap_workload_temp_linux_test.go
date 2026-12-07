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

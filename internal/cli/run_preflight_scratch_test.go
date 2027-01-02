package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPOSIXPreflightEndpointScratch(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native macOS supervisor")
	}
	root := t.TempDir()
	endpoint := filepath.Join(root, "endpoint scratch ' $literal")
	if err := os.Mkdir(endpoint, 0700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	installPOSIXRunSSH(t, bin, ssh, root)
	tools := t.TempDir()
	for _, name := range []string{"ps", "head", "wc", "cat", "mkfifo", "mv", "rm", "sleep"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(tools, name)); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable(t, filepath.Join(tools, "mkdir"), "#!/bin/sh\nfor arg do case \"$arg\" in /*) case \"$arg\" in "+shellQuote(endpoint)+"/*) ;; *) exit 74;; esac;; esac; done\nexec /bin/mkdir \"$@\"\n")
	log := filepath.Join(root, "python-scratch")
	writeExecutable(t, filepath.Join(tools, "python3"), "#!/bin/sh\n[ \"$4\" != pass ] || exit 0\n[ \"$TMPDIR\" = \"$5\" ] && [ -d \"$5\" ] || exit 75\ncase \"$5\" in "+shellQuote(endpoint)+"/*/scratch) printf '%s' \"$5\" >"+shellQuote(log)+"; exit 20;; *) exit 75;; esac\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", endpoint+"/")
	t.Setenv("CRABBOX_POSIX_REMOTE_PATH", tools)
	target := SSHTarget{Host: "127.0.0.1", Port: startTCPReadinessFixture(t), User: "fixture", TargetOS: targetMacOS, NoControlMaster: true}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	probe, err := runMacOSPreflightProbe(ctx, target, root, map[string]string{"TMPDIR": "/not-endpoint"}, nil, "printf scratch-ok", 5*time.Second)
	if err != nil || !probe.ready || probe.output != "scratch-ok" {
		t.Fatalf("probe=%+v error=%v", probe, err)
	}
	probe, err = runMacOSPreflightProbe(ctx, target, root, nil, nil, "/bin/sleep 2", 125*time.Millisecond)
	if err != nil || probe.ready || probe.completed || probe.elapsed != 125*time.Millisecond {
		t.Fatalf("timed-out probe=%+v error=%v", probe, err)
	}
	completion, err := runPOSIXFunctionalPreflight(ctx, target, root, map[string]string{"TMPDIR": "/not-endpoint"}, nil)
	if err != nil || completion.State != "missing-python3" || !completion.StageRetired {
		t.Fatalf("completion=%+v error=%v", completion, err)
	}
	path, err := os.ReadFile(log)
	if err != nil || !strings.HasPrefix(string(path), endpoint+"/") {
		t.Fatalf("scratch=%q error=%v", path, err)
	}
	entries, err := os.ReadDir(endpoint)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unretired endpoint scratch: %v %v", entries, err)
	}
}

func TestPOSIXPreflightScratchResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell")
	}
	nonce := strings.Repeat("a", 32)
	for _, tc := range []struct {
		name, tmp string
		unset     bool
	}{
		{name: "unset", unset: true}, {name: "empty"}, {name: "endpoint", tmp: "/private/home/tmp ' $literal/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program, err := posixPreflightControlCommand(nonce, "observe")
			if err != nil {
				t.Fatal(err)
			}
			prefix, _, ok := strings.Cut(program, `[ -d "$directory" ]`)
			if !ok {
				t.Fatal("missing stage validation")
			}
			cmd := exec.Command("/bin/sh", "-c", prefix+`printf '%s' "$directory"`)
			cmd.Env = []string{"PATH=/usr/bin:/bin"}
			if !tc.unset {
				cmd.Env = append(cmd.Env, "TMPDIR="+tc.tmp)
			}
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			base := tc.tmp
			if base == "" {
				base = "/tmp"
			}
			if string(out) != base+"/crabbox-command-"+nonce {
				t.Fatalf("directory=%q", out)
			}
		})
	}
	program, err := functionalPreflightControlCommand(nonce, "observe")
	if err != nil || strings.Contains(program, "TMPDIR") {
		t.Fatalf("fixed-path WSL control changed: %v", err)
	}
}

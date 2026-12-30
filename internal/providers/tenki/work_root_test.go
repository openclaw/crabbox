package tenki

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

// Tests in this package have no guest to connect to.
func init() {
	runTenkiSSHFunc = func(context.Context, core.SSHTarget, string) error { return nil }
}

func recordTenkiSSH(t *testing.T) *[]string {
	t.Helper()
	commands := &[]string{}
	old := runTenkiSSHFunc
	runTenkiSSHFunc = func(_ context.Context, _ core.SSHTarget, command string) error {
		*commands = append(*commands, command)
		return nil
	}
	t.Cleanup(func() { runTenkiSSHFunc = old })
	return commands
}

func TestTenkiConnectCreatesOnlyTheDefaultWorkRoot(t *testing.T) {
	for name, tc := range map[string]struct {
		workRoot string
		want     int
	}{
		"unset":    {"", 1},
		"default":  {core.TenkiConfigDefaultWorkRoot, 1},
		"explicit": {"/home/sandbox/crabbox", 0},
	} {
		for _, fixed := range []bool{false, true} {
			kind := "ordinary"
			if fixed {
				kind = "fixed"
			}
			t.Run(name+"/"+kind, func(t *testing.T) {
				b, _, req := newFixedTenkiTest(t)
				b.cfg.Tenki.WorkRoot = tc.workRoot
				if !fixed {
					req.RequestedLeaseID = ""
				}
				commands := recordTenkiSSH(t)
				lease, err := b.Acquire(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				if len(*commands) != tc.want {
					t.Fatalf("acquire sent %q, want %d commands", *commands, tc.want)
				}
				*commands = nil
				for _, readOnly := range []core.ResolveRequest{
					{ID: lease.LeaseID, StatusOnly: true, ReadyProbe: true},
					{ID: lease.LeaseID}, // doctor
					{ID: lease.LeaseID, Prepare: true},
					{ID: lease.LeaseID, Repo: req.Repo}, // ssh
				} {
					if _, err := b.Resolve(context.Background(), readOnly); err != nil {
						t.Fatal(err)
					}
				}
				if len(*commands) != 0 {
					t.Fatalf("requests that need no workspace sent %q", *commands)
				}
				if _, err := b.Resolve(context.Background(), core.ResolveRequest{ID: lease.LeaseID, Repo: req.Repo, Prepare: true}); err != nil {
					t.Fatal(err)
				}
				if len(*commands) != tc.want {
					t.Fatalf("reconnect sent %q, want %d commands", *commands, tc.want)
				}
			})
		}
	}
}

func TestTenkiRejectedReuseDoesNotChangeTheGuest(t *testing.T) {
	for name, breakLease := range map[string]func(*fixedTenkiRunner, *core.ResolveRequest){
		"unowned session": func(f *fixedTenkiRunner, _ *core.ResolveRequest) {
			for id, session := range f.sessions {
				session.Metadata = nil
				session.Tags = nil
				f.sessions[id] = session
			}
		},
		"lease of another repository": func(_ *fixedTenkiRunner, req *core.ResolveRequest) {
			req.Repo.Root = filepath.Join(filepath.Dir(req.Repo.Root), "other")
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, f, req := newFixedTenkiTest(t)
			req.RequestedLeaseID = ""
			lease, err := b.Acquire(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			resolve := core.ResolveRequest{ID: lease.LeaseID, Repo: req.Repo, Prepare: true}
			breakLease(f, &resolve)
			commands := recordTenkiSSH(t)
			if _, err := b.Resolve(context.Background(), resolve); err == nil {
				t.Fatal("reuse was accepted")
			}
			if len(*commands) != 0 {
				t.Fatalf("rejected reuse sent %q", *commands)
			}
		})
	}
}

func TestTenkiCreateWorkRootCommand(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("needs an account that directory permissions stop")
	}
	for name, tc := range map[string]struct {
		home       os.FileMode
		sudo       bool
		exists     bool
		wantExists bool
		wantErr    bool
	}{
		"creates it through sudo":                        {home: 0o555, sudo: true, wantExists: true},
		"leaves an existing directory alone":             {home: 0o555, exists: true, wantExists: true},
		"leaves an unreachable existing directory alone": {home: 0o000, sudo: true, exists: true, wantExists: true, wantErr: true},
		"fails without sudo":                             {home: 0o555, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			root := filepath.Join(home, "tenki", "crab box")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.exists {
				if err := os.MkdirAll(root, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(root, 0o710); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(home, tc.home); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
			bin := t.TempDir()
			script := "#!/bin/sh\nexit 1\n"
			if tc.sudo {
				script = "#!/bin/sh\n[ \"$1\" = -n ] && shift\nchmod 755 " + core.ShellQuote(home) + "\numask 077\nPATH=" + core.ShellQuote(bin) + ":$PATH exec \"$@\"\n"
			}
			chown := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + core.ShellQuote(filepath.Join(bin, "owner")) + "\n"
			if err := os.WriteFile(filepath.Join(bin, "chown"), []byte(chown), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", tenkiCreateWorkRootCommand(root))
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); (err != nil) != tc.wantErr || len(out) != 0 {
				t.Fatalf("err=%v output=%q, want error: %v and no output", err, out, tc.wantErr)
			}
			if err := os.Chmod(home, 0o755); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(root)
			if (err == nil) != tc.wantExists {
				t.Fatalf("stat: %v, want the directory: %v", err, tc.wantExists)
			}
			if tc.exists && info.Mode().Perm() != 0o710 {
				t.Fatalf("mode changed to %v", info.Mode().Perm())
			}
			owner, err := os.ReadFile(filepath.Join(bin, "owner"))
			if created := tc.sudo && !tc.exists; !created {
				if err == nil {
					t.Fatalf("changed the owner: %q", owner)
				}
				return
			}
			if want := fmt.Sprintf("%d:%d\n%s\n", os.Getuid(), os.Getgid(), root); string(owner) != want {
				t.Fatalf("chown got %q, want %q", owner, want)
			}
			for _, dir := range []string{filepath.Dir(root), root} {
				if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
					t.Fatalf("%s: %v, %v", dir, info, err)
				}
			}
		})
	}
}

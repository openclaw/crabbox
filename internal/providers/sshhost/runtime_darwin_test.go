//go:build darwin

package sshhost

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestMacAccountRootRestrictiveUmask(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root in disposable guest")
	}
	if os.Getenv("CRABBOX_TEST_MAC_ROOT_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMacAccountRootRestrictiveUmask$")
		cmd.Env = append(os.Environ(), "CRABBOX_TEST_MAC_ROOT_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restricted umask: %v\n%s", err, out)
		}
		return
	}
	old := syscall.Umask(0077)
	defer syscall.Umask(old)
	base := filepath.Join(t.TempDir(), "accounts")
	for i := 0; i < 2; i++ {
		if err := prepareMacAccountRoot(base); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(base)
		if err != nil || info.Mode().Perm() != 0711 {
			t.Fatalf("account root inaccessible: %v %v", info, err)
		}
	}
	unsafe := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(base, unsafe); err != nil {
		t.Fatal(err)
	}
	if err := prepareMacAccountRoot(unsafe); err == nil {
		t.Fatal("accepted symlink root")
	}
}

func TestMacRuntimeToolsRestrictiveUmask(t *testing.T) {
	if os.Getenv("CRABBOX_TEST_MAC_TOOLS_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMacRuntimeToolsRestrictiveUmask$")
		cmd.Env = append(os.Environ(), "CRABBOX_TEST_MAC_TOOLS_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restricted umask: %v\n%s", err, out)
		}
		return
	}
	old := syscall.Umask(0077)
	defer syscall.Umask(old)
	tools, err := prepareMacRuntimeTools(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{tools, filepath.Join(tools, "ps")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0755 || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			t.Fatalf("unsafe/inaccessible mode for %s: %v", path, info.Mode())
		}
	}
}
func TestMacRuntimeToolDropsPrivilegeBits(t *testing.T) {
	dir := t.TempDir()
	source, dest := filepath.Join(dir, "source"), filepath.Join(dir, "copy")
	if err := os.WriteFile(source, []byte("tool"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0755|os.ModeSetuid|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if err := copyMacRuntimeTool(source, dest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || info.Mode().Perm() != 0755 {
		t.Fatalf("unsafe copied mode: %v", info.Mode())
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != "tool" {
		t.Fatalf("copy = %q, %v", data, err)
	}
	if err := copyMacRuntimeTool(source, dest); err == nil {
		t.Fatal("overwrote an existing runtime tool")
	}
}
func TestMacGuestGuard(t *testing.T) {
	for _, tc := range []struct {
		value string
		err   error
		want  bool
	}{
		{"1\n", nil, true}, {"0\n", nil, false}, {"", errors.New("missing sysctl"), false}, {"true", nil, false},
	} {
		if got := validateMacGuest([]byte(tc.value), tc.err) == nil; got != tc.want {
			t.Fatalf("value=%q accepted=%v", tc.value, got)
		}
	}
}
func TestMacGroupMembers(t *testing.T) {
	for _, tc := range []struct {
		record  string
		members bool
	}{
		{"RealName: marker\nPrimaryGroupID: 20000\n", false},
		{"GroupMembership: someone\n", true},
		{"GroupMembers:\n ABCDEF\n", true},
		{"GroupMembership:\nRealName: marker\n", false},
	} {
		if got := macGroupHasMembers([]byte(tc.record)); got != tc.members {
			t.Fatalf("record=%q members=%v", tc.record, got)
		}
	}
}
func TestMacAccountOwnership(t *testing.T) {
	r := &runtimeState{User: "cbh000000000001", Marker: "generation-marker", Home: "/private/home", UID: "20000", GID: "20000"}
	for _, bad := range []string{"", "UniqueID", "PrimaryGroupID", "RealName", "NFSHomeDirectory", "UserShell", "directory-failure"} {
		t.Run(bad, func(t *testing.T) {
			old := macCommand
			defer func() { macCommand = old }()
			macCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				if bad == "directory-failure" {
					return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 1")
				}
				value := r.User + "\n"
				if args[1] == "-read" {
					attr := args[3]
					values := map[string]string{"UniqueID": r.UID, "PrimaryGroupID": r.GID, "RealName": r.Marker, "NFSHomeDirectory": r.Home, "UserShell": "/bin/sh"}
					value = values[attr]
					if attr == bad {
						value = "foreign"
					}
					value = attr + ": " + value
				}
				return exec.CommandContext(ctx, "/usr/bin/printf", "%s", value)
			}
			_, err := account(t.Context(), r)
			if (err != nil) != (bad != "") {
				t.Fatalf("field=%s err=%v", bad, err)
			}
		})
	}
}

func TestMacSandboxRestrictsWritesAndDelegation(t *testing.T) {
	p, err := macSandboxProfile("/Library/crabbox-host-accounts/cbh123/home")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"(deny default)", "(subpath \"/Library/crabbox-host-accounts/cbh123/home\")", "(allow process-exec process-fork)", `(literal "/dev/ptmx")`, `(regex #"^/dev/ttys[0-9]+$")`, "(allow file-ioctl"} {
		if !strings.Contains(p, required) {
			t.Fatalf("missing %s", required)
		}
	}
	if strings.Contains(p, "allow mach-lookup") || strings.Contains(p, "subpath \"/tmp\"") {
		t.Fatal("sandbox permits global writes or delegation")
	}
	if _, err := macSandboxProfile("/bad\"profile"); err == nil {
		t.Fatal("accepted profile injection")
	}
}

func TestMacStopChecksRealAndEffectiveUID(t *testing.T) {
	old := macCommand
	defer func() { macCommand = old }()
	var calls []string
	realChecks := 0
	macCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, name+" "+strings.Join(args, " "))
		code := "0"
		if strings.HasSuffix(name, "pgrep") {
			code = "1"
			if args[0] == "-U" {
				realChecks++
				if realChecks == 1 {
					code = "0"
				}
			}
		}
		return exec.CommandContext(ctx, "/bin/sh", "-c", "exit "+code)
	}
	if err := stopMacProcesses(t.Context(), "20000"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(calls, "\n")
	for _, required := range []string{"pkill -KILL -u 20000", "pkill -KILL -U 20000", "pgrep -u 20000", "pgrep -U 20000"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("missing %s in %s", required, joined)
		}
	}
	if realChecks < 2 {
		t.Fatal("acknowledged cleanup while a real-UID process remained")
	}
}

func TestMacAccountCleanupPreservesBindingAcrossInterruption(t *testing.T) {
	for _, failure := range []string{"home", "account", "foreign", "changed", ""} {
		t.Run(failure, func(t *testing.T) {
			r := &runtimeState{User: "cbh000000000001", Marker: "owned", Home: "/private/owned/home", UID: "20000", GID: "20000"}
			old := macCommand
			defer func() { macCommand = old }()
			deleted, homeRemoved := false, false
			failDelete := failure == "account"
			failHome := failure == "home"
			foreign := failure == "foreign"
			macCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				value := ""
				switch args[1] {
				case "-list":
					if !deleted {
						value = r.User + "\n"
					}
				case "-read":
					attr := args[3]
					values := map[string]string{"UniqueID": r.UID, "PrimaryGroupID": r.GID, "RealName": r.Marker, "NFSHomeDirectory": r.Home, "UserShell": "/bin/sh"}
					if foreign {
						values["RealName"] = "foreign"
					}
					value = attr + ": " + values[attr]
				case "-delete":
					if failDelete {
						return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 1")
					}
					deleted = true
				default:
					t.Fatalf("unexpected command %v", args)
				}
				return exec.CommandContext(ctx, "/usr/bin/printf", "%s", value)
			}
			remove := func() error {
				if deleted {
					t.Fatal("deleted account before removing owned home")
				}
				if failHome {
					return errors.New("interrupted home removal")
				}
				homeRemoved = true
				if failure == "changed" {
					foreign = true
				}
				return nil
			}
			err := removeMacAccount(t.Context(), r, remove)
			if (err != nil) != (failure != "") {
				t.Fatalf("failure=%s err=%v", failure, err)
			}
			if failure == "home" || failure == "foreign" {
				if deleted || homeRemoved {
					t.Fatal("removed resources without completing ownership/home checks")
				}
			}
			if failure == "changed" && (deleted || !homeRemoved) {
				t.Fatal("deleted account after ownership changed")
			}
			if failure == "home" {
				failHome = false
				if err := removeMacAccount(t.Context(), r, remove); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "account" {
				if !homeRemoved || deleted {
					t.Fatal("lost binding before retry")
				}
				failDelete = false
				if err := removeMacAccount(t.Context(), r, remove); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "" || failure == "account" || failure == "home" {
				if !deleted || !homeRemoved {
					t.Fatal("cleanup incomplete")
				}
			}
		})
	}
}

func TestMacLegacyEnrollmentRequiresPreparedDescriptor(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Error("legacy enrollment reached coordinator")
	}))
	defer server.Close()
	for _, coordinator := range []string{"", server.URL} {
		t.Run(coordinator, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			err := (Provider{}).RunAgent(t.Context(), core.Config{Coordinator: coordinator, CoordAdminToken: "test-admin"}, core.Runtime{Stdout: io.Discard, Stderr: io.Discard}, []string{"enroll", "--state-dir", dir, "--name", "macos-builder", "--template", "tools-v1"})
			if err == nil || !strings.Contains(err.Error(), "host prepare") || !strings.Contains(err.Error(), "host enroll --descriptor") {
				t.Fatalf("expected prepared-descriptor guidance, got %v", err)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("legacy enrollment touched local state: %v", err)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("coordinator requests = %d, want zero", calls)
	}
}

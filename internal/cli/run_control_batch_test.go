//go:build !windows

package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRunFreshPRSkipsUnrelatedActionsMarker(t *testing.T) {
	p, b, dir := setupSSHScriptRun(t)
	p.backend = sshOnlyScriptTestBackend{b, b}
	unexpected := filepath.Join(dir, "marker-read")
	installRecordingSSH(t, dir, `case "$match" in
  *CBX-ACTIONS*|*'.crabbox/actions/'*) printf unexpected > `+shellQuote(unexpected)+`; exit 74 ;;
  *'pull/123/head:'*) printf 'checkout reached' >&2; exit 42 ;;
esac`)
	var stdout, stderr bytes.Buffer
	err := (App{Stdout: &stdout, Stderr: &stderr}).runCommand(t.Context(), []string{
		"--provider", p.Spec().Name, "--id", b.lease.LeaseID, "--fresh-pr", "example-org/my-app#123", "--", "true",
	})
	if err == nil || !strings.Contains(stderr.String()+err.Error(), "checkout reached") {
		t.Fatalf("fresh checkout did not reach its own workspace: %v\n%s", err, &stderr)
	}
	if _, err := os.Stat(unexpected); !os.IsNotExist(err) {
		t.Fatalf("fresh checkout read unrelated hydration state: %v", err)
	}
}

func TestBadActionsMarkerReleasesBatchedOwner(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(fmt.Sprint(directory), func(t *testing.T) {
			_, b, _ := setupSSHScriptRun(t)
			marker := filepath.Join(os.Getenv("HOME"), actionsHydrationStatePath(b.lease.LeaseID))
			if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
				t.Fatal(err)
			}
			var err error
			if directory {
				err = os.Mkdir(marker, 0700)
			} else {
				err = os.WriteFile(marker, nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			owner, err := acquireWorkspaceOwnerWithActions(t.Context(), b.lease.SSH, b.lease.LeaseID, io.Discard)
			if err != nil || owner == nil {
				t.Fatalf("bad marker lost acquired owner: %v", err)
			}
			defer owner.Close(t.Context())
			if owner.actionsWorkspaceErr == nil {
				t.Fatal("bad marker was accepted")
			}
			if err := owner.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			state := filepath.Join(os.Getenv("HOME"), ".crabbox", "workspace-owners", workspaceOwnerKey(b.lease.LeaseID)+".owner")
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("bad marker retained owner until expiry: %v", err)
			}
		})
	}
}

func TestWorkspaceOwnerBatchesActionsMarker(t *testing.T) {
	for _, kind := range []string{"absent", "valid", "empty", "directory", "oversized", "busy"} {
		t.Run(kind, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("POSIX owner protocol")
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			calls := filepath.Join(home, "calls")
			target := actionsWorkspaceTestSSH(t, "printf 'call\\n' >> "+shellQuote(calls)+"\nexec /bin/sh -c \"$remote\"")
			target.NoControlMaster = true
			const lease = "cbx_marker_identity"
			marker := filepath.Join(home, actionsHydrationStatePath(lease))
			if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "valid":
				if err := os.WriteFile(marker, []byte("WORKSPACE=/work/example\nENV_FILE=/work/example.env\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "empty", "busy":
				if err := os.WriteFile(marker, nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				if err := os.WriteFile(marker, []byte("WORKSPACE=/work/example\n"+strings.Repeat("x", 128*1024)), 0600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(marker, 0700); err != nil {
					t.Fatal(err)
				}
			}
			probe := &workspaceOwnerActionsProbe{leaseID: lease}
			transport := sshWorkspaceOwnerTransport{target: target, actions: probe}
			req := workspaceOwnerRemoteRequest{Action: workspaceOwnerAcquire, Key: workspaceOwnerKey(lease), Token: strings.Repeat("a", 64), TTL: time.Minute}
			if kind == "busy" {
				ordinary := sshWorkspaceOwnerTransport{target: target}
				if response, err := ordinary.Do(t.Context(), req); err != nil || response != "ACQUIRED" {
					t.Fatalf("initial acquire: %q %v", response, err)
				}
				if err := os.WriteFile(calls, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			response, err := transport.Do(t.Context(), req)
			wantResponse := "ACQUIRED"
			if kind == "busy" {
				wantResponse = "BUSY"
			}
			if err != nil || response != wantResponse {
				t.Fatalf("acquire: %q %v", response, err)
			}
			if kind == "empty" || kind == "directory" || kind == "oversized" {
				if probe.err == nil {
					t.Fatal("unverifiable marker accepted")
				}
			} else if probe.err != nil {
				t.Fatal(probe.err)
			}
			if kind == "valid" && probe.state.Workspace != "/work/example" {
				t.Fatalf("marker lost: %+v", probe.state)
			}
			data, err := os.ReadFile(calls)
			if err != nil || string(data) != "call\n" {
				t.Fatalf("acquire and marker must use one invocation: %q %v", data, err)
			}
		})
	}
}

func TestNativeSettlementConfirmsWorkspaceOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX owner protocol")
	}
	for _, kind := range []string{"quiescent", "child", "expired", "replaced"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			target := actionsWorkspaceTestSSH(t, `exec /bin/sh -c "$remote"`)
			target.NoControlMaster = true
			owner := &workspaceOwner{key: workspaceOwnerKey("fixture"), token: strings.Repeat("a", 64), ttl: time.Minute}
			transport := sshWorkspaceOwnerTransport{target: target}
			req := workspaceOwnerRemoteRequest{Action: workspaceOwnerAcquire, Key: owner.key, Token: owner.token, TTL: owner.ttl}
			if response, err := transport.Do(t.Context(), req); err != nil || response != "ACQUIRED" {
				t.Fatalf("acquire: %q %v", response, err)
			}
			root := filepath.Join(home, ".crabbox", "workspace-owners")
			switch kind {
			case "child":
				identity, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(os.Getpid())).Output()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, owner.key+".child"), []byte(fmt.Sprintf("%d\n%s\n", os.Getpid(), strings.Join(strings.Fields(string(identity)), " "))), 0600); err != nil {
					t.Fatal(err)
				}
			case "expired", "replaced":
				token, expiry := owner.token, time.Now().Add(time.Minute).Unix()
				if kind == "expired" {
					expiry = 1
				} else {
					token = strings.Repeat("b", 64)
				}
				if err := os.WriteFile(filepath.Join(root, owner.key+".owner"), []byte(fmt.Sprintf("v1\n%s\n%d\n", token, expiry)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			helper := filepath.Join(home, "runtime")
			writeExecutable(t, helper, `#!/bin/sh
case "$2" in
run) exit 0 ;;
control) if [ "$5" != retire ]; then printf 'CBX-PREFLIGHT-1\n%s\nready\nworker-quiesced\nscratch-removed\ncomplete\n' "$4"; fi ;;
*) exit 99 ;;
esac
`)
			native := &remoteNativeRuntime{target: target, path: helper}
			p, err := native.prepareCommand("true", nil, 0, sshCommandLimit{})
			if err != nil {
				t.Fatal(err)
			}
			defer p.close()
			quiescent := false
			ctx := context.WithValue(contextWithWorkspaceOwner(t.Context(), owner), workspaceOwnerSettlementKey{}, &quiescent)
			err = p.runNative(ctx, target, "2", "1", io.Discard, io.Discard)
			if (err == nil) != (kind == "quiescent") || quiescent != (kind == "quiescent") {
				t.Fatalf("kind=%s quiescent=%t err=%v", kind, quiescent, err)
			}
		})
	}
}

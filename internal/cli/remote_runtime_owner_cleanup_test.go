package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNativeOwnerReleaseBatchesPinCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	for _, mode := range []string{"success", "lost owner", "wrong pin nonce", "retained stage"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			log := filepath.Join(root, "calls")
			t.Setenv("OWNER_CLEANUP_CALLS", log)
			writeExecutable(t, filepath.Join(root, "ssh"), `#!/bin/sh
printf 'call\n' >> "$OWNER_CLEANUP_CALLS"
for arg; do remote=$arg; done
exec /bin/sh -c "$remote"
`)
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			target := SSHTarget{Host: "fixture.invalid", Port: "22", TargetOS: targetLinux, NoControlMaster: true, FallbackPorts: []string{}}
			transport := sshWorkspaceOwnerTransport{target: target}
			owner, err := acquireWorkspaceOwnerWithTransport(t.Context(), target, "lease", io.Discard, transport, time.Second, time.Minute, time.Minute/2)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.stopRenewal()
			pin := filepath.Join(root, "pin")
			if err := os.Mkdir(pin, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pin, ".nonce"), []byte("nonce"), 0600); err != nil {
				t.Fatal(err)
			}
			native := &remoteNativeRuntime{target: target, path: filepath.Join(pin, "crabbox"), nonce: "nonce"}
			done := make(chan struct{})
			close(done)
			entry := &nativeRuntimeInstall{done: done, runtime: native}
			s := testNativeRuntimeScope()
			s.entries[nativeRuntimeInstallKey{"lease", nativeRuntimeRouteKey(target)}] = entry
			if mode == "lost owner" {
				owner.token = "wrong"
			}
			if mode == "wrong pin nonce" {
				native.nonce = "wrong"
			}
			if mode == "retained stage" {
				s.retain(native, context.Canceled)
			}
			if err := os.WriteFile(log, nil, 0600); err != nil {
				t.Fatal(err)
			}
			err = s.closeWorkspaceOwner(t.Context(), "lease", owner)
			if (err != nil) != (mode == "lost owner" || mode == "wrong pin nonce") {
				t.Fatalf("close: %v", err)
			}
			_, pinErr := os.Stat(pin)
			if (pinErr == nil) != (mode != "success") {
				t.Fatalf("pin state: %v", pinErr)
			}
			if mode == "success" {
				if err := s.finalizeLease(t.Context(), "lease", false, nil); err != nil {
					t.Fatal(err)
				}
				calls, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(string(calls), "call\n") != 1 {
					t.Fatalf("cleanup opened another channel: %s", calls)
				}
			} else if s.leases["lease"] {
				t.Fatal("ambiguous or retained cleanup marked finalized")
			}
		})
	}
}

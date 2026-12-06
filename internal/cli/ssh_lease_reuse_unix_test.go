//go:build darwin || linux

package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestResolvedLeaseTransportReusesWorkloadMaster(t *testing.T) {
	isolateRunTestUserDirs(t, t.TempDir())
	leaseDir, err := ensureTestboxLeaseDirectory("cbx_abcdef012345")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeLeaseSSHControlMasters(context.Background(), leaseDir); err != nil {
			t.Error(err)
		}
	})
	server := newForwardSSHServer(t, "fixture")
	close(server.release)
	server.enableReadinessSessions(t, t.TempDir(), true)
	target := SSHTarget{Host: "127.0.0.1", Port: strconv.Itoa(server.port()), User: "fixture", TargetOS: targetLinux,
		FallbackPorts: []string{}, DisableHostKeyChecking: true, KnownHostsFile: filepath.Join(leaseDir, "known_hosts")}
	if err := runSSHQuiet(t.Context(), target, "exit 0"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		session, err := newSSHTransportSession(t.Context(), target, false)
		if err != nil {
			t.Fatal(err)
		}
		args := append(session.commandPrefix(), session.host(), "exit 0")
		err = runOwnedSSHTransportCommand(t.Context(), target, args, io.Discard, io.Discard)
		closeErr := session.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("session: %v; close: %v", err, closeErr)
		}
	}
	server.mu.Lock()
	handshakes := len(server.users)
	server.mu.Unlock()
	if handshakes != 1 {
		t.Fatalf("workload plus two private sessions used %d authentications, want one", handshakes)
	}
	for _, change := range []func(*SSHTarget){
		func(t *SSHTarget) { t.TargetOS = targetWindows },
		func(t *SSHTarget) { t.NoControlMaster = true },
		func(t *SSHTarget) { t.AuthSecret = true },
		func(t *SSHTarget) { t.AuthoritativeKnownHosts = true },
		func(t *SSHTarget) { t.SSHConfigProxy = true },
		func(t *SSHTarget) { t.SSHConfigFile = "provider-config" },
		func(t *SSHTarget) { t.ProxyCommand = "provider-proxy" },
	} {
		restricted := target
		change(&restricted)
		config, err := renderSSHTransportConfigWithRoute(restricted, false, sshTransportConfigRoute{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(config, "ControlPath none") {
			t.Fatal("restricted route borrowed a lease master")
		}
	}
	config, err := renderSSHTransportConfigWithRoute(target, true, sshTransportConfigRoute{})
	if err != nil || !strings.Contains(config, "ControlPath none") {
		t.Fatalf("forward borrowed a lease master: %v", err)
	}
}

func TestProbeSSHReadyDoesNotRequireAnotherTCPConnection(t *testing.T) {
	dir := t.TempDir()
	writeExecutable(t, filepath.Join(dir, "ssh"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	target := SSHTarget{Host: "fixture.invalid", Port: "22", User: "fixture", TargetOS: targetLinux, FallbackPorts: []string{}}
	if !ProbeSSHReady(t.Context(), &target, time.Second) {
		t.Fatal("successful readiness was blocked by a redundant TCP connection")
	}
	if target.preparedEndpoint == "" {
		t.Fatal("successful readiness did not select its endpoint")
	}
}

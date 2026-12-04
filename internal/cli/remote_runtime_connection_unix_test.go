//go:build darwin || linux

package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Exercise real OpenSSH's banner/handshake timeout, without a provider or sshd.
func TestNativeRuntimeDelayedHandshake(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	isolateRunTestUserDirs(t, root)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); listener.Close(); <-done })
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { conn.Close() })
				defer stop()
				select {
				case <-ctx.Done():
					return
				case <-time.After(3 * time.Second):
				}
				transport, channels, requests, err := ssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				defer transport.Close()
				go ssh.DiscardRequests(requests)
				incoming, ok := <-channels
				if !ok || incoming.ChannelType() != "session" {
					return
				}
				channel, requests, err := incoming.Accept()
				if err != nil {
					return
				}
				defer channel.Close()
				for request := range requests {
					var command struct{ Command string }
					if request.Type != "exec" || ssh.Unmarshal(request.Payload, &command) != nil {
						_ = request.Reply(false, nil)
						continue
					}
					if command.Command != "exit 0" && command.Command != remotePOSIXControlCommand("printf native-ready") {
						t.Errorf("unexpected fixture command: %q", command.Command)
						_ = request.Reply(false, nil)
						return
					}
					_ = request.Reply(true, nil)
					if command.Command != "exit 0" {
						_, _ = io.WriteString(channel, "native-ready")
					}
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
					// Let OpenSSH consume the status and disconnect normally. An
					// immediate socket close can turn success into a broken pipe.
					_ = channel.Close()
					_ = transport.Wait()
					return
				}
			}()
		}
	}()
	target := SSHTarget{Host: "127.0.0.1", User: "fixture", Port: fmt.Sprint(listener.Addr().(*net.TCPAddr).Port), TargetOS: targetLinux, NoControlMaster: true,
		SSHHostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), KnownHostsFile: filepath.Join(root, "known_hosts")}
	if err := installAuthoritativeSSHHostKey(&target); err != nil {
		t.Fatal(err)
	}
	bounded, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	profile := sshReadinessProfileForTarget(target)
	probe := sshTransportPreparation{command: "exit 0"}
	var diagnostic strings.Builder
	if _, err := probe.runOnce(bounded, target, profile.connectTimeout, profile.connectionAttempts, io.Discard, &diagnostic, false); err != nil {
		t.Fatalf("readiness failed: %v: %s", err, diagnostic.String())
	}
	r := remoteNativeRuntime{target: target}
	var output strings.Builder
	if err := r.runPOSIX(bounded, "printf native-ready", &output); err != nil || output.String() != "native-ready" {
		t.Fatalf("native setup rejected a readiness-compatible handshake: output=%q err=%v", output.String(), err)
	}
}

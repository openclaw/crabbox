package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openclaw/crabbox/internal/prefixbuffer"
	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func policyTestTarget(t *testing.T, policy SSHKEXPolicy) SSHTarget {
	t.Helper()
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(knownHosts, []byte("# independently managed test trust\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := SSHTarget{TargetOS: targetLinux, WindowsMode: "normal", User: "alice", Host: "127.0.0.1", Port: "22", KnownHostsFile: knownHosts}
	// The fixture owns only its explicitly assigned ports, never the host's
	// default SSH service. A nil slice would implicitly add port 22.
	target.FallbackPorts = []string{}
	if policy != SSHKEXProviderDefault {
		target.KEXPolicy, target.kexAdmittedPolicy = policy, policy
		target.kexExecutable = filepath.Join(dir, "ssh")
		target.NoControlMaster = true
	}
	return target
}

func TestSSHKEXPolicyClosedVocabulary(t *testing.T) {
	for _, test := range []struct {
		input string
		want  SSHKEXPolicy
	}{
		{"", SSHKEXProviderDefault}, {"provider-default", SSHKEXProviderDefault},
		{"hybrid-required", SSHKEXHybridRequired}, {"classical-only", SSHKEXClassicalOnly},
	} {
		got, err := ParseSSHKEXPolicy(test.input)
		if err != nil || got != test.want {
			t.Fatalf("parse %q = %q, %v", test.input, got, err)
		}
	}
	for _, invalid := range []string{"auto", "prefer-hybrid", "HYBRID-REQUIRED", "hybrid-required,curve25519-sha256"} {
		if _, err := ParseSSHKEXPolicy(invalid); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}

func TestSSHKEXPolicyPreservesDefaultAndSeparatesReuse(t *testing.T) {
	baseline := policyTestTarget(t, SSHKEXProviderDefault)
	wantArgs, wantControl, wantRoute := sshBaseArgs(baseline), sshControlPath(baseline), nativeRuntimeRouteKey(baseline)
	if err := bindSSHLoginPolicy(context.Background(), &baseline, SSHKEXProviderDefault); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(wantArgs, sshBaseArgs(baseline)) || wantControl != sshControlPath(baseline) || wantRoute != nativeRuntimeRouteKey(baseline) {
		t.Fatal("default changed legacy arguments or reuse identity")
	}
	for _, policy := range []SSHKEXPolicy{SSHKEXHybridRequired, SSHKEXClassicalOnly} {
		target := baseline
		target.KEXPolicy, target.kexAdmittedPolicy, target.kexExecutable = policy, policy, filepath.Join(t.TempDir(), "ssh")
		target.NoControlMaster = true
		algorithm, _ := policy.algorithm()
		args := strings.Join(sshBaseArgs(target), "\n")
		for _, required := range []string{"KexAlgorithms=" + algorithm, "StrictHostKeyChecking=yes", "GlobalKnownHostsFile=none", "KnownHostsCommand=none", "VerifyHostKeyDNS=no", "UpdateHostKeys=no", "ControlPath=none", "ProxyCommand=none", "ProxyJump=none"} {
			if !strings.Contains(args, required) {
				t.Errorf("%s missing %q", policy, required)
			}
		}
		if sshControlPath(target) == wantControl || nativeRuntimeRouteKey(target) == wantRoute {
			t.Fatal("explicit policy can reuse default identity")
		}
		config, err := renderSSHTransportConfig(target, false)
		if err != nil || !strings.Contains(config, "  KexAlgorithms "+algorithm+"\n") || !strings.Contains(config, "  StrictHostKeyChecking yes\n") || !strings.Contains(config, "  ControlPath none\n") {
			t.Fatalf("private config=%q err=%v", config, err)
		}
		other := target
		other.kexExecutable += "-other"
		if sshControlPath(other) == sshControlPath(target) || nativeRuntimeRouteKey(other) == nativeRuntimeRouteKey(target) {
			t.Fatal("different executable shares a reuse identity")
		}
	}
}

func TestSSHKEXPolicyFailsClosedAtRealCommandConstructors(t *testing.T) {
	for _, mutate := range []func(*SSHTarget){
		func(s *SSHTarget) { s.KEXPolicy = "unknown" },
		func(s *SSHTarget) { s.KEXPolicy = SSHKEXProviderDefault },
		func(s *SSHTarget) { s.kexExecutable = "ssh" },
		func(s *SSHTarget) { s.ownerControlPath = "/tmp/stale-master" },
		func(s *SSHTarget) { s.DisableHostKeyChecking = true },
		func(s *SSHTarget) { s.SSHJump = &SSHJump{Host: "other"} },
		func(s *SSHTarget) { s.ProxyCommand = "unaccounted proxy" },
		func(s *SSHTarget) { s.SSHConfigFile = "/tmp/config" },
		func(s *SSHTarget) { s.TargetOS = targetWindows },
	} {
		target := policyTestTarget(t, SSHKEXHybridRequired)
		mutate(&target)
		cmd := sshCommandContext(context.Background(), target, sshBaseArgs(target)...)
		var policyErr *SSHKEXPolicyError
		if !errors.As(cmd.Err, &policyErr) || shouldRetrySSHPort(cmd.Err) {
			t.Fatalf("command admission did not reject target: %v", cmd.Err)
		}
		if _, err := newSSHTransportSession(context.Background(), target, false); !errors.As(err, &policyErr) {
			t.Fatalf("private session admission=%v", err)
		}
	}
}

func TestSSHKEXPolicyBindsQueriedExecutableAndPrintedCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX test executable")
	}
	target := policyTestTarget(t, SSHKEXProviderDefault)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	executable := filepath.Join(dir, "ssh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CRABBOX_KEX_TEST_LOG\"\ncase \" $* \" in *' -Q kex '*) printf '%s\\n' mlkem768x25519-sha256 curve25519-sha256;; *) printf connected;; esac\n"
	if err := os.WriteFile(executable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_KEX_TEST_LOG", log)
	target.ownerControlPath = "old-owner"
	if err := bindSSHLoginPolicy(context.Background(), &target, SSHKEXHybridRequired); err != nil {
		t.Fatal(err)
	}
	if target.kexExecutable != executable || target.ownerControlPath != "" || target.AuthoritativeKnownHosts {
		t.Fatalf("unexpected admission: %#v", target)
	}
	if command := sshCommandLine(target, false); !strings.Contains(command, executable) || !strings.Contains(command, "KexAlgorithms=mlkem768x25519-sha256") {
		t.Fatalf("printed command=%q", command)
	}
	t.Setenv("PATH", t.TempDir())
	var stdout bytes.Buffer
	if err := runInteractiveSSH(context.Background(), target, strings.NewReader(""), &stdout, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil || strings.Count(string(data), "-Q kex") != 1 || !strings.Contains(string(data), "KexAlgorithms=mlkem768x25519-sha256") || stdout.String() != "connected" {
		t.Fatalf("same executable/one query proof: %q, %q, %v", data, stdout.String(), err)
	}
}

func policyTestSSHPeer(t *testing.T, hostSigner, userSigner xssh.Signer, algorithm string) (net.Addr, *atomic.Int32) {
	t.Helper()
	address, authenticated, _ := policyTestSSHPeerWithConnections(t, hostSigner, userSigner, algorithm)
	return address, authenticated
}

func policyTestSSHPeerWithConnections(t *testing.T, hostSigner, userSigner xssh.Signer, algorithm string) (net.Addr, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	authenticated := new(atomic.Int32)
	connections := new(atomic.Int32)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				config := &xssh.ServerConfig{
					Config: xssh.Config{KeyExchanges: []string{algorithm}},
					PublicKeyCallback: func(meta xssh.ConnMetadata, key xssh.PublicKey) (*xssh.Permissions, error) {
						if meta.User() != "alice" || !bytes.Equal(key.Marshal(), userSigner.PublicKey().Marshal()) {
							return nil, errors.New("unauthorized synthetic identity")
						}
						return nil, nil
					},
				}
				config.AddHostKey(hostSigner)
				server, channels, requests, err := xssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				defer server.Close()
				if server.Conn.(xssh.AlgorithmsConnMetadata).Algorithms().KeyExchange != algorithm {
					return
				}
				authenticated.Add(1)
				go xssh.DiscardRequests(requests)
				for request := range channels {
					if request.ChannelType() != "session" {
						_ = request.Reject(xssh.UnknownChannelType, "session only")
						continue
					}
					channel, messages, err := request.Accept()
					if err != nil {
						continue
					}
					for message := range messages {
						if message.Type != "exec" {
							_ = message.Reply(false, nil)
							continue
						}
						_ = message.Reply(true, nil)
						_, _ = channel.SendRequest("exit-status", false, xssh.Marshal(struct{ Status uint32 }{0}))
						_ = channel.Close()
						break
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); workers.Wait() })
	return listener.Addr(), authenticated, connections
}

func TestSSHKEXPolicyRequiredTailscaleNetwork(t *testing.T) {
	if _, err := exec.LookPath(directSSHExecutable()); err != nil {
		t.Skip("OpenSSH client is unavailable")
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	userSigner, err := xssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, err := xssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	hostSigner := jumpTestSigner(t)
	address, authenticated, connections := policyTestSSHPeerWithConnections(t, hostSigner, userSigner, "curve25519-sha256")
	target := policyTestTarget(t, SSHKEXProviderDefault)
	target.Key = filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(target.Key, pem.EncodeToMemory(keyBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	target.Port = fmt.Sprint(address.(*net.TCPAddr).Port)
	trust := knownhosts.Line([]string{address.String()}, hostSigner.PublicKey()) + "\n"
	if err := os.WriteFile(target.KnownHostsFile, []byte(trust), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := bindSSHLoginPolicy(t.Context(), &target, SSHKEXClassicalOnly); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name         string
		mode         NetworkMode
		publicHost   string
		tailnetHost  string
		wantNetwork  NetworkMode
		wantFallback string
		wantMissing  bool
	}{
		{name: "required absent", mode: NetworkTailscale, publicHost: "127.0.0.1", wantMissing: true},
		{name: "required present", mode: NetworkTailscale, publicHost: "127.0.0.2", tailnetHost: "127.0.0.1", wantNetwork: NetworkTailscale},
		{name: "public ignores tailnet", mode: NetworkPublic, publicHost: "127.0.0.1", tailnetHost: "127.0.0.2", wantNetwork: NetworkPublic},
		{name: "auto absent", mode: NetworkAuto, publicHost: "127.0.0.1", wantNetwork: NetworkPublic},
		{name: "auto present", mode: NetworkAuto, publicHost: "127.0.0.2", tailnetHost: "127.0.0.1", wantNetwork: NetworkTailscale},
		{name: "auto unavailable", mode: NetworkAuto, publicHost: "127.0.0.1", tailnetHost: "127.0.0.2", wantNetwork: NetworkPublic, wantFallback: "tailscale_unreachable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Network = test.mode
			server := Server{Labels: map[string]string{"lease": "cbx_abcdef123456", "tailscale_ipv4": test.tailnetHost}}
			next := target
			next.Host = test.publicHost
			if test.wantFallback != "" {
				policyTestRequireTCPUnavailable(t, test.tailnetHost, next.Port)
			}
			beforeConnections, beforeAuthenticated := connections.Load(), authenticated.Load()
			got, err := resolveExplicitSSHLoginNetwork(t.Context(), cfg, server, next)
			if test.wantMissing {
				if err == nil || exitCode(err) != 5 || !strings.Contains(err.Error(), "has no tailnet address") {
					t.Fatalf("required tailnet without metadata: result=%#v err=%v", got, err)
				}
				if got.Target.Host != "" || got.Network != "" || connections.Load() != beforeConnections || authenticated.Load() != beforeAuthenticated {
					t.Fatalf("required tailnet probed or relabeled public endpoint: result=%#v connections=%d authenticated=%d", got, connections.Load()-beforeConnections, authenticated.Load()-beforeAuthenticated)
				}
				return
			}
			if err != nil || got.Target.Host != "127.0.0.1" || got.Network != test.wantNetwork || got.Target.NetworkKind != test.wantNetwork || got.FallbackReason != test.wantFallback {
				t.Fatalf("network selection: result=%#v err=%v", got, err)
			}
			if authenticated.Load() != beforeAuthenticated+1 || got.Target.KEXPolicy != target.KEXPolicy || got.Target.kexExecutable != target.kexExecutable || got.Target.KnownHostsFile != target.KnownHostsFile {
				t.Fatalf("network selection changed authenticated policy or trust: result=%#v authenticated=%d", got, authenticated.Load()-beforeAuthenticated)
			}
		})
	}

	for _, mode := range []NetworkMode{NetworkPublic, NetworkAuto} {
		cfg := baseConfig()
		cfg.Network = mode
		legacy := policyTestTarget(t, SSHKEXProviderDefault)
		before := connections.Load()
		got, err := resolveSSHTargetNetwork(t.Context(), cfg, Server{}, legacy, true)
		if err != nil || got.Network != NetworkPublic || got.Target.Host != legacy.Host || got.Target.KEXPolicy != SSHKEXProviderDefault || connections.Load() != before {
			t.Fatalf("provider-default %s changed: result=%#v err=%v", mode, got, err)
		}
	}
	if data, err := os.ReadFile(target.KnownHostsFile); err != nil || string(data) != trust {
		t.Fatalf("network selection changed existing host trust: %v", err)
	}
}

func policyTestClosedTCPPort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func policyTestRequireTCPUnavailable(t *testing.T, host, port string) {
	t.Helper()
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp4", net.JoinHostPort(host, port))
	if err == nil {
		_ = conn.Close()
		t.Fatalf("fixture endpoint %s unexpectedly accepts TCP", net.JoinHostPort(host, port))
	}
	var dialErr *net.OpError
	if !errors.As(err, &dialErr) || dialErr.Op != "dial" || context.Cause(t.Context()) != nil {
		t.Fatalf("fixture endpoint %s did not establish TCP unavailability: %v", net.JoinHostPort(host, port), err)
	}
}

func TestSSHKEXPolicyAdvertisedPortFallback(t *testing.T) {
	target, _, _, authenticated, _ := policyTestRealLogin(t, SSHKEXClassicalOnly)
	livePort := target.Port
	closedPort := policyTestClosedTCPPort(t)
	policyTestRequireTCPUnavailable(t, target.Host, closedPort)

	withoutFallback := target
	withoutFallback.Port = closedPort
	if got := sshPortCandidates(withoutFallback.Port, withoutFallback.FallbackPorts); !reflect.DeepEqual(got, []string{closedPort}) {
		t.Fatalf("fixture advertised an unowned endpoint: %v", got)
	}
	var policyErr *SSHKEXPolicyError
	if err := probeExplicitSSHLoginPolicy(t.Context(), &withoutFallback, 5*time.Second); err == nil || errors.As(err, &policyErr) || !strings.Contains(err.Error(), "no advertised endpoint was reachable") || authenticated.Load() != 0 {
		t.Fatalf("closed TCP endpoint reached SSH: authenticated=%d err=%v", authenticated.Load(), err)
	}

	withFallback := target
	withFallback.Port, withFallback.FallbackPorts = closedPort, []string{livePort}
	if err := probeExplicitSSHLoginPolicy(t.Context(), &withFallback, 5*time.Second); err != nil || authenticated.Load() != 1 || withFallback.Port != livePort || withFallback.preparedEndpoint != net.JoinHostPort(target.Host, livePort) {
		t.Fatalf("advertised TCP fallback: target=%#v authenticated=%d err=%v", withFallback, authenticated.Load(), err)
	}
	if withFallback.KEXPolicy != target.KEXPolicy || withFallback.kexExecutable != target.kexExecutable || withFallback.KnownHostsFile != target.KnownHostsFile {
		t.Fatal("advertised fallback changed the admitted policy or host trust")
	}
}

func policyTestBindRealLogin(t *testing.T, target *SSHTarget, policy SSHKEXPolicy) {
	t.Helper()
	executable, err := exec.LookPath(directSSHExecutable())
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		t.Fatal(err)
	}
	before := *target
	err = bindSSHLoginPolicy(t.Context(), target, policy)
	if err == nil {
		if target.kexExecutable != executable {
			t.Fatalf("policy admitted a different executable: %q", target.kexExecutable)
		}
		return
	}
	var policyErr *SSHKEXPolicyError
	if policy != SSHKEXHybridRequired || !errors.As(err, &policyErr) || policyErr.Policy != policy ||
		policyErr.Implementation != "external OpenSSH" || policyErr.Reason != "the selected executable does not advertise the required algorithm" {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*target, before) || shouldRetrySSHPort(err) {
		t.Fatalf("unsupported hybrid policy changed admission or allowed retry: %v", err)
	}

	// The production reason also covers truncated capability output. Confirm
	// genuine absence with a complete bounded query before skipping this case.
	queryCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(queryCtx, executable, "-F", os.DevNull, "-Q", "kex")
	cmd.WaitDelay = sshCommandWaitDelay
	applyTargetChildEnvironment(cmd, before)
	applyNativeSSHChildEnvironment(cmd)
	output := prefixbuffer.NewLimited(64 * 1024)
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if queryErr := cmd.Run(); queryErr != nil || output.Exceeded() {
		t.Fatalf("could not confirm unavailable hybrid capability: query=%v truncated=%t admission=%v", queryErr, output.Exceeded(), err)
	}
	algorithm, _ := policy.algorithm()
	for _, name := range strings.Fields(output.String()) {
		if name == algorithm {
			t.Fatalf("advertised hybrid capability was rejected: %v", err)
		}
	}
	if cause := context.Cause(t.Context()); cause != nil {
		t.Fatal(cause)
	}
	t.Skipf("installed OpenSSH does not advertise %s; explicit policy rejection verified", algorithm)
}

func policyTestRealLogin(t *testing.T, policy SSHKEXPolicy) (SSHTarget, xssh.Signer, xssh.Signer, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	if _, err := exec.LookPath(directSSHExecutable()); err != nil {
		t.Skip("OpenSSH client is unavailable")
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	userSigner, err := xssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, err := xssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	hostSigner := jumpTestSigner(t)
	algorithm, err := policy.algorithm()
	if err != nil {
		t.Fatal(err)
	}
	address, authenticated, connections := policyTestSSHPeerWithConnections(t, hostSigner, userSigner, algorithm)
	target := policyTestTarget(t, SSHKEXProviderDefault)
	target.Key = filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(target.Key, pem.EncodeToMemory(keyBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	target.Port = fmt.Sprint(address.(*net.TCPAddr).Port)
	target.HostKeyAlias = "crabbox-static-policy-test"
	trust := knownhosts.Line([]string{target.HostKeyAlias}, hostSigner.PublicKey()) + "\n"
	if err := os.WriteFile(target.KnownHostsFile, []byte(trust), 0o600); err != nil {
		t.Fatal(err)
	}
	policyTestBindRealLogin(t, &target, policy)
	return target, hostSigner, userSigner, authenticated, connections
}

func TestSSHKEXPolicyStaticTailscaleNetwork(t *testing.T) {
	for _, policy := range []SSHKEXPolicy{SSHKEXHybridRequired, SSHKEXClassicalOnly} {
		t.Run(string(policy), func(t *testing.T) {
			target, _, _, authenticated, connections := policyTestRealLogin(t, policy)
			trust, err := os.ReadFile(target.KnownHostsFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct {
				name           string
				provider       string
				serverProvider string
				host           string
				mode           NetworkMode
				want           NetworkMode
			}{
				{"static name", "ssh", "", "localhost", NetworkTailscale, NetworkTailscale},
				{"static IP", "ssh", "", "127.0.0.1", NetworkTailscale, NetworkTailscale},
				{"static alias", "static", "", "127.0.0.1", NetworkTailscale, NetworkTailscale},
				{"static-ssh alias", "static-ssh", "", "localhost", NetworkTailscale, NetworkTailscale},
				{"resolved static provider", "", staticProvider, "127.0.0.1", NetworkTailscale, NetworkTailscale},
				{"public unchanged", "ssh", "", "127.0.0.1", NetworkPublic, NetworkPublic},
				{"auto unchanged", "ssh", "", "localhost", NetworkAuto, NetworkPublic},
			} {
				t.Run(test.name, func(t *testing.T) {
					cfg := baseConfig()
					cfg.Provider, cfg.Network = test.provider, test.mode
					next := target
					next.Host = test.host
					before := authenticated.Load()
					got, err := resolveExplicitSSHLoginNetwork(t.Context(), cfg, Server{Provider: test.serverProvider}, next)
					want := next
					want.NetworkKind = test.want
					want.recordPreparedEndpoint(want.Port)
					if err != nil || got.Network != test.want || got.FallbackReason != "" || !reflect.DeepEqual(got.Target, want) || authenticated.Load() != before+1 {
						t.Fatalf("static network selection: result=%#v authenticated=%d err=%v", got, authenticated.Load()-before, err)
					}
				})
			}

			cfg := baseConfig()
			cfg.Network = NetworkTailscale
			before := connections.Load()
			got, err := resolveExplicitSSHLoginNetwork(t.Context(), cfg, Server{}, target)
			if err == nil || exitCode(err) != 5 || !strings.Contains(err.Error(), "has no tailnet address") || got.Target.Host != "" || connections.Load() != before {
				t.Fatalf("managed target without metadata was probed: result=%#v err=%v", got, err)
			}
			if data, err := os.ReadFile(target.KnownHostsFile); err != nil || !bytes.Equal(data, trust) {
				t.Fatalf("static selection changed host trust: %v", err)
			}
		})
	}
}

func TestSSHKEXPolicyStaticTailscaleAddressCancellation(t *testing.T) {
	// Cancellation reaches the real dial path without DNS or connections to a
	// real tailnet. The separate loopback peer test proves successful login.
	for _, policy := range []SSHKEXPolicy{SSHKEXHybridRequired, SSHKEXClassicalOnly} {
		for _, host := range []string{"builder.example.ts.net", "100.64.0.7", "fd7a:115c:a1e0::7"} {
			t.Run(string(policy)+"/"+host, func(t *testing.T) {
				target := policyTestTarget(t, policy)
				target.Host = host
				cfg := baseConfig()
				cfg.Provider, cfg.Network = "ssh", NetworkTailscale
				cause := errors.New("static route canceled before dial")
				ctx, cancel := context.WithCancelCause(t.Context())
				cancel(cause)
				got, err := resolveExplicitSSHLoginNetwork(ctx, cfg, Server{}, target)
				if !errors.Is(err, cause) || got.Target.Host != "" || got.Network != "" {
					t.Fatalf("configured address did not reach the policy probe: result=%#v err=%v", got, err)
				}
			})
		}
	}
}

func TestSSHKEXPolicyStaticTailscaleFailures(t *testing.T) {
	for _, policy := range []SSHKEXPolicy{SSHKEXHybridRequired, SSHKEXClassicalOnly} {
		t.Run(string(policy), func(t *testing.T) {
			target, hostSigner, userSigner, authenticated, _ := policyTestRealLogin(t, policy)
			otherAlgorithm := "curve25519-sha256"
			if policy == SSHKEXClassicalOnly {
				otherAlgorithm = "mlkem768x25519-sha256"
			}
			otherAddress, otherAuthenticated := policyTestSSHPeer(t, hostSigner, userSigner, otherAlgorithm)
			wrongTrust := filepath.Join(t.TempDir(), "known_hosts")
			if err := os.WriteFile(wrongTrust, []byte(knownhosts.Line([]string{target.HostKeyAlias}, jumpTestSigner(t).PublicKey())+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct {
				name   string
				mutate func(*SSHTarget)
			}{
				{"authentication", func(s *SSHTarget) { s.User = "other" }},
				{"host trust", func(s *SSHTarget) { s.KnownHostsFile = wrongTrust }},
				{"policy mismatch", func(s *SSHTarget) { s.Port = fmt.Sprint(otherAddress.(*net.TCPAddr).Port) }},
				{"changed admission", func(s *SSHTarget) { s.KEXPolicy = SSHKEXProviderDefault }},
			} {
				t.Run(test.name, func(t *testing.T) {
					cfg := baseConfig()
					cfg.Provider, cfg.Network = "ssh", NetworkTailscale
					next := target
					test.mutate(&next)
					next.FallbackPorts = []string{target.Port}
					var policyErr *SSHKEXPolicyError
					got, err := resolveExplicitSSHLoginNetwork(t.Context(), cfg, Server{}, next)
					if !errors.As(err, &policyErr) || got.Target.Host != "" || got.Network != "" || authenticated.Load() != 0 || otherAuthenticated.Load() != 0 || shouldRetrySSHPort(err) {
						t.Fatalf("static failure retried or weakened policy: result=%#v authenticated=%d/%d err=%v", got, authenticated.Load(), otherAuthenticated.Load(), err)
					}
				})
			}
			cfg := baseConfig()
			cfg.Provider, cfg.Network = "ssh", NetworkTailscale
			unreachable := target
			unreachable.Port = policyTestClosedTCPPort(t)
			policyTestRequireTCPUnavailable(t, unreachable.Host, unreachable.Port)
			got, err := resolveExplicitSSHLoginNetwork(t.Context(), cfg, Server{}, unreachable)
			var policyErr *SSHKEXPolicyError
			if err == nil || errors.As(err, &policyErr) || !strings.Contains(err.Error(), "no advertised endpoint was reachable") || got.Target.Host != "" || got.Network != "" || authenticated.Load() != 0 || otherAuthenticated.Load() != 0 {
				t.Fatalf("unreachable static target selected a fallback: result=%#v err=%v", got, err)
			}
		})
	}
}

func TestSSHKEXPolicyRealOpenSSHTrustAndNoDowngrade(t *testing.T) {
	if _, err := exec.LookPath(directSSHExecutable()); err != nil {
		t.Skip("OpenSSH client is unavailable")
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	userSigner, err := xssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	keyBlock, err := xssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	hostSigner := jumpTestSigner(t)
	address, authenticated := policyTestSSHPeer(t, hostSigner, userSigner, "curve25519-sha256")
	target := policyTestTarget(t, SSHKEXProviderDefault)
	target.Key = filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(target.Key, pem.EncodeToMemory(keyBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	target.Port = fmt.Sprint(address.(*net.TCPAddr).Port)
	trust := knownhosts.Line([]string{address.String()}, hostSigner.PublicKey()) + "\n"
	if err := os.WriteFile(target.KnownHostsFile, []byte(trust), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := bindSSHLoginPolicy(t.Context(), &target, SSHKEXClassicalOnly); err != nil {
		t.Fatal(err)
	}
	if err := probeExplicitSSHLoginPolicy(t.Context(), &target, 5*time.Second); err != nil || authenticated.Load() != 1 {
		t.Fatalf("real classical login: authenticated=%d err=%v", authenticated.Load(), err)
	}
	wrongUser := target
	wrongUser.User = "other"
	var policyErr *SSHKEXPolicyError
	if err := probeExplicitSSHLoginPolicy(t.Context(), &wrongUser, 5*time.Second); !errors.As(err, &policyErr) || authenticated.Load() != 1 {
		t.Fatalf("wrong user admitted: authenticated=%d err=%v", authenticated.Load(), err)
	}
	hybrid := target
	hybrid.KEXPolicy, hybrid.kexAdmittedPolicy, hybrid.kexExecutable = "", "", ""
	if err := bindSSHLoginPolicy(t.Context(), &hybrid, SSHKEXHybridRequired); err == nil {
		if err := probeExplicitSSHLoginPolicy(t.Context(), &hybrid, 5*time.Second); !errors.As(err, &policyErr) || authenticated.Load() != 1 {
			t.Fatalf("hybrid silently downgraded: authenticated=%d err=%v", authenticated.Load(), err)
		}
		hybridAddress, hybridAuthenticated := policyTestSSHPeer(t, hostSigner, userSigner, "mlkem768x25519-sha256")
		hybrid.Port = fmt.Sprint(hybridAddress.(*net.TCPAddr).Port)
		hybrid.preparedEndpoint = ""
		hybrid.KnownHostsFile = filepath.Join(t.TempDir(), "known_hosts")
		if err := os.WriteFile(hybrid.KnownHostsFile, []byte(knownhosts.Line([]string{hybridAddress.String()}, hostSigner.PublicKey())+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := probeExplicitSSHLoginPolicy(t.Context(), &hybrid, 5*time.Second); err != nil || hybridAuthenticated.Load() != 1 {
			t.Fatalf("real hybrid login: authenticated=%d err=%v", hybridAuthenticated.Load(), err)
		}
	} else if !errors.As(err, &policyErr) {
		t.Fatal(err)
	}
	if err := os.WriteFile(target.KnownHostsFile, []byte(knownhosts.Line([]string{address.String()}, jumpTestSigner(t).PublicKey())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := probeExplicitSSHLoginPolicy(t.Context(), &target, 5*time.Second); !errors.As(err, &policyErr) || authenticated.Load() != 1 {
		t.Fatalf("wrong host key admitted: authenticated=%d err=%v", authenticated.Load(), err)
	}
	if data, err := os.ReadFile(target.KnownHostsFile); err != nil || string(data) == trust {
		t.Fatalf("policy rewrote existing host trust: %v", err)
	}
}

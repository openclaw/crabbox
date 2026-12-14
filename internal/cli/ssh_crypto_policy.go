package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/openclaw/crabbox/internal/prefixbuffer"
)

// SSHKEXPolicy is a login-scoped request, never an acquisition preference or
// persisted lease property. Its zero value preserves the owning provider's defaults.
type SSHKEXPolicy string

const (
	SSHKEXProviderDefault SSHKEXPolicy = ""
	SSHKEXHybridRequired  SSHKEXPolicy = "hybrid-required"
	SSHKEXClassicalOnly   SSHKEXPolicy = "classical-only"
	sshKEXPolicyRevision               = "ssh-kex-policy-v1"
)

func ParseSSHKEXPolicy(value string) (SSHKEXPolicy, error) {
	switch value {
	case "", "provider-default":
		return SSHKEXProviderDefault, nil
	case string(SSHKEXHybridRequired):
		return SSHKEXHybridRequired, nil
	case string(SSHKEXClassicalOnly):
		return SSHKEXClassicalOnly, nil
	default:
		return "", Exit(2, "invalid SSH KEX policy; expected provider-default, hybrid-required, or classical-only")
	}
}

// SSHKEXPolicyError contains only public policy/implementation identifiers and
// a locally authored reason. It never includes provider or SSH diagnostics.
type SSHKEXPolicyError struct {
	Policy         SSHKEXPolicy
	Implementation string
	Reason         string
}

func (e *SSHKEXPolicyError) Error() string {
	policy := string(e.Policy)
	if e.Policy == SSHKEXProviderDefault {
		policy = "provider-default"
	} else if e.Policy != SSHKEXHybridRequired && e.Policy != SSHKEXClassicalOnly {
		policy = "invalid"
	}
	return fmt.Sprintf("SSH KEX policy %s is unavailable for %s: %s; no weaker retry was attempted", policy, e.Implementation, e.Reason)
}

func unsupportedSSHKEX(policy SSHKEXPolicy, reason string) error {
	return &SSHKEXPolicyError{Policy: policy, Implementation: "external OpenSSH", Reason: reason}
}

func (p SSHKEXPolicy) algorithm() (string, error) {
	switch p {
	case SSHKEXProviderDefault:
		return "", nil
	case SSHKEXHybridRequired:
		return "mlkem768x25519-sha256", nil
	case SSHKEXClassicalOnly:
		return "curve25519-sha256", nil
	default:
		return "", unsupportedSSHKEX(p, "invalid policy")
	}
}

// ValidateSSHLoginPolicyTarget is the non-executing, provider-neutral route
// check used by an adapter before Resolve. It does not create host trust.
func ValidateSSHLoginPolicyTarget(target SSHTarget, policy SSHKEXPolicy) error {
	if _, err := policy.algorithm(); err != nil {
		return err
	}
	if policy == SSHKEXProviderDefault {
		return nil
	}
	if target.TargetOS != targetLinux || (target.WindowsMode != "" && target.WindowsMode != "normal") ||
		target.PrepareConnection != nil || target.AuthSecret || target.DisableHostKeyChecking ||
		target.SSHConfigProxy || target.SSHConfigFile != "" || target.SSHConfigData != nil ||
		target.ProxyCommand != "" || target.SSHJump != nil || target.relayConfig != nil ||
		target.relayCoordinator != nil || target.providerNetworkTarget != nil {
		return unsupportedSSHKEX(policy, "the route is not an admitted direct Linux SSH login")
	}
	if strings.TrimSpace(target.Host) == "" || strings.TrimSpace(target.User) == "" {
		return unsupportedSSHKEX(policy, "host and user are required")
	}
	_, err := sshKEXKnownHostsFile(target, policy)
	return err
}

func sshKEXKnownHostsFile(target SSHTarget, policy SSHKEXPolicy) (string, error) {
	path, err := filepath.Abs(knownHostsFile(target))
	if err != nil || strings.ContainsAny(path, "\x00\r\n%$") {
		return "", unsupportedSSHKEX(policy, "the selected known_hosts path is not a literal local path")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		return "", unsupportedSSHKEX(policy, "the selected known_hosts must be an existing regular file not writable by group or others")
	}
	return path, nil
}

func bindSSHLoginPolicy(ctx context.Context, target *SSHTarget, policy SSHKEXPolicy) error {
	if err := ValidateSSHLoginPolicyTarget(*target, policy); err != nil {
		return err
	}
	if policy == SSHKEXProviderDefault {
		return nil
	}
	path, err := sshKEXKnownHostsFile(*target, policy)
	if err != nil {
		return err
	}
	executable, err := exec.LookPath(directSSHExecutable())
	if err != nil {
		return unsupportedSSHKEX(policy, "the SSH executable was not found")
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return unsupportedSSHKEX(policy, "the SSH executable path could not be fixed")
	}
	algorithm, _ := policy.algorithm()
	queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(queryCtx, executable, "-F", os.DevNull, "-Q", "kex")
	cmd.WaitDelay = sshCommandWaitDelay
	applyTargetChildEnvironment(cmd, *target)
	applyNativeSSHChildEnvironment(cmd)
	output := prefixbuffer.NewLimited(64 * 1024)
	cmd.Stdout, cmd.Stderr = &output, io.Discard
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return unsupportedSSHKEX(policy, "the bounded local capability query failed")
	}
	supported := false
	for _, name := range strings.Fields(output.String()) {
		if name == algorithm {
			supported = true
		}
	}
	if output.Exceeded() || !supported {
		return unsupportedSSHKEX(policy, "the selected executable does not advertise the required algorithm")
	}
	target.KEXPolicy, target.kexAdmittedPolicy, target.kexExecutable = policy, policy, executable
	target.KnownHostsFile = path
	target.NoControlMaster, target.ownerControlPersist = true, false
	target.ownerControlPath = ""
	return nil
}

func sshExecutableForTarget(target SSHTarget) string {
	if target.KEXPolicy != SSHKEXProviderDefault && target.kexExecutable != "" {
		return target.kexExecutable
	}
	return directSSHExecutable()
}

func validateBoundSSHKEXPolicy(target SSHTarget) error {
	if target.kexAdmittedPolicy != target.KEXPolicy {
		return unsupportedSSHKEX(target.kexAdmittedPolicy, "the admitted request policy changed")
	}
	if err := ValidateSSHLoginPolicyTarget(target, target.KEXPolicy); err != nil {
		return err
	}
	if target.KEXPolicy != SSHKEXProviderDefault && (target.kexAdmittedPolicy != target.KEXPolicy || !filepath.IsAbs(target.kexExecutable) ||
		!target.NoControlMaster || target.ownerControlPath != "" || target.ownerControlPersist) {
		return unsupportedSSHKEX(target.KEXPolicy, "the request lacks an admitted fresh executable/connection")
	}
	return nil
}

func sshKEXArgs(target SSHTarget) []string {
	if target.KEXPolicy == SSHKEXProviderDefault {
		return nil
	}
	algorithm, err := target.KEXPolicy.algorithm()
	if err != nil {
		// Low-level rendering must never turn malformed policy into defaults.
		algorithm = "crabbox-invalid-kex-policy"
	}
	return []string{"-F", os.DevNull, "-o", "KexAlgorithms=" + algorithm,
		"-o", "ProxyCommand=none", "-o", "ProxyJump=none"}
}

func sshKEXCommandError(target SSHTarget, err error) error {
	var policyErr *SSHKEXPolicyError
	if target.KEXPolicy == SSHKEXProviderDefault || exitCode(err) != 255 || errors.As(err, &policyErr) {
		return err
	}
	return errors.Join(unsupportedSSHKEX(target.KEXPolicy, "the OpenSSH connection failed; inspect its diagnostic before a deliberate classical-only compatibility invocation"), err)
}

// probeExplicitSSHLoginPolicy distinguishes connection availability from an
// authenticated policy/host failure. A failed SSH handshake ends this request;
// only a TCP connection failure may select the next already-advertised port.
func probeExplicitSSHLoginPolicy(ctx context.Context, target *SSHTarget, timeout time.Duration) error {
	var failures []error
	for _, port := range sshPortCandidates(target.Port, target.FallbackPorts) {
		probeCtx, cancel := context.WithTimeout(ctx, timeout)
		probe := *target
		probe.Port, probe.FallbackPorts = port, nil
		dialer := net.Dialer{Timeout: minDuration(timeout, 2*time.Second)}
		conn, err := dialer.DialContext(probeCtx, "tcp", net.JoinHostPort(probe.Host, probe.Port))
		if err == nil {
			_ = conn.Close()
			// This command is an idempotent admission probe, never user input.
			err = runWSLReadinessTransport(probeCtx, probe, "exit 0", "2", "1")
			cancel()
			if err != nil {
				if cause := context.Cause(ctx); cause != nil {
					return cause
				}
				var policyErr *SSHKEXPolicyError
				if errors.As(err, &policyErr) {
					return err
				}
				return errors.Join(unsupportedSSHKEX(target.KEXPolicy, "the selected peer rejected SSH negotiation, authentication, or host trust; a deliberate classical-only invocation is the compatibility option"), err)
			}
			target.recordPreparedEndpoint(port)
			return nil
		}
		cancel()
		failures = append(failures, err)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
	}
	return fmt.Errorf("SSH KEX policy %s: no advertised endpoint was reachable: %w", target.KEXPolicy, errors.Join(failures...))
}

// Explicit login owns its network selection so a generic readiness fallback
// cannot hide a policy or host-identity failure. Both candidate addresses keep
// the same admitted executable, credentials, trust store, and KEX request.
func resolveExplicitSSHLoginNetwork(ctx context.Context, cfg Config, server Server, target SSHTarget) (resolvedNetworkTarget, error) {
	if err := validateBoundSSHKEXPolicy(target); err != nil {
		return resolvedNetworkTarget{}, err
	}
	host := tailscaleTargetHost(serverTailscaleMetadata(server))
	if cfg.Network == NetworkTailscale && host == "" {
		if !isStaticProvider(cfg.Provider) && server.Provider != staticProvider {
			return resolvedNetworkTarget{}, Exit(5, "network=tailscale requested but lease %s has no tailnet address", blank(server.Labels["lease"], server.Name))
		}
		// Static hosts may already name their tailnet endpoint. Keep the
		// admitted route and require the same policy and host-trust probe.
		host = target.Host
	}
	target.NetworkKind = NetworkPublic
	if cfg.Network != NetworkPublic && host != "" {
		next := target
		next.Host = host
		next.NetworkKind = NetworkTailscale
		err := probeExplicitSSHLoginPolicy(ctx, &next, 6*time.Second)
		if err == nil {
			return resolvedNetworkTarget{Target: next, Network: NetworkTailscale}, nil
		}
		var policyErr *SSHKEXPolicyError
		if cfg.Network == NetworkTailscale || errors.As(err, &policyErr) || context.Cause(ctx) != nil {
			return resolvedNetworkTarget{}, err
		}
		if err := probeExplicitSSHLoginPolicy(ctx, &target, 4*time.Second); err != nil {
			return resolvedNetworkTarget{}, err
		}
		return resolvedNetworkTarget{Target: target, Network: NetworkPublic, FallbackReason: "tailscale_unreachable"}, nil
	}
	if err := probeExplicitSSHLoginPolicy(ctx, &target, 4*time.Second); err != nil {
		return resolvedNetworkTarget{}, err
	}
	return resolvedNetworkTarget{Target: target, Network: NetworkPublic}, nil
}

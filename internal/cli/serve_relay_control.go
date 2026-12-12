package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

type serveRelayControlsKey struct{}
type serveRelayControlBypassKey struct{}

type serveRelayControl struct {
	leaseID string
	proxy   string
	path    string
	close   func() error
}

// An invocation owns these masters. A relay has an outer session and separate
// workload and owner connections; a direct one-shot route needs only one master.
type serveRelayControls struct {
	mu      sync.Mutex
	entries map[[32]byte]serveRelayControl
	retired map[string]bool
	closed  bool
}

func prepareOneShotRunControl(ctx context.Context, target SSHTarget, connectTimeout, attempts string) (SSHTarget, error) {
	controls := serveRelayControlsFromContext(ctx)
	if controls == nil || !target.oneShotRunSSH || target.ownerControlPath != "" || usesServeRelay(target) ||
		ctx.Value(serveRelayControlBypassKey{}) == true || !reusableLeaseSSHControl(target) ||
		target.Key == "" || target.HostKeyAlias == "" || target.SSHHostKey == "" ||
		target.preparedEndpoint != net.JoinHostPort(target.Host, target.Port) {
		return target, nil
	}
	route := nativeRuntimeRouteKey(target)
	key := sha256.Sum256(append([]byte("one-shot\x00"), route[:]...))
	controls.mu.Lock()
	defer controls.mu.Unlock()
	if controls.closed {
		return target, fmt.Errorf("SSH invocation has closed its one-shot connection")
	}
	if entry, ok := controls.entries[key]; ok {
		target.ownerControlPath = entry.path
		return target, nil
	}
	prepared, closeMaster, err := startSSHControlMaster(ctx, target, connectTimeout, attempts)
	if err != nil {
		return target, err
	}
	if controls.entries == nil {
		controls.entries = make(map[[32]byte]serveRelayControl)
	}
	// Direct one-shot masters can serve local cleanup while release is pending.
	// Join them at invocation exit, not during the relay's pre-release fence.
	controls.entries[key] = serveRelayControl{path: prepared.ownerControlPath, close: closeMaster}
	return prepared, nil
}

func serveRelayControlsFromContext(ctx context.Context) *serveRelayControls {
	controls, _ := ctx.Value(serveRelayControlsKey{}).(*serveRelayControls)
	return controls
}

func serveRelayControlKey(target SSHTarget) [32]byte {
	return sha256.Sum256([]byte(strings.Join([]string{
		target.Host, target.User, target.Port, target.Key, target.SSHHostKey,
		target.KnownHostsFile, target.HostKeyAlias, target.ProxyCommand,
		target.SSHJump.HostKey, target.ChildEnv[serveRelayAuthEnv],
	}, "\x00")))
}

func prepareServeRelayControl(ctx context.Context, target SSHTarget) (SSHTarget, error) {
	controls := serveRelayControlsFromContext(ctx)
	if controls == nil || !usesServeRelay(target) || runtime.GOOS == "windows" ||
		ctx.Value(serveRelayControlBypassKey{}) == true || target.ownerControlPath != "" {
		return target, nil
	}
	if target.DisableHostKeyChecking || target.Key == "" || target.KnownHostsFile == "" ||
		target.SSHHostKey == "" || target.SSHJump.HostKeyAlias == "" || !IsCanonicalLeaseID(target.Host) {
		return target, fmt.Errorf("serve relay reuse requires pinned lease and front-door identities")
	}
	key := serveRelayControlKey(target)
	controls.mu.Lock()
	defer controls.mu.Unlock()
	if controls.closed || controls.retired[target.Host] {
		return target, fmt.Errorf("serve relay invocation has closed the lease connection")
	}
	if entry, ok := controls.entries[key]; ok {
		target.ProxyCommand, target.ownerControlPath = entry.proxy, entry.path
		return target, nil
	}
	proxy, err := prepareServeRelayProxy(&target)
	if err != nil {
		return target, err
	}
	jump := target.SSHJump
	outer := SSHTarget{
		Host: jump.Host, Port: strconv.Itoa(jump.Port), User: "crabbox",
		Key: target.Key, KnownHostsFile: target.KnownHostsFile,
		SSHHostKey: jump.HostKey, HostKeyAlias: jump.HostKeyAlias,
		FallbackPorts: []string{}, ProxyCommand: proxy,
		ChildEnv: target.ChildEnv, ChildEnvDenylist: target.ChildEnvDenylist,
		DiagnosticSecrets: target.DiagnosticSecrets,
	}
	outer, closeOuter, err := startSSHControlMaster(ctx, outer, "60", "1")
	if err != nil {
		return target, err
	}
	if outer.ownerControlPath == "" {
		return target, errors.Join(fmt.Errorf("serve relay front-door master did not start"), closeOuter())
	}
	proxy, err = sshJumpProxyCommand(&target, outer.ownerControlPath)
	if err != nil {
		return target, errors.Join(err, closeOuter())
	}
	target.ProxyCommand = proxy
	inner, closeInner, err := startSSHControlMaster(ctx, target, "60", "1")
	if err != nil {
		return target, errors.Join(err, closeOuter())
	}
	if inner.ownerControlPath == "" {
		return target, errors.Join(fmt.Errorf("serve relay lease master did not start"), closeInner(), closeOuter())
	}
	if controls.entries == nil {
		controls.entries = make(map[[32]byte]serveRelayControl)
	}
	controls.entries[key] = serveRelayControl{
		leaseID: target.Host, proxy: proxy, path: inner.ownerControlPath,
		close: func() error { return errors.Join(closeInner(), closeOuter()) },
	}
	target.ownerControlPath = inner.ownerControlPath
	return target, nil
}

func (c *serveRelayControls) closeLease(leaseID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if leaseID == "" {
		c.closed = true
	} else {
		if c.retired == nil {
			c.retired = make(map[string]bool)
		}
		c.retired[leaseID] = true
	}
	var err error
	for key, entry := range c.entries {
		if leaseID == "" || entry.leaseID == leaseID {
			err = errors.Join(err, entry.close())
			delete(c.entries, key)
		}
	}
	return err
}

func closeServeRelayControls(ctx context.Context, leaseID string) error {
	if controls := serveRelayControlsFromContext(ctx); controls != nil {
		return controls.closeLease(leaseID)
	}
	return nil
}

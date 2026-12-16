package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A supervising parent can run `crabbox __ssh-transport-owner` outside the
// process tree it waits on and export its socket path in this variable. Lease
// masters are then created only by that owner, so a persistent master never
// becomes a descendant of the supervised CLI.
const sshTransportOwnerEnv = "CRABBOX_SSH_TRANSPORT_OWNER"

const (
	sshTransportOwnerLaunchLimit  = 2 * time.Minute
	sshTransportOwnerMessageLimit = 64 << 10
)

// sshTransportOwnerRequest carries only lease transport scope. The owner
// rebuilds the OpenSSH invocation itself; it never runs requester argv.
type sshTransportOwnerRequest struct {
	OwnerControl bool `json:"ownerControl,omitempty"`
	// Static requests select the host the owner admitted from its own
	// configuration; ControlPath must equal that target's shared socket.
	Static                 bool     `json:"static,omitempty"`
	ControlPath            string   `json:"controlPath,omitempty"`
	User                   string   `json:"user"`
	Host                   string   `json:"host"`
	Port                   string   `json:"port"`
	Key                    string   `json:"key,omitempty"`
	CertificateFile        string   `json:"certificateFile,omitempty"`
	KnownHostsFile         string   `json:"knownHostsFile,omitempty"`
	HostKeyAlias           string   `json:"hostKeyAlias,omitempty"`
	SSHHostKey             string   `json:"sshHostKey,omitempty"`
	DisableHostKeyChecking bool     `json:"disableHostKeyChecking,omitempty"`
	ChildEnvDenylist       []string `json:"childEnvDenylist,omitempty"`
}

type sshTransportOwnerResponse struct {
	Error string `json:"error,omitempty"`
}

// sshControlPersistence returns the multiplexing mode for a lease-owned socket.
// Under an external owner, clients only join existing masters; a missing master
// leaves the command on its own connection instead of daemonizing in this tree.
func sshControlPersistence() (master, persist string) {
	if os.Getenv(sshTransportOwnerEnv) != "" {
		return "no", "no"
	}
	return "auto", "10m"
}

func ensureOwnedSSHControlMaster(ctx context.Context, target SSHTarget) error {
	endpoint := os.Getenv(sshTransportOwnerEnv)
	if endpoint == "" || len(target.ChildEnv) != 0 {
		return nil
	}
	if target.ownerControlPath != "" {
		if !target.ownerControlPersist {
			return nil
		}
	} else if !reusableLeaseSSHControl(target) && !sharedSSHControl(target) {
		return nil
	}
	request := sshTransportOwnerRequest{
		OwnerControl: target.ownerControlPersist,
		User:         target.User, Host: target.Host, Port: target.Port,
		Key: target.Key, CertificateFile: target.CertificateFile, KnownHostsFile: target.KnownHostsFile,
		HostKeyAlias: target.HostKeyAlias, SSHHostKey: target.SSHHostKey,
		DisableHostKeyChecking: target.DisableHostKeyChecking, ChildEnvDenylist: target.ChildEnvDenylist,
	}
	if target.ownerControlPath == "" && !reusableLeaseSSHControl(target) {
		request = sshTransportOwnerRequest{Static: true, User: target.User, Host: target.Host, Port: target.Port, ControlPath: sshControlPath(target)}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", endpoint)
	if err != nil {
		return fmt.Errorf("SSH transport owner is unavailable: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	var response sshTransportOwnerResponse
	if err := json.NewEncoder(conn).Encode(request); err == nil {
		err = json.NewDecoder(io.LimitReader(conn, sshTransportOwnerMessageLimit)).Decode(&response)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("SSH transport owner did not answer: %w", err), context.Cause(ctx))
	}
	// A refused or failed master leaves this command on its own connection; the
	// command then reports the authoritative connection failure.
	return nil
}

func (a App) sshTransportOwner(ctx context.Context, args []string) error {
	if runtime.GOOS == "windows" {
		return Exit(2, "SSH transport owner requires Unix control sockets")
	}
	if err := os.Unsetenv(sshTransportOwnerEnv); err != nil {
		return err
	}
	stderr := a.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	static, err := admittedStaticSSHTarget(args, stderr)
	if err != nil {
		return err
	}
	// Darwin's Unix socket path limit is shorter than its default temp directory.
	dir, err := os.MkdirTemp("/tmp", "cbx-transport-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "owner"), Net: "unix"})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The parent keeps stdin open for exactly as long as it accepts requests.
	go func() {
		_, _ = io.Copy(io.Discard, a.input())
		cancel()
	}()
	context.AfterFunc(ctx, func() { _ = listener.Close() })
	stdout := a.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	if _, err := fmt.Fprintln(stdout, listener.Addr().String()); err != nil {
		return err
	}
	owner := &sshTransportOwner{locks: map[string]*sync.Mutex{}, stderr: stderr, static: static}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			owner.serve(ctx, conn)
		}()
	}
}

type sshTransportOwner struct {
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	stderr io.Writer
	static *SSHTarget
}

// admittedStaticSSHTarget applies the CLI's own configuration, provider and
// target flags, and static-host admission once, at startup. Flags come from the
// launching parent, never from a requester.
func admittedStaticSSHTarget(args []string, stderr io.Writer) (*SSHTarget, error) {
	defaults := defaultConfig()
	fs := newFlagSet("__ssh-transport-owner", stderr)
	provider := registerProviderSelectionFlag(fs, defaults, providerHelpAll())
	providerFlags := registerProviderFlags(fs, defaults)
	targetFlags := registerTargetFlags(fs, defaults)
	if err := parseFlags(fs, args); err != nil {
		return nil, err
	}
	if fs.NArg() != 0 {
		return nil, Exit(2, "usage: crabbox __ssh-transport-owner [provider and target flags]")
	}
	cfg, err := loadPortsConfig(fs, *provider, providerFlags, targetFlags, "")
	if err == nil && cfg.Provider != staticProvider {
		return nil, nil
	}
	if err == nil {
		err = validateProviderCredentialDestination(cfg)
	}
	var target SSHTarget
	if err == nil {
		_, target, _, err = staticLease(cfg)
	}
	if err != nil {
		if len(args) == 0 {
			// Lease routes do not depend on static configuration.
			return nil, nil
		}
		return nil, err
	}
	if !sharedSSHControl(target) || reusableLeaseSSHControl(target) || target.ProxyCommand != "" || target.SSHJump != nil {
		return nil, nil
	}
	return &target, nil
}

func (o *sshTransportOwner) serve(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var request sshTransportOwnerRequest
	if err := json.NewDecoder(io.LimitReader(conn, sshTransportOwnerMessageLimit)).Decode(&request); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(ctx, sshTransportOwnerLaunchLimit)
	defer cancel()
	// A requester that disconnects abandons its pending master launch.
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		cancel()
	}()
	var response sshTransportOwnerResponse
	if err := o.ensure(ctx, request, o.static); err != nil {
		response.Error = err.Error()
		o.mu.Lock()
		fmt.Fprintf(o.stderr, "crabbox: SSH transport owner: %s\n", response.Error)
		o.mu.Unlock()
	}
	_ = json.NewEncoder(conn).Encode(response)
}

func (o *sshTransportOwner) ensure(ctx context.Context, request sshTransportOwnerRequest, static *SSHTarget) error {
	target, err := request.target(static)
	if err != nil {
		return err
	}
	if err := ensureSSHControlDirectory(target); err != nil {
		return err
	}
	socketDirectory := sshControlDirectory(sshControlLeaseDirectory(target)) + string(filepath.Separator)
	if request.Static {
		socketDirectory = strings.TrimSuffix(sshControlPath(target), "%C")
	}
	// The owner runs without CRABBOX_SSH_TRANSPORT_OWNER, so these arguments
	// select the persistent lease master. A readiness-sized budget keeps a
	// booting host from doubling each client probe.
	args := append(sshBaseArgsWithOptions(target, "5", "1"), "--", target.User+"@"+target.Host)
	key := strings.Join(args, "\x00")
	o.mu.Lock()
	lock := o.locks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		o.locks[key] = lock
	}
	o.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	run := func(prefix ...string) (string, error) {
		cmd := exec.CommandContext(ctx, directSSHExecutable(), append(prefix, args...)...)
		cmd.Env = childEnvironmentWithout(os.Environ(), target.ChildEnvDenylist...)
		cmd.WaitDelay = sshCommandWaitDelay
		output := boundedSSHOutput{limit: 4096}
		cmd.Stdout, cmd.Stderr = &output, &output
		err := cmd.Run()
		return output.String(), err
	}
	// Resolve %C with the installed client so clients and cleanup share the socket.
	resolved, err := run("-G")
	path, ok := parseSSHTransportControlPath(resolved)
	if err != nil || !ok || !strings.HasPrefix(path, socketDirectory) {
		return errors.Join(errors.New("SSH transport owner could not resolve the lease control socket"), err)
	}
	if _, err := sshControlOperation(ctx, path, "check"); err == nil {
		return nil
	}
	// With ControlPersist, OpenSSH detaches the authenticated master and this
	// foreground process exits; the master keeps no descriptor from this owner.
	if diagnostic, err := run("-N"); err != nil {
		return fmt.Errorf("start lease SSH master: %w: %s", err, redactSSHTransportDiagnostic(target, strings.TrimSpace(diagnostic)))
	}
	if _, err := sshControlOperation(ctx, path, "check"); err != nil {
		return fmt.Errorf("lease SSH master did not remain available: %w", err)
	}
	return nil
}

func (r sshTransportOwnerRequest) target(static *SSHTarget) (SSHTarget, error) {
	invalid := func(name string) (SSHTarget, error) {
		return SSHTarget{}, fmt.Errorf("SSH transport owner refused %s", name)
	}
	if r.Static {
		// Only the owner's admitted target is launched; the request merely selects it.
		if static == nil || r.User != static.User || r.Host != static.Host ||
			r.Port != static.Port && !slices.Contains(static.FallbackPorts, r.Port) {
			return invalid("an unadmitted static host")
		}
		target := *static
		target.Port = r.Port
		if r.ControlPath != sshControlPath(target) {
			return invalid("a static host with different credentials")
		}
		return target, nil
	}
	unsafe := func(value string, allowSpace bool) bool {
		for _, char := range value {
			if char < 0x20 && !(allowSpace && char == ' ') || char == 0x7f || char == ' ' && !allowSpace {
				return true
			}
		}
		return false
	}
	for name, value := range map[string]string{"user": r.User, "host": r.Host} {
		if value == "" || strings.HasPrefix(value, "-") || strings.Contains(value, "@") || unsafe(value, false) {
			return invalid(name)
		}
	}
	if port, err := strconv.Atoi(r.Port); err != nil || port <= 0 || port > 65535 || strconv.Itoa(port) != r.Port {
		return invalid("port")
	}
	for name, value := range map[string]string{"key": r.Key, "certificate": r.CertificateFile, "known hosts": r.KnownHostsFile} {
		if value != "" && (!filepath.IsAbs(value) || unsafe(value, true)) {
			return invalid(name)
		}
	}
	if unsafe(r.HostKeyAlias, false) || unsafe(r.SSHHostKey, true) {
		return invalid("host trust")
	}
	for _, name := range r.ChildEnvDenylist {
		if !ValidShellEnvName(name) {
			return invalid("environment")
		}
	}
	// Only the lease's own key, and trust files inside that lease directory,
	// may own a persistent master.
	leaseDir := filepath.Dir(r.Key)
	key, err := TestboxKeyPath(filepath.Base(leaseDir))
	if err != nil || leaseDir != filepath.Dir(key) ||
		r.KnownHostsFile != "" && r.KnownHostsFile != filepath.Join(leaseDir, "known_hosts") ||
		r.CertificateFile != "" && filepath.Dir(r.CertificateFile) != leaseDir {
		return invalid("a non-lease transport")
	}
	target := SSHTarget{
		User: r.User, Host: r.Host, Port: r.Port, Key: r.Key, CertificateFile: r.CertificateFile,
		KnownHostsFile: r.KnownHostsFile, HostKeyAlias: r.HostKeyAlias, SSHHostKey: r.SSHHostKey,
		DisableHostKeyChecking: r.DisableHostKeyChecking, ChildEnvDenylist: r.ChildEnvDenylist,
	}
	if !reusableLeaseSSHControl(target) {
		return invalid("a non-lease transport")
	}
	if r.OwnerControl {
		target.ownerControlPath = workspaceOwnerControlPath(target)
		target.ownerControlPersist = true
	}
	return target, nil
}

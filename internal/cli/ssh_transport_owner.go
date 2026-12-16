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

// sshTransportOwnerRequest only selects a route the owner resolves itself. The
// owner derives credentials, trust, environment and any provider proxy command
// from its own configuration and admission; ControlPath must equal that
// resolution's socket identity.
type sshTransportOwnerRequest struct {
	LeaseID      string `json:"leaseId,omitempty"`
	Static       bool   `json:"static,omitempty"`
	OwnerControl bool   `json:"ownerControl,omitempty"`
	User         string `json:"user,omitempty"`
	Host         string `json:"host,omitempty"`
	Port         string `json:"port"`
	ControlPath  string `json:"controlPath"`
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

// sshTransportOwnerRequestFor selects the route whose persistent master this
// command would otherwise start itself.
func sshTransportOwnerRequestFor(target SSHTarget) (sshTransportOwnerRequest, bool) {
	var request sshTransportOwnerRequest
	leaseDir := sshControlLeaseDirectory(target)
	switch {
	case len(target.ChildEnv) != 0:
		return request, false
	case target.ownerControlPath != "":
		if !target.ownerControlPersist {
			return request, false
		}
		request = sshTransportOwnerRequest{LeaseID: filepath.Base(leaseDir), OwnerControl: true, ControlPath: target.ownerControlPath}
	case !sharedSSHControl(target):
		return request, false
	case leaseDir != "":
		request = sshTransportOwnerRequest{LeaseID: filepath.Base(leaseDir), ControlPath: sshControlPath(target)}
	default:
		request = sshTransportOwnerRequest{Static: true, User: target.User, Host: target.Host, ControlPath: sshControlPath(target)}
	}
	request.Port = target.Port
	return request, true
}

func ensureOwnedSSHControlMaster(ctx context.Context, target SSHTarget) error {
	endpoint := os.Getenv(sshTransportOwnerEnv)
	request, ok := sshTransportOwnerRequestFor(target)
	if endpoint == "" || !ok {
		return nil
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
	owner, err := newSSHTransportOwner(a, args, stderr)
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
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			cancel()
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
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	stderr  io.Writer
	static  *SSHTarget
	resolve func(context.Context, string) (SSHTarget, error)
	leases  map[string]SSHTarget
}

// newSSHTransportOwner parses the CLI's provider and target flags, given by the
// launching parent, once. Lease routes resolve through the same read-only
// lookup the CLI uses; a static host is admitted at startup.
func newSSHTransportOwner(a App, args []string, stderr io.Writer) (*sshTransportOwner, error) {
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
	var configMu sync.Mutex
	load := func(id string) (Config, error) {
		configMu.Lock()
		defer configMu.Unlock()
		return loadPortsConfig(fs, *provider, providerFlags, targetFlags, id)
	}
	owner := &sshTransportOwner{locks: map[string]*sync.Mutex{}, stderr: stderr, leases: map[string]SSHTarget{}}
	owner.resolve = func(ctx context.Context, id string) (SSHTarget, error) {
		cfg, err := load(id)
		if err != nil {
			return SSHTarget{}, err
		}
		// The CLI's read-only lookup, without its transport probe: the request
		// already names the endpoint, so resolving adds no connection.
		server, target, _, err := a.resolveLeaseTargetWithRequestConfig(ctx, &cfg, ResolveRequest{ID: id, NoLocalStateMutations: true})
		if err != nil {
			return SSHTarget{}, err
		}
		resolved, err := resolveSSHTargetNetwork(ctx, cfg, server, target, false)
		return resolved.Target, err
	}
	cfg, err := load("")
	if err == nil && cfg.Provider != staticProvider {
		return owner, nil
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
			return owner, nil
		}
		return nil, err
	}
	if sharedSSHControl(target) && !reusableLeaseSSHControl(target) && target.ProxyCommand == "" && target.SSHJump == nil {
		owner.static = &target
	}
	return owner, nil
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
	if err := o.ensure(ctx, request); err != nil {
		response.Error = err.Error()
		// Hosts the owner never admitted are expected; their commands keep their own connection.
		if !errors.Is(err, errSSHTransportOwnerUnadmitted) {
			o.mu.Lock()
			fmt.Fprintf(o.stderr, "crabbox: SSH transport owner: %s\n", response.Error)
			o.mu.Unlock()
		}
	}
	_ = json.NewEncoder(conn).Encode(response)
}

func (o *sshTransportOwner) ensure(ctx context.Context, request sshTransportOwnerRequest) error {
	target, err := o.target(ctx, request)
	if err != nil {
		return err
	}
	if err := prepareSSHConnection(ctx, target); err != nil {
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

var errSSHTransportOwnerUnadmitted = errors.New("SSH transport owner has not admitted this host")

func (o *sshTransportOwner) target(ctx context.Context, r sshTransportOwnerRequest) (SSHTarget, error) {
	selected := func(target SSHTarget) (SSHTarget, bool) {
		if r.Port != target.Port && !slices.Contains(target.FallbackPorts, r.Port) {
			return target, false
		}
		target.Port = r.Port
		if r.OwnerControl {
			target.ownerControlPath, target.ownerControlPersist = workspaceOwnerControlPath(target), true
			return target, r.ControlPath == target.ownerControlPath
		}
		return target, r.ControlPath == sshControlPath(target)
	}
	if r.Static {
		if o.static == nil || r.User != o.static.User || r.Host != o.static.Host {
			return SSHTarget{}, errSSHTransportOwnerUnadmitted
		}
		if target, ok := selected(*o.static); ok {
			return target, nil
		}
		return SSHTarget{}, errors.New("SSH transport owner refused a static host with different credentials")
	}
	key, err := TestboxKeyPath(r.LeaseID)
	if err != nil {
		return SSHTarget{}, errSSHTransportOwnerUnadmitted
	}
	o.mu.Lock()
	cached, ok := o.leases[r.LeaseID]
	o.mu.Unlock()
	if ok {
		if target, ok := selected(cached); ok {
			return target, nil
		}
	}
	// Resolve once per lease, and again only when the route changed.
	resolved, err := o.resolve(ctx, r.LeaseID)
	if err != nil {
		return SSHTarget{}, fmt.Errorf("resolve lease %s: %w", r.LeaseID, err)
	}
	if sshControlLeaseDirectory(resolved) != filepath.Dir(key) || !sharedSSHControl(resolved) || len(resolved.ChildEnv) != 0 {
		return SSHTarget{}, fmt.Errorf("lease %s does not use a lease-owned persistent route", r.LeaseID)
	}
	o.mu.Lock()
	o.leases[r.LeaseID] = resolved
	o.mu.Unlock()
	if target, ok := selected(resolved); ok {
		return target, nil
	}
	return SSHTarget{}, fmt.Errorf("lease %s resolved to a different SSH route than the requester", r.LeaseID)
}

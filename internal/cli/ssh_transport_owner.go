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
	"sync/atomic"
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

// A command waits this long for the owner before using its own connection.
var sshTransportOwnerAnswerLimit = 30 * time.Second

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

// After one unanswered request, later commands in this process stop asking.
var (
	sshTransportOwnerUnavailable sync.Once
	sshTransportOwnerSkipped     atomic.Bool
)

type sshTransportOwnerRefusal struct {
	err     error
	expires time.Time
}

// The owner answers once the master is available or the attempt has ended.
type sshTransportOwnerResponse struct{}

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
	case target.ownerControlPath != "":
		if !target.ownerControlPersist {
			return request, false
		}
		request = sshTransportOwnerRequest{LeaseID: filepath.Base(leaseDir), OwnerControl: true, ControlPath: target.ownerControlPath}
	case !sharedSSHControl(target):
		return request, false
	case leaseDir != "":
		request = sshTransportOwnerRequest{LeaseID: filepath.Base(leaseDir), ControlPath: sshControlPath(target)}
	case target.leaseID != "":
		request = sshTransportOwnerRequest{LeaseID: target.leaseID, ControlPath: sshControlPath(target)}
	default:
		request = sshTransportOwnerRequest{Static: true, User: target.User, ControlPath: sshControlPath(target)}
	}
	request.Host, request.Port = target.Host, target.Port
	return request, true
}

func ensureOwnedSSHControlMaster(ctx context.Context, target SSHTarget) error {
	endpoint := os.Getenv(sshTransportOwnerEnv)
	if endpoint == "" || sshTransportOwnerSkipped.Load() {
		return nil
	}
	request, ok := sshTransportOwnerRequestFor(target)
	if !ok {
		return nil
	}
	// Without an answer this command keeps its own non-persistent connection.
	unavailable := func(err error) error {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		sshTransportOwnerSkipped.Store(true)
		sshTransportOwnerUnavailable.Do(func() {
			fmt.Fprintf(os.Stderr, "crabbox: SSH transport owner is unavailable; connections are not shared: %v\n", err)
		})
		return nil
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", endpoint)
	if err != nil {
		return unavailable(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(sshTransportOwnerAnswerLimit))
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	var response sshTransportOwnerResponse
	if err = json.NewEncoder(conn).Encode(request); err == nil {
		err = json.NewDecoder(io.LimitReader(conn, sshTransportOwnerMessageLimit)).Decode(&response)
	}
	if err != nil {
		return unavailable(err)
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
	stdout := a.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	owner, err := newSSHTransportOwner(a, args, stdout, stderr)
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
	// refused briefly remembers requests that did not match a fresh resolution.
	refused map[sshTransportOwnerRequest]sshTransportOwnerRefusal
	paths   map[string]string
}

// newSSHTransportOwner parses the CLI's provider and target flags, given by the
// launching parent, once. Lease routes resolve through the same read-only
// lookup the CLI uses; a static host is admitted at startup.
func newSSHTransportOwner(a App, args []string, stdout, stderr io.Writer) (*sshTransportOwner, error) {
	defaults := defaultConfig()
	fs := newFlagSet("__ssh-transport-owner", stderr)
	fs.Usage = func() {
		// Help lists exactly the flags this parser accepts, for the launching parent.
		if slices.ContainsFunc(args, isHelpArg) {
			fs.SetOutput(stdout)
		}
		fmt.Fprintln(fs.Output(), "Usage: crabbox __ssh-transport-owner [provider and target flags]")
		fs.PrintDefaults()
	}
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
	if sharedSSHControl(target) && !reusableLeaseSSHControl(target) {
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
	// Hosts the owner never admitted are expected; their commands keep their own connection.
	if err := o.ensure(ctx, request); err != nil && !errors.Is(err, errSSHTransportOwnerUnadmitted) {
		o.mu.Lock()
		fmt.Fprintf(o.stderr, "crabbox: SSH transport owner: %v\n", err)
		o.mu.Unlock()
	}
	_ = json.NewEncoder(conn).Encode(sshTransportOwnerResponse{})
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
	socket := target.ownerControlPath
	if socket == "" {
		socket = sshControlPath(target)
	}
	socket = strings.TrimSuffix(socket, "%C")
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
	command := func(prefix string, output *boundedSSHOutput) *exec.Cmd {
		cmd := exec.CommandContext(ctx, directSSHExecutable(), append([]string{prefix}, args...)...)
		applyTargetChildEnvironment(cmd, target)
		cmd.WaitDelay = sshCommandWaitDelay
		cmd.Stdout, cmd.Stderr = output, output
		return cmd
	}
	// Resolve %C with the installed client so clients and cleanup share the socket.
	o.mu.Lock()
	path, ok := o.paths[key]
	o.mu.Unlock()
	if !ok {
		resolved := boundedSSHOutput{limit: 4096}
		err = command("-G", &resolved).Run()
		path, ok = parseSSHTransportControlPath(resolved.String())
		if err != nil || !ok || !strings.HasPrefix(path, socket) {
			return errors.Join(errors.New("SSH transport owner could not resolve the lease control socket"), err)
		}
		o.mu.Lock()
		if o.paths == nil {
			o.paths = map[string]string{}
		}
		o.paths[key] = path
		o.mu.Unlock()
	}
	if _, err := sshControlOperation(ctx, path, "check"); err == nil {
		return nil
	}
	// With ControlPersist, OpenSSH detaches the authenticated master and this
	// foreground process exits; the master keeps no descriptor from this owner.
	diagnostic := boundedSSHOutput{limit: 4096}
	launch := command("-N", &diagnostic)
	if err := launch.Start(); err != nil {
		return fmt.Errorf("start lease SSH master: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- launch.Wait() }()
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("start lease SSH master: %w: %s", err, redactSSHTransportDiagnostic(target, strings.TrimSpace(diagnostic.String())))
			}
			if _, err := sshControlOperation(ctx, path, "check"); err != nil {
				return fmt.Errorf("lease SSH master did not remain available: %w", err)
			}
			return nil
		case <-time.After(50 * time.Millisecond):
		}
		// A master another process published first leaves this launch in the
		// foreground without multiplexing; stop it and use that master. After
		// our own launch detaches, the check names its forked master instead,
		// which survives stopping the foreground client.
		if output, err := sshControlOperation(ctx, path, "check"); err == nil && output != fmt.Sprintf("Master running (pid=%d)", launch.Process.Pid) {
			_ = launch.Process.Kill()
			<-done
			return nil
		}
	}
}

var errSSHTransportOwnerUnadmitted = errors.New("SSH transport owner has not admitted this host")

func (o *sshTransportOwner) target(ctx context.Context, r sshTransportOwnerRequest) (SSHTarget, error) {
	selected := func(target SSHTarget) (SSHTarget, bool) {
		if r.Host != target.Host || r.Port != target.Port && !slices.Contains(target.FallbackPorts, r.Port) {
			return target, false
		}
		target.Port = r.Port
		if r.OwnerControl {
			// Owner control always uses the lease's private socket directory.
			if sshControlLeaseDirectory(target) == "" {
				return target, false
			}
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
	o.mu.Lock()
	remembered, refused := o.refused[r]
	o.mu.Unlock()
	if refused && time.Now().Before(remembered.expires) {
		return SSHTarget{}, remembered.err
	}
	// Resolve once per lease, and again only when the route changed.
	resolved, err := o.resolve(ctx, r.LeaseID)
	if err != nil {
		return SSHTarget{}, fmt.Errorf("resolve lease %s: %w", r.LeaseID, err)
	}
	// The resolution owns credentials; a lease directory, when present, must be this lease's.
	refusal := fmt.Errorf("lease %s does not use a shared persistent route", r.LeaseID)
	if leaseDir := sshControlLeaseDirectory(resolved); sharedSSHControl(resolved) && (leaseDir == "" || leaseDir == filepath.Dir(key)) {
		o.mu.Lock()
		o.leases[r.LeaseID] = resolved
		o.mu.Unlock()
		if target, ok := selected(resolved); ok {
			return target, nil
		}
		refusal = fmt.Errorf("lease %s resolved to a different SSH route than the requester", r.LeaseID)
	}
	o.mu.Lock()
	if o.refused == nil {
		o.refused = map[sshTransportOwnerRequest]sshTransportOwnerRefusal{}
	}
	o.refused[r] = sshTransportOwnerRefusal{refusal, time.Now().Add(time.Minute)}
	o.mu.Unlock()
	return SSHTarget{}, refusal
}

package hyperv

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

type backend struct {
	spec core.ProviderSpec
	cfg  core.Config
	rt   core.Runtime

	// Guest boot/readiness timing. crabbox waits for PowerShell Direct itself to
	// answer a trivial authenticated probe before the first real guest call,
	// because PS Direct blocks (rather than fast-failing) while the guest is
	// still booting. Each attempt is bounded by guestReadyProbeTimeout so a
	// blocked probe is killed and retried (proven not to corrupt the guest
	// session), and guestInvokeTimeout bounds each real guest call so a wedged
	// mid-session call cannot hang the provision forever. Overridable in tests.
	guestReadyProbeTimeout    time.Duration
	guestReadyBudget          time.Duration
	guestInvokeTimeout        time.Duration
	guestRetryBackoff         time.Duration
	sshReady                  func(context.Context, *core.SSHTarget, io.Writer, string, time.Duration) error
	resumeSSHProbeTimeout     time.Duration
	resumeIPStableWindow      time.Duration
	resumePollInterval        time.Duration
	waitWindowsVNC            func(context.Context, *core.SSHTarget, io.Writer, time.Duration) error
	waitWindowsDesktopSession func(context.Context, string, string, time.Duration) error
	waitWindowsSSHStable      func(context.Context, *core.SSHTarget, io.Writer, time.Duration) error
	ensureLeaseKey            func(core.Config, string) (string, string, error)
	runSSHOutput              func(context.Context, core.SSHTarget, string) (string, error)
	checkpointSSHBudget       time.Duration
	acquireBudget             time.Duration
	cleanupBudget             time.Duration
	hostCommandTimeout        time.Duration
	startVMTimeout            time.Duration
	now                       func() time.Time
	sleep                     func(context.Context, time.Duration) error
}

var hypervHostOS = runtime.GOOS

const (
	hypervMissingState           = -1
	hypervProvisioningClaimGrace = time.Hour
)

type hypervVM struct {
	Name  string `json:"Name"`
	State int    `json:"State"`
	ID    string `json:"Id,omitempty"`
}

// guestReadyBudget bounds the wait for the first PowerShell Direct login. A cold
// Windows differencing clone on a busy host took 6m21s to warm up in live proof,
// longer than the former fixed five minutes.
const guestReadyBudget = 10 * time.Minute

func newBackend(spec core.ProviderSpec, cfg core.Config, rt core.Runtime) core.Backend {
	applyDefaults(&cfg)
	b := &backend{
		spec:                   spec,
		cfg:                    cfg,
		rt:                     rt,
		guestReadyProbeTimeout: 45 * time.Second,
		guestReadyBudget:       guestReadyBudget,
		guestInvokeTimeout:     10 * time.Minute,
		guestRetryBackoff:      3 * time.Second,
		resumeSSHProbeTimeout:  10 * time.Second,
		resumeIPStableWindow:   5 * time.Second,
		resumePollInterval:     time.Second,
		sshReady:               core.WaitForSSHReady,
		ensureLeaseKey:         core.EnsureTestboxKeyForConfig,
		waitWindowsVNC:         core.WaitForManagedWindowsLoopbackVNC,
		runSSHOutput:           core.RunSSHOutput,
		acquireBudget:          25 * time.Minute,
		cleanupBudget:          2 * time.Minute,
		hostCommandTimeout:     45 * time.Second,
		startVMTimeout:         5 * time.Minute,
		now:                    time.Now,
		sleep:                  shared.SleepContext,
	}
	b.waitWindowsDesktopSession = b.waitForWindowsDesktopSession
	b.waitWindowsSSHStable = b.waitForWindowsSSHStable
	return b
}

func applyDefaults(cfg *core.Config) {
	cfg.Provider = providerName
	if cfg.TargetOS == "" {
		cfg.TargetOS = targetWindows
	}
	if cfg.WindowsMode == "" {
		cfg.WindowsMode = core.WindowsModeNormal
	}
	cfg.SSHFallbackPorts = []string{}
	if cfg.HyperV.User == "" {
		if cfg.SSHUser != "" && cfg.SSHUser != "crabbox" {
			cfg.HyperV.User = cfg.SSHUser
		} else {
			cfg.HyperV.User = "crabbox"
		}
	}
	defaultRoot := `C:\crabbox`
	cfg.HyperV.WorkRoot = core.ResolveInheritedWorkRoot(cfg.HyperV.WorkRoot, cfg.WorkRoot, defaultRoot)
	if cfg.HyperV.CPUs == 0 {
		cfg.HyperV.CPUs = 4
	}
	if cfg.HyperV.Memory == 0 {
		cfg.HyperV.Memory = 8192
	}
	if cfg.HyperV.Switch == "" {
		cfg.HyperV.Switch = "Default Switch"
	}
	cfg.SSHUser = cfg.HyperV.User
	cfg.SSHPort = sshPort
	cfg.WorkRoot = cfg.HyperV.WorkRoot
}

func (b *backend) Spec() core.ProviderSpec { return b.spec }

func (b *backend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

func (b *backend) RebindResolvedLeaseTarget(target *core.LeaseTarget, leaseID string) error {
	return core.UseStoredTestboxKey(&target.SSH, leaseID)
}

func (b *backend) configForRun() core.Config {
	cfg := b.cfg
	applyDefaults(&cfg)
	return cfg
}

func (b *backend) Acquire(ctx context.Context, req core.AcquireRequest) (core.LeaseTarget, error) {
	ctx, cancel := context.WithTimeout(ctx, b.acquireBudget)
	defer cancel()
	if req.RequestedLeaseID != "" || req.RequestedCheckpointID != "" {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s does not support requested fixed lease or checkpoint IDs", providerName)
	}
	if req.CheckpointSource != nil {
		return b.ForkNativeCheckpoint(ctx, core.NativeCheckpointForkLifecycleRequest{
			Record:        *req.CheckpointSource,
			Repo:          req.Repo,
			Keep:          req.Keep,
			Reclaim:       req.Reclaim,
			RequestedSlug: req.RequestedSlug,
			OnAcquired:    req.OnAcquired,
		})
	}
	// Sizing applies only to creation; existing leases must remain recoverable.
	if b.cfg.HyperV.CPUs < 0 {
		return core.LeaseTarget{}, core.Exit(2, "hyperv.cpus must be zero or greater")
	}
	if b.cfg.HyperV.Memory < 0 {
		return core.LeaseTarget{}, core.Exit(2, "hyperv.memory must be zero or greater")
	}
	if _, ok := shared.MiBToBytes(int64(b.cfg.HyperV.Memory)); !ok {
		return core.LeaseTarget{}, core.Exit(2, "hyperv.memory exceeds the supported byte range")
	}
	if b.configForRun().TargetOS != targetWindows {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s supports target=windows only", providerName)
	}
	return b.acquireWindows(ctx, req)
}

func (b *backend) acquireWindows(ctx context.Context, req core.AcquireRequest) (core.LeaseTarget, error) {
	if hypervHostOS != "windows" {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s requires a Windows host with Hyper-V enabled", providerName)
	}
	cfg := b.configForRun()
	cfg = windowsCapabilityConfig(cfg, req.Options)
	if cfg.HyperV.Image == "" {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s requires --hyperv-image (path to a Windows VHDX template with a known administrator password; the provider installs OpenSSH if missing)", providerName)
	}
	if strings.HasSuffix(strings.ToLower(cfg.HyperV.Image), ".iso") {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s does not support ISO images; provide a Windows VHDX template with a reachable administrator account", providerName)
	}
	if strings.TrimSpace(cfg.HyperV.GuestPassword) == "" {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s requires an explicit CRABBOX_HYPERV_GUEST_PASSWORD or hyperv.guestPassword in trusted user config", providerName)
	}
	if cfg.HyperV.InitPassword {
		// Both values land inside a double-quoted cmd.exe RunOnce command at
		// first boot: a double quote would break out of the quoting and a
		// percent sign would expand as a cmd variable, so reject either in
		// either value rather than emitting a command that does something
		// other than what was configured.
		if strings.ContainsAny(cfg.HyperV.GuestPassword, `"%`) {
			return core.LeaseTarget{}, core.Exit(2, "provider=%s --hyperv-init-password sets the password through cmd.exe, which cannot carry double quotes or percent signs; choose a different CRABBOX_HYPERV_GUEST_PASSWORD", providerName)
		}
		if strings.ContainsAny(cfg.HyperV.User, `"%`) {
			return core.LeaseTarget{}, core.Exit(2, "provider=%s --hyperv-init-password sets the password through cmd.exe, which cannot carry double quotes or percent signs in the user name; choose a different --hyperv-user", providerName)
		}
	}
	if !validHyperVSSHUser(cfg.HyperV.User) {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s --hyperv-user must be a local account name containing only letters, digits, dot, underscore, or hyphen", providerName)
	}
	if strings.TrimSpace(req.Repo.Root) == "" {
		return core.LeaseTarget{}, core.Exit(2, "provider=%s requires a repository root so the VM claim can be persisted before bootstrap", providerName)
	}
	storage, err := b.storageForCreate(ctx, cfg)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	leaseID := core.NewLeaseID()
	instances, err := b.listInstances(ctx)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	claims, err := providerClaims()
	if err != nil {
		return core.LeaseTarget{}, err
	}
	servers := make([]core.Server, 0, len(instances))
	for _, inst := range instances {
		servers = append(servers, b.serverFromInstance(inst, claims[inst.Name], cfg))
	}
	slug, err := core.AllocateDirectLeaseSlug(leaseID, req.RequestedSlug, servers)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	keyPath, publicKey, err := core.EnsureTestboxKeyForConfigContext(ctx, cfg, leaseID)
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), b.cleanupBudget)
		defer cancel()
		return core.LeaseTarget{}, errors.Join(err, core.RemoveStoredTestboxConnectionArtifactsContext(cleanupCtx, leaseID))
	}
	cleanupKey := true
	defer func() {
		if cleanupKey {
			core.RemoveStoredTestboxKey(leaseID)
		}
	}()
	cfg.SSHKey = keyPath
	name := core.LeaseProviderName(leaseID, slug)
	labels := provisionalWindowsCapabilityLabels(cfg, leaseID, slug, req.Keep, time.Now().UTC())
	labels["instance"] = name
	labels["image"] = cfg.HyperV.Image
	labels["ssh_user"] = cfg.HyperV.User
	labels["ssh_port"] = sshPort
	labels["work_root"] = cfg.HyperV.WorkRoot
	labels["state"] = "provisioning"
	storage.recordLabels(labels)
	claim := core.LeaseClaim{LeaseID: leaseID, Slug: slug, Provider: providerName, ProviderScope: instanceScope(name), Labels: labels}
	fmt.Fprintf(b.rt.Stderr, "provisioning provider=%s lease=%s slug=%s image=%s cpus=%d memory=%dMB switch=%s keep=%v vhd_dir=%s vm_dir=%s\n",
		providerName, leaseID, slug, cfg.HyperV.Image, cfg.HyperV.CPUs, cfg.HyperV.Memory, cfg.HyperV.Switch, req.Keep, storage.vhdDir, storage.vmDir)

	provisional := core.LeaseTarget{
		Server:  b.serverFromInstance(hypervVM{Name: name, State: 2}, claim, cfg),
		LeaseID: leaseID,
	}
	if err := persistLease(leaseID, slug, name, cfg, req, &provisional); err != nil {
		return core.LeaseTarget{}, fmt.Errorf("persist hyperv lease before bootstrap: %w", err)
	}
	claim, _, _ = core.ServerLeaseClaimSnapshot(provisional.Server)
	cleanupKey = false
	if err := b.createVM(ctx, cfg, name, storage); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), b.cleanupBudget)
		defer cancel()
		cleanupErr := b.removeVM(cleanupCtx, name, storage)
		if cleanupErr == nil {
			pruneLeaseState(leaseID)
		}
		return core.LeaseTarget{}, errors.Join(err, cleanupErr)
	}
	cleanupFailedLease := func() error {
		if req.Keep {
			return nil
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), b.cleanupBudget)
		defer cancel()
		if err := b.removeVM(cleanupCtx, name, storage); err != nil {
			return fmt.Errorf("remove failed hyperv lease %s: %w", leaseID, err)
		}
		core.RemoveLeaseClaim(leaseID)
		return core.RemoveStoredTestboxConnectionArtifactsContext(cleanupCtx, leaseID)
	}
	created, err := b.queryVM(ctx, name)
	if err != nil {
		return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
	}
	vmID := created.ID

	if err := b.prepareWindowsGuestNetwork(ctx, cfg, name, publicKey); err != nil {
		return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
	}

	ip, err := b.waitForIP(ctx, name, 5*time.Minute)
	if err != nil {
		return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
	}

	if err := b.ensureOpenSSH(ctx, name, cfg.HyperV.User); err != nil {
		return core.LeaseTarget{}, errors.Join(fmt.Errorf("guest OpenSSH setup failed: %w", err), cleanupFailedLease())
	}

	if publicKey != "" {
		if retryErr := b.injectSSHKey(ctx, name, cfg.HyperV.User, publicKey); retryErr != nil {
			return core.LeaseTarget{}, errors.Join(fmt.Errorf("post-boot SSH key injection failed: %w", retryErr), cleanupFailedLease())
		}
	}
	if cfg.Desktop {
		desktopIP, err := b.setUpWindowsDesktop(ctx, cfg, name)
		if err != nil {
			return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
		}
		ip = desktopIP
	} else if err := b.ensureGit(ctx, name, cfg.HyperV.User); err != nil {
		return core.LeaseTarget{}, errors.Join(fmt.Errorf("guest git setup failed: %w", err), cleanupFailedLease())
	}
	// The shared native Windows ready check requires the Node/npm baseline, so
	// install the same pinned, verified baseline the generic Windows bootstrap uses.
	fmt.Fprintf(b.rt.Stderr, "installing guest Node.js baseline (verified download)...\n")
	if err := b.ensureNode(ctx, name, cfg.HyperV.User); err != nil {
		return core.LeaseTarget{}, errors.Join(fmt.Errorf("guest Node.js baseline setup failed: %w", err), cleanupFailedLease())
	}
	lease, err := b.prepareLease(ctx, cfg, hypervVM{Name: name, State: 2, ID: vmID}, ip, claim, true)
	if err != nil {
		return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
	}
	if err := b.finalizeWindowsCapabilities(ctx, cfg, name, &lease); err != nil {
		return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
	}
	if err := persistLease(leaseID, slug, name, cfg, req, &lease); err != nil {
		return core.LeaseTarget{}, errors.Join(err, cleanupFailedLease())
	}
	cleanupKey = false
	fmt.Fprintf(b.rt.Stderr, "provisioned lease=%s instance=%s state=ready\n", leaseID, name)
	return lease, nil
}

// setUpWindowsDesktop prepares the guest desktop. Bootstrap reboots the guest and
// DHCP may hand out a new address, so the IP is rediscovered afterward.
func (b *backend) setUpWindowsDesktop(ctx context.Context, cfg core.Config, name string) (string, error) {
	if err := b.ensureWindowsDesktopTerminal(ctx, name, cfg.HyperV.User); err != nil {
		return "", fmt.Errorf("guest desktop terminal setup failed: %w", err)
	}
	if err := b.bootstrapWindowsDesktop(ctx, name, cfg.HyperV.User); err != nil {
		return "", err
	}
	return b.waitForIP(ctx, name, 5*time.Minute)
}

func (b *backend) prepareWindowsGuestNetwork(ctx context.Context, cfg core.Config, vmName, publicKey string) error {
	fmt.Fprintf(b.rt.Stderr, "hyperv windows bootstrap vm=%s stage=powershell-direct state=waiting budget=%s\n", vmName, b.guestReadyBudget)
	if err := b.waitGuestReady(ctx, vmName, cfg.HyperV.User); err != nil {
		return fmt.Errorf("guest did not become reachable over PowerShell Direct: %w", err)
	}
	fmt.Fprintf(b.rt.Stderr, "hyperv windows bootstrap vm=%s stage=powershell-direct state=authenticated\n", vmName)
	if err := b.persistWindowsActionsRunnerCredential(ctx, vmName, cfg.HyperV.User); err != nil {
		return fmt.Errorf("guest Actions runner credential persistence failed: %w", err)
	}
	fmt.Fprintf(b.rt.Stderr, "hyperv windows bootstrap vm=%s stage=credential-escrow state=complete\n", vmName)
	if err := b.stageSSHKey(ctx, vmName, cfg.HyperV.User, publicKey); err != nil {
		return fmt.Errorf("pre-network SSH lockdown failed: %w", err)
	}
	fmt.Fprintf(b.rt.Stderr, "hyperv windows bootstrap vm=%s stage=ssh-lockdown state=complete\n", vmName)
	if err := b.connectVMNetwork(ctx, vmName, cfg.HyperV.Switch); err != nil {
		return err
	}
	fmt.Fprintf(b.rt.Stderr, "hyperv windows bootstrap vm=%s stage=network-connect state=complete\n", vmName)
	return nil
}

// persistLease records ownership before VM creation, then atomically updates
// the same claim with its SSH endpoint after bootstrap.
func persistLease(leaseID, slug, name string, cfg core.Config, req core.AcquireRequest, lease *core.LeaseTarget) error {
	expected, exists, _ := core.ServerLeaseClaimSnapshot(lease.Server)
	updated, err := core.ClaimLeaseTargetForRepoConfigScopeReplacingEndpointIfUnchanged(leaseID, slug, cfg, instanceScope(name), lease.Server, lease.SSH, req.Repo.Root, cfg.IdleTimeout, req.Reclaim, expected, exists)
	if err == nil {
		core.SetServerLeaseClaimSnapshot(&lease.Server, updated, true)
	}
	return err
}

// persistResolvedLease publishes a resolved lease's current endpoint for the
// repository. It updates the endpoint of the same VM rather than replacing the
// route, so per-lease state such as Actions workspace consent survives; the
// shared claim transform still clears it on reclaim, an owner change, or a
// changed resource identity. Resolve supplies the live Hyper-V Id, so a VM
// recreated under the same name is a changed identity.
func persistResolvedLease(leaseID, slug, name string, cfg core.Config, req core.ResolveRequest, lease *core.LeaseTarget) error {
	expected, exists, _ := core.ServerLeaseClaimSnapshot(lease.Server)
	updated, err := core.ClaimLeaseTargetForRepoConfigScopeIfUnchanged(leaseID, slug, cfg, instanceScope(name), lease.Server, lease.SSH, req.Repo.Root, cfg.IdleTimeout, req.Reclaim, expected, exists)
	if err == nil {
		core.SetServerLeaseClaimSnapshot(&lease.Server, updated, true)
	}
	return err
}

func (b *backend) Resolve(ctx context.Context, req core.ResolveRequest) (core.LeaseTarget, error) {
	cfg := b.configForRun()
	inst, claim, err := b.resolveInstance(ctx, req.ID)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	server := b.serverFromInstance(inst, claim, cfg)
	core.SetServerLeaseClaimSnapshot(&server, claim, claim.LeaseID != "")
	if req.ReleaseOnly {
		return core.LeaseTarget{Server: server, LeaseID: claim.LeaseID}, nil
	}
	if inst.State == hypervMissingState {
		return core.LeaseTarget{}, core.Exit(4, "hyperv VM %s from claim %s no longer exists; run `crabbox stop --provider hyperv %s` to prune local lease state", inst.Name, claim.LeaseID, claim.LeaseID)
	}
	if claim.LeaseID == "" {
		return core.LeaseTarget{}, core.Exit(4, "hyperv instance %q has no Crabbox lease claim; use `crabbox stop --provider hyperv %s` to delete it or warm a new lease", inst.Name, inst.Name)
	}
	observing := req.StatusOnly || req.NoLocalStateMutations
	if observing && (inst.State != 2 || !completedAcquisition(claim.Labels)) {
		return core.LeaseTarget{Server: server, LeaseID: claim.LeaseID}, nil
	}
	owned, err := exactHyperVClaimOwned(claim.LeaseID, inst.Name)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if !owned && req.StatusOnly && !req.ReadyProbe {
		return core.LeaseTarget{Server: server, LeaseID: claim.LeaseID}, nil
	}
	if !owned && (!req.Reclaim || observing) {
		return core.LeaseTarget{}, core.Exit(4, "hyperv lease %q has a legacy claim not bound to VM %q; adopt it with an explicit --reclaim reuse", claim.LeaseID, inst.Name)
	}
	if !owned && req.Repo.Root == "" {
		return core.LeaseTarget{}, core.Exit(2, "hyperv --reclaim requires repository context before binding VM %q", inst.Name)
	}
	if !observing && req.Repo.Root != "" && inst.ID == "" {
		return core.LeaseTarget{}, core.Exit(4, "hyperv VM %s did not report its Id; refusing to publish lease %s without verifying it is the same VM", inst.Name, claim.LeaseID)
	}
	ip := b.queryLiveIP(ctx, inst.Name)
	if ip == "" {
		ip = b.getIPFromClaim(claim)
	}
	if observing && ip == "" {
		return core.LeaseTarget{Server: server, LeaseID: claim.LeaseID}, nil
	}
	lease, err := b.prepareLease(ctx, cfg, inst, ip, claim, false)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	core.SetServerLeaseClaimSnapshot(&lease.Server, claim, true)
	if !observing && req.Repo.Root != "" {
		if err := persistResolvedLease(claim.LeaseID, claim.Slug, inst.Name, cfg, req, &lease); err != nil {
			return core.LeaseTarget{}, err
		}
	}
	return lease, nil
}

func (b *backend) List(ctx context.Context, _ core.ListRequest) ([]core.LeaseView, error) {
	cfg := b.configForRun()
	instances, err := b.listInstances(ctx)
	if err != nil {
		return nil, err
	}
	claims, err := providerClaims()
	if err != nil {
		return nil, err
	}
	return shared.LocalInstanceViews(instances, claims, cfg, func(inst hypervVM) string { return inst.Name }, b.serverFromInstance), nil
}

func (b *backend) Doctor(ctx context.Context, req core.DoctorRequest) (core.DoctorResult, error) {
	if hypervHostOS != "windows" {
		return core.DoctorResult{}, core.Exit(2, "provider=%s requires a Windows host", providerName)
	}
	script := `(Get-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V).State`
	result, err := b.powershell(ctx, script)
	if err != nil {
		return core.DoctorResult{}, shared.LocalCommandError("hyperv feature check", result, err)
	}
	state := strings.TrimSpace(result.Stdout)
	instances, err := b.listInstances(ctx)
	if err != nil {
		return core.DoctorResult{}, err
	}
	cfg := b.configForRun()
	probe := "unchecked"
	if req.ProbeSSH {
		probe = "requires_running_lease"
	}
	msg := fmt.Sprintf("hyperv=%s control_plane=local inventory=ready api=powershell mutation=false leases=%d image=%s ssh_probe=%s",
		firstLine(state), len(instances), cfg.HyperV.Image, probe)
	return core.DoctorResult{Provider: providerName, Message: msg}, nil
}

func (b *backend) ReleaseLease(ctx context.Context, req core.ReleaseLeaseRequest) error {
	ctx, cancel := context.WithTimeout(ctx, b.cleanupBudget)
	defer cancel()
	lease := req.Lease
	if lease.LeaseID == "" {
		lease.LeaseID = strings.TrimSpace(lease.Server.Labels["lease"])
	}
	name := strings.TrimSpace(shared.FirstNonBlank(lease.Server.CloudID, lease.Server.Labels["instance"]))
	if name == "" && lease.LeaseID != "" {
		inst, _, err := b.resolveInstance(ctx, lease.LeaseID)
		if err != nil {
			return err
		}
		name = inst.Name
	}
	if name == "" {
		return core.Exit(2, "provider=%s release requires a Hyper-V VM name", providerName)
	}
	claim, owned, err := exactHyperVClaimSnapshot(lease.LeaseID, name)
	if err != nil {
		return err
	}
	if !owned {
		return core.Exit(4, "hyperv lease %q has no exact local claim bound to VM %q; adopt it with an explicit --reclaim reuse before stop", strings.TrimSpace(lease.LeaseID), name)
	}
	storage, err := leaseStorage(claim.Labels)
	if err != nil {
		return err
	}
	cfg := b.configForRun()
	if user := strings.TrimSpace(lease.Server.Labels["ssh_user"]); user != "" {
		cfg.HyperV.User = user
		cfg.SSHUser = user
	}
	if workRoot := strings.TrimSpace(lease.Server.Labels["work_root"]); workRoot != "" {
		cfg.HyperV.WorkRoot = workRoot
		cfg.WorkRoot = workRoot
	}
	if err := b.runGuardedReleaseCleanup(ctx, req, cfg, lease, name, claim); err != nil {
		return err
	}
	if err := core.WithLeaseClaimUnchangedContext(ctx, claim.LeaseID, claim, func() error { return b.removeVM(ctx, name, storage) }); err != nil {
		return err
	}
	if lease.LeaseID != "" {
		pruneLeaseState(lease.LeaseID)
	}
	return nil
}

func (b *backend) runGuardedReleaseCleanup(ctx context.Context, req core.ReleaseLeaseRequest, cfg core.Config, lease core.LeaseTarget, name string, claim core.LeaseClaim) error {
	if req.GuardedRemoteCleanup == nil {
		return nil
	}
	vm, err := b.queryVM(ctx, name)
	if err != nil {
		return err
	}
	if vm.State != hypervStateRunning {
		return nil
	}
	// The remote cleanup uses the endpoint from the claim read at release
	// start; a replaced claim must not reach it.
	return core.WithLeaseClaimUnchangedContext(ctx, claim.LeaseID, claim, func() error {
		cleanupLease, prepareErr := b.prepareLease(ctx, cfg, vm, b.getIPFromClaim(claim), claim, false)
		if prepareErr != nil {
			fmt.Fprintf(b.rt.Stderr, "warning: skipping guarded remote cleanup for Hyper-V VM %s: %v\n", name, prepareErr)
			return nil
		}
		req.GuardedRemoteCleanup(ctx, cleanupLease)
		return nil
	})
}

func pruneLeaseState(leaseID string) {
	core.RemoveLeaseClaim(leaseID)
	core.RemoveStoredTestboxKey(leaseID)
}

func (b *backend) ReleaseLeaseMessage(lease core.LeaseTarget) string {
	return fmt.Sprintf("released lease=%s instance=%s", lease.LeaseID, core.Blank(shared.FirstNonBlank(lease.Server.CloudID, lease.Server.Labels["instance"]), "-"))
}

// cleanupBeforeClaimFence lets tests simulate a writer landing between the claim read and the fence.
var cleanupBeforeClaimFence func(core.LeaseClaim)

func (b *backend) Cleanup(ctx context.Context, req core.CleanupRequest) error {
	ctx, cancel := context.WithTimeout(ctx, b.cleanupBudget)
	defer cancel()
	cfg := b.configForRun()
	instances, err := b.listInstances(ctx)
	if errors.Is(err, errNotWindows) {
		fmt.Fprintf(b.rt.Stderr, "skip cleanup: %v\n", err)
		return nil
	}
	if err != nil {
		return err
	}
	claims, err := providerClaims()
	if err != nil {
		return err
	}
	live := map[string]struct{}{}
	now := time.Now().UTC()
	removed := 0
	for _, inst := range instances {
		claim := claims[inst.Name]
		if claim.LeaseID != "" {
			live[claim.LeaseID] = struct{}{}
		}
		server := b.serverFromInstance(inst, claim, cfg)
		shouldDelete, reason := shouldCleanup(server, claim, claim.LeaseID != "", now)
		if !shouldDelete {
			fmt.Fprintf(b.rt.Stderr, "skip instance name=%s reason=%s\n", inst.Name, reason)
			continue
		}
		owned, err := exactHyperVClaimOwned(claim.LeaseID, inst.Name)
		if err != nil {
			return err
		}
		if !owned {
			fmt.Fprintf(b.rt.Stderr, "skip instance name=%s reason=ownership: missing exact local claim\n", inst.Name)
			continue
		}
		storage, err := leaseStorage(claim.Labels)
		if err != nil {
			fmt.Fprintf(b.rt.Stderr, "skip instance name=%s reason=%v\n", inst.Name, err)
			continue
		}
		if req.DryRun {
			fmt.Fprintf(b.rt.Stdout, "would remove instance name=%s lease=%s reason=%s\n", inst.Name, core.Blank(claim.LeaseID, "-"), reason)
			continue
		}
		fmt.Fprintf(b.rt.Stdout, "remove instance name=%s lease=%s reason=%s\n", inst.Name, core.Blank(claim.LeaseID, "-"), reason)
		if claim.LeaseID != "" {
			// A concurrent checkpoint restore reservation rewrites the claim; abort instead of racing it.
			ran := false
			if cleanupBeforeClaimFence != nil {
				cleanupBeforeClaimFence(claim)
			}
			err := core.WithLeaseClaimUnchanged(claim.LeaseID, claim, func() error {
				ran = true
				return b.removeVM(ctx, inst.Name, storage)
			})
			if err != nil && !ran {
				fmt.Fprintf(b.rt.Stderr, "skip instance name=%s reason=claim changed during cleanup: %v\n", inst.Name, err)
				continue
			}
			if err != nil {
				return err
			}
		} else if err := b.removeVM(ctx, inst.Name, storage); err != nil {
			return err
		}
		if claim.LeaseID != "" {
			core.RemoveLeaseClaim(claim.LeaseID)
			core.RemoveStoredTestboxKey(claim.LeaseID)
		}
		removed++
	}
	claimsRemoved := 0
	for _, claim := range claims {
		if claim.LeaseID == "" {
			continue
		}
		if _, ok := live[claim.LeaseID]; ok {
			continue
		}
		if ready, reason := missingClaimCleanupReady(claim, now); !ready {
			fmt.Fprintf(b.rt.Stderr, "skip claim lease=%s slug=%s reason=%s\n", claim.LeaseID, core.Blank(claim.Slug, "-"), reason)
			continue
		}
		if req.DryRun {
			fmt.Fprintf(b.rt.Stdout, "would remove claim lease=%s slug=%s reason=missing instance\n", claim.LeaseID, core.Blank(claim.Slug, "-"))
			continue
		}
		name := instanceNameFromClaim(claim)
		var storage hypervStorage
		if name != "" {
			if storage, err = leaseStorage(claim.Labels); err != nil {
				fmt.Fprintf(b.rt.Stderr, "skip claim lease=%s slug=%s reason=%v\n", claim.LeaseID, core.Blank(claim.Slug, "-"), err)
				continue
			}
		}
		fmt.Fprintf(b.rt.Stdout, "remove claim lease=%s slug=%s reason=missing instance\n", claim.LeaseID, core.Blank(claim.Slug, "-"))
		if name != "" {
			if err := b.removeVMStorage(name, storage, nil); err != nil {
				return err
			}
		}
		pruneLeaseState(claim.LeaseID)
		claimsRemoved++
	}
	if !req.DryRun {
		fmt.Fprintf(b.rt.Stdout, "%s cleanup removed=%d claims_removed=%d checked=%d\n", providerName, removed, claimsRemoved, len(instances))
	}
	return nil
}

func completedAcquisition(labels map[string]string) bool {
	return (labels["state"] == "ready" || labels["state"] == "running") && labels["recovery"] == ""
}

func (b *backend) AuthorizeStatusTouchClaim(ctx context.Context, lease core.LeaseTarget, claim core.LeaseClaim) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := instanceNameFromClaim(claim)
	if name == "" || claim.Provider != providerName || claim.ProviderScope != instanceScope(name) || claim.CloudID != name || lease.LeaseID == "" || lease.LeaseID != claim.LeaseID || lease.Server.Provider != providerName || lease.Server.CloudID != name || lease.Server.Name != name || lease.Server.Labels["instance"] != name {
		return core.Exit(4, "hyperv lease %s touch identity does not match its claim", lease.LeaseID)
	}
	if !completedAcquisition(claim.Labels) || (lease.Server.Status != "ready" && lease.Server.Status != "running") {
		return core.Exit(4, "hyperv lease %s acquisition is incomplete or instance is inactive; refusing touch", lease.LeaseID)
	}
	return nil
}

func (b *backend) Touch(ctx context.Context, req core.TouchRequest) (core.Server, error) {
	if req.State != "" && req.State != "ready" && req.State != "running" {
		return core.Server{}, core.Exit(2, "hyperv touch cannot publish acquisition state %q", req.State)
	}
	updated, err := shared.CommitClaimTouch(ctx, req, shared.ClaimTouchPolicy{
		Provider:  providerName,
		Authorize: b.AuthorizeStatusTouchClaim,
		Prepare: func(claim core.LeaseClaim) (map[string]string, time.Time) {
			now := core.ClockNow(b.rt.Clock).UTC()
			return core.TouchDirectLeaseLabelsWithIdleTimeoutOverride(shared.ClaimLifecycleLabels(claim), b.configForRun(), req.State, now, req.IdleTimeoutOverride), now
		},
	})
	if err != nil {
		return core.Server{}, err
	}
	server := req.Lease.Server
	server.Labels = shared.CloneLabels(updated.Labels)
	server.Status = server.Labels["state"]
	core.SetServerLeaseClaimSnapshot(&server, updated, true)
	return server, nil
}

// createVM creates and starts a disconnected Hyper-V VM. Acquire configures
// guest SSH over PowerShell Direct before connecting the network adapter.
func (b *backend) createVM(ctx context.Context, cfg core.Config, name string, storage hypervStorage) error {
	memBytes, ok := shared.MiBToBytes(int64(cfg.HyperV.Memory))
	if !ok {
		return core.Exit(2, "hyperv.memory exceeds the supported byte range")
	}
	vhdDir := storage.vhdDir
	if err := os.MkdirAll(vhdDir, 0o755); err != nil {
		return core.Exit(2, "create VHD directory %s: %v", vhdDir, err)
	}
	vmDir := storage.vmDir
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		return core.Exit(2, "create VM directory %s: %v", vmDir, err)
	}
	vhdPath := filepath.Join(vhdDir, name+".vhdx")

	switchCheck := fmt.Sprintf(
		`if (-not (Get-VMSwitch -Name %s -ErrorAction SilentlyContinue)) { throw %s }`,
		core.PowerShellQuote(cfg.HyperV.Switch), core.PowerShellQuote("Hyper-V switch not found: "+cfg.HyperV.Switch),
	)
	result, err := b.powershell(ctx, switchCheck)
	if err != nil {
		return shared.LocalCommandError("switch validation", result, err)
	}

	// Back each lease with a differencing disk over the template instead of
	// copying the whole VHDX. Creating the child is near-instant and space-thin
	// (the lease only stores its own writes); the template stays read-only and is
	// shared across leases. The lease inherits the template's virtual size --
	// size the template to size the lease. On release only this child disk is
	// deleted; the template is left untouched.
	diffScript := fmt.Sprintf(
		`New-VHD -Path %s -ParentPath %s -Differencing -ErrorAction Stop | Out-Null`,
		core.PowerShellQuote(vhdPath), core.PowerShellQuote(cfg.HyperV.Image),
	)
	result, err = b.powershell(ctx, diffScript)
	if err != nil {
		os.Remove(vhdPath) //nolint:errcheck
		return shared.LocalCommandError("create differencing disk", result, err)
	}

	if cfg.HyperV.InitPassword {
		if err := b.injectInitPassword(ctx, vhdPath, cfg.HyperV.User); err != nil {
			os.Remove(vhdPath) //nolint:errcheck
			return err
		}
	}

	createScript := fmt.Sprintf(
		`New-VM -Name %s -MemoryStartupBytes %d -Generation 2 -VHDPath %s -Path %s`,
		core.PowerShellQuote(name), memBytes, core.PowerShellQuote(vhdPath), core.PowerShellQuote(vmDir),
	)
	result, err = b.powershell(ctx, createScript)
	if err != nil {
		os.Remove(vhdPath) //nolint:errcheck
		return shared.LocalCommandError("New-VM", result, err)
	}

	// Disable automatic checkpoints: client Hyper-V enables them by default, which
	// makes Start-VM create a <name>_<guid>.avhdx differencing disk and attach it
	// in place of the base VHDX. That defeats removeVM's disk cleanup (it matches
	// the base <name>.vhdx) and leaks a disk-sized file on release. Lease VMs are
	// ephemeral and have no use for checkpoints. The default automatic stop action,
	// Save, keeps a runtime-state file the size of each running VM's assigned memory
	// on the VM's drive; TurnOff avoids it (explicit pause still uses Save-VM).
	cpuScript := fmt.Sprintf(`Set-VM -Name %s -ProcessorCount %d -AutomaticCheckpointsEnabled $false -AutomaticStopAction TurnOff`, core.PowerShellQuote(name), cfg.HyperV.CPUs)
	result, err = b.powershell(ctx, cpuScript)
	if err != nil {
		return shared.LocalCommandError("Set-VM", result, err)
	}

	if cfg.HyperV.NestedVirtualization {
		vmName := core.PowerShellQuote(name)
		result, err = b.powershell(ctx, fmt.Sprintf(`Set-VMProcessor -VMName %s -ExposeVirtualizationExtensions $true -ErrorAction Stop`, vmName))
		if err != nil {
			return shared.LocalCommandError("enable Hyper-V nested virtualization (Set-VMProcessor)", result, err)
		}
		result, err = b.powershell(ctx, fmt.Sprintf(`Get-VMProcessor -VMName %s -ErrorAction Stop | Select-Object -ExpandProperty ExposeVirtualizationExtensions -ErrorAction Stop | ConvertTo-Json -Compress`, vmName))
		if err != nil {
			return shared.LocalCommandError("verify Hyper-V nested virtualization (Get-VMProcessor)", result, err)
		}
		if strings.TrimSpace(result.Stdout) != "true" {
			return fmt.Errorf("verify Hyper-V nested virtualization for VM %q: ExposeVirtualizationExtensions was not confirmed true", name)
		}
	}

	return b.startVM(ctx, name)
}

// startVM starts the VM with a budget that fits a loaded host: Start-VM can take
// longer than the generic host-command timeout when other VMs compete for memory,
// and a timed-out command can still have started the VM. A failed command is
// therefore reconciled against the VM's actual state before it is reported.
func (b *backend) startVM(ctx context.Context, name string) error {
	startCtx, cancel := context.WithTimeout(ctx, b.startVMTimeout)
	defer cancel()
	result, err := b.rt.Exec.Run(startCtx, core.LocalCommandRequest{
		Name: "powershell",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", fmt.Sprintf(`Start-VM -Name '%s' -ErrorAction Stop`, escapePSString(name))},
	})
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	settleCtx, settleCancel := context.WithTimeout(ctx, b.hostCommandTimeout)
	defer settleCancel()
	if vm, queryErr := b.queryVM(settleCtx, name); queryErr == nil && vm.State == hypervStateRunning {
		fmt.Fprintf(b.rt.Stderr, "Start-VM reported failure but VM %s is running; continuing\n", name)
		return nil
	}
	return shared.LocalCommandError("Start-VM", result, err)
}

func (b *backend) connectVMNetwork(ctx context.Context, name, switchName string) error {
	script := fmt.Sprintf(
		`Connect-VMNetworkAdapter -VMName %s -SwitchName %s`,
		core.PowerShellQuote(name), core.PowerShellQuote(switchName),
	)
	result, err := b.powershell(ctx, script)
	if err != nil {
		return shared.LocalCommandError("Connect-VMNetworkAdapter", result, err)
	}
	return nil
}

func (b *backend) guestPassword() string {
	return b.cfg.HyperV.GuestPassword
}

// injectInitPassword makes a password-less template (e.g. a stock Windows
// dev-environment VHDX, which auto-logs-on with no password set) usable:
// PowerShell Direct refuses empty credentials, so before first boot we mount
// the per-lease differencing disk, load its offline SOFTWARE hive, and write a
// RunOnce command that sets the guest account password at the template's
// auto-logon. Only the lease disk is modified -- the template stays untouched.
// The password reaches this host script via the _CRABBOX_GP env var, never on
// a command line; inside the guest it is visible to the guest itself (RunOnce
// value, then the net.exe command line at first logon), which the lease owns.
func (b *backend) injectInitPassword(ctx context.Context, vhdPath, user string) error {
	hiveName := hypervInitHiveName(vhdPath)
	script := fmt.Sprintf(
		`$ErrorActionPreference = 'Stop'; `+
			`$disk = Mount-VHD -Path %s -Passthru | Get-Disk; `+
			`try { `+
			`if ($disk.IsOffline) { Set-Disk -Number $disk.Number -IsOffline $false }; `+
			`$letters = ($disk | Get-Partition | Where-Object DriveLetter).DriveLetter; `+
			`$sys = $letters | Where-Object { Test-Path ("$_" + ':\Windows\System32\config\SOFTWARE') } | Select-Object -First 1; `+
			`if (-not $sys) { throw 'no Windows system volume found in template' }; `+
			`reg.exe load HKLM\%s ("$sys" + ':\Windows\System32\config\SOFTWARE') | Out-Null; `+
			`if ($LASTEXITCODE -ne 0) { throw 'loading the offline SOFTWARE hive failed' }; `+
			`try { `+
			`$runOnce = 'HKLM:\%s\Microsoft\Windows\CurrentVersion\RunOnce'; `+
			`if (-not (Test-Path $runOnce)) { New-Item -Path $runOnce -Force | Out-Null }; `+
			`New-ItemProperty -Path $runOnce -Name 'CrabboxInitPassword' -PropertyType String -Force -Value (%s + $env:_CRABBOX_GP + '" /y') | Out-Null `+
			`} finally { `+
			`[gc]::Collect(); [gc]::WaitForPendingFinalizers(); `+
			`reg.exe unload HKLM\%s | Out-Null `+
			`} `+
			`} finally { Dismount-VHD -Path %s }`,
		core.PowerShellQuote(vhdPath), hiveName, hiveName, core.PowerShellQuote(`cmd /c net user "`+user+`" "`), hiveName, core.PowerShellQuote(vhdPath),
	)
	env := append(os.Environ(), "_CRABBOX_GP="+b.guestPassword())
	result, err := b.powershellWithEnv(ctx, script, env)
	if err != nil {
		return shared.LocalCommandError("init-password injection", result, err)
	}
	return nil
}

func hypervInitHiveName(vhdPath string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(vhdPath))))
	return fmt.Sprintf("crabbox-init-%x", sum[:8])
}

// invokeGuestScript bounds a PowerShell Direct attempt so callers can retry it.
func (b *backend) invokeGuestScript(ctx context.Context, script string, env []string, perAttempt time.Duration) (core.LocalCommandResult, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, perAttempt)
	defer cancel()
	return b.powershellWithEnv(attemptCtx, script, env)
}

// waitGuestReady gates the first real guest call on authenticated PowerShell
// Direct readiness. Each probe is bounded because early boot calls can block.
func (b *backend) waitGuestReady(ctx context.Context, vmName, user string) error {
	return b.waitGuestReadyGuarded(ctx, vmName, user, nil)
}

// waitGuestReadyGuarded runs each bounded readiness probe through guard when one
// is set, so a caller can hold a claim fence around every authenticated attempt
// while the backoff between attempts runs outside it. A guard error stops the
// wait before the next attempt authenticates.
func (b *backend) waitGuestReadyGuarded(ctx context.Context, vmName, user string, guard func(probe func() error) error) error {
	script := fmt.Sprintf(
		`%sInvoke-Command -VMName '%s' -Credential $cred -ScriptBlock { $true } -ErrorAction Stop | Out-Null`,
		powershellCredentialPrelude(user), escapePSString(vmName),
	)
	env := append(os.Environ(), "_CRABBOX_GP="+b.guestPassword())
	// Include attempts and backoff in the overall boot budget.
	budgetCtx, cancel := context.WithTimeout(ctx, b.guestReadyBudget)
	defer cancel()
	// Preserve the legacy first probe on an already-canceled context; the probe
	// and inter-attempt delay still observe the original budget context.
	pollCtx := context.WithoutCancel(budgetCtx)
	var guardErr error
	result, err := shared.Poll(pollCtx, 0, b.guestRetryBackoff,
		func(_ context.Context, delay time.Duration) error { return b.sleep(budgetCtx, delay) },
		func(context.Context) (struct{}, error) {
			probe := func() error {
				result, err := b.invokeGuestScript(budgetCtx, script, env, b.guestReadyProbeTimeout)
				if err != nil {
					return shared.LocalCommandError("guest readiness probe", result, err)
				}
				return nil
			}
			if guard == nil {
				return struct{}{}, probe()
			}
			var probeErr error
			if err := guard(func() error { probeErr = probe(); return nil }); err != nil {
				guardErr = err
				return struct{}{}, err
			}
			return struct{}{}, probeErr
		},
		func(_ context.Context, _ struct{}, fetchErr error) (bool, error) {
			if fetchErr == nil {
				return true, nil
			}
			if guardErr != nil {
				return false, guardErr
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}, nil)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(context.Cause(budgetCtx), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		lastErr := result.Err
		if lastErr == nil {
			lastErr = budgetCtx.Err()
		}
		diagnostic := fmt.Errorf("guest %s did not accept PowerShell Direct within %s: %w", vmName, b.guestReadyBudget, lastErr)
		return shared.PollTerminationError(budgetCtx, err, diagnostic)
	}
	return err
}

// invokeInGuest runs a PowerShell script block inside the guest over PowerShell
// Direct with bounded retries. The guest password is passed through
// _CRABBOX_GP, never the command line.
func (b *backend) invokeInGuest(ctx context.Context, vmName, user, scriptBlock, label string) error {
	return b.invokeInGuestRetrying(ctx, vmName, user, scriptBlock, label, false)
}

// invokeInGuestWithPassword also hands the guest password to the script block
// as its first argument through the remoting argument list.
func (b *backend) invokeInGuestWithPassword(ctx context.Context, vmName, user, scriptBlock, label string) error {
	return b.invokeInGuestRetrying(ctx, vmName, user, scriptBlock, label, true)
}

func (b *backend) invokeInGuestRetrying(ctx context.Context, vmName, user, scriptBlock, label string, passGuestPassword bool) error {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * b.guestRetryBackoff):
			}
			fmt.Fprintf(b.rt.Stderr, "retrying %s (%d/5)...\n", label, attempt+1)
		}
		_, err := b.invokeInGuestCommandOnce(ctx, vmName, user, scriptBlock, label, passGuestPassword)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = err
	}
	return lastErr
}

func (b *backend) invokeInGuestWithPasswordOnce(ctx context.Context, vmName, user, scriptBlock, label string) (core.LocalCommandResult, error) {
	return b.invokeInGuestCommandOnce(ctx, vmName, user, scriptBlock, label, true)
}

func (b *backend) invokeInGuestCommandOnce(ctx context.Context, vmName, user, scriptBlock, label string, passGuestPassword bool) (core.LocalCommandResult, error) {
	return b.invokeInGuestCommandOnceWithTimeout(ctx, vmName, user, scriptBlock, label, passGuestPassword, b.guestInvokeTimeout)
}

func (b *backend) invokeInGuestCommandOnceWithTimeout(ctx context.Context, vmName, user, scriptBlock, label string, passGuestPassword bool, timeout time.Duration) (core.LocalCommandResult, error) {
	argumentList := ""
	if passGuestPassword {
		argumentList = " -ArgumentList $env:_CRABBOX_GP"
	}
	script := fmt.Sprintf(
		`%sInvoke-Command -VMName '%s' -Credential $cred%s -ScriptBlock { %s }`,
		powershellCredentialPrelude(user), escapePSString(vmName), argumentList, scriptBlock,
	)
	env := append(os.Environ(), "_CRABBOX_GP="+b.guestPassword())
	result, err := b.invokeGuestScript(ctx, script, env, timeout)
	if err != nil {
		return result, shared.LocalCommandError(label, result, err)
	}
	return result, nil
}

// Pinned Win32-OpenSSH payload used by Microsoft.OpenSSH.Preview. It runs as
// privileged guest code, so update the URL and SHA-256 together and never use a
// floating release. The upstream tag intentionally has no leading "v".
const (
	win32OpenSSHAMD64URL    = "https://github.com/PowerShell/Win32-OpenSSH/releases/download/10.0.0.0p2-Preview/OpenSSH-Win64-v10.0.0.0.msi"
	win32OpenSSHAMD64SHA256 = "ddec9c53864280759cf9f74791cefd387100e3946aa849a1c138a4ed1b96b7d9"
	win32OpenSSHARM64URL    = "https://github.com/PowerShell/Win32-OpenSSH/releases/download/10.0.0.0p2-Preview/OpenSSH-ARM64-v10.0.0.0.msi"
	win32OpenSSHARM64SHA256 = "7a17d0e22d004fb47ca4bfd8fef926fa305de4ebf70a6f3c7a29c39aabef0023"
)

// ensureOpenSSH reuses an existing service or installs the pinned, verified MSI
// without relying on Windows Update. The MSI may start sshd and add an allow
// rule, so stageSSHKey's pre-network block and the stop/manual steps below keep
// it closed until injectSSHKey installs the final key-only configuration.
func (b *backend) ensureOpenSSH(ctx context.Context, vmName, user string) error {
	// Win32_Processor.Architecture uses 9 for x64 and 12 for ARM64.
	scriptBlock := `$ErrorActionPreference='Stop'; ` +
		`if (-not (Get-Service -Name sshd -ErrorAction SilentlyContinue)) { ` +
		`[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12; ` +
		`$nativeArch=(Get-CimInstance Win32_Processor | Select-Object -First 1 -ExpandProperty Architecture); ` +
		`switch ([int]$nativeArch) { ` +
		`9 { $msiUri='` + win32OpenSSHAMD64URL + `'; $expectedHash='` + win32OpenSSHAMD64SHA256 + `' } ` +
		`12 { $msiUri='` + win32OpenSSHARM64URL + `'; $expectedHash='` + win32OpenSSHARM64SHA256 + `' } ` +
		`default { throw ('unsupported Windows architecture for OpenSSH: ' + $nativeArch) } }; ` +
		`$msi=Join-Path $env:TEMP 'crabbox-openssh.msi'; ` +
		`Invoke-WebRequest -UseBasicParsing -Uri $msiUri -OutFile $msi; ` +
		`$hash=(Get-FileHash -Path $msi -Algorithm SHA256).Hash; ` +
		`if ($hash -ne $expectedHash) { Remove-Item $msi -Force; throw ('OpenSSH SHA-256 mismatch: got ' + $hash) }; ` +
		`$proc=Start-Process msiexec.exe -ArgumentList @('/i', ('"'+$msi+'"'), '/qn', '/norestart') -Wait -PassThru; ` +
		`if ($proc.ExitCode -ne 0 -and $proc.ExitCode -ne 3010) { throw ('OpenSSH MSI install failed: exit ' + $proc.ExitCode) }; ` +
		`Remove-Item $msi -Force -ErrorAction SilentlyContinue; ` +
		`if (-not (Get-Service -Name sshd -ErrorAction SilentlyContinue)) { throw 'sshd service missing after OpenSSH MSI install' } }; ` +
		`Stop-Service -Name sshd -Force -ErrorAction SilentlyContinue; ` +
		`Set-Service -Name sshd -StartupType Manual; ` +
		`if (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue) { ` +
		`Disable-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' | Out-Null }`
	return b.invokeInGuest(ctx, vmName, user, scriptBlock, "OpenSSH install")
}

// MinGit release pinned for the guest git bootstrap. The download runs inside
// the guest and lands in Program Files + machine PATH, so it must not float
// with "latest": a changed release response or substituted archive would be
// privileged guest code execution. Update the URL and SHA-256 together; the
// hash is the official checksum from the git-for-windows release notes for
// this exact asset.
const (
	minGitURL    = "https://github.com/git-for-windows/git/releases/download/v2.54.0.windows.1/MinGit-2.54.0-64-bit.zip"
	minGitSHA256 = "04f937e1f0918b17b9be6f2294cb2bb66e96e1d9832d1c298e2de088a1d0e668"
)

// ensureGit installs git in the guest when it is absent, so a plain Windows
// template (only a known admin password) satisfies Crabbox's Windows readiness
// check, which requires git for sync -- mirroring how the Linux cloud-init path
// installs git. Idempotent: a no-op when git is already on PATH (so a template
// that pre-bakes git skips the per-lease download). Uses the pinned MinGit
// release above, SHA-256-verified before extraction; needs guest internet.
//
// MinGit must NOT be extracted to C:\Program Files\Git: MinGit's etc\gitconfig
// deliberately includes C:/Program Files/Git/etc/gitconfig (to inherit a full
// Git-for-Windows install's system config), so extracting it there makes the
// include self-referential and every git command fails with "exceeded maximum
// include depth". At C:\Program Files\MinGit the include points at a missing
// file, which git ignores.
func (b *backend) ensureGit(ctx context.Context, vmName, user string) error {
	scriptBlock := `$ErrorActionPreference='Stop'; ` +
		`if (Get-Command git -ErrorAction SilentlyContinue) { return }; ` +
		`[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12; ` +
		`$zip=Join-Path $env:TEMP 'crabbox-mingit.zip'; ` +
		`Invoke-WebRequest -UseBasicParsing -Uri '` + minGitURL + `' -OutFile $zip; ` +
		`$hash=(Get-FileHash -Path $zip -Algorithm SHA256).Hash; ` +
		`if ($hash -ne '` + minGitSHA256 + `') { Remove-Item $zip -Force; throw ('MinGit SHA-256 mismatch: got ' + $hash) }; ` +
		`$dst='C:\Program Files\MinGit'; ` +
		`Expand-Archive -Path $zip -DestinationPath $dst -Force; ` +
		`$cmd=Join-Path $dst 'cmd'; ` +
		`$p=[Environment]::GetEnvironmentVariable('PATH','Machine'); ` +
		`if ($p -notlike ('*'+$cmd+'*')) { [Environment]::SetEnvironmentVariable('PATH',($p+';'+$cmd),'Machine') }; ` +
		`Restart-Service sshd`
	return b.invokeInGuest(ctx, vmName, user, scriptBlock, "git install")
}

// ensureNode runs the shared Windows Node/npm baseline recipe (pinned version and
// SHA-256, verified before use) inside the guest.
func (b *backend) ensureNode(ctx context.Context, vmName, user string) error {
	return b.invokeInGuest(ctx, vmName, user, core.WindowsNodeBaselinePowerShell(), "node baseline install")
}

func sshAccessScript(user, publicKey string, activate bool) string {
	script := fmt.Sprintf(
		`$ErrorActionPreference='Stop'; `+
			`if (Get-Service -Name sshd -ErrorAction SilentlyContinue) { `+
			`Stop-Service -Name sshd -Force -ErrorAction SilentlyContinue; `+
			`Set-Service -Name sshd -StartupType Disabled }; `+
			`if (Get-NetFirewallRule -Name 'Crabbox-SSH-Quarantine' -ErrorAction SilentlyContinue) { `+
			`Enable-NetFirewallRule -Name 'Crabbox-SSH-Quarantine' | Out-Null `+
			`} else { `+
			`New-NetFirewallRule -Name 'Crabbox-SSH-Quarantine' -DisplayName 'Crabbox SSH quarantine' -Enabled True -Direction Inbound -Protocol TCP -Action Block -LocalPort 22 | Out-Null }; `+
			`if (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue) { `+
			`Disable-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' | Out-Null }; `+
			`$sshDir = Join-Path $env:USERPROFILE '.ssh'; `+
			`New-Item -ItemType Directory -Force -Path $sshDir | Out-Null; `+
			`$akPath = Join-Path $sshDir 'authorized_keys'; `+
			`Set-Content -Encoding ASCII -Path $akPath -Value %s; `+
			`$hostKeyDir = Join-Path $env:ProgramData 'ssh'; `+
			`New-Item -ItemType Directory -Force -Path $hostKeyDir | Out-Null; `+
			`$adminAK = Join-Path $env:ProgramData 'ssh\administrators_authorized_keys'; `+
			`Set-Content -Encoding ASCII -Path $adminAK -Value %s; `+
			`icacls.exe $adminAK /inheritance:r /grant '*S-1-5-18:F' '*S-1-5-32-544:F' | Out-Null; `+
			`if ($LASTEXITCODE -ne 0) { throw 'administrators_authorized_keys ACL update failed' }; `+
			`$sshdConfig = Join-Path $env:ProgramData 'ssh\sshd_config'; `+
			`$sshdLines = if (Test-Path $sshdConfig) { Get-Content $sshdConfig } else { @() }; `+
			`$globalLines = @(); `+
			`foreach ($line in $sshdLines) { `+
			`if ($line -match '^\s*Match\s+') { break }; `+
			`if ($line -match '^\s*(Port|ListenAddress|AddressFamily|HostKey|AuthenticationMethods|PasswordAuthentication|PubkeyAuthentication|KbdInteractiveAuthentication|AllowUsers|AllowGroups|DenyUsers|DenyGroups|AuthorizedKeysFile|AuthorizedKeysCommand|AuthorizedKeysCommandUser|TrustedUserCAKeys|AuthorizedPrincipalsFile|Include)\s+') { continue }; `+
			`$globalLines += $line }; `+
			`if (-not ($globalLines | Where-Object { $_ -match '^\s*Subsystem\s+sftp\s+' })) { $globalLines += 'Subsystem sftp sftp-server.exe' }; `+
			`$globalLines += 'Port 22'; `+
			`$globalLines += 'AddressFamily any'; `+
			`$globalLines += 'PubkeyAuthentication yes'; `+
			`$globalLines += 'PasswordAuthentication no'; `+
			`$globalLines += 'AuthenticationMethods publickey'; `+
			`$globalLines += 'AuthorizedKeysFile .ssh/authorized_keys'; `+
			`$globalLines += %s; `+
			`$globalLines += 'Match Group administrators'; `+
			`$globalLines += '       AuthorizedKeysFile __PROGRAMDATA__/ssh/administrators_authorized_keys'; `+
			`Set-Content -Encoding ASCII -Path $sshdConfig -Value ($globalLines -join [Environment]::NewLine); `,
		core.PowerShellQuote(publicKey), core.PowerShellQuote(publicKey), core.PowerShellQuote("AllowUsers "+strings.ToLower(user)),
	)
	if !activate {
		return script
	}
	return script +
		`$sshdExe = ((Get-CimInstance Win32_Service -Filter "Name='sshd'").PathName).Trim().Trim('"'); ` +
		`if (-not $sshdExe) { throw 'sshd service not found for OpenSSH tool path resolution' }; ` +
		`$sshBin = Split-Path -Parent $sshdExe; ` +
		`$sshKeygen = Join-Path $sshBin 'ssh-keygen.exe'; ` +
		`Get-ChildItem -Path $hostKeyDir -Filter 'ssh_host_*' -ErrorAction SilentlyContinue | Remove-Item -Force; ` +
		`& $sshKeygen -A; ` +
		`if ($LASTEXITCODE -ne 0) { throw 'SSH host key generation failed' }; ` +
		`$systemSID = [System.Security.Principal.SecurityIdentifier]::new('S-1-5-18'); ` +
		`$adminsSID = [System.Security.Principal.SecurityIdentifier]::new('S-1-5-32-544'); ` +
		`Get-ChildItem -Path $hostKeyDir -Filter 'ssh_host_*_key' | ForEach-Object { ` +
		`$hostKeyACL = New-Object System.Security.AccessControl.FileSecurity; ` +
		`$hostKeyACL.SetOwner($adminsSID); ` +
		`$hostKeyACL.SetAccessRuleProtection($true, $false); ` +
		`$hostKeyACL.AddAccessRule([System.Security.AccessControl.FileSystemAccessRule]::new($systemSID, [System.Security.AccessControl.FileSystemRights]::FullControl, [System.Security.AccessControl.AccessControlType]::Allow)); ` +
		`$hostKeyACL.AddAccessRule([System.Security.AccessControl.FileSystemAccessRule]::new($adminsSID, [System.Security.AccessControl.FileSystemRights]::FullControl, [System.Security.AccessControl.AccessControlType]::Allow)); ` +
		`Set-Acl -LiteralPath $_.FullName -AclObject $hostKeyACL }; ` +
		`& $sshdExe -t -f $sshdConfig; ` +
		`if ($LASTEXITCODE -ne 0) { throw 'sshd_config validation failed' }; ` +
		`Set-Service -Name sshd -StartupType Automatic; ` +
		`Start-Service sshd; ` +
		`if (Get-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -ErrorAction SilentlyContinue) { ` +
		`Enable-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' | Out-Null ` +
		`} else { ` +
		`New-NetFirewallRule -Name 'OpenSSH-Server-In-TCP' -DisplayName 'OpenSSH Server (sshd)' -Enabled True -Direction Inbound -Protocol TCP -Action Allow -LocalPort 22 | Out-Null }; ` +
		`Remove-NetFirewallRule -Name 'Crabbox-SSH-Quarantine' -ErrorAction Stop`
}

// stageSSHKey replaces template credentials while the VM is disconnected. The
// quarantine rule remains active across capability installation and any guest
// service restart until injectSSHKey completes.
func (b *backend) stageSSHKey(ctx context.Context, vmName, user, publicKey string) error {
	return b.invokeInGuest(ctx, vmName, user, sshAccessScript(user, publicKey, false), "pre-network SSH lockdown")
}

// injectSSHKey repeats the credential lockdown after OpenSSH installation,
// validates the final config, rotates host keys, starts sshd, and removes the
// firewall quarantine last.
func (b *backend) injectSSHKey(ctx context.Context, vmName, user, publicKey string) error {
	scriptBlock := sshAccessScript(user, publicKey, true)
	return b.invokeInGuest(ctx, vmName, user, scriptBlock, "SSH key injection")
}

func validHyperVSSHUser(user string) bool {
	user = strings.TrimSpace(user)
	if user == "" {
		return false
	}
	for _, r := range user {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		switch r {
		case '.', '_', '-':
			continue
		default:
			return false
		}
	}
	return true
}

// waitForIP polls Get-VMNetworkAdapter until an IPv4 address appears.
func (b *backend) waitForIP(ctx context.Context, name string, timeout time.Duration) (string, error) {
	deadline := b.now().Add(timeout)
	script := fmt.Sprintf(
		`Get-VMNetworkAdapter -VMName %s | Select-Object -ExpandProperty IPAddresses | ConvertTo-Json`,
		core.PowerShellQuote(name),
	)
	// The legacy observer always made its first read, even when the caller had
	// already been canceled. Keep cancellation on the read and sleep operations
	// while preventing Poll's preflight check from skipping that observation.
	pollCtx := context.WithoutCancel(ctx)
	result, err := shared.Poll(pollCtx, 0, 3*time.Second,
		func(_ context.Context, delay time.Duration) error { return b.sleep(ctx, delay) },
		func(context.Context) (string, error) {
			if !b.now().Before(deadline) {
				return "", core.Exit(5, "hyperv VM %s did not acquire an IP within %s", name, timeout)
			}
			result, err := b.powershell(ctx, script)
			if err != nil {
				return "", shared.LocalCommandError("Hyper-V IP discovery", result, err)
			}
			if strings.TrimSpace(result.Stdout) == "" || strings.TrimSpace(result.Stdout) == "null" {
				return "", nil
			}
			return parseFirstIPv4(result.Stdout), nil
		},
		func(_ context.Context, ip string, fetchErr error) (bool, error) {
			return ip != "", fetchErr
		}, nil)
	if err != nil && result.Err == nil && context.Cause(ctx) != nil && errors.Is(err, context.Cause(ctx)) {
		return "", ctx.Err()
	}
	return result.Value, err
}

var errNotWindows = fmt.Errorf("hyper-v inventory unavailable: host OS is %s (not windows)", hypervHostOS)

func (b *backend) listInstances(ctx context.Context) ([]hypervVM, error) {
	if hypervHostOS != "windows" {
		return nil, errNotWindows
	}
	script := `Get-VM | Where-Object { $_.Name -like 'crabbox-*' } | Select-Object Name, State, @{Name='Id';Expression={[string]$_.Id}} | ConvertTo-Json -Compress`
	result, err := b.powershell(ctx, script)
	if err != nil {
		return nil, shared.LocalCommandError("Get-VM list", result, err)
	}
	stdout := strings.TrimSpace(result.Stdout)
	if stdout == "" || stdout == "null" {
		return nil, nil
	}
	return parseVMList(stdout)
}

func (b *backend) resolveInstance(ctx context.Context, identifier string) (hypervVM, core.LeaseClaim, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return hypervVM{}, core.LeaseClaim{}, core.Exit(2, "provider=%s requires --id <lease-id-or-slug-or-instance>", providerName)
	}
	if claim, ok, err := core.ResolveLeaseClaimForProvider(identifier, providerName); err != nil {
		return hypervVM{}, core.LeaseClaim{}, err
	} else if ok {
		name := instanceNameFromClaim(claim)
		if name == "" {
			return hypervVM{}, core.LeaseClaim{}, core.Exit(4, "hyperv lease %s has no instance name in its claim", claim.LeaseID)
		}
		vm, queryErr := b.queryVM(ctx, name)
		if queryErr != nil {
			return hypervVM{}, claim, core.Exit(4, "hyperv VM %s from claim %s not reachable: %v", name, claim.LeaseID, queryErr)
		}
		return vm, claim, nil
	}
	instances, err := b.listInstances(ctx)
	if err != nil {
		return hypervVM{}, core.LeaseClaim{}, err
	}
	claims, err := providerClaims()
	if err != nil {
		return hypervVM{}, core.LeaseClaim{}, err
	}
	normalized := core.NormalizeLeaseSlug(identifier)
	for _, inst := range instances {
		claim := claims[inst.Name]
		if inst.Name == identifier || claim.LeaseID == identifier || (normalized != "" && core.NormalizeLeaseSlug(claim.Slug) == normalized) {
			return inst, claim, nil
		}
	}
	return hypervVM{}, core.LeaseClaim{}, core.Exit(4, "hyperv lease not found: %s", identifier)
}

func (b *backend) prepareLease(ctx context.Context, cfg core.Config, inst hypervVM, ip string, claim core.LeaseClaim, wait bool) (core.LeaseTarget, error) {
	server := b.serverFromInstance(inst, claim, cfg)
	if mode := strings.TrimSpace(server.Labels["windows_mode"]); mode != "" {
		cfg.WindowsMode = mode
	}
	if user := strings.TrimSpace(server.Labels["ssh_user"]); user != "" {
		cfg.HyperV.User = user
		cfg.SSHUser = user
	}
	if root := strings.TrimSpace(server.Labels["work_root"]); root != "" {
		cfg.HyperV.WorkRoot = root
		cfg.WorkRoot = root
	}
	if ip == "" {
		return core.LeaseTarget{}, core.Exit(5, "hyperv instance %s has no IPv4 address", inst.Name)
	}
	server.PublicNet.IPv4.IP = ip
	if claim.LeaseID != "" {
		keyPath, err := core.OptionalStoredTestboxKeyPath(claim.LeaseID)
		if err == nil {
			if _, statErr := os.Stat(keyPath); statErr == nil {
				cfg.SSHKey = keyPath
			}
		} else if !os.IsNotExist(err) {
			return core.LeaseTarget{}, err
		}
	}
	target := core.SSHTargetFromConfig(cfg, ip)
	target.Port = sshPort
	target.FallbackPorts = []string{}
	if wait {
		if err := b.sshReady(ctx, &target, b.rt.Stderr, "hyperv ssh", core.BootstrapWaitTimeout(cfg)); err != nil {
			return core.LeaseTarget{}, err
		}
		server.Status = "ready"
		server.Labels["state"] = "ready"
	}
	return core.LeaseTarget{Server: server, SSH: target, LeaseID: claim.LeaseID}, nil
}

func applyStoredLeaseKey(cfg *core.Config, leaseID string) {
	if cfg == nil || strings.TrimSpace(leaseID) == "" {
		return
	}
	keyPath, err := core.OptionalStoredTestboxKeyPath(leaseID)
	if err != nil {
		return
	}
	if _, err := os.Stat(keyPath); err == nil {
		cfg.SSHKey = keyPath
	}
}

func (b *backend) removeVM(ctx context.Context, name string, storage hypervStorage) error {
	if !validHyperVVMName(name) {
		return core.Exit(2, "refusing to remove non-Crabbox Hyper-V VM %q", name)
	}

	vm, err := b.queryVM(ctx, name)
	if err != nil {
		return err
	}
	var vhdPaths []string
	if vm.State != hypervMissingState {
		vhdPaths = b.queryVHDPaths(ctx, name)
		stopScript := fmt.Sprintf(`Stop-VM -Name %s -Force -Confirm:$false -ErrorAction SilentlyContinue`, core.PowerShellQuote(name))
		b.powershell(ctx, stopScript) //nolint:errcheck

		removeScript := fmt.Sprintf(`Remove-VM -Name %s -Force -Confirm:$false`, core.PowerShellQuote(name))
		result, removeErr := b.powershell(ctx, removeScript)
		if removeErr != nil {
			return shared.LocalCommandError("Remove-VM", result, removeErr)
		}
	}
	return b.removeVMStorage(name, storage, vhdPaths)
}

func (b *backend) removeVMStorage(name string, storage hypervStorage, attachedPaths []string) error {
	if !validHyperVVMName(name) {
		return core.Exit(2, "refusing to remove storage for invalid Crabbox Hyper-V VM %q", name)
	}
	var errs []error
	vhdDir := storage.vhdDir
	expectedVHD := filepath.Join(vhdDir, name+".vhdx")
	if err := b.removeVHDFile(expectedVHD); err != nil {
		errs = append(errs, err)
	}
	for _, p := range attachedPaths {
		clean := filepath.Clean(p)
		if strings.EqualFold(clean, filepath.Clean(expectedVHD)) {
			continue
		}
		if ownedHyperVCheckpoint(clean, vhdDir, name) || ownedHyperVForkDisk(clean, vhdDir, name) {
			if err := b.removeVHDFile(p); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if entries, err := os.ReadDir(vhdDir); err == nil {
		for _, entry := range entries {
			path := filepath.Join(vhdDir, entry.Name())
			if ownedHyperVCheckpoint(path, vhdDir, name) {
				if err := b.removeVHDFile(path); err != nil {
					errs = append(errs, err)
				}
			}
		}
	} else if !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("read Hyper-V VHD directory %s: %w", vhdDir, err))
	}
	for _, forkDisk := range forkManifestDisks(vhdDir, name) {
		if err := b.removeVHDFile(forkDisk); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		_ = os.Remove(filepath.Join(vhdDir, name, forkDisksManifest))
	}
	if err := removeOwnedHyperVLeaseTree(filepath.Join(vhdDir, name), vhdDir, name); err != nil {
		errs = append(errs, err)
	}
	if err := removeHyperVConfigFiles(filepath.Join(storage.vmDir, name)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func validHyperVVMName(name string) bool {
	if name != strings.TrimSpace(name) || len(name) <= len("crabbox-") || len(name) > 64 || !strings.HasPrefix(name, "crabbox-") {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return name[len(name)-1] != '-'
}

// ownedHyperVForkDisk reports whether path is one of the disks Import-VM copied
// for this fork, as recorded in the fork's manifest. Any other file, attached or
// not, is never deleted.
const forkDisksManifest = ".crabbox-fork-disks.json"

func forkManifestDisks(vhdDir, name string) []string {
	dir := filepath.Join(filepath.Clean(vhdDir), name)
	data, err := os.ReadFile(filepath.Join(dir, forkDisksManifest))
	if err != nil {
		return nil
	}
	var names []string
	if json.Unmarshal(data, &names) != nil {
		return nil
	}
	var out []string
	for _, n := range names {
		if n == filepath.Base(n) && isVirtualDiskFile(n) {
			out = append(out, filepath.Join(dir, n))
		}
	}
	return out
}

func ownedHyperVForkDisk(path, vhdDir, name string) bool {
	clean := filepath.Clean(path)
	for _, owned := range forkManifestDisks(vhdDir, name) {
		if strings.EqualFold(owned, clean) {
			return true
		}
	}
	return false
}

func ownedHyperVCheckpoint(path, vhdDir, name string) bool {
	clean := filepath.Clean(path)
	if !strings.EqualFold(filepath.Dir(clean), filepath.Clean(vhdDir)) {
		return false
	}
	base := filepath.Base(clean)
	ext := filepath.Ext(base)
	if !strings.EqualFold(ext, ".avhdx") {
		return false
	}
	stem := strings.TrimSuffix(base, ext)
	prefix := name + "_"
	if len(stem) != len(prefix)+36 || !strings.EqualFold(stem[:len(prefix)], prefix) {
		return false
	}
	guid := stem[len(prefix):]
	for i, r := range guid {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return false
			}
		}
	}
	return true
}

func removeOwnedHyperVLeaseTree(path, root, name string) error {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	if !validHyperVVMName(name) || !strings.EqualFold(filepath.Dir(cleanPath), cleanRoot) || !strings.EqualFold(filepath.Base(cleanPath), name) {
		return core.Exit(2, "refusing to remove unowned Hyper-V lease storage %q", path)
	}
	// Only an empty directory is removed: the directory name does not prove that
	// every file in it belongs to the lease.
	entries, err := os.ReadDir(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read Hyper-V lease storage %s: %w", cleanPath, err)
	}
	if len(entries) > 0 {
		return nil
	}
	if err := os.Remove(cleanPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove Hyper-V lease storage %s: %w", cleanPath, err)
	}
	return nil
}

func (b *backend) removeVHDFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove lease VHDX %s: %w", path, err)
	}
	return nil
}

func removeHyperVConfigFiles(root string) error {
	var dirs []string
	var errs []error
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			errs = append(errs, walkErr)
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if isVirtualDiskFile(path) {
			return nil
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove Hyper-V config file %s: %w", path, err))
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) {
			entries, readErr := os.ReadDir(dirs[i])
			if readErr == nil && len(entries) > 0 {
				continue
			}
			errs = append(errs, fmt.Errorf("remove Hyper-V config directory %s: %w", dirs[i], err))
		}
	}
	return errors.Join(errs...)
}

func isVirtualDiskFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".vhd", ".vhdx", ".avhd", ".avhdx", ".vhds":
		return true
	default:
		return false
	}
}

var hypervVMIDPattern = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// queryVM reports the named VM's state and Hyper-V Id. The Id is the lease's
// immutable identity: Acquire records it, and Resolve compares the live Id with
// the claim so a same-name replacement VM cannot inherit per-VM authority such
// as Actions workspace consent.
func (b *backend) queryVM(ctx context.Context, name string) (hypervVM, error) {
	script := fmt.Sprintf(`Get-VM -ErrorAction Stop | Where-Object { $_.Name -eq %s } | Select-Object Name, State, @{Name='Id';Expression={[string]$_.Id}} | ConvertTo-Json -Compress`, core.PowerShellQuote(name))
	result, err := b.powershell(ctx, script)
	if err != nil {
		return hypervVM{}, shared.LocalCommandError("Get-VM query", result, err)
	}
	stdout := strings.TrimSpace(result.Stdout)
	if stdout == "" || stdout == "null" {
		return hypervVM{Name: name, State: hypervMissingState}, nil
	}
	var vm hypervVM
	if err := json.Unmarshal([]byte(stdout), &vm); err != nil {
		return hypervVM{}, core.Exit(2, "parse hyperv VM %s: %v", name, err)
	}
	if vm.ID != "" && !hypervVMIDPattern.MatchString(vm.ID) {
		return hypervVM{}, core.Exit(2, "hyperv VM %s reported an invalid Id", name)
	}
	return vm, nil
}

func (b *backend) queryLiveIP(ctx context.Context, name string) string {
	script := fmt.Sprintf(
		`Get-VMNetworkAdapter -VMName %s | Select-Object -ExpandProperty IPAddresses | ConvertTo-Json`,
		core.PowerShellQuote(name),
	)
	result, err := b.powershell(ctx, script)
	if err != nil {
		return ""
	}
	return parseFirstIPv4(result.Stdout)
}

func (b *backend) queryVHDPaths(ctx context.Context, name string) []string {
	script := fmt.Sprintf(
		`Get-VMHardDiskDrive -VMName %s -ErrorAction SilentlyContinue | Select-Object -ExpandProperty Path`,
		core.PowerShellQuote(name),
	)
	result, err := b.powershell(ctx, script)
	if err != nil {
		return nil
	}
	var paths []string
	for _, line := range strings.Split(result.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			paths = append(paths, line)
		}
	}
	return paths
}

func (b *backend) serverFromInstance(inst hypervVM, claim core.LeaseClaim, cfg core.Config) core.Server {
	labels := shared.LabelsWithDefaults(shared.ClaimLifecycleLabels(claim), map[string]string{
		"crabbox":   "true",
		"provider":  providerName,
		"instance":  inst.Name,
		"lease":     claim.LeaseID,
		"slug":      claim.Slug,
		"image":     cfg.HyperV.Image,
		"ssh_user":  cfg.HyperV.User,
		"ssh_port":  sshPort,
		"work_root": cfg.HyperV.WorkRoot,
	})
	rawState := hypervState(inst.State)
	liveState := hypervLeaseState(inst.State)
	labels["hyperv_state"] = rawState
	if inst.State != 2 || labels["state"] == "" {
		labels["state"] = liveState
	}
	server := shared.LocalInstanceServer(providerName, inst.Name, liveState, inst.State == 2, labels)
	server.ImmutableID = shared.FirstNonBlank(inst.ID, claim.CloudImmutableID)
	server.ServerType.Name = "hyperv"
	if claim.SSHHost != "" {
		server.PublicNet.IPv4.IP = claim.SSHHost
	}
	if claim.Revision != "" {
		core.SetServerLeaseClaimSnapshot(&server, claim, true)
	}
	return server
}

func (b *backend) getIPFromClaim(claim core.LeaseClaim) string {
	if claim.SSHHost != "" {
		return claim.SSHHost
	}
	return ""
}

func (b *backend) powershell(ctx context.Context, script string) (core.LocalCommandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, b.hostCommandTimeout)
	defer cancel()
	return b.rt.Exec.Run(ctx, core.LocalCommandRequest{
		Name: "powershell",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", script},
	})
}

// powershellLong runs host operations such as checkpoint export or restore whose
// duration scales with disk size, bounded only by the caller's context.
func (b *backend) powershellLong(ctx context.Context, script string) (core.LocalCommandResult, error) {
	return b.rt.Exec.Run(ctx, core.LocalCommandRequest{
		Name: "powershell",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", script},
	})
}

func (b *backend) powershellWithEnv(ctx context.Context, script string, env []string) (core.LocalCommandResult, error) {
	return b.rt.Exec.Run(ctx, core.LocalCommandRequest{
		Name: "powershell",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", script},
		Env:  env,
	})
}

func providerClaims() (map[string]core.LeaseClaim, error) {
	return shared.IndexProviderClaims(providerName, instanceNameFromClaim)
}

func instanceScope(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return "instance:" + name
}

func instanceNameFromClaim(claim core.LeaseClaim) string {
	if name := strings.TrimSpace(claim.Labels["instance"]); name != "" {
		return name
	}
	return instanceNameFromScope(claim.ProviderScope)
}

func instanceNameFromScope(scope string) string {
	return strings.TrimPrefix(strings.TrimSpace(scope), "instance:")
}

func missingClaimCleanupReady(claim core.LeaseClaim, now time.Time) (bool, string) {
	if strings.EqualFold(claim.Labels["keep"], "true") {
		return false, "keep=true"
	}
	if !strings.EqualFold(claim.Labels["state"], "provisioning") {
		return true, ""
	}
	var createdAt time.Time
	if display := core.LeaseLabelTimeDisplay(claim.Labels["created_at"]); display != "" {
		createdAt, _ = time.Parse(time.RFC3339, display)
	}
	if createdAt.IsZero() {
		createdAt, _ = time.Parse(time.RFC3339, strings.TrimSpace(claim.ClaimedAt))
	}
	if createdAt.IsZero() || now.Before(createdAt.Add(hypervProvisioningClaimGrace)) {
		return false, "provisioning grace"
	}
	return true, ""
}

func shouldCleanup(server core.Server, claim core.LeaseClaim, hasClaim bool, now time.Time) (bool, string) {
	if strings.EqualFold(server.Labels["keep"], "true") {
		return false, "keep=true"
	}
	if display := core.LeaseLabelTimeDisplay(server.Labels[hypervCheckpointRestoreReservationLabel]); display != "" {
		if reservedUntil, err := time.Parse(time.RFC3339, display); err == nil && now.Before(reservedUntil) {
			return false, "checkpoint restore reserved"
		}
	}
	if !hasClaim {
		return false, "missing claim"
	}
	if server.Status != "running" && server.Status != "ready" && server.Status != "paused" && server.Status != "saved" {
		return true, "instance state=" + core.Blank(server.Status, "unknown")
	}
	expiresAt := strings.TrimSpace(server.Labels["expires_at"])
	if expiresAt == "" {
		expiresAt = strings.TrimSpace(claim.Labels["expires_at"])
	}
	if display := core.LeaseLabelTimeDisplay(expiresAt); display != "" {
		if parsed, err := time.Parse(time.RFC3339, display); err == nil && now.After(parsed) {
			return true, "claim expired"
		}
	}
	claim.LastUsedAt = strings.TrimSpace(claim.LastUsedAt)
	return shared.ClaimIdleExpiredAfterGrace(claim, now, 12*time.Hour)
}

func requireExactHyperVClaimFor(leaseID, instanceName, action string) error {
	owned, err := exactHyperVClaimOwned(leaseID, instanceName)
	if err != nil {
		return err
	}
	if !owned {
		return core.Exit(4, "hyperv lease %q has no exact local claim bound to VM %q; adopt it with an explicit --reclaim reuse before %s", strings.TrimSpace(leaseID), strings.TrimSpace(instanceName), action)
	}
	return nil
}

func exactHyperVClaimOwned(leaseID, instanceName string) (bool, error) {
	_, owned, err := exactHyperVClaimSnapshot(leaseID, instanceName)
	return owned, err
}

func exactHyperVClaimSnapshot(leaseID, instanceName string) (core.LeaseClaim, bool, error) {
	leaseID = strings.TrimSpace(leaseID)
	instanceName = strings.TrimSpace(instanceName)
	claim, ok, exact, err := core.ResolveLeaseClaimForProviderWithExact(leaseID, providerName)
	if err != nil {
		return core.LeaseClaim{}, false, err
	}
	owned := ok && exact && claim.LeaseID == leaseID && claim.CloudID == instanceName && claim.ProviderScope == instanceScope(instanceName) && instanceNameFromClaim(claim) == instanceName
	return claim, owned, nil
}

// hypervState maps Hyper-V State enum values to string labels.
// See: https://learn.microsoft.com/en-us/windows/win32/hyperv_v2/msvm-computersystem
func hypervState(state int) string {
	switch state {
	case hypervMissingState:
		return "missing"
	case 2:
		return "running"
	case 3:
		return "stopped"
	case 6:
		return "saved"
	case 9:
		return "paused"
	default:
		return "unknown"
	}
}

func parseVMList(raw string) ([]hypervVM, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	if strings.HasPrefix(raw, "[") {
		var vms []hypervVM
		if err := json.Unmarshal([]byte(raw), &vms); err != nil {
			return nil, core.Exit(2, "parse hyperv VM list: %v", err)
		}
		return vms, nil
	}
	var vm hypervVM
	if err := json.Unmarshal([]byte(raw), &vm); err != nil {
		return nil, core.Exit(2, "parse hyperv VM: %v", err)
	}
	return []hypervVM{vm}, nil
}

func parseFirstIPv4(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return ""
	}
	if strings.HasPrefix(raw, "[") {
		var ips []string
		if err := json.Unmarshal([]byte(raw), &ips); err != nil {
			return ""
		}
		for _, ip := range ips {
			if isUsableIPv4(ip) {
				return ip
			}
		}
		return ""
	}
	raw = strings.Trim(raw, `"`)
	if isUsableIPv4(raw) {
		return raw
	}
	return ""
}

func isUsableIPv4(s string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	return err == nil && addr.Is4() && addr.IsGlobalUnicast()
}

// escapePSString escapes s for use inside a single-quoted PowerShell literal,
// including the typographic quotes PowerShell also treats as quote characters.
func escapePSString(s string) string {
	quoted := core.PowerShellQuote(s)
	return quoted[1 : len(quoted)-1]
}

func powershellCredentialPrelude(user string) string {
	// Stop on a failed credential construction: continuing with a null $cred would
	// make Invoke-Command -VMName show an interactive credential dialog.
	return fmt.Sprintf(
		`$ErrorActionPreference = 'Stop'; `+
			`$secure = [System.Security.SecureString]::new(); `+
			`foreach ($character in ([string]$env:_CRABBOX_GP).ToCharArray()) { $secure.AppendChar($character) }; `+
			`$secure.MakeReadOnly(); `+
			`$cred = [System.Management.Automation.PSCredential]::new('%s', $secure); `,
		escapePSString(user),
	)
}

func firstLine(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	if idx := strings.IndexByte(value, '\n'); idx >= 0 {
		value = value[:idx]
	}
	return strings.TrimSpace(value)
}

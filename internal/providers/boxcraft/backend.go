package boxcraft

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

type backend struct {
	cfg      core.Config
	rt       core.Runtime
	hostOS   string
	hostArch string
}

var waitForSSHReady = core.WaitForSSHReady

func (b *backend) Spec() core.ProviderSpec { return (Provider{}).Spec() }

func (b *backend) checkSSHKey() error {
	if b.cfg.BoxCraft.SSHKey == "" && core.IsSSHKeyFromRepository(&b.cfg) {
		return core.Exit(2, "repository configuration cannot choose the BoxCraft SSH key; set boxcraft.sshKey in your user configuration, CRABBOX_BOXCRAFT_SSH_KEY or --boxcraft-ssh-key")
	}
	if b.cfg.BoxCraft.SSHKey == "" {
		return core.Exit(2, "boxcraft.sshKey (or ssh key) must name the private key already authorized in the template")
	}
	if !filepath.IsAbs(b.cfg.BoxCraft.SSHKey) {
		return core.Exit(2, "BoxCraft template SSH private key must be an absolute path, not %q", b.cfg.BoxCraft.SSHKey)
	}
	if info, err := os.Stat(b.cfg.BoxCraft.SSHKey); err != nil || !info.Mode().IsRegular() {
		return core.Exit(2, "BoxCraft template SSH private key is not a readable file: %s", b.cfg.BoxCraft.SSHKey)
	}
	return nil
}

func (b *backend) checkTemplate(ctx context.Context, machines []machine) error {
	id := b.cfg.BoxCraft.Template
	if !uuidPattern.MatchString(id) {
		return core.Exit(2, "boxcraft.template must be the UUID of a powered-off prepared Linux machine")
	}
	template, ok := findMachine(machines, id)
	if !ok {
		return core.Exit(2, "BoxCraft template %s is not in library %s", id, b.cfg.BoxCraft.Library)
	}
	if template.Disk == nil {
		return core.Exit(2, "BoxCraft template %s has no disk", id)
	}
	if template.Disk.Architecture != templateArchitecture {
		return core.Exit(2, "BoxCraft template %s must be an x86-64 machine (architecture=%s)", id, core.Blank(template.Disk.Architecture, "unknown"))
	}
	if len(template.DataDisks) != 0 {
		return core.Exit(2, "BoxCraft template %s has a data disk; BoxCraft clones only machines with a single system disk", id)
	}
	encrypted, err := b.diskEncrypted(ctx, id)
	if err != nil {
		return err
	}
	if encrypted {
		return core.Exit(2, "BoxCraft template %s has an encrypted disk, which BoxCraft cannot clone", id)
	}
	state, err := b.machineState(ctx, id)
	if err != nil {
		return err
	}
	if state != "off" {
		return core.Exit(2, "BoxCraft template %s must be powered off (state=%s)", id, state)
	}
	return nil
}

func (b *backend) checkHost(ctx context.Context) error {
	host, err := b.hostReport(ctx)
	if err != nil {
		return err
	}
	if err := host.requireKVM(); err != nil {
		return err
	}
	return b.requireQEMU(ctx, host)
}

func (b *backend) Acquire(ctx context.Context, req core.AcquireRequest) (core.LeaseTarget, error) {
	var empty core.LeaseTarget
	if req.RequestedLeaseID != "" {
		return empty, core.Exit(2, "provider=boxcraft does not support caller-supplied lease IDs")
	}
	if err := b.checkSSHKey(); err != nil {
		return empty, err
	}
	if err := b.checkHost(ctx); err != nil {
		return empty, err
	}
	leaseID := core.NewLeaseID()
	unlock, err := shared.LockLeaseOperation(ctx, providerName, leaseID)
	if err != nil {
		return empty, err
	}
	defer unlock()
	r, err := b.allocate(ctx, leaseID, req)
	if err != nil {
		return empty, err
	}
	startup, cancel := context.WithTimeout(ctx, b.cfg.BoxCraft.StartupTimeout)
	defer cancel()
	if err := b.makeReady(startup, &r); err != nil {
		return empty, b.retainFailed(&r, err)
	}
	lease, err := b.connectedTarget(r, stateReady)
	if err != nil {
		return empty, b.retainFailed(&r, err)
	}
	claim, err := b.claimLease(lease, r.Slug, req.Repo.Root, req.Reclaim, core.LeaseClaim{}, false)
	if err != nil {
		return empty, b.retainFailed(&r, err)
	}
	core.SetServerLeaseClaimSnapshot(&lease.Server, claim, true)
	return lease, nil
}

func (b *backend) allocate(ctx context.Context, leaseID string, req core.AcquireRequest) (record, error) {
	unlock, err := lockLibrary(ctx)
	if err != nil {
		return record{}, err
	}
	defer unlock()
	r, err := b.newRecord(ctx, leaseID, req)
	if err != nil {
		return record{}, err
	}
	if err := saveRecord(r); err != nil {
		return record{}, err
	}
	fmt.Fprintf(b.rt.Stderr, "provisioning provider=boxcraft lease=%s slug=%s template=%s ssh=127.0.0.1:%d\n", r.LeaseID, r.Slug, r.Template, r.Port)
	if err := b.clone(ctx, &r); err != nil {
		return record{}, err
	}
	if req.OnAcquired != nil {
		if err := req.OnAcquired(b.target(r, stateCreated)); err != nil {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandTimeout)
			defer cancel()
			if cleanupErr := b.releaseLocked(rollback, &r, releaseRequest{}); cleanupErr != nil {
				return record{}, b.retainFailed(&r, errors.Join(err, cleanupErr))
			}
			return record{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return record{}, b.retainFailed(&r, err)
	}
	if err := b.connectClone(ctx, r.MachineID, r.Port); err != nil {
		return record{}, b.retainFailed(&r, err)
	}
	if err := b.box(ctx, nil, boxCommand{args: []string{"start", r.MachineID}}); err != nil {
		return record{}, b.retainFailed(&r, err)
	}
	r.State = stateStarted
	if err := saveRecord(r); err != nil {
		return record{}, b.retainFailed(&r, err)
	}
	return r, nil
}

func (b *backend) newRecord(ctx context.Context, leaseID string, req core.AcquireRequest) (record, error) {
	machines, err := b.machines(ctx)
	if err != nil {
		return record{}, err
	}
	if err := b.checkTemplate(ctx, machines); err != nil {
		return record{}, err
	}
	known, err := b.unregisteredFolders(ctx)
	if err != nil {
		return record{}, err
	}
	records, err := b.records()
	if err != nil {
		return record{}, err
	}
	servers := make([]core.Server, 0, len(records))
	for _, existing := range records {
		servers = append(servers, b.server(existing, existing.State))
	}
	slug, err := core.AllocateDirectLeaseSlugContext(ctx, leaseID, req.RequestedSlug, servers)
	if err != nil {
		return record{}, err
	}
	name, err := newOwnedName()
	if err != nil {
		return record{}, err
	}
	port, err := allocatePort(records, machines)
	if err != nil {
		return record{}, err
	}
	now := core.ClockNow(b.rt.Clock).UTC()
	settings := b.cfg.BoxCraft
	labels := core.DirectLeaseLabels(b.cfg, leaseID, slug, providerName, "", req.Keep, now)
	labels["work_root"] = settings.WorkRoot
	labels["ssh_user"] = settings.User
	labels["ssh_port"] = strconv.Itoa(port)
	labels["boxcraft_template"] = settings.Template
	return record{
		Version: recordVersion, LeaseID: leaseID, Slug: slug, Library: settings.Library, Template: settings.Template,
		OwnedName: name, Port: port, User: settings.User, SSHKey: settings.SSHKey, WorkRoot: settings.WorkRoot,
		KnownFolders: known, State: stateCloning, Keep: req.Keep, Created: now, Labels: labels,
	}, nil
}

func (b *backend) clone(ctx context.Context, r *record) error {
	ctx = context.WithoutCancel(ctx)
	id, cloneErr := b.cloneTemplate(ctx, r.Template, r.OwnedName)
	if cloneErr != nil {
		if err := b.requireNoCloneRemains(ctx, *r); err != nil {
			return b.retainFailed(r, errors.Join(cloneErr, err))
		}
		return errors.Join(cloneErr, removeRecord(r.LeaseID))
	}
	r.MachineID = id
	r.State = stateCreated
	if err := saveRecord(*r); err != nil {
		return b.retainFailed(r, err)
	}
	return nil
}

func machineNamed(machines []machine, name string) (machine, bool) {
	for _, m := range machines {
		if m.Config.Name == name {
			return m, true
		}
	}
	return machine{}, false
}

func (b *backend) retainFailed(r *record, cause error) error {
	r.State = stateRecovery
	r.Labels["state"] = stateRecovery
	err := errors.Join(cause, saveRecord(*r))
	fmt.Fprintf(b.rt.Stderr, "BoxCraft acquisition failed; lease=%s machine=%s kept for inspection; remove it with crabbox stop --provider boxcraft %s\n", r.LeaseID, core.Blank(r.MachineID, "unresolved"), r.LeaseID)
	return err
}

func (b *backend) makeReady(ctx context.Context, r *record) error {
	if err := b.establishGuestIdentity(ctx, r); err != nil {
		return err
	}
	target, err := b.connectedTarget(*r, stateStarted)
	if err != nil {
		return err
	}
	if err := waitForSSHReady(ctx, &target.SSH, b.rt.Stderr, "BoxCraft guest", b.cfg.BoxCraft.StartupTimeout); err != nil {
		return fmt.Errorf("BoxCraft guest SSH readiness failed; the template needs the configured user and key, DHCP networking, bash, git, rsync and tar: %w", err)
	}
	r.State = stateReady
	r.Labels = core.TouchDirectLeaseLabels(r.Labels, b.cfg, "ready", core.ClockNow(b.rt.Clock).UTC())
	return saveRecord(*r)
}

func (b *backend) server(r record, status string) core.Server {
	labels := r.Labels
	if claim, exists, err := core.ReadLeaseClaimWithPresence(r.LeaseID); err == nil && exists && b.claimMatches(claim, r) {
		labels = claim.Labels
	}
	server := core.Server{Provider: providerName, CloudID: r.MachineID, Name: r.OwnedName, Status: status, Labels: shared.CloneLabels(labels)}
	if status != stateReady {
		server.Labels["state"] = status
	}
	if status == stateReady {
		server.PublicNet.IPv4.IP = "127.0.0.1"
	}
	return server
}

func withholdAddress(lease *core.LeaseTarget) {
	lease.Server.PublicNet.IPv4.IP = ""
	lease.SSH = core.SSHTarget{TargetOS: core.TargetLinux}
}

func (b *backend) claimMatches(claim core.LeaseClaim, r record) bool {
	return claim.Provider == providerName && claim.LeaseID == r.LeaseID && claim.Slug == r.Slug &&
		claim.CloudID == r.MachineID && claim.ProviderScope == (Provider{}).ClaimScope(b.cfg)
}

func (b *backend) target(r record, status string) core.LeaseTarget {
	lease := core.LeaseTarget{Server: b.server(r, status), LeaseID: r.LeaseID, SSH: core.SSHTarget{TargetOS: core.TargetLinux}}
	if r.SSHHostKey == "" {
		return lease
	}
	lease.SSH = core.SSHTargetFromConfig(b.cfg, "127.0.0.1")
	lease.SSH.User = r.User
	lease.SSH.Key = r.SSHKey
	lease.SSH.Port = strconv.Itoa(r.Port)
	lease.SSH.FallbackPorts = []string{}
	lease.SSH.TargetOS = core.TargetLinux
	lease.SSH.SSHHostKey = r.SSHHostKey
	lease.SSH.ReadyCheck = guestReadyCheck
	return lease
}

func (b *backend) connectedTarget(r record, status string) (core.LeaseTarget, error) {
	lease := b.target(r, status)
	return lease, core.PrepareLeaseSSHTrust(&lease.SSH, r.LeaseID)
}

func (b *backend) claimLease(lease core.LeaseTarget, slug, repoRoot string, reclaim bool, expected core.LeaseClaim, exists bool) (core.LeaseClaim, error) {
	scope := (Provider{}).ClaimScope(b.cfg)
	if repoRoot == "" {
		return core.ClaimLeaseTargetForConfigScopeIfUnchanged(lease.LeaseID, slug, b.cfg, scope, lease.Server, lease.SSH, b.cfg.IdleTimeout, expected, exists)
	}
	return core.ClaimLeaseTargetForRepoConfigScopeIfUnchangedDurable(lease.LeaseID, slug, b.cfg, scope, lease.Server, lease.SSH, repoRoot, b.cfg.IdleTimeout, reclaim, expected, exists)
}

func (b *backend) observe(ctx context.Context, r record, machines []machine) (string, error) {
	owned, err := ownedMachine(r, machines)
	if err != nil {
		return "conflict", nil
	}
	if owned == nil {
		if r.MachineID == "" {
			return r.State, nil
		}
		return "missing", nil
	}
	if r.State != stateReady {
		return r.State, nil
	}
	state, err := b.machineState(ctx, r.MachineID)
	if err != nil {
		return "", err
	}
	if state == "running" {
		return stateReady, nil
	}
	return state, nil
}

func ownedMachine(r record, machines []machine) (*machine, error) {
	named, nameFound := machineNamed(machines, r.OwnedName)
	if r.MachineID == "" {
		if nameFound {
			return nil, core.Exit(5, "BoxCraft machine %s has the name reserved for lease %s but its UUID was never recorded", named.ID, r.LeaseID)
		}
		return nil, nil
	}
	byID, idFound := findMachine(machines, r.MachineID)
	switch {
	case idFound && byID.Config.Name == r.OwnedName:
		return &byID, nil
	case idFound:
		return nil, core.Exit(5, "BoxCraft machine %s is named %q, not %q; rename it back or remove it in BoxCraft", r.MachineID, byID.Config.Name, r.OwnedName)
	case nameFound:
		return nil, core.Exit(5, "BoxCraft machine %s has the name of lease %s but not its UUID %s", named.ID, r.LeaseID, r.MachineID)
	default:
		return nil, nil
	}
}

func (b *backend) Resolve(ctx context.Context, req core.ResolveRequest) (core.LeaseTarget, error) {
	var empty core.LeaseTarget
	r, unlock, err := b.lockLease(ctx, strings.TrimSpace(req.ID))
	if err != nil {
		return empty, err
	}
	defer unlock()
	machines, err := b.machines(ctx)
	if err != nil {
		return empty, err
	}
	status, err := b.observe(ctx, r, machines)
	if err != nil {
		return empty, err
	}
	lease := b.target(r, status)
	if err := core.ValidateLeaseTargetProviderIdentity(lease, req.ExpectedProviderIdentity); err != nil {
		return empty, err
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(r.LeaseID)
	if err != nil {
		return empty, err
	}
	core.SetServerLeaseClaimSnapshot(&lease.Server, claim, exists)
	if req.ReleaseOnly || status != stateReady {
		withholdAddress(&lease)
	}
	if req.ReleaseOnly || req.StatusOnly && status != stateReady {
		return lease, nil
	}
	if status != stateReady {
		return empty, core.Exit(5, "BoxCraft lease %s is not running (state=%s); stop it and acquire a new one", r.LeaseID, status)
	}
	if req.NoLocalStateMutations {
		if err := core.ObserveLeaseSSHTrust(&lease.SSH, r.LeaseID); errors.Is(err, core.ErrLeaseSSHKeyNotPinned) {
			withholdAddress(&lease)
		} else if err != nil {
			return empty, err
		}
		return lease, nil
	}
	if err := core.PrepareLeaseSSHTrust(&lease.SSH, r.LeaseID); err != nil {
		return empty, err
	}
	if req.StatusOnly {
		return lease, nil
	}
	if !exists || !b.claimMatches(claim, r) {
		return empty, core.Exit(4, "BoxCraft lease %s has no matching local claim; stop it and acquire a new one", r.LeaseID)
	}
	if req.Repo.Root != "" {
		if err := core.CheckLeaseClaimRepositoryOwner(r.LeaseID, claim, req.Repo.Root, req.Reclaim); err != nil {
			return empty, err
		}
	}
	if err := shared.AuthorizeClaimActivity(claim); err != nil {
		return empty, err
	}
	ready, cancel := context.WithTimeout(ctx, b.cfg.BoxCraft.StartupTimeout)
	defer cancel()
	if err := waitForSSHReady(ready, &lease.SSH, b.rt.Stderr, "BoxCraft guest", b.cfg.BoxCraft.StartupTimeout); err != nil {
		return empty, err
	}
	updated, err := b.claimLease(lease, r.Slug, req.Repo.Root, req.Reclaim, claim, true)
	if err != nil {
		return empty, err
	}
	core.SetServerLeaseClaimSnapshot(&lease.Server, updated, true)
	return lease, nil
}

func (b *backend) List(ctx context.Context, _ core.ListRequest) ([]core.LeaseView, error) {
	records, err := b.records()
	if err != nil {
		return nil, err
	}
	views := make([]core.LeaseView, 0, len(records))
	if len(records) == 0 {
		return views, nil
	}
	machines, err := b.machines(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range records {
		status, err := b.observe(ctx, r, machines)
		if err != nil {
			return nil, err
		}
		views = append(views, b.server(r, status))
	}
	return views, nil
}

func (b *backend) Touch(ctx context.Context, req core.TouchRequest) (core.Server, error) {
	r, unlock, err := b.lockLease(ctx, req.Lease.LeaseID)
	if err != nil {
		return core.Server{}, err
	}
	defer unlock()
	updated, err := shared.CommitClaimTouch(ctx, req, shared.ClaimTouchPolicy{
		Provider: providerName,
		Authorize: func(ctx context.Context, lease core.LeaseTarget, claim core.LeaseClaim) error {
			if lease.Server.CloudID != r.MachineID || !b.claimMatches(claim, r) {
				return core.Exit(4, "BoxCraft lease %s does not match its claim; refusing touch", r.LeaseID)
			}
			status := lease.Server.Status
			if status == stateReady {
				machines, err := b.machines(ctx)
				if err != nil {
					return err
				}
				if status, err = b.observe(ctx, r, machines); err != nil {
					return err
				}
			}
			if status != stateReady {
				return core.Exit(5, "BoxCraft lease %s is not running (state=%s); refusing touch", r.LeaseID, core.Blank(status, "unknown"))
			}
			return shared.AuthorizeClaimActivity(claim)
		},
		Prepare: func(claim core.LeaseClaim) (map[string]string, time.Time) {
			now := core.ClockNow(b.rt.Clock).UTC()
			return core.TouchDirectLeaseLabelsWithIdleTimeoutOverride(shared.ClaimLifecycleLabels(claim), b.cfg, req.State, now, req.IdleTimeoutOverride), now
		},
	})
	if err != nil {
		return core.Server{}, err
	}
	server := req.Lease.Server
	server.Labels = shared.CloneLabels(updated.Labels)
	core.SetServerLeaseClaimSnapshot(&server, updated, true)
	return server, nil
}

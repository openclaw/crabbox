package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"
)

func (a App) status(ctx context.Context, args []string) error {
	defaults := defaultConfig()
	fs := newFlagSet("status", a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, providerHelpAll())
	id := fs.String("id", "", "lease id or slug")
	wait := fs.Bool("wait", false, "wait until ready")
	waitTimeout := fs.Duration("wait-timeout", 5*time.Minute, "maximum wait duration")
	jsonOut := fs.Bool("json", false, "print JSON")
	providerFlags := registerProviderFlags(fs, defaults)
	targetFlags := registerTargetFlags(fs, defaults)
	networkFlags := registerNetworkModeFlag(fs, defaults)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	setIDFromFirstArg(fs, id)
	cfg, err := loadLeaseTargetConfig(fs, *provider, targetFlags, networkFlags, leaseTargetConfigOptions{LeaseID: *id})
	if err != nil {
		return err
	}
	if err := applyProviderFlags(&cfg, fs, providerFlags); err != nil {
		return err
	}
	backend, err := loadBackend(cfg, runtimeForApp(a))
	if err != nil {
		return err
	}
	// Service-control providers may resolve status from configured application
	// context instead of a lease ID. Let the provider own that contract and its
	// missing-context diagnostic.
	if backend.Spec().Kind != ProviderKindServiceControl {
		if err := requireLeaseID(*id, "crabbox status --id <lease-id-or-slug>", cfg); err != nil {
			return err
		}
	}
	statusBackend, isStatus := backend.(interface {
		Status(context.Context, StatusRequest) (statusView, error)
	})
	delegated, isDelegated := backend.(DelegatedRunBackend)
	sshBackend, isSSH := backend.(SSHLeaseBackend)
	statusCtx := ctx
	cancel := func() {}
	if *wait {
		statusCtx, cancel = context.WithTimeout(ctx, *waitTimeout)
		statusCtx = withCoordinatorPollReads(statusCtx)
	}
	defer cancel()
	fallbackPrinted := false
	for {
		var state statusView
		var err error
		if isStatus {
			state, err = statusBackend.Status(statusCtx, StatusRequest{Options: leaseOptionsFromConfig(cfg), ID: *id, Wait: *wait, WaitTimeout: *waitTimeout})
		} else if isDelegated {
			state, err = delegated.Status(statusCtx, StatusRequest{Options: leaseOptionsFromConfig(cfg), ID: *id, Wait: *wait, WaitTimeout: *waitTimeout})
		} else if isSSH {
			var lease LeaseTarget
			lease, err = sshBackend.Resolve(statusCtx, ResolveRequest{Options: leaseOptionsFromConfig(cfg), ID: *id, StatusOnly: true, ReadyProbe: *wait, NoLocalStateMutations: true, IncludeDiagnostics: *jsonOut && !*wait})
			if err == nil {
				state, err = statusViewFromLeaseTarget(statusCtx, cfg, lease)
				if err == nil && *wait && !statusTerminalState(state.State) {
					claim, claimed, claimErr := statusLeaseExactClaim(statusCtx, backend, lease, backend.Spec().Name, leaseOptionsFromConfig(cfg).ProviderScope)
					if claimErr != nil {
						fmt.Fprintf(a.Stderr, "warning: touch skipped for %s: %v\n", lease.LeaseID, claimErr)
					} else if claimed {
						SetServerLeaseClaimSnapshot(&lease.Server, claim, true)
						_, touchErr := touchLeaseWithGuestExpiry(statusCtx, sshBackend, cfg, TouchRequest{Lease: lease, State: state.State, IdleTimeout: cfg.IdleTimeout})
						if touchErr != nil {
							fmt.Fprintf(a.Stderr, "warning: touch failed for %s: %v\n", lease.LeaseID, touchErr)
						}
					}
				}
				if err == nil && (!*wait || statusWaitDone(state)) {
					addRegisteredStatusTelemetry(statusCtx, cfg, &state)
				}
			}
		} else {
			state, err = a.leaseStatus(statusCtx, cfg, *id)
		}
		if err != nil {
			if *wait && errors.Is(statusCtx.Err(), context.DeadlineExceeded) {
				timeoutErr := Exit(5, "timed out waiting for %s to become ready", *id)
				if err != statusCtx.Err() {
					return errors.Join(timeoutErr, err)
				}
				return timeoutErr
			}
			return err
		}
		if state.NetworkFallbackReason != "" && !fallbackPrinted {
			fmt.Fprintf(a.Stderr, "network fallback %s\n", state.NetworkFallbackReason)
			fallbackPrinted = true
		}
		addStatusLifetime(&state, cfg)
		if *jsonOut {
			if !*wait || statusWaitDone(state) {
				if err := json.NewEncoder(a.Stdout).Encode(state); err != nil {
					return err
				}
				if *wait {
					return statusWaitTerminalError(*id, state)
				}
				return nil
			}
		} else {
			tailscale := ""
			if state.Tailscale != nil && state.Tailscale.Enabled {
				tailscale = fmt.Sprintf(" tailscale=%s", blank(tailscaleTargetHost(*state.Tailscale), blank(state.Tailscale.State, "requested")))
			}
			telemetry := leaseTelemetryStatusSummary(state.Telemetry)
			if telemetry != "" {
				telemetry = " " + telemetry
			}
			if state.ProvisioningPhase != "" {
				telemetry += fmt.Sprintf(" provisioning_phase=%q", state.ProvisioningPhase)
			}
			telemetry += lifetimePolicySummary(state.LifetimePolicy)
			printStatusLifetime(a.Stdout, state)
			printStatusCleanup(a.Stdout, state)
			fmt.Fprintf(a.Stdout, "%s slug=%s provider=%s target=%s windows_mode=%s state=%s type=%s host=%s pond=%s network=%s%s ready=%t has_host=%t idle_for=%s idle_timeout=%s expires=%s%s\n", state.ID, blank(state.Slug, "-"), state.Provider, state.TargetOS, blank(state.WindowsMode, "-"), state.State, state.ServerType, state.Host, blank(state.Pond, "-"), state.Network, tailscale, state.Ready, state.HasHost, blank(state.IdleFor, "-"), blank(state.IdleTimeout, "-"), blank(state.ExpiresAt, "-"), telemetry)
		}
		if *wait {
			if err := statusWaitTerminalError(*id, state); err != nil {
				return err
			}
		}
		if !*wait || statusWaitDone(state) {
			return nil
		}
		select {
		case <-statusCtx.Done():
			if errors.Is(statusCtx.Err(), context.DeadlineExceeded) {
				return Exit(5, "timed out waiting for %s to become ready", *id)
			}
			return statusCtx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// A registered lease is still owned by the direct provider. Only read the
// stored samples for the same endpoint, and keep status usable offline.
func addRegisteredStatusTelemetry(ctx context.Context, cfg Config, state *statusView) {
	if !shouldRegisterCoordinatorLease(cfg) || state.ID == "" || state.SSHHost == "" ||
		(state.TargetOS != targetMacOS && state.TargetOS != targetLinux) {
		return
	}
	coord, configured, err := newCoordinatorClient(cfg)
	if err != nil || !configured {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	coord.readRetryWriter = io.Discard
	lease, err := coord.GetLease(ctx, state.ID)
	if err != nil || lease.Lifecycle != "registered" || lease.State != "active" ||
		lease.ID != state.ID || lease.Provider != state.Provider || lease.TargetOS != state.TargetOS ||
		lease.Host != state.SSHHost || lease.SSHUser != state.SSHUser || lease.SSHPort != state.SSHPort {
		return
	}
	state.Telemetry = lease.Telemetry
	state.TelemetryHistory = lease.TelemetryHistory
}

func statusWaitDone(state statusView) bool {
	return state.Ready || statusWaitTerminalState(state)
}

func statusWaitTerminalState(state statusView) bool {
	if state.Retention != nil {
		switch strings.ToLower(strings.TrimSpace(state.State)) {
		case "suspended", "compute-expired", "deleted":
			return true
		}
	}
	return statusTerminalState(state.State)
}

func statusLeaseExactClaim(ctx context.Context, backend Backend, lease LeaseTarget, fallbackProvider, providerScope string) (leaseClaim, bool, error) {
	provider := canonicalClaimProvider(blank(lease.Server.Provider, fallbackProvider))
	if lease.LeaseID == "" || provider == "" {
		return leaseClaim{}, false, nil
	}
	// The status wait budget may already be spent; this exact-ID read is O(1)
	// and must still observe the claim that authorizes the touch.
	claim, claimed, exact, err := ResolveLeaseClaimForProviderWithExact(lease.LeaseID, provider)
	if err != nil {
		return leaseClaim{}, false, fmt.Errorf("read exact %s lease claim: %w", provider, err)
	}
	if observed, observedExists, set := ServerLeaseClaimSnapshot(lease.Server); set {
		if err := unchangedLeaseClaimGuard(lease.LeaseID, observed, observedExists)(claim, claimed && exact); err != nil {
			return leaseClaim{}, false, err
		}
	}
	if !claimed || !exact {
		return leaseClaim{}, false, nil
	}
	if authorizer, ok := backend.(StatusTouchClaimAuthorizer); ok {
		if err := authorizer.AuthorizeStatusTouchClaim(ctx, lease, claim); err != nil {
			return leaseClaim{}, false, err
		}
		return claim, true, nil
	}
	resourceID := strings.TrimSpace(lease.Server.CloudID)
	matched := claim.ProviderScope == providerScope &&
		resourceID != "" && claim.CloudID == resourceID
	if !matched {
		return leaseClaim{}, false, nil
	}
	if validator, ok := backend.(StatusTouchClaimValidator); ok && !validator.StatusTouchClaimMatches(lease, claim) {
		return leaseClaim{}, false, nil
	}
	return claim, true, nil
}

func statusWaitTerminalError(id string, state statusView) error {
	if state.Ready || !statusWaitTerminalState(state) {
		return nil
	}
	if state.Retention != nil {
		return Exit(5, "retained lease %s is %s and cannot become ready by waiting; inspect its lifecycle receipt", id, state.State)
	}
	return Exit(5, "lease %s reached terminal state %s before ready", id, state.State)
}

func statusTerminalState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "dead", "deleting", "exited", "expired", "failed", "missing", "released", "shutting-down", "stopped", "stopped_with_code", "terminated":
		return true
	default:
		return false
	}
}

func statusSSHReadinessTimeout(target SSHTarget) time.Duration {
	if isWindowsWSL2Target(target) {
		// WSL startup, SFTP negotiation, and the Linux ready check share this
		// budget; a healthy managed guest can exceed the ordinary four seconds.
		return 30 * time.Second
	}
	return 4 * time.Second
}

func statusViewFromLeaseTarget(ctx context.Context, cfg Config, lease LeaseTarget) (statusView, error) {
	server := lease.Server
	target := lease.SSH
	if err := validateResolvedLeasePlatform(cfg, server); err != nil {
		return statusView{}, err
	}
	// Recorded lease labels decide the platform. Resolve them before the
	// readiness probe so a lease found under configuration defaults is probed
	// with its own platform's readiness command rather than the default one.
	applyResolvedLeaseConfig(&cfg, server, &target)
	hasHost := server.PublicNet.IPv4.IP != ""
	if target.NetworkKind == NetworkPublic && target.Host != "" {
		hasHost = true
	}
	if (cfg.Provider == "daytona" || server.Provider == "daytona") && target.Host != "" {
		hasHost = true
	}
	resolved, err := resolveNetworkTarget(ctx, cfg, server, target)
	if err != nil {
		return statusView{}, err
	}
	target = resolved.Target
	state := blank(server.Labels["state"], server.Status)
	ready := strings.TrimSpace(target.Host) != "" && leaseStatusStateCanBeReady(lease, state) && ProbeSSHReady(ctx, &target, statusSSHReadinessTimeout(target))
	meta := serverTailscaleMetadata(server)
	var tailscale *TailscaleMetadata
	if meta.Enabled {
		tailscale = &meta
	}
	provider := blank(server.Provider, cfg.Provider)
	serverID := ""
	if server.CloudID != "" || server.ID != 0 {
		serverID = server.DisplayID()
	}
	return statusView{
		LifetimePolicy:        server.LifetimePolicy,
		ID:                    lease.LeaseID,
		Slug:                  ServerSlug(server),
		Provider:              provider,
		TargetOS:              blank(server.Labels["target"], cfg.TargetOS),
		WorkRoot:              statusWorkRoot(cfg, server, target),
		WindowsMode:           blank(server.Labels["windows_mode"], cfg.WindowsMode),
		State:                 state,
		ServerID:              serverID,
		ServerType:            server.ServerType.Name,
		Host:                  server.PublicNet.IPv4.IP,
		Pond:                  blank(server.Labels[pondLabelKey], cfg.Pond),
		Network:               resolved.Network,
		NetworkFallbackReason: resolved.FallbackReason,
		Tailscale:             tailscale,
		SSHHost:               target.Host,
		SSHHostKey:            target.SSHHostKey,
		SSHUser:               redactedSSHUser(cfg, server, target),
		SSHPort:               target.Port,
		SSHFallbackPorts:      target.FallbackPorts,
		SSHKey:                target.Key,
		LastTouchedAt:         blank(LeaseLabelTimeDisplay(server.Labels["last_touched_at"]), server.Labels["last_touched_at"]),
		IdleFor:               idleForString(server.Labels["last_touched_at"], time.Now()),
		IdleTimeout:           LeaseLabelDurationDisplay(server.Labels["idle_timeout_secs"], server.Labels["idle_timeout"]),
		ExpiresAt:             blank(LeaseLabelTimeDisplay(server.Labels["expires_at"]), server.Labels["expires_at"]),
		Labels:                server.Labels,
		ProviderMetadata:      inspectProviderMetadata(provider, server.ProviderMetadata),
		ImageEvidence:         CloneImageEvidence(server.ImageEvidence),
		HasHost:               hasHost,
		Ready:                 ready,
	}, nil
}

func statusWorkRoot(cfg Config, server Server, target SSHTarget) string {
	applyResolvedLeaseConfig(&cfg, server, &target)
	return cfg.WorkRoot
}

func inspectProviderMetadata(provider string, metadata map[string]any) map[string]any {
	if provider != "aws" {
		return nil
	}
	attached, ok := metadata["instanceProfileAttached"].(bool)
	if !ok {
		return nil
	}
	return map[string]any{"instanceProfileAttached": attached}
}

func leaseStatusStateCanBeReady(lease LeaseTarget, state string) bool {
	if lease.Coordinator != nil {
		return state == "active"
	}
	return state != "provisioning" && !statusTerminalState(state)
}

type StatusView struct {
	NetworkFallbackReason string                    `json:"-"`
	Retention             *SessionDiskRetentionView `json:"retention,omitempty"`
	LeasePolicy           *CoordinatorLeasePolicy   `json:"leasePolicy,omitempty"`
	RemainingLifetime     string                    `json:"remainingLifetime,omitempty"`
	MaxLifetime           string                    `json:"maxLifetime,omitempty"`
	LifetimePolicy        *LeaseLifetimePolicy      `json:"lifetimePolicy,omitempty"`
	ID                    string                    `json:"id"`
	Slug                  string                    `json:"slug,omitempty"`
	Provider              string                    `json:"provider"`
	TargetOS              string                    `json:"target"`
	WorkRoot              string                    `json:"workroot,omitempty"`
	WindowsMode           string                    `json:"windowsMode,omitempty"`
	State                 string                    `json:"state"`
	ServerID              string                    `json:"serverId"`
	ServerType            string                    `json:"serverType"`
	ImageEvidence         *ImageEvidence            `json:"imageEvidence,omitempty"`
	// ProviderResourceID optionally exposes an immutable provider resource ID.
	// ServerID keeps each provider's existing identity semantics; for Islo it
	// is the sandbox name rather than the immutable sandbox ID.
	ProviderResourceID           string                             `json:"providerResourceId,omitempty"`
	Host                         string                             `json:"host"`
	Pond                         string                             `json:"pond,omitempty"`
	Network                      NetworkMode                        `json:"network"`
	NetworkDiagnostics           *LeaseNetworkDiagnostics           `json:"networkDiagnostics,omitempty"`
	Tailscale                    *TailscaleMetadata                 `json:"tailscale,omitempty"`
	SSHHost                      string                             `json:"sshHost"`
	SSHHostKey                   string                             `json:"sshHostKey,omitempty"`
	ProviderAccessExpiresAt      string                             `json:"providerAccessExpiresAt,omitempty"`
	SSHUser                      string                             `json:"sshUser"`
	SSHPort                      string                             `json:"sshPort"`
	SSHFallbackPorts             []string                           `json:"sshFallbackPorts,omitempty"`
	SSHKey                       string                             `json:"sshKey"`
	LastTouchedAt                string                             `json:"lastTouchedAt,omitempty"`
	IdleFor                      string                             `json:"idleFor,omitempty"`
	IdleTimeout                  string                             `json:"idleTimeout,omitempty"`
	ExpiresAt                    string                             `json:"expiresAt,omitempty"`
	CleanupStatus                string                             `json:"cleanupStatus,omitempty"`
	ProviderCleanup              *ProviderCleanupEvidence           `json:"providerCleanup,omitempty"`
	CleanupStartedAt             string                             `json:"cleanupStartedAt,omitempty"`
	CleanupCompletedAt           string                             `json:"cleanupCompletedAt,omitempty"`
	CleanupError                 string                             `json:"cleanupError,omitempty"`
	CleanupRetryAt               string                             `json:"cleanupRetryAt,omitempty"`
	CleanupRefusedSince          string                             `json:"cleanupRefusedSince,omitempty"`
	CleanupBlockedAt             string                             `json:"cleanupBlockedAt,omitempty"`
	DeferredCleanupBlocked       *CoordinatorDeferredCleanupBlocked `json:"deferredCleanupBlocked,omitempty"`
	ReleaseDeletesServer         *bool                              `json:"releaseDeletesServer,omitempty"`
	FailureError                 string                             `json:"failureError,omitempty"`
	ProvisioningPhase            string                             `json:"provisioningPhase,omitempty"`
	ProvisioningResourceMayExist *bool                              `json:"provisioningResourceMayExist,omitempty"`
	ProvisioningFailureRetryable *bool                              `json:"provisioningFailureRetryable,omitempty"`
	Labels                       map[string]string                  `json:"labels,omitempty"`
	ProviderMetadata             map[string]any                     `json:"providerMetadata,omitempty"`
	HasHost                      bool                               `json:"hasHost"`
	Ready                        bool                               `json:"ready"`
	Telemetry                    *LeaseTelemetry                    `json:"telemetry,omitempty"`
	TelemetryHistory             []*LeaseTelemetry                  `json:"telemetryHistory,omitempty"`
}

type statusView = StatusView

func (a App) leaseStatus(ctx context.Context, cfg Config, id string) (statusView, error) {
	return a.leaseStatusWithRequest(ctx, cfg, StatusRequest{Options: leaseOptionsFromConfig(cfg), ID: id}, false)
}

func (a App) leaseStatusWithRequest(
	ctx context.Context,
	cfg Config,
	req StatusRequest,
	includeDiagnostics bool,
) (statusView, error) {
	backend, err := loadBackend(cfg, runtimeForApp(a))
	if err != nil {
		return statusView{}, err
	}
	if statusBackend, ok := backend.(interface {
		Status(context.Context, StatusRequest) (statusView, error)
	}); ok {
		return statusBackend.Status(ctx, req)
	}
	if delegated, ok := backend.(DelegatedRunBackend); ok {
		return delegated.Status(ctx, req)
	}
	sshBackend, ok := backend.(SSHLeaseBackend)
	if !ok {
		return statusView{}, Exit(2, "provider=%s does not support status", backend.Spec().Name)
	}
	lease, err := sshBackend.Resolve(ctx, ResolveRequest{Options: req.Options, ID: req.ID, StatusOnly: true, NoLocalStateMutations: true, IncludeDiagnostics: includeDiagnostics})
	if err != nil {
		return statusView{}, err
	}
	return statusViewFromLeaseTarget(ctx, cfg, lease)
}

func (a App) resolveLeaseTargetForRepo(ctx context.Context, cfg Config, id string, repo Repo, reclaim bool) (Server, SSHTarget, string, error) {
	return a.resolveLeaseTargetForRepoWithConfig(ctx, &cfg, id, repo, reclaim)
}

func (a App) resolveLeaseTargetForRepoWithConfig(ctx context.Context, cfg *Config, id string, repo Repo, reclaim bool) (Server, SSHTarget, string, error) {
	return a.resolveLeaseTargetWithRequestConfig(ctx, cfg, ResolveRequest{Repo: repo, ID: id, Reclaim: reclaim})
}

func (a App) resolveLeaseTargetWithRequestConfig(ctx context.Context, cfg *Config, req ResolveRequest) (Server, SSHTarget, string, error) {
	return a.resolveSSHTargetWithRequestConfig(ctx, cfg, req, false)
}

func (a App) resolveLoginTargetWithRequestConfig(ctx context.Context, cfg *Config, req ResolveRequest) (Server, SSHTarget, string, error) {
	return a.resolveSSHTargetWithRequestConfig(ctx, cfg, req, true)
}

func (a App) resolveSSHTargetWithRequestConfig(ctx context.Context, cfg *Config, req ResolveRequest, allowLoginOnly bool) (Server, SSHTarget, string, error) {
	lease, err := a.resolveSSHLeaseWithRequestConfig(ctx, cfg, req, allowLoginOnly)
	if err != nil {
		return Server{}, SSHTarget{}, "", err
	}
	return lease.Server, lease.SSH, lease.LeaseID, nil
}

func (a App) resolveSSHLeaseWithRequestConfig(ctx context.Context, cfg *Config, req ResolveRequest, allowLoginOnly bool) (LeaseTarget, error) {
	if cfg == nil {
		return LeaseTarget{}, Exit(2, "lease target config is required")
	}
	cfg.claimLegacyRoot = req.Repo.LegacyRoot
	if err := autoRouteExternalLeaseForConfig(cfg, req.ID); err != nil {
		return LeaseTarget{}, err
	}
	backend, err := loadBackend(*cfg, runtimeForApp(a))
	if err != nil {
		return LeaseTarget{}, err
	}
	sshBackend, ok := backend.(SSHLoginBackend)
	if !ok {
		return LeaseTarget{}, Exit(2, "provider=%s does not expose an SSH target", backend.Spec().Name)
	}
	if !allowLoginOnly {
		if _, ok := backend.(SSHLeaseBackend); !ok {
			return LeaseTarget{}, Exit(2, "provider=%s exposes SSH login only, not a Crabbox-managed SSH lease", backend.Spec().Name)
		}
	}
	req.Options = leaseOptionsFromConfig(*cfg)
	req.Options.ProviderScope = providerClaimScope(backend.Spec().Name, *cfg)
	if req.SSHKEXPolicy != SSHKEXProviderDefault {
		if _, err := req.SSHKEXPolicy.algorithm(); err != nil {
			return LeaseTarget{}, err
		}
		policyBackend, ok := backend.(SSHLoginPolicyBackend)
		if !allowLoginOnly || !ok {
			return LeaseTarget{}, &SSHKEXPolicyError{Policy: req.SSHKEXPolicy, Implementation: "provider=" + backend.Spec().Name, Reason: "explicit login policy is unsupported"}
		}
		if err := policyBackend.ValidateSSHLoginPolicy(ctx, req, req.SSHKEXPolicy); err != nil {
			return LeaseTarget{}, err
		}
	}
	var lease LeaseTarget
	if req.NoLocalStateMutations {
		lease, err = sshBackend.Resolve(ctx, req)
		if err == nil {
			err = ValidateLeaseTargetProviderIdentity(lease, req.ExpectedProviderIdentity)
		}
	} else {
		lease, err = resolveSSHLeaseTarget(ctx, sshBackend, req)
	}
	if err != nil {
		return LeaseTarget{}, err
	}
	if err := validateResolvedLeasePlatform(*cfg, lease.Server); err != nil {
		return LeaseTarget{}, err
	}
	applyResolvedLeaseConfig(cfg, lease.Server, &lease.SSH)
	if err := bindSSHLoginPolicy(ctx, &lease.SSH, req.SSHKEXPolicy); err != nil {
		return LeaseTarget{}, err
	}
	return lease, nil
}

func resolveSSHLeaseTarget(ctx context.Context, backend SSHLoginBackend, req ResolveRequest) (LeaseTarget, error) {
	claimsBefore, err := snapshotLeaseClaimsContext(ctx)
	if err != nil {
		return LeaseTarget{}, err
	}
	lease, err := backend.Resolve(ctx, req)
	if err != nil {
		return LeaseTarget{}, err
	}
	resolvedLeaseID := lease.LeaseID
	resolvedClaimExistedBefore := false
	for _, claim := range claimsBefore.claims {
		if claim.LeaseID == resolvedLeaseID {
			resolvedClaimExistedBefore = true
			break
		}
	}
	claimBefore, claimExistedBefore, err := resolvedLeaseClaimBefore(claimsBefore, backend.Spec().Name, req.Options.ProviderScope, req.ID, lease)
	if err != nil {
		return LeaseTarget{}, err
	}
	expectedRepoRoot := strings.TrimSpace(req.Repo.Root)
	if expectedRepoRoot == "" && claimExistedBefore {
		expectedRepoRoot = strings.TrimSpace(claimBefore.RepoRoot)
	}
	if claimExistedBefore {
		if !resolvedLeaseClaimIdentityCompatible(claimBefore, lease.Server) {
			return LeaseTarget{}, Exit(2, "lease %s has an incompatible provider identity; refusing to rebind resolved access", claimBefore.LeaseID)
		}
		leaseIDChanged := lease.LeaseID != claimBefore.LeaseID
		var discardedClaim leaseClaim
		discardedClaimExists := false
		if leaseIDChanged && !resolvedClaimExistedBefore && validLeaseClaimID(resolvedLeaseID) {
			resolvedClaim, resolvedClaimExists, err := ReadLeaseClaimWithPresence(resolvedLeaseID)
			if err != nil {
				return LeaseTarget{}, err
			}
			if resolvedClaimExists {
				if !resolvedLeaseClaimAttestsResult(resolvedClaim, lease.Server, expectedRepoRoot, req.Options.ProviderScope) {
					return LeaseTarget{}, Exit(2, "lease %s claim changed during resolve; retry", resolvedLeaseID)
				}
				discardedClaim = resolvedClaim
				discardedClaimExists = true
			}
		}
		lease.LeaseID = claimBefore.LeaseID
		lease.Server.Labels = cloneStringMap(lease.Server.Labels)
		if lease.Server.Labels == nil {
			lease.Server.Labels = map[string]string{}
		}
		lease.Server.Labels["lease"] = claimBefore.LeaseID
		if claimBefore.Slug != "" {
			lease.Server.Labels["slug"] = claimBefore.Slug
		}
		if rebinder, ok := backend.(ResolvedLeaseTargetRebinder); ok && leaseIDChanged && !req.ReleaseOnly {
			if err := rebinder.RebindResolvedLeaseTarget(&lease, claimBefore.LeaseID); err != nil {
				return LeaseTarget{}, err
			}
		}
		if leaseIDChanged && !resolvedClaimExistedBefore && validLeaseClaimID(resolvedLeaseID) {
			if aliasKeyPath, err := TestboxKeyPath(resolvedLeaseID); !req.ReleaseOnly && err == nil && lease.SSH.Key == aliasKeyPath {
				return LeaseTarget{}, Exit(2, "lease %s resolved to %s but the canonical stored SSH key is unavailable", resolvedLeaseID, claimBefore.LeaseID)
			}
			if discardedClaimExists {
				if err := RemoveLeaseClaimIfUnchanged(resolvedLeaseID, discardedClaim); err != nil {
					return LeaseTarget{}, err
				}
				RemoveStoredTestboxKey(resolvedLeaseID)
			}
		}
	}
	var claimAfter leaseClaim
	claimExistsAfter := false
	if lease.LeaseID != "" {
		if claimAfter, claimExistsAfter, err = ReadLeaseClaimWithPresence(lease.LeaseID); err != nil {
			return LeaseTarget{}, err
		}
	}
	lease.Server.claimSnapshotSet = true
	if claimExistsAfter && ((claimExistedBefore && reflect.DeepEqual(claimBefore, claimAfter)) ||
		(claimExistedBefore && resolvedLeaseClaimMutationAttests(claimBefore, claimAfter, lease.Server, expectedRepoRoot)) ||
		(!claimExistedBefore && resolvedLeaseClaimAttestsResult(claimAfter, lease.Server, expectedRepoRoot, req.Options.ProviderScope))) {
		lease.Server.claimSnapshot = cloneLeaseClaim(claimAfter)
		lease.Server.claimSnapshotExists = true
	} else if claimExistedBefore {
		lease.Server.claimSnapshot = cloneLeaseClaim(claimBefore)
		lease.Server.claimSnapshotExists = true
	}
	return lease, nil
}

func resolvedLeaseClaimBefore(snapshot leaseClaimsSnapshot, provider, providerScope, identifier string, lease LeaseTarget) (leaseClaim, bool, error) {
	provider = canonicalClaimProvider(provider)
	providerScope = strings.TrimSpace(providerScope)
	for _, id := range []string{lease.LeaseID, identifier} {
		if err := snapshot.invalid[id]; err != nil {
			return leaseClaim{}, false, err
		}
	}
	providerMatches := func(claim leaseClaim) bool {
		claimProvider := canonicalClaimProvider(claim.Provider)
		return claimProvider == "" || claimProvider == provider
	}
	scopeMatches := func(claim leaseClaim) bool {
		return strings.TrimSpace(claim.ProviderScope) == providerScope
	}
	for _, claim := range snapshot.claims {
		if providerMatches(claim) && claim.LeaseID == lease.LeaseID &&
			(strings.TrimSpace(claim.ProviderScope) == "" || providerScope == "" || scopeMatches(claim)) {
			return cloneLeaseClaim(claim), true, nil
		}
	}
	findUnique := func(match func(leaseClaim) bool) (leaseClaim, bool, error) {
		var found leaseClaim
		for _, claim := range snapshot.claims {
			if !providerMatches(claim) || !match(claim) {
				continue
			}
			if found.LeaseID != "" && found.LeaseID != claim.LeaseID {
				return leaseClaim{}, false, Exit(2, "multiple provider=%s claims match resolved lease %s", provider, firstNonBlank(lease.LeaseID, identifier))
			}
			found = cloneLeaseClaim(claim)
		}
		return found, found.LeaseID != "", nil
	}
	if lease.Server.CloudID != "" {
		if claim, ok, err := findUnique(func(candidate leaseClaim) bool {
			return canonicalClaimProvider(candidate.Provider) == provider && scopeMatches(candidate) && candidate.CloudID == lease.Server.CloudID
		}); err != nil || ok {
			return claim, ok, err
		}
	}
	return findUnique(func(candidate leaseClaim) bool {
		if candidate.LeaseID == identifier {
			return strings.TrimSpace(candidate.ProviderScope) == "" || providerScope == "" || scopeMatches(candidate)
		}
		slug := NormalizeLeaseSlug(identifier)
		if slug != "" && NormalizeLeaseSlug(candidate.Slug) == slug {
			return scopeMatches(candidate) &&
				(candidate.CloudID == "" || lease.Server.CloudID == "" || candidate.CloudID == lease.Server.CloudID)
		}
		return canonicalClaimProvider(candidate.Provider) == provider && scopeMatches(candidate) && candidate.CloudID == identifier
	})
}

func resolvedLeaseClaimIdentityCompatible(claim leaseClaim, server Server) bool {
	// Missing identities remain unknown; compatibility alone does not attest ownership.
	return (claim.CloudID == "" || server.CloudID == "" || claim.CloudID == server.CloudID) &&
		(claim.CloudImmutableID == "" || server.ImmutableID == "" || claim.CloudImmutableID == server.ImmutableID) &&
		(claim.CloudNumericID == 0 || server.ID == 0 || claim.CloudNumericID == server.ID)
}

func resolvedLeaseClaimAttestsResult(claim leaseClaim, server Server, expectedRepoRoot, expectedProviderScope string) bool {
	claimProvider := canonicalClaimProvider(claim.Provider)
	serverProvider := canonicalClaimProvider(firstNonBlank(server.Labels["provider"], server.Provider))
	claimState := strings.ToLower(strings.TrimSpace(claim.Labels["state"]))
	serverState := strings.ToLower(strings.TrimSpace(firstNonBlank(server.Labels["state"], server.Status)))
	return (claimProvider == "" || serverProvider == "" || claimProvider == serverProvider) &&
		(strings.TrimSpace(expectedProviderScope) == "" || strings.TrimSpace(claim.ProviderScope) == strings.TrimSpace(expectedProviderScope)) &&
		resolvedLeaseClaimIdentityCompatible(claim, server) &&
		resolvedLeaseClaimStateAttests(claimState, serverState) &&
		strings.TrimSpace(claim.RepoRoot) == expectedRepoRoot
}

func resolvedLeaseClaimMutationAttests(before, after leaseClaim, server Server, expectedRepoRoot string) bool {
	if !resolvedLeaseClaimAttestsResult(after, server, expectedRepoRoot, "") {
		return false
	}
	beforeState := strings.TrimSpace(before.Labels["state"])
	afterState := strings.TrimSpace(after.Labels["state"])
	return before.LeaseID == after.LeaseID &&
		(before.Provider == "" || canonicalClaimProvider(before.Provider) == canonicalClaimProvider(after.Provider)) &&
		(before.ProviderScope == "" || before.ProviderScope == after.ProviderScope) &&
		(before.CloudID == "" || before.CloudID == after.CloudID) &&
		(before.Slug == "" || before.Slug == after.Slug) &&
		(beforeState == "" || afterState != "")
}

func resolvedLeaseClaimStateAttests(claimState, serverState string) bool {
	if claimState == "" || claimState == serverState {
		return true
	}
	return (claimState == "ready" && serverState == "leased") ||
		(claimState == "leased" && serverState == "ready")
}

func idleForString(value string, now time.Time) string {
	if value == "" {
		return ""
	}
	touched, ok := parseLeaseLabelTime(value)
	if !ok || touched.After(now) {
		return ""
	}
	return now.Sub(touched).Round(time.Second).String()
}

func IdleForString(value string, now time.Time) string {
	return idleForString(value, now)
}

func redactedSSHUser(cfg Config, server Server, target SSHTarget) string {
	if target.AuthSecret {
		return "<token>"
	}
	if cfg.Provider == "daytona" || server.Provider == "daytona" {
		return "<token>"
	}
	return target.User
}

func formatSecondsDuration(seconds int) string {
	if seconds <= 0 {
		return ""
	}
	return (time.Duration(seconds) * time.Second).String()
}

func addStatusLifetime(state *StatusView, cfg Config) {
	if state.Retention != nil {
		state.MaxLifetime = (time.Duration(state.Retention.ComputeWindowSeconds) * time.Second).String()
		return
	}
	if deadline, err := time.Parse(time.RFC3339, state.ExpiresAt); err == nil {
		state.RemainingLifetime = max(time.Duration(0), time.Until(deadline)).Round(time.Second).String()
	}
	if state.LeasePolicy != nil {
		state.MaxLifetime = formatSecondsDuration(state.LeasePolicy.MaxTTLSeconds)
	} else if state.ExpiresAt != "" {
		if provider, err := ProviderFor(state.Provider); err == nil && !ShouldUseCoordinator(cfg, provider.Spec()) {
			state.MaxLifetime = EffectiveMaxTTL(cfg).String()
		}
	}
}

func printStatusLifetime(out io.Writer, state StatusView) {
	if state.RemainingLifetime != "" {
		fmt.Fprintf(out, "remaining_lifetime=%s max_lifetime=%s", state.RemainingLifetime, blank(state.MaxLifetime, "-"))
		if state.LeasePolicy != nil {
			fmt.Fprintf(out, " runtime_extension=%t", state.LeasePolicy.RuntimeExtension)
		}
		fmt.Fprintln(out)
	}
}

func printStatusCleanup(out io.Writer, state StatusView) {
	if state.CleanupStatus == "pending" || state.CleanupStartedAt != "" {
		return
	}
	if state.CleanupStatus != "blocked" && cleanupBlockedSummary(state.CleanupBlockedAt, state.CleanupError, state.DeferredCleanupBlocked) == "" {
		return
	}
	if state.CleanupError != "" && state.DeferredCleanupBlocked == nil {
		fmt.Fprintf(out, "cleanup=blocked; automatic retries stopped; coordinator reported: %s\n", state.CleanupError)
		return
	}
	resource := blank(state.ServerID, state.ID)
	if state.DeferredCleanupBlocked != nil {
		resource = state.DeferredCleanupBlocked.Name
	}
	summary := cleanupBlockedSummary(state.CleanupBlockedAt, state.CleanupError, state.DeferredCleanupBlocked)
	if summary == "" {
		summary = "blocked"
	}
	fmt.Fprintf(out, "cleanup=%s; automatic retries stopped; inspect resource %s, delete or restore it, then run crabbox stop --provider %s --id %s again\n", summary, resource, state.Provider, state.ID)
}

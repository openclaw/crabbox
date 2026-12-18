package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

var (
	coordinatorCreateLeaseProgressInterval   = 30 * time.Second
	coordinatorCreateLeaseTimeoutForConfig   = defaultCoordinatorCreateLeaseTimeoutForConfig
	coordinatorCreateLeaseRecoveryTimeout    = 90 * time.Second
	coordinatorCreateLeaseRecoveryInterval   = 5 * time.Second
	coordinatorCanceledCreateRecoveryTimeout = 30 * time.Second
	coordinatorCanceledCreateFinalTimeout    = 30 * time.Second
	coordinatorCreateAttemptID               = newCreateAttemptID
)

type coordinatorLeaseBackend struct {
	spec   ProviderSpec
	cfg    Config
	direct SSHLeaseBackend
	coord  *CoordinatorClient
	rt     Runtime
}

type coordinatorProviderIdentityError struct {
	selectedProvider string
	returnedProvider string
	leaseID          string
}

func (e coordinatorProviderIdentityError) Error() string {
	return fmt.Sprintf(
		"coordinator lease provider identity mismatch: selected_provider=%s returned_provider=%s lease_id=%s",
		blank(e.selectedProvider, "<empty>"),
		blank(e.returnedProvider, "<empty>"),
		blank(e.leaseID, "<empty>"),
	)
}

func (e coordinatorProviderIdentityError) Unwrap() error {
	return Exit(4, "%s", e.Error())
}

func isCoordinatorProviderIdentityError(err error) bool {
	var identityErr coordinatorProviderIdentityError
	return errors.As(err, &identityErr)
}

func canonicalProviderName(name string) (string, error) {
	provider, err := ProviderFor(strings.TrimSpace(name))
	if err != nil {
		return "", err
	}
	return provider.Spec().Name, nil
}

func canonicalProvidersMatch(expected, actual string) bool {
	expected, err := canonicalProviderName(expected)
	if err != nil {
		return false
	}
	actual, err = canonicalProviderName(actual)
	return err == nil && actual == expected
}

func (b *coordinatorLeaseBackend) BeginRunFailureEvidence(ctx context.Context, req RunFailureEvidenceRequest) (RunFailureEvidenceCollector, error) {
	capability, ok := b.direct.(SSHRunFailureEvidenceBackend)
	if !ok {
		return nil, nil
	}
	return capability.BeginRunFailureEvidence(ctx, req)
}

func (b *coordinatorLeaseBackend) AcquireIsExclusiveOneShot() bool { return true }

func (b *coordinatorLeaseBackend) Spec() ProviderSpec { return b.spec }

func (b *coordinatorLeaseBackend) SupportsRequestedLeaseID() bool { return true }

func (b *coordinatorLeaseBackend) SupportsRequestedCheckpointID() bool { return true }

func (b *coordinatorLeaseBackend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

func (b *coordinatorLeaseBackend) validateCoordinatorLeaseProviderIdentity(lease CoordinatorLease) error {
	return b.validateCoordinatorProviderIdentity(lease.ID, lease.Provider)
}

func (b *coordinatorLeaseBackend) validateCoordinatorProviderIdentity(leaseID, returnedProvider string) error {
	selectedProvider := strings.TrimSpace(b.spec.Name)
	if selectedProvider == "" {
		selectedProvider = strings.TrimSpace(b.cfg.Provider)
	}
	return validateCoordinatorProviderIdentity(selectedProvider, leaseID, returnedProvider, true)
}

func validateCoordinatorProviderIdentity(selectedProvider, leaseID, returnedProvider string, allowEmptyReturned bool) error {
	selectedProvider = strings.TrimSpace(selectedProvider)
	returnedProvider = strings.TrimSpace(returnedProvider)
	identityError := func() error {
		return coordinatorProviderIdentityError{
			selectedProvider: selectedProvider,
			returnedProvider: returnedProvider,
			leaseID:          strings.TrimSpace(leaseID),
		}
	}
	selectedProvider, err := canonicalProviderName(selectedProvider)
	if err != nil {
		return identityError()
	}
	if returnedProvider == "" && allowEmptyReturned {
		return nil
	}
	if canonicalProvidersMatch(selectedProvider, returnedProvider) {
		return nil
	}
	return identityError()
}

func (b *coordinatorLeaseBackend) expectedProvider() (string, error) {
	selectedProvider := strings.TrimSpace(b.spec.Name)
	if selectedProvider == "" {
		selectedProvider = strings.TrimSpace(b.cfg.Provider)
	}
	return canonicalProviderName(selectedProvider)
}

func (b *coordinatorLeaseBackend) coordinatorLeaseTargetForConfig(lease CoordinatorLease, cfg Config, coord *CoordinatorClient, releaseOnly bool) (LeaseTarget, error) {
	if err := b.validateCoordinatorLeaseProviderIdentity(lease); err != nil {
		return LeaseTarget{}, err
	}
	lease, err := selectCoordinatorLeaseSSHPort(lease, cfg)
	if err != nil {
		return LeaseTarget{}, err
	}
	server, target, leaseID := leaseToServerTarget(lease, cfg)
	if !releaseOnly {
		if err := validateResolvedLeasePlatform(cfg, server); err != nil {
			return LeaseTarget{}, err
		}
	}
	released := coordinatorProviderReleaseConfirmed(lease)
	if released {
		// Confirmed deletion retires guest access, not the release operation. Keep
		// platform metadata for local cleanup without recreating SSH trust.
		target = SSHTarget{TargetOS: target.TargetOS, WindowsMode: target.WindowsMode}
	} else if !releaseOnly {
		if err := prepareCoordinatorLeaseSSH(&target, server.Provider, leaseID); err != nil {
			return LeaseTarget{}, err
		}
	}
	result := LeaseTarget{
		Server:      server,
		SSH:         target,
		LeaseID:     leaseID,
		Coordinator: coord,
	}
	if released {
		result.providerRelease = &leaseReleaseConfirmation{backend: b, leaseID: leaseID}
	}
	return result, nil
}

func prepareCoordinatorLeaseSSH(target *SSHTarget, provider, leaseID string) error {
	if err := useCoordinatorStoredSSHKey(target, provider, leaseID); err != nil {
		return err
	}
	return prepareLeaseSSHTrust(target, leaseID)
}

func useCoordinatorStoredSSHKey(target *SSHTarget, provider, leaseID string) error {
	if provider == "daytona" {
		return nil
	}
	return UseStoredTestboxKey(target, leaseID)
}

func selectCoordinatorLeaseSSHPort(lease CoordinatorLease, cfg Config) (CoordinatorLease, error) {
	if !IsSSHPortExplicit(&cfg) || lease.Host == "" || coordinatorProviderReleaseConfirmed(lease) {
		return lease, nil
	}
	// Explicit selection pins an advertised route before any SSH delivery;
	// it cannot add endpoints or replay a workload on another port.
	if !slices.Contains(append([]string{lease.SSHPort}, lease.SSHFallbackPorts...), cfg.SSHPort) {
		return CoordinatorLease{}, Exit(2, "SSH port %s is not advertised by coordinator lease %s; select its primary or fallback port, or remove the --ssh-port, ssh.port, or CRABBOX_SSH_PORT override to use automatic selection", cfg.SSHPort, lease.ID)
	}
	lease.SSHPort, lease.SSHFallbackPorts = cfg.SSHPort, []string{}
	return lease, nil
}

func (b *coordinatorLeaseBackend) prepareCoordinatorLeaseAcquisition(lease CoordinatorLease, cfg Config) (LeaseTarget, SSHTarget, error) {
	resolved, err := b.coordinatorLeaseTargetForConfig(lease, cfg, b.coord, false)
	if err != nil {
		return LeaseTarget{}, SSHTarget{}, err
	}
	// Preserve the provider's initial routes separately from workload selection.
	// Do not fill in omitted advertised ports from local fallback defaults.
	authorizedPorts := append([]string{lease.SSHPort}, lease.SSHFallbackPorts...)
	initial := managedWindowsBootstrapTarget(cfg, resolved.SSH, authorizedPorts)
	return resolved, initial, nil
}

func (b *coordinatorLeaseBackend) RebindResolvedLeaseTarget(target *LeaseTarget, leaseID string) error {
	if rebinder, ok := b.direct.(ResolvedLeaseTargetRebinder); ok {
		return rebinder.RebindResolvedLeaseTarget(target, leaseID)
	}
	return nil
}

func (b *coordinatorLeaseBackend) Acquire(ctx context.Context, req AcquireRequest) (LeaseTarget, error) {
	if validator, ok := b.direct.(CoordinatorAcquireValidator); ok {
		if err := validator.ValidateCoordinatorAcquire(); err != nil {
			return LeaseTarget{}, err
		}
	}
	claim, checkpointBacked := checkpointLeaseClaimFromContext(ctx)
	if req.RequestedLeaseID != "" && ((req.RequestedCheckpointID != "") != checkpointBacked || checkpointBacked && req.RequestedCheckpointID != claim.CheckpointID) {
		return LeaseTarget{}, Exit(2, "fixed coordinator checkpoint acquisition requires its exact checkpoint use context")
	}
	if strings.TrimSpace(req.RequestedLeaseID) != "" {
		acquired, err := b.acquireOnceWithLeaseID(ctx, req.Keep, strings.TrimSpace(req.RequestedLeaseID), req.RequestedSlug)
		if err != nil {
			return LeaseTarget{}, err
		}
		if req.OnAcquired != nil {
			if err := req.OnAcquired(acquired); err != nil {
				return LeaseTarget{}, fmt.Errorf("acknowledge fixed coordinator acquisition: %w", err)
			}
		}
		return acquired, nil
	}
	lease, err := acquireAttemptsRetry(b.rt, req.Keep, func() (LeaseTarget, error) {
		return b.acquireOnce(ctx, req.Keep, req.RequestedSlug)
	})
	if err == nil {
		return lease, nil
	}
	fallback, ok := b.direct.(CoordinatorAcquisitionFallback)
	if !ok {
		return lease, err
	}
	name, retry := fallback.AcquisitionFallback(err)
	if !retry {
		return lease, err
	}
	cfg := b.cfg
	cfg.Provider = name
	cfg.Serve.Fallback = ""
	if !cfg.ServerTypeExplicit {
		cfg.ServerType = ""
	}
	if defaultsErr := applyProviderConfigDefaults(&cfg); defaultsErr != nil {
		return LeaseTarget{}, defaultsErr
	}
	candidate, loadErr := loadBackend(cfg, b.rt)
	if loadErr != nil {
		return LeaseTarget{}, loadErr
	}
	alternate, ok := candidate.(*coordinatorLeaseBackend)
	if !ok {
		return LeaseTarget{}, Exit(2, "capacity fallback requires a brokered SSH-lease provider")
	}
	fmt.Fprintf(b.rt.Stderr, "capacity unavailable on %s; retrying acquisition once with provider=%s\n", b.spec.Name, alternate.spec.Name)
	// A single attempt prevents fallback chains and repeated acquisitions.
	lease, err = alternate.acquireOnce(ctx, req.Keep, req.RequestedSlug)
	if err == nil {
		*b = *alternate
	}
	return lease, err
}

func (b *coordinatorLeaseBackend) acquireOnce(ctx context.Context, keep bool, requestedSlug string) (LeaseTarget, error) {
	return b.acquireOnceWithLeaseID(ctx, keep, "", requestedSlug)
}

func (b *coordinatorLeaseBackend) acquireOnceWithLeaseID(ctx context.Context, keep bool, requestedLeaseID, requestedSlug string) (LeaseTarget, error) {
	leaseID := requestedLeaseID
	if leaseID == "" {
		leaseID = NewLeaseID()
	}
	var slug string
	var err error
	if requestedLeaseID != "" {
		slug = NormalizeLeaseSlug(requestedSlug)
		if slug == "" {
			slug = NewLeaseSlug(leaseID)
		}
	} else {
		slug, err = AllocateClaimLeaseSlugContext(ctx, leaseID, requestedSlug)
		if err != nil {
			return LeaseTarget{}, err
		}
	}
	var keyPath, publicKey string
	keyAction := func() error {
		var keyErr error
		keyPath, publicKey, keyErr = EnsureTestboxKeyForConfig(b.cfg, leaseID)
		return keyErr
	}
	if requestedLeaseID != "" {
		err = withLeaseIDOperationLock(leaseID, keyAction)
	} else {
		err = keyAction()
	}
	if err != nil {
		return LeaseTarget{}, err
	}
	cfg := b.cfg
	cfg.SSHKey = keyPath
	cfg.ProviderKey = ProviderKeyForLease(leaseID)
	if cfg.Tailscale.Enabled && cfg.Tailscale.Hostname == "" {
		cfg.Tailscale.Hostname = cfg.Tailscale.HostnameTemplate
	}
	cfg.AWSSSHCIDRsPinned = len(cfg.AWSSSHCIDRs) > 0
	ensureCoordinatorAWSSSHCIDRs(ctx, &cfg)
	fmt.Fprintf(b.rt.Stderr, "coordinator lease class=%s preferred_type=%s keep=%v slug=%s idle_timeout=%s ttl=%s\n", cfg.Class, cfg.ServerType, keep, slug, cfg.IdleTimeout, cfg.TTL)
	lease, err := b.createCoordinatorLeaseWithProgressMode(ctx, cfg, publicKey, keep, leaseID, slug, requestedLeaseID != "")
	if err != nil {
		if requestedLeaseID == "" {
			if isCoordinatorStaleInstanceCleanedError(err) {
				return LeaseTarget{}, err
			}
			if isCoordinatorStaleInstanceCleanedSignal(err) {
				return LeaseTarget{}, coordinatorStaleInstanceCleanedError{err: err}
			}
		}
		return LeaseTarget{}, err
	}
	if err := validateCoordinatorLeaseCapabilities(cfg, lease); err != nil {
		if requestedLeaseID == "" {
			cleanupLeaseID := blank(lease.ID, leaseID)
			released, releaseErr := releaseCoordinatorLeaseResult(context.Background(), b.coord, cleanupLeaseID, cfg.Provider)
			reportCoordinatorAcquisitionRollback(b.rt.Stderr, cleanupLeaseID, "capability mismatch", released, releaseErr)
		}
		return LeaseTarget{}, err
	}
	resolvedLease, initialTarget, err := b.prepareCoordinatorLeaseAcquisition(lease, cfg)
	if err != nil {
		if requestedLeaseID == "" {
			cleanupLeaseID := blank(lease.ID, leaseID)
			released, releaseErr := releaseCoordinatorLeaseResult(context.Background(), b.coord, cleanupLeaseID, cfg.Provider)
			reportCoordinatorAcquisitionRollback(b.rt.Stderr, cleanupLeaseID, "SSH trust preparation error", released, releaseErr)
		}
		return LeaseTarget{}, err
	}
	server, target, leaseID := resolvedLease.Server, resolvedLease.SSH, resolvedLease.LeaseID
	fmt.Fprintf(b.rt.Stderr, "leased %s slug=%s server=%d type=%s ip=%s via coordinator\n", leaseID, blank(lease.Slug, "-"), server.ID, server.ServerType.Name, target.Host)
	writeCoordinatorLeaseProvisioningDetails(b.rt.Stderr, lease)
	if summary := coordinatorFallbackSummary(lease); summary != "" {
		fmt.Fprintf(b.rt.Stderr, "fallback resolved %s\n", summary)
	}
	for _, line := range coordinatorCapacityHintLines(lease) {
		fmt.Fprintf(b.rt.Stderr, "capacity hint %s\n", line)
	}
	observations := &creationObservations{}
	if cfg.TargetOS == targetLinux {
		ctx = context.WithValue(ctx, creationObservationsKey{}, observations)
	}
	ctx = WithCheckpointReadinessLifetime(ctx, server)
	waitCtx, cancelWait := context.WithCancelCause(ctx)
	defer cancelWait(nil)
	stopHeartbeat, err := startCoordinatorHeartbeat(waitCtx, b.coord, leaseID, cfg.Provider, cfg.IdleTimeout, nil, leaseTelemetryCollectorForTarget(target), b.rt.Stderr)
	if err != nil {
		return LeaseTarget{}, err
	}
	defer stopHeartbeat()
	stopLeaseWatch := startCoordinatorLeaseWatch(waitCtx, b.coord, leaseID, cancelWait, b.rt.Stderr)
	defer stopLeaseWatch()
	target = bootstrapNetworkTarget(cfg, server, target)
	initialTarget = bootstrapNetworkTarget(cfg, server, initialTarget)
	if err := bootstrapPreparedManagedWindowsDesktop(waitCtx, cfg, &target, initialTarget, publicKey, b.rt.Stderr); err != nil {
		if requestedLeaseID == "" {
			released, releaseErr := releaseCoordinatorLeaseResult(context.Background(), b.coord, leaseID, cfg.Provider)
			reportCoordinatorAcquisitionRollback(b.rt.Stderr, leaseID, "bootstrap error", released, releaseErr)
		}
		return LeaseTarget{}, err
	}
	if _, fixedWait := checkpointReadinessFromContext(ctx); fixedWait {
		if !coordinatorLeaseStillActive(waitCtx, b.coord, leaseID, cancelWait, b.rt.Stderr) {
			return LeaseTarget{}, context.Cause(waitCtx)
		}
		if err := context.Cause(waitCtx); err != nil {
			return LeaseTarget{}, err
		}
	}
	timing := coordinatorRunnerTiming(lease)
	if timing == nil {
		timing = &runnerProviderTiming{}
	}
	timing.Events = append([]CreationEvent(nil), lease.CreationEvents...)
	if cfg.TargetOS == targetLinux {
		recordCreationObservation(ctx, "workspace_ready")
		if marker := readBootstrapComplete(ctx, target); marker != nil {
			observations.events = append(observations.events, *marker)
		}
		timing.Events = append(timing.Events, observations.events...)
		b.coord.recordCreationEvents(ctx, leaseID, cfg.Provider, observations.events)
	}
	return LeaseTarget{
		Server:       server,
		SSH:          target,
		LeaseID:      leaseID,
		Coordinator:  b.coord,
		runnerTiming: timing,
	}, nil
}

func reportCoordinatorAcquisitionRollback(stderr io.Writer, leaseID, reason string, released CoordinatorLease, releaseErr error) {
	if releaseErr != nil {
		fmt.Fprintf(stderr, "warning: release failed after %s for %s: %v\n", reason, leaseID, releaseErr)
		return
	}
	if coordinatorProviderReleaseConfirmed(released) {
		cleanupReleasedCoordinatorLeaseArtifacts(context.Background(), stderr, leaseID)
		return
	}
	state := "returned an unexpected non-final state"
	switch {
	case retainedCoordinatorRelease(released):
		state = "retained the provider resource"
	case coordinatorReleaseCleanupFailed(released):
		state = "reported a cleanup failure or scheduled retry"
	case coordinatorReleaseCleanupPending(released):
		state = "is still pending"
	}
	fmt.Fprintf(stderr, "warning: release after %s for %s did not confirm provider cleanup (%s); local SSH artifacts were preserved\n", reason, leaseID, state)
}

func writeCoordinatorLeaseProvisioningDetails(stderr io.Writer, lease CoordinatorLease) {
	if lease.Image != nil {
		fmt.Fprintf(
			stderr,
			"image selected id=%s source=%s kind=%s region=%s promoted_at=%s\n",
			blank(lease.Image.ID, "-"),
			blank(lease.Image.Source, "-"),
			blank(lease.Image.Kind, "-"),
			blank(lease.Image.Region, "-"),
			blank(lease.Image.PromotedAt, "-"),
		)
	}
	if lease.ProvisioningTiming != nil {
		fmt.Fprintf(
			stderr,
			"provider startup request=%s network_ready=%s bootstrap=%s total=%s\n",
			formatMilliseconds(lease.ProvisioningTiming.RequestMs),
			formatMilliseconds(lease.ProvisioningTiming.NetworkReadyMs),
			formatMilliseconds(lease.ProvisioningTiming.BootstrapMs),
			formatMilliseconds(lease.ProvisioningTiming.TotalMs),
		)
	}
}

func formatMilliseconds(value int64) string {
	if value <= 0 {
		return "-"
	}
	return (time.Duration(value) * time.Millisecond).Round(time.Millisecond).String()
}

func coordinatorRunnerTiming(lease CoordinatorLease) *runnerProviderTiming {
	timing := lease.ProvisioningTiming
	if timing == nil || timing.TotalMs <= 0 {
		return nil
	}
	if phases, ok := coordinatorRunnerPhases(timing.Phases, timing.TotalMs); ok {
		return &runnerProviderTiming{TotalMs: timing.TotalMs, Phases: phases}
	}
	phases, ok := coordinatorLegacyRunnerPhases(timing)
	if !ok {
		phases = []RunnerPhase{{Name: "provider.unattributed", Ms: timing.TotalMs}}
	}
	return &runnerProviderTiming{TotalMs: timing.TotalMs, Phases: phases}
}

func coordinatorRunnerPhases(phases []CoordinatorProvisioningPhase, totalMs int64) ([]RunnerPhase, bool) {
	if len(phases) == 0 || len(phases) > 4 || totalMs <= 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(phases))
	result := make([]RunnerPhase, 0, len(phases)+1)
	remaining := totalMs
	unattributedIndex := -1
	for _, phase := range phases {
		name := strings.TrimSpace(phase.Name)
		if phase.Ms <= 0 || phase.Ms > remaining {
			return nil, false
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, false
		}
		seen[name] = struct{}{}
		runnerName := ""
		switch name {
		case "request":
			runnerName = "provider.request"
		case "network_ready":
			runnerName = "connect.provider"
		case "bootstrap":
			runnerName = "bootstrap.readiness"
		case "unattributed":
			runnerName = "provider.unattributed"
			unattributedIndex = len(result)
		default:
			return nil, false
		}
		result = append(result, RunnerPhase{Name: runnerName, Ms: phase.Ms})
		remaining -= phase.Ms
	}
	if remaining > 0 {
		if unattributedIndex >= 0 {
			result[unattributedIndex].Ms += remaining
		} else {
			result = append(result, RunnerPhase{Name: "provider.unattributed", Ms: remaining})
		}
	}
	return result, true
}

func coordinatorLegacyRunnerPhases(timing *CoordinatorProvisioningTiming) ([]RunnerPhase, bool) {
	if timing == nil || timing.TotalMs <= 0 ||
		timing.RequestMs < 0 || timing.NetworkReadyMs < 0 || timing.BootstrapMs < 0 {
		return nil, false
	}
	remaining := timing.TotalMs
	result := make([]RunnerPhase, 0, 4)
	appendPhase := func(name string, ms int64) bool {
		if ms == 0 {
			return true
		}
		if ms > remaining {
			return false
		}
		result = append(result, RunnerPhase{Name: name, Ms: ms})
		remaining -= ms
		return true
	}
	if !appendPhase("provider.request", timing.RequestMs) ||
		!appendPhase("connect.provider", timing.NetworkReadyMs) ||
		!appendPhase("bootstrap.readiness", timing.BootstrapMs) {
		return nil, false
	}
	if remaining > 0 {
		result = append(result, RunnerPhase{Name: "provider.unattributed", Ms: remaining})
	}
	return result, true
}

func (b *coordinatorLeaseBackend) createCoordinatorLeaseWithProgress(ctx context.Context, cfg Config, publicKey string, keep bool, leaseID, slug string) (CoordinatorLease, error) {
	return b.createCoordinatorLeaseWithProgressMode(ctx, cfg, publicKey, keep, leaseID, slug, false)
}

func (b *coordinatorLeaseBackend) createCoordinatorLeaseWithProgressMode(ctx context.Context, cfg Config, publicKey string, keep bool, leaseID, slug string, fixed bool) (lease CoordinatorLease, err error) {
	defer func() {
		if err == nil && lease.PolicyNotice != "" {
			fmt.Fprintln(b.rt.Stderr, lease.PolicyNotice)
		}
		if err == nil && lease.PricingFallback != nil {
			fmt.Fprintf(b.rt.Stderr, "warning: cost estimate fallback reason=%s: %s\n", lease.PricingFallback.Reason, lease.PricingFallback.Message)
		}
	}()
	started := time.Now()
	timeout := coordinatorCreateLeaseTimeoutForConfig(cfg)
	createCtx, cancelCreate := context.WithTimeout(ctx, timeout)
	defer cancelCreate()

	createAttemptID := ""
	if !fixed {
		createAttemptID = coordinatorCreateAttemptID()
	}
	// Progress must continue through replay and activation, including stalled GETs.
	// Keep writes serialized and join the reporter before returning to the caller.
	progressBackend := *b
	progressBackend.rt.Stderr = &synchronizedFanoutWriter{writers: []io.Writer{b.rt.Stderr}}
	b = &progressBackend
	progressCtx, stopProgress := context.WithCancel(createCtx)
	progressDone := make(chan struct{})
	var phase atomic.Value
	phase.Store("awaiting-response")
	observe := func(lease CoordinatorLease) {
		phase.Store(blank(lease.ProvisioningPhase, lease.State))
	}
	go func() {
		defer close(progressDone)
		ticker := time.NewTicker(coordinatorCreateLeaseProgressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				fmt.Fprintf(b.rt.Stderr, "waiting for coordinator lease provider=%s slug=%s elapsed=%s timeout=%s phase=%q\n", cfg.Provider, slug, time.Since(started).Round(time.Second), timeout, phase.Load())
			case <-progressCtx.Done():
				return
			}
		}
	}()
	cancelOnError := false
	identityMismatch := false
	var rejected *coordinatorCreationRejectedError
	defer func() {
		stopProgress()
		<-progressDone
		if identityMismatch {
			lease = CoordinatorLease{}
			return
		}
		if coordinatorResponseErrorCode(err, http.StatusUnprocessableEntity) == "provisioning_failed" {
			// A bound replay can resolve an earlier ambiguous response. The coordinator
			// has persisted terminal failure with no possible allocation to cancel.
			lease = CoordinatorLease{}
			err = errors.Join(ctx.Err(), err)
			return
		}
		if ctx.Err() != nil {
			lease = CoordinatorLease{}
			err = b.canceledCoordinatorLeaseCreateError(ctx, leaseID, slug, createAttemptID, fixed, err)
			return
		}
		if createCtx.Err() != nil {
			lease = CoordinatorLease{}
			err = errors.Join(coordinatorCreateLeaseTimeoutError(cfg, leaseID, slug, timeout), definitiveCoordinatorCreateError(err))
			cancelOnError = true
		}
		if err != nil {
			lease = CoordinatorLease{}
			if !fixed && cancelOnError {
				err = b.abandonUnrecoveredCoordinatorLeaseCreate(ctx, leaseID, slug, createAttemptID, err)
				err = errors.Join(ctx.Err(), err)
			}
			if rejected != nil && createCtx.Err() == nil {
				err = *rejected
			}
		}
	}()

	create := func(requestCtx context.Context) (created CoordinatorLease, createErr error) {
		if fixed {
			created, createErr = b.coord.EnsureLease(requestCtx, cfg, publicKey, keep, leaseID, slug)
		} else {
			created, createErr = b.coord.CreateLeaseWithAttempt(requestCtx, cfg, publicKey, keep, leaseID, slug, createAttemptID)
		}
		if createErr == nil {
			observe(created)
		}
		return created, createErr
	}
	rebound := false
	lease, err = create(createCtx)
	if err != nil {
		if fixed {
			// Only the first response can establish rejection. Recovery can return
			// the same HTTP error after an earlier create may have committed.
			rejected = qualifyCoordinatorCreationRejection(cfg, leaseID, err)
		}
		cancelOnError = coordinatorCreateLeaseErrorMayHaveCommitted(err) ||
			(isCoordinatorStaleInstanceError(err) && !isCoordinatorStaleInstanceCleanedSignal(err))
		if coordinatorCreateLeaseErrorCanReplay(err) && createCtx.Err() == nil {
			lease, err = b.recoverCoordinatorLeaseAfterCreateError(createCtx, leaseID, fixed, create, err)
			rebound = err == nil
		}
		if err != nil {
			return CoordinatorLease{}, err
		}
	}
	identityMismatch = lease.ID != leaseID
	if identityMismatch {
		return CoordinatorLease{}, b.validateCoordinatorLeaseCreateResult(cfg, lease, leaseID)
	}
	if err := createCtx.Err(); err != nil {
		return CoordinatorLease{}, err
	}
	cancelOnError = true
	if err := b.validateCoordinatorLeaseCreateResult(cfg, lease, leaseID); err != nil {
		return CoordinatorLease{}, err
	}
	if cfg.awsRegionOnly {
		fmt.Fprintf(b.rt.Stderr, "region-bound allocation accepted: lease=%s region=%s\n", lease.ID, cfg.AWSRegion)
	}
	if lease.State == "provisioning" {
		// Rebinding only confirms the operation. Readiness uses the original deadline.
		lease, err = b.waitForCoordinatorLeaseActivation(createCtx, cfg, lease.ID, lease, observe)
		identityMismatch = isCoordinatorLeaseIDConflict(err)
		return lease, err
	}
	if rebound && lease.State == "active" && lease.Host == "" {
		return CoordinatorLease{}, fmt.Errorf("coordinator replay returned active lease %s without an endpoint", lease.ID)
	}
	return lease, coordinatorLeaseProvisioningError(lease)
}

// This marker is attached only after the original fixed create is definitively
// rejected and its acquisition context is still live. Preserve the diagnostic.
type coordinatorCreationRejectedError struct {
	cause            error
	provider         string
	requestedLeaseID string
	reason           string
}

func (e coordinatorCreationRejectedError) Error() string { return e.cause.Error() }
func (e coordinatorCreationRejectedError) Unwrap() error { return e.cause }

// Keep the diagnostic body (including its existing size limit) independent of
// this optional header. Unknown, combined or repeated values are not evidence.
func knownCreationRejectionReason(values []string) string {
	if len(values) == 1 {
		switch values[0] {
		case "active_lease_limit", "monthly_budget", "price_unverifiable":
			return values[0]
		}
	}
	return ""
}

func qualifyCoordinatorCreationRejection(cfg Config, leaseID string, err error) *coordinatorCreationRejectedError {
	// Require the original typed response, not one cause of a joined transport,
	// cancellation, or other ambiguous failure.
	response, ok := err.(CoordinatorHTTPError)
	if !ok || !response.responseComplete || !response.responseUnredirected ||
		!canonicalLeaseIDPattern.MatchString(leaseID) || response.Method != http.MethodPut ||
		response.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	path := "/v1/leases/" + leaseID
	if cfg.awsRegionOnly {
		path += "/region-bound"
	} else if hasCapacityMinimums(cfg) {
		path += "/resource-constrained"
	}
	if response.Path != path {
		return nil
	}
	duplicate, decodeErr := JSONHasDuplicateKeys(json.NewDecoder(strings.NewReader(response.Message)))
	if duplicate || decodeErr != nil {
		return nil
	}
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(response.Message), &body) != nil {
		return nil
	}
	var code string
	if json.Unmarshal(body["error"], &code) != nil || code != "cost_limit_exceeded" {
		return nil
	}
	provider, providerErr := canonicalProviderName(cfg.Provider)
	if providerErr != nil {
		return nil
	}
	return &coordinatorCreationRejectedError{cause: err, provider: provider, requestedLeaseID: leaseID, reason: response.creationRejectionReason}
}

type coordinatorLeaseIDConflict struct{ err error }

func (e coordinatorLeaseIDConflict) Error() string { return e.err.Error() }
func (e coordinatorLeaseIDConflict) Unwrap() error { return e.err }
func isCoordinatorLeaseIDConflict(err error) bool {
	var conflict coordinatorLeaseIDConflict
	return errors.As(err, &conflict)
}

func (b *coordinatorLeaseBackend) validateCoordinatorLeaseCreateResult(cfg Config, lease CoordinatorLease, requestedLeaseID string) error {
	if lease.ID != requestedLeaseID {
		return coordinatorLeaseIDConflict{err: Exit(4, "lease_id_conflict: coordinator returned lease %s (slug %s) for operation %s; no bootstrap or cleanup was attempted", blank(lease.ID, "<empty>"), blank(lease.Slug, "-"), requestedLeaseID)}
	}
	if strings.TrimSpace(lease.ID) == "" {
		return Exit(4, "coordinator create returned an empty canonical lease id for operation %s", requestedLeaseID)
	}
	if err := b.validateCoordinatorLeaseProviderIdentity(lease); err != nil {
		return err
	}
	if cfg.awsRegionOnly {
		if lease.Provider != "aws" {
			return Exit(4, "region-bound lease %s must return an explicit AWS provider", lease.ID)
		}
		if !strings.EqualFold(lease.Region, cfg.AWSRegion) {
			return Exit(4, "coordinator lease region mismatch: requested=%s returned=%s lease=%s", cfg.AWSRegion, lease.Region, lease.ID)
		}
	}
	if lease.TargetOS != "" && cfg.TargetOS != "" && !strings.EqualFold(lease.TargetOS, cfg.TargetOS) {
		return Exit(4, "coordinator lease target mismatch: requested=%s returned=%s lease=%s", cfg.TargetOS, lease.TargetOS, lease.ID)
	}
	if cfg.TargetOS == targetWindows && cfg.WindowsMode != "" && lease.WindowsMode != "" && lease.WindowsMode != cfg.WindowsMode {
		return Exit(4, "coordinator lease Windows mode mismatch: requested=%s returned=%s lease=%s", cfg.WindowsMode, lease.WindowsMode, lease.ID)
	}
	return nil
}

func (b *coordinatorLeaseBackend) canceledCoordinatorLeaseCreateError(ctx context.Context, leaseID, slug, createAttemptID string, fixed bool, createErr error) error {
	callerErr := ctx.Err()
	definitiveErr := definitiveCoordinatorCreateError(createErr)
	if fixed {
		return errors.Join(callerErr, definitiveErr)
	}
	recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coordinatorCanceledCreateRecoveryTimeout)
	defer cancel()
	fmt.Fprintf(b.rt.Stderr, "warning: coordinator lease create canceled for %s; recording durable create cancellation\n", leaseID)
	if err := b.cancelCoordinatorLeaseCreate(recoverCtx, leaseID, slug, createAttemptID); err != nil {
		return errors.Join(callerErr, definitiveErr, fmt.Errorf("cancel coordinator lease create %s: %w", leaseID, err))
	}
	return errors.Join(callerErr, definitiveErr)
}

func (b *coordinatorLeaseBackend) abandonUnrecoveredCoordinatorLeaseCreate(ctx context.Context, leaseID, slug, createAttemptID string, createErr error) error {
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coordinatorCanceledCreateRecoveryTimeout)
	defer cancel()
	fmt.Fprintf(b.rt.Stderr, "warning: abandoning coordinator create %s; recording durable cancellation\n", leaseID)
	if err := b.cancelCoordinatorLeaseCreate(cancelCtx, leaseID, slug, createAttemptID); err != nil {
		return errors.Join(createErr, fmt.Errorf("cancel unrecovered coordinator lease create %s: %w", leaseID, err))
	}
	if isCoordinatorStaleInstanceError(createErr) {
		return coordinatorStaleInstanceCleanedError{err: createErr}
	}
	return createErr
}

func (b *coordinatorLeaseBackend) cancelCoordinatorLeaseCreate(ctx context.Context, leaseID, slug, createAttemptID string) error {
	ticker := time.NewTicker(coordinatorCreateLeaseRecoveryInterval)
	defer ticker.Stop()
	for {
		result, err := b.coord.CancelLeaseCreate(ctx, leaseID, createAttemptID)
		if err == nil {
			return b.validateCanceledCreateAttestation(result, leaseID, slug, createAttemptID)
		}
		if !coordinatorCancelCreateErrorRetryable(err) {
			return fmt.Errorf("request cancel-create: %w", err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return b.finalCancelCoordinatorLeaseCreate(ctx, leaseID, slug, createAttemptID)
		}
	}
}

func (b *coordinatorLeaseBackend) finalCancelCoordinatorLeaseCreate(expiredCtx context.Context, leaseID, slug, createAttemptID string) error {
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(expiredCtx), coordinatorCanceledCreateFinalTimeout)
	defer cancel()
	result, err := b.coord.CancelLeaseCreate(finalCtx, leaseID, createAttemptID)
	if err != nil {
		return errors.Join(expiredCtx.Err(), fmt.Errorf("final request cancel-create: %w", err))
	}
	return b.validateCanceledCreateAttestation(result, leaseID, slug, createAttemptID)
}

func (b *coordinatorLeaseBackend) validateCanceledCreateAttestation(result CoordinatorCanceledCreateResult, leaseID, slug, createAttemptID string) error {
	attestation := result.CanceledCreate
	if attestation.Version != 1 || attestation.RequestedLeaseID != leaseID || attestation.CreateAttemptID != createAttemptID || attestation.State != "canceled" {
		return fmt.Errorf("coordinator returned mismatched cancel-create attestation for lease %q attempt %q", leaseID, createAttemptID)
	}
	fmt.Fprintf(b.rt.Stderr, "recorded canceled coordinator create %s slug=%s\n", leaseID, slug)
	return nil
}

func coordinatorCancelCreateErrorRetryable(err error) bool {
	if isCoordinatorTransportError(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr CoordinatorHTTPError
	return errors.As(err, &httpErr) &&
		(httpErr.StatusCode == http.StatusRequestTimeout ||
			httpErr.StatusCode == http.StatusTooManyRequests ||
			httpErr.StatusCode >= http.StatusInternalServerError)
}

func definitiveCoordinatorCreateError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || coordinatorCreateLeaseErrorCanReplay(err) {
		return nil
	}
	return fmt.Errorf("create coordinator lease: %w", err)
}

func (b *coordinatorLeaseBackend) recoverCoordinatorLeaseAfterCreateError(
	ctx context.Context,
	leaseID string,
	fixed bool,
	create func(context.Context) (CoordinatorLease, error),
	createErr error,
) (CoordinatorLease, error) {
	recoverCtx, cancel := context.WithTimeout(ctx, coordinatorCreateLeaseRecoveryTimeout)
	defer cancel()
	replay := "token-bound POST"
	if fixed {
		replay = "exact PUT"
	}
	fmt.Fprintf(b.rt.Stderr, "warning: coordinator lease create returned uncertain result for %s; repeating %s: %v\n", leaseID, replay, createErr)
	ticker := time.NewTicker(coordinatorCreateLeaseRecoveryInterval)
	defer ticker.Stop()
	for {
		lease, err := create(recoverCtx)
		if coordinatorResponseErrorCode(err, http.StatusUnprocessableEntity) == "provisioning_failed" {
			return CoordinatorLease{}, err
		}
		if recoverCtx.Err() != nil {
			return CoordinatorLease{}, errors.Join(createErr, recoverCtx.Err(), definitiveCoordinatorCreateError(err))
		}
		if err == nil {
			return lease, nil
		}
		if !coordinatorCreateLeaseErrorCanReplay(err) {
			return CoordinatorLease{}, err
		}
		select {
		case <-ticker.C:
		case <-recoverCtx.Done():
			return CoordinatorLease{}, errors.Join(createErr, recoverCtx.Err())
		}
	}
}

func (b *coordinatorLeaseBackend) waitForCoordinatorLeaseActivation(ctx context.Context, cfg Config, leaseID string, current CoordinatorLease, observe func(CoordinatorLease)) (CoordinatorLease, error) {
	ctx = withCoordinatorPollReads(ctx)
	ticker := time.NewTicker(coordinatorCreateLeaseRecoveryInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return CoordinatorLease{}, err
		}
		if current.State == "active" && current.Host != "" {
			return current, nil
		}
		if err := coordinatorLeaseProvisioningError(current); err != nil {
			return CoordinatorLease{}, err
		}
		select {
		case <-ticker.C:
			lease, err := b.coord.GetLease(ctx, leaseID)
			if err != nil {
				if !coordinatorCreateLeaseErrorMayHaveCommitted(err) {
					return CoordinatorLease{}, err
				}
				continue
			}
			// GET observes the confirmed canonical lease; it cannot remap identity.
			if err := b.validateCoordinatorLeaseCreateResult(cfg, lease, leaseID); err != nil {
				return CoordinatorLease{}, err
			}
			current = lease
			observe(current)
		case <-ctx.Done():
			return CoordinatorLease{}, ctx.Err()
		}
	}
}

type coordinatorLeaseProvisioningStateError struct {
	message string
}

func (e coordinatorLeaseProvisioningStateError) Error() string { return e.message }

func coordinatorLeaseProvisioningError(lease CoordinatorLease) error {
	switch lease.State {
	case "active", "provisioning":
		return nil
	case "failed", "released", "expired":
		message := fmt.Sprintf("coordinator lease %s ended while provisioning: state=%s", lease.ID, lease.State)
		// Provisioning failures retain their cause in cleanupError while a resource may still exist.
		if cause := blank(lease.FailureError, lease.CleanupError); cause != "" {
			message += " error=" + cause
		}
		return coordinatorLeaseProvisioningStateError{message: message}
	default:
		return coordinatorLeaseProvisioningStateError{message: fmt.Sprintf("coordinator lease %s returned unexpected provisioning state %q", lease.ID, lease.State)}
	}
}

func coordinatorCreateLeaseErrorMayHaveCommitted(err error) bool {
	if err == nil {
		return false
	}
	if isCoordinatorStaleInstanceError(err) {
		return false
	}
	if isCoordinatorTransportError(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr CoordinatorHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode >= http.StatusInternalServerError
}

func coordinatorCreateLeaseErrorCanReplay(err error) bool {
	// Tailscale preparation fails before provider dispatch, but its admitted
	// attempt still needs cancellation when an ordinary create is abandoned.
	return coordinatorCreateLeaseErrorMayHaveCommitted(err) &&
		coordinatorResponseErrorCode(err, http.StatusBadGateway) != "tailscale_unavailable"
}

func defaultCoordinatorCreateLeaseTimeoutForConfig(Config) time.Duration {
	return coordinatorHTTPTimeout
}

func coordinatorCreateLeaseTimeoutError(cfg Config, leaseID, slug string, timeout time.Duration) error {
	serverType := blank(cfg.ServerType, "-")
	return fmt.Errorf(
		"timed out waiting for coordinator lease after %s provider=%s target=%s type=%s slug=%s lease=%s; no lease was returned; next_action=check coordinator/cloud logs and retry, then run `crabbox stop --provider %s --target %s --id %s` if a late lease appears: %w",
		timeout,
		cfg.Provider,
		cfg.TargetOS,
		serverType,
		slug,
		leaseID,
		cfg.Provider,
		cfg.TargetOS,
		leaseID,
		context.DeadlineExceeded,
	)
}

func isCoordinatorStaleInstanceError(err error) bool {
	if err == nil {
		return false
	}
	// Terminal canonical operations cannot authorize a fresh allocation, even if
	// their stored provider diagnostic contains an old stale-instance signal.
	var stateErr coordinatorLeaseProvisioningStateError
	if errors.As(err, &stateErr) {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "InvalidInstanceID.NotFound")
}

func isCoordinatorStaleInstanceCleanedSignal(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "crabbox_aws_stale_instance_cleaned") && isCoordinatorStaleInstanceError(err)
}

const coordinatorReleaseResolveTimeout = 10 * time.Second

// Managed reuse shares direct providers' admission transaction: core reads the
// current claim under its lock and publishes once after resolving fresh access.
// Resolve only reads coordinator state and prepares SSH files; it never reenters
// the claim fence or publishes a local claim.
func (b *coordinatorLeaseBackend) ResolveRunLeaseUnderClaim(ctx context.Context, req ResolveRequest, original LeaseClaim) (LeaseTarget, error) {
	if err := AuthorizeCheckpointRelease(original, ""); err != nil {
		return LeaseTarget{}, err
	}
	lease, err := b.Resolve(ctx, req)
	if err != nil {
		return LeaseTarget{}, err
	}
	if !resolvedLeaseClaimIdentityCompatible(original, lease.Server) {
		return LeaseTarget{}, Exit(2, "lease %s has an incompatible provider identity; refusing to rebind resolved access", original.LeaseID)
	}
	return lease, nil
}

func (b *coordinatorLeaseBackend) Resolve(ctx context.Context, req ResolveRequest) (LeaseTarget, error) {
	cfg := b.cfg
	prepare := req.Prepare && !req.ReleaseOnly && IsCanonicalLeaseID(req.ID)
	// Include any existing admin-auth lookup in the same read budget.
	timeout := coordinatorReadBudget
	if req.ReleaseOnly {
		// Provider cleanup must not depend on an optional guest route selection.
		cfg.explicitSSHPort = ""
		// Leave the caller's budget available for the provider-scoped release fallback.
		timeout = coordinatorReleaseResolveTimeout
	}
	if !coordinatorPollReads(ctx) || req.ReleaseOnly {
		readCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		ctx = readCtx
	}
	coord := b.coord
	lease, err := coord.GetLease(ctx, req.ID)
	if prepare && ctx.Err() != nil {
		return LeaseTarget{}, errors.Join(err, ctx.Err())
	}
	if err != nil {
		if b.cfg.CoordAdminToken != "" && (isCoordinatorNotFoundError(err) || isCoordinatorUnauthorized(err)) {
			adminCoord, adminErr := b.adminCoordinatorClient()
			if adminErr != nil {
				return LeaseTarget{}, err
			}
			lease, adminErr = adminCoord.GetLease(ctx, req.ID)
			if adminErr == nil {
				coord, err = adminCoord, nil
			}
		}
		if err != nil {
			return LeaseTarget{}, err
		}
	}
	if prepare {
		if err := ctx.Err(); err != nil {
			return LeaseTarget{}, err
		}
		if lease.ID != req.ID {
			return LeaseTarget{}, Exit(4, "coordinator returned lease %s for requested lease %s", blank(lease.ID, "<empty>"), req.ID)
		}
	}
	target, err := b.coordinatorLeaseTargetForConfig(lease, cfg, coord, req.ReleaseOnly)
	if err != nil {
		return LeaseTarget{}, err
	}
	if req.Prepare && !req.ReleaseOnly && target.providerRelease != nil {
		return LeaseTarget{}, Exit(2, "lease %s is released; start a new lease before running commands", target.LeaseID)
	}
	return target, nil
}

func (b *coordinatorLeaseBackend) Status(ctx context.Context, req StatusRequest) (statusView, error) {
	var lease CoordinatorLease
	var err error
	if req.AuthoritativeProviderMetadata {
		lease, err = b.coord.GetLeaseWithAuthoritativeProviderMetadata(ctx, req.ID)
	} else {
		lease, err = b.coord.GetLease(ctx, req.ID)
	}
	if err != nil {
		return statusView{}, err
	}
	if err := b.validateCoordinatorLeaseProviderIdentity(lease); err != nil {
		return statusView{}, err
	}
	lease, err = selectCoordinatorLeaseSSHPort(lease, b.cfg)
	if err != nil {
		return statusView{}, err
	}
	server, target, leaseID := leaseToServerTarget(lease, b.cfg)
	if err := validateResolvedLeasePlatform(b.cfg, server); err != nil {
		return statusView{}, err
	}
	if !coordinatorProviderReleaseConfirmed(lease) {
		if err := useCoordinatorStoredSSHKey(&target, server.Provider, leaseID); err != nil {
			return statusView{}, err
		}
	}
	resolved, err := resolveNetworkTarget(ctx, b.cfg, server, target)
	if err != nil {
		return statusView{}, err
	}
	target = resolved.Target
	hasHost := lease.Host != ""
	ready := false
	if lease.State == "active" && hasHost {
		if err := prepareLeaseSSHTrust(&target, leaseID); err != nil {
			return statusView{}, err
		}
		ready = ProbeSSHReady(ctx, &target, statusSSHReadinessTimeout(target))
	}
	return statusView{
		LifetimePolicy:               lease.LifetimePolicy,
		ID:                           lease.ID,
		Slug:                         lease.Slug,
		Provider:                     blank(lease.Provider, b.cfg.Provider),
		TargetOS:                     blank(target.TargetOS, b.cfg.TargetOS),
		WorkRoot:                     statusWorkRoot(b.cfg, server, target),
		WindowsMode:                  blank(target.WindowsMode, b.cfg.WindowsMode),
		State:                        lease.State,
		ServerID:                     leaseDisplayID(lease),
		ServerType:                   lease.ServerType,
		Host:                         lease.Host,
		Network:                      resolved.Network,
		NetworkFallbackReason:        resolved.FallbackReason,
		NetworkDiagnostics:           lease.Network,
		Tailscale:                    lease.Tailscale,
		SSHHost:                      target.Host,
		SSHHostKey:                   target.SSHHostKey,
		ProviderAccessExpiresAt:      lease.ProviderAccessExpiresAt,
		SSHUser:                      redactedSSHUser(b.cfg, server, target),
		SSHPort:                      target.Port,
		SSHFallbackPorts:             target.FallbackPorts,
		SSHKey:                       target.Key,
		LastTouchedAt:                lease.LastTouchedAt,
		IdleFor:                      idleForString(lease.LastTouchedAt, time.Now()),
		IdleTimeout:                  formatSecondsDuration(lease.IdleTimeoutSeconds),
		ExpiresAt:                    lease.ExpiresAt,
		LeasePolicy:                  lease.LeasePolicy,
		CleanupStatus:                lease.CleanupStatus,
		ProviderCleanup:              lease.ProviderCleanup,
		CleanupStartedAt:             lease.CleanupStartedAt,
		CleanupCompletedAt:           lease.CleanupCompletedAt,
		CleanupError:                 lease.CleanupError,
		CleanupRetryAt:               lease.CleanupRetryAt,
		CleanupRefusedSince:          lease.CleanupRefusedSince,
		CleanupBlockedAt:             lease.CleanupBlockedAt,
		DeferredCleanupBlocked:       lease.DeferredCleanupBlocked,
		ReleaseDeletesServer:         lease.ReleaseDeletesServer,
		FailureError:                 lease.FailureError,
		ProvisioningPhase:            lease.ProvisioningPhase,
		ProvisioningResourceMayExist: lease.ProvisioningResourceMayExist,
		ProvisioningFailureRetryable: lease.ProvisioningFailureRetryable,
		Labels:                       cloneStringMap(server.Labels),
		HasHost:                      hasHost,
		Ready:                        ready,
		Telemetry:                    lease.Telemetry,
		TelemetryHistory:             lease.TelemetryHistory,
		ProviderMetadata: inspectProviderMetadata(
			blank(lease.Provider, b.cfg.Provider),
			lease.ProviderMetadata,
		),
	}, nil
}

func (b *coordinatorLeaseBackend) List(ctx context.Context, req ListRequest) ([]Server, error) {
	var servers []Server
	err := b.StreamList(ctx, req, func(page ListPage) error {
		servers = append(servers, page.Servers...)
		return nil
	})
	return servers, err
}

func (b *coordinatorLeaseBackend) ListJSON(ctx context.Context, req ListRequest) (any, error) {
	leases := make([]CoordinatorLease, 0)
	machines := make([]CoordinatorMachine, 0)
	machineView := false
	err := b.StreamList(ctx, req, func(page ListPage) error {
		switch rows := page.JSON.(type) {
		case []CoordinatorLease:
			leases = append(leases, rows...)
		case []CoordinatorMachine:
			machineView = true
			machines = append(machines, rows...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if machineView {
		return machines, nil
	}
	slices.SortStableFunc(leases, func(a, b CoordinatorLease) int { return strings.Compare(b.CreatedAt, a.CreatedAt) })
	return leases, nil
}

func (b *coordinatorLeaseBackend) adminListClient() (*CoordinatorClient, error) {
	if b.cfg.CoordAdminToken == "" {
		return nil, Exit(2, "pool list requires broker.adminToken or CRABBOX_COORDINATOR_ADMIN_TOKEN when a coordinator is configured")
	}
	cfg := b.cfg
	cfg.CoordToken = cfg.CoordAdminToken
	cfg.CoordTokenCommand = nil
	coord, _, err := newCoordinatorClient(cfg)
	return coord, err
}

func (b *coordinatorLeaseBackend) listMachines(ctx context.Context) ([]CoordinatorMachine, map[string]struct{}, error) {
	coord, err := b.adminListClient()
	if err != nil {
		return nil, nil, err
	}
	machines, err := coord.Pool(ctx, b.cfg)
	if err != nil {
		return nil, nil, err
	}
	activeLeases, truncated, err := coord.ActiveAdminLeases(ctx)
	if err != nil {
		fmt.Fprintf(b.rt.Stderr, "warning: active lease lookup failed; orphan status unavailable: %v\n", err)
		return machines, nil, nil
	}
	if truncated {
		fmt.Fprintln(b.rt.Stderr, "warning: active lease lookup reached the legacy coordinator limit; orphan status may be incomplete")
	}
	return machines, activeCoordinatorLeaseIDs(activeLeases), nil
}

func (b *coordinatorLeaseBackend) allowListLeasesFallback(adminErr error) error {
	if b.cfg.CoordToken == "" && len(b.cfg.CoordTokenCommand) == 0 {
		return adminErr
	}
	if adminErr != nil && isCoordinatorUnauthorized(adminErr) {
		fmt.Fprintf(b.rt.Stderr, "warning: coordinator admin pool list unauthorized; falling back to user-visible leases\n")
	} else if adminErr != nil && b.cfg.CoordAdminToken == "" {
		fmt.Fprintf(b.rt.Stderr, "warning: coordinator admin pool list unavailable; falling back to user-visible leases\n")
	} else if adminErr != nil {
		return adminErr
	}
	return nil
}

func coordinatorLeasesToServers(leases []CoordinatorLease, cfg Config) []Server {
	servers := make([]Server, 0, len(leases))
	for _, lease := range leases {
		server, _, _ := leaseToServerTarget(lease, cfg)
		servers = append(servers, server)
	}
	return servers
}

func filterCoordinatorLeasesForProvider(leases []CoordinatorLease, provider string) []CoordinatorLease {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return leases
	}
	out := make([]CoordinatorLease, 0, len(leases))
	for _, lease := range leases {
		if canonicalProvidersMatch(provider, lease.Provider) {
			out = append(out, lease)
		}
	}
	return out
}

func redactCoordinatorLeaseListSecrets(leases []CoordinatorLease) []CoordinatorLease {
	out := append([]CoordinatorLease(nil), leases...)
	for i := range out {
		if strings.EqualFold(strings.TrimSpace(out[i].Provider), "daytona") && out[i].SSHUser != "" {
			out[i].SSHUser = "<token>"
		}
	}
	return out
}

func isCoordinatorUnauthorized(err error) bool {
	return err != nil && strings.Contains(err.Error(), "http 401")
}

func (b *coordinatorLeaseBackend) ReleaseLease(ctx context.Context, req ReleaseLeaseRequest) error {
	_, err := b.ReleaseLeaseWithOutcome(ctx, req)
	return err
}

func (b *coordinatorLeaseBackend) ReleaseLeaseWithOutcome(ctx context.Context, req ReleaseLeaseRequest) (ReleaseLeaseOutcome, error) {
	var outcome ReleaseLeaseOutcome
	err := b.releaseLease(ctx, req, &outcome)
	return outcome, err
}

func (b *coordinatorLeaseBackend) releaseLease(ctx context.Context, req ReleaseLeaseRequest, outcome *ReleaseLeaseOutcome) error {
	if req.Lease.LeaseID == "" {
		return Exit(2, "missing coordinator lease id")
	}
	if err := ValidateLeaseTargetProviderIdentity(req.Lease, req.ExpectedProviderIdentity); err != nil {
		return err
	}
	claim, exists, err := ReadLeaseClaimWithPresence(req.Lease.LeaseID)
	if err != nil {
		return err
	}
	return finalizeLeaseClaimIfUnchangedAfterContext(ctx, req.Lease.LeaseID, claim, exists, func() (bool, error) {
		authority := claim
		if !exists {
			authority.LeaseID = req.Lease.LeaseID
		}
		if err := AuthorizeCheckpointRelease(authority, req.CheckpointID); err != nil {
			return false, err
		}
		return b.releaseLeaseUnderClaimFence(ctx, req, outcome)
	}, syncControllerDirectory)
}

func (b *coordinatorLeaseBackend) releaseLeaseUnderClaimFence(ctx context.Context, req ReleaseLeaseRequest, outcome *ReleaseLeaseOutcome) (bool, error) {
	if req.Lease.LeaseID == "" {
		return false, Exit(2, "missing coordinator lease id")
	}
	expectedProvider, err := b.expectedProvider()
	if err != nil {
		return false, err
	}
	if err := validateCoordinatorProviderIdentity(expectedProvider, req.Lease.LeaseID, req.Lease.Server.Provider, false); err != nil {
		return false, err
	}
	finish := func() (bool, error) {
		outcome.Terminal = true
		err := cleanupReleasedCoordinatorLeaseArtifacts(ctx, b.rt.Stderr, req.Lease.LeaseID)
		return err == nil, err
	}
	// A confirmed deletion is irreversible. Retrying retained local cleanup must
	// not repeat provider deletion, nor recreate guest trust or connections.
	if req.Lease.providerReleaseConfirmedBy(b) {
		return finish()
	}
	// Refresh old guest targets under the release fence. No endpoint means no
	// remote cleanup, so a failed explicit-stop lookup must not be repeated.
	if req.GuardedRemoteCleanup != nil && req.Lease.SSH.Host != "" {
		fresh, inspectErr := b.Resolve(ctx, ResolveRequest{ID: req.Lease.LeaseID, ReleaseOnly: true})
		if cause := context.Cause(ctx); cause != nil {
			return false, cause
		}
		if isCoordinatorProviderIdentityError(inspectErr) {
			return false, inspectErr
		}
		if inspectErr != nil {
			fmt.Fprintf(b.rt.Stderr, "warning: could not inspect lease before release: %v\n", inspectErr)
		} else {
			if err := ValidateLeaseTargetProviderIdentity(fresh, ProviderIdentityExpectation{LeaseID: req.Lease.LeaseID}); err != nil {
				return false, err
			}
			if err := ValidateLeaseTargetProviderIdentity(fresh, req.ExpectedProviderIdentity); err != nil {
				return false, err
			}
			if fresh.providerReleaseConfirmedBy(b) {
				return finish()
			}
			if fresh.SSH.Host != "" {
				// Release-only resolution defers SSH preparation so local trust
				// failures cannot block deletion. Prepare the freshly fenced target.
				if err := prepareCoordinatorLeaseSSH(&fresh.SSH, fresh.Server.Provider, fresh.LeaseID); err != nil {
					fmt.Fprintf(b.rt.Stderr, "warning: could not prepare guest SSH before release for %s: %v\n", fresh.LeaseID, err)
				} else {
					// Route probes are guest cleanup too; they must not consume the
					// provider-release budget or replace a tailnet route with the public host.
					cleanupCtx, cancel := context.WithTimeout(ctx, remoteConnectionCleanupTimeout)
					resolved, routeErr := resolveNetworkTarget(cleanupCtx, b.cfg, fresh.Server, fresh.SSH)
					if routeErr != nil {
						fmt.Fprintf(b.rt.Stderr, "warning: could not resolve guest network before release: %v\n", routeErr)
					} else {
						fresh.SSH = resolved.Target
						req.GuardedRemoteCleanup(cleanupCtx, fresh)
					}
					cancel()
				}
			}
		}
	}
	release := func(releaseCtx context.Context) (CoordinatorLease, error) {
		return releaseCoordinatorLeaseResult(releaseCtx, b.coord, req.Lease.LeaseID, expectedProvider)
	}
	released, err := release(ctx)
	observationCoord := b.coord
	if err != nil {
		if b.cfg.CoordAdminToken != "" && (isCoordinatorNotFoundError(err) || isCoordinatorUnauthorized(err)) {
			adminCoord, adminErr := b.adminCoordinatorClient()
			if adminErr != nil {
				return false, err
			}
			release = func(releaseCtx context.Context) (CoordinatorLease, error) {
				return releaseCoordinatorLeaseMutation(releaseCtx, req.Lease.LeaseID, expectedProvider, func(mutationCtx context.Context) (CoordinatorLease, error) {
					return adminCoord.AdminReleaseLeaseForProvider(mutationCtx, req.Lease.LeaseID, true, expectedProvider)
				})
			}
			if released, adminErr = release(ctx); adminErr != nil {
				return false, adminErr
			}
			observationCoord = adminCoord
		} else {
			return false, err
		}
	}
	if (released.State == "active" || released.State == "expired") &&
		(released.ID != req.Lease.LeaseID ||
			req.Lease.Server.CloudID != "" && released.CloudID != req.Lease.Server.CloudID ||
			req.Lease.Server.ID != 0 && released.ServerID != req.Lease.Server.ID) {
		return false, coordinatorReleaseObservationError(req.Lease.LeaseID, expectedProvider, "returned a different lease or resource for expiry cleanup")
	}
	if req.DeferProviderCleanupObservation {
		if retainedCoordinatorRelease(released) {
			return false, nil
		}
		if coordinatorProviderReleaseConfirmed(released) {
			return finish()
		}
		if coordinatorReleaseCleanupFailed(released) || coordinatorReleaseCleanupPending(released) || coordinatorExpiryCleanupCompleted(released) {
			// Failed or retrying cleanup may leave the resource and its guest files.
			outcome.TeardownAccepted = !coordinatorReleaseCleanupFailed(released)
			if outcome.TeardownAccepted {
				fmt.Fprintf(b.rt.Stderr, "coordinator accepted release for %s; local claim/SSH artifacts were preserved while cleanup continues\n", req.Lease.LeaseID)
			} else {
				fmt.Fprintf(b.rt.Stderr, "warning: coordinator cleanup is unconfirmed for %s; local claim/SSH artifacts were preserved\n", req.Lease.LeaseID)
			}
			return false, nil
		}
		return false, coordinatorReleaseObservationError(req.Lease.LeaseID, b.cfg.Provider, "returned an unexpected non-final state")
	}
	released, err = observeCoordinatorReleaseCompletion(ctx, observationCoord, released, req.Lease.LeaseID, expectedProvider, release)
	if err != nil {
		return false, err
	}
	if retainedCoordinatorRelease(released) {
		return false, nil
	}
	if coordinatorProviderReleaseConfirmed(released) {
		return finish()
	}
	return true, nil
}

func (b *coordinatorLeaseBackend) CheckpointSourceAbsent(ctx context.Context, req CheckpointSourceRequest) (bool, error) {
	lease, err := b.coord.GetLease(ctx, req.LeaseID)
	if err != nil && b.cfg.CoordAdminToken != "" && (isCoordinatorNotFoundError(err) || isCoordinatorUnauthorized(err)) {
		adminCoord, adminErr := b.adminCoordinatorClient()
		if adminErr == nil {
			lease, adminErr = adminCoord.GetLease(ctx, req.LeaseID)
		}
		if adminErr == nil {
			err = nil
		}
	}
	if err != nil {
		return false, err
	}
	if lease.ID != req.LeaseID || lease.Provider != req.Resource.Image.Provider || lease.CloudID != req.Capture.SourceID {
		return false, Exit(2, "coordinator checkpoint source identity changed")
	}
	return coordinatorProviderReleaseConfirmed(lease), nil
}

func (b *coordinatorLeaseBackend) adminCoordinatorClient() (*CoordinatorClient, error) {
	cfg := b.cfg
	cfg.CoordToken = cfg.CoordAdminToken
	cfg.CoordTokenCommand = nil
	coord, _, err := newCoordinatorClient(cfg)
	return coord, err
}

func (b *coordinatorLeaseBackend) Touch(ctx context.Context, req TouchRequest) (Server, error) {
	expectedProvider, err := b.expectedProvider()
	if err != nil {
		return req.Lease.Server, err
	}
	if err := validateCoordinatorProviderIdentity(expectedProvider, req.Lease.LeaseID, req.Lease.Server.Provider, false); err != nil {
		return req.Lease.Server, err
	}
	lease, err := b.coord.TouchLeaseForProvider(ctx, req.Lease.LeaseID, expectedProvider)
	if err != nil {
		return req.Lease.Server, err
	}
	if err := b.validateCoordinatorLeaseProviderIdentity(lease); err != nil {
		return req.Lease.Server, err
	}
	server, _, _ := leaseToServerTarget(lease, b.cfg)
	return server, nil
}

// HeartbeatLease sends one owner-scoped coordinator heartbeat and returns the
// committed lease state. A non-nil idle timeout uses the existing heartbeat
// override field; ordinary touches intentionally leave that field unset.
func (b *coordinatorLeaseBackend) HeartbeatLease(ctx context.Context, leaseID string, idleTimeout *time.Duration) (CoordinatorLease, error) {
	expectedProvider, err := b.expectedProvider()
	if err != nil {
		return CoordinatorLease{}, err
	}
	lease, err := heartbeatCoordinatorLease(ctx, b.coord, leaseID, expectedProvider, idleTimeout)
	if err != nil {
		return CoordinatorLease{}, err
	}
	if err := b.validateCoordinatorLeaseProviderIdentity(lease); err != nil {
		return CoordinatorLease{}, err
	}
	return lease, nil
}

func heartbeatCoordinatorLease(ctx context.Context, coord *CoordinatorClient, leaseID, expectedProvider string, idleTimeout *time.Duration) (CoordinatorLease, error) {
	if idleTimeout != nil {
		return coord.UpdateLeaseIdleTimeoutForProvider(ctx, leaseID, expectedProvider, *idleTimeout)
	}
	return coord.TouchLeaseForProvider(ctx, leaseID, expectedProvider)
}

func coordinatorMachinesToServers(machines []CoordinatorMachine, activeLeaseIDs map[string]struct{}) []Server {
	servers := make([]Server, 0, len(machines))
	for _, machine := range machines {
		labels := map[string]string{}
		for k, v := range machine.Labels {
			labels[k] = v
		}
		if activeLeaseIDs != nil {
			labels["orphan"] = strings.TrimSpace(coordinatorMachineOrphanField(labels, activeLeaseIDs))
		}
		server := Server{
			CloudID:  string(machine.ID),
			Provider: machine.Provider,
			Name:     machine.Name,
			Status:   machine.Status,
			Labels:   labels,
		}
		server.ServerType.Name = machine.ServerType
		server.PublicNet.IPv4.IP = machine.Host
		servers = append(servers, server)
	}
	return servers
}

func (b *coordinatorLeaseBackend) ExtendLease(ctx context.Context, req LeaseExtendRequest) (LeaseExtendResult, error) {
	provider, err := b.expectedProvider()
	if err != nil {
		return LeaseExtendResult{}, err
	}
	lease, err := b.coord.ExtendLease(ctx, req.Lease.LeaseID, provider, req)
	if err != nil {
		return LeaseExtendResult{}, err
	}
	if err := b.validateCoordinatorLeaseProviderIdentity(lease); err != nil {
		return LeaseExtendResult{}, err
	}
	maximum := ""
	runtimeExtension := true
	if lease.LeasePolicy != nil {
		maximum = formatSecondsDuration(lease.LeasePolicy.MaxTTLSeconds)
		runtimeExtension = lease.LeasePolicy.RuntimeExtension
	}
	return leaseExtendResult(lease.ID, lease.ExpiresAt, maximum, runtimeExtension), nil
}

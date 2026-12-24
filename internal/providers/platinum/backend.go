package platinum

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
	"github.com/openclaw/crabbox/internal/tailbuffer"
)

const (
	platinumCleanupTimeout = 30 * time.Second
	platinumReadyTimeout   = 5 * time.Minute
	platinumReadyInterval  = 2 * time.Second
	platinumCaptureBytes   = 16 * 1024

	metadataProviderKey = "crabbox.provider"
	metadataEndpointKey = "crabbox.endpoint"
	metadataScopeKey    = "crabbox.scope"
	metadataRepoKey     = "crabbox.repo"
	metadataPondKey     = "crabbox.pond"
	metadataNameKey     = "crabbox.name"

	scopeOrgMarker       = "/org:"
	scopeOwnershipMarker = "/ownership:"

	shellLauncher = `if command -v bash >/dev/null 2>&1; then exec bash -c "$1" </dev/null; fi; exec sh -c "$1" </dev/null`
)

func NewPlatinumBackend(spec core.ProviderSpec, cfg core.Config, rt core.Runtime) core.Backend {
	cfg.Provider = providerName
	return &backend{spec: spec, cfg: cfg, rt: rt, newClient: newPlatinumClient}
}

type backend struct {
	spec                   core.ProviderSpec
	cfg                    core.Config
	rt                     core.Runtime
	newClient              func(core.Config, core.Runtime) (*platinumClient, error)
	cleanupTimeoutOverride time.Duration
	readyIntervalOverride  time.Duration
}

func (b *backend) Spec() core.ProviderSpec { return b.spec }

func (b *backend) client() (*platinumClient, error) {
	if b.newClient != nil {
		return b.newClient(b.cfg, b.rt)
	}
	return newPlatinumClient(b.cfg, b.rt)
}

func (b *backend) Doctor(ctx context.Context, _ core.DoctorRequest) (core.DoctorResult, error) {
	api, err := b.client()
	if err != nil {
		return core.DoctorResult{}, err
	}
	if _, err := api.Identity(ctx); err != nil {
		return core.DoctorResult{}, err
	}
	servers, err := b.List(ctx, core.ListRequest{})
	if err != nil {
		return core.DoctorResult{}, err
	}
	return core.InventoryDoctorResult(providerName, len(servers)), nil
}

func (b *backend) Warmup(ctx context.Context, req core.WarmupRequest) error {
	if req.ActionsRunner {
		return core.Exit(2, "--actions-runner is not supported for provider=%s", providerName)
	}
	if req.Options.Tailscale.Enabled {
		return core.Exit(2, "provider=platinum is delegated-run only and does not support Tailscale options")
	}
	if err := validatePlatinumSandboxConfig(b.cfg); err != nil {
		return err
	}
	started := core.ClockNow(b.rt.Clock)
	api, err := b.client()
	if err != nil {
		return err
	}
	leaseID, sandboxID, slug, unlockOperation, err := b.createSandbox(ctx, api, req.Repo, req.Reclaim, req.RequestedSlug)
	if err != nil {
		return err
	}
	defer unlockOperation()
	fmt.Fprintf(b.rt.Stdout, "leased %s slug=%s provider=%s sandbox=%s\n", leaseID, slug, providerName, sandboxID)
	if !req.Keep {
		fmt.Fprintf(b.rt.Stderr, "warning: platinum warmup keeps the sandbox until explicit stop or its TTL\n")
	}
	return shared.CompleteWarmup(b.rt, req.TimingJSON, shared.WarmupCompletion{
		Provider: providerName,
		LeaseID:  leaseID,
		Slug:     slug,
		Total:    core.ClockNow(b.rt.Clock).Sub(started),
	})
}

func (b *backend) Run(ctx context.Context, req core.RunRequest) (core.RunResult, error) {
	var api *platinumClient
	var leaseID, sandboxID, slug string
	handle := func(unlock func()) shared.DelegatedSandbox {
		target := slug
		if target == "" {
			target = leaseID
		}
		return shared.DelegatedSandbox{
			LeaseID: leaseID, Slug: slug, CleanupCommand: platinumStopCommand(b.cfg.Platinum.BaseURL, leaseID), Unlock: unlock,
			KeepOnFailureHints: core.DelegatedRunHints{
				Rerun: platinumRerunCommand(b.cfg.Platinum.BaseURL, target),
				Stop:  platinumStopCommand(b.cfg.Platinum.BaseURL, target),
			},
		}
	}
	workdir, workdirErr := platinumWorkdir(b.cfg)
	// A process start that ended without a handle, or a stop Platinum did not confirm, can leave a process running.
	// When the sandbox outlives the run, say so and how to stop it, for workspace commands and the workload alike;
	// %w keeps the original failure classification.
	recoverStrandedProcess := func(err error) error {
		if req.ID == "" && !req.Keep && !req.KeepOnFailure {
			return err
		}
		var unknown processStartUnknownError
		if errors.As(err, &unknown) {
			return fmt.Errorf("%w; the start outcome is unknown: Platinum may have started the process in lease %s (slug %s, sandbox %s) without returning its handle, so Crabbox cannot stop it and it may still be running. "+
				"Before retrying, delete the sandbox with `%s`, or list its processes with GET %s/v1/sandboxes/%s/processes and stop the running one with DELETE %s/v1/sandboxes/%s/processes/<handle>",
				err, leaseID, slug, sandboxID, platinumStopCommand(api.BaseURL(), slug), api.BaseURL(), sandboxID, api.BaseURL(), sandboxID)
		}
		var stopFailed processStopFailedError
		if errors.As(err, &stopFailed) {
			return fmt.Errorf("%w; process %s may still be running in lease %s (slug %s, sandbox %s), because Platinum did not confirm stopping it. "+
				"Before retrying, delete the sandbox with `%s`, or retry stopping the process with DELETE %s/v1/sandboxes/%s/processes/%s",
				err, stopFailed.handle, leaseID, slug, sandboxID, platinumStopCommand(api.BaseURL(), slug), api.BaseURL(), sandboxID, stopFailed.handle)
		}
		return err
	}
	return shared.RunDelegatedSandbox(ctx, req, shared.DelegatedSandboxLifecycle{
		Provider: providerName, Runtime: b.rt, Workdir: workdir,
		IdleTimeout: b.cfg.IdleTimeout, TTL: b.cfg.TTL, CleanupTimeout: b.cleanupTimeout(),
		Preflight: func(context.Context) error {
			if req.Options.Tailscale.Enabled {
				return core.Exit(2, "provider=platinum is delegated-run only and does not support Tailscale options")
			}
			if workdirErr != nil {
				return workdirErr
			}
			if err := validatePlatinumSandboxConfig(b.cfg); err != nil {
				return err
			}
			var err error
			api, err = b.client()
			return err
		},
		Workspace: func() shared.SandboxWorkspace {
			return b.workspace(api, sandboxID, req, workdir, recoverStrandedProcess)
		},
		Acquire: func(ctx context.Context) (shared.DelegatedSandbox, error) {
			var unlock func()
			var err error
			leaseID, sandboxID, slug, unlock, err = b.createSandbox(ctx, api, req.Repo, req.Reclaim, req.RequestedSlug)
			if err == nil {
				fmt.Fprintf(b.rt.Stderr, "leased %s slug=%s provider=%s sandbox=%s\n", leaseID, slug, providerName, sandboxID)
			}
			return handle(unlock), err
		},
		Resolve: func(ctx context.Context) (shared.DelegatedSandbox, error) {
			var err error
			leaseID, sandboxID, _, err = resolveLeaseID(req.ID, "", false, 0, api.BaseURL())
			if err != nil {
				return shared.DelegatedSandbox{}, err
			}
			unlock, err := lockPlatinumLeaseOperation(ctx, leaseID)
			if err != nil {
				return shared.DelegatedSandbox{}, err
			}
			leaseID, sandboxID, _, err = resolveLeaseID(leaseID, "", false, 0, api.BaseURL())
			if err != nil {
				return handle(unlock), err
			}
			if _, err := shared.VerifySandboxClaim(ctx, leaseID, sandboxID, func(claim core.LeaseClaim) error { return validatePlatinumClaimScope(claim, api.BaseURL()) }, api.GetSandbox, validatePlatinumSandboxOwnership); err != nil {
				return handle(unlock), err
			}
			claim, err := core.ReadLeaseClaim(leaseID)
			if err != nil {
				return handle(unlock), err
			}
			_, _, slug, err = finishResolvedLease(claim, req.Repo.Root, req.Reclaim, b.cfg.IdleTimeout, api.BaseURL(), req.Repo.LegacyRoot)
			return handle(unlock), err
		},
		Setup: func(context.Context) error {
			fmt.Fprintf(b.rt.Stderr, "provider=%s lease=%s sandbox=%s workdir=%s\n", providerName, leaseID, sandboxID, workdir)
			return nil
		},
		Command: func(context.Context) (shared.DelegatedSandboxCommand, error) {
			intent, err := core.ParseCommandIntent(req.Command, req.ShellMode, req.CommandLiteralArgs)
			if err != nil {
				return shared.DelegatedSandboxCommand{}, core.Exit(2, "%v", err)
			}
			source := intent.ShellSource()
			commandEnv, strippedAuthEnv := platinumCommandEnv(req.Env)
			if len(strippedAuthEnv) > 0 {
				fmt.Fprintf(b.rt.Stderr, "warning: provider=platinum did not forward provider authentication variables: %s\n", strings.Join(strippedAuthEnv, ","))
			}
			if req.EnvSummary || strings.TrimSpace(os.Getenv("CRABBOX_ENV_ALLOW")) != "" {
				core.PrintEnvForwardingSummary(b.rt.Stderr, providerName, "forwarded", req.Options.EnvAllow, commandEnv)
			}
			return shared.DelegatedSandboxCommand{
				Text: source,
				Run: func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
					exit, err := b.runProcess(ctx, api, sandboxID, processRequest{
						Cmd: shellArgv(source), Cwd: workdir, Env: commandEnv,
					}, stdout, stderr, func(handle string) {
						fmt.Fprintf(b.rt.Stderr, "platinum workload started handle=%s\n", handle)
					})
					return exit.ExitCode, recoverStrandedProcess(err)
				},
			}, nil
		},
		Retained: func(context.Context) error {
			return shared.RefreshRetainedLeaseActivity(leaseID, providerName, b.cfg.IdleTimeout)
		},
		Cleanup: func(ctx context.Context) error {
			if err := api.DeleteSandbox(ctx, sandboxID); err != nil && !isPlatinumSandboxNotFound(err) {
				return fmt.Errorf("platinum delete failed for %s: %w", sandboxID, err)
			}
			claim, present, err := core.ReadLeaseClaimWithPresence(leaseID)
			if err == nil && present {
				err = core.RemoveLeaseClaimIfUnchanged(leaseID, claim)
			}
			return platinumClaimRemovalError(api.BaseURL(), leaseID, sandboxID, err)
		},
	})
}

func (b *backend) List(ctx context.Context, _ core.ListRequest) ([]core.LeaseView, error) {
	api, err := b.client()
	if err != nil {
		return nil, err
	}
	sandboxes, err := api.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := platinumEndpointScope(api.BaseURL())
	views := make([]core.LeaseView, 0, len(sandboxes))
	for _, sb := range sandboxes {
		if sb.Metadata[metadataProviderKey] != providerName || sb.Metadata[metadataEndpointKey] != endpoint {
			continue
		}
		claim, err := core.ReadLeaseClaim(leasePrefix + sb.ID)
		if err != nil {
			return nil, err
		}
		if claim.LeaseID == "" || claim.Provider != providerName {
			continue
		}
		if err := validatePlatinumClaimScope(claim, api.BaseURL()); err != nil {
			return nil, err
		}
		if err := validatePlatinumSandboxOwnership(claim, sb); err != nil {
			return nil, err
		}
		views = append(views, serverFromSandbox(claim, sb))
	}
	return views, nil
}

func (b *backend) Status(ctx context.Context, req core.StatusRequest) (core.StatusView, error) {
	api, err := b.client()
	if err != nil {
		return core.StatusView{}, err
	}
	leaseID, sandboxID, slug, err := resolveLeaseID(req.ID, "", false, 0, api.BaseURL())
	if err != nil {
		return core.StatusView{}, err
	}
	claim, ok, err := resolvePlatinumLeaseClaim(leaseID, api.BaseURL())
	if err != nil {
		return core.StatusView{}, err
	}
	if !ok {
		return core.StatusView{}, core.Exit(4, "platinum sandbox %q is not claimed by Crabbox", req.ID)
	}
	wait := shared.NewStatusWait(ctx, req, b.rt.Clock, func(id string) error {
		return core.Exit(5, "timed out waiting for platinum sandbox %s to become ready", id)
	})
	return shared.ObserveSandboxStatus(wait, sandboxID, platinumReadyInterval, api.GetSandbox,
		func(sb platinumSandbox) error { return validatePlatinumSandboxOwnership(claim, sb) },
		func(_ context.Context, sb platinumSandbox) (core.StatusView, error) {
			state := normalizedSandboxState(sb)
			view := shared.SandboxStatusView(providerName, leaseID, slug, sandboxID, claim.Pond, state, isReadyState(state))
			view.Labels["slug"] = slug
			if region := strings.TrimSpace(sb.Region); region != "" {
				view.Labels["region"] = region
			}
			return view, nil
		}, isTerminalState,
		func(id, state string) error {
			return core.Exit(5, "platinum sandbox %s entered state %q before becoming ready", id, state)
		})
}

func (b *backend) Stop(ctx context.Context, req core.StopRequest) error {
	api, err := b.client()
	if err != nil {
		return err
	}
	leaseID, _, _, err := resolveLeaseID(req.ID, "", false, 0, api.BaseURL())
	if err != nil {
		return err
	}
	unlockOperation, err := lockPlatinumLeaseOperation(ctx, leaseID)
	if err != nil {
		return err
	}
	defer unlockOperation()
	leaseID, sandboxID, _, err := resolveLeaseID(leaseID, "", false, 0, api.BaseURL())
	if err != nil {
		return err
	}
	claim, err := core.ReadLeaseClaim(leaseID)
	if err != nil {
		return err
	}
	if err := validatePlatinumClaimScope(claim, api.BaseURL()); err != nil {
		return err
	}
	sb, err := api.GetSandbox(ctx, sandboxID)
	if err != nil {
		if !isPlatinumSandboxNotFound(err) {
			return err
		}
		if err := confirmSameOrganization(ctx, api, claim); err != nil {
			return err
		}
		if err := platinumClaimRemovalError(api.BaseURL(), leaseID, sandboxID, core.RemoveLeaseClaimIfUnchanged(leaseID, claim)); err != nil {
			return err
		}
		fmt.Fprintf(b.rt.Stderr, "released lease=%s sandbox=%s (already absent)\n", leaseID, sandboxID)
		return nil
	}
	if err := validatePlatinumSandboxOwnership(claim, sb); err != nil {
		return err
	}
	if err := api.DeleteSandbox(ctx, sandboxID); err != nil && !isPlatinumSandboxNotFound(err) {
		return err
	}
	// "released" only once both the sandbox and its claim are gone.
	if err := platinumClaimRemovalError(api.BaseURL(), leaseID, sandboxID, core.RemoveLeaseClaimIfUnchanged(leaseID, claim)); err != nil {
		return err
	}
	fmt.Fprintf(b.rt.Stderr, "released lease=%s sandbox=%s\n", leaseID, sandboxID)
	return nil
}

// platinumClaimRemovalError explains a lease claim that could not be removed after its sandbox was deleted (or was
// already gone), for example because the claims directory is not writable: the claim still reserves the slug, so
// the command fails, naming the claim file and the stop command to run again once the directory is writable.
func platinumClaimRemovalError(baseURL, leaseID, sandboxID string, err error) error {
	if err == nil {
		return nil
	}
	path := leaseID + ".json"
	if dir, dirErr := core.CrabboxStateDir(); dirErr == nil {
		path = filepath.Join(dir, "claims", leaseID+".json")
	}
	// An ExitError, so the CLI prints this whole diagnostic rather than only the inner claim error's message.
	return core.Exit(core.ExitCodeForError(err, 1), "platinum sandbox %s is deleted, but its lease claim %s could not be removed and still reserves the lease (%v); fix the claims directory, then run `%s` again",
		sandboxID, path, err, platinumStopCommand(baseURL, leaseID))
}

func (b *backend) Cleanup(ctx context.Context, req core.CleanupRequest) error {
	api, err := b.client()
	if err != nil {
		return err
	}
	claims, err := listPlatinumLeaseClaims()
	if err != nil {
		return err
	}
	org := ""
	for _, claim := range claims {
		if claim.Provider != providerName || !platinumClaimMatchesEndpoint(claim, api.BaseURL()) {
			continue
		}
		if org == "" {
			identity, err := api.Identity(ctx)
			if err != nil {
				return err
			}
			org = identity.OrgID
		}
		if claimOrganization(claim) != org {
			fmt.Fprintf(b.rt.Stderr, "skip lease=%s reason=different-organization\n", claim.LeaseID)
		}
	}
	return shared.CleanupSandboxClaims(ctx, req, claims, shared.SandboxClaimCleanup[platinumSandbox]{
		Provider: providerName,
		Runtime:  b.rt,
		Now:      core.ClockNow(b.rt.Clock).UTC(),
		MatchesScope: func(claim core.LeaseClaim) bool {
			return platinumClaimMatchesEndpoint(claim, api.BaseURL()) && org != "" && claimOrganization(claim) == org
		},
		Lock:          lockPlatinumLeaseOperation,
		SandboxID:     func(claim core.LeaseClaim) string { return sandboxIDForLease(claim.LeaseID) },
		Get:           api.GetSandbox,
		Delete:        api.DeleteSandbox,
		IsNotFound:    isPlatinumSandboxNotFound,
		ForgetMissing: true,
		Due:           shared.ClaimIdleCleanupDue,
		Validate:      validatePlatinumSandboxOwnership,
	})
}

func (b *backend) createSandbox(ctx context.Context, api *platinumClient, repo core.Repo, reclaim bool, requestedSlug string) (string, string, string, func(), error) {
	if err := validatePlatinumSandboxConfig(b.cfg); err != nil {
		return "", "", "", nil, err
	}
	ttlSeconds, err := platinumSandboxTTLSeconds(b.cfg)
	if err != nil {
		return "", "", "", nil, err
	}
	identity, err := api.Identity(ctx)
	if err != nil {
		return "", "", "", nil, err
	}
	providerScope, err := newPlatinumClaimScope(api.BaseURL(), identity.OrgID)
	if err != nil {
		return "", "", "", nil, err
	}
	template := core.Blank(strings.TrimSpace(b.cfg.Platinum.Template), core.PlatinumConfigDefaultTemplate)
	name := newSandboxName(repo)
	fmt.Fprintf(b.rt.Stderr, "provisioning provider=%s template=%s ttl=%ds\n", providerName, template, ttlSeconds)
	created, err := api.CreateSandbox(context.WithoutCancel(ctx), createSandboxRequest{
		Template:   template,
		Name:       name,
		Region:     strings.TrimSpace(b.cfg.Platinum.Region),
		CPU:        b.cfg.Platinum.CPU,
		RAMMB:      b.cfg.Platinum.RAMMB,
		DiskGB:     b.cfg.Platinum.DiskGB,
		TTLSeconds: ttlSeconds,
		Metadata:   b.ownershipMetadata(api.BaseURL(), providerScope, name, repo),
	})
	if err != nil {
		return "", "", "", nil, uncertainCreateError(err, name, api.BaseURL())
	}
	sandboxID := created.ID
	leaseID := leasePrefix + sandboxID
	fmt.Fprintf(b.rt.Stderr, "created provider=%s sandbox=%s lease=%s\n", providerName, sandboxID, leaseID)
	if err := ctx.Err(); err != nil {
		return leaseID, sandboxID, "", nil, b.cleanupCreateFailure(ctx, api, sandboxID, err)
	}
	unlockOperation, err := lockPlatinumLeaseOperation(ctx, leaseID)
	if err != nil {
		return leaseID, sandboxID, "", nil, b.cleanupCreateFailure(ctx, api, sandboxID, err)
	}
	keepLock := false
	defer func() {
		if !keepLock {
			unlockOperation()
		}
	}()
	claim := core.LeaseClaim{LeaseID: leaseID, Provider: providerName, ProviderScope: providerScope}
	sb, err := b.waitRunning(ctx, api, sandboxID)
	if err != nil {
		return leaseID, sandboxID, "", nil, b.cleanupCreateFailure(ctx, api, sandboxID, err)
	}
	if err := validatePlatinumSandboxOwnership(claim, sb); err != nil {
		return leaseID, sandboxID, "", nil, b.cleanupCreateFailure(ctx, api, sandboxID, err)
	}
	if sb.OrgID != "" && sb.OrgID != identity.OrgID {
		return leaseID, sandboxID, "", nil, b.cleanupCreateFailure(ctx, api, sandboxID, core.Exit(5, "platinum sandbox %s belongs to an unexpected organization", sandboxID))
	}
	slug, err := core.AllocateClaimLeaseSlug(leaseID, requestedSlug)
	if err != nil {
		return leaseID, sandboxID, "", nil, b.cleanupCreateFailure(ctx, api, sandboxID, err)
	}
	if err := core.ClaimLeaseForRepoProviderScopePond(leaseID, slug, providerName, providerScope, b.cfg.Pond, repo.Root, b.cfg.IdleTimeout, reclaim); err != nil {
		return leaseID, sandboxID, slug, nil, b.cleanupCreateFailure(ctx, api, sandboxID, err)
	}
	keepLock = true
	return leaseID, sandboxID, slug, unlockOperation, nil
}

// Only an explicit 4xx answer proves Platinum refused the create. After a lost or unreadable response, a timeout or
// a 5xx, the sandbox may exist without Crabbox knowing its id, so name it for the operator.
func uncertainCreateError(err error, name, baseURL string) error {
	var apiErr *platinumAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
		return err
	}
	return shared.ExitErrorWithCause(core.ExitCodeForError(err, 1), fmt.Sprintf(
		"%v; Platinum may have created sandbox %s before the response was lost; check the Platinum dashboard or GET %s/v1/sandboxes and delete it",
		err, name, baseURL), err)
}

func (b *backend) waitRunning(ctx context.Context, api *platinumClient, sandboxID string) (platinumSandbox, error) {
	interval := platinumReadyInterval
	if b.readyIntervalOverride > 0 {
		interval = b.readyIntervalOverride
	}
	sb, err := shared.PollReady(ctx, platinumReadyTimeout, interval,
		func(ctx context.Context) (platinumSandbox, error) { return api.GetSandbox(ctx, sandboxID) },
		func(sb platinumSandbox) bool {
			state := normalizedSandboxState(sb)
			return isReadyState(state) || isTerminalState(state)
		},
		core.Exit(5, "timed out waiting for platinum sandbox %s to reach running", sandboxID))
	if err != nil {
		return platinumSandbox{}, err
	}
	if state := normalizedSandboxState(sb); !isReadyState(state) {
		return platinumSandbox{}, core.Exit(5, "platinum sandbox %s entered state %q before running", sandboxID, state)
	}
	return sb, nil
}

// runProcess calls admitted, when set, once Platinum has returned the process handle: the only proof the process
// was admitted, since the start request is timed together with the command.
func (b *backend) runProcess(ctx context.Context, api *platinumClient, sandboxID string, req processRequest, stdout, stderr io.Writer, admitted func(handle string)) (processExit, error) {
	// The start request is bounded but not cancelled with the run: Platinum may admit the process before its
	// response arrives, so a cancel mid-request must still receive the handle and stop that process.
	startCtx, cancelStart := b.cleanupContext(ctx)
	handle, err := api.StartProcess(startCtx, sandboxID, req)
	cancelStart()
	if err != nil {
		var apiErr *platinumAPIError
		refused := errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500
		ctxErr := ctx.Err()
		switch {
		case refused && ctxErr != nil:
			return processExit{}, ctxErr
		case refused:
			return processExit{}, err
		case ctxErr != nil:
			// The run was cancelled, and the start request then ended without a handle: report the cancellation
			// (errors.Is still matches it) together with the unknown start, so the operator learns how to stop it.
			return processExit{}, processStartUnknownError{cause: ctxErr, detail: err.Error()}
		}
		return processExit{}, processStartUnknownError{cause: err}
	}
	if admitted != nil {
		admitted(handle)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return processExit{}, b.stopAfter(ctx, api, sandboxID, handle, ctxErr)
	}
	exit, err := api.StreamProcess(ctx, sandboxID, handle, stdout, stderr, b.rt.Stderr)
	if err != nil {
		return processExit{}, b.stopAfter(ctx, api, sandboxID, handle, err)
	}
	if exit.TimedOut {
		return exit, fmt.Errorf("platinum process %s timed out: %w", handle, context.DeadlineExceeded)
	}
	return exit, nil
}

// processStartUnknownError marks a process start that ended without a handle and without an explicit 4xx answer
// (a timeout, a transport failure, a 5xx or an unreadable body): Platinum may have started the process anyway.
type processStartUnknownError struct {
	cause  error
	detail string
}

func (e processStartUnknownError) Error() string {
	if e.detail != "" {
		return e.cause.Error() + " (the process-start request then failed: " + e.detail + ")"
	}
	return e.cause.Error()
}

func (e processStartUnknownError) Unwrap() error { return e.cause }

// stopProcess kills a started process with a fresh bounded context, so it runs even after the run was cancelled.
// A process Platinum no longer knows has already stopped.
func (b *backend) stopProcess(ctx context.Context, api *platinumClient, sandboxID, handle string) error {
	killCtx, cancel := b.cleanupContext(ctx)
	defer cancel()
	killErr := api.KillProcess(killCtx, sandboxID, handle)
	var apiErr *platinumAPIError
	if killErr == nil || errors.As(killErr, &apiErr) && apiErr.Code == platinumProcessMissing {
		return nil
	}
	fmt.Fprintf(b.rt.Stderr, "warning: platinum could not stop process %s in sandbox %s: stop failed: %s\n", handle, sandboxID, platinumStopFailure(killErr))
	return killErr
}

// platinumStopFailure describes a failed process stop for its warning line, without the "(platinum status=…
// code=…)" trailer: that trailer belongs only to the run's primary failure, which tools read from the run error.
func platinumStopFailure(err error) string {
	var apiErr *platinumAPIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("HTTP %d, code %s: %s", apiErr.StatusCode, platinumErrorCodeToken(apiErr.Code), apiErr.Message)
	}
	return err.Error()
}

// stopAfter stops a process Crabbox no longer waits for and returns cause; when Platinum does not confirm the stop,
// the error also says the process may still be running (errors.Is still matches cause). The stop's own response is
// only in stopProcess's warning line, so the error keeps cause's status and code as its only provider trailer.
func (b *backend) stopAfter(ctx context.Context, api *platinumClient, sandboxID, handle string, cause error) error {
	if b.stopProcess(ctx, api, sandboxID, handle) != nil {
		return processStopFailedError{cause: cause, handle: handle}
	}
	return cause
}

// processStopFailedError marks a started process that Crabbox stopped waiting for (the run was cancelled or its
// output stream failed) without Platinum confirming that the process stopped, so it may still be running.
type processStopFailedError struct {
	cause  error
	handle string
}

func (e processStopFailedError) Error() string {
	return e.cause.Error() + "; stopping process " + e.handle + " was not confirmed (see the warning above)"
}

func (e processStopFailedError) Unwrap() error { return e.cause }

func (b *backend) execShell(ctx context.Context, api *platinumClient, sandboxID, command string) error {
	stdout, stderr := tailbuffer.NewLimited(platinumCaptureBytes), tailbuffer.NewLimited(platinumCaptureBytes)
	exit, err := b.runProcess(ctx, api, sandboxID, processRequest{Cmd: shellArgv(command), Cwd: "/"}, &stdout, &stderr, nil)
	if err != nil {
		return err
	}
	if exit.ExitCode != 0 {
		return core.Exit(exit.ExitCode, "platinum command %q exited %d: %s", command, exit.ExitCode, strings.TrimSpace(core.Blank(stderr.String(), stdout.String())))
	}
	return nil
}

func (b *backend) workspace(api *platinumClient, sandboxID string, req core.RunRequest, workdir string, recoverStrandedProcess func(error) error) core.ArchiveWorkspace {
	workspace := core.NewArchiveWorkspace(b.cfg, b.rt, req, providerName, workdir)
	workspace.RemoteArchiveDir = "/tmp"
	workspace.RemoteArchivePrefix = "crabbox-sync-"
	workspace.CleanupContext = b.cleanupContext
	workspace.Upload = func(ctx context.Context, remoteArchive string, body io.Reader) error {
		return api.UploadFile(ctx, sandboxID, remoteArchive, body)
	}
	workspace.Exec = func(ctx context.Context, command string) error {
		return recoverStrandedProcess(b.execShell(ctx, api, sandboxID, command))
	}
	return workspace
}

func (b *backend) ownershipMetadata(baseURL, providerScope, name string, repo core.Repo) map[string]string {
	out := map[string]string{
		metadataProviderKey: providerName,
		metadataEndpointKey: platinumEndpointScope(baseURL),
		metadataScopeKey:    providerScope,
		metadataNameKey:     name,
		metadataRepoKey:     shared.SandboxRepositoryMetadataScope(repo),
	}
	if pond := strings.TrimSpace(b.cfg.Pond); pond != "" {
		out[metadataPondKey] = pond
	}
	return out
}

func (b *backend) cleanupCreateFailure(ctx context.Context, api *platinumClient, sandboxID string, cause error) error {
	cleanupCtx, cancel := b.cleanupContext(ctx)
	defer cancel()
	if err := api.DeleteSandbox(cleanupCtx, sandboxID); err != nil && !isPlatinumSandboxNotFound(err) {
		return errors.Join(cause, fmt.Errorf("platinum cleanup failed for sandbox %s; delete it in the Platinum dashboard or wait for its TTL: %w", sandboxID, err))
	}
	return cause
}

func (b *backend) cleanupTimeout() time.Duration {
	if b.cleanupTimeoutOverride > 0 {
		return b.cleanupTimeoutOverride
	}
	return platinumCleanupTimeout
}

func (b *backend) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), b.cleanupTimeout())
}

func shellArgv(source string) []string {
	return []string{"/bin/sh", "-c", shellLauncher, "crabbox", source}
}

func serverFromSandbox(claim core.LeaseClaim, sb platinumSandbox) core.Server {
	view := shared.SandboxLeaseView(providerName, targetLinux, claim, sb.ID, core.Blank(strings.TrimSpace(sb.Name), sb.ID), normalizedSandboxState(sb))
	if region := strings.TrimSpace(sb.Region); region != "" {
		view.Labels["region"] = region
	}
	return view
}

func resolveLeaseID(id, repoRoot string, reclaim bool, idleTimeout time.Duration, baseURL string) (string, string, string, error) {
	return shared.ResolveScopedLeaseID(id, shared.ScopedLeaseResolver{
		Provider:      providerName,
		LeasePrefix:   leasePrefix,
		ReadClaim:     core.ReadLeaseClaim,
		ListClaims:    listPlatinumLeaseClaims,
		ValidateClaim: func(claim core.LeaseClaim) error { return validatePlatinumClaimScope(claim, baseURL) },
		FinishClaim: func(claim core.LeaseClaim) (string, string, string, error) {
			return finishResolvedLease(claim, repoRoot, reclaim, idleTimeout, baseURL)
		},
		EmptyIdentifierError: func() error {
			return core.Exit(2, "provider=platinum requires a Crabbox-created sandbox slug or lease id")
		},
		UnclaimedIdentifierError: func(identifier string) error {
			return core.Exit(4, "platinum sandbox %q is not claimed by Crabbox; use a Crabbox slug or %s<sandbox-id>", identifier, leasePrefix)
		},
	})
}

func resolvePlatinumLeaseClaim(identifier, baseURL string) (core.LeaseClaim, bool, error) {
	return shared.ResolveScopedLeaseClaim(identifier, providerName, listPlatinumLeaseClaims, func(claim core.LeaseClaim) error {
		return validatePlatinumClaimScope(claim, baseURL)
	})
}

func finishResolvedLease(claim core.LeaseClaim, repoRoot string, reclaim bool, idleTimeout time.Duration, baseURL string, legacyRoot ...string) (string, string, string, error) {
	return shared.FinishScopedLease(claim, shared.ScopedLeaseFinishOptions{
		LegacyRoots:   legacyRoot,
		Provider:      providerName,
		LeasePrefix:   leasePrefix,
		RepoRoot:      repoRoot,
		Reclaim:       reclaim,
		IdleTimeout:   idleTimeout,
		ValidateClaim: func(claim core.LeaseClaim) error { return validatePlatinumClaimScope(claim, baseURL) },
	})
}

func newPlatinumClaimScope(baseURL, orgID string) (string, error) {
	orgID = strings.TrimSpace(orgID)
	if orgID == "" || strings.Contains(orgID, "/") {
		return "", core.Exit(5, "platinum returned an invalid organization id")
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", core.Exit(5, "generate platinum ownership token: %v", err)
	}
	return platinumEndpointScope(baseURL) + scopeOrgMarker + orgID + scopeOwnershipMarker + hex.EncodeToString(token[:]), nil
}

func validatePlatinumClaimScope(claim core.LeaseClaim, baseURL string) error {
	if !platinumClaimMatchesEndpoint(claim, baseURL) {
		return core.Exit(4, "platinum lease %q belongs to a different API endpoint; restore the endpoint used to create it", claim.LeaseID)
	}
	return nil
}

func platinumClaimMatchesEndpoint(claim core.LeaseClaim, baseURL string) bool {
	return strings.HasPrefix(strings.TrimSpace(claim.ProviderScope), platinumEndpointScope(baseURL)+scopeOrgMarker) &&
		claimOrganization(claim) != ""
}

func claimOrganization(claim core.LeaseClaim) string {
	_, rest, ok := strings.Cut(claim.ProviderScope, scopeOrgMarker)
	if !ok {
		return ""
	}
	org, _, ok := strings.Cut(rest, scopeOwnershipMarker)
	if !ok {
		return ""
	}
	return org
}

func confirmSameOrganization(ctx context.Context, api *platinumClient, claim core.LeaseClaim) error {
	identity, err := api.Identity(ctx)
	if err != nil {
		return err
	}
	if identity.OrgID != claimOrganization(claim) {
		return core.Exit(4, "platinum lease %q belongs to a different organization; use an API key for that organization", claim.LeaseID)
	}
	return nil
}

func validatePlatinumSandboxOwnership(claim core.LeaseClaim, sb platinumSandbox) error {
	if strings.TrimSpace(sb.ID) == "" {
		return core.Exit(5, "platinum returned a sandbox without an id")
	}
	if claim.LeaseID != leasePrefix+sb.ID ||
		sb.Metadata[metadataProviderKey] != providerName ||
		sb.Metadata[metadataScopeKey] != claim.ProviderScope {
		return core.Exit(4, "platinum sandbox %q ownership metadata does not match its local claim", sb.ID)
	}
	return nil
}

func platinumCommandEnv(env map[string]string) (map[string]string, []string) {
	if len(env) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(env))
	var stripped []string
	for name, value := range env {
		switch name {
		case "CRABBOX_PLATINUM_API_KEY", "PLATINUM_API_KEY":
			stripped = append(stripped, name)
		default:
			out[name] = value
		}
	}
	slices.Sort(stripped)
	return out, stripped
}

func normalizedSandboxState(sb platinumSandbox) string {
	return strings.ToLower(core.Blank(strings.TrimSpace(sb.State), "unknown"))
}

func isReadyState(state string) bool {
	return state == "running"
}

func isTerminalState(state string) bool {
	switch state {
	case "stopped", "archived", "failed-provision", "failed-start", "deleted":
		return true
	default:
		return false
	}
}

func newSandboxName(repo core.Repo) string {
	return namePrefix + shared.SandboxNameBase(repo.Name, namePrefix, 40) + "-" + shared.RandomSuffix()
}

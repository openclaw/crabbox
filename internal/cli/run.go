package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var runBeforeCommandSSHReadyTimeout = 2 * time.Minute

type runLeaseReadError struct {
	display ExitError
	cause   error
}

func (e runLeaseReadError) Error() string   { return e.display.Error() }
func (e runLeaseReadError) Unwrap() []error { return []error{e.display, e.cause} }

func currentRunLeaseExpiry(ctx context.Context, coord *CoordinatorClient, leaseID, provider string, server Server) (time.Time, error) {
	readCtx, cancel := context.WithTimeout(ctx, runRecorderRequestTimeout)
	defer cancel()
	lease, err := coord.getLease(readCtx, leaseID, "?projection=summary")
	if state := ctx.Err(); state != nil {
		return time.Time{}, state
	}
	deadline, _ := readCtx.Deadline()
	if err == nil && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	}
	if err != nil {
		var response CoordinatorHTTPError
		if errors.As(err, &response) && response.StatusCode == http.StatusUnauthorized {
			return time.Time{}, runLeaseReadError{Exit(7, "The command did not start because Crabbox could not sign in to the coordinator. Run `crabbox login` and try again."), err}
		}
		if errors.As(err, &response) && (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound) {
			return time.Time{}, runLeaseReadError{Exit(7, "The command did not start because the lease is missing or you cannot access it. Check your access or try again with a new lease."), err}
		}
		return time.Time{}, runLeaseReadError{Exit(7, "The command did not start because Crabbox could not check the lease. Try again when the connection is working."), err}
	}
	if lease.ID != leaseID || validateCoordinatorProviderIdentity(provider, leaseID, lease.Provider, server.legacyProvider) != nil || lease.Slug != ServerSlug(server) ||
		server.CloudID != "" && lease.CloudID != server.CloudID || server.ID != 0 && lease.ServerID != server.ID ||
		server.coordinatorCreatedAt != "" && lease.CreatedAt != server.coordinatorCreatedAt {
		return time.Time{}, Exit(7, "The command did not start because the lease changed. Try again with a new lease.")
	}
	expires, valid := parseLeaseLabelTime(lease.ExpiresAt)
	if !valid || !guestExpiryTimeValid(expires) {
		return time.Time{}, Exit(7, "The command did not start because Crabbox could not tell when the lease ends. Try again with a new lease.")
	}
	if lease.State != "active" || lease.CleanupStartedAt != "" || lease.CleanupStatus != "" || !time.Now().Before(expires) {
		return time.Time{}, Exit(7, "The command did not start because the lease has ended. Try again with a new lease.")
	}
	return expires, nil
}

func canPrepareNoSyncWithCommand(target SSHTarget, owner *workspaceOwner, script *RunScriptSpec, cfg Config, preflight, doctor bool, env runEnvSelection, artifactChanges []string) bool {
	for name := range env.Inline {
		if !IsRunExecutionMetadataEnvName(name) {
			return false
		}
	}
	return owner != nil && target.TargetOS != targetWindows && script == nil && !preflight && !doctor &&
		!cfg.Results.Auto && !cfg.Desktop && !cfg.Browser && len(env.Profile) == 0 && len(artifactChanges) == 0
}

func applyCapacityMarketFlag(cfg *Config, fs *flag.FlagSet, market string) error {
	if !flagWasSet(fs, "market") {
		return nil
	}
	switch market {
	case "spot", "on-demand":
		cfg.Capacity.Market = market
		MarkCapacityMarketExplicit(cfg)
		recordConfigInput(cfg, configInputGeneric, configInputFlag, true)
		return nil
	default:
		return Exit(2, "--market must be spot or on-demand")
	}
}

func applyServerTypeFlagOverrides(cfg *Config, fs *flag.FlagSet, serverType string) {
	if flagWasSet(fs, "type") {
		cfg.ServerType = serverType
		cfg.ServerTypeExplicit = true
		recordConfigInput(cfg, configInputGeneric, configInputFlag, true)
		return
	}
	if cfg.ServerTypeExplicit {
		return
	}
	if cfg.ServerType == "" || flagWasSet(fs, "provider") || flagWasSet(fs, "class") || flagWasSet(fs, "target") || flagWasSet(fs, "windows-mode") || flagWasSet(fs, "arch") {
		cfg.ServerType = serverTypeForConfig(*cfg)
	}
}

func (a App) warmup(ctx context.Context, args []string) error {
	return a.warmupWithLeaseObserver(ctx, args, nil)
}

func (a App) warmupWithLeaseObserver(ctx context.Context, args []string, observe func(LeaseTarget)) error {
	started := time.Now()
	defaults := defaultConfig()
	fs := newFlagSet("warmup", a.Stderr)
	leaseFlags := registerLeaseCreateFlags(fs, defaults)
	requestedLeaseID := fs.String("lease-id", "", "fixed lease ID for idempotent external-provider orchestration")
	awsRegionOnly := fs.String("aws-region-only", "", "require this AWS region for a coordinator-managed fixed lease")
	preservePromotedRoot := fs.Bool("aws-preserve-promoted-root", false, "size an AWS Linux image build lease to the selected promoted image root")
	keep := fs.Bool("keep", defaults.WarmupKeep, "retain server across runs; recorded idle/TTL expiry still applies (config: warmup.keep)")
	actionsRunner := fs.Bool("actions-runner", false, "register this box as an ephemeral GitHub Actions runner")
	reclaim := fs.Bool("reclaim", false, "claim this lease for the current repo")
	timingJSON := fs.Bool("timing-json", false, "print final timing as JSON")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	requestedSlug, err := requestedLeaseSlug(*leaseFlags.Slug)
	if err != nil {
		return err
	}
	cfg, err := loadConfigForFlags(fs)
	if err != nil {
		return err
	}
	markSynthesizedFlagInputs(&cfg, a.synthesizedFlagInputs)
	if !flagWasSet(fs, "keep") {
		*keep = cfg.WarmupKeep
	}
	if err := applyLeaseCreateFlags(&cfg, fs, leaseFlags); err != nil {
		return err
	}
	if flagWasSet(fs, "aws-region-only") {
		cfg.AWSRegion = strings.TrimSpace(*awsRegionOnly)
		if cfg.Provider != "aws" || cfg.AWSRegion == "" || strings.TrimSpace(*requestedLeaseID) == "" {
			return Exit(2, "--aws-region-only requires an AWS region, --provider aws, and a fixed --lease-id")
		}
		cfg.awsRegionOnly = true
	}
	cfg.awsPreservePromotedRoot = *preservePromotedRoot
	repo, err := findCommandRepo(&cfg)
	if err != nil {
		return err
	}
	if err := validateDirectLeaseCreation(cfg); err != nil {
		return err
	}
	backend, err := loadBackend(cfg, runtimeForApp(a))
	if err != nil {
		return err
	}
	if cfg.awsRegionOnly {
		if _, managed := backend.(*coordinatorLeaseBackend); !managed {
			return Exit(2, "--aws-region-only requires an AWS coordinator connection")
		}
	}
	if cfg.awsPreservePromotedRoot {
		if _, managed := backend.(*coordinatorLeaseBackend); !managed || cfg.Provider != "aws" || cfg.TargetOS != targetLinux {
			return Exit(2, "--aws-preserve-promoted-root requires a managed AWS Linux lease")
		}
	}
	if strings.TrimSpace(*requestedLeaseID) != "" {
		if !canonicalLeaseIDPattern.MatchString(strings.TrimSpace(*requestedLeaseID)) {
			return Exit(2, "--lease-id must match cbx_<12 lowercase hex characters>")
		}
		capable, ok := backend.(IdempotentLeaseIDBackend)
		if !ok || !capable.SupportsRequestedLeaseID() {
			return Exit(2, "provider=%s does not support fixed idempotent lease IDs", backend.Spec().Name)
		}
		unlock, err := lockFixedLeaseAcquisition(ctx, strings.TrimSpace(*requestedLeaseID))
		if err != nil {
			return err
		}
		defer unlock()
	}
	options := leaseOptionsFromConfig(cfg)
	a.reportDirectLeasePolicyNotice(cfg)
	if strings.TrimSpace(*requestedLeaseID) != "" {
		if fixed, ok := backend.(DelegatedFixedWarmupBackend); ok {
			return fixed.WarmupFixed(ctx, FixedWarmupRequest{
				WarmupRequest: WarmupRequest{Repo: repo, Options: options, Keep: *keep, Reclaim: *reclaim,
					ActionsRunner: *actionsRunner, RequestedSlug: requestedSlug, TimingJSON: *timingJSON,
					BeforeComplete: func() { a.syncExternalRunnersBestEffort(ctx, cfg, backend) }},
				RequestedLeaseID: strings.TrimSpace(*requestedLeaseID),
				OnAcquired: func(receipt FixedAcquisitionReceipt) error {
					return acknowledgeControllerAcquireIdentity(ctx, controllerAcquireIdentity{
						LeaseID: receipt.LeaseID, Slug: receipt.Slug, Provider: receipt.Provider, ResourceID: receipt.ResourceID,
					})
				},
			})
		}
	}
	// Fixed IDs must reach Acquire; delegated warmup has no durable-ID request.
	if delegated, ok := backend.(DelegatedRunBackend); ok && strings.TrimSpace(*requestedLeaseID) == "" {
		return delegated.Warmup(ctx, WarmupRequest{
			Repo: repo, Options: options, Keep: *keep, Reclaim: *reclaim,
			ActionsRunner: *actionsRunner, RequestedSlug: requestedSlug, TimingJSON: *timingJSON,
			BeforeComplete: func() { a.syncExternalRunnersBestEffort(ctx, cfg, backend) },
		})
	}
	sshBackend, ok := backend.(SSHLeaseBackend)
	if !ok {
		return Exit(2, "provider=%s does not support warmup", backend.Spec().Name)
	}
	if *actionsRunner {
		if err := validateActionsRunnerCapability(backend, cfg); err != nil {
			return err
		}
	}
	providerName := backend.Spec().Name
	var controllerOwnsCleanup atomic.Bool
	lease, err := sshBackend.Acquire(ctx, AcquireRequest{
		Repo: repo, Options: options, Keep: *keep, Reclaim: *reclaim,
		RequestedLeaseID: strings.TrimSpace(*requestedLeaseID), RequestedSlug: requestedSlug,
		OnAcquired: func(acquired LeaseTarget) error {
			err := acknowledgeControllerAcquireIdentity(ctx, controllerAcquireIdentityFromLease(providerName, acquired))
			if err == nil && controllerAcquireIdentityAcknowledgmentConfigured() {
				controllerOwnsCleanup.Store(true)
			}
			return err
		},
	})
	if err != nil {
		var rejected coordinatorCreationRejectedError
		if *timingJSON && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
			errors.As(err, &rejected) && rejected.requestedLeaseID == strings.TrimSpace(*requestedLeaseID) && rejected.provider == providerName {
			// Failure stdout is separate from untrusted diagnostic text, including
			// on older binaries that do not emit a typed rejection result.
			writeErr := writeTimingJSON(a.Stdout, timingReport{
				Provider: providerName,
				CreationRejected: &CreationRejection{
					Version: 1, RequestedLeaseID: rejected.requestedLeaseID, Code: "cost_limit_exceeded", Reason: rejected.reason,
				},
				TotalMs: time.Since(started).Milliseconds(), ExitCode: 1,
				RunStatus: RunStatusFailed, ErrorKind: RunErrorProvider,
			})
			return errors.Join(err, writeErr)
		}
		return err
	}
	server, target, leaseID := lease.Server, lease.SSH, lease.LeaseID
	// A fixed acquisition may adopt another caller's successful lease. Its known
	// identity remains replayable after orchestration failure, just like a fork.
	retainOnFailure := strings.TrimSpace(*requestedLeaseID) != "" || controllerOwnsCleanup.Load()
	applyResolvedServerConfig(&cfg, server)
	if err := a.claimLeaseTargetForRepoAndRegister(ctx, leaseID, ServerSlug(server), cfg, &server, target, repo.Root, *reclaim); err != nil {
		a.releaseWarmupLeaseAfterFailure(ctx, sshBackend, cfg, LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: lease.Coordinator}, retainOnFailure)
		return err
	}
	if observe != nil {
		observe(LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: lease.Coordinator})
	}
	if serverTailscaleMetadata(server).Enabled {
		target = bootstrapNetworkTarget(cfg, server, target)
		if err := waitForSSHReady(ctx, &target, a.Stderr, "tailscale metadata", 2*time.Minute); err == nil {
			a.refreshTailscaleMetadata(ctx, cfg, sshBackend, lease.Coordinator, lease.Coordinator != nil, &server, target, leaseID)
			refreshRunLeaseClaimEndpoint(leaseID, &server, target)
		} else {
			fmt.Fprintf(a.Stderr, "warning: tailscale metadata wait failed: %v\n", err)
		}
	}
	resolved, err := resolveNetworkTarget(ctx, cfg, server, target)
	if err != nil {
		a.releaseWarmupLeaseAfterFailure(ctx, sshBackend, cfg, LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: lease.Coordinator}, retainOnFailure)
		return err
	}
	target = resolved.Target
	refreshRunLeaseClaimEndpoint(leaseID, &server, target)
	if resolved.FallbackReason != "" {
		fmt.Fprintf(a.Stderr, "network fallback %s\n", resolved.FallbackReason)
	}
	network := resolved.Network
	meta := serverTailscaleMetadata(server)
	tailscaleSummary := ""
	if meta.Enabled {
		tailscaleSummary = " tailscale=" + blank(tailscaleTargetHost(meta), blank(meta.State, "requested"))
	}
	fmt.Fprintf(a.Stdout, "leased %s slug=%s provider=%s server=%s type=%s ip=%s%s idle_timeout=%s expires=%s\n", leaseID, blank(ServerSlug(server), "-"), cfg.Provider, server.DisplayID(), server.ServerType.Name, server.PublicNet.IPv4.IP, tailscaleSummary, cfg.IdleTimeout, blank(LeaseLabelTimeDisplay(server.Labels["expires_at"]), server.Labels["expires_at"]))
	fmt.Fprintf(a.Stdout, "ready ssh=%s@%s:%s network=%s workroot=%s\n", redactedSSHUser(cfg, server, target), target.Host, target.Port, network, cfg.WorkRoot)
	a.startRegisteredWebVNCDaemonBestEffort(ctx, cfg, target, leaseID, *keep)
	if *actionsRunner {
		ghRepo, err := resolveGitHubRepo(repo, cfg.Actions.Repo)
		if err != nil {
			return err
		}
		if err := a.registerGitHubActionsRunner(ctx, cfg, &server, target, leaseID, ServerSlug(server), ghRepo, "", nil); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.Stdout, "warmup complete total=%s\n", time.Since(started).Round(time.Millisecond))
	if *timingJSON {
		total := time.Since(started)
		if err := writeTimingJSON(a.Stderr, timingReport{
			CreationEvents: creationTimingEvents(lease.runnerTiming),
			Provider:       cfg.Provider,
			LeaseID:        leaseID,
			Slug:           ServerSlug(server),
			TotalMs:        total.Milliseconds(),
			ExitCode:       0,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a App) releaseWarmupLeaseAfterFailure(ctx context.Context, backend SSHLeaseBackend, cfg Config, lease LeaseTarget, retain bool) {
	if retain {
		return
	}
	a.releaseBackendLeaseBestEffort(ctx, backend, cfg, lease)
}

type benchmarkRecordContext struct {
	Source      string
	RepeatIndex int
	ColdRun     *bool
	OnRecord    func()
}

type runFlagValues struct {
	Lease                  leaseCreateFlagValues
	LeaseID                *string
	Keep                   *bool
	KeepOnFailure          *bool
	NoSync                 *bool
	SyncOnly               *bool
	NoHydrate              *bool
	DebugSync              *bool
	ShellMode              *bool
	ChecksumSync           *bool
	ForceSyncLarge         *bool
	FullResync             *bool
	FreshSync              *bool
	JUnitResults           *string
	ResultsAuto            *bool
	FailOnTestFailures     *bool
	CaptureStdout          *string
	CaptureStderr          *string
	CaptureOnFail          *bool
	Preflight              *bool
	PreflightTools         *string
	ScriptPath             *string
	ScriptStdin            *bool
	FreshPR                *string
	ApplyLocalPatch        *bool
	EnvHelper              *string
	RunLabel               *string
	PresetName             *string
	Scenario               *string
	EmitProof              *string
	ProofTemplate          *string
	AttestOut              *string
	AttestKeyOverride      *string
	StopAfter              *string
	LeaseOutput            *string
	ReadyPool              *string
	ReadyPoolCompatibility *string
	ReadyPoolAccess        *bool
	ReadyPoolDuration      *time.Duration
	ReadyPoolIdentity      *string
	ReadyPoolReturn        *string
	Downloads              *stringListFlag
	AllowEnv               *stringListFlag
	EnvProfiles            *stringListFlag
	PresetVars             *stringListFlag
	ArtifactGlobs          *stringListFlag
	RequiredArtifacts      *stringListFlag
	RequiredSchemas        *stringListFlag
	Reclaim                *bool
	TimingJSON             *bool
	TimingRecord           *string
	RecordLocal            *bool
}

func registerRunFlags(fs *flag.FlagSet, defaults Config, options leaseCreateFlagRegistrationOptions) runFlagValues {
	leaseFlags := registerLeaseCreateFlagsWithOptions(fs, defaults, options)
	values := runFlagValues{
		Lease:                  leaseFlags,
		LeaseID:                fs.String("id", "", "existing lease or server id"),
		Keep:                   fs.Bool("keep", false, "keep server after command"),
		KeepOnFailure:          fs.Bool("keep-on-failure", false, "keep a newly acquired lease when the remote command exits non-zero (does not retain failed acquisitions)"),
		NoSync:                 fs.Bool("no-sync", false, "skip local file transfer (unsupported by Blacksmith Testbox)"),
		SyncOnly:               fs.Bool("sync-only", false, "sync and exit"),
		NoHydrate:              fs.Bool("no-hydrate", false, "skip configured Actions hydration"),
		DebugSync:              fs.Bool("debug", false, "print detailed sync timing"),
		ShellMode:              fs.Bool("shell", false, "run command through the remote shell"),
		ChecksumSync:           fs.Bool("checksum", false, "use checksum rsync instead of size/time"),
		ForceSyncLarge:         fs.Bool("force-sync-large", false, "allow unusually large sync candidates"),
		FullResync:             fs.Bool("full-resync", false, "reset the remote workdir and force a complete sync"),
		FreshSync:              fs.Bool("fresh-sync", false, "alias for --full-resync"),
		JUnitResults:           fs.String("junit", "", "comma-separated remote JUnit XML paths to record"),
		ResultsAuto:            fs.Bool("results-auto", false, "scan common remote JUnit XML paths after the command"),
		FailOnTestFailures:     fs.Bool("fail-on-test-failures", false, "exit non-zero when collected JUnit reports contain failures or errors"),
		CaptureStdout:          fs.String("capture-stdout", "", "write remote stdout to a local file instead of the terminal"),
		CaptureStderr:          fs.String("capture-stderr", "", "write remote stderr to a local file instead of the terminal"),
		CaptureOnFail:          fs.Bool("capture-on-fail", false, "compatibility alias; failure bundles are saved by default on non-zero exit"),
		Preflight:              fs.Bool("preflight", false, "print remote capability preflight before running the command"),
		PreflightTools:         fs.String("preflight-tools", "", "comma-separated preflight tools to probe; overrides run.preflightTools; list names with 'crabbox preflight-tools'"),
		ScriptPath:             fs.String("script", "", "on POSIX SSH leases, upload and run a standalone content-hashed copy under .crabbox/scripts/; delegated module runtimes use source input"),
		ScriptStdin:            fs.Bool("script-stdin", false, "read a script from stdin, upload it, and run it"),
		FreshPR:                fs.String("fresh-pr", "", "run from a fresh remote checkout of a GitHub PR: owner/repo#123, URL, or number"),
		ApplyLocalPatch:        fs.Bool("apply-local-patch", false, "apply the local git diff on top of --fresh-pr checkout"),
		EnvHelper:              fs.String("env-helper", "", "persist profile env as a reusable remote helper name under .crabbox/env/"),
		RunLabel:               fs.String("label", "", "human-readable label for this run"),
		PresetName:             fs.String("preset", "", "configured profile preset to expand into a command"),
		Scenario:               fs.String("scenario", "", "preset variable shorthand for --preset-var scenario=<value>"),
		EmitProof:              fs.String("emit-proof", "", "write a generated proof block after a successful run"),
		ProofTemplate:          fs.String("proof-template", "", "proof template name from the selected profile"),
		AttestOut:              fs.String("attest", "", "write a signed receipt after a completed run"),
		AttestKeyOverride:      fs.String("attest-key", "", "path to an existing PKCS8 PEM ed25519 private key for --attest"),
		StopAfter:              fs.String("stop-after", "", "stop policy for the lease: success, always, failure, or never"),
		LeaseOutput:            fs.String("lease-output", "", "write a retained JSON lease handle for orchestrators on supported providers"),
		ReadyPool:              fs.String("pool", "", "borrow a broker ready-pool lease"),
		ReadyPoolCompatibility: fs.String("pool-compatibility-key", "", "provider-neutral ready-pool capability and size key"),
		ReadyPoolAccess:        fs.Bool("pool-access", false, "use bounded portable typed-pool access"),
		ReadyPoolDuration:      fs.Duration("pool-duration", 30*time.Minute, "immutable borrow duration, maximum 30m"),
		ReadyPoolIdentity:      fs.String("pool-identity-file", "", "generated typed ready-pool identity JSON"),
		ReadyPoolReturn:        fs.String("pool-return", "auto", "ready-pool return policy: auto, ready, drain, release"),
		Downloads:              &stringListFlag{},
		AllowEnv:               &stringListFlag{},
		EnvProfiles:            &stringListFlag{},
		PresetVars:             &stringListFlag{},
		ArtifactGlobs:          &stringListFlag{},
		RequiredArtifacts:      &stringListFlag{},
		RequiredSchemas:        &stringListFlag{},
	}
	fs.Var(values.Downloads, "download", "download a remote file after command success: remote=local; repeatable")
	fs.Var(values.AllowEnv, "allow-env", "allow an environment variable for this run; repeatable or comma-separated")
	fs.Var(values.EnvProfiles, "env-from-profile", "load allowed environment values from a local profile file; repeatable")
	fs.Var(values.PresetVars, "preset-var", "preset template variable name=value; repeatable or comma-separated")
	fs.Var(values.ArtifactGlobs, "artifact-glob", "collect remote files matching a safe glob into a local run artifact tarball; repeatable")
	fs.Var(values.RequiredArtifacts, "require-artifact", "require a remote file matching a safe glob after command success; repeatable")
	fs.Var(values.RequiredSchemas, "require-artifact-schema", "validate a required artifact's JSON content against a schema file after command success: remote=schema.json; repeatable")
	values.Reclaim = fs.Bool("reclaim", false, "claim this lease for the current repo")
	values.TimingJSON = fs.Bool("timing-json", false, "print final timing as JSON")
	values.TimingRecord = fs.String("timing-record", "", "append final timing to benchmark JSONL store: default, off, or path")
	values.RecordLocal = fs.Bool("record-local", false, "retain private bounded local run history")
	return values
}

func loadRunConfig(fs *flag.FlagSet, flags runFlagValues, target leaseFlagTarget, mutateExternal bool, identity *CoordinatorReadyPoolIdentityV1) (Config, error) {
	cfg, err := loadConfigForFlags(fs)
	if err != nil {
		return Config{}, err
	}
	markSynthesizedFlagInputs(&cfg, target.SynthesizedInputs)
	cfg.Profile = *flags.Lease.Profile
	recordConfigInput(&cfg, configInputGeneric, configInputFlag, flagWasSet(fs, "profile"))
	if err := applySelectedProfileConfig(&cfg); err != nil {
		return Config{}, err
	}
	if identity != nil {
		if err := bindReadyPoolIdentityProviderConfig(&cfg, fs, flags.Lease.Provider, *identity); err != nil {
			return Config{}, err
		}
	}
	if err := applyLeaseCreateFlagsForTarget(&cfg, fs, flags.Lease, target, mutateExternal); err != nil {
		return Config{}, err
	}
	if identity != nil {
		if err := validateReadyPoolIdentityProviderConfig(cfg, *identity); err != nil {
			return Config{}, err
		}
	}
	if flagWasSet(fs, "record-local") {
		cfg.RecordLocal = *flags.RecordLocal
	}
	return cfg, nil
}

// Shared projection for run and generated probes; runtime metadata is added later.
func runRequestFromFlags(cfg Config, flags runFlagValues, command []string) RunRequest {
	return RunRequest{
		ID:                    *flags.LeaseID,
		ReuseLease:            *flags.LeaseID != "",
		Options:               leaseOptionsFromConfig(cfg),
		Keep:                  *flags.Keep,
		KeepOnFailure:         *flags.KeepOnFailure,
		Reclaim:               *flags.Reclaim,
		NoSync:                *flags.NoSync,
		NoHydrate:             *flags.NoHydrate,
		SyncOnly:              *flags.SyncOnly,
		DebugSync:             *flags.DebugSync,
		ShellMode:             *flags.ShellMode,
		ChecksumSync:          *flags.ChecksumSync,
		ForceSyncLarge:        *flags.ForceSyncLarge,
		FullResync:            *flags.FullResync || *flags.FreshSync,
		EnvHelper:             strings.TrimSpace(*flags.EnvHelper),
		CaptureStdout:         *flags.CaptureStdout,
		CaptureStderr:         *flags.CaptureStderr,
		CaptureOnFail:         *flags.CaptureOnFail,
		Preflight:             *flags.Preflight,
		Downloads:             append([]string(nil), (*flags.Downloads)...),
		ScriptRequested:       *flags.ScriptPath != "" || *flags.ScriptStdin,
		ApplyLocalPatch:       *flags.ApplyLocalPatch,
		Command:               command,
		Label:                 strings.TrimSpace(*flags.RunLabel),
		RequestedSlug:         strings.TrimSpace(*flags.Lease.Slug),
		TimingJSON:            *flags.TimingJSON,
		ArtifactGlobs:         append([]string(nil), (*flags.ArtifactGlobs)...),
		RequiredArtifactGlobs: appendUniqueStrings(nil, (*flags.RequiredArtifacts)...),
		EmitProof:             strings.TrimSpace(*flags.EmitProof),
		ProofTemplate:         strings.TrimSpace(*flags.ProofTemplate),
		StopAfter:             strings.TrimSpace(*flags.StopAfter),
	}
}

func (a App) runCommand(ctx context.Context, args []string) error {
	return a.runCommandWithBenchmarkRecord(ctx, args, benchmarkRecordContext{})
}

func (a App) runCommandWithBenchmarkRecord(ctx context.Context, args []string, benchmarkCtx benchmarkRecordContext) (err error) {
	timeline := newRunTimeline(time.Now())
	timelineEnabled := false
	runtimeScope := newNativeRuntimeScope()
	if runtimeScope.selected() {
		a.Stderr = &synchronizedFanoutWriter{writers: []io.Writer{a.Stderr}}
	}
	ctx = context.WithValue(ctx, nativeRuntimeScopeKey{}, runtimeScope)
	ctx = contextWithoutNativeRuntimeAdmission(context.WithValue(ctx, nativeRuntimeLeaseKey{}, ""))
	operationCtx := ctx
	defer func() { err = errors.Join(err, runtimeScope.finish(context.WithoutCancel(operationCtx))) }()
	defaults := defaultConfig()
	fs := newFlagSet("run", a.Stderr)
	runFlags := registerRunFlags(fs, defaults, ordinaryLeaseCreateFlagRegistrationOptions())
	gitSeedRange := fs.String("git-seed-range", "", "import only BASE..HEAD above an anonymously fetchable HTTPS base (full commit IDs)")
	gitSeedSource := fs.String("git-seed-source", "", "Git metadata source: origin or explicit offline local objects")
	var requiredArtifactChanges stringListFlag
	fs.Var(&requiredArtifactChanges, "require-artifact-change", "require created or changed bytes at an exact relative file path after successful Linux SSH execution; identical rewrites fail; repeatable")
	var failureDownloads stringListFlag
	fs.Var(&failureDownloads, "download-on-failure", "download remote=local after a confirmed nonzero Linux SSH workload exit; repeatable")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if flagWasSet(fs, "pool-identity-file") && strings.TrimSpace(*runFlags.ReadyPool) == "" {
		return Exit(2, "--pool-identity-file requires --pool")
	}
	leaseFlags := runFlags.Lease
	leaseIDFlag := runFlags.LeaseID
	keep := runFlags.Keep
	keepOnFailure := runFlags.KeepOnFailure
	noSync := runFlags.NoSync
	syncOnly := runFlags.SyncOnly
	noHydrate := runFlags.NoHydrate
	debugSync := runFlags.DebugSync
	shellMode := runFlags.ShellMode
	checksumSync := runFlags.ChecksumSync
	forceSyncLarge := runFlags.ForceSyncLarge
	fullResync := runFlags.FullResync
	freshSync := runFlags.FreshSync
	junitResults := runFlags.JUnitResults
	resultsAuto := runFlags.ResultsAuto
	failOnTestFailures := runFlags.FailOnTestFailures
	captureStdout := runFlags.CaptureStdout
	captureStderr := runFlags.CaptureStderr
	captureOnFail := runFlags.CaptureOnFail
	preflight := runFlags.Preflight
	preflightTools := runFlags.PreflightTools
	scriptPath := runFlags.ScriptPath
	scriptStdin := runFlags.ScriptStdin
	freshPRValue := runFlags.FreshPR
	applyLocalPatch := runFlags.ApplyLocalPatch
	envHelper := runFlags.EnvHelper
	runLabel := runFlags.RunLabel
	presetName := runFlags.PresetName
	scenario := runFlags.Scenario
	emitProof := runFlags.EmitProof
	proofTemplate := runFlags.ProofTemplate
	attestOut := runFlags.AttestOut
	attestKeyOverride := runFlags.AttestKeyOverride
	stopAfter := runFlags.StopAfter
	leaseOutput := runFlags.LeaseOutput
	readyPool := runFlags.ReadyPool
	readyPoolCompatibilityKey := runFlags.ReadyPoolCompatibility
	readyPoolReturn := runFlags.ReadyPoolReturn
	downloads := append(stringListFlag(nil), (*runFlags.Downloads)...)
	allDownloads := append(append([]string{}, downloads...), failureDownloads...)
	for _, spec := range failureDownloads {
		if _, err := parseRunDownloadSpec(spec); err != nil {
			return Exit(2, "--download-on-failure expects remote=local")
		}
	}
	allowEnvFlags := append(stringListFlag(nil), (*runFlags.AllowEnv)...)
	envProfileFlags := append(stringListFlag(nil), (*runFlags.EnvProfiles)...)
	presetVars := append(stringListFlag(nil), (*runFlags.PresetVars)...)
	artifactGlobs := append(stringListFlag(nil), (*runFlags.ArtifactGlobs)...)
	requiredArtifactGlobs := append(stringListFlag(nil), (*runFlags.RequiredArtifacts)...)
	requiredArtifactSchemas := append(stringListFlag(nil), (*runFlags.RequiredSchemas)...)
	reclaim := runFlags.Reclaim
	timingJSON := runFlags.TimingJSON
	timingRecord := runFlags.TimingRecord
	timingRecordPath, timingRecordEnabled, err := resolveBenchmarkTimingStore(*timingRecord)
	if err != nil {
		return err
	}
	if err := preflightAttestPaths(attestPathPreflight{
		Receipt:             *attestOut,
		KeyOverride:         *attestKeyOverride,
		LeaseOutput:         *leaseOutput,
		EmitProof:           *emitProof,
		CaptureStdout:       *captureStdout,
		CaptureStderr:       *captureStderr,
		TimingRecord:        timingRecordPath,
		TimingRecordEnabled: timingRecordEnabled,
		Downloads:           allDownloads,
	}); err != nil {
		return err
	}
	var cleanup leaseCleanupResult
	var cleanupFailure string
	recordCleanupFailure := func(reason string, failure error) {
		if failure != nil && cleanupFailure == "" {
			cleanupFailure = reason
		}
	}
	var finalizeFailureDigest func()
	var runFailure error
	returnedRunError := &err
	recorder := &runRecorder{}
	var observation *RunObservation
	var prepareTerminalRun func()
	var finalizeTerminalRun func()
	var finalTimingReport *timingReport
	var artifactChangeResults []ArtifactChangeResult
	var timingRecordRepo Repo
	var timingRecordCommand []string
	var timingRecordColdRun *bool
	var delegatedTimingCapture *capturedTimingReportWriter
	var runnerObservedStartedAt time.Time
	var delegatedProviderEndedAt time.Time
	delegatedRoute := false
	snapshotFinalTimingReport := func(frozenAt time.Time) (timingReport, bool) {
		if finalTimingReport == nil {
			return timingReport{}, false
		}
		report := *finalTimingReport
		report.ArtifactChanges = artifactChangeResults
		report.Artifacts = append([]runArtifact(nil), report.Artifacts...)
		if !runnerObservedStartedAt.IsZero() && !frozenAt.Before(runnerObservedStartedAt) {
			report.RunnerTotalMs = durationMillisecondsCeil(frozenAt.Sub(runnerObservedStartedAt))
		}
		if delegatedRoute && !delegatedProviderEndedAt.IsZero() && report.RunnerTotalMs > 0 {
			providerMs := durationMillisecondsCeil(delegatedProviderEndedAt.Sub(runnerObservedStartedAt))
			clientMs := report.RunnerTotalMs - providerMs - cleanup.Duration.Milliseconds()
			if clientMs > 0 {
				report.RunnerPhases = append(report.RunnerPhases, RunnerPhase{Name: "unattributed", Ms: clientMs})
			}
		}
		cleanup.apply(&report)
		if timelineEnabled {
			report.RunnerTotalMs, report.RunnerPhases = timeline.snapshot(frozenAt)
			report.TerminalPending = recorder.runID != "" && !recorder.terminalAttempted && !recorder.finished
		}
		if err != nil && report.ExitCode == 0 {
			report.ExitCode = ExitCodeForError(err, 7)
			report.RunStatus = ""
			report.ErrorKind = ""
		}
		return finalizeTimingReport(report), true
	}
	defer func() {
		timeline.advance("local.finalize")
		if finalizeFailureDigest != nil {
			finalizeFailureDigest()
		}
		if prepareTerminalRun != nil {
			prepareTerminalRun()
		}
		frozenAt := time.Now()
		report, hasReport := snapshotFinalTimingReport(frozenAt)
		if hasReport && timingRecordEnabled {
			recordColdRun := timingRecordColdRun
			if benchmarkCtx.ColdRun != nil {
				recordColdRun = benchmarkCtx.ColdRun
			}
			record := newBenchmarkTimingRecord(time.Now().UTC(), firstNonBlank(strings.TrimSpace(benchmarkCtx.Source), "run"), report, timingRecordRepo, timingRecordCommand, recordColdRun, benchmarkCtx.RepeatIndex)
			if writeErr := appendBenchmarkTimingRecord(timingRecordPath, record); writeErr != nil {
				if err != nil {
					fmt.Fprintf(a.Stderr, "warning: benchmark timing record skipped: %v\n", writeErr)
				}
				err = errors.Join(err, writeErr)
				runFailure = errors.Join(runFailure, writeErr)
				if prepareTerminalRun != nil {
					prepareTerminalRun()
				}
				report, _ = snapshotFinalTimingReport(frozenAt)
			} else {
				if benchmarkCtx.OnRecord != nil {
					benchmarkCtx.OnRecord()
				}
				fmt.Fprintf(a.Stderr, "benchmark timing record appended path=%s observations=1\n", timingRecordPath)
			}
		}
		timingJSONWritten := false
		if hasReport && *timingJSON {
			if writeErr := writeTimingJSON(a.Stderr, report); writeErr != nil {
				timingErr := Exit(7, "write timing JSON: %v", writeErr)
				err = errors.Join(err, timingErr)
				runFailure = errors.Join(runFailure, timingErr)
				if prepareTerminalRun != nil {
					prepareTerminalRun()
				}
			} else {
				timingJSONWritten = true
			}
		}
		if finalizeTerminalRun != nil {
			timeline.advance("history.finish")
			finalizeTerminalRun()
		}
		timeline.advance("local.finalize")
		if cleanupErr := recorder.pendingFinishCleanupErr; cleanupErr != nil {
			fmt.Fprintf(a.Stderr, "terminal committed; pending finish cleanup failed: %s\n", recorder.redactDiagnostic(cleanupErr.Error()))
			if timingJSONWritten && !report.TerminalPending {
				// The first timing write must precede terminal commit so a sink
				// failure remains part of the original receipt. A late cleanup
				// warning needs a final report. Reused no-sync runs emit their
				// completed snapshot below; other routes repeat the frozen one.
				if writeErr := writeTimingJSON(a.Stderr, report); writeErr != nil {
					err = errors.Join(err, Exit(7, "write final timing JSON after pending finish cleanup diagnostic: %v", writeErr))
				}
			}
		}
		recorder.Failed(runFailure)
		if observation != nil {
			observedAt := frozenAt
			if timelineEnabled {
				observedAt = time.Now()
			}
			localReport, localHasReport := snapshotFinalTimingReport(observedAt)
			observation.finish(localReport, localHasReport, err, recorder)
		}
		if timingJSONWritten && report.TerminalPending {
			// The first write must succeed before signing the terminal outcome.
			// This final snapshot also includes durable history confirmation.
			report, _ = snapshotFinalTimingReport(time.Now())
			if writeErr := writeTimingJSON(a.Stderr, report); writeErr != nil {
				err = errors.Join(err, Exit(7, "write final timing JSON: %v", writeErr))
			}
		}
	}()
	command := fs.Args()
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	runLabelValue := strings.TrimSpace(*runLabel)
	requestedSlug, err := requestedLeaseSlug(*leaseFlags.Slug)
	if err != nil {
		return err
	}
	if requestedSlug != "" && strings.TrimSpace(*leaseIDFlag) != "" {
		return Exit(2, "--slug only applies when creating a new lease; omit --id or use the existing slug")
	}
	if strings.TrimSpace(*readyPool) != "" && strings.TrimSpace(*leaseIDFlag) != "" {
		return Exit(2, "--pool borrows the lease id; omit --id")
	}
	if strings.TrimSpace(*readyPoolCompatibilityKey) != "" && strings.TrimSpace(*readyPool) == "" {
		return Exit(2, "--pool-compatibility-key requires --pool")
	}
	if strings.TrimSpace(*readyPool) != "" && strings.TrimSpace(*stopAfter) != "" {
		return Exit(2, "--pool uses --pool-return for cleanup policy; omit --stop-after")
	}
	if strings.TrimSpace(*readyPool) != "" && (*keep || *keepOnFailure) {
		return Exit(2, "--pool uses --pool-return for lifecycle; omit --keep and --keep-on-failure")
	}
	if err := validateReadyPoolRunReturnPolicy(*readyPoolReturn); err != nil {
		return err
	}
	fullResyncRequested := *fullResync || *freshSync
	if strings.TrimSpace(*readyPool) != "" && fullResyncRequested {
		return Exit(2, "--pool cannot be combined with --full-resync or --fresh-sync")
	}

	if *runFlags.ReadyPoolAccess && (strings.TrimSpace(*readyPool) == "" || strings.TrimSpace(*runFlags.ReadyPoolIdentity) == "") {
		return Exit(2, "--pool-access requires --pool and --pool-identity-file")
	}
	var portableReceiptPath string
	var portableBorrowStarted time.Time
	var portableTimings poolAccessTimings
	var readyPoolIdentity *CoordinatorReadyPoolIdentityV1
	if flagWasSet(fs, "pool-identity-file") {
		identity, identityErr := loadReadyPoolIdentity(*runFlags.ReadyPoolIdentity)
		if identityErr != nil {
			return identityErr
		}
		readyPoolIdentity = &identity
	}
	cfg, err := loadRunConfig(fs, runFlags, leaseFlagTarget{ID: *leaseIDFlag, Reuse: *leaseIDFlag != "", SynthesizedInputs: a.synthesizedFlagInputs}, true, readyPoolIdentity)
	if err != nil {
		return err
	}
	cfg.runEnvDenylist = a.runEnvDenylist
	if err := validateReadyPoolImageRequirements(cfg.imageRequirements, *readyPool); err != nil {
		return err
	}
	expansion, err := expandRunProfile(cfg, *presetName, *scenario, presetVars, command, *shellMode, *preflight, artifactGlobs, *proofTemplate)
	if err != nil {
		return err
	}
	command = expansion.Command
	if a.runLiteralArgv {
		expansion.LiteralArgs = make(map[int]bool, len(command))
		for i := range command {
			expansion.LiteralArgs[i] = true
		}
	}
	*shellMode = expansion.Shell
	*preflight = expansion.Preflight
	if expansion.ProofTemplate != "" {
		*proofTemplate = expansion.ProofTemplate
	}
	if expansion.PresetName != "" {
		fmt.Fprintln(a.Stderr, formatExpandedPresetCommand(expansion.PresetName, command, *shellMode, expansion.Env, expansion.LiteralArgs))
	}
	if len(command) == 0 && *scriptPath == "" && !*scriptStdin && !*syncOnly {
		return Exit(2, "usage: crabbox run [flags] -- <command...>")
	}
	if err := validateRunStopAfterPolicy(*stopAfter); err != nil {
		return err
	}
	if err := validateRunArtifactGlobs(expansion.ArtifactGlobs); err != nil {
		return err
	}
	requiredArtifactGlobs = appendUniqueStrings(nil, requiredArtifactGlobs...)
	if err := validateArtifactChangePaths(requiredArtifactChanges); err != nil {
		return err
	}
	requiredArtifactChanges = appendUniqueStrings(nil, requiredArtifactChanges...)
	artifactChangeResults = initialArtifactChanges(requiredArtifactChanges)
	if err := validateRequiredRunArtifactGlobs(requiredArtifactGlobs); err != nil {
		return err
	}
	requiredArtifactSchemas = appendUniqueStrings(nil, requiredArtifactSchemas...)
	loadedArtifactSchemas, err := loadRequireArtifactSchemas(requiredArtifactSchemas)
	if err != nil {
		return err
	}
	runArtifactGlobs := appendUniqueStrings(append([]string{}, expansion.ArtifactGlobs...), requiredArtifactGlobs...)
	if *syncOnly {
		if len(requiredArtifactChanges) > 0 {
			return Exit(2, "--require-artifact-change cannot be combined with --sync-only")
		}
		if len(failureDownloads) > 0 {
			return Exit(2, "--download-on-failure cannot be combined with --sync-only")
		}
		if len(expansion.ArtifactGlobs) > 0 {
			return Exit(2, "--artifact-glob cannot be combined with --sync-only")
		}
		if len(requiredArtifactGlobs) > 0 {
			return Exit(2, "--require-artifact cannot be combined with --sync-only")
		}
		if len(requiredArtifactSchemas) > 0 {
			return Exit(2, "--require-artifact-schema cannot be combined with --sync-only")
		}
		if strings.TrimSpace(*emitProof) != "" {
			return Exit(2, "--emit-proof cannot be combined with --sync-only")
		}
		if strings.TrimSpace(*attestOut) != "" {
			return Exit(2, "--attest cannot be combined with --sync-only")
		}
	}
	if err := preflightRunOutputCollisions("lease output", strings.TrimSpace(*leaseOutput), *captureStdout, *captureStderr, allDownloads); err != nil {
		return err
	}
	if err := preflightRunLocalOutputs(*captureStdout, *captureStderr, allDownloads); err != nil {
		return err
	}
	if strings.TrimSpace(*leaseOutput) != "" {
		if err := preflightLocalOutputPath("lease output", strings.TrimSpace(*leaseOutput), false, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(*emitProof) != "" {
		if strings.TrimSpace(*leaseOutput) != "" {
			samePath, err := sameLocalOutputPath(strings.TrimSpace(*leaseOutput), strings.TrimSpace(*emitProof))
			if err != nil {
				return err
			}
			if samePath {
				return Exit(2, "lease output and emit proof paths must be different")
			}
		}
		if err := preflightRunOutputCollisions("emit proof", strings.TrimSpace(*emitProof), *captureStdout, *captureStderr, allDownloads); err != nil {
			return err
		}
		if strings.TrimSpace(*proofTemplate) != "" {
			if _, ok := cfg.ProofTemplates[strings.TrimSpace(*proofTemplate)]; !ok {
				return Exit(2, "proof template %q is not configured for profile %q", strings.TrimSpace(*proofTemplate), cfg.Profile)
			}
		}
		if err := preflightLocalOutputPath("emit proof", strings.TrimSpace(*emitProof), true, true); err != nil {
			return err
		}
	}
	if strings.TrimSpace(*attestOut) != "" {
		attestPath := strings.TrimSpace(*attestOut)
		if err := preflightLocalOutputPath("attest receipt", attestPath, true, true); err != nil {
			return err
		}
	}
	applyRunEnvAllowFlags(&cfg, allowEnvFlags)
	if *preflightTools != "" {
		cfg.Run.PreflightTools = parsePreflightToolsOverride(*preflightTools)
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, true)
	}
	if *preflight {
		if err := validatePreflightTools(cfg.Run.PreflightTools); err != nil {
			return err
		}
	}
	if flagWasSet(fs, "checksum") {
		cfg.Sync.Checksum = *checksumSync
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, true)
	}
	if flagWasSet(fs, "git-seed-source") {
		cfg.Sync.GitSeedSource = *gitSeedSource
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, true)
	}
	if !*noSync {
		if err := validateGitSeedSource(cfg); err != nil {
			return err
		}
		if err := validateSyncCompression(cfg); err != nil {
			return err
		}
	}
	localGitSeed := !*noSync && effectiveGitSeedSource(cfg) == "local"
	rangeRequested := flagWasSet(fs, "git-seed-range")
	if rangeRequested && (*gitSeedRange == "" || *noSync || localGitSeed || !cfg.Sync.GitSeed || cfg.Sync.GitOverlay || effectiveSyncSource(cfg) != "git" || *leaseIDFlag != "" || *readyPool != "" || *freshPRValue != "" || *applyLocalPatch || !*noHydrate || cfg.TargetOS == targetWindows) {
		return Exit(2, "--git-seed-range requires a fresh POSIX Git workspace with origin seeding and --no-hydrate; incompatible with other checkout modes")
	}
	if localGitSeed && (strings.TrimSpace(*freshPRValue) != "" || *applyLocalPatch || strings.TrimSpace(*readyPool) != "" || shouldAutoHydrateActions(cfg, *noHydrate, false, FreshPRSpec{}, *syncOnly)) {
		return Exit(2, "local Git seeding owns metadata and cannot use fresh PR, ready-pool or Actions hydration; use a raw workspace with --no-hydrate")
	}
	if *junitResults != "" {
		cfg.Results.JUnit = splitCommaList(*junitResults)
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, true)
	}
	if flagWasSet(fs, "results-auto") {
		cfg.Results.Auto = *resultsAuto
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, true)
	}
	if flagWasSet(fs, "fail-on-test-failures") {
		cfg.Results.FailOnFailures = *failOnTestFailures
		recordConfigInput(&cfg, configInputGeneric, configInputFlag, true)
	}
	repo, err := findSyncRepo(cfg, !*noSync)
	if err != nil {
		return err
	}
	cfg.claimLegacyRoot = repo.LegacyRoot
	var jjSource jujutsuSource
	if *applyLocalPatch {
		boundary, err := nearestRepositoryBoundary(repo.Root, "")
		if err != nil {
			return err
		}
		if boundary.kind == repositoryBoundaryNativeJujutsu {
			return Exit(6, "native Jujutsu workspace does not support --apply-local-patch; run the exact @ tree without --fresh-pr")
		}
	}
	if !*noSync && strings.TrimSpace(*freshPRValue) == "" {
		repo, jjSource, err = prepareJujutsuSource(ctx, repo, cfg)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, jjSource.cleanup()) }()
	}
	identityRepo := repo
	if jjSource.Commit != "" {
		identityRepo.Root = jjSource.WorkspaceRoot
		cfg.Sync.BaseRef = normalizedOriginBranch(cfg.Sync.BaseRef)
		fmt.Fprintf(a.Stderr, "native jj source revision=%s operation=%s\n", jjSource.Commit, jjSource.Operation)
		if strings.TrimSpace(*readyPool) != "" || shouldAutoHydrateActions(cfg, *noHydrate, false, FreshPRSpec{}, *syncOnly) {
			return Exit(2, "native jj sync requires an ordinary workspace without ready-pool reuse or Actions hydration; use --no-hydrate")
		}
	}
	directorySync := !*noSync && effectiveSyncSource(cfg) == "directory"
	if directorySync {
		if err := validateDirectorySyncConfig(cfg); err != nil {
			return err
		}
		if strings.TrimSpace(*freshPRValue) != "" || *applyLocalPatch || strings.TrimSpace(*readyPool) != "" {
			return Exit(2, "sync.source=directory cannot use --fresh-pr, --apply-local-patch or Git-backed ready pools")
		}
		cfg.Sync.GitSeed, cfg.Sync.Fingerprint = false, false
	}
	trustedPoolRemoteURL := ""
	if strings.TrimSpace(*readyPool) != "" && readyPoolRunNeedsTrustedRemote(*readyPoolReturn) {
		poolBranch, branchErr := readyPoolScrubBranch(firstNonBlank(cfg.Actions.Ref, repo.BaseRef))
		if branchErr != nil {
			return Exit(2, "reusable ready-pool runs require a branch ref; use --pool-return drain or release for exact SHA and tag refs")
		}
		trustedPoolRemoteURL, err = trustedReadyPoolRemoteURL(repo.RemoteURL)
		if err != nil {
			return err
		}
		if err := preflightReadyPoolRemote(ctx, trustedPoolRemoteURL, poolBranch); err != nil {
			return err
		}
	}
	timingRecordRepo = identityRepo
	freshPR, err := parseFreshPRSpec(*freshPRValue, repo)
	if err != nil {
		return err
	}
	if !freshPR.Empty() {
		if strings.TrimSpace(*readyPool) != "" && readyPoolRunNeedsTrustedRemote(*readyPoolReturn) {
			return Exit(2, "reusable ready-pool runs cannot use --fresh-pr; use --pool-return drain or release")
		}
		if *noSync {
			return Exit(2, "--fresh-pr cannot be combined with --no-sync")
		}
		if *syncOnly {
			return Exit(2, "--fresh-pr cannot be combined with --sync-only")
		}
		if fullResyncRequested {
			return Exit(2, "--full-resync is redundant with --fresh-pr")
		}
	} else if *applyLocalPatch {
		return Exit(2, "--apply-local-patch requires --fresh-pr")
	}
	if fullResyncRequested && *noSync {
		return Exit(2, "--full-resync cannot be combined with --no-sync")
	}
	if (*scriptPath != "" || *scriptStdin) && *syncOnly {
		return Exit(2, "--script cannot be combined with --sync-only")
	}
	explicitAllow := len(allowEnvFlags) > 0 || (cfg.envAllowOverriddenByEnv && len(cfg.EnvAllow) > 0)
	envSelection, err := selectRunEnv(cfg.EnvAllow, envProfileFlags, explicitAllow)
	if err != nil {
		return err
	}
	envSelection.Inline = mergeEnv(envSelection.Inline, expansion.Env)
	envSelection.Effective = mergeEnv(envSelection.Effective, expansion.Env)
	envSelection.remove(cfg.targetChildEnvDenylist()...)
	executionRunID, err := newRunID()
	if err != nil {
		return Exit(7, "create run identity: %v", err)
	}
	applyRunExecutionMetadata(&envSelection, strings.TrimSpace(*leaseIDFlag), executionRunID, requestedSlug)
	if a.plainRun {
		for _, name := range sortedEnvNames(envSelection.Effective) {
			if credentialPlaceholder.MatchString(envSelection.Effective[name]) {
				return Exit(2, "%s is a protected credential placeholder; use crabbox egress run with the credential owner's proxy", name)
			}
		}
	}
	envHelperName := strings.TrimSpace(*envHelper)
	if envHelperName != "" && len(envSelection.Profile) == 0 {
		return Exit(2, "--env-helper requires --env-from-profile values selected by --allow-env")
	}
	if envHelperName != "" {
		if *syncOnly {
			return Exit(2, "--env-helper cannot be combined with --sync-only")
		}
		if _, err := safeEnvHelperName(envHelperName); err != nil {
			return err
		}
	}
	if *leaseIDFlag == "" {
		if err := validateArtifactChangeTarget(SSHTarget{TargetOS: cfg.TargetOS}, requiredArtifactChanges); err != nil {
			return err
		}
		if err := validateFailureDownloadTarget(SSHTarget{TargetOS: cfg.TargetOS}, failureDownloads); err != nil {
			return err
		}
		if err := validateRunArtifactGlobTarget(SSHTarget{TargetOS: cfg.TargetOS, WindowsMode: cfg.WindowsMode}, expansion.ArtifactGlobs); err != nil {
			return err
		}
		if err := validateRequiredRunArtifactGlobTarget(SSHTarget{TargetOS: cfg.TargetOS, WindowsMode: cfg.WindowsMode}, requiredArtifactGlobs); err != nil {
			return err
		}
		if envHelperName != "" {
			if err := validateRunEnvHelperTarget(SSHTarget{TargetOS: cfg.TargetOS, WindowsMode: cfg.WindowsMode}, runEnvHelperPath(envHelperName)); err != nil {
				return err
			}
		}
		if expansion.Profile.Doctor.Enabled && cfg.TargetOS == targetWindows && cfg.WindowsMode == windowsModeNormal {
			return Exit(2, "profile doctor is not supported for native Windows targets")
		}
	}
	options := leaseOptionsFromConfig(cfg)
	scriptRequested := *scriptPath != "" || *scriptStdin
	var script *RunScriptSpec
	runReq := runRequestFromFlags(cfg, runFlags, command)
	runReq.CommandLiteralArgs = maps.Clone(expansion.LiteralArgs)
	runReq.Repo = repo
	runReq.RunID = executionRunID
	runReq.Env = envSelection.Effective
	runReq.EnvSummary = envSelection.SummaryRequested
	runReq.FreshPR = freshPR
	runReq.RequestedSlug = requestedSlug
	runReq.TimingJSON = *timingJSON || timingRecordEnabled
	runReq.ArtifactGlobs = expansion.ArtifactGlobs
	runReq.RequiredArtifactGlobs = requiredArtifactGlobs
	runReq.ProfileVariables = expansion.Variables
	delegatedRoutePreflighted := false
	if providerSelectionIsActionable(cfg) {
		provider, err := ProviderFor(cfg.Provider)
		if err != nil {
			return err
		}
		providerSpec := provider.Spec()
		if jjSource.Commit != "" && providerSpec.Kind != ProviderKindSSHLease {
			return Exit(2, "native jj sync requires an SSH lease provider")
		}
		if localGitSeed && providerSpec.Kind != ProviderKindSSHLease {
			return Exit(2, "local Git seeding requires an SSH-backed provider that supports ordinary workspace sync")
		}
		if directorySync {
			if err := validateDirectorySyncProvider(providerSpec); err != nil {
				return err
			}
		}
		if len(requiredArtifactChanges) > 0 && providerSpec.Kind != ProviderKindSSHLease {
			return Exit(2, "--require-artifact-change requires an ordinary SSH-backed Linux provider")
		}
		if len(failureDownloads) > 0 && providerSpec.Kind != ProviderKindSSHLease {
			return Exit(2, "--download-on-failure requires an ordinary SSH-backed Linux provider")
		}
		if err := validateProviderRun(provider, runReq, *readyPool, len(requiredArtifactSchemas) > 0, expansion.Profile.Doctor.Enabled); err != nil {
			return err
		}
		if providerSpec.Kind == ProviderKindDelegatedRun {
			if delegatedRunNeedsLocalWorkspaceSync(providerSpec, runReq) {
				if err := validateLocalWorkspaceSyncSource(repo); err != nil {
					return err
				}
			}
			delegatedRoutePreflighted = true
		}
	}
	if strings.TrimSpace(*readyPool) != "" {
		// The borrowed pool owns its proven endpoint, including before Resolve.
		cfg.explicitSSHPort = ""
	}
	observationCommand := command
	if runReq.ScriptRequested {
		source := *scriptPath
		if *scriptStdin {
			source = "stdin"
		}
		observationCommand = runScriptRecordCommand(&RunScriptSpec{Source: source}, command)
	}
	observation, err = beginRunObservation(cfg, executionRunID, observationCommand, a.Stderr, runEnvironmentSecrets(envSelection.Effective)...)
	if err != nil {
		return err
	}
	runReq.Observation = observation
	backendRuntime := runtimeForApp(a)
	if timingRecordEnabled || *timingJSON {
		delegatedTimingCapture = &capturedTimingReportWriter{writer: a.Stderr}
		backendRuntime.Stderr = delegatedTimingCapture
	}
	if strings.TrimSpace(*leaseIDFlag) == "" {
		if err := validateDirectLeaseCreation(cfg); err != nil {
			return err
		}
	}
	backend, err := loadBackend(cfg, backendRuntime)
	if err != nil {
		return err
	}
	if rangeRequested && backend.Spec().Kind != ProviderKindSSHLease {
		return Exit(2, "--git-seed-range requires an SSH-backed provider")
	}
	if localGitSeed && backend.Spec().Kind != ProviderKindSSHLease {
		return Exit(2, "local Git seeding requires an SSH-backed provider that supports ordinary workspace sync")
	}
	if directorySync {
		if err := validateDirectorySyncProvider(backend.Spec()); err != nil {
			return err
		}
	}
	sshScriptRun, err := selectSSHScriptRun(backend.Spec(), runReq)
	if err != nil {
		return err
	}
	if sshScriptRun {
		if _, ok := backend.(SSHLeaseBackend); !ok {
			return Exit(2, "provider=%s declares SSH script execution without an SSH lease backend", backend.Spec().Name)
		}
	}
	if len(requiredArtifactChanges) > 0 && backend.Spec().Kind != ProviderKindSSHLease {
		return Exit(2, "--require-artifact-change requires an ordinary SSH-backed Linux provider")
	}
	if len(failureDownloads) > 0 && backend.Spec().Kind != ProviderKindSSHLease {
		return Exit(2, "--download-on-failure requires an ordinary SSH-backed Linux provider")
	}
	var server Server
	var target SSHTarget
	var leaseID string
	var coord *CoordinatorClient
	defer func() {
		a.recordRunLeaseTarget(LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: coord})
	}()
	var borrowedPool *CoordinatorReadyPoolResponse
	var returnedPool bool
	var stopReadyPoolHeartbeat func()
	var workdir string
	var hydratedByActions bool
	var lifecycleOwner *workspaceOwner
	var acquired, releaseResolvedLease, keepFailedLease bool
	var teardownAccepted bool
	ownerParentCtx := ctx
	// Hand the exact post-run claim snapshot back to shard. Must not reread disk
	// at release time — that rediscovers authority and breaks ABA fencing.
	defer func() {
		if a.runOutcome == nil {
			return
		}
		claim, exists, set := ServerLeaseClaimSnapshot(server)
		if !set || !exists {
			return
		}
		cloned := cloneLeaseClaim(claim)
		a.runOutcome.AuthorizedClaim = &cloned
	}()
	// Report recovery after every cleanup defer, including early setup and
	// fail-closed owner returns, but before the final timing record is written.
	defer func() {
		if leaseID == "" || cleanup.Stopped || returnedPool {
			return
		}
		label, reason := "lease recovery", "automatic cleanup did not complete"
		switch {
		case cleanup.Err != nil:
			reason += ": " + cleanup.Err.Error()
		case borrowedPool != nil:
			reason = "ready-pool return did not complete"
			if err != nil {
				reason += ": " + err.Error()
			}
		case !releaseResolvedLease:
			reason = "automatic cleanup was not admitted"
			if err != nil {
				reason += ": " + err.Error()
			}
		case teardownAccepted:
			label, reason = "lease release pending", asyncReleaseReason
		case cleanup.Attempted:
			reason = "provider did not confirm the lease stopped"
		case strings.TrimSpace(*stopAfter) != "":
			reason = "automatic cleanup skipped by --stop-after " + *stopAfter
		case *keep:
			if a.shardOwnsLeaseCleanup {
				reason = "shard owns lease cleanup"
			} else {
				reason = "automatic cleanup disabled by --keep"
			}
		case keepFailedLease:
			reason = "automatic cleanup skipped by --keep-on-failure"
		case !acquired:
			reason = "automatic cleanup disabled for an existing lease"
		}
		reason = RedactDiagnosticSecrets(strings.Join(strings.Fields(reason), " "))
		if finalTimingReport == nil {
			// Setup can fail before workload timing exists, but the resolved
			// lease still needs the same recovery metadata as a completed run.
			report := TimingReportWithRunResult(timingReport{
				Provider: cfg.Provider, LeaseID: leaseID, Slug: ServerSlug(server),
			}, RunResult{}, err)
			populateRunTimingMetadata(&report, cfg, identityRepo, server, leaseID, executionRunID, workdir, nil)
			report.Label = runLabelValue
			finalTimingReport = &report
		}
		finalTimingReport.LeaseRetainedReason = reason
		fmt.Fprintf(a.Stderr, "%s provider=%s lease=%s slug=%s reason=%q stop_command=%q\n", label, cfg.Provider, leaseID, blank(ServerSlug(server), "-"), reason, finalTimingReport.StopCommand)
	}()
	defer func() {
		if lifecycleOwner == nil && !runtimeScope.hasLease(leaseID) {
			return
		}
		defer timeline.section("cleanup.workspace")()
		cleanupStartedAt := time.Now()
		observation.Phase(RunPhaseCleanup)
		defer func() {
			cleanup.Duration += time.Since(cleanupStartedAt)
		}()
		var closeErr error
		defer func() {
			runtimeErr := runtimeScope.finalizeLease(context.WithoutCancel(ownerParentCtx), leaseID, false, closeErr)
			if runtimeErr != nil {
				recordCleanupFailure("runtime", runtimeErr)
				runFailure = recordRunFailure(&runFailure, runtimeErr)
				err = errors.Join(err, runtimeErr)
			}
		}()
		if lifecycleOwner == nil {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ownerParentCtx), lifecycleOwner.quiesceTimeout())
		closeErr = runtimeScope.closeWorkspaceOwner(releaseCtx, leaseID, lifecycleOwner)
		cancel()
		if closeErr != nil {
			recordCleanupFailure("workspace_close", closeErr)
			runFailure = recordRunFailure(&runFailure, closeErr)
			err = errors.Join(err, closeErr)
			fmt.Fprintf(a.Stderr, "warning: workspace owner release failed: %v\n", closeErr)
			return
		}
		fmt.Fprintln(a.Stderr, "workspace owner released")
	}()
	defer func() {
		if borrowedPool == nil {
			return
		}
		cleanupStartedAt := time.Now()
		defer func() {
			cleanup.Duration += time.Since(cleanupStartedAt)
		}()
		defer func() {
			if stopReadyPoolHeartbeat != nil {
				stopReadyPoolHeartbeat()
				stopReadyPoolHeartbeat = nil
			}
		}()
		failure := runFailure
		if failure == nil {
			failure = err
		}
		ownerQuiescent := true
		if lifecycleOwner != nil {
			inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ownerParentCtx), lifecycleOwner.callTimeout())
			ownerErr := lifecycleOwner.ConfirmNoChild(inspectCtx)
			cancel()
			if ownerErr != nil {
				recordCleanupFailure("workspace_busy", ownerErr)
				ownerQuiescent = false
				failure = ownerErr
				runFailure = recordRunFailure(&runFailure, ownerErr)
				if err == nil {
					err = ownerErr
				}
				fmt.Fprintf(a.Stderr, "warning: ready-pool workspace owner is not quiescent: %v\n", ownerErr)
			}
		}
		if !ownerQuiescent {
			fmt.Fprintf(a.Stderr, "warning: ready-pool return deferred while a witnessed workspace child may still be alive\n")
			return
		}
		var preparedCommit string
		var scrubErr error
		metadataCompatible := true
		if readyPoolRunShouldScrub(*readyPoolReturn, failure) {
			scrubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			var hydrationCompatible bool
			scrubStarted := time.Now()
			preparedCommit, hydrationCompatible, scrubErr = a.scrubReadyPoolLease(scrubCtx, target, borrowedPool.Entry, workdir, trustedPoolRemoteURL, readyPoolRunRequiresHydrationProof(borrowedPool.Entry, hydratedByActions))
			portableTimings.ScrubMs = time.Since(scrubStarted).Milliseconds()
			portableTimings.ScrubFailed = scrubErr != nil
			cancel()
			if scrubErr != nil {
				recordCleanupFailure("pool_scrub", scrubErr)
				fmt.Fprintf(a.Stderr, "warning: ready-pool scrub failed for %s: %v\n", borrowedPool.Entry.LeaseID, scrubErr)
				if failure == nil {
					err = readyPoolScrubLifecycleError(borrowedPool.Entry.LeaseID, scrubErr)
				}
			} else {
				metadataCompatible = hydrationCompatible && readyPoolPreparedCommitMatches(borrowedPool.Entry.Commit, preparedCommit)
				fmt.Fprintf(a.Stderr, "scrubbed pool=%s lease=%s ref=%s commit=%s\n", borrowedPool.Entry.Key, borrowedPool.Entry.LeaseID, borrowedPool.Entry.Ref, preparedCommit)
				if !metadataCompatible {
					fmt.Fprintf(a.Stderr, "pool=%s lease=%s recorded_commit=%s hydration or commit metadata stale; draining entry\n", borrowedPool.Entry.Key, borrowedPool.Entry.LeaseID, borrowedPool.Entry.Commit)
				}
			}
		}
		result := readyPoolRunReturnResult(*readyPoolReturn, failure, scrubErr, metadataCompatible)
		reason := readyPoolRunReturnReason(failure, result, preparedCommit, scrubErr, metadataCompatible)
		coord, coordErr := readyPoolCoordinatorFromConfig(cfg)
		if coordErr != nil {
			fmt.Fprintf(a.Stderr, "warning: ready-pool return skipped for %s: %v\n", borrowedPool.Entry.LeaseID, coordErr)
			if failure == nil && scrubErr == nil {
				err = coordErr
			}
			return
		}
		if ownerQuiescent && readyPoolReturnNeedsHydrationStop(result) {
			a.writeActionsHydrationStopBestEffort(context.WithoutCancel(ctx), target, borrowedPool.Entry.LeaseID)
		}
		returnErr := returnReadyPoolAfterWorkspaceOwner(ctx, leaseID, &lifecycleOwner, func(returnCtx context.Context) error {
			if runtimeErr := runtimeScope.finalizeLease(returnCtx, leaseID, false, nil); runtimeErr != nil {
				return runtimeErr
			}
			var err error
			if portableReceiptPath != "" {
				fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(returnCtx), 3*time.Minute)
				defer cancel()
				err = returnPortablePool(fenceCtx, coord, portableReceiptPath, result, portableTimings)
			} else if borrowedPool.Entry.Identity != nil {
				_, err = coord.ReturnTypedReadyPoolLease(returnCtx, borrowedPool.Entry.Key, map[string]any{
					"leaseID": borrowedPool.Entry.LeaseID, "result": result, "reason": reason,
					"borrowToken": borrowedPool.Entry.BorrowToken, "identity": *borrowedPool.Entry.Identity,
				})
			} else {
				_, err = coord.ReturnReadyPoolLease(returnCtx, borrowedPool.Entry.Key, borrowedPool.Entry.LeaseID, result, reason, borrowedPool.Entry.BorrowToken)
			}
			return err
		})
		if returnErr != nil {
			recordCleanupFailure("pool_return", returnErr)
			fmt.Fprintf(a.Stderr, "warning: ready-pool owner release/return failed for %s: %v\n", borrowedPool.Entry.LeaseID, returnErr)
			if failure == nil && scrubErr == nil {
				err = returnErr
			}
			return
		}
		returnedPool = true
		fmt.Fprintf(a.Stderr, "returned pool=%s lease=%s result=%s\n", borrowedPool.Entry.Key, borrowedPool.Entry.LeaseID, result)
	}()
	leaseOutputPath := strings.TrimSpace(*leaseOutput)
	if leaseOutputPath != "" {
		if !backend.Spec().Features.Has(FeatureRunSession) {
			return Exit(2, "--lease-output is not supported for provider=%s yet", backend.Spec().Name)
		}
		if err := ValidateRunSessionFeatureSpec(backend.Spec()); err != nil {
			return err
		}
		if err := validateSSHRunLeaseOutputPolicy(backend.Spec(), strings.TrimSpace(*leaseIDFlag), *keep, *keepOnFailure, *stopAfter); err != nil {
			return err
		}
	}
	if jjSource.Commit != "" && backend.Spec().Kind != ProviderKindSSHLease {
		return Exit(2, "native jj sync requires an SSH lease provider")
	}
	if delegated, ok := backend.(DelegatedRunBackend); ok && !sshScriptRun {
		delegatedRoute = true
		if cfg.Results.Auto || len(cfg.Results.JUnit) > 0 {
			observation.Results(nil, "unsupported")
		}
		if err := validateDelegatedRunRouting(backend.Spec(), runReq, *readyPool, len(requiredArtifactSchemas) > 0, expansion.Profile.Doctor.Enabled); err != nil {
			return err
		}
		if len(requiredArtifactChanges) > 0 {
			return Exit(2, "--require-artifact-change requires an ordinary SSH-backed Linux provider")
		}
		if len(failureDownloads) > 0 {
			return Exit(2, "--download-on-failure requires an ordinary SSH-backed Linux provider")
		}
		if !delegatedRoutePreflighted && delegatedRunNeedsLocalWorkspaceSync(backend.Spec(), runReq) {
			if err := validateLocalWorkspaceSyncSource(repo); err != nil {
				return err
			}
		}
		if scriptRequested && (backend.Spec().Features.Has(FeatureModuleRun) || backend.Spec().Features.Has(FeatureShellScriptRun)) {
			script, err = loadRunScript(*scriptPath, *scriptStdin, a.Stdin)
			if err != nil {
				return err
			}
			runReq.Script = script
		}
		timingArgs := runScriptRecordCommand(script, command)
		timingRecordCommand = []string{workloadCategory(timingArgs), commandSHA256(timingArgs)}
		if runReq.Preflight {
			printDelegatedPreflightUnsupported(a.Stderr, backend.Spec().Name)
		}
		attestPath := strings.TrimSpace(*attestOut)
		var delegatedReceiptKey ed25519.PrivateKey
		if attestPath != "" {
			delegatedReceiptKey, err = resolveAttestKey(strings.TrimSpace(*attestKeyOverride))
			if err != nil {
				return Exit(2, "attest key: %v", err)
			}
		}
		runnerObservedStartedAt = time.Now()
		observation.Phase(RunPhaseOpaque)
		if runReq.ID == "" && !runReq.ReuseLease {
			a.reportDirectLeasePolicyNotice(cfg)
		}
		result, runErr := delegated.Run(ctx, runReq)
		observation.BindLease(result.LeaseID, result.Slug)
		delegatedProviderEndedAt = time.Now()
		if *timingJSON || timingRecordEnabled || observation != nil {
			report := timingReportFromDelegatedRunResult(runReq, result, backend.Spec().Name, runErr)
			if delegatedTimingCapture != nil && delegatedTimingCapture.report != nil {
				report = *delegatedTimingCapture.report
			}
			providerMs := durationMillisecondsCeil(delegatedProviderEndedAt.Sub(runnerObservedStartedAt))
			report.RunnerTotalMs = providerMs
			report.RunnerPhases = runnerPhasesFromLegacyReport(report, providerMs)
			finalTimingReport = &report
		}
		delegatedReceiptEligible := runErr == nil || FinalizeRunResult(result, runErr).ErrorKind == RunErrorCommandExit
		var preparedDelegatedReceipt *preparedRunReceipt
		preparedDelegatedExitCode := -1
		delegatedPreparationAttempted := false
		prepareTerminalRun = func() {
			if attestPath == "" || !delegatedReceiptEligible {
				return
			}
			finalResult := result
			finalFailure := runFailure
			if finalFailure == nil {
				finalFailure = err
			}
			if finalResult.ExitCode == 0 && finalFailure != nil {
				finalResult.ExitCode = ExitCodeForError(finalFailure, 7)
			}
			if delegatedPreparationAttempted && preparedDelegatedExitCode == finalResult.ExitCode {
				return
			}
			delegatedPreparationAttempted = true
			preparedDelegatedExitCode = finalResult.ExitCode
			preparedDelegatedReceipt = nil
			prepared, receiptErr := prepareDelegatedRunReceipt(attestPath, delegatedReceiptKey, cfg, finalResult, runReq)
			if receiptErr != nil {
				err = errors.Join(err, receiptErr)
				runFailure = errors.Join(runFailure, receiptErr)
				return
			}
			preparedDelegatedReceipt = &prepared
		}
		finalizeTerminalRun = func() {
			if preparedDelegatedReceipt == nil {
				return
			}
			receipt, receiptErr := persistPreparedRunReceipt(*preparedDelegatedReceipt)
			if receiptErr != nil {
				err = errors.Join(err, receiptErr)
				runFailure = errors.Join(runFailure, receiptErr)
				return
			}
			fmt.Fprintf(a.Stderr, "artifact kind=receipt path=%s bytes=%d\n", receipt.Path, receipt.Bytes)
		}
		if runErr == nil || result.Command > 0 || result.Total > 0 {
			a.syncExternalRunnersBestEffort(ctx, cfg, backend)
		}
		if sessionErr := ValidateRunSessionForSpec(backend.Spec(), result); sessionErr != nil {
			if runErr == nil {
				return sessionErr
			}
			fmt.Fprintf(a.Stderr, "warning: ignoring invalid delegated run session: %v\n", sessionErr)
			result.Session = nil
		}
		if err := writeRunLeaseOutput(leaseOutputPath, result.Session); err != nil {
			if runErr == nil {
				return err
			}
			fmt.Fprintf(a.Stderr, "warning: lease output failed: %v\n", err)
		}
		if runErr == nil && strings.TrimSpace(*emitProof) != "" {
			proof, err := writeDelegatedRunProof(strings.TrimSpace(*emitProof), strings.TrimSpace(*proofTemplate), cfg, result, runReq)
			if err != nil {
				return err
			}
			result.Artifacts = append(result.Artifacts, proof)
			fmt.Fprintf(a.Stderr, "artifact kind=proof path=%s bytes=%d template=%s\n", proof.Path, proof.Bytes, blank(proof.Template, "default"))
		}
		if result.Session != nil {
			coldRun := !result.Session.Reused
			timingRecordColdRun = &coldRun
		}
		if finalTimingReport != nil {
			finalTimingReport.Artifacts = result.Artifacts
		}
		return runErr
	}
	sshBackend, ok := backend.(SSHLeaseBackend)
	if !ok {
		return Exit(2, "provider=%s does not support run", backend.Spec().Name)
	}
	timelineEnabled = *noSync && !*syncOnly && *leaseIDFlag != "" && *readyPool == ""
	coord = backendCoordinator(backend)
	var terminalReceiptKey ed25519.PrivateKey
	if strings.TrimSpace(*attestOut) != "" || (coord != nil && !*syncOnly) {
		terminalReceiptKey, err = resolveAttestKey(strings.TrimSpace(*attestKeyOverride))
		if err != nil {
			return Exit(2, "attest key: %v", err)
		}
	}
	var selectedRange gitSeedRangePlan
	if rangeRequested {
		selectedRange, err = prepareGitSeedRange(ctx, repo, cfg, *gitSeedRange, *forceSyncLarge, a.Stderr)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, selectedRange.pack.cleanup()) }()
	}
	var localSeed preparedLocalGitSeed
	if localGitSeed {
		localSeed, err = prepareLocalGitSeed(ctx, repo, cfg, *forceSyncLarge, a.Stderr)
		if err != nil {
			return err
		}
		defer func() {
			cleanupErr := localSeed.cleanup()
			err = errors.Join(err, cleanupErr)
			runFailure = errors.Join(runFailure, cleanupErr)
		}()
	}
	if !*noSync && freshPR.Empty() && !localGitSeed {
		if directorySync {
			excludes, err := syncExcludes(repo.Root, cfg)
			if err != nil {
				return err
			}
			manifest, err := syncManifestForSource(ctx, repo, cfg, excludes)
			if err != nil {
				return Exit(6, "build sync file list: %v", err)
			}
			if err := checkSyncPreflight(manifest, cfg, *forceSyncLarge, io.Discard); err != nil {
				return err
			}
		} else if err := validateLocalWorkspaceSyncScope(repo, cfg); err != nil {
			return err
		}
	}
	var registrationCoord *CoordinatorClient
	if shouldRegisterCoordinatorLease(cfg) {
		if client, configured, coordErr := newCoordinatorClient(cfg); coordErr != nil {
			fmt.Fprintf(a.Stderr, "warning: registered coordinator heartbeat unavailable: %v\n", coordErr)
		} else if configured {
			registrationCoord = client
		}
	}
	if scriptRequested {
		script, err = loadRunScript(*scriptPath, *scriptStdin, a.Stdin)
		if err != nil {
			return err
		}
		runReq.Script = script
	}
	runnerObservedStartedAt = time.Now()
	var runnerBorrowDuration time.Duration
	if strings.TrimSpace(*readyPool) != "" {
		if coord == nil {
			return Exit(2, "--pool requires a coordinator-backed SSH lease provider")
		}
		repoSlug := cfg.Actions.Repo
		if repoSlug == "" {
			repoSlug = bestEffortGitHubRepoSlug(repo, cfg)
		}
		borrowInput, err := readyPoolRunBorrowInputForRun(cfg, repo, repoSlug, *noSync)
		if err != nil {
			return err
		}
		addStringInput(borrowInput, "compatibilityKey", *readyPoolCompatibilityKey)
		if flagWasSet(fs, "class") {
			addStringInput(borrowInput, "class", cfg.Class)
		}
		if flagWasSet(fs, "type") {
			addStringInput(borrowInput, "serverType", cfg.ServerType)
		}
		if readyPoolIdentity != nil {
			if providerErr := bindReadyPoolIdentityProvider(borrowInput, *readyPoolIdentity); providerErr != nil {
				return providerErr
			}
		}
		var res CoordinatorReadyPoolResponse
		borrowStartedAt := time.Now()
		if readyPoolIdentity != nil {
			delete(borrowInput, "allowMissingCommit")
			borrowInput["identity"] = *readyPoolIdentity
			if *runFlags.ReadyPoolAccess {
				portableBorrowStarted = time.Now()
				res, portableReceiptPath, err = borrowPortablePool(ctx, coord, strings.TrimSpace(*readyPool), borrowInput, *readyPoolIdentity, "", *runFlags.ReadyPoolDuration, a.Stderr)
				if err != nil && portableReceiptPath != "" {
					fmt.Fprintf(a.Stderr, "access cleanup receipt retained: %s\n", portableReceiptPath)
				}
			} else {
				res, err = borrowValidatedTypedReadyPoolLease(ctx, coord, strings.TrimSpace(*readyPool), borrowInput, *readyPoolIdentity)
			}
		} else {
			res, err = coord.BorrowReadyPoolLease(ctx, strings.TrimSpace(*readyPool), borrowInput)
		}
		runnerBorrowDuration = time.Since(borrowStartedAt)
		if err != nil {
			return err
		}
		borrowedPool = &res
		if portableReceiptPath != "" {
			deadline, parseErr := time.Parse(time.RFC3339Nano, res.Grant.ExpiresAt)
			if parseErr != nil {
				return parseErr
			}
			var cancelDeadline context.CancelFunc
			ctx, cancelDeadline = context.WithDeadline(ctx, deadline)
			defer cancelDeadline()
			defer func() {
				if time.Now().After(deadline) {
					err = errors.Join(err, Exit(7, "portable pool borrow hard deadline reached: %s", res.Grant.ExpiresAt))
				}
			}()
			stopReadyPoolHeartbeat = startPortablePoolHeartbeat(ctx, coord, portableReceiptPath, a.Stderr)
		} else {
			stopReadyPoolHeartbeat = startReadyPoolBorrowHeartbeat(context.WithoutCancel(ctx), coord, res.Entry, a.Stderr)
		}
		*leaseIDFlag = res.Entry.LeaseID
		fmt.Fprintf(a.Stderr, "borrowed pool=%s lease=%s\n", res.Entry.Key, res.Entry.LeaseID)
	}

	useCoordinator := coord != nil
	failureClassificationPrinted := false
	var failedOperation string
	recordFailure := func(failure error) error {
		if failure != nil {
			failedOperation = timeline.name
		}
		if failure != nil && !failureClassificationPrinted {
			classification := ClassifyRunFailure(1, failure.Error(), nil)
			if classification.BlockedStage != "" && classification.BlockedStage != "unknown" {
				fmt.Fprintf(a.Stderr, "failure classification%s\n", FormatFailureClassificationFields(classification))
				failureClassificationPrinted = true
			}
		}
		return recordRunFailure(&runFailure, failure)
	}
	recordCommand := runScriptRecordCommand(script, command)
	timingRecordCommand = []string{workloadCategory(recordCommand), commandSHA256(recordCommand)}
	timeline.advance("history.admit")
	sourceSecrets := append(configuredDiagnosticSecrets(cfg), runEnvironmentSecrets(envSelection.Effective)...)
	runSource := coordinatorRunSource(repo, freshPR, *noSync, sourceSecrets)
	recorder = newRunRecorder(ctx, coord, cfg, recordCommand, runLabelValue, a.Stderr, strings.TrimSpace(*leaseIDFlag) != "", executionRunID, runSource)
	if recorder.createErr != nil && !recorder.createPending && !*syncOnly {
		return recordFailure(recorder.requireHandle())
	}
	if useCoordinator {
		recorder.Event("leasing.started", "leasing", "")
	}
	endToEndStartedAt := time.Now()
	leaseStartedAt := endToEndStartedAt
	var runnerProviderTiming *runnerProviderTiming
	leasePhase := "provider.acquire"
	timeline.advance(leasePhase)
	claimAdmitted := false
	// A newly acquired retained lease is not safe to keep until its requested
	// cleanup handle has been written successfully.
	releaseUnreportedLease := false
	defer func() {
		if !releaseResolvedLease || (!releaseUnreportedLease && !shouldReleaseRunLease(acquired, *keep, keepFailedLease, *stopAfter, runFailure)) {
			return
		}
		defer timeline.section("cleanup.lease")()
		observation.Phase(RunPhaseCleanup)
		cleanupStartedAt := time.Now()
		defer func() {
			cleanup.Duration += time.Since(cleanupStartedAt)
		}()
		if lifecycleOwner != nil {
			inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ownerParentCtx), lifecycleOwner.quiesceTimeout())
			ownerErr := lifecycleOwner.QuiesceForLeaseRelease(inspectCtx)
			cancel()
			if ownerErr != nil {
				recordCleanupFailure("workspace_busy", ownerErr)
				cleanup.Err = ownerErr
				runFailure = recordRunFailure(&runFailure, ownerErr)
				err = errors.Join(err, ownerErr)
				fmt.Fprintf(a.Stderr, "lease cleanup skipped while workspace owner remains ambiguous: %v\n", ownerErr)
				return
			}
		}
		if closer, ok := sshBackend.(ReleaseLeaseWorkspaceCloser); ok && closer.RequiresSSHWorkspaceCloseBeforeRelease() {
			closeCtx := context.WithoutCancel(ownerParentCtx)
			var closeErr error
			if lifecycleOwner != nil {
				boundedCtx, cancel := context.WithTimeout(closeCtx, lifecycleOwner.quiesceTimeout())
				closeErr = lifecycleOwner.Close(boundedCtx)
				cancel()
				if closeErr == nil {
					lifecycleOwner = nil
				}
			}
			closeErr = errors.Join(closeErr, runtimeScope.finalizeLease(closeCtx, leaseID, false, closeErr))
			if closeErr != nil {
				recordCleanupFailure("workspace_close", closeErr)
				cleanup.Err = closeErr
				runFailure = recordRunFailure(&runFailure, closeErr)
				err = errors.Join(err, closeErr)
				return
			}
		}
		releaseApp := a
		if *timingJSON {
			releaseApp.Stderr = io.Discard
		}
		cleanup.Attempted = true
		releaseCtx := contextWithoutWorkspaceOwner(context.WithoutCancel(ctx))
		outcome, releaseErr := releaseApp.releaseBackendLeaseWithOutcomeBestEffort(releaseCtx, sshBackend, cfg, LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: coord})
		if releaseErr != nil {
			recordCleanupFailure(leaseReleaseFailureReason(releaseErr, outcome.Terminal), releaseErr)
		}
		runtimeErr := runtimeScope.afterRelease(releaseCtx, leaseID, sshBackend, outcome, releaseErr)
		recordCleanupFailure("runtime", runtimeErr)
		releaseErr = errors.Join(releaseErr, runtimeErr)
		cleanup.Err = releaseErr
		cleanup.Stopped = outcome.Terminal
		teardownAccepted = outcome.TeardownAccepted
		if cleanup.Err == nil || cleanup.Stopped {
			policy, ok := sshBackend.(ReleaseLeaseWorkspacePolicy)
			if !ok || !policy.PreservesSSHWorkspaceAfterRelease() {
				// Destructive cleanup owns the quiesced owner once the lease is gone.
				lifecycleOwner = nil
			}
		}
		if cleanup.Err == nil {
			// Accepted release may retain recovery or leave cleanup unconfirmed.
			// Only the release owner's terminal outcome supports the released phase.
			phase, message := string(RunPhaseCleanup), "leaseStopped=false; lease retained or cleanup unconfirmed"
			if cleanup.Stopped {
				phase, message = "released", "leaseStopped=true; lease recovery ended"
			} else if teardownAccepted {
				message = "leaseStopped=false; " + asyncReleaseReason
			}
			recorder.Event("lease.released", phase, message)
		}
		if !*timingJSON {
			if cleanup.Err != nil {
				fmt.Fprintf(a.Stderr, "lease cleanup stopped=%t policy=%s lease=%s slug=%s error=%q\n", cleanup.Stopped, blank(*stopAfter, "auto"), leaseID, blank(ServerSlug(server), "-"), cleanup.Err.Error())
				if err == nil {
					err = Exit(7, "lease cleanup failed for %s: %v", leaseID, cleanup.Err)
				}
				return
			}
			fmt.Fprintf(a.Stderr, "lease cleanup stopped=%t policy=%s lease=%s slug=%s\n", cleanup.Stopped, blank(*stopAfter, "auto"), leaseID, blank(ServerSlug(server), "-"))
		}
	}()
	defer func() {
		if recorder != nil && recorder.telemetryRequested {
			defer timeline.section("telemetry.finish")()
			recorder.CaptureTelemetryEnd(context.WithoutCancel(ctx), target)
		}
	}()
	managedLease := useCoordinator && portableReceiptPath == ""
	attachLease := func() error {
		var grant runLeaseGrant
		if *syncOnly {
			// Optional history must not hold up sync for the lifetime of a lease.
			grant.expires = time.Now().Add(runAdmissionBudget)
		} else {
			if !managedLease || server.Labels["lease"] == leaseID && server.Status == "active" && canonicalProvidersMatch(cfg.Provider, server.Provider) {
				grant.expires, _ = parseLeaseLabelTime(server.Labels["expires_at"])
			}
			if managedLease {
				grant.read = func(ctx context.Context) (time.Time, error) {
					return currentRunLeaseExpiry(ctx, coord, leaseID, cfg.Provider, server)
				}
			}
		}
		err := recorder.AttachLease(ctx, leaseID, ServerSlug(server), cfg, grant)
		if err != nil && *syncOnly {
			recorder.warnRunHistory("sync-only run history binding unavailable: %v", err)
			return nil
		}
		return err
	}
	admitLease := func(lease *LeaseTarget) error {
		defer timeline.section("history.admit")()
		server, target, leaseID = lease.Server, lease.SSH, lease.LeaseID
		ctx = context.WithValue(ctx, nativeRuntimeLeaseKey{}, leaseID)
		observation.BindLease(leaseID, ServerSlug(server))
		applyResolvedServerConfig(&cfg, server)
		applyResolvedLeaseConfig(&cfg, server, &target)
		envSelection.remove(target.ChildEnvDenylist...)
		if borrowedPool != nil && strings.TrimSpace(borrowedPool.Entry.WorkRoot) != "" {
			cfg.WorkRoot = strings.TrimSpace(borrowedPool.Entry.WorkRoot)
		}
		if err := enforceManagedLeaseCapabilities(cfg, server, leaseID); err != nil {
			return err
		}
		if err := validateRunArtifactGlobTarget(target, expansion.ArtifactGlobs); err != nil {
			return err
		}
		if err := validateRequiredRunArtifactGlobTarget(target, requiredArtifactGlobs); err != nil {
			return err
		}
		if err := validateArtifactChangeTarget(target, requiredArtifactChanges); err != nil {
			return err
		}
		if err := validateFailureDownloadTarget(target, failureDownloads); err != nil {
			return err
		}
		if expansion.Profile.Doctor.Enabled && isWindowsNativeTarget(target) {
			return Exit(2, "profile doctor is not supported for native Windows targets")
		}
		if useCoordinator {
			if err := attachLease(); err != nil {
				return err
			}
		}
		if recorder.runID != "" {
			executionRunID = recorder.runID
		}
		if !*syncOnly {
			if err := recorder.requireHandle(); err != nil {
				return err
			}
		}
		applyRunExecutionMetadata(&envSelection, leaseID, executionRunID, ServerSlug(server))
		runReq.RunID = executionRunID
		runReq.Env = envSelection.Effective
		lease.Server, lease.SSH = server, target
		return nil
	}
	var runIdleTimeoutOverride *time.Duration
	if *leaseIDFlag != "" && flagWasSet(fs, "idle-timeout") {
		requested := cfg.IdleTimeout
		runIdleTimeoutOverride = &requested
	}
	prepareResolvedLease := func(lease *LeaseTarget) error {
		if err := validateResolvedLeasePlatform(cfg, lease.Server); err != nil {
			return err
		}
		server, target, leaseID = lease.Server, lease.SSH, lease.LeaseID
		ctx = context.WithValue(ctx, nativeRuntimeLeaseKey{}, leaseID)
		if lease.Coordinator != nil {
			coord = lease.Coordinator
			useCoordinator = true
			if err := recorder.UseCoordinator(coord); err != nil {
				return err
			}
		}
		applyResolvedLeaseConfig(&cfg, server, &target)
		if borrowedPool != nil {
			target = applyReadyPoolEndpoint(target, borrowedPool.Entry)
			if portableReceiptPath != "" {
				target.Key = portableReceiptPath + ".key"
				target.NoControlMaster = true
			}
		}
		if resolved, resolveErr := resolveNetworkTarget(ctx, cfg, server, target); resolveErr != nil {
			return resolveErr
		} else {
			target = resolved.Target
			if resolved.FallbackReason != "" {
				fmt.Fprintf(a.Stderr, "network fallback %s\n", resolved.FallbackReason)
			}
		}
		if !flagWasSet(fs, "idle-timeout") {
			if useCoordinator {
				if duration, ok := parseDurationSecondsLabel(server.Labels["idle_timeout_secs"]); ok {
					cfg.IdleTimeout = duration
				}
			} else if duration, ok := parseDurationSecondsLabel(server.Labels["idle_timeout_secs"]); ok {
				cfg.IdleTimeout = duration
			} else if duration, ok := parseDurationSecondsLabel(server.Labels["idle_timeout"]); ok {
				cfg.IdleTimeout = duration
			}
		}
		lease.Server, lease.SSH = server, target
		return nil
	}
	if *leaseIDFlag != "" {
		leasePhase = "provider.resolve"
		timeline.advance(leasePhase)
		observation.Phase(RunPhaseResolve)
		var lease LeaseTarget
		req := ResolveRequest{Repo: identityRepo, Options: options, ID: *leaseIDFlag, Reclaim: *reclaim, Prepare: true}
		if borrowedPool == nil {
			lease, claimAdmitted, err = admitRunLeaseUnderClaim(ctx, sshBackend, req, &cfg, runIdleTimeoutOverride, func(lease *LeaseTarget) error {
				if err := prepareResolvedLease(lease); err != nil {
					return err
				}
				releaseResolvedLease = true
				return admitLease(lease)
			})
		}
		if err == nil && !claimAdmitted {
			lease, err = resolveSSHLeaseTarget(ctx, sshBackend, req)
		}
		if err == nil && !claimAdmitted {
			err = prepareResolvedLease(&lease)
		}
		if err == nil && claimAdmitted {
			// This result carries the claim committed by the admission transaction.
			a.recordRunLeasePublication(lease)
		}
		if err == nil {
			server, target, leaseID = lease.Server, lease.SSH, lease.LeaseID
			runnerProviderTiming = lease.runnerTiming
		}

	} else {
		var lease LeaseTarget
		observation.Phase(RunPhaseAcquire)
		a.reportDirectLeasePolicyNotice(cfg)
		lease, err = sshBackend.Acquire(ctx, AcquireRequest{Repo: identityRepo, Options: options, Keep: *keep, Reclaim: *reclaim, RequestedSlug: requestedSlug})
		if err == nil {
			server, target, leaseID = lease.Server, lease.SSH, lease.LeaseID
			runnerProviderTiming = lease.runnerTiming
		}
		acquired = true
	}
	if err != nil {
		return recordFailure(err)
	}
	releaseResolvedLease = true
	releaseUnreportedLease = acquired && leaseOutputPath != ""
	observation.BindLease(leaseID, ServerSlug(server))
	observation.Phase(RunPhaseSetup)

	leaseDuration := time.Since(leaseStartedAt)
	if timingRecordEnabled {
		coldRun := acquired && strings.TrimSpace(*leaseIDFlag) == "" && borrowedPool == nil
		timingRecordColdRun = &coldRun
	}
	if !claimAdmitted {
		lease := LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}
		if err := admitLease(&lease); err != nil {
			return recordFailure(err)
		}
	}

	if claimAdmitted {
		// Registration publishes its own adapter/portal stages; it runs after the
		// admission lock is released and retains the committed claim snapshot.
		timeline.advance("lease.claim")
		lease := LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}
		err = a.registerCoordinatorLeaseBestEffort(ctx, cfg, &lease)
		server = lease.Server
	} else {
		timeline.advance("lease.claim")
		err = a.claimRunLeaseTargetForRepoAndRegister(ctx, leaseID, ServerSlug(server), &cfg, &server, target, identityRepo.Root, *reclaim || borrowedPool != nil, *leaseIDFlag != "", runIdleTimeoutOverride)
	}
	if err != nil {
		return recordFailure(err)
	}
	if activity, ok := sshBackend.(SSHRunActivityBackend); ok {
		stopActivity, activityErr := activity.BeginSSHRunActivity(ctx, LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: coord})
		if activityErr != nil {
			return recordFailure(activityErr)
		}
		defer stopActivity()
	}
	if leaseOutputPath != "" {
		session := &RunSessionHandle{
			Provider:       backend.Spec().Name,
			LeaseID:        leaseID,
			Slug:           ServerSlug(server),
			Reused:         !acquired,
			Kept:           true,
			RunID:          executionRunID,
			CleanupCommand: runStopCommand(cfg, leaseID),
		}
		handleErr := ValidateRunSessionForSpec(backend.Spec(), RunResult{Session: session})
		if handleErr == nil {
			handleErr = writeRunLeaseOutput(leaseOutputPath, session)
		}
		if handleErr != nil {
			return recordFailure(handleErr)
		}
		releaseUnreportedLease = false
	}
	a.startRegisteredWebVNCDaemonBestEffort(ctx, cfg, target, leaseID, acquired && *keep)
	if !useCoordinator && leaseID != "" {
		if touched, touchErr := touchLeaseWithGuestExpiry(ctx, sshBackend, cfg, TouchRequest{Lease: LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}, State: blank(server.Labels["state"], "ready"), IdleTimeout: cfg.IdleTimeout}); touchErr == nil {
			server = touched
			a.reportIdleTimeoutPolicyNotice(runIdleTimeoutOverride, server)
		} else {
			fmt.Fprintf(a.Stderr, "warning: direct touch failed for %s: %v\n", leaseID, touchErr)
		}
	}
	if envHelperName != "" {
		// Reject target-specific helper gaps before SSH wait or sync mutates the remote.
		if err := validateRunEnvHelperTarget(target, runEnvHelperPath(envHelperName)); err != nil {
			return recordFailure(err)
		}
	}
	var commandExecuting atomic.Bool
	var stopHeartbeat func()
	stopRunHeartbeat := func() {
		if stopHeartbeat == nil {
			return
		}
		stopHeartbeat()
		stopHeartbeat = nil
	}
	defer stopRunHeartbeat()
	startRunHeartbeat := func(updateIdleTimeout *time.Duration) error {
		stopRunHeartbeat()
		heartbeatCoord := coord
		if heartbeatCoord == nil {
			heartbeatCoord = registrationCoord
		}
		if heartbeatCoord != nil {
			var err error
			stopHeartbeat, err = startCoordinatorHeartbeat(ctx, heartbeatCoord, leaseID, cfg.Provider, cfg.IdleTimeout, updateIdleTimeout, leaseTelemetryCollectorForTarget(target), a.Stderr, commandExecuting.Load)
			return err
		}
		return nil
	}
	if useCoordinator && leaseID != "" {
		var heartbeatIdleTimeout *time.Duration
		if *leaseIDFlag != "" && flagWasSet(fs, "idle-timeout") {
			heartbeatIdleTimeout = &cfg.IdleTimeout
			if lease, err := coord.UpdateLeaseIdleTimeoutForProvider(ctx, leaseID, cfg.Provider, *heartbeatIdleTimeout); err == nil {
				if identityErr := validateCoordinatorProviderIdentity(cfg.Provider, lease.ID, lease.Provider, true); identityErr != nil {
					return recordFailure(identityErr)
				}
				fmt.Fprintf(a.Stderr, "updated idle_timeout=%s expires=%s\n", cfg.IdleTimeout, blank(lease.ExpiresAt, "-"))
			} else {
				return recordFailure(err)
			}
		}
		if err := startRunHeartbeat(heartbeatIdleTimeout); err != nil {
			return recordFailure(err)
		}
	} else if registrationCoord != nil && leaseID != "" {
		if err := startRunHeartbeat(nil); err != nil {
			return recordFailure(err)
		}
	}
	timings := runTimings{
		started:           time.Now(),
		endToEndStartedAt: endToEndStartedAt,
		borrow:            runnerBorrowDuration,
		lease:             leaseDuration,
		leasePhase:        leasePhase,
		providerTiming:    runnerProviderTiming,
	}
	exitNodeEgressChecked := false
	workdir = remoteJoin(cfg, leaseID, repo.Name)
	actionsEnvFile := ""
	profileEnvFile := ""
	actionsURL := ""
	defer func() {
		if finalTimingReport != nil || (!*timingJSON && !timingRecordEnabled && observation == nil) {
			return
		}
		report := timingReportFromRunWithActionsURL(cfg.Provider, leaseID, ServerSlug(server), timings, time.Since(timings.started), ExitCodeForError(err, 7), actionsURL)
		// This fallback has no recorded workload outcome; its synthetic exit code
		// must not classify an operational failure as a workload command exit.
		if err != nil {
			report = TimingReportWithRunResult(report, RunResult{}, err)
		}
		populateRunTimingMetadata(&report, cfg, identityRepo, server, leaseID, executionRunID, workdir, nil)
		report.Label = runLabelValue
		finalTimingReport = &report
	}()
	var ownerReadyRoute [32]byte
	var telemetryReady chan struct{}
	startInitialTelemetry := func(sampleCtx context.Context, sampleTarget SSHTarget) {
		if telemetryReady != nil {
			return
		}
		telemetryReady = make(chan struct{})
		go func() {
			recorder.CaptureTelemetryStart(sampleCtx, sampleTarget)
			close(telemetryReady)
		}()
	}
	defer func() {
		if telemetryReady != nil {
			<-telemetryReady
		}
	}()
	prepareRunRuntime := func() error {
		preparedCtx, prepareErr := runtimeScope.prepareCommandRuntime(ctx, &target, a.Stderr)
		if prepareErr == nil {
			ctx = preparedCtx
		}
		return prepareErr
	}
	prepareTimedRunRuntime := func() error {
		finish := timeline.section("runtime.prepare")
		defer finish()
		startedAt := time.Now()
		defer func() { timings.preparation.runtimePrepare += time.Since(startedAt) }()
		return prepareRunRuntime()
	}
	// Keep size-bounded runtime setup outside short owner/readiness deadlines.
	parallelOwnerPreparation := runtimeScope.selected() && target.TargetOS == targetLinux &&
		shouldAcquireWorkspaceOwner(target, acquired, acquiredRunMayRetainLease(*keep, *keepOnFailure, *stopAfter), sshBackend)
	if runtimeScope.selected() && nativeSupervisorTarget(target) && !parallelOwnerPreparation {
		target = bootstrapNetworkTarget(cfg, server, target)
		if err := prepareTimedRunRuntime(); err != nil {
			return recordFailure(err)
		}
	}
	acquireLifecycleOwner := func() error {
		if !shouldAcquireWorkspaceOwner(target, acquired, acquiredRunMayRetainLease(*keep, *keepOnFailure, *stopAfter), sshBackend) {
			return nil
		}
		target = bootstrapNetworkTarget(cfg, server, target)
		if !parallelOwnerPreparation {
			if err := prepareTimedRunRuntime(); err != nil {
				return recordFailure(err)
			}
		}
		connectStartedAt := time.Now()
		timeline.advance("connect.ssh")
		waitErr := a.waitForSSHReady(ctx, &target, "workspace owner", 2*time.Minute)
		timings.connect += time.Since(connectStartedAt)
		if waitErr != nil {
			return recordFailure(waitErr)
		}
		a.refreshTailscaleMetadata(ctx, cfg, sshBackend, coord, useCoordinator, &server, target, leaseID)
		refreshRunLeaseClaimEndpoint(leaseID, &server, target)
		if resolved, resolveErr := resolveNetworkTarget(ctx, cfg, server, target); resolveErr != nil {
			return recordFailure(resolveErr)
		} else {
			target = resolved.Target
			refreshRunLeaseClaimEndpoint(leaseID, &server, target)
			if resolved.FallbackReason != "" {
				fmt.Fprintf(a.Stderr, "network fallback %s\n", resolved.FallbackReason)
			}
		}
		if !parallelOwnerPreparation {
			if err := prepareTimedRunRuntime(); err != nil {
				return recordFailure(err)
			}
		}
		ownerParentCtx = ctx
		if timelineEnabled {
			startInitialTelemetry(ctx, target)
		}
		timeline.advance("workspace.acquire")
		acquireOwner := func(ownerCtx context.Context, ownerTarget SSHTarget) (*workspaceOwner, error) {
			if a.workspaceOwnerAcquirer != nil {
				return a.workspaceOwnerAcquirer(ownerCtx, ownerTarget, leaseID, a.Stderr)
			}
			acquire := acquireWorkspaceOwner
			if freshPR.Empty() && runtimeScope.selected() {
				acquire = acquireWorkspaceOwnerWithActions
			}
			return acquire(ownerCtx, ownerTarget, leaseID, a.Stderr)
		}
		if parallelOwnerPreparation {
			// Keep the joined preparation wait visible on either failure path.
			timeline.advance("runtime.prepare")
			var prepared time.Duration
			ctx, target, lifecycleOwner, prepared, err = runtimeScope.prepareLifecycleOwner(ctx, target, a.Stderr, acquireOwner)
			timings.preparation.runtimePrepare += prepared
		} else {
			lifecycleOwner, err = acquireOwner(ctx, target)
		}
		if err != nil {
			return recordFailure(err)
		}
		if !parallelOwnerPreparation {
			ctx = contextWithWorkspaceOwner(lifecycleOwner.Context(), lifecycleOwner)
		}
		ownerReadyRoute = nativeRuntimeRouteKey(target)
		return nil
	}
	if err := acquireLifecycleOwner(); err != nil {
		return err
	}
	timeline.advance("workspace.prepare")

	if cfg.Sync.BaseRef == "" {
		cfg.Sync.BaseRef = repo.BaseRef
	}
	// Preserve the legacy command-path total; end-to-end timing includes setup.
	timings.started = time.Now()
	hydratedByActions = false
	autoHydrateActions := shouldAutoHydrateActions(cfg, *noHydrate, *noSync, freshPR, *syncOnly)
	var preparedActionsHydration *localActionsHydrationPlan
	if !freshPR.Empty() {
		workdir = remoteJoin(cfg, leaseID, freshPR.WorkdirName())
	} else {
		var state actionsHydrationState
		var stateErr error
		if lifecycleOwner != nil && lifecycleOwner.actionsWorkspace != nil && ownerReadyRoute == nativeRuntimeRouteKey(target) {
			state = *lifecycleOwner.actionsWorkspace
			stateErr = lifecycleOwner.actionsWorkspaceErr
		} else {
			state, stateErr = readActionsWorkspaceState(ctx, target, leaseID)
		}
		if stateErr != nil && (directorySync || localGitSeed) {
			source := "directory sync"
			if localGitSeed {
				source = "local Git seed"
			}
			return recordFailure(Exit(7, "verify %s workspace has no Actions hydration marker: %v", source, stateErr))
		}
		if stateErr != nil && borrowedPool != nil && readyPoolRunNeedsTrustedRemote(*readyPoolReturn) {
			return recordFailure(Exit(7, "verify ready-pool Actions hydration marker: %v", stateErr))
		}
		if stateErr != nil {
			return recordFailure(stateErr)
		}
		if state.Workspace != "" {
			if rangeRequested {
				return recordFailure(Exit(2, "--git-seed-range cannot adopt an Actions-owned checkout"))
			}
			if localGitSeed {
				return recordFailure(Exit(2, "local Git seeding cannot modify an Actions-owned workspace; use a fresh raw workspace"))
			}
			if directorySync {
				return recordFailure(Exit(2, "directory sync cannot modify an Actions-owned workspace; use a fresh raw workspace"))
			}
			if err := verifyRetainedActionsWorkspace(ctx, target, leaseID, cfg, repo, state); err != nil {
				return recordFailure(err)
			}
			workdir = state.Workspace
			actionsEnvFile = state.EnvFile
			if state.RunID != "" {
				if ghRepo, err := resolveGitHubRepo(repo, cfg.Actions.Repo); err == nil {
					actionsURL = actionsRunURL(ghRepo, state.RunID)
				}
			}
			hydratedByActions = true
			fmt.Fprintf(a.Stderr, "using Actions workspace %s\n", workdir)
		} else if commandNeedsHydrationHint(command, *shellMode) && cfg.Actions.Workflow != "" && !autoHydrateActions {
			fmt.Fprintf(a.Stderr, "warning: no Actions hydration marker found for %s; JS package commands may fail on a raw box. Run \"crabbox actions hydrate --id %s\" first, omit --no-hydrate, or include runtime setup in the command.\n", leaseID, leaseID)
		}
	}
	contextPrinted := false
	preflightPrinted := false
	rawJSRuntimePreflightDone := false
	printContext := func(currentTarget SSHTarget) {
		if contextPrinted {
			return
		}
		printRunContextSummary(a.Stderr, coord, cfg, server, currentTarget, leaseID, executionRunID, recorder.runID, workdir, hydratedByActions, actionsURL)
		contextPrinted = true
	}
	printPreflight := func(currentTarget SSHTarget) (err error) {
		if !*preflight || preflightPrinted {
			return nil
		}
		hydrateTarget := currentTarget
		if hydrateTarget.TargetOS == "" {
			hydrateTarget.TargetOS = cfg.TargetOS
		}
		if hydrateTarget.WindowsMode == "" {
			hydrateTarget.WindowsMode = cfg.WindowsMode
		}
		hydrateSupported := supportsLocalActionsHydrateTarget(hydrateTarget) || supportsGitHubActionsRunnerTarget(hydrateTarget)
		preflightEnv := mergeEnv(nil, envSelection.Inline)
		removeEnvironmentKeys(preflightEnv, reservedRunEnvNames...)
		commandEnv, err := stageSSHCommandEnv(ctx, currentTarget, workdir, preflightEnv, a.Stderr)
		if err != nil {
			return err
		}
		defer commandEnv.closeAfter(&err)
		preflightErr := printRemoteCapabilityPreflight(ctx, a.Stderr, cfg, server, currentTarget, leaseID, workdir, remoteRunEnvFiles(actionsEnvFile, profileEnvFile, commandEnv.File), hydratedByActions, actionsURL, hydrateSupported, runExecutionMetadata(leaseID, executionRunID, ServerSlug(server)))
		preflightPrinted = true
		if preflightErr != nil {
			return preflightErr
		}
		return context.Cause(ctx)
	}
	preflightRawJSRuntime := func(currentTarget SSHTarget) error {
		if rawJSRuntimePreflightDone {
			return nil
		}
		if hydratedByActions || script != nil || *syncOnly {
			rawJSRuntimePreflightDone = true
			return nil
		}
		if runEnvProvidesPath(envSelection.Effective, currentTarget) {
			rawJSRuntimePreflightDone = true
			return nil
		}
		tools := commandRuntimePreflightTools(command, *shellMode)
		if len(tools) == 0 {
			rawJSRuntimePreflightDone = true
			return nil
		}
		hydrateTarget := currentTarget
		if hydrateTarget.TargetOS == "" {
			hydrateTarget.TargetOS = cfg.TargetOS
		}
		if hydrateTarget.WindowsMode == "" {
			hydrateTarget.WindowsMode = cfg.WindowsMode
		}
		if autoHydrateActions && supportsLocalActionsHydrateTarget(hydrateTarget) {
			rawJSRuntimePreflightDone = true
			return nil
		}
		missing, err := probeMissingRemoteTools(ctx, currentTarget, tools)
		if err != nil {
			return Exit(5, "remote JS runtime preflight failed before sync: %v", err)
		}
		if len(missing) == 0 {
			rawJSRuntimePreflightDone = true
			return nil
		}
		if *keepOnFailure {
			if acquired && !*keep {
				keepFailedLease = true
			}
			printKeepOnFailureSSHHint(a.Stderr, cfg, leaseID, server, currentTarget)
		}
		suggestion := rawJSRuntimeHydrateSuggestion(cfg, hydrateTarget, leaseID, acquired, *keep, *keepOnFailure)
		return rawJSRuntimeMissingError(cfg, missing, command, *shellMode, suggestion)
	}
	handleActionsHydrationFailure := func(currentTarget SSHTarget, failure error) error {
		if *keepOnFailure {
			if acquired && !*keep {
				keepFailedLease = true
			}
			printKeepOnFailureSSHHint(a.Stderr, cfg, leaseID, server, currentTarget)
		}
		return failure
	}
	autoHydrateActionsIfNeeded := func(currentTarget SSHTarget, plainManifest bool) error {
		if !autoHydrateActions || hydratedByActions {
			return nil
		}
		hydrateTarget := currentTarget
		if hydrateTarget.TargetOS == "" {
			hydrateTarget.TargetOS = cfg.TargetOS
		}
		if hydrateTarget.WindowsMode == "" {
			hydrateTarget.WindowsMode = cfg.WindowsMode
		}
		if !supportsLocalActionsHydrateTarget(hydrateTarget) {
			return nil
		}
		startedAt := time.Now()
		defer func() { timings.preparation.actionsHydrate += time.Since(startedAt) }()
		fields := actionsHydrateFields(leaseID, githubActionsLeaseLabel(leaseID), cfg.Actions.Job, 0, cfg.Actions.Fields)
		recorder.Event("actions.hydrate.started", "hydrate", cfg.Actions.Workflow)
		plan := preparedActionsHydration
		preparedActionsHydration = nil
		var state actionsHydrationState
		var err error
		if plan == nil {
			var prepared localActionsHydrationPlan
			prepared, err = prepareLocalActionsHydration(ctx, cfg, repo, currentTarget, leaseID, cfg.Actions.Job, fields)
			if err == nil {
				plan = &prepared
			}
		} else if plan.leaseID != leaseID || plan.workdir != workdir {
			err = Exit(7, "prepared local Actions hydration no longer matches lease=%s workspace=%s", leaseID, workdir)
		}
		if err == nil {
			state, err = a.executeLocalActionsHydration(ctx, cfg, repo, currentTarget, *plan, 20*time.Minute, false, false, plainManifest, lifecycleOwner)
		}
		if err == nil {
			err = verifyActionsWorkspace(ctx, hydrateTarget, repo, state)
		}
		if err == nil {
			err = ensureLocalActionsRunEnv(ctx, hydrateTarget, leaseID, state)
		}
		if err != nil {
			recorder.Event("actions.hydrate.failed", "hydrate", err.Error())
			return handleActionsHydrationFailure(currentTarget, err)
		}
		workdir = state.Workspace
		actionsEnvFile = state.EnvFile
		actionsURL = ""
		hydratedByActions = true
		rawJSRuntimePreflightDone = true
		recorder.Event("actions.hydrate.finished", "hydrate", workdir)
		fmt.Fprintf(a.Stderr, "using local Actions workspace %s\n", workdir)
		return nil
	}
	beforeCommandLeaseReplacementAttempted := false
	replaceLeaseAfterBeforeCommandSSHFailure := func(waitErr error) (bool, error) {
		if beforeCommandLeaseReplacementAttempted ||
			!shouldReplaceLeaseAfterBeforeCommandSSHFailure(waitErr, acquired, useCoordinator, *leaseIDFlag != "", *keep, *keepOnFailure, *noSync, *syncOnly, *stopAfter, requestedSlug) {
			return false, nil
		}
		if err := validateDirectLeaseCreation(cfg); err != nil {
			return true, err
		}
		beforeCommandLeaseReplacementAttempted = true
		oldLease := LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: coord}
		oldLeaseID := leaseID
		oldSlug := ServerSlug(server)
		oldMachineType := server.ServerType.Name
		fmt.Fprintf(a.Stderr, "warning: SSH became unavailable after sync on lease=%s slug=%s; replacing lease once and retrying sync\n", oldLeaseID, blank(oldSlug, "-"))
		recorder.Event("lease.replace.started", "leasing", fmt.Sprintf("old_lease=%s old_slug=%s reason=ssh_before_command", oldLeaseID, blank(oldSlug, "-")))

		stopRunHeartbeat()
		recorder.resetTelemetryForLeaseReplacement()
		releaseApp := a
		if *timingJSON {
			releaseApp.Stderr = io.Discard
		}
		oldLeaseCleanupStartedAt := time.Now()
		oldReleaseCtx := contextWithoutWorkspaceOwner(ctx)
		oldLeaseCleanupErr := releaseReplacementLease(oldReleaseCtx, &lifecycleOwner, &releaseResolvedLease, sshBackend, func(releaseCtx context.Context) (ReleaseLeaseOutcome, error) {
			outcome, releaseErr := releaseApp.releaseBackendLeaseWithOutcomeBestEffort(releaseCtx, sshBackend, cfg, oldLease)
			// A failed replacement acquisition can leave this as the final lease.
			cleanup.Stopped = outcome.Terminal
			return outcome, errors.Join(releaseErr, runtimeScope.afterRelease(releaseCtx, oldLeaseID, sshBackend, outcome, releaseErr))
		})
		if oldLeaseCleanupErr == nil {
			oldLeaseCleanupErr = runtimeScope.finalizeLease(context.WithoutCancel(oldReleaseCtx), oldLeaseID, false, nil)
		}
		oldLeaseCleanupDuration := time.Since(oldLeaseCleanupStartedAt)
		if oldLeaseCleanupErr != nil {
			recorder.Event("lease.replace.failed", "leasing", oldLeaseCleanupErr.Error())
			return true, Exit(7, "replace stale lease %s: release failed: %v", oldLeaseID, oldLeaseCleanupErr)
		}
		acquired = false
		ctx = ownerParentCtx
		if cause := context.Cause(ctx); cause != nil {
			return true, cause
		}

		replacementLeaseStartedAt := time.Now()
		acquireCtx := contextWithoutNativeRuntimeAdmission(context.WithValue(ctx, nativeRuntimeLeaseKey{}, ""))
		newLease, err := sshBackend.Acquire(acquireCtx, AcquireRequest{Repo: identityRepo, Options: options, Keep: *keep, Reclaim: *reclaim})
		replacementLeaseDuration := time.Since(replacementLeaseStartedAt)
		if err != nil {
			recordFailedReplacementLeaseDuration(&timings, replacementLeaseDuration)
			recorder.Event("lease.replace.failed", "leasing", err.Error())
			return true, err
		}

		oldAttemptReport := TimingReport{
			Provider:    cfg.Provider,
			LeaseID:     oldLeaseID,
			Slug:        oldSlug,
			MachineType: oldMachineType,
		}
		server, target, leaseID = newLease.Server, newLease.SSH, newLease.LeaseID
		cleanup.Stopped = false
		ctx = contextWithoutNativeRuntimeAdmission(context.WithValue(ctx, nativeRuntimeLeaseKey{}, leaseID))
		resetRunnerTimingsForReplacement(&timings, oldAttemptReport, oldLeaseCleanupDuration, replacementLeaseDuration, newLease.runnerTiming)
		acquired = true
		releaseResolvedLease = true
		coord = newLease.Coordinator
		useCoordinator = coord != nil
		if err := recorder.UseCoordinator(coord); err != nil {
			return true, err
		}
		applyResolvedServerConfig(&cfg, server)
		applyResolvedLeaseConfig(&cfg, server, &target)
		envSelection.remove(target.ChildEnvDenylist...)
		if err := enforceManagedLeaseCapabilities(cfg, server, leaseID); err != nil {
			return true, err
		}
		if err := validateRunArtifactGlobTarget(target, expansion.ArtifactGlobs); err != nil {
			return true, err
		}
		if err := validateRequiredRunArtifactGlobTarget(target, requiredArtifactGlobs); err != nil {
			return true, err
		}
		if expansion.Profile.Doctor.Enabled && isWindowsNativeTarget(target) {
			return true, Exit(2, "profile doctor is not supported for native Windows targets")
		}
		if useCoordinator {
			if err := attachLease(); err != nil {
				return true, err
			}
			startRunHeartbeat(nil)
		}
		if !*syncOnly {
			if err := recorder.requireHandle(); err != nil {
				return true, err
			}
		}
		if recorder.runID != "" {
			executionRunID = recorder.runID
		}
		applyRunExecutionMetadata(&envSelection, leaseID, executionRunID, ServerSlug(server))
		runReq.RunID = executionRunID
		runReq.Env = envSelection.Effective
		if err := a.claimRunLeaseTargetForRepoAndRegister(ctx, leaseID, ServerSlug(server), &cfg, &server, target, identityRepo.Root, *reclaim, false, nil); err != nil {
			return true, err
		}
		if runtimeScope.selected() && nativeSupervisorTarget(target) {
			target = bootstrapNetworkTarget(cfg, server, target)
			if err := prepareTimedRunRuntime(); err != nil {
				return true, err
			}
		}
		ownerErr := acquireLifecycleOwner()
		if ownerErr != nil {
			return true, ownerErr
		}
		workdir = remoteJoin(cfg, leaseID, repo.Name)
		if !freshPR.Empty() {
			workdir = remoteJoin(cfg, leaseID, freshPR.WorkdirName())
		}
		preparedActionsHydration = nil
		actionsEnvFile = ""
		profileEnvFile = ""
		actionsURL = ""
		hydratedByActions = false
		contextPrinted = false
		preflightPrinted = false
		rawJSRuntimePreflightDone = false
		exitNodeEgressChecked = false
		timings.sync = 0
		timings.syncSteps = syncStepTimings{}
		timings.syncSkipped = false
		timings.syncMode = ""
		timings.syncTransferFiles = 0
		timings.syncTransferBytes = 0
		timings.syncFallbackReason = ""
		fmt.Fprintf(a.Stderr, "retrying sync on replacement lease=%s slug=%s\n", leaseID, blank(ServerSlug(server), "-"))
		recorder.Event("lease.replace.finished", "leasing", fmt.Sprintf("lease=%s slug=%s", leaseID, blank(ServerSlug(server), "-")))
		return true, nil
	}
	originDisposition := classifyGitOrigin(repo.RemoteURL)
retrySync:
	var exactOrigin gitCoherencePlan
	plainManifestMode := directorySync || (!localGitSeed && originDisposition != gitOriginRemoteAttemptSafe)
	if fullResyncRequested && hydratedByActions && !*syncOnly && !autoHydrateActions {
		return recordFailure(Exit(2, "--full-resync would invalidate the adopted Actions workspace for %s, but this run cannot rehydrate it; configure actions.workflow and omit --no-hydrate, or use --sync-only", leaseID))
	}
	if !*noSync {
		timeline.advance("workspace.sync")
		syncStart := time.Now()
		observation.Phase(RunPhaseSync)
		if freshPR.Empty() {
			fmt.Fprintf(a.Stderr, "syncing %s -> %s:%s\n", repo.Root, target.Host, workdir)
		} else {
			fmt.Fprintf(a.Stderr, "fresh-pr checkout %s -> %s:%s\n", freshPR.Slug(), target.Host, workdir)
		}
		stepStart := time.Now()
		recorder.Event("bootstrap.waiting", "bootstrap", "waiting for SSH before sync")
		target = bootstrapNetworkTarget(cfg, server, target)
		if err := prepareRunRuntime(); err != nil {
			return recordFailure(err)
		}
		bootstrapErr := a.waitForSSHReady(ctx, &target, "before sync", 2*time.Minute)
		connectDuration := time.Since(stepStart)
		timings.bootstrap += connectDuration
		timings.connect += connectDuration
		timings.syncConnect += connectDuration
		if bootstrapErr != nil {
			return recordFailure(bootstrapErr)
		}
		a.refreshTailscaleMetadata(ctx, cfg, sshBackend, coord, useCoordinator, &server, target, leaseID)
		refreshRunLeaseClaimEndpoint(leaseID, &server, target)
		if resolved, err := resolveNetworkTarget(ctx, cfg, server, target); err != nil {
			return recordFailure(err)
		} else {
			target = resolved.Target
			refreshRunLeaseClaimEndpoint(leaseID, &server, target)
			if resolved.FallbackReason != "" {
				fmt.Fprintf(a.Stderr, "network fallback %s\n", resolved.FallbackReason)
			}
		}
		if fullResyncRequested && hydratedByActions && !*syncOnly {
			fields := actionsHydrateFields(leaseID, githubActionsLeaseLabel(leaseID), cfg.Actions.Job, 0, cfg.Actions.Fields)
			plan, err := prepareLocalActionsHydration(ctx, cfg, repo, target, leaseID, cfg.Actions.Job, fields)
			if err != nil {
				return recordFailure(handleActionsHydrationFailure(target, err))
			}
			// Bind the configured path before comparing or mutating an adopted tree.
			if workdir == remoteJoin(cfg, leaseID, repo.Name) {
				workdir = plan.workdir
			}
			if workdir != plan.workdir {
				return recordFailure(Exit(2, "--full-resync cannot rehydrate adopted Actions workspace %s because local hydration uses %s; use --sync-only or hydrate the canonical workspace first", workdir, plan.workdir))
			}
			preparedActionsHydration = &plan
		}
		if err := prepareRunRuntime(); err != nil {
			return recordFailure(err)
		}
		printContext(target)
		if !exitNodeEgressChecked {
			if err := validateTailscaleExitNodeEgress(ctx, server, target); err != nil {
				return recordFailure(err)
			}
			exitNodeEgressChecked = true
		}
		if err := preflightRawJSRuntime(target); err != nil {
			return recordFailure(err)
		}
		recorder.CaptureTelemetryStart(ctx, target)
		recorder.StartTelemetrySampler(ctx, target)
		recorder.Event("sync.started", "sync", "")
		timings.syncSteps.sshReady = time.Since(stepStart)
		if rangeRequested {
			if isWindowsNativeTarget(target) {
				return recordFailure(Exit(2, "--git-seed-range requires a POSIX target"))
			}
			if err := importGitSeedRange(ctx, target, workdir, selectedRange); err != nil {
				return recordFailure(err)
			}
			timings.sync, timings.syncMode, timings.syncSeedBytes = time.Since(syncStart), "git-range", selectedRange.pack.PackedBytes
			fmt.Fprintf(a.Stderr, "verified Git range base=%s head=%s tree=%s objects=%d pack_bytes=%d\n", selectedRange.base, selectedRange.head, selectedRange.tree, selectedRange.pack.ObjectCount, selectedRange.pack.PackedBytes)
			recorder.Event("sync.finished", "synced", fmt.Sprintf("mode=git-range base=%s head=%s tree=%s", selectedRange.base, selectedRange.head, selectedRange.tree))
			goto afterSync
		}
		if !freshPR.Empty() {
			stepStart = time.Now()
			checkoutCommand := remoteFreshPRCheckoutCommandForTarget(workdir, freshPR, target)
			out, err := runSSHCombinedOutput(ctx, target, checkoutCommand)
			if err != nil && isWindowsNativeTarget(target) {
				fmt.Fprintf(a.Stderr, "warning: fresh-pr checkout SSH failed on native Windows; refreshing SSH port and retrying once: %v\n", err)
				target.Port = cfg.SSHPort
				target.FallbackPorts = cfg.SSHFallbackPorts
				target = bootstrapNetworkTarget(cfg, server, target)
				connectStartedAt := time.Now()
				waitErr := a.waitForSSHReady(ctx, &target, "before sync", 2*time.Minute)
				connectDuration := time.Since(connectStartedAt)
				timings.connect += connectDuration
				timings.syncConnect += connectDuration
				if waitErr != nil {
					return recordFailure(waitErr)
				}
				if resolved, resolveErr := resolveNetworkTarget(ctx, cfg, server, target); resolveErr != nil {
					return recordFailure(resolveErr)
				} else {
					target = resolved.Target
					if resolved.FallbackReason != "" {
						fmt.Fprintf(a.Stderr, "network fallback %s\n", resolved.FallbackReason)
					}
				}
				checkoutCommand = remoteFreshPRCheckoutCommandForTarget(workdir, freshPR, target)
				out, err = runSSHCombinedOutput(ctx, target, checkoutCommand)
			}
			if err != nil {
				return recordFailure(Exit(6, "fresh-pr checkout failed: %v: %s", err, strings.TrimSpace(out)))
			}
			timings.syncSteps.gitSeed = time.Since(stepStart)
			if *applyLocalPatch {
				stepStart = time.Now()
				applied, err := applyLocalPatchToFreshPR(ctx, target, workdir, repo)
				if err != nil {
					return recordFailure(err)
				}
				timings.syncSteps.finalize = time.Since(stepStart)
				if applied {
					fmt.Fprintln(a.Stderr, "fresh-pr local_patch=applied")
				} else {
					fmt.Fprintln(a.Stderr, "fresh-pr local_patch=none")
				}
			}
			timings.sync = time.Since(syncStart)
			fmt.Fprintf(a.Stderr, "fresh-pr checkout complete in %s\n", timings.sync.Round(time.Millisecond))
			recorder.Event("sync.finished", "synced", fmt.Sprintf("duration=%s fresh_pr=%s", timings.sync.Round(time.Millisecond), freshPR.Slug()))
			goto afterSync
		}
		stepStart = time.Now()
		var excludes SyncExcludeRules
		var manifest SyncManifest
		if localGitSeed {
			manifest, excludes = localSeed.Snapshot.Manifest, localSeed.Snapshot.Excludes
			timings.syncMode = "git-local"
			timings.syncTransferFiles, timings.syncTransferBytes = len(manifest.Files), manifest.Bytes
			timings.syncSeedBytes = localSeed.Artifact.PackedBytes
			fmt.Fprintf(a.Stderr, "Git seed source=local head=%s objects=%d object_bytes=%d seed_bytes=%d; exclusions apply to files, not committed history\n", localSeed.Selection.Head, localSeed.Artifact.ObjectCount, localSeed.Artifact.ObjectBytes, localSeed.Artifact.PackedBytes)
		} else {
			excludes, err = syncExcludes(repo.Root, cfg)
			if err != nil {
				return recordFailure(err)
			}
			manifest, err = syncManifestForSource(ctx, repo, cfg, excludes)
			if err != nil {
				return recordFailure(Exit(6, "build sync file list: %v", err))
			}
		}
		timings.syncSteps.manifest = time.Since(stepStart)
		stepStart = time.Now()
		if err := checkSyncPreflight(manifest, cfg, *forceSyncLarge, a.Stderr); err != nil {
			return recordFailure(err)
		}
		timings.syncSteps.preflight = time.Since(stepStart)
		coherence, credentialBlocked := syncGitCoherencePlan(cfg, repo)
		if credentialBlocked {
			warnCredentialBearingGitSeed(a.Stderr)
		}
		overlayDecision := decideGitOverlay(cfg, repo, target, manifest, coherence, credentialBlocked, fullResyncRequested, hydratedByActions)
		if plainManifestMode {
			coherence = gitCoherencePlan{}
		} else if coherence.seedEnabled() && coherence.Branch == "" && !isWindowsNativeTarget(target) {
			exactOrigin = coherence
		}
		syncSourceRoot := repo.Root
		if localGitSeed {
			syncSourceRoot = localSeed.Snapshot.Root
		}
		var overlaySnapshot gitOverlaySnapshot
		if overlayDecision.Enabled {
			overlaySnapshot, err = prepareGitOverlaySnapshot(ctx, repo, cfg, excludes, syncIncludes(cfg), coherence)
			defer finalizeGitOverlaySnapshotCleanup(returnedRunError, &runFailure, func() error {
				return terminalGitOverlaySnapshotCleanup(&overlaySnapshot, func(snapshot *gitOverlaySnapshot) error {
					return snapshot.cleanup()
				})
			})
			if err != nil {
				if terminalErr := terminalGitOverlayPreparationError(err, overlaySnapshot.Root != "", ctx.Err()); terminalErr != nil {
					return recordFailure(terminalErr)
				}
				overlayDecision.Enabled = false
				overlayDecision.Reason = gitOverlayLocalFallbackReason(err)
				plainManifestMode = true
				coherence = gitCoherencePlan{}
				err = nil
				excludes, err = syncExcludes(repo.Root, cfg)
				if err != nil {
					return recordFailure(err)
				}
				manifest, err = syncManifestForSource(ctx, repo, cfg, excludes)
				if err != nil {
					return recordFailure(Exit(6, "rebuild full sync file list after git overlay snapshot fallback: %v", err))
				}
				if err := checkSyncPreflight(manifest, cfg, *forceSyncLarge, a.Stderr); err != nil {
					return recordFailure(err)
				}
			}
			if overlayDecision.Enabled {
				manifest = overlaySnapshot.Manifest
				excludes = overlaySnapshot.Excludes
				syncSourceRoot = overlaySnapshot.Root
				if err := checkSyncPreflight(manifest, cfg, *forceSyncLarge, a.Stderr); err != nil {
					return recordFailure(err)
				}
			}
		}
		if overlayDecision.Requested && !overlayDecision.Enabled {
			fmt.Fprintf(a.Stderr, "git overlay fallback reason=%s; using full manifest sync\n", overlayDecision.Reason)
			timings.syncMode = "manifest"
			timings.syncTransferFiles = len(manifest.Files)
			timings.syncTransferBytes = manifest.Bytes
			timings.syncFallbackReason = overlayDecision.Reason
		}
		fingerprint := ""
		if localGitSeed && cfg.Sync.Fingerprint && !fullResyncRequested && !isWindowsNativeTarget(target) {
			remoteFingerprint, fingerprintErr := runSSHOutput(ctx, target, remoteGitLocalSeedFingerprint(workdir, localSeed.Plan))
			if fingerprintErr == nil && remoteFingerprint == localSeed.Plan.Fingerprint {
				timings.sync, timings.syncSkipped = time.Since(syncStart), true
				fmt.Fprintln(a.Stderr, "No changes detected, skipping sync (verified local Git metadata)")
				goto afterSync
			}
		}
		fingerprintUnsafe := cfg.Sync.Fingerprint && overlayDecision.Requested && !overlayDecision.Enabled && gitOverlayLocalFingerprintUnsafe(repo.Root)
		if !localGitSeed && cfg.Sync.Fingerprint && !fingerprintUnsafe && !isWindowsNativeTarget(target) && !plainManifestMode {
			stepStart = time.Now()
			if overlayDecision.Enabled {
				fingerprint = overlaySnapshot.Fingerprint
			} else {
				fingerprintConfig := cfg
				fingerprintConfig.Sync.GitOverlay = false
				fingerprint, err = syncFingerprintForManifest(ctx, repo, fingerprintConfig, manifest, excludes, coherence)
			}
			timings.syncSteps.fingerprintLocal = time.Since(stepStart)
			if err != nil {
				fmt.Fprintf(a.Stderr, "warning: sync fingerprint failed: %v\n", err)
			} else if !overlayDecision.Enabled && !fullResyncRequested && fingerprint != "" {
				stepStart = time.Now()
				remoteFingerprint, err := runSSHOutput(ctx, target, remoteReadSyncFingerprint(workdir, coherence))
				timings.syncSteps.fingerprintRemote = time.Since(stepStart)
				if err == nil && remoteFingerprint == fingerprint {
					timings.sync = time.Since(syncStart)
					timings.syncSkipped = true
					fmt.Fprintf(a.Stderr, "No changes detected, skipping sync (%s)\n", timings.sync.Round(time.Millisecond))
					recorder.Event("sync.finished", "synced", fmt.Sprintf("duration=%s skipped=true", timings.sync.Round(time.Millisecond)))
					goto afterSync
				}
			}
		}
		if fullResyncRequested && hydratedByActions {
			// Readiness belongs to the adopted tree. Invalidate it before reset so
			// afterSync must establish readiness on the replacement tree.
			hydrateTarget := targetWithConfigDefaults(target, cfg)
			if err := invalidateActionsHydrationMarker(ctx, hydrateTarget, leaseID); err != nil {
				return recordFailure(err)
			}
			hydratedByActions = false
			actionsEnvFile = ""
			actionsURL = ""
		}
		if fullResyncRequested {
			stepStart = time.Now()
			fmt.Fprintf(a.Stderr, "full-resync resetting remote workdir %s\n", workdir)
			resetCommand := remoteResetWorkdir(workdir)
			if isWindowsNativeTarget(target) {
				resetCommand = windowsRemoteResetWorkdir(workdir)
			}
			if err := runSSHQuiet(ctx, target, resetCommand); err != nil {
				return recordFailure(Exit(7, "reset remote workdir: %v", err))
			}
			timings.syncSteps.reset = time.Since(stepStart)
		} else if isWindowsNativeTarget(target) {
			stepStart = time.Now()
			if _, err := runIdempotentSSHCombinedOutput(ctx, target, windowsRemoteMkdir(workdir), idempotentSSHRetryDelay); err != nil {
				return recordFailure(Exit(7, "create remote workdir: %v", err))
			}
			timings.syncSteps.mkdir = time.Since(stepStart)
		}
		if localGitSeed {
			stepStart = time.Now()
			if !reuseLocalGitSeed(ctx, target, workdir, localSeed, a.Stderr) {
				if err := transferLocalGitSeed(ctx, target, workdir, localSeed, cfg.Sync.Timeout, a.Stderr); err != nil {
					return recordFailure(err)
				}
			}
			timings.syncSteps.gitSeed += time.Since(stepStart)
		}
		if isWindowsNativeTarget(target) {
			stepStart = time.Now()
			transferRepo := repo
			transferRepo.Root = syncSourceRoot
			if err := syncWindowsNative(ctx, target, transferRepo, cfg, coherence, workdir, manifest, a.Stdout, a.Stderr, rsyncOptions{Debug: *debugSync, Delete: cfg.Sync.Delete, Checksum: cfg.Sync.Checksum, FullResync: fullResyncRequested, Timeout: cfg.Sync.Timeout, HeartbeatInterval: 15 * time.Second}); err != nil {
				return recordFailure(err)
			}
			if localGitSeed {
				if err := runSSHQuiet(ctx, target, windowsGitLocalSeedFinalize(workdir, localSeed.Plan)); err != nil {
					return recordFailure(Exit(6, "verify local Git seed after Windows file sync: %v", err))
				}
			}
			timings.syncSteps.rsync = time.Since(stepStart)
			timings.sync = time.Since(syncStart)
			fmt.Fprintf(a.Stderr, "sync complete in %s\n", timings.sync.Round(time.Millisecond))
			recorder.Event("sync.finished", "synced", fmt.Sprintf("duration=%s mode=archive", timings.sync.Round(time.Millisecond)))
			goto afterSync
		}
		if overlayDecision.Enabled {
			stepStart = time.Now()
			output, overlayErr := runIdempotentSSHCombinedOutput(ctx, target, remotePrepareGitOverlayWithHint(workdir, coherence, cfg.Sync.BaseRef, gitHydrateBaseSHA(repo, cfg.Sync.BaseRef), fingerprint), idempotentSSHRetryDelay)
			timings.syncSteps.gitSeed += time.Since(stepStart)
			if overlayErr != nil {
				if reason, fallback, mutated := gitOverlayFallbackOutcome(output, overlayErr); fallback {
					if gitOverlayBoundaryViolation(reason) {
						return recordFailure(Exit(6, "remote git overlay preparation rejected unsafe workspace state: %s", reason))
					}
					overlayDecision.Enabled = false
					overlayDecision.Reason = reason
					plainManifestMode = mutated || reason == "origin_unavailable" || reason == "origin_auth_required"
					timings.syncMode = "manifest"
					timings.syncFallbackReason = reason
					refreshedExcludes, refreshErr := syncExcludes(repo.Root, cfg)
					if refreshErr != nil {
						return recordFailure(refreshErr)
					}
					refreshedManifest, refreshErr := syncManifestForSource(ctx, repo, cfg, refreshedExcludes)
					if refreshErr != nil {
						return recordFailure(Exit(6, "rebuild full sync file list after git overlay fallback: %v", refreshErr))
					}
					excludes = refreshedExcludes
					manifest = refreshedManifest
					syncSourceRoot = repo.Root
					timings.syncTransferFiles = len(manifest.Files)
					timings.syncTransferBytes = manifest.Bytes
					if plainManifestMode {
						if reason == "origin_unavailable" || reason == "origin_auth_required" {
							coherence = gitCoherencePlan{}
						}
					}
					fingerprint = ""
					if cleanupErr := overlaySnapshot.cleanup(); cleanupErr != nil {
						return recordFailure(Exit(6, "clean up immutable git overlay snapshot: %v", cleanupErr))
					}
					if err := checkSyncPreflight(manifest, cfg, *forceSyncLarge, a.Stderr); err != nil {
						return recordFailure(err)
					}
					fmt.Fprintf(a.Stderr, "git overlay fallback reason=%s; using full manifest sync\n", reason)
				} else {
					return recordFailure(Exit(6, "remote git overlay preparation failed: %v", overlayErr))
				}
			}
		}
		usePlainManifestForOrigin := func(reason string) {
			plainManifestMode = true
			coherence = gitCoherencePlan{}
			fingerprint = ""
			if overlayDecision.Requested {
				overlayDecision.Reason = reason
				timings.syncMode = "manifest"
				timings.syncTransferFiles = len(manifest.Files)
				timings.syncTransferBytes = manifest.Bytes
				timings.syncFallbackReason = reason
			}
			fmt.Fprintf(a.Stderr, "git origin fallback reason=%s; using plain manifest sync\n", reason)
		}
		seededDeltaEligible := !overlayDecision.Requested && cfg.Sync.Delete && !cfg.Sync.Checksum &&
			!isWindowsWSL2Target(target) && !isWindowsNativeTarget(target)
		coherence.privateSeed = seededDeltaEligible && manifest.privateSeed
		seedSucceeded := false
		if !overlayDecision.Enabled && !plainManifestMode && coherence.seedEnabled() {
			stepStart = time.Now()
			stopSeedHeartbeat := startGitSeedHeartbeat(a.Stderr, stepStart, gitSeedHeartbeatInterval)
			out, err := runIdempotentSSHGitOriginAttempt(ctx, target, remoteGitSeed(workdir, coherence), idempotentSSHRetryDelay)
			stopSeedHeartbeat()
			if err != nil {
				if reason, fallback := gitSeedRuntimeFallbackResult(coherence, out, err); fallback {
					if reason == "exact_commit_unavailable" {
						return recordFailure(Exit(6, "origin could not serve exact Git commit %s; command not started. Select a verified public BASE..HEAD with --git-seed-range or explicitly use file-only sync", coherence.Target))
					}
					usePlainManifestForOrigin(reason)
				} else if coherence.Branch == "" || exitCode(err) == gitSeedUnsafeWorkspaceExitCode {
					reportRemoteGitSeedFailure(ctx, a.Stderr, out, err, "aborting before file sync")
					return recordFailure(Exit(6, "remote git seed failed: %v", err))
				} else {
					warnRemoteGitSeedFailure(ctx, a.Stderr, out, err)
				}
			} else {
				seedSucceeded = true
			}
			timings.syncSteps.gitSeed += time.Since(stepStart)
		}
		if plainManifestMode {
			stepStart = time.Now()
			if _, err := runIdempotentSSHCombinedOutput(ctx, target, remoteMkdir(workdir), idempotentSSHRetryDelay); err != nil {
				return recordFailure(Exit(7, "create remote workdir after git overlay fallback: %v", err))
			}
			timings.syncSteps.mkdir = time.Since(stepStart)
		}
		manifestData := manifest.NUL()
		deletedData := manifest.DeletedNUL()
		transferData := manifestData
		if overlayDecision.Enabled {
			transferData = manifest.OverlayNUL()
			timings.syncMode = "git-overlay"
			timings.syncTransferFiles = len(manifest.OverlayFiles)
			timings.syncTransferBytes = manifest.OverlayBytes
		} else if overlayDecision.Requested {
			timings.syncMode = "manifest"
			timings.syncTransferFiles = len(manifest.Files)
			timings.syncTransferBytes = manifest.Bytes
			timings.syncFallbackReason = overlayDecision.Reason
		}
		seededDelta := false
		if seedSucceeded && seededDeltaEligible {
			stepStart = time.Now()
			if delta, files, size, reason := seededSyncTransfer(ctx, target, repo, manifest, coherence, workdir); reason == "" {
				transferData, seededDelta = delta, true
				timings.syncMode = "seeded-delta"
				timings.syncTransferFiles, timings.syncTransferBytes = files, size
				fmt.Fprintf(a.Stderr, "seeded sync delta: %d files, %s\n", files, humanBytes(size))
			} else if *debugSync {
				fmt.Fprintf(a.Stderr, "seeded sync fallback reason=%s; using full manifest\n", reason)
			}
			timings.syncSteps.gitSeed += time.Since(stepStart)
		}
		finalizeToken, err := randomHex(16)
		if err != nil {
			return recordFailure(Exit(6, "create sync finalize token: %v", err))
		}
		stepStart = time.Now()
		manifestInput := syncManifestInputForTarget(target, manifestData, deletedData)
		manifestCtx := ctx
		var cancelManifest context.CancelFunc
		if cfg.Sync.Timeout > 0 {
			manifestCtx, cancelManifest = context.WithTimeout(ctx, cfg.Sync.Timeout)
		}
		pendingSyncMetadata := true
		cleanupTarget := target
		cleanupParentCtx := context.WithoutCancel(ctx)
		cleanupWorkdir := workdir
		cleanupGitOverlay := overlayDecision.Enabled
		cleanupPlainManifest := plainManifestMode
		defer func() {
			if !pendingSyncMetadata {
				return
			}
			cleanupCtx, cancelCleanup := context.WithTimeout(cleanupParentCtx, 15*time.Second)
			defer cancelCleanup()
			cleanupCommand := remoteDiscardSyncPendingMetadata(cleanupWorkdir, finalizeToken, cleanupPlainManifest)
			if cleanupGitOverlay {
				cleanupCommand = remoteDiscardGitOverlaySyncPendingMetadata(cleanupWorkdir, finalizeToken)
			}
			if _, cleanupErr := runIdempotentSSHCombinedOutput(
				cleanupCtx,
				cleanupTarget,
				cleanupCommand,
				idempotentSSHRetryDelay,
			); cleanupErr != nil {
				fmt.Fprintf(a.Stderr, "warning: discard pending sync metadata failed: %v\n", cleanupErr)
			}
		}()
		stopManifestHeartbeat := startSyncHeartbeat(a.Stderr, stepStart, 15*time.Second)
		manifestCommand := remoteWriteSyncManifestsNewForTarget(target, workdir, finalizeToken)
		if overlayDecision.Enabled {
			manifestCommand = remoteWriteSyncManifestsNewWithMetadata(workdir, finalizeToken, remotePlainSyncMetaDirScript())
		} else if plainManifestMode {
			manifestCommand = remoteWriteSyncManifestsNewForTargetMode(target, workdir, finalizeToken, true)
		}
		// Git fallback paths retain rsync's validation and replacement-lease behavior.
		coldCandidate := coldSyncSupported(target) && !cfg.Sync.GitSeed && !overlayDecision.Requested && !manifest.hasSpecialFiles && !localGitSeed && !localContainerDockerSocketSync(cfg, server)
		if coldCandidate {
			metadata := remoteSyncMetaDirScript()
			if plainManifestMode {
				metadata = remotePlainManifestGitFunction() + remotePlainManifestSyncMetaDirScript()
			}
			manifestCommand = remoteWriteSyncManifestsNewWithMetadataMode(workdir, finalizeToken, metadata, plainManifestMode, true)
		}
		var manifestOutput bytes.Buffer
		manifestErr := runSSHInput(manifestCtx, target, manifestCommand, strings.NewReader(manifestInput), &manifestOutput, a.Stderr)
		coldCandidate = coldCandidate && manifestOutput.String() == coldSyncReady
		stopManifestHeartbeat()
		if cancelManifest != nil {
			cancelManifest()
		}
		if manifestCtx.Err() == context.DeadlineExceeded {
			return recordFailure(Exit(6, "write sync manifests timed out after %s", cfg.Sync.Timeout))
		}
		if manifestErr != nil {
			return recordFailure(Exit(7, "write sync manifests: %v", manifestErr))
		}
		timings.syncSteps.manifestWrite = time.Since(stepStart)
		if shouldPruneRemoteSync(cfg.Sync.Delete, fullResyncRequested) {
			// Full resync can git-seed files that are absent from the local manifest.
			// Seed the old manifest from git so prune removes those resurrected paths.
			if !localGitSeed && !overlayDecision.Enabled && !plainManifestMode && shouldSeedRemotePruneManifest(hydratedByActions, fullResyncRequested) {
				if _, err := runIdempotentSSHCombinedOutput(ctx, target, remoteSeedSyncManifestFromGit(workdir), idempotentSSHRetryDelay); err != nil {
					return recordFailure(Exit(6, "remote sync seed manifest failed: %v", err))
				}
			}
			stepStart = time.Now()
			pruneCommand := remotePruneSyncManifestForTarget(target, workdir, finalizeToken)
			if overlayDecision.Enabled {
				pruneCommand = remotePruneGitOverlaySyncManifest(workdir, finalizeToken, allowRemoteSyncMassDeletions(cfg, hydratedByActions))
			} else if plainManifestMode || localGitSeed {
				// Local metadata does not make prior raw paths safe to follow through symlink ancestors.
				pruneCommand = remotePruneSyncManifestForTargetMode(target, workdir, finalizeToken, true, allowRemoteSyncMassDeletions(cfg, hydratedByActions))
			}
			if _, err := runIdempotentSSHCombinedOutput(ctx, target, pruneCommand, idempotentSSHRetryDelay); err != nil {
				return recordFailure(Exit(6, "remote sync prune failed: %v", err))
			}
			timings.syncSteps.prune = time.Since(stepStart)
		}
		if !overlayDecision.Enabled && !seededDelta || len(transferData) != 0 {
			stepStart = time.Now()
			usedTar := false
			if coldCandidate {
				usedTar, err = streamColdSync(ctx, target, syncSourceRoot, workdir, finalizeToken, manifest.Files, effectiveSyncCompression(cfg), cfg.Sync.Timeout, a.Stderr)
				if err != nil {
					return recordFailure(Exit(6, "cold tar sync failed: %v", err))
				}
			}
			// The explicit file list also prevents rsync from applying snapshot-root metadata to the workspace.
			if !usedTar {
				if err := rsync(ctx, target, syncSourceRoot, workdir, excludes.patterns(), a.Stdout, a.Stderr, rsyncOptions{Compression: effectiveSyncCompression(cfg), Debug: *debugSync, Delete: cfg.Sync.Delete, Checksum: cfg.Sync.Checksum || seededDelta, UseFilesFrom: true, HasSymlinks: manifest.hasSymlinks, FilesFrom: transferData, NoTimes: localContainerDockerSocketSync(cfg, server), Timeout: cfg.Sync.Timeout, HeartbeatInterval: 15 * time.Second}); err != nil {
					return recordFailure(Exit(6, "rsync failed: %v", err))
				}
				timings.syncSteps.rsync = time.Since(stepStart)
			} else {
				timings.syncSteps.tar = time.Since(stepStart)
				timings.syncMode = "tar"
				timings.syncTransferFiles, timings.syncTransferBytes = len(manifest.Files), manifest.Bytes
			}
		}
		if cleanupErr := overlaySnapshot.cleanup(); cleanupErr != nil {
			return recordFailure(Exit(6, "clean up immutable git overlay snapshot: %v", cleanupErr))
		}
		baseSHA := gitHydrateBaseSHA(repo, cfg.Sync.BaseRef)
		hydrateGit := true
		finalizeBaseRef := cfg.Sync.BaseRef
		if localGitSeed {
			hydrateGit, finalizeBaseRef, baseSHA = false, "", ""
		}
		if !plainManifestMode && hydratedByActions {
			reason, err := runSSHOutput(ctx, target, remoteGitHydrateStatus(workdir, cfg.Sync.BaseRef, baseSHA))
			if err == nil && reason != "" {
				timings.syncSteps.gitHydrateSkipped = true
				timings.syncSteps.gitHydrateSkipReason = reason
				hydrateGit = false
				fmt.Fprintf(a.Stderr, "skipping git hydrate: %s\n", reason)
			}
		}
		stepStart = time.Now()
		out, finalizeErr, reason, fallback := runRemoteFinalizeSync(ctx, target, workdir, remoteSyncFinalizeOptions{
			AllowMassDeletions: allowRemoteSyncMassDeletions(cfg, hydratedByActions),
			HydrateGit:         hydrateGit && !overlayDecision.Enabled && !plainManifestMode,
			GitOverlay:         overlayDecision.Enabled,
			PlainManifest:      plainManifestMode,
			BaseRef:            finalizeBaseRef,
			BaseSHA:            baseSHA,
			Fingerprint:        fingerprint,
			Token:              finalizeToken,
			Coherence:          coherence,
		})
		if fallback {
			usePlainManifestForOrigin(reason)
		}
		if finalizeErr != nil {
			if out != "" {
				return recordFailure(Exit(6, "remote sync finalize failed: %s: %v", out, finalizeErr))
			}
			return recordFailure(Exit(6, "remote sync finalize failed: %v", finalizeErr))
		}
		pendingSyncMetadata = false
		if localGitSeed {
			if err := runSSHQuiet(ctx, target, remoteGitLocalSeedFinalize(workdir, localSeed.Plan)); err != nil {
				return recordFailure(Exit(6, "verify local Git seed after file sync: %v", err))
			}
		}
		timings.syncSteps.finalize = time.Since(stepStart)
		timings.sync = time.Since(syncStart)
		fmt.Fprintf(a.Stderr, "sync complete in %s\n", timings.sync.Round(time.Millisecond))
		recorder.Event("sync.finished", "synced", fmt.Sprintf("duration=%s skipped=false", timings.sync.Round(time.Millisecond)))
	} else {
		timings.syncSkipped = true
		recorder.Event("sync.finished", "synced", "skipped by --no-sync")
	}
afterSync:
	if exactOrigin.Target != "" {
		if err := runSSHQuiet(ctx, target, verifyRangeCheckout(workdir, exactOrigin.Target, exactOrigin.Tree)); err != nil {
			return recordFailure(Exit(6, "could not confirm the box is using the requested commit, so your command did not run. "+
				"Try again on a fresh box without --id. If you haven't pushed your commit, replace BASE with the full ID of the public commit you started from and add: "+
				"--no-hydrate --git-seed-range BASE..%s", exactOrigin.Target))
		}
	}
	if localGitSeed {
		startedAt := time.Now()
		cleanupErr := localSeed.cleanup()
		timings.preparation.seedCleanup += time.Since(startedAt)
		if cleanupErr != nil {
			return recordFailure(Exit(6, "clean up local Git seed before workload: %v", cleanupErr))
		}
	}
	if !*syncOnly && !*noSync {
		startedAt := time.Now()
		_, err := runIdempotentSSHCombinedOutput(ctx, target, remoteInvalidateSyncFingerprintForTarget(target, workdir, plainManifestMode), idempotentSSHRetryDelay)
		timings.preparation.syncInvalidate += time.Since(startedAt)
		if err != nil {
			return recordFailure(Exit(7, "invalidate reusable sync fingerprint before execution: %v", err))
		}
	}
	if !*noSync {
		if err := autoHydrateActionsIfNeeded(target, plainManifestMode); err != nil {
			return recordFailure(err)
		}
	}
	if *syncOnly {
		if err := printPreflight(target); err != nil {
			return recordFailure(err)
		}
		fmt.Fprintf(a.Stdout, "synced %s\n", workdir)
		fmt.Fprintln(a.Stderr, formatRunSummary(timings, time.Since(timings.started), 0))
		if *timingJSON || timingRecordEnabled || observation != nil {
			total := time.Since(timings.started)
			report := timingReportFromRunWithActionsURL(cfg.Provider, leaseID, ServerSlug(server), timings, total, 0, actionsURL)
			populateRunTimingMetadata(&report, cfg, identityRepo, server, leaseID, executionRunID, workdir, nil)
			report.Label = runLabelValue
			finalTimingReport = &report
		}
		finalizeTerminalRun = func() {
			finalFailure := runFailure
			if finalFailure == nil {
				finalFailure = err
			}
			finalCode := 0
			classification := FailureClassification{}
			if finalFailure != nil {
				finalCode = ExitCodeForError(finalFailure, 7)
				classification = ClassifyRunFailure(finalCode, finalFailure.Error(), nil)
			}
			classification.CleanupFailure = cleanupFailure
			if finalCode != 0 && cleanupFailure != "" && classification.BlockedStage == "unknown" {
				classification.BlockedStage = "cleanup"
			}
			if finishErr := recorder.Finish(ctx, target, finalCode, timings.sync, 0, "", false, nil, classification, nil); finishErr != nil {
				err = errors.Join(err, finishErr)
				runFailure = errors.Join(runFailure, finishErr)
			}
		}
		return nil
	}
	recorder.Event("bootstrap.waiting", "bootstrap", "waiting for SSH before command")
	target = bootstrapNetworkTarget(cfg, server, target)
	if err := prepareTimedRunRuntime(); err != nil {
		return recordFailure(err)
	}
	bootstrapStartedAt := time.Now()
	timeline.advance("connect.ssh")
	var bootstrapErr error
	// No intervening workload can invalidate the readiness just established
	// for this owner. Changed routes and sync/hydration still need their probe.
	if !(*noSync && lifecycleOwner != nil && ownerReadyRoute == nativeRuntimeRouteKey(target)) {
		bootstrapErr = a.waitForSSHReady(ctx, &target, "before command", runBeforeCommandSSHReadyTimeout)
	}
	connectDuration := time.Since(bootstrapStartedAt)
	timings.bootstrap += connectDuration
	timings.connect += connectDuration
	if bootstrapErr != nil {
		replaced, replaceErr := replaceLeaseAfterBeforeCommandSSHFailure(bootstrapErr)
		if replaceErr != nil {
			return recordFailure(replaceErr)
		}
		if replaced {
			goto retrySync
		}
		return recordFailure(bootstrapErr)
	}
	commandStart := time.Now()
	timeline.advance("command.prepare")
	if !portableBorrowStarted.IsZero() {
		portableTimings.FirstCommandMs = min(time.Since(portableBorrowStarted).Milliseconds(), int64((30*time.Minute)/time.Millisecond))
	}
	if !(*noSync && lifecycleOwner != nil && ownerReadyRoute == nativeRuntimeRouteKey(target)) {
		a.refreshTailscaleMetadata(ctx, cfg, sshBackend, coord, useCoordinator, &server, target, leaseID)
	}
	refreshRunLeaseClaimEndpoint(leaseID, &server, target)
	if resolved, err := resolveNetworkTarget(ctx, cfg, server, target); err != nil {
		return recordFailure(err)
	} else {
		target = resolved.Target
		refreshRunLeaseClaimEndpoint(leaseID, &server, target)
		if resolved.FallbackReason != "" {
			fmt.Fprintf(a.Stderr, "network fallback %s\n", resolved.FallbackReason)
		}
	}
	if err := prepareRunRuntime(); err != nil {
		return recordFailure(err)
	}
	printContext(target)
	if !exitNodeEgressChecked {
		if err := validateTailscaleExitNodeEgress(ctx, server, target); err != nil {
			return recordFailure(err)
		}
		exitNodeEgressChecked = true
	}
	// The baseline sample and workspace preparation are independent; join before execution.
	startInitialTelemetry(ctx, target)
	scriptUploaded := false
	commandSetup := ""
	if *noSync {
		mkdirCommand := remoteMkdir(workdir)
		if isWindowsNativeTarget(target) {
			mkdirCommand = windowsRemoteMkdir(workdir)
		}
		// Keep preparation and upload under one witness and one SSH round trip.
		// Native Windows retains its separate PowerShell invocations.
		if !isWindowsNativeTarget(target) {
			mkdirCommand += " && " + remoteInvalidateSyncFingerprintForTarget(target, workdir, plainManifestMode)
		}
		if canPrepareNoSyncWithCommand(target, lifecycleOwner, script, cfg, *preflight, expansion.Profile.Doctor.Enabled, envSelection, requiredArtifactChanges) {
			commandSetup = mkdirCommand
		} else if script != nil && !isWindowsNativeTarget(target) && !*preflight && !expansion.Profile.Doctor.Enabled && len(envSelection.Profile) == 0 {
			if err := uploadRunScriptAfter(ctx, target, workdir, script, mkdirCommand); err != nil {
				return recordFailure(err)
			}
			scriptUploaded = true
		} else {
			if _, err := runIdempotentSSHCombinedOutput(ctx, target, mkdirCommand, idempotentSSHRetryDelay); err != nil {
				return recordFailure(Exit(7, "prepare remote workdir: %v", err))
			}
		}
		if isWindowsNativeTarget(target) {
			if _, err := runIdempotentSSHCombinedOutput(ctx, target, remoteInvalidateSyncFingerprintForTarget(target, workdir, plainManifestMode), idempotentSSHRetryDelay); err != nil {
				return recordFailure(Exit(7, "invalidate reusable sync fingerprint before execution: %v", err))
			}
		}
	}
	<-telemetryReady
	recorder.StartTelemetrySampler(ctx, target)
	if err := preflightRawJSRuntime(target); err != nil {
		return recordFailure(err)
	}
	if len(envSelection.Profile) > 0 {
		profileEnvFile = runEnvProfilePath(firstNonBlank(executionRunID, leaseID, "run"))
		envHelperPath := ""
		if envHelperName != "" {
			safeName, _ := safeEnvHelperName(envHelperName)
			profileEnvFile = runEnvProfilePath(safeName)
			envHelperPath = runEnvHelperPath(safeName)
		}
		if err := validateRunEnvHelperTarget(target, envHelperPath); err != nil {
			return recordFailure(err)
		}
		if err := uploadRunEnvProfile(ctx, target, workdir, profileEnvFile, envSelection.Profile); err != nil {
			return recordFailure(err)
		}
		persistEnvProfile := false
		profileCleanupCtx := context.WithoutCancel(ctx)
		defer func() {
			// Helper mode intentionally keeps the profile; all failure paths clean it up.
			if persistEnvProfile {
				return
			}
			if out, cleanupErr := runSSHCombinedOutput(profileCleanupCtx, target, removeRunEnvProfileCommand(target, workdir, profileEnvFile)); cleanupErr != nil {
				fmt.Fprintf(a.Stderr, "warning: remote env profile cleanup failed: %v: %s\n", cleanupErr, strings.TrimSpace(out))
			}
		}()
		if err := probeRunEnvProfile(ctx, target, workdir, profileEnvFile, envSelection.Profile, a.Stderr); err != nil {
			return recordFailure(err)
		}
		if envHelperPath != "" {
			if err := uploadRunEnvHelper(ctx, target, workdir, envHelperPath, profileEnvFile); err != nil {
				return recordFailure(err)
			}
			persistEnvProfile = true
			fmt.Fprintf(a.Stderr, "env helper remote=%s usage=%s\n", envHelperPath, shellQuote("./"+envHelperPath+" <command>"))
		}
	}
	if err := printPreflight(target); err != nil {
		return recordFailure(err)
	}
	if expansion.Profile.Doctor.Enabled {
		fmt.Fprintf(a.Stderr, "profile doctor profile=%s\n", cfg.Profile)
		out, err := runSSHCombinedOutput(ctx, target, remoteProfileDoctorCommand(cfg.Profile, expansion.Profile.Doctor, workdir))
		if strings.TrimSpace(out) != "" {
			fmt.Fprintln(a.Stderr, strings.TrimSpace(out))
		}
		if err != nil {
			failure := Exit(7, "profile doctor failed for %s: image_prereq_missing", cfg.Profile)
			if shouldReleaseRunLease(acquired, *keep, keepFailedLease, *stopAfter, failure) {
				return recordFailure(Exit(7, "%s; fix the profile image prerequisites, then rerun the command; use --keep or --stop-after never to inspect the failed lease", failure.Error()))
			}
			return recordFailure(Exit(7, "%s; rerun crabbox doctor --profile %s --id %s", failure.Error(), cfg.Profile, firstNonBlank(ServerSlug(server), leaseID)))
		}
	}
	if !useCoordinator {
		if touched, touchErr := touchLeaseWithGuestExpiry(context.Background(), sshBackend, cfg, TouchRequest{Lease: LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}, State: "running", IdleTimeout: cfg.IdleTimeout}); touchErr == nil {
			server = touched
		} else {
			fmt.Fprintf(a.Stderr, "warning: direct touch state=running: %v\n", touchErr)
		}
		defer func() {
			if touched, touchErr := touchLeaseWithGuestExpiry(context.Background(), sshBackend, cfg, TouchRequest{Lease: LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}, State: "ready", IdleTimeout: cfg.IdleTimeout}); touchErr == nil {
				server = touched
			} else {
				fmt.Fprintf(a.Stderr, "warning: direct touch state=ready: %v\n", touchErr)
			}
		}()
	}
	commandDisplay := runCommandDisplayWithLiteralArgs(command, *shellMode, expansion.LiteralArgs)
	if script != nil {
		script = runScriptForTarget(script, target)
		if !scriptUploaded {
			if err := uploadRunScriptAfter(ctx, target, workdir, script, ""); err != nil {
				return recordFailure(err)
			}
		}
		fmt.Fprintf(a.Stderr, "uploaded script %s -> %s\n", script.Source, script.RemotePath)
		recorder.Event("script.uploaded", "script", script.RemotePath)
		commandDisplay = runScriptDisplay(script, command)
	}
	capabilityEnv, err := requestedCapabilityEnv(ctx, cfg, target)
	if err != nil {
		return recordFailure(err)
	}
	if envSelection.SummaryRequested {
		printEnvForwardingSummary(a.Stderr, cfg.Provider, "forwarded", cfg.EnvAllow, envSelection.Effective)
	} else {
		maybePrintEnvForwardingSummary(a.Stderr, cfg.Provider, "forwarded", cfg.EnvAllow, envSelection.Effective)
	}
	recorder.diagnosticSecrets = append(recorder.diagnosticSecrets, runEnvironmentSecrets(envSelection.Effective, capabilityEnv)...)
	commandDisplay = recorder.redactDiagnostic(commandDisplay)
	runEnv := mergeEnv(envSelection.Inline, capabilityEnv)
	removeEnvironmentKeys(runEnv, reservedRunEnvNames...)
	commandEnv, err := stageSSHCommandEnv(ctx, target, workdir, runEnv, a.Stderr)
	if err != nil {
		return recordFailure(err)
	}
	defer func() { recordCleanupFailure("command_files", commandEnv.closeAfter(&err)) }()
	runEnv = runExecutionMetadata(leaseID, executionRunID, ServerSlug(server))
	envFiles := remoteRunEnvFiles(actionsEnvFile, profileEnvFile, commandEnv.File)
	useShell := shouldUseShellWithLiteralArgs(command, expansion.LiteralArgs)
	buildRemote := func(startup ...sshCommandStartup) string {
		if isWindowsNativeTarget(target) {
			if script != nil {
				return windowsRemoteRunScriptCommandWithEnvFiles(workdir, runEnv, envFiles, script, command, startup...)
			}
			if *shellMode {
				return windowsRemoteShellCommandWithEnvFiles(workdir, runEnv, envFiles, strings.Join(command, " "), startup...)
			}
			if useShell {
				return windowsRemoteShellCommandWithEnvFiles(workdir, runEnv, envFiles, runCommandShellStringWithLiteralArgs(command, false, expansion.LiteralArgs), startup...)
			}
			return windowsRemoteCommandWithEnvFiles(workdir, runEnv, envFiles, command, startup...)
		}
		if script != nil {
			return remoteRunScriptCommandWithEnvFiles(workdir, runEnv, envFiles, script, command, startup...)
		}
		if *shellMode {
			return remoteShellCommandWithEnvFiles(workdir, runEnv, envFiles, strings.Join(command, " "), startup...)
		}
		if useShell {
			return remoteShellCommandWithEnvFiles(workdir, runEnv, envFiles, runCommandShellStringWithLiteralArgs(command, false, expansion.LiteralArgs), startup...)
		}
		return remoteCommandWithEnvFiles(workdir, runEnv, envFiles, command, startup...)
	}
	var logBuffer runLogBuffer
	stdoutEvents := recorder.StreamWriter("stdout")
	stderrEvents := recorder.StreamWriter("stderr")
	if managedLease {
		recorder.publisher.holdOutput()
		defer recorder.publisher.releaseOutput(recorder.runID)
	}
	stdoutTail := newStreamTailBuffer(failureTailLines)
	stderrTail := newStreamTailBuffer(failureTailLines)
	historySource := ""
	if recorder.runID != "" {
		historySource = "coordinator"
	} else if observation != nil {
		historySource = "local"
	}
	streamCaptures, err := openFailureStreamCaptures(*captureStdout, *captureStderr, historySource != "")
	if err != nil {
		return recordFailure(err)
	}
	defer streamCaptures.cleanup()
	phaseTracker := NewCommandPhaseTracker(commandStart)
	stdoutPhaseWriter := &phaseMarkerWriter{tracker: phaseTracker}
	stderrPhaseWriter := &phaseMarkerWriter{tracker: phaseTracker}
	prepareStream := func(capture *failureStreamCapture, terminal, events, tail io.Writer, phase *phaseMarkerWriter) (io.Writer, *runEvidenceWriter, bool, error) {
		retained, captured, err := capture.writer(io.MultiWriter(&logBuffer, events, tail), phase, a.Stderr)
		if err != nil {
			return nil, nil, false, err
		}
		original := originalRunLogWriter{&logBuffer}
		if captured {
			// Explicit local captures keep exact bytes and bypass all retained output.
			return io.MultiWriter(original, capturedRunLogWriter{&logBuffer}, retained), nil, true, nil
		}
		safe := newRunEvidenceWriter(retained, recorder.diagnosticSecrets)
		return io.MultiWriter(original, terminal, phase, safe), safe, false, nil
	}
	stdout, stdoutEvidence, stdoutCaptured, err := prepareStream(streamCaptures.stdout, a.Stdout, stdoutEvents, stdoutTail, stdoutPhaseWriter)
	if err != nil {
		return recordFailure(err)
	}
	if stdoutCaptured {
		stdoutEvents = nil
	}
	stderr, stderrEvidence, stderrCaptured, err := prepareStream(streamCaptures.stderr, a.Stderr, stderrEvents, stderrTail, stderrPhaseWriter)
	if err != nil {
		return recordFailure(err)
	}
	if stderrCaptured {
		stderrEvents = nil
	}
	observation.adoptDirectLog(&logBuffer, stdoutCaptured, stderrCaptured)
	resultsMarker := ""
	if cfg.Results.Auto {
		resultsMarker = remoteResultsMarker
		markerCommand := remoteTouchResultsMarker(workdir)
		if isWindowsNativeTarget(target) {
			markerCommand = windowsRemoteTouchResultsMarker(workdir)
		}
		if err := runSSHQuiet(ctx, target, markerCommand); err != nil {
			return recordFailure(Exit(7, "prepare test result freshness marker: %v", err))
		}
	}
	leaseForEvidence := LeaseTarget{Server: server, SSH: target, LeaseID: leaseID, Coordinator: coord}
	failureEvidenceCollector := beginRunFailureEvidence(ctx, sshBackend, leaseForEvidence, a.Stderr)
	var witness *runExitWitness
	commandTarget := target
	if len(failureDownloads) > 0 {
		witness, err = newRunExitWitness(stderr)
		if err != nil {
			return recordFailure(err)
		}
		witnessCommand := command
		witnessShell := *shellMode || useShell
		if script == nil && witnessShell {
			witnessCommand = []string{runCommandShellStringWithLiteralArgs(command, *shellMode, expansion.LiteralArgs)}
		}
		buildRemote = func(startup ...sshCommandStartup) string {
			return witness.command(workdir, runEnv, envFiles, witnessCommand, witnessShell, script, startup...)
		}
		stderr = witness
		// A transport failure is ambiguous after dispatch. Do not replay this
		// observed workload on another port; readiness already selected the port.
		commandTarget.FallbackPorts = []string{}
	}
	remote := ""
	if !managedLease {
		remote = buildRemote()
	}
	beforeArtifacts, err := snapshotArtifactChanges(ctx, target, workdir, requiredArtifactChanges)
	if err != nil {
		return recordFailure(err)
	}
	for i := range beforeArtifacts {
		beforeArtifacts[i].data = nil
	}
	commandCtx := ctx
	var commandOwnerQuiescent bool
	commandCtx = context.WithValue(commandCtx, workspaceOwnerSettlementKey{}, &commandOwnerQuiescent)
	if recorder.runID != "" && recorder.telemetryRequested && target.TargetOS == targetLinux {
		commandCtx = context.WithValue(commandCtx, nativeSettlementObserverKey{}, &nativeSettlementObserver{
			script:  remoteLeaseTelemetryScript(),
			prepare: recorder.stopTelemetrySampler,
			capture: func(output string) {
				recorder.telemetryEnd = parseLeaseTelemetry(output, time.Now().UTC(), "ssh-linux")
				recorder.recordTelemetrySample(recorder.telemetryEnd)
				recorder.telemetryEndFrozen = true
			},
		})
	}
	if commandSetup != "" {
		commandCtx = context.WithValue(commandCtx, workspaceCommandSetupKey{}, commandSetup)
	}
	announceStarted := sync.OnceFunc(func() {
		fmt.Fprintf(a.Stderr, "running on %s %s\n", target.Host, commandDisplay)
		recorder.Event("command.started", "command", workloadCategory(recordCommand))
		observation.Phase(RunPhaseCommand)
		timeline.advance("command")
	})
	startAttempt := func() {
		commandExecuting.Store(true)
		commandStart = time.Now()
		phaseTracker.currentStart = commandStart
	}
	endAttempt := func() { commandExecuting.Store(false) }
	var beforeDispatch *sshBeforeDispatch
	dispatchRefused := false
	if managedLease {
		beforeDispatch = &sshBeforeDispatch{
			command: func(startup sshCommandStartup) string { return buildRemote(startup) },
			retry:   witness.discardRefusedSetup,
			readExpiry: func(dispatchCtx context.Context) (time.Time, error) {
				expires, err := currentRunLeaseExpiry(dispatchCtx, coord, leaseID, cfg.Provider, server)
				if err == nil {
					err = dispatchCtx.Err()
				}
				dispatchRefused = err != nil
				return expires, err
			},
			admit: func(context.Context) (func(), func(), error) {
				startAttempt()
				return announceStarted, endAttempt, nil
			},
		}
	} else {
		startAttempt()
		announceStarted()
	}
	code, streamErr := runSSHStreamResult(commandCtx, commandTarget, remote, stdout, stderr, beforeDispatch)
	if flushErr := errors.Join(stdoutEvidence.flush(), stderrEvidence.flush()); flushErr != nil {
		streamErr = errors.Join(streamErr, flushErr)
	}
	stdoutEvents.Flush()
	stderrEvents.Flush()
	if managedLease {
		recorder.publisher.releaseOutput(recorder.runID)
	}
	if !managedLease {
		endAttempt()
	}
	var setupErr *workspaceOwnerSetupError
	if errors.As(streamErr, &setupErr) && (setupErr.phase == "lease" || setupErr.phase == "clock" || commandSetup != "" && setupErr.phase == "workspace") {
		return recordFailure(Exit(7, "%v", streamErr))
	}
	if dispatchRefused {
		return recordFailure(streamErr)
	}
	timeline.advance("command.complete")
	failureDownloadEligible := false
	if witness != nil {
		code, streamErr, failureDownloadEligible = witness.finish(ctx, code, streamErr)
	}
	failureEvidence := RunFailureEvidence{}
	var commandFailurePhases []TimingPhase
	commandFailureLog := ""
	if code != 0 {
		commandFailureLog = logBuffer.String()
	}
	commandStatus := code
	var processExit *exec.ExitError
	commandExited := streamErr == nil || failureDownloadEligible || (errors.As(streamErr, &processExit) && code < 255 && processExit.ExitCode() == code)
	var results *TestResultSummary
	classification := FailureClassification{}
	attestPath := strings.TrimSpace(*attestOut)
	var preparedTerminalReceipt terminalRunReceipt
	var preparedTerminalReceiptFile *preparedRunReceipt
	preparedTerminalExitCode := -1
	terminalPreparationAttempted := false
	terminalLog := logBuffer.Snapshot()
	buildTerminalReceipt := func(finalCode int) (terminalRunReceipt, error) {
		startedAt := recorder.startedAt
		endedAt := time.Time{}
		if !startedAt.IsZero() && !recorder.attachedAt.IsZero() {
			endedAt = startedAt.Add(time.Since(recorder.attachedAt))
		}
		if startedAt.IsZero() {
			startedAt = commandStart
		}
		if endedAt.IsZero() {
			endedAt = startedAt.Add(time.Since(startedAt))
		}
		return buildTerminalRunReceiptWithKey(terminalReceiptKey, terminalRunReceiptInput{
			Provider:          cfg.Provider,
			LeaseID:           leaseID,
			Slug:              runEvidenceLeaseSlug(leaseID, ServerSlug(server)),
			RunID:             executionRunID,
			Command:           recordCommand,
			CommandDisplay:    commandDisplay,
			ExitCode:          finalCode,
			SyncMs:            timings.sync.Milliseconds(),
			CommandMs:         timings.command.Milliseconds(),
			StartedAt:         startedAt,
			EndedAt:           endedAt,
			LogSHA256:         terminalLog.FullSHA256,
			RetainedLogSHA256: sha256Digest([]byte(terminalLog.Log)),
			LogTruncated:      terminalLog.Truncated,
		})
	}
	prepareTerminalRun = func() {
		if timings.command == 0 {
			timings.command = time.Since(commandStart)
		}
		finalCode := code
		finalFailure := runFailure
		if finalFailure == nil {
			finalFailure = err
		}
		if finalCode == 0 && finalFailure != nil {
			finalCode = ExitCodeForError(finalFailure, 7)
		}
		if recorder.runID == "" && attestPath == "" {
			return
		}
		if finalCode != 0 && classification.BlockedStage == "" {
			classificationLog := commandFailureLog
			if finalFailure != nil {
				classificationLog = strings.TrimSpace(classificationLog + "\n" + finalFailure.Error())
			}
			classification = classifyRunOutcomeFailure(finalCode, classificationLog, commandFailurePhases, failureEvidence, false, false)
		}
		if terminalPreparationAttempted && preparedTerminalExitCode == finalCode {
			return
		}
		terminalPreparationAttempted = true
		preparedTerminalExitCode = finalCode
		preparedTerminalReceiptFile = nil
		receipt, receiptErr := buildTerminalReceipt(finalCode)
		if receiptErr != nil {
			err = errors.Join(err, receiptErr)
			recordRunFailure(&runFailure, receiptErr)
			return
		}
		prepared, receiptErr := prepareTerminalRunReceipt(attestPath, receipt)
		if receiptErr != nil {
			err = errors.Join(err, receiptErr)
			recordRunFailure(&runFailure, receiptErr)
			return
		}
		preparedTerminalReceipt = receipt
		preparedTerminalReceiptFile = &prepared
	}
	finalizeTerminalRun = func() {
		if preparedTerminalReceiptFile == nil {
			return
		}
		if attestPath != "" {
			artifact, writeErr := persistPreparedRunReceipt(*preparedTerminalReceiptFile)
			if writeErr != nil {
				err = errors.Join(err, writeErr)
				recordRunFailure(&runFailure, writeErr)
				prepareTerminalRun()
				if preparedTerminalReceiptFile == nil || preparedTerminalReceipt.ExitCode == 0 {
					return
				}
			} else {
				fmt.Fprintf(a.Stderr, "artifact kind=receipt path=%s bytes=%d\n", artifact.Path, artifact.Bytes)
			}
		}
		if commandExited && commandStatus == 0 && preparedTerminalReceipt.ExitCode != 0 && classification.BlockedStage == "unknown" {
			switch {
			case failedOperation == "workspace.inspect":
				classification.BlockedStage = "workspace"
			case failedOperation == "artifacts":
				classification.BlockedStage = "artifacts"
			case cleanupFailure != "":
				classification.BlockedStage = "cleanup"
			}
		}
		classification.CleanupFailure = cleanupFailure
		if commandExited && (preparedTerminalReceipt.ExitCode != 0 || cleanupFailure != "") {
			classification.CommandStatus = &commandStatus
		}
		if finishErr := recorder.Finish(ctx, target, preparedTerminalReceipt.ExitCode, timings.sync, timings.command, terminalLog.Log, terminalLog.Truncated, results, classification, &preparedTerminalReceipt); finishErr != nil {
			err = errors.Join(err, finishErr)
			recordRunFailure(&runFailure, finishErr)
			// A transport failure is not a different task result. Keep --attest and
			// the pending outbox's original signature; report CLI failure separately.
			if a.runOutcome != nil {
				a.runOutcome.Recorded = false
			}
		} else if a.runOutcome != nil {
			a.runOutcome.ExitCode = preparedTerminalReceipt.ExitCode
		}
	}
	if code != 0 || streamErr != nil {
		failureEvidence = collectRunFailureEvidence(ctx, failureEvidenceCollector, a.Stderr)
		timings.failureEvidence = failureEvidence
	}
	streamCaptureErr := streamCaptures.closeAfterStream(streamErr, code, a.Stderr)
	if streamCaptureErr != nil && failureEvidence.ResourceExhaustion == "" {
		return recordFailure(streamCaptureErr)
	}
	if !stdoutCaptured {
		stdoutEvents.Flush()
	}
	if !stderrCaptured {
		stderrEvents.Flush()
	}
	stdoutPhaseWriter.Flush()
	stderrPhaseWriter.Flush()
	timings.command = time.Since(commandStart)
	timings.commandPhases = phaseTracker.Finish(time.Now())
	if timelineEnabled && recorder.telemetryRequested {
		telemetryEndReady := make(chan struct{})
		go func(sampleTarget SSHTarget) {
			recorder.CaptureTelemetryEnd(context.WithoutCancel(ctx), sampleTarget)
			close(telemetryEndReady)
		}(target)
		defer func() { <-telemetryEndReady }()
	}
	// Later collection failures must not inherit a successful workload's phase.
	if code != 0 {
		commandFailurePhases = timings.commandPhases
	}
	timeline.advance("workspace.inspect")
	if ownerErr := lifecycleOwner.Err(); ownerErr != nil {
		return recordFailure(ownerErr)
	}
	if !commandOwnerQuiescent {
		if err := waitWorkspaceOwnerNoChild(ctx, lifecycleOwner, lifecycleOwner.callTimeout()); err != nil {
			return recordFailure(Exit(7, "remote command child ownership remains active; refusing collection and cleanup: %v", err))
		}
	}
	timeline.advance("artifacts")
	artifactStartedAt := time.Now()
	artifactTimingDone := false
	finishArtifactTiming := func() {
		if artifactTimingDone {
			return
		}
		timings.artifacts = time.Since(artifactStartedAt)
		artifactTimingDone = true
	}
	defer finishArtifactTiming()
	if failureDownloadEligible && ctx.Err() == nil {
		collectFailureDownloads(ctx, target, workdir, failureDownloads, a.Stderr)
	} else if len(failureDownloads) > 0 && code != 0 {
		fmt.Fprintln(a.Stderr, "failure downloads skipped: no confirmed owned nonzero workload exit")
	}
	if cfg.Results.Auto || len(cfg.Results.JUnit) > 0 {
		results, err = collectRemoteJUnitResults(ctx, target, workdir, cfg.Results, resultsMarker)
		scrubRunResults(results, recorder.diagnosticSecrets)
		if results != nil {
			observation.Results(results, "collected")
		} else if err != nil {
			observation.Results(nil, "unavailable")
		}
		if err != nil {
			fmt.Fprintf(a.Stderr, "warning: collect test results incomplete: %v\n", err)
		}
		if line := resultSummaryLine(results); line != "" {
			fmt.Fprintln(a.Stderr, line)
		}
	}
	var artifactFailure error
	// Artifact helpers flatten transport errors; snapshot context before cleanup.
	var artifactFailureContextErr error
	var schemaValidationResults []SchemaValidationResult
	var afterArtifacts []artifactChangeSnapshot
	if len(requiredArtifactChanges) > 0 && code == 0 && (streamErr != nil || ctx.Err() != nil) {
		return recordFailure(errors.Join(streamErr, ctx.Err()))
	}
	if code == 0 && streamErr == nil && ctx.Err() == nil && len(requiredArtifactChanges) > 0 {
		afterArtifacts, artifactFailure = snapshotArtifactChanges(ctx, target, workdir, requiredArtifactChanges)
		if artifactFailure == nil {
			artifactChangeResults, artifactFailure = compareArtifactChanges(requiredArtifactChanges, beforeArtifacts, afterArtifacts)
		}
		if artifactFailure != nil {
			artifactFailureContextErr = ctx.Err()
			code = 7
		}
		for _, result := range artifactChangeResults {
			fmt.Fprintf(a.Stderr, "required artifact change path=%s status=%s\n", result.Path, result.Status)
		}
	}
	if code == 0 && len(requiredArtifactGlobs) > 0 {
		requireOutput, err := requireRunArtifactGlobs(ctx, target, workdir, requiredArtifactGlobs)
		if err != nil {
			artifactFailure = err
			artifactFailureContextErr = ctx.Err()
			code = 7
		}
		if strings.TrimSpace(requireOutput) != "" {
			fmt.Fprintln(a.Stderr, strings.TrimSpace(requireOutput))
		}
	}
	if code == 0 && len(loadedArtifactSchemas) > 0 {
		results, schemaOutput, schemaErr := validateRemoteArtifactSchemas(ctx, target, workdir, loadedArtifactSchemas)
		schemaValidationResults = results
		if schemaErr != nil {
			artifactFailure = schemaErr
			artifactFailureContextErr = ctx.Err()
			code = 7
		}
		if strings.TrimSpace(schemaOutput) != "" {
			fmt.Fprintln(a.Stderr, strings.TrimSpace(schemaOutput))
		}
	}
	if code == 0 {
		for _, spec := range downloads {
			bytes, local, err := downloadRemoteFile(ctx, target, workdir, spec)
			if err != nil {
				return recordFailure(err)
			}
			timings.artifactTransferCount++
			timings.artifactTransferBytes += int64(bytes)
			fmt.Fprintf(a.Stderr, "downloaded %s bytes=%d\n", local, bytes)
		}
	}
	var runArtifacts []runArtifact
	if code == 0 && streamErr == nil && len(requiredArtifactChanges) > 0 {
		collected, err := collectChangedArtifacts(identityRepo.Root, executionRunID, leaseID, artifactChangeResults, afterArtifacts)
		if err != nil {
			return recordFailure(err)
		}
		runArtifacts = append(runArtifacts, collected...)
		timings.artifactTransferCount += len(collected)
		timings.artifactTransferBytes += runArtifactBytes(collected)
		for _, artifact := range collected {
			fmt.Fprintf(a.Stderr, "artifact kind=%s path=%s bytes=%d\n", artifact.Kind, artifact.Path, artifact.Bytes)
		}
	}
	if code == 0 && len(requiredArtifactChanges) == 0 && len(runArtifactGlobs) > 0 {
		collected, artifactOutput, err := collectRunArtifactGlobs(ctx, target, workdir, identityRepo.Root, executionRunID, leaseID, runArtifactGlobs)
		if err != nil {
			return recordFailure(err)
		}
		if strings.TrimSpace(artifactOutput) != "" {
			fmt.Fprintln(a.Stderr, strings.TrimSpace(artifactOutput))
		}
		runArtifacts = append(runArtifacts, collected...)
		timings.artifactTransferCount += len(collected)
		timings.artifactTransferBytes += runArtifactBytes(collected)
		for _, artifact := range collected {
			fmt.Fprintf(a.Stderr, "artifact kind=%s path=%s bytes=%d\n", artifact.Kind, artifact.Path, artifact.Bytes)
		}
	}
	// JUnit policy follows workload evidence collection; it must neither suppress
	// fresh artifacts nor authorize failure downloads after a zero workload exit.
	finishArtifactTiming()
	var testResultsFailure error
	if failRunForTestResults(code, cfg.Results, results) {
		code = 1
		testResultsFailure = ExitError{Code: code, Message: fmt.Sprintf("JUnit results contain %d failures and %d errors", results.Failures, results.Errors)}
		fmt.Fprintf(a.Stderr, "test results policy: failing run because collected JUnit reports contain failures=%d errors=%d\n", results.Failures, results.Errors)
	}
	total := time.Since(timings.started)
	if code != 0 {
		classificationLog := commandFailureLog
		if artifactFailure != nil {
			classificationLog = strings.TrimSpace(classificationLog + "\n" + artifactFailure.Error())
		}
		classification = classifyRunOutcomeFailure(code, classificationLog, commandFailurePhases, failureEvidence, testResultsFailure != nil, artifactFailure != nil)
		timings.blockedStage = classification.BlockedStage
		timings.resourceExhaustion = classification.ResourceExhaustion
		timings.retryLikely = classification.RetryLikely
		failureClassificationPrinted = true
	}
	report := timingReportFromRunWithActionsURL(cfg.Provider, leaseID, ServerSlug(server), timings, total, code, actionsURL)
	applyArtifactFailureOutcome(&report, artifactFailure, artifactFailureContextErr)
	populateRunTimingMetadata(&report, cfg, identityRepo, server, leaseID, executionRunID, workdir, runArtifacts)
	report.Label = runLabelValue
	report.SchemaValidations = schemaValidationResults
	report.ArtifactChanges = artifactChangeResults
	if strings.TrimSpace(*emitProof) != "" && code == 0 {
		template := cfg.ProofTemplates[strings.TrimSpace(*proofTemplate)]
		proof, err := writeRunProof(strings.TrimSpace(*emitProof), strings.TrimSpace(*proofTemplate), proofRenderInput{
			HistorySource: historySource,
			Template:      template,
			ImageEvidence: CloneImageEvidence(server.ImageEvidence),
			Provider:      cfg.Provider,
			LeaseID:       leaseID,
			Slug:          ServerSlug(server),
			RunID:         executionRunID,
			Command:       commandDisplay,
			LogExcerpt:    selectProofLogExcerpt(logBuffer.String()),
			Captures:      streamCaptures.metadata(),
			ActionsURL:    actionsURL,
			Artifacts:     runArtifacts,
			Variables:     expansion.Variables,
			CommandMs:     report.CommandMs,
			ExitCode:      code,
			GeneratedAt:   time.Now(),
		})
		if err != nil {
			return recordFailure(err)
		}
		runArtifacts = append(runArtifacts, proof)
		report.Artifacts = runArtifacts
		fmt.Fprintf(a.Stderr, "artifact kind=proof path=%s bytes=%d template=%s\n", proof.Path, proof.Bytes, blank(proof.Template, "default"))
	}
	if a.runOutcome != nil {
		a.runOutcome.Recorded = true
		a.runOutcome.ExitCode = code
		a.runOutcome.RunID = executionRunID
		a.runOutcome.Results = results
	}
	fmt.Fprintf(a.Stderr, "command complete in %s total=%s\n", timings.command.Round(time.Millisecond), total.Round(time.Millisecond))
	fmt.Fprintln(a.Stderr, formatRunSummary(timings, total, code))
	labelField := ""
	if runLabelValue != "" {
		labelField = fmt.Sprintf(" label=%q", runLabelValue)
	}
	fmt.Fprintf(a.Stderr, "run details provider=%s lease=%s slug=%s run=%s%s type=%s repo=%s workdir=%s actions=%s stop_command=%q idle_timeout=%s\n", cfg.Provider, leaseID, blank(ServerSlug(server), "-"), executionRunID, labelField, blank(server.ServerType.Name, "-"), identityRepo.Root, workdir, blank(actionsURL, "-"), report.StopCommand, cfg.IdleTimeout)
	if *timingJSON || timingRecordEnabled || observation != nil {
		finalTimingReport = &report
	}
	if code != 0 {
		digest := runFailureDigestInput{
			Provider:              cfg.Provider,
			TargetOS:              cfg.TargetOS,
			WindowsMode:           cfg.WindowsMode,
			LeaseID:               leaseID,
			Slug:                  ServerSlug(server),
			RunID:                 executionRunID,
			RunHistoryUnavailable: recorder.historyIsUnavailable(),
			CommandDisplay:        commandDisplay,
			ShellMode:             *shellMode || useShell,
			ScriptMode:            script != nil,
			NoSync:                *noSync,
			RequiredArtifactGlobs: append([]string(nil), requiredArtifactGlobs...),
			Routing:               CommandRoutingFor(cfg, leaseID, CommandRoutingRetry),
			SSHRouting:            CommandRoutingFor(cfg, leaseID, CommandRoutingRetry),
			StopRouting:           CommandRoutingFor(cfg, leaseID, CommandRoutingStop),
			StopCommand:           report.StopCommand,
			Classification:        classification,
			Evidence:              sanitizeRunFailureEvidence(failureEvidence),
			Phases:                commandFailurePhases,
			Results:               results,
		}
		finalizeFailureDigest = func() {
			digest.LeaseStopped = cleanup.Stopped
			printRunFailureDigest(a.Stderr, digest)
			printFailureTail(a.Stderr, "stdout", stdoutTail, *captureStdout)
			printFailureTail(a.Stderr, "stderr", stderrTail, *captureStderr)
		}
		capture := FailureCaptureMetadata{
			HistorySource:  historySource,
			Provider:       cfg.Provider,
			LeaseID:        leaseID,
			Slug:           ServerSlug(server),
			RunID:          executionRunID,
			CommandDisplay: commandDisplay,
			Workdir:        workdir,
			ExitCode:       code,
			ActionsRunURL:  actionsURL,
			Timing:         report,
			EnvAllow:       cfg.EnvAllow,
			Env:            envSelection.Effective,
			Config:         cfg,
			StdoutPath:     streamCaptures.stdout.path(),
			StderrPath:     streamCaptures.stderr.path(),
			CaptureFlagSet: *captureOnFail,
		}
		if script != nil {
			capture.RemoteScriptPath = script.RemotePath
		}
		if local, bytes, captureErr := captureFailureBundle(ctx, target, workdir, leaseID, executionRunID, capture); captureErr != nil {
			fmt.Fprintf(a.Stderr, "warning: failure bundle failed: %v\n", captureErr)
			if local != "" {
				fmt.Fprintf(a.Stderr, "failure-bundle local=%s bytes=%d secret_risk=caller-redacts-before-sharing\n", local, bytes)
			}
		} else {
			fmt.Fprintf(a.Stderr, "failure-bundle local=%s bytes=%d secret_risk=caller-redacts-before-sharing\n", local, bytes)
		}
		if *keepOnFailure {
			if acquired && !*keep {
				keepFailedLease = true
			}
			printKeepOnFailureSSHHint(a.Stderr, cfg, leaseID, server, target)
		}
		hydrateSuggestion := rawJSRuntimeHydrateSuggestion(cfg, target, leaseID, acquired, *keep, *keepOnFailure)
		printCommandNotFoundHint(a.Stderr, cfg, target, leaseID, command, *shellMode, code, hydratedByActions, hydrateSuggestion)
		if artifactFailure != nil {
			return recordFailure(artifactFailure)
		}
		if testResultsFailure != nil {
			return recordFailure(testResultsFailure)
		}
		if streamCaptureErr != nil {
			return recordFailure(streamCaptureErr)
		}
		return recordFailure(ExitError{Code: code, Message: fmt.Sprintf("remote command exited %d", code)})
	}
	return nil
}

func returnReadyPoolAfterWorkspaceOwner(ctx context.Context, leaseID string, owner **workspaceOwner, returnLease func(context.Context) error) error {
	if owner != nil && *owner != nil {
		current := *owner
		*owner = nil
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), current.quiesceTimeout())
		defer cancel()
		if err := current.Close(closeCtx); err != nil {
			return fmt.Errorf("release workspace owner before pool return: %w", err)
		}
	}
	returnCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	// Revoke access only after the invocation has closed its pinned relay masters.
	// Otherwise an orderly pool return is reported as an SSH exit-255 failure.
	if err := closeServeRelayControls(returnCtx, leaseID); err != nil {
		return fmt.Errorf("close relay before pool return: %w", err)
	}
	return returnLease(returnCtx)
}

func applyRunEnvAllowFlags(cfg *Config, values []string) {
	for _, value := range values {
		extra := splitCommaList(value)
		cfg.EnvAllow = appendUniqueStrings(cfg.EnvAllow, extra...)
		recordConfigInput(cfg, configInputGeneric, configInputFlag, len(extra) > 0)
	}
}

func writeRunLeaseOutput(path string, session *RunSessionHandle) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if session == nil {
		return Exit(2, "--lease-output was requested but provider did not return a session handle")
	}
	return writePrivateArtifactJSONFile(path, session)
}

type countingWriteCloser struct {
	io.WriteCloser
	N int64
}

func (w *countingWriteCloser) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	w.N += int64(n)
	return n, err
}

func finalizeGitOverlaySnapshotCleanup(runErr, runFailure *error, cleanup func() error) {
	cleanupErr := cleanup()
	if cleanupErr == nil {
		return
	}
	cleanupFailure := Exit(6, "clean up immutable git overlay snapshot: %v", cleanupErr)
	if runErr != nil {
		*runErr = errors.Join(*runErr, cleanupFailure)
	}
	if runFailure != nil {
		*runFailure = errors.Join(*runFailure, cleanupFailure)
	}
}

func terminalGitOverlaySnapshotCleanup(snapshot *gitOverlaySnapshot, cleanup func(*gitOverlaySnapshot) error) error {
	if snapshot == nil || snapshot.Root == "" {
		return nil
	}
	cleanupErr := cleanup(snapshot)
	if cleanupErr != nil {
		snapshot.closeCleanupRoot()
	}
	return cleanupErr
}

func recordRunFailure(dst *error, failure error) error {
	if dst != nil && failure != nil {
		*dst = failure
	}
	return failure
}

func validateRunStopAfterPolicy(policy string) error {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case "", "success", "always", "failure", "never":
		return nil
	default:
		return Exit(2, "--stop-after must be success, always, failure, or never")
	}
}

func validateSSHRunLeaseOutputPolicy(spec ProviderSpec, leaseID string, keep, keepOnFailure bool, stopAfter string) error {
	if spec.Kind != ProviderKindSSHLease {
		return nil
	}
	provider := blank(strings.TrimSpace(spec.Name), "provider")
	reused := strings.TrimSpace(leaseID) != ""
	acquired := !reused
	if acquired && !keep {
		return Exit(2, "--lease-output for provider=%s requires --keep when creating a new lease", provider)
	}
	if runStopPolicyMayRelease(acquired, keep, keepOnFailure, stopAfter) {
		return Exit(2, "--lease-output for provider=%s requires a final stop policy that cannot release the lease; --stop-after=%s may release it", provider, blank(strings.ToLower(strings.TrimSpace(stopAfter)), "auto"))
	}
	return nil
}

func runStopPolicyMayRelease(acquired, keep, keepFailedLease bool, stopAfter string) bool {
	return shouldReleaseRunLease(acquired, keep, keepFailedLease, stopAfter, nil) ||
		shouldReleaseRunLease(acquired, keep, keepFailedLease, stopAfter, errors.New("run failed"))
}

func shouldReleaseRunLease(acquired, keep, keepFailedLease bool, stopAfter string, runFailure error) bool {
	switch strings.ToLower(strings.TrimSpace(stopAfter)) {
	case "never":
		return false
	case "always":
		return true
	case "success":
		return runFailure == nil
	case "failure":
		return runFailure != nil
	default:
		return acquired && !keep && !keepFailedLease
	}
}

func populateRunTimingMetadata(report *timingReport, cfg Config, repo Repo, server Server, leaseID, runID, workdir string, artifacts []runArtifact) {
	report.RunID = runID
	report.SSHRoute = cachedSSHRouteDescription(leaseID)
	report.ImageEvidence = CloneImageEvidence(server.ImageEvidence)
	report.MachineType = server.ServerType.Name
	report.RepoPath = repo.Root
	report.Workdir = workdir
	// A display slug can be shared by several leases (for example, static
	// slots on one host). Recovery must select the exact lease we ran.
	stopID := firstNonBlank(leaseID, ServerSlug(server))
	report.StopCommand = runStopCommand(cfg, stopID)
	report.IdleTimeout = cfg.IdleTimeout.String()
	report.Artifacts = artifacts
}

func writeDelegatedRunProof(path, templateName string, cfg Config, result RunResult, req RunRequest) (runArtifact, error) {
	template := cfg.ProofTemplates[strings.TrimSpace(templateName)]
	if req.Observation != nil {
		return writeRunProof(path, templateName, proofRenderInput{HistorySource: "local", RunID: req.RunID})
	}
	provider := firstNonBlank(result.Provider, cfg.Provider)
	leaseID := result.LeaseID
	slug := result.Slug
	command := strings.TrimSpace(result.CommandText)
	if command == "" {
		command = runCommandDisplay(req.Command, req.ShellMode)
	}
	logExcerpt := strings.TrimSpace(result.LogExcerpt)
	if logExcerpt == "" {
		logExcerpt = "(no console output captured)"
	}
	return writeRunProof(path, templateName, proofRenderInput{
		Template:    template,
		Provider:    provider,
		LeaseID:     leaseID,
		Slug:        slug,
		RunID:       delegatedRunID(req, result),
		Command:     command,
		LogExcerpt:  logExcerpt,
		ActionsURL:  result.ActionsURL,
		Artifacts:   result.Artifacts,
		Variables:   req.ProfileVariables,
		CommandMs:   result.Command.Milliseconds(),
		ExitCode:    result.ExitCode,
		GeneratedAt: time.Now(),
	})
}

func prepareDelegatedRunReceipt(path string, key ed25519.PrivateKey, cfg Config, result RunResult, req RunRequest) (preparedRunReceipt, error) {
	provider, leaseID := result.Provider, result.LeaseID
	if session := result.Session; session != nil {
		provider = firstNonBlank(provider, session.Provider)
		leaseID = firstNonBlank(leaseID, session.LeaseID)
	}
	provider = firstNonBlank(provider, cfg.Provider)
	if known, err := ProviderFor(provider); err == nil {
		provider = known.Spec().Name
	} else {
		provider = "unknown"
	}
	argv := runScriptRecordCommand(req.Script, req.Command)
	receipt := runReceiptInput{
		Provider: provider, Command: workloadCategory(argv), CommandSHA256: commandSHA256(argv),
		ExitCode: result.ExitCode, CommandMs: result.Command.Milliseconds(),
	}
	if IsCanonicalLeaseID(leaseID) {
		receipt.LeaseID = leaseID
	}
	if id := delegatedRunID(req, result); validArtifactEvidenceRunID(id) {
		receipt.RunID = id
	}
	return prepareRunReceipt(path, key, receipt)
}

func delegatedRunID(req RunRequest, result RunResult) string {
	if runID := strings.TrimSpace(req.RunID); runID != "" {
		return runID
	}
	if result.Session != nil {
		return strings.TrimSpace(result.Session.RunID)
	}
	return ""
}

func runCommandDisplay(command []string, shellMode bool) string {
	return runCommandDisplayWithLiteralArgs(command, shellMode, nil)
}

func runCommandDisplayWithLiteralArgs(command []string, shellMode bool, literalArgs map[int]bool) string {
	if shellMode || shouldUseShellWithLiteralArgs(command, literalArgs) {
		return runCommandShellStringWithLiteralArgs(command, shellMode, literalArgs)
	}
	return strings.Join(readableShellWords(command), " ")
}

func runCommandShellStringWithLiteralArgs(command []string, shellMode bool, literalArgs map[int]bool) string {
	if shellMode {
		return strings.Join(command, " ")
	}
	if len(command) == 1 && !literalArgs[0] {
		return command[0]
	}
	return shellScriptFromArgvWithLiteralArgs(command, literalArgs)
}

func runStopCommand(cfg Config, id string) string {
	routing := CommandRoutingFor(cfg, id, CommandRoutingStop)
	args := append([]string{"crabbox", "stop"}, routing.Args...)
	if strings.TrimSpace(id) != "" {
		args = append(args, "--id", id)
	}
	return routing.ShellCommand(args)
}

type runTimings struct {
	started               time.Time
	endToEndStartedAt     time.Time
	borrow                time.Duration
	lease                 time.Duration
	legacyLease           time.Duration
	leasePhase            string
	connect               time.Duration
	syncConnect           time.Duration
	bootstrap             time.Duration
	legacyBootstrap       time.Duration
	sync                  time.Duration
	command               time.Duration
	artifacts             time.Duration
	artifactTransferCount int
	artifactTransferBytes int64
	providerTiming        *runnerProviderTiming
	priorRunnerPhases     []RunnerPhase
	syncSteps             syncStepTimings
	preparation           runPreparationTimings
	commandPhases         []timingPhase
	syncSkipped           bool
	syncMode              string
	syncTransferFiles     int
	syncTransferBytes     int64
	syncSeedBytes         int64
	syncFallbackReason    string
	blockedStage          string
	resourceExhaustion    ResourceExhaustionReason
	failureEvidence       RunFailureEvidence
	retryLikely           string
}

// Preparation outside sync and command execution has its own runner phases.
type runPreparationTimings struct {
	seedCleanup    time.Duration
	syncInvalidate time.Duration
	actionsHydrate time.Duration
	runtimePrepare time.Duration
}

type syncStepTimings struct {
	sshReady             time.Duration
	mkdir                time.Duration
	manifest             time.Duration
	preflight            time.Duration
	reset                time.Duration
	fingerprintLocal     time.Duration
	fingerprintRemote    time.Duration
	gitSeed              time.Duration
	manifestWrite        time.Duration
	prune                time.Duration
	rsync                time.Duration
	tar                  time.Duration
	manifestApply        time.Duration
	sanity               time.Duration
	gitHydrate           time.Duration
	finalize             time.Duration
	gitHydrateSkipped    bool
	gitHydrateSkipReason string
	fingerprintWrite     time.Duration
}

func formatRunSummary(timings runTimings, total time.Duration, exitCode int) string {
	summary := fmt.Sprintf("run summary lease=%s bootstrap=%s sync=%s command=%s total=%s end_to_end=%s sync_skipped=%t exit=%d",
		legacyLeaseDuration(timings).Round(time.Millisecond),
		legacyBootstrapDuration(timings).Round(time.Millisecond),
		timings.sync.Round(time.Millisecond),
		timings.command.Round(time.Millisecond),
		total.Round(time.Millisecond),
		runEndToEndDuration(timings, total).Round(time.Millisecond),
		timings.syncSkipped,
		exitCode,
	)
	if breakdown := formatSyncStepTimings(timings.syncSteps); breakdown != "" {
		summary += " sync_steps=" + breakdown
	}
	if breakdown := formatCommandPhaseTimings(timings.commandPhases); breakdown != "" {
		summary += " command_phases=" + breakdown
	}
	summary += FormatFailureClassificationFields(FailureClassification{BlockedStage: timings.blockedStage, ResourceExhaustion: timings.resourceExhaustion, RetryLikely: timings.retryLikely})
	return summary
}

func runEndToEndDuration(timings runTimings, total time.Duration) time.Duration {
	if timings.started.IsZero() || timings.endToEndStartedAt.IsZero() {
		return total
	}
	prefix := timings.started.Sub(timings.endToEndStartedAt)
	if prefix < 0 {
		return total
	}
	return prefix + total
}

func formatSyncStepTimings(steps syncStepTimings) string {
	parts := make([]string, 0, 14)
	appendStep := func(name string, duration time.Duration) {
		if duration > 0 {
			parts = append(parts, fmt.Sprintf("%s:%s", name, duration.Round(time.Millisecond)))
		}
	}
	appendStep("ssh", steps.sshReady)
	appendStep("mkdir", steps.mkdir)
	appendStep("manifest", steps.manifest)
	appendStep("preflight", steps.preflight)
	appendStep("reset", steps.reset)
	appendStep("fingerprint", steps.fingerprintLocal)
	appendStep("fingerprint_remote", steps.fingerprintRemote)
	appendStep("git_seed", steps.gitSeed)
	appendStep("manifest_write", steps.manifestWrite)
	appendStep("prune", steps.prune)
	appendStep("rsync", steps.rsync)
	appendStep("tar", steps.tar)
	appendStep("manifest_apply", steps.manifestApply)
	appendStep("sanity", steps.sanity)
	if steps.gitHydrateSkipped {
		parts = append(parts, "git_hydrate:skipped_"+strings.ReplaceAll(steps.gitHydrateSkipReason, " ", "_"))
	} else {
		appendStep("git_hydrate", steps.gitHydrate)
	}
	appendStep("finalize", steps.finalize)
	appendStep("fingerprint_write", steps.fingerprintWrite)
	return strings.Join(parts, ",")
}

func shouldPruneRemoteSync(deleteEnabled, fullResync bool) bool {
	return deleteEnabled || fullResync
}

func shouldSeedRemotePruneManifest(hydratedByActions, fullResync bool) bool {
	return hydratedByActions || fullResync
}

func allowRemoteSyncMassDeletions(cfg Config, hydratedByActions bool) bool {
	return hydratedByActions || len(syncIncludes(cfg)) > 0 || os.Getenv("CRABBOX_ALLOW_MASS_DELETIONS") == "1"
}

func commandNeedsHydrationHint(command []string, shellMode bool) bool {
	return len(commandRuntimePreflightTools(command, shellMode)) > 0
}

func shouldAutoHydrateActions(cfg Config, noHydrate, noSync bool, freshPR FreshPRSpec, syncOnly bool) bool {
	return strings.TrimSpace(cfg.Actions.Workflow) != "" && !noHydrate && !noSync && freshPR.Empty() && !syncOnly
}

func delegatedRunNeedsLocalWorkspaceSync(spec ProviderSpec, req RunRequest) bool {
	return spec.Features.Has(FeatureArchiveSync) && !req.NoSync && req.FreshPR.Empty()
}

func validateDelegatedRunRouting(spec ProviderSpec, req RunRequest, readyPool string, hasArtifactSchemas, profileDoctor bool) error {
	if strings.TrimSpace(readyPool) != "" {
		return Exit(2, "--pool requires a brokered SSH lease provider")
	}
	if hasArtifactSchemas {
		return Exit(2, "--require-artifact-schema is not supported for provider=%s yet; use an SSH-backed provider", spec.Name)
	}
	if profileDoctor {
		return Exit(2, "%s delegates run execution; profile doctor is not supported", spec.Name)
	}
	return RejectDelegatedSyncOptionsForSpec(spec, req)
}

func validateProviderRun(provider Provider, req RunRequest, readyPool string, hasArtifactSchemas, profileDoctor bool) error {
	sshScriptRun, err := selectSSHScriptRun(provider.Spec(), req)
	if err != nil {
		return err
	}
	if validator, ok := provider.(RunOptionsValidator); ok {
		if err := validator.ValidateRunOptions(req); err != nil {
			return err
		}
	}
	if spec := provider.Spec(); spec.Kind == ProviderKindDelegatedRun && !sshScriptRun {
		return validateDelegatedRunRouting(spec, req, readyPool, hasArtifactSchemas, profileDoctor)
	}
	return nil
}

func selectSSHScriptRun(spec ProviderSpec, req RunRequest) (bool, error) {
	if !spec.Features.Has(FeatureSSHScriptRun) || (!req.ScriptRequested && req.Script == nil) {
		return false, nil
	}
	if !spec.Features.Has(FeatureSSH) || spec.Features.Has(FeatureModuleRun) {
		return false, Exit(2, "provider=%s SSH script execution requires SSH support and cannot execute modules", spec.Name)
	}
	return true, nil
}

func rawJSRuntimeHydrateSuggestion(cfg Config, target SSHTarget, leaseID string, acquired, keep, keepOnFailure bool) string {
	if strings.TrimSpace(cfg.Actions.Workflow) == "" {
		return ""
	}
	if !acquired || keep || keepOnFailure {
		return hydrateCommandSuggestion(cfg, target, leaseID, supportsGitHubActionsRunnerTarget(target))
	}
	return "rerun with --keep and then hydrate the kept lease"
}

func commandRuntimePreflightTools(command []string, shellMode bool) []string {
	words := commandWords(command, shellMode)
	if shellWordsContainFailureFallback(words) {
		return nil
	}
	var tools []string
	for len(words) > 0 {
		segment, rest := nextShellCommandSegment(words)
		tool, skip := commandSegmentRuntimePreflightTool(segment)
		if skip {
			if len(tools) == 0 {
				return nil
			}
			return tools
		}
		if tool != "" {
			tools = appendUniqueStrings(tools, tool)
		}
		words = rest
	}
	return tools
}

func commandSegmentRuntimePreflightTool(words []string) (tool string, skip bool) {
	var customPath bool
	words, customPath = stripCommandEnvPrefixes(words)
	if customPath {
		return "", true
	}
	words = stripSudoCommandPrefix(words)
	words, customPath = stripCommandEnvPrefixes(words)
	if customPath {
		return "", true
	}
	if len(words) == 0 {
		return "", false
	}
	first := cleanCommandWord(words[0])
	if strings.Contains(first, "/") && !strings.HasPrefix(first, "/") {
		return "", true
	}
	base := commandBase(first)
	if commandRunsForeignShell(base) {
		return "", true
	}
	if commandSegmentSetsPath(base, words[1:]) {
		return "", true
	}
	if commandSegmentSetsUpJSRuntime(base, words[1:]) {
		return "", true
	}
	switch base {
	case "pnpm", "npm", "npx", "corepack", "yarn", "bun":
		return first, false
	case "node":
		return first, false
	}
	if commandMayInstallRuntime(base) {
		return "", true
	}
	return "", false
}

func commandRunsForeignShell(base string) bool {
	switch strings.ToLower(base) {
	case "powershell", "powershell.exe", "pwsh", "pwsh.exe":
		return true
	}
	return false
}

func runEnvProvidesPath(env map[string]string, target SSHTarget) bool {
	for key := range env {
		if key == "PATH" || isWindowsNativeTarget(target) && strings.EqualFold(key, "PATH") {
			return true
		}
	}
	return false
}

func stripCommandEnvPrefixes(words []string) ([]string, bool) {
	for len(words) > 0 && commandBase(cleanCommandWord(words[0])) == "env" {
		var customPath bool
		words, customPath = stripEnvCommandPrefix(words[1:])
		if customPath {
			return nil, true
		}
	}
	for len(words) > 0 && shellAssignmentWord(words[0]) {
		if shellAssignmentKey(words[0]) == "PATH" {
			return nil, true
		}
		words = words[1:]
	}
	return words, false
}

func commandSegmentSetsPath(base string, args []string) bool {
	if base != "export" {
		return false
	}
	for _, arg := range args {
		if shellAssignmentWord(cleanCommandWord(arg)) && shellAssignmentKey(cleanCommandWord(arg)) == "PATH" {
			return true
		}
	}
	return false
}

func commandSegmentSetsUpJSRuntime(base string, args []string) bool {
	switch base {
	case "corepack":
		return len(args) > 0 && (cleanCommandWord(args[0]) == "enable" || cleanCommandWord(args[0]) == "prepare")
	case "npm":
		if len(args) == 0 {
			return false
		}
		action := cleanCommandWord(args[0])
		if action != "install" && action != "i" && action != "add" {
			return false
		}
		for _, arg := range args[1:] {
			arg = cleanCommandWord(arg)
			if arg == "-g" || arg == "--global" || strings.HasPrefix(arg, "--location=global") {
				return true
			}
		}
	case "yarn":
		return len(args) >= 2 && cleanCommandWord(args[0]) == "global" && cleanCommandWord(args[1]) == "add"
	}
	return false
}

func stripSudoCommandPrefix(words []string) []string {
	if len(words) == 0 || commandBase(cleanCommandWord(words[0])) != "sudo" {
		return words
	}
	words = words[1:]
	for len(words) > 0 {
		word := cleanCommandWord(words[0])
		if word == "--" {
			return words[1:]
		}
		if word == "-E" || word == "-n" || word == "-S" || word == "-H" || word == "-k" || word == "-v" {
			words = words[1:]
			continue
		}
		if word == "-u" || word == "-g" || word == "-C" || word == "-p" || word == "-h" {
			if len(words) < 2 {
				return nil
			}
			words = words[2:]
			continue
		}
		if strings.HasPrefix(word, "-u") || strings.HasPrefix(word, "-g") || strings.HasPrefix(word, "-C") || strings.HasPrefix(word, "-p") || strings.HasPrefix(word, "-h") {
			words = words[1:]
			continue
		}
		if strings.HasPrefix(word, "-") {
			return nil
		}
		return words
	}
	return nil
}

func nextShellCommandSegment(words []string) ([]string, []string) {
	for i, word := range words {
		if isShellCommandSeparator(word) {
			return words[:i], words[i+1:]
		}
	}
	return words, nil
}

func isShellCommandSeparator(word string) bool {
	switch strings.TrimSpace(word) {
	case "&&", ";", "|":
		return true
	default:
		return false
	}
}

func commandMayInstallRuntime(base string) bool {
	switch base {
	case "apt", "apt-get", "apk", "brew", "dnf", "yum", "curl", "wget", "mise", "asdf", "volta", "nvm", "source", ".", "bash", "sh", "zsh":
		return true
	default:
		return false
	}
}

func shellWordsContainFailureFallback(words []string) bool {
	for _, word := range words {
		if strings.TrimSpace(word) == "||" {
			return true
		}
	}
	return false
}

func stripEnvCommandPrefix(words []string) ([]string, bool) {
	for len(words) > 0 {
		word := cleanCommandWord(words[0])
		if shellAssignmentWord(word) {
			if shellAssignmentKey(word) == "PATH" {
				return nil, true
			}
			words = words[1:]
			continue
		}
		if word == "--" {
			return words[1:], false
		}
		if word == "-u" || word == "--unset" || word == "-C" || word == "--chdir" {
			if len(words) < 2 {
				return nil, false
			}
			words = words[2:]
			continue
		}
		if word == "-S" || word == "--split-string" {
			return nil, false
		}
		if strings.HasPrefix(word, "--unset=") || strings.HasPrefix(word, "--chdir=") {
			words = words[1:]
			continue
		}
		if word == "-i" || word == "-" || word == "--ignore-environment" || word == "-0" || word == "--null" {
			words = words[1:]
			continue
		}
		if strings.HasPrefix(word, "-") {
			return nil, false
		}
		return words, false
	}
	return nil, false
}

func commandWords(command []string, shellMode bool) []string {
	if len(command) == 0 {
		return nil
	}
	if shellMode || len(command) == 1 {
		return shellCommandWords(strings.Join(command, " "))
	}
	return append([]string(nil), command...)
}

func shellCommandWords(value string) []string {
	var words []string
	var current strings.Builder
	var quote rune
	flush := func() {
		if current.Len() == 0 {
			return
		}
		words = append(words, current.String())
		current.Reset()
	}
	for i, r := range value {
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			current.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			flush()
			continue
		}
		if i > 0 && ((value[i-1] == '&' && r == '&') || (value[i-1] == '|' && r == '|')) {
			continue
		}
		if r == ';' || r == '|' {
			flush()
			if r == '|' && i+1 < len(value) && value[i+1] == '|' {
				words = append(words, "||")
				continue
			}
			words = append(words, string(r))
			continue
		}
		if r == '&' && i+1 < len(value) && value[i+1] == '&' {
			flush()
			words = append(words, "&&")
			continue
		}
		current.WriteRune(r)
	}
	flush()
	return words
}

func shellAssignmentWord(word string) bool {
	if strings.HasPrefix(word, "-") {
		return false
	}
	idx := strings.Index(word, "=")
	if idx <= 0 {
		return false
	}
	name := word[:idx]
	for i, r := range name {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func shellAssignmentKey(word string) string {
	key, _, _ := strings.Cut(word, "=")
	return key
}

func cleanCommandWord(word string) string {
	word = strings.TrimSpace(word)
	return strings.Trim(word, "'\";|&()")
}

func commandBase(word string) string {
	if idx := strings.LastIndex(word, "/"); idx >= 0 {
		word = word[idx+1:]
	}
	return word
}

func gitHydrateBaseSHA(repo Repo, baseRef string) string {
	if baseRef == "" {
		return ""
	}
	if sha := gitOutput(repo.Root, "rev-parse", "--verify", "refs/remotes/origin/"+baseRef+"^{commit}"); sha != "" {
		return sha
	}
	return gitOutput(repo.Root, "rev-parse", "--verify", baseRef+"^{commit}")
}

func shouldUseShellWithLiteralArgs(command []string, literalArgs map[int]bool) bool {
	if len(command) == 1 {
		if literalArgs[0] {
			return false
		}
		return strings.ContainsAny(command[0], " \t\r\n&|;<>*$`()")
	}
	if !literalArgs[0] && len(command) > 1 && IsShellEnvAssignment(command[0]) {
		return true
	}
	for idx, word := range command {
		if literalArgs[idx] {
			continue
		}
		if isShellControlOperator(word) {
			return true
		}
	}
	return false
}

func shellScriptFromArgvWithLiteralArgs(command []string, literalArgs map[int]bool) string {
	parts := make([]string, 0, len(command))
	seenCommand := false
	for idx, word := range command {
		if !literalArgs[idx] && isShellControlOperator(word) {
			parts = append(parts, word)
			if resetsShellCommandPosition(word) {
				seenCommand = false
			}
			continue
		}
		if !literalArgs[idx] && !seenCommand && IsShellEnvAssignment(word) {
			key, value, _ := strings.Cut(word, "=")
			parts = append(parts, key+"="+shellQuote(value))
			continue
		}
		seenCommand = true
		parts = append(parts, shellQuote(word))
	}
	return strings.Join(parts, " ")
}

func validateCoordinatorLeaseCapabilities(cfg Config, lease CoordinatorLease) error {
	if cfg.Desktop && !lease.Desktop {
		return Exit(5, "coordinator did not provision desktop=true for lease %s; deploy the coordinator with desktop/VNC support", blank(lease.ID, "-"))
	}
	if cfg.Desktop {
		requestedDesktopEnv := normalizedDesktopEnv(cfg.DesktopEnv)
		if requestedDesktopEnv != desktopEnvXFCE && normalizedDesktopEnv(lease.DesktopEnv) != requestedDesktopEnv {
			return Exit(5, "coordinator did not provision desktopEnv=%s for lease %s; deploy the coordinator with desktop environment support", requestedDesktopEnv, blank(lease.ID, "-"))
		}
	}
	if cfg.Browser && !lease.Browser {
		return Exit(5, "coordinator did not provision browser=true for lease %s; deploy the coordinator with browser support", blank(lease.ID, "-"))
	}
	if cfg.Code && !lease.Code {
		return Exit(5, "coordinator did not provision code=true for lease %s; deploy the coordinator with web code support", blank(lease.ID, "-"))
	}
	if cfg.Tailscale.Enabled && (lease.Tailscale == nil || !lease.Tailscale.Enabled) {
		return Exit(5, "coordinator did not provision tailscale=true for lease %s; deploy the coordinator with Tailscale support", blank(lease.ID, "-"))
	}
	return nil
}

func applyResolvedServerConfig(cfg *Config, server Server) {
	workRoot := server.Labels["work_root"]
	if server.Provider != "" {
		cfg.Provider = server.Provider
	}
	if server.ServerType.Name != "" {
		cfg.ServerType = server.ServerType.Name
	}
	if targetOS := strings.TrimSpace(server.Labels["target"]); targetOS != "" {
		cfg.TargetOS = targetOS
	}
	if windowsMode := strings.TrimSpace(server.Labels["windows_mode"]); windowsMode != "" {
		cfg.WindowsMode = windowsMode
	} else if cfg.TargetOS != targetWindows {
		cfg.WindowsMode = ""
	}
	normalizeTargetConfig(cfg)
	if workRoot != "" {
		cfg.WorkRoot = workRoot
	}
	if cfg.Provider == "local-container" || server.Provider == "local-container" {
		if workRoot != "" {
			cfg.LocalContainer.WorkRoot = workRoot
		}
		if labelBool(server.Labels["docker_socket"]) {
			cfg.LocalContainer.DockerSocket = true
		}
	}
}

func coordinatorFallbackSummary(lease CoordinatorLease) string {
	if lease.RequestedServerType == "" {
		return ""
	}
	if lease.RequestedServerType == lease.ServerType && len(lease.ProvisioningAttempts) == 0 {
		return ""
	}
	attempts := make([]string, 0, len(lease.ProvisioningAttempts))
	for _, attempt := range lease.ProvisioningAttempts {
		label := attempt.ServerType
		if attempt.Region != "" {
			label = attempt.Region + "/" + label
		}
		if attempt.Market != "" && attempt.Market != "spot" {
			label = attempt.Market + "/" + label
		}
		if attempt.Category != "" {
			label += ":" + attempt.Category
		}
		attempts = append(attempts, label)
	}
	return fmt.Sprintf("requested_type=%s actual_type=%s attempts=%s", lease.RequestedServerType, lease.ServerType, blank(strings.Join(attempts, ","), "-"))
}

func coordinatorCapacityHintLines(lease CoordinatorLease) []string {
	lines := make([]string, 0, len(lease.CapacityHints))
	for _, hint := range lease.CapacityHints {
		if hint.Code == "" && hint.Message == "" {
			continue
		}
		line := hint.Code
		if hint.Message != "" {
			if line != "" {
				line += ": "
			}
			line += hint.Message
		}
		if hint.Action != "" {
			line += " action=" + hint.Action
		}
		lines = append(lines, line)
	}
	return lines
}

func acquireAttempts(bool) int {
	return 2
}

func AcquireAttempts(keep bool) int {
	return acquireAttempts(keep)
}

func isBootstrapWaitError(err error) bool {
	var exitErr ExitError
	return AsExitError(err, &exitErr) &&
		exitErr.Code == 5 &&
		(strings.Contains(exitErr.Message, "timed out waiting for SSH") ||
			strings.Contains(exitErr.Message, "timed out waiting for XCP-ng guest IPv4") ||
			errors.Is(err, errParallelsGuestLinkLocalOnly))
}

func IsBootstrapWaitError(err error) bool {
	return isBootstrapWaitError(err)
}

// releaseReplacementLease finishes the previous lease before a replacement can
// inherit its mutable run state. Unconfirmed releases retain diagnostic state.
func releaseReplacementLease(parent context.Context, owner **workspaceOwner, resolved *bool, backend SSHLeaseBackend, release func(context.Context) (ReleaseLeaseOutcome, error)) error {
	if *owner != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), (*owner).quiesceTimeout())
		err := (*owner).QuiesceForLeaseRelease(ctx)
		cancel()
		if err != nil {
			return err
		}
	}
	outcome, err := release(context.WithoutCancel(parent))
	policy, hasPolicy := backend.(ReleaseLeaseWorkspacePolicy)
	preserves := hasPolicy && policy.PreservesSSHWorkspaceAfterRelease()
	if !outcome.Terminal && (err != nil || !preserves) {
		if err == nil {
			err = errors.New("previous lease release did not confirm a terminal or preserved workspace")
		}
		return err
	}
	*resolved = false
	if !preserves {
		*owner = nil
	} else if err == nil && *owner != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), (*owner).quiesceTimeout())
		err = (*owner).Close(ctx)
		cancel()
		if err == nil {
			*owner = nil
		}
	}
	return err
}

func shouldReplaceLeaseAfterBeforeCommandSSHFailure(err error, acquired, useCoordinator, explicitLeaseID, keep, keepOnFailure, noSync, syncOnly bool, stopAfter, requestedSlug string) bool {
	if !isBootstrapWaitError(err) ||
		!acquired ||
		!useCoordinator ||
		explicitLeaseID ||
		noSync ||
		syncOnly ||
		strings.TrimSpace(requestedSlug) != "" {
		return false
	}
	return shouldReleaseRunLease(acquired, keep, keepOnFailure, stopAfter, err)
}

func releaseCoordinatorLeaseResult(ctx context.Context, coord *CoordinatorClient, leaseID, expectedProvider string) (CoordinatorLease, error) {
	return releaseCoordinatorLeaseMutation(ctx, leaseID, expectedProvider, func(releaseCtx context.Context) (CoordinatorLease, error) {
		return coord.ReleaseLeaseForProvider(releaseCtx, leaseID, true, expectedProvider)
	})
}

var coordinatorReleaseBackoff = func(attempt int) time.Duration {
	return time.Duration(attempt*2) * time.Second
}

func releaseCoordinatorLeaseMutation(
	ctx context.Context,
	leaseID, expectedProvider string,
	release func(context.Context) (CoordinatorLease, error),
) (CoordinatorLease, error) {
	if err := closeServeRelayControls(ctx, leaseID); err != nil {
		return CoordinatorLease{}, err
	}
	var lastLease CoordinatorLease
	var lastErr error
	for attempt := 1; attempt <= 5; attempt++ {
		releaseCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		lease, err := release(releaseCtx)
		cancel()
		lastLease = lease
		if err == nil {
			if err := validateCoordinatorProviderIdentity(expectedProvider, leaseID, lease.Provider, true); err != nil {
				return lease, err
			}
			return lease, nil
		}
		lastErr = err
		if attempt == 5 {
			break
		}
		if err := sleepContext(ctx, coordinatorReleaseBackoff(attempt)); err != nil {
			return lastLease, err
		}
	}
	return lastLease, lastErr
}

var coordinatorReleaseCompletionTimeout = 5 * time.Minute

var coordinatorReleaseObservationCadence = func(int) time.Duration {
	return 2 * time.Second
}

func observeCoordinatorReleaseCompletion(
	ctx context.Context,
	coord *CoordinatorClient,
	lease CoordinatorLease,
	leaseID, expectedProvider string,
	reconcile func(context.Context) (CoordinatorLease, error),
) (CoordinatorLease, error) {
	timeout := coordinatorReleaseCompletionTimeout
	observeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	observeCtx = withCoordinatorPollReads(observeCtx)
	// Expiry owns cleanup without first changing active to released. Pin its
	// resource and claim while observing; a replacement is not our completion.
	expiry := lease.State == "active" && coordinatorReleaseCleanupPending(lease) || lease.State == "expired"
	expiryLease := lease
	for observation := 1; ; observation++ {
		if expiry {
			if err := validateCoordinatorProviderIdentity(expectedProvider, leaseID, lease.Provider, false); err != nil {
				return lease, err
			}
			if lease.ID != leaseID || lease.CloudID != expiryLease.CloudID || lease.ServerID != expiryLease.ServerID ||
				lease.CreatedAt != expiryLease.CreatedAt ||
				lease.CleanupStartedAt != "" && lease.CleanupStartedAt != expiryLease.CleanupStartedAt {
				return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, "changed lease, resource, or cleanup claim during observation")
			}
		}
		if retainedCoordinatorRelease(lease) || coordinatorProviderReleaseConfirmed(lease) {
			return lease, nil
		}
		if coordinatorExpiryCleanupCompleted(lease) && reconcile != nil {
			// The supported release endpoint recognizes completed expiry cleanup
			// idempotently. It must confirm a released record before local cleanup.
			released, err := reconcile(observeCtx)
			if err != nil {
				return lease, errors.Join(coordinatorReleaseObservationError(leaseID, expectedProvider, "completed expiry cleanup but release reconciliation failed"), err)
			}
			if err := validateCoordinatorProviderIdentity(expectedProvider, leaseID, released.Provider, false); err != nil {
				return lease, err
			}
			if released.ID != leaseID || released.CloudID != lease.CloudID || released.ServerID != lease.ServerID ||
				released.CreatedAt != lease.CreatedAt || !coordinatorProviderReleaseConfirmed(released) {
				return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, "did not confirm the same completed expiry cleanup after reconciliation")
			}
			return released, nil
		}
		if coordinatorReleaseCleanupFailed(lease) {
			if lease.CleanupStatus == "blocked" {
				if lease.CleanupError != "" && lease.DeferredCleanupBlocked == nil {
					return lease, Exit(5, "coordinator accepted release for %s, but automatic retries stopped; local claim and SSH artifacts were preserved; coordinator reported: %s", leaseID, lease.CleanupError)
				}
				resource := blank(lease.CloudID, leaseID)
				if lease.DeferredCleanupBlocked != nil {
					resource = lease.DeferredCleanupBlocked.Name
				}
				return lease, Exit(5, "coordinator accepted release for %s, but automatic retries stopped; local claim and SSH artifacts were preserved; inspect resource %s, delete or restore it, then run crabbox stop --provider %s --id %s again; coordinator reported: %s", leaseID, resource, expectedProvider, leaseID, blank(lease.CleanupError, "-"))
			}
			state := "reported a cleanup failure or scheduled retry"
			if lease.CleanupRetryAt != "" {
				state += "; the coordinator will retry cleanup automatically"
			}
			return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, state)
		}
		if !coordinatorReleaseCleanupPending(lease) {
			return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, "returned an unexpected non-final state")
		}
		if timeout <= 0 {
			return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, "is still pending")
		}
		if err := sleepContext(observeCtx, coordinatorReleaseObservationCadence(observation)); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return lease, errors.Join(cause, coordinatorReleaseObservationError(leaseID, expectedProvider, "observation was canceled"))
			}
			return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, fmt.Sprintf("is still pending after %s", timeout))
		}
		observed, err := coord.GetLease(observeCtx, leaseID)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return lease, errors.Join(cause, coordinatorReleaseObservationError(leaseID, expectedProvider, "observation was canceled"))
			}
			if errors.Is(observeCtx.Err(), context.DeadlineExceeded) {
				return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, fmt.Sprintf("is still pending after %s", timeout))
			}
			if isCoordinatorNotFoundError(err) {
				return lease, coordinatorReleaseObservationError(leaseID, expectedProvider, "could not be confirmed because the accepted lease record is no longer available")
			}
			return lease, errors.Join(coordinatorReleaseObservationError(leaseID, expectedProvider, "could not be observed"), err)
		}
		if err := validateCoordinatorProviderIdentity(expectedProvider, leaseID, observed.Provider, false); err != nil {
			return lease, err
		}
		lease = observed
	}
}

func retainedCoordinatorRelease(lease CoordinatorLease) bool {
	return lease.ReleaseDeletesServer != nil && !*lease.ReleaseDeletesServer &&
		(lease.CleanupStatus == "" || lease.CleanupStatus == "retained" && lease.State == "released")
}

func coordinatorReleaseCleanupFailed(lease CoordinatorLease) bool {
	if lease.CleanupStatus != "" {
		return lease.CleanupStatus != "pending" && lease.CleanupStatus != "complete" && lease.CleanupStatus != "retained"
	}
	// Active expiry retries have no cleanupStatus. Their current claim, like a
	// released record's pending status, supersedes the prior attempt's diagnostics.
	if lease.State == "active" && coordinatorReleaseCleanupPending(lease) {
		return false
	}
	// Older brokers do not distinguish pending creation from cleanup failure.
	return lease.CleanupError != "" || lease.CleanupRetryAt != ""
}

func coordinatorReleaseCleanupPending(lease CoordinatorLease) bool {
	_, claimErr := time.Parse(time.RFC3339, lease.CleanupStartedAt)
	return (lease.State == "released" || lease.State == "active" && claimErr == nil) &&
		(lease.ReleaseDeletesServer == nil || *lease.ReleaseDeletesServer) &&
		(lease.CleanupStatus == "pending" || lease.CleanupStatus == "" && lease.CleanupStartedAt != "")
}

func coordinatorReleaseObservationError(leaseID, expectedProvider, state string) error {
	return Exit(5, "coordinator accepted release for %s, but remote cleanup %s; local claim and SSH artifacts were preserved; check crabbox status --provider %s --id %s --json, then retry crabbox stop after coordinator cleanup advances", leaseID, state, expectedProvider, leaseID)
}

func coordinatorProviderReleaseConfirmed(lease CoordinatorLease) bool {
	return lease.State == "released" && lease.CleanupStatus == "complete" && coordinatorProviderCleanupConfirmed(lease)
}

func coordinatorExpiryCleanupCompleted(lease CoordinatorLease) bool {
	return lease.State == "expired" &&
		(lease.CleanupStatus == "" || lease.CleanupStatus == "complete") &&
		coordinatorProviderCleanupConfirmed(lease)
}

func coordinatorProviderCleanupConfirmed(lease CoordinatorLease) bool {
	_, completionErr := time.Parse(time.RFC3339, lease.CleanupCompletedAt)
	return completionErr == nil &&
		lease.Host == "" &&
		lease.Tailscale == nil &&
		lease.SSHHostKey == "" &&
		lease.ProviderAccessExpiresAt == "" &&
		lease.CleanupStartedAt == "" &&
		lease.CleanupClaimExpiresAt == "" &&
		lease.CleanupFailedAt == "" &&
		lease.CleanupAttempts == 0 &&
		lease.CleanupError == "" &&
		lease.CleanupRetryAt == "" &&
		lease.CleanupRefusedSince == "" &&
		lease.CleanupBlockedAt == "" &&
		lease.DeferredCleanupBlocked == nil &&
		!lease.ProviderKeyCleanupPending &&
		lease.ProviderKeyCleanupID == "" &&
		lease.ProvisioningRequestStartedAt == "" &&
		lease.ProvisioningPhase == "" &&
		(lease.ProvisioningResourceMayExist == nil || !*lease.ProvisioningResourceMayExist) &&
		(lease.ProvisioningFailureRetryable == nil || !*lease.ProvisioningFailureRetryable) &&
		(lease.ReleaseDeletesServer == nil || *lease.ReleaseDeletesServer)
}

func cleanupReleasedCoordinatorLeaseArtifacts(ctx context.Context, stderr io.Writer, leaseID string) error {
	if err := removeStoredTestboxConnectionArtifacts(ctx, leaseID); err != nil {
		err = fmt.Errorf("lease %s remote deletion is confirmed; local SSH artifact cleanup failed: %w; retry crabbox stop to finish local cleanup", leaseID, err)
		fmt.Fprintf(stderr, "warning: %v\n", err)
		return err
	}
	return nil
}

func leaseReleaseFailureReason(err error, terminal bool) string {
	var response CoordinatorHTTPError
	switch {
	case terminal:
		return "local_cleanup"
	case errors.Is(err, os.ErrPermission):
		return "release_permission"
	case errors.Is(err, ErrReleaseLeaseOwnershipChanged):
		return "release_owner_changed"
	case errors.Is(err, context.DeadlineExceeded):
		return "release_timeout"
	case errors.Is(err, context.Canceled):
		return "release_canceled"
	case errors.As(err, &response) && response.StatusCode >= 400 && response.StatusCode <= 599:
		return fmt.Sprintf("release_http_%d", response.StatusCode)
	default:
		return "release"
	}
}

const asyncReleaseReason = "release accepted; cleanup continues automatically"

type leaseCleanupResult struct {
	Attempted bool
	Stopped   bool
	Err       error
	Duration  time.Duration
}

func (result leaseCleanupResult) apply(report *timingReport) {
	if report == nil {
		return
	}
	if result.Duration > 0 {
		report.RunnerPhases = append(report.RunnerPhases, RunnerPhase{
			Name:     "cleanup",
			Ms:       result.Duration.Milliseconds(),
			Provider: report.Provider,
			LeaseID:  report.LeaseID,
			Slug:     report.Slug,
		})
	}
	if result.Attempted {
		stopped := result.Stopped
		report.LeaseStopped = &stopped
		if result.Err != nil {
			report.LeaseStopErr = result.Err.Error()
		}
	}
}

func (a App) releaseBackendLeaseBestEffort(ctx context.Context, backend SSHLeaseBackend, cfg Config, lease LeaseTarget) error {
	_, err := a.releaseBackendLeaseWithOutcomeBestEffort(ctx, backend, cfg, lease)
	return err
}

func (a App) releaseBackendLeaseWithOutcomeBestEffort(ctx context.Context, backend SSHLeaseBackend, cfg Config, lease LeaseTarget) (ReleaseLeaseOutcome, error) {
	connectionCleanupSafe := releaseLeaseConnectionCleanupSafe(backend)
	if refresher, ok := backend.(ReleaseLeaseTargetRefresher); ok {
		refreshed, err := refresher.RefreshReleaseLeaseTarget(ctx, lease)
		if err != nil {
			if errors.Is(err, ErrReleaseLeaseOwnershipChanged) {
				return ReleaseLeaseOutcome{}, err
			}
			fmt.Fprintf(a.Stderr, "warning: could not refresh lease %s before cleanup: %v; attempting release with acquired target\n", lease.LeaseID, err)
		} else {
			if refreshed.SSH.Host == "" {
				refreshed.SSH = lease.SSH
			}
			if refreshed.Coordinator == nil {
				refreshed.Coordinator = lease.Coordinator
			}
			lease = refreshed
		}
	}
	if connectionCleanupSafe {
		a.cleanupReleaseLeaseRemoteConnectionsBestEffort(ctx, backend, cfg, lease)
		a.cleanupBackendLeaseLocalConnectionsBestEffort(ctx, lease.LeaseID)
	}
	outcome, err := a.releaseBackendLease(ctx, backend, cfg, lease)
	if err != nil {
		return outcome, err
	}
	if !connectionCleanupSafe {
		a.cleanupBackendLeaseLocalConnectionsBestEffort(ctx, lease.LeaseID)
	}
	return outcome, nil
}

func releaseLeaseConnectionCleanupSafe(backend SSHLeaseBackend) bool {
	policy, ok := backend.(ReleaseLeaseConnectionCleanupPolicy)
	return !ok || policy.ReleaseLeaseConnectionCleanupSafe()
}

func (a App) cleanupBackendLeaseLocalConnectionsBestEffort(ctx context.Context, leaseIDs ...string) {
	seen := map[string]bool{}
	for _, leaseID := range leaseIDs {
		leaseID = strings.TrimSpace(leaseID)
		if leaseID == "" || seen[leaseID] {
			continue
		}
		seen[leaseID] = true
		if _, err := a.stopEgressHostDaemon(ctx, leaseID); err != nil {
			fmt.Fprintf(a.Stderr, "warning: egress host daemon cleanup failed for %s: %v\n", leaseID, err)
		}
	}
}

func (a App) cleanupReleaseLeaseRemoteConnectionsBestEffort(ctx context.Context, backend SSHLeaseBackend, cfg Config, lease LeaseTarget) {
	if lease.SSH.Host == "" {
		return
	}
	// Release-only resolution must not require local keys. Bind them only for
	// optional guest cleanup, inside the provider's guard when it requires one.
	if backendCoordinator(backend) == nil {
		if rebinder, ok := backend.(ResolvedLeaseTargetRebinder); ok {
			if err := rebinder.RebindResolvedLeaseTarget(&lease, lease.LeaseID); err != nil {
				fmt.Fprintf(a.Stderr, "warning: could not prepare guest SSH before release for %s: %v\n", lease.LeaseID, err)
				return
			}
		}
	}
	applyResolvedLeaseConfig(&cfg, lease.Server, &lease.SSH)
	a.cleanupBackendLeaseRemoteConnectionsBestEffort(ctx, lease)
}

const remoteConnectionCleanupTimeout = 35 * time.Second
const remoteConnectionCleanupReserve = 5 * time.Second

func (a App) cleanupBackendLeaseRemoteConnectionsBestEffort(ctx context.Context, lease LeaseTarget) {
	// Signal-only CLI callers have no deadline. Bound the whole optional chain,
	// retaining a window for each later hygiene step before provider release.
	cleanupCtx, cancel := context.WithTimeout(ctx, remoteConnectionCleanupTimeout)
	defer cancel()
	deadline, _ := cleanupCtx.Deadline()
	hydrationCtx, hydrationCancel := context.WithDeadline(cleanupCtx, deadline.Add(-2*remoteConnectionCleanupReserve))
	hydrationErr := a.stopActionsHydration(hydrationCtx, lease.SSH, lease.LeaseID)
	hydrationCancel()
	egressCtx, egressCancel := context.WithDeadline(cleanupCtx, deadline.Add(-remoteConnectionCleanupReserve))
	egressErr := cleanupMediatedEgressRemote(egressCtx, lease)
	egressCancel()
	if egressErr != nil && errors.Is(hydrationErr, egressErr) {
		fmt.Fprintf(a.Stderr, "warning: guest cleanup failed for %s (Actions stop marker and egress client): %v. Continuing with release.\n", lease.LeaseID, hydrationErr)
	} else {
		if hydrationErr != nil {
			fmt.Fprintf(a.Stderr, "warning: could not stop GitHub Actions hydration for %s: %v\n", lease.LeaseID, hydrationErr)
		}
		if egressErr != nil {
			fmt.Fprintf(a.Stderr, "warning: egress remote client cleanup failed for %s: %v\n", lease.LeaseID, egressErr)
		}
	}
	a.logoutRemoteTailscaleBestEffort(cleanupCtx, lease)
}

func (a App) releaseBackendLease(ctx context.Context, backend SSHLeaseBackend, cfg Config, lease LeaseTarget) (ReleaseLeaseOutcome, error) {
	fmt.Fprintf(a.Stderr, "releasing %s server=%s\n", lease.LeaseID, lease.Server.DisplayID())
	request := ReleaseLeaseRequest{Lease: lease, Force: true, DeferProviderCleanupObservation: true}
	if !releaseLeaseConnectionCleanupSafe(backend) {
		request.GuardedRemoteCleanup = func(ctx context.Context, lease LeaseTarget) {
			a.cleanupReleaseLeaseRemoteConnectionsBestEffort(ctx, backend, cfg, lease)
		}
	}
	var outcome ReleaseLeaseOutcome
	var err error
	if reporter, ok := backend.(ReleaseLeaseOutcomeBackend); ok {
		outcome, err = reporter.ReleaseLeaseWithOutcome(ctx, request)
	} else {
		err = backend.ReleaseLease(ctx, request)
		outcome.Terminal = err == nil
	}
	if err != nil {
		fmt.Fprintf(a.Stderr, "warning: release failed for %s: %v\n", lease.LeaseID, err)
		return outcome, err
	}
	a.releaseRegisteredCoordinatorLeaseBestEffort(ctx, cfg, lease.LeaseID)
	return outcome, nil
}

func startCoordinatorHeartbeat(ctx context.Context, coord *CoordinatorClient, leaseID, expectedProvider string, idleTimeout time.Duration, updateIdleTimeout *time.Duration, telemetryCollector leaseTelemetryCollector, stderr io.Writer, running ...func() bool) (func(), error) {
	expectedProvider, err := canonicalProviderName(expectedProvider)
	if err != nil {
		return nil, err
	}
	rootCtx, cancel := context.WithCancel(ctx)
	interval := heartbeatInterval(idleTimeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var control *coordinatorControlConn
		printPolicyNotice := leasePolicyNoticePrinter(stderr)
		defer func() {
			if control != nil {
				control.close()
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			telemetry := collectLeaseTelemetryBestEffort(rootCtx, telemetryCollector)
			extend := len(running) > 0 && running[0]()
			callCtx, heartbeatCancel := context.WithTimeout(rootCtx, 20*time.Second)
			var err error
			var policyNotice string
			if control == nil {
				control, err = dialCoordinatorControl(callCtx, coord)
			}
			if control != nil {
				policyNotice, err = control.heartbeat(callCtx, leaseID, expectedProvider, updateIdleTimeout, telemetry, extend)
				if err != nil {
					control.close()
					control = nil
				}
			}
			if err != nil {
				err = fmt.Errorf("control heartbeat: %w", err)
			}
			// A spent shared budget cannot send HTTP; preserve the failed control stage.
			if control == nil && callCtx.Err() == nil {
				if lease, fallbackErr := coord.heartbeatLease(callCtx, leaseID, expectedProvider, updateIdleTimeout, telemetry, extend); fallbackErr != nil {
					err = errors.Join(err, fallbackErr)
				} else {
					err = nil
					policyNotice = lease.PolicyNotice
				}
			}
			heartbeatCancel()
			if err == nil {
				printPolicyNotice(policyNotice)
			}
			if err != nil && rootCtx.Err() == nil {
				fmt.Fprintf(stderr, "warning: heartbeat failed for %s: %v\n", leaseID, err)
			}
			select {
			case <-ticker.C:
			case <-rootCtx.Done():
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

func leasePolicyNoticePrinter(stderr io.Writer) func(string) {
	printedPolicy, printedBudget := false, false
	return func(notice string) {
		if notice == "" {
			return
		}
		// A prior clamp notice must not hide the expiry warning for an exhausted budget.
		if strings.Contains(notice, "budget exhausted") {
			if printedBudget {
				return
			}
			printedBudget = true
		} else {
			if printedPolicy {
				return
			}
			printedPolicy = true
		}
		fmt.Fprintln(stderr, notice)
	}
}

var readyPoolBorrowHeartbeatInterval = 30 * time.Second

func startReadyPoolBorrowHeartbeat(ctx context.Context, coord *CoordinatorClient, entry CoordinatorReadyPoolEntry, stderr io.Writer) func() {
	rootCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(readyPoolBorrowHeartbeatInterval)
		defer ticker.Stop()
		for {
			callCtx, heartbeatCancel := context.WithTimeout(rootCtx, 20*time.Second)
			var err error
			if entry.Identity != nil {
				_, err = coord.HeartbeatTypedReadyPoolBorrow(callCtx, entry.Key, entry.LeaseID, entry.BorrowToken)
			} else {
				_, err = coord.HeartbeatReadyPoolBorrow(callCtx, entry.Key, entry.LeaseID, entry.BorrowToken)
			}
			heartbeatCancel()
			if err != nil && rootCtx.Err() == nil {
				if readyPoolCoordinatorRouteUnsupported(err) {
					fmt.Fprintf(stderr, "warning: ready-pool borrow heartbeat is unsupported by the coordinator for %s; disabling heartbeats for this borrow\n", entry.LeaseID)
					return
				}
				fmt.Fprintf(stderr, "warning: ready-pool borrow heartbeat failed for %s: %v\n", entry.LeaseID, err)
			}
			select {
			case <-ticker.C:
			case <-rootCtx.Done():
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

var coordinatorLeaseWatchInterval = 10 * time.Second

func startCoordinatorLeaseWatch(ctx context.Context, coord *CoordinatorClient, leaseID string, cancel context.CancelCauseFunc, stderr io.Writer) func() {
	watchCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(coordinatorLeaseWatchInterval)
		defer ticker.Stop()
		for {
			if !coordinatorLeaseStillActive(watchCtx, coord, leaseID, cancel, stderr) {
				return
			}
			select {
			case <-ticker.C:
			case <-watchCtx.Done():
				return
			}
		}
	}()
	return func() {
		stop()
		<-done
	}
}

func coordinatorLeaseStillActive(ctx context.Context, coord *CoordinatorClient, leaseID string, cancel context.CancelCauseFunc, stderr io.Writer) bool {
	if ctx.Err() != nil {
		return false
	}
	callCtx, callCancel := context.WithTimeout(ctx, 10*time.Second)
	lease, err := coord.GetLease(callCtx, leaseID)
	callCancel()
	if err != nil {
		if isCoordinatorNotFoundError(err) {
			cancel(Exit(5, "lease %s disappeared while waiting for SSH; another process may have released it", leaseID))
			return false
		}
		if ctx.Err() == nil {
			fmt.Fprintf(stderr, "warning: lease watch failed for %s: %v\n", leaseID, err)
		}
		return true
	}
	if _, fixedWait := checkpointReadinessFromContext(ctx); fixedWait {
		server, _, _ := leaseToServerTarget(lease, Config{})
		if err := CheckCheckpointReadinessLifetime(ctx, server); err != nil {
			cancel(err)
			return false
		}
	}
	if lease.State != "" && lease.State != "active" {
		cancel(Exit(5, "lease %s became %s while waiting for SSH; another process may have released it", leaseID, lease.State))
		return false
	}
	return true
}

func isCoordinatorNotFoundError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "http 404") || strings.Contains(msg, "not_found")
}

func heartbeatInterval(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return time.Minute
	}
	interval := ttl / 3
	if interval < 5*time.Second {
		return 5 * time.Second
	}
	if interval > time.Minute {
		return time.Minute
	}
	return interval
}

func waitForServerIP(ctx context.Context, client *HetznerClient, id int64) (Server, error) {
	deadline := time.Now().Add(5 * time.Minute)
	for {
		server, err := client.GetServer(ctx, id)
		if err != nil {
			return Server{}, err
		}
		if server.PublicNet.IPv4.IP != "" {
			return server, nil
		}
		if time.Now().After(deadline) {
			return Server{}, Exit(5, "timed out waiting for server IP")
		}
		if err := sleepContext(ctx, 3*time.Second); err != nil {
			return Server{}, err
		}
	}
}

func WaitForServerIP(ctx context.Context, client *HetznerClient, id int64) (Server, error) {
	return waitForServerIP(ctx, client, id)
}

func findServerByAlias(servers []Server, id string) (Server, string, error) {
	if IsCanonicalLeaseID(id) {
		for _, server := range servers {
			if server.Labels["lease"] == id {
				return server, server.Labels["lease"], nil
			}
		}
		// Canonical IDs are exact identities, never aliases. Falling through to
		// slug or provider-name matching could retarget a destructive operation.
		return Server{}, "", nil
	}
	matches := make([]Server, 0, 2)
	slug := NormalizeLeaseSlug(id)
	for _, server := range servers {
		if ServerSlug(server) == slug {
			matches = append(matches, server)
		}
	}
	if len(matches) > 1 {
		var b strings.Builder
		fmt.Fprintf(&b, "slug %q matches multiple active leases:\n", id)
		for _, server := range matches {
			fmt.Fprintf(&b, "  lease=%s slug=%s server=%s host=%s\n", blank(server.Labels["lease"], "-"), blank(ServerSlug(server), "-"), server.DisplayID(), server.PublicNet.IPv4.IP)
		}
		return Server{}, "", Exit(4, "%s", strings.TrimSpace(b.String()))
	}
	if len(matches) == 1 {
		return matches[0], matches[0].Labels["lease"], nil
	}
	for _, server := range servers {
		if server.Name == id {
			return server, server.Labels["lease"], nil
		}
	}
	return Server{}, "", nil
}

func FindServerByAlias(servers []Server, id string) (Server, string, error) {
	return findServerByAlias(servers, id)
}

func (a App) stop(ctx context.Context, args []string) (stopErr error) {
	defaults := defaultConfig()
	fs := newFlagSet("stop", a.Stderr)
	provider := registerProviderSelectionFlag(fs, defaults, providerHelpAll())
	id := fs.String("id", "", "lease id or slug")
	reclaim := fs.Bool("reclaim", false, "adopt an unclaimed provider resource before stopping it")
	forceRecovery := fs.Bool("force", false, "recover and stop one exactly identified provider resource")
	currentRepo := fs.Bool("current-repo", false, "stop a fixed-ID lease only while its claim belongs to the current repository")
	wait := fs.Bool("wait", true, "wait for coordinator provider cleanup to complete")
	expectedLeaseID := fs.String("expected-provider-lease-id", "", "internal: immutable provider lease identity")
	expectedAttemptLeaseID := fs.String("expected-provider-attempt-lease-id", "", "internal: immutable provider attempt identity")
	expectedSlug := fs.String("expected-provider-slug", "", "internal: immutable provider slug identity")
	expectedResourceID := fs.String("expected-provider-resource-id", "", "internal: immutable provider resource identity")
	expectedProviderScope := fs.String("expected-provider-scope", "", "internal: immutable provider configuration scope")
	expectedCoordinatorRegistrationURL := fs.String("expected-coordinator-registration-url", "", "internal: immutable coordinator registration binding")
	confirmedAbsentLocalCleanup := fs.Bool("confirmed-absent-local-cleanup", false, "internal: remove local state after complete provider absence proof")
	providerFlags := registerProviderFlags(fs, defaults)
	targetFlags := registerTargetFlags(fs, defaults)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	idFlagSet := flagWasSet(fs, "id")
	setIDFromFirstArg(fs, id)
	if strings.TrimSpace(*id) == "" || fs.NArg() > 1 || (idFlagSet && fs.NArg() > 0) {
		return Exit(2, "usage: crabbox stop --id <lease-or-server-id>")
	}
	if err := refuseControllerRetainedLease(*id); err != nil {
		return err
	}
	if *forceRecovery {
		if !flagWasSet(fs, "provider") {
			return Exit(2, "stop --force requires an explicit --provider")
		}
		if !idFlagSet {
			return Exit(2, "stop --force requires an exact --id")
		}
		if *reclaim {
			return Exit(2, "stop --force cannot be combined with --reclaim")
		}
	}
	expectedFlagNames := []string{
		"expected-provider-lease-id",
		"expected-provider-attempt-lease-id",
		"expected-provider-slug",
		"expected-provider-resource-id",
	}
	expectedFlagCount := 0
	for _, name := range expectedFlagNames {
		if flagWasSet(fs, name) {
			expectedFlagCount++
		}
	}
	if *forceRecovery && (expectedFlagCount != 0 || *confirmedAbsentLocalCleanup || flagWasSet(fs, "expected-provider-scope") || flagWasSet(fs, "expected-coordinator-registration-url")) {
		return Exit(2, "stop --force cannot be combined with controller-owned release identity")
	}
	if expectedFlagCount != 0 && expectedFlagCount != len(expectedFlagNames) {
		return Exit(2, "internal provider release requires the complete expected identity set")
	}
	if *currentRepo && (!IsCanonicalLeaseID(*id) || *forceRecovery || *reclaim || expectedFlagCount != 0 || *confirmedAbsentLocalCleanup || flagWasSet(fs, "expected-provider-scope") || flagWasSet(fs, "expected-coordinator-registration-url")) {
		return Exit(2, "stop --current-repo requires a canonical lease ID and cannot combine recovery or controller identity flags")
	}
	if *confirmedAbsentLocalCleanup && (expectedFlagCount != len(expectedFlagNames) || !flagWasSet(fs, "expected-provider-scope") || !flagWasSet(fs, "expected-coordinator-registration-url") || !flagWasSet(fs, "provider")) {
		return Exit(2, "confirmed-absence local cleanup requires explicit provider, scope, coordinator binding, and complete expected identity set")
	}
	if flagWasSet(fs, "expected-coordinator-registration-url") {
		if !*confirmedAbsentLocalCleanup {
			return Exit(2, "expected coordinator registration binding is only valid for confirmed-absence cleanup")
		}
		if err := validateControllerCoordinatorRegistrationURL(*expectedCoordinatorRegistrationURL); err != nil {
			return Exit(2, "invalid expected coordinator registration binding: %v", err)
		}
	}
	if flagWasSet(fs, "expected-provider-scope") {
		scope := strings.TrimSpace(*expectedProviderScope)
		if scope == "" || scope != *expectedProviderScope || !validControllerInventoryIdentity(scope) {
			return Exit(2, "invalid expected provider scope")
		}
	}
	expectedIdentity := ProviderIdentityExpectation{
		LeaseID:        *expectedLeaseID,
		AttemptLeaseID: *expectedAttemptLeaseID,
		Slug:           *expectedSlug,
		ResourceID:     *expectedResourceID,
	}
	if expectedFlagCount != 0 {
		if err := ValidateProviderIdentityExpectation(expectedIdentity); err != nil {
			return err
		}
	}
	cfg, err := loadConfigForFlags(fs)
	if err != nil {
		return err
	}
	// Capture the command context before the coordinator narrows/cancels its
	// release budget; successful maintenance gets its own bounded child context.
	maintenanceCtx := ctx
	defer func() {
		if stopErr == nil {
			a.autoPruneClaims(maintenanceCtx, cfg)
		}
	}()
	if err := prepareProviderSelection(&cfg, *provider); err != nil {
		return err
	}
	markSynthesizedFlagInputs(&cfg, a.synthesizedFlagInputs)
	if *confirmedAbsentLocalCleanup {
		resolvedProvider, err := ProviderFor(cfg.Provider)
		if err != nil {
			return err
		}
		if resolvedProvider.Spec().Name == "external" {
			leaseID := firstNonBlank(expectedIdentity.LeaseID, expectedIdentity.AttemptLeaseID)
			path, err := ExternalRoutingPath(leaseID)
			if err != nil {
				return err
			}
			if _, err := os.Stat(path); err == nil {
				cfg.External.RoutingFile = path
				cfg.External.routingLoaded = false
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if err := autoRouteClaimLeaseProviderContext(ctx, &cfg, fs, *id); err != nil {
		return err
	}
	if err := autoRouteStaticLeaseContext(ctx, &cfg, fs, *id); err != nil {
		return err
	}
	if err := autoRouteExternalLeaseContext(ctx, &cfg, fs, *id); err != nil {
		return err
	}
	if err := applyTargetAndProviderFlags(&cfg, fs, targetFlags, providerFlags); err != nil {
		return err
	}
	if err := finalizeProviderSelection(&cfg); err != nil {
		return err
	}
	if flagWasSet(fs, "expected-provider-scope") {
		_, actualScope, _, err := controllerProviderIdentityForConfig(cfg)
		if err != nil {
			return err
		}
		if actualScope != *expectedProviderScope {
			return Exit(4, "provider configuration scope changed before lifecycle operation; restore the original configuration and drain existing workspaces before changing it")
		}
	}
	if *confirmedAbsentLocalCleanup {
		actualCoordinatorRegistrationURL, err := coordinatorRegistrationURLForConfig(cfg)
		if err != nil {
			return err
		}
		if actualCoordinatorRegistrationURL != *expectedCoordinatorRegistrationURL {
			return Exit(4, "coordinator registration binding changed before confirmed-absence cleanup")
		}
	}
	var currentRepoIdentity Repo
	if *currentRepo {
		capabilities, err := execCapabilitiesForConfig(cfg)
		if err != nil {
			return err
		}
		if !capabilities.CurrentRepoStop {
			return Exit(2, "provider=%s does not support stop --current-repo", capabilities.Provider)
		}
		currentRepoIdentity, err = findExecRepo(cfg)
		if err != nil {
			return err
		}
		cfg.claimLegacyRoot = currentRepoIdentity.LegacyRoot
	}
	backend, err := loadBackend(cfg, runtimeForApp(a))
	if err != nil {
		return err
	}
	if !*wait && (backendCoordinator(backend) == nil || *currentRepo || *confirmedAbsentLocalCleanup) {
		return Exit(2, "--wait=false requires an ordinary coordinator-backed stop")
	}
	if *currentRepo {
		scoped, ok := backend.(RepositoryScopedStopBackend)
		if !ok {
			return Exit(2, "provider=%s does not support stop --current-repo", backend.Spec().Name)
		}
		return scoped.StopForRepository(ctx, StopRequest{Options: leaseOptionsFromConfig(cfg), ID: *id}, currentRepoIdentity.Root)
	}
	if *confirmedAbsentLocalCleanup {
		// Validate the immutable local identity before the network mutation, but
		// retain its route and claim until coordinator deregistration succeeds.
		// A failed deregistration must remain retryable with the persisted route.
		return finalizeConfirmedAbsentLocalState(ctx, backend, expectedIdentity, *expectedProviderScope, func() error {
			if err := a.releaseRegisteredCoordinatorLeaseAfterConfirmedAbsence(ctx, cfg, expectedIdentity.LeaseID); err != nil {
				return fmt.Errorf("deregister coordinator lease after confirmed provider absence: %w", err)
			}
			return nil
		})
	}
	verifiedClaim := false
	if expectedIdentity.empty() && !*reclaim {
		handled, verified, err := a.recoverAbsentStopClaim(ctx, backend, *id, *forceRecovery)
		if err != nil || handled {
			return err
		}
		verifiedClaim = verified
	}
	if *forceRecovery && !verifiedClaim {
		if reclaimer, ok := backend.(StopReclaimBackend); ok {
			return reclaimer.ReclaimAndStop(ctx, StopRequest{Options: leaseOptionsFromConfig(cfg), ID: *id})
		}
		if backendCoordinator(backend) == nil {
			return Exit(2, "provider=%s does not support verified forced recovery; inspect the resource and use its provider CLI", backend.Spec().Name)
		}
		if !IsCanonicalLeaseID(*id) {
			return Exit(2, "provider=%s stop --force requires an exact coordinator lease id", backend.Spec().Name)
		}
	}
	if delegated, ok := backend.(DelegatedRunBackend); ok {
		if !expectedIdentity.empty() {
			if fixed, ok := backend.(DelegatedFixedReleaseBackend); ok && !*reclaim {
				return fixed.StopFixed(ctx, FixedStopRequest{StopRequest: StopRequest{Options: leaseOptionsFromConfig(cfg), ID: *id}, ExpectedProviderIdentity: expectedIdentity})
			}
			return Exit(2, "provider=%s cannot validate an expected release identity", backend.Spec().Name)
		}
		if *reclaim {
			reclaimer, ok := backend.(StopReclaimBackend)
			if !ok {
				return Exit(2, "provider=%s does not support stop --reclaim", backend.Spec().Name)
			}
			return reclaimer.ReclaimAndStop(ctx, StopRequest{Options: leaseOptionsFromConfig(cfg), ID: *id})
		}
		return delegated.Stop(ctx, StopRequest{Options: leaseOptionsFromConfig(cfg), ID: *id})
	}
	if *reclaim {
		return Exit(2, "provider=%s does not support stop --reclaim", backend.Spec().Name)
	}
	sshBackend, ok := backend.(SSHLeaseBackend)
	if !ok {
		return Exit(2, "provider=%s does not support stop", backend.Spec().Name)
	}
	if backendCoordinator(backend) != nil {
		// Inspection, claim acquisition, release and observation share one budget;
		// starting a fresh observation window would outlive the stop operation.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, coordinatorReleaseCompletionTimeout)
		defer cancel()
	}
	lease, err := sshBackend.Resolve(ctx, ResolveRequest{
		Options:                  leaseOptionsFromConfig(cfg),
		ID:                       *id,
		ReleaseOnly:              true,
		ExpectedProviderIdentity: expectedIdentity,
	})
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if backendCoordinator(backend) != nil && !*forceRecovery {
			if isCoordinatorProviderIdentityError(err) {
				return err
			}
			fmt.Fprintf(a.Stderr, "warning: could not inspect lease before release: %v\n", err)
			lease = LeaseTarget{LeaseID: *id, Server: Server{Provider: backend.Spec().Name}}
		} else {
			var missing *MissingLeaseClaimError
			if !*forceRecovery && expectedIdentity.empty() && IsCanonicalLeaseID(*id) && errors.As(err, &missing) && missing.LeaseID == *id {
				return Exit(1, "lease %s has no local claim; if an earlier stop verified absence, nothing remains to do; otherwise check the ID, provider, and provider inventory before recovery", *id)
			}
			return err
		}
	}
	if err := ValidateLeaseTargetProviderIdentity(lease, expectedIdentity); err != nil {
		return err
	}
	coordinatorCleanupCfg := cfg
	coordinatorCleanupCfg.TargetOS = lease.SSH.TargetOS
	coordinatorCleanupCfg.WindowsMode = lease.SSH.WindowsMode
	// Stop accepts provider resource IDs, but portal registration state is
	// indexed by the canonical lease ID resolved above.
	cleanupLeaseID := firstNonBlank(lease.LeaseID, *id)
	routedCleanupCfg, _, routeErr := macOSPortalWebVNCConfigForLease(coordinatorCleanupCfg, cleanupLeaseID)
	coordinatorCleanupCfg = routedCleanupCfg
	if routeErr != nil {
		fmt.Fprintf(a.Stderr, "warning: could not prepare macOS portal deregistration for %s: %v\n", lease.LeaseID, routeErr)
	}
	connectionCleanupSafe := releaseLeaseConnectionCleanupSafe(sshBackend)
	if connectionCleanupSafe {
		a.cleanupReleaseLeaseRemoteConnectionsBestEffort(ctx, sshBackend, coordinatorCleanupCfg, lease)
		a.cleanupBackendLeaseLocalConnectionsBestEffort(ctx, *id, lease.LeaseID)
	}
	request := ReleaseLeaseRequest{
		Lease:                           lease,
		Force:                           true,
		ExpectedProviderIdentity:        expectedIdentity,
		DeferProviderCleanupObservation: !*wait,
	}
	if !connectionCleanupSafe {
		request.GuardedRemoteCleanup = func(ctx context.Context, lease LeaseTarget) {
			a.cleanupReleaseLeaseRemoteConnectionsBestEffort(ctx, sshBackend, coordinatorCleanupCfg, lease)
		}
	}
	var outcome ReleaseLeaseOutcome
	if reporter, ok := sshBackend.(ReleaseLeaseOutcomeBackend); ok {
		outcome, err = reporter.ReleaseLeaseWithOutcome(ctx, request)
	} else {
		err = sshBackend.ReleaseLease(ctx, request)
	}
	if err != nil {
		return err
	}
	if outcome.ForgottenLocally {
		fmt.Fprintf(a.Stderr, "lease=%s forgotten locally (resource absent)\n", lease.LeaseID)
		return nil
	}
	if !*wait && !outcome.Terminal {
		fmt.Fprintf(a.Stderr, "release accepted lease=%s; coordinator cleanup continues; retry stop --wait to confirm completion\n", lease.LeaseID)
		return nil
	}
	if !connectionCleanupSafe {
		a.cleanupBackendLeaseLocalConnectionsBestEffort(ctx, *id, lease.LeaseID)
	}
	if isMacOSDesktopProvider(coordinatorCleanupCfg) && supportsDirectSSHWebVNC(cfg) {
		for _, daemonID := range uniqueNonBlankStrings(*id, lease.LeaseID, ServerSlug(lease.Server)) {
			if _, stopErr := a.stopWebVNCDaemonIfRunning(ctx, daemonID); stopErr != nil {
				fmt.Fprintf(a.Stderr, "warning: could not stop macOS WebVNC daemon for %s: %v\n", daemonID, stopErr)
			}
		}
	}
	a.releaseRegisteredCoordinatorLeaseBestEffort(ctx, coordinatorCleanupCfg, lease.LeaseID)
	if backendCoordinator(backend) != nil {
		fmt.Fprintf(a.Stderr, "released lease=%s server=%s\n", lease.LeaseID, lease.Server.DisplayID())
		return nil
	}
	if reporter, ok := backend.(ReleaseLeaseReporter); ok {
		fmt.Fprintln(a.Stderr, reporter.ReleaseLeaseMessage(lease))
		return nil
	}
	fmt.Fprintf(a.Stderr, "deleted lease=%s server=%s name=%s\n", lease.LeaseID, lease.Server.DisplayID(), lease.Server.Name)
	return nil
}

type confirmedAbsentLocalState struct {
	leaseID        string
	claim          leaseClaim
	claimExists    bool
	retainTerminal bool
}

func confirmedAbsentLocalStateSnapshot(ctx context.Context, backend Backend, expected ProviderIdentityExpectation, providerScope string) (confirmedAbsentLocalState, error) {
	if err := ctx.Err(); err != nil {
		return confirmedAbsentLocalState{}, err
	}
	if err := ValidateProviderIdentityExpectation(expected); err != nil {
		return confirmedAbsentLocalState{}, err
	}
	leaseID := firstNonBlank(expected.LeaseID, expected.AttemptLeaseID)
	if expected.LeaseID != "" && expected.AttemptLeaseID != "" && expected.LeaseID != expected.AttemptLeaseID {
		return confirmedAbsentLocalState{}, Exit(4, "provider lease identity changed before confirmed-absence cleanup")
	}
	provider := backend.Spec().Name
	claim, claimExists, err := ReadLeaseClaimWithPresence(leaseID)
	if err != nil {
		return confirmedAbsentLocalState{}, err
	}
	if !claimExists && IsCanonicalLeaseID(leaseID) {
		if retainer, ok := backend.(ConfirmedAbsentTerminalReceiptRetainer); ok {
			if err := retainer.ValidateConfirmedAbsentTerminalReceipt(claim, ConfirmedAbsentLocalCleanupRequest{ExpectedProviderIdentity: expected, ProviderScope: providerScope}); err != nil {
				return confirmedAbsentLocalState{}, err
			}
			return confirmedAbsentLocalState{}, Exit(4, "fixed terminal receipt is missing before confirmed-absence cleanup")
		}
	}
	retainTerminal := false
	if claimExists {
		if claim.Provider != provider || claim.FixedCreateIntent != nil {
			retainer, ok := backend.(ConfirmedAbsentTerminalReceiptRetainer)
			if !ok {
				return confirmedAbsentLocalState{}, Exit(4, "lease claim provider changed before confirmed-absence cleanup")
			}
			if expected.LeaseID == "" || expected.AttemptLeaseID == "" || expected.Slug == "" || expected.ResourceID == "" || providerScope == "" {
				return confirmedAbsentLocalState{}, Exit(4, "terminal receipt cleanup requires complete provider identity and scope")
			}
			if err := retainer.ValidateConfirmedAbsentTerminalReceipt(cloneLeaseClaim(claim), ConfirmedAbsentLocalCleanupRequest{ExpectedProviderIdentity: expected, ProviderScope: providerScope}); err != nil {
				return confirmedAbsentLocalState{}, err
			}
			retainTerminal = true
		}
		// A retained receipt's scope was checked by its provider, whose claim
		// scope need not equal the controller scope.
		if !retainTerminal && claim.ProviderScope != providerScope {
			return confirmedAbsentLocalState{}, Exit(4, "lease claim provider scope changed before confirmed-absence cleanup")
		}
		for _, identity := range []string{expected.LeaseID, expected.AttemptLeaseID} {
			if identity != "" && claim.LeaseID != identity {
				return confirmedAbsentLocalState{}, Exit(4, "lease claim identity changed before confirmed-absence cleanup")
			}
		}
		if expected.Slug != "" && claim.Slug != expected.Slug {
			return confirmedAbsentLocalState{}, Exit(4, "lease claim slug changed before confirmed-absence cleanup")
		}
		if expected.ResourceID != "" && claim.CloudID != expected.ResourceID {
			return confirmedAbsentLocalState{}, Exit(4, "lease claim resource identity changed before confirmed-absence cleanup")
		}
	}
	return confirmedAbsentLocalState{leaseID: leaseID, claim: claim, claimExists: claimExists, retainTerminal: retainTerminal}, nil
}

func finalizeConfirmedAbsentLocalState(ctx context.Context, backend Backend, expected ProviderIdentityExpectation, providerScope string, deregister func() error) error {
	state, err := confirmedAbsentLocalStateSnapshot(ctx, backend, expected, providerScope)
	if err != nil {
		return err
	}
	if state.retainTerminal {
		return retainConfirmedAbsentTerminalReceipt(ctx, backend, expected, providerScope, state, deregister)
	}
	if err := deregister(); err != nil {
		return err
	}
	return cleanupConfirmedAbsentLocalState(ctx, backend, expected, providerScope)
}

func retainConfirmedAbsentTerminalReceipt(ctx context.Context, backend Backend, expected ProviderIdentityExpectation, providerScope string, state confirmedAbsentLocalState, deregister func() error) error {
	return WithDurableLeaseClaimLockContext(ctx, state.leaseID, func(claim *leaseClaim, exists bool, _ func() error) error {
		if err := unchangedLeaseClaimGuard(state.leaseID, state.claim, state.claimExists)(*claim, exists); err != nil {
			return err
		}
		validate := func() error {
			fresh, err := confirmedAbsentLocalStateSnapshot(ctx, backend, expected, providerScope)
			if err != nil {
				return err
			}
			return unchangedLeaseClaimGuard(state.leaseID, state.claim, state.claimExists)(fresh.claim, fresh.claimExists)
		}
		if err := validate(); err != nil {
			return err
		}
		if deregister != nil {
			if err := deregister(); err != nil {
				return err
			}
		}
		return validate()
	})
}

func cleanupConfirmedAbsentLocalState(ctx context.Context, backend Backend, expected ProviderIdentityExpectation, providerScope string) error {
	state, err := confirmedAbsentLocalStateSnapshot(ctx, backend, expected, providerScope)
	if err != nil {
		return err
	}
	if state.retainTerminal {
		return retainConfirmedAbsentTerminalReceipt(ctx, backend, expected, providerScope, state, nil)
	}
	cleanupSidecars := func() error {
		cleaner, ok := backend.(ConfirmedAbsentLocalStateCleaner)
		if !ok {
			return nil
		}
		return cleaner.CleanupConfirmedAbsentLocalState(ctx, ConfirmedAbsentLocalCleanupRequest{
			ExpectedProviderIdentity: expected,
			ProviderScope:            providerScope,
		})
	}
	return CleanupLeaseClaimIfUnchangedAfter(state.leaseID, state.claim, state.claimExists, cleanupSidecars)
}

func (a App) writeActionsHydrationStopBestEffort(ctx context.Context, target SSHTarget, leaseID string) {
	if err := a.stopActionsHydration(ctx, target, leaseID); err != nil {
		fmt.Fprintf(a.Stderr, "warning: could not stop GitHub Actions hydration for %s: %v\n", leaseID, err)
	}
}

func (a App) stopActionsHydration(ctx context.Context, target SSHTarget, leaseID string) error {
	if !shouldWriteActionsHydrationStop(leaseID, target) {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hydrated := false
	if state, err := readActionsHydrationState(stopCtx, target, leaseID); err == nil && state.Workspace != "" {
		hydrated = true
	}
	if err := writeActionsHydrationStop(stopCtx, target, leaseID); err != nil {
		return err
	}
	if hydrated {
		// The marker I/O budget is shorter than the normal Actions poll grace.
		if err := sleepContext(ctx, actionsHydrationStopSettleDelay); err != nil {
			fmt.Fprintf(a.Stderr, "warning: hydration stop wait ended for %s: %v\n", leaseID, err)
		}
	}
	return nil
}

func shouldWriteActionsHydrationStop(leaseID string, target SSHTarget) bool {
	return leaseID != "" && target.Host != ""
}

var actionsHydrationStopSettleDelay = 20 * time.Second

func leaseDisplayID(lease CoordinatorLease) string {
	if lease.CloudID != "" {
		return lease.CloudID
	}
	return fmt.Sprint(lease.ServerID)
}

func localContainerDockerSocketSync(cfg Config, server Server) bool {
	if cfg.Provider != "local-container" && server.Provider != "local-container" {
		return false
	}
	return cfg.LocalContainer.DockerSocket || labelBool(server.Labels["docker_socket"])
}

func localContainerDockerSocketConfig(cfg Config) bool {
	return cfg.Provider == "local-container" && cfg.LocalContainer.DockerSocket
}

func ServerProviderKey(server Server) string {
	if server.Labels != nil && server.Labels["provider_key"] != "" {
		return server.Labels["provider_key"]
	}
	if server.Labels != nil && server.Labels["lease"] != "" {
		return ProviderKeyForLease(server.Labels["lease"])
	}
	return ""
}

func ValidCrabboxProviderKey(name string) bool {
	const prefix = "crabbox-cbx-"
	if !strings.HasPrefix(name, prefix) || len(name) != len(prefix)+12 {
		return false
	}
	for _, c := range name[len(prefix):] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

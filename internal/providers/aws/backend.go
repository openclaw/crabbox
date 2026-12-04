package aws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

type awsLeaseBackend struct{ shared.DirectSSHBackend }

const awsAcquireRollbackTimeout = 2 * time.Minute

type awsClient interface {
	ListCrabboxServers(context.Context) ([]core.Server, error)
	CreateServerWithFallback(context.Context, core.Config, string, string, string, bool, func(string, ...any)) (core.Server, core.Config, error)
	CreateServerWithFallbackControl(context.Context, core.Config, string, string, string, bool, func(string, ...any), *core.AWSFixedCreateControl) (core.Server, core.Config, error)
	WaitForServer(context.Context, string, bool) (core.Server, error)
	CheckAcquireState(context.Context, string) error
	GetServer(context.Context, string) (core.Server, error)
	DeleteServer(context.Context, string) error
	TerminateOwnedSSMSessions(context.Context, string) error
	ResolveCleanupSSHKeyID(context.Context, string) (string, error)
	DeleteCleanupSSHKeyID(context.Context, string) error
	CallerAccountID(context.Context) (string, error)
	SetTags(context.Context, string, map[string]string) error
	CapacityDoctorChecks(context.Context, core.Config) []core.DoctorCheck
	SpotPlacementScores(context.Context, core.Config) ([]ec2types.SpotPlacementScore, error)
}

func NewAWSLeaseBackend(spec core.ProviderSpec, cfg core.Config, rt core.Runtime) core.Backend {
	cfg.Provider = "aws"
	return &awsLeaseBackend{DirectSSHBackend: shared.DirectSSHBackend{SpecValue: spec, Cfg: cfg, RT: rt, StoredLeaseKeys: true}}
}

func (b *awsLeaseBackend) SupportsRequestedLeaseID() bool { return true }

func (b *awsLeaseBackend) SupportsRequestedCheckpointID() bool { return true }

func (b *awsLeaseBackend) ReleaseLeaseConnectionCleanupSafe() bool { return false }

func (b *awsLeaseBackend) Acquire(ctx context.Context, req core.AcquireRequest) (core.LeaseTarget, error) {
	if b.Cfg.AWSSSHTransport == core.AWSSSHTransportSSM {
		if err := checkAWSSSMDependencies(ctx); err != nil {
			return core.LeaseTarget{}, err
		}
	}
	if strings.TrimSpace(req.RequestedLeaseID) != "" {
		return b.acquireFixed(ctx, req)
	}
	return shared.AcquireAttemptsRetry(b.RT, req.Keep, func() (core.LeaseTarget, error) {
		return b.acquireOnce(ctx, req.Keep, req.RequestedSlug)
	})
}

func (b *awsLeaseBackend) acquireOnce(ctx context.Context, keep bool, requestedSlug string) (result core.LeaseTarget, retErr error) {
	if b.Cfg.Tailscale.Enabled && b.Cfg.Tailscale.AuthKey == "" {
		return core.LeaseTarget{}, core.Exit(2, "direct --tailscale requires %s to contain a Tailscale auth key; brokered mode uses coordinator OAuth secrets", b.Cfg.Tailscale.AuthKeyEnv)
	}
	cfg := chooseAWSRegion(ctx, b.Cfg, b.RT.Stderr)
	client, err := newAWSClient(ctx, cfg)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	leaseID := core.NewLeaseID()
	servers, err := b.listAcrossRegions(ctx)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	slug, err := core.AllocateDirectLeaseSlugContext(ctx, leaseID, requestedSlug, servers)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	keyPath, publicKey, err := core.EnsureTestboxKeyForConfig(cfg, leaseID)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	cfg.SSHKey = keyPath
	cfg.ProviderKey = core.ProviderKeyForLease(leaseID)
	if cfg.AWSSSHTransport != core.AWSSSHTransportSSM {
		ensureAWSSSHCIDRs(ctx, &cfg)
	}
	fmt.Fprintf(b.RT.Stderr, "provisioning provider=aws lease=%s slug=%s class=%s preferred_type=%s region=%s keep=%v market=%s strategy=%s\n", leaseID, slug, cfg.Class, cfg.ServerType, cfg.AWSRegion, keep, cfg.Capacity.Market, cfg.Capacity.Strategy)
	server, resolvedCfg, err := client.CreateServerWithFallback(ctx, cfg, publicKey, leaseID, slug, keep, func(format string, args ...any) {
		fmt.Fprintf(b.RT.Stderr, format, args...)
	})
	if err != nil {
		return core.LeaseTarget{}, err
	}
	cfg = resolvedCfg
	rollback := true
	rollbackCloudID := server.CloudID
	rollbackKeyID := strings.TrimSpace(server.Labels["aws_key_pair_id"])
	defer func() {
		if !rollback {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), awsAcquireRollbackTimeout)
		defer cancel()
		retErr = shared.JoinAcquireCleanupError(retErr, cleanupAWSCreatedResources(cleanupCtx, b.RT.Stderr, cfg, leaseID, rollbackCloudID, rollbackKeyID))
	}()
	if err := validateResourceConstrainedAWSServer(cfg, server); err != nil {
		return core.LeaseTarget{}, err
	}
	client, err = newAWSClient(ctx, cfg)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	fmt.Fprintf(b.RT.Stderr, "provisioned lease=%s server=%s type=%s\n", leaseID, server.DisplayID(), cfg.ServerType)
	server, err = client.WaitForServer(ctx, server.CloudID, cfg.AWSSSHTransport != core.AWSSSHTransportSSM)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if err := validateResourceConstrainedAWSServer(cfg, server); err != nil {
		return core.LeaseTarget{}, err
	}
	server = annotateAWSServerRegion(server, cfg.AWSRegion)
	if rollbackKeyID != "" {
		server.Labels["aws_key_pair_id"] = rollbackKeyID
	}
	accountID, err := client.CallerAccountID(ctx)
	if err != nil {
		return core.LeaseTarget{}, fmt.Errorf("bind AWS caller account: %w", err)
	}
	server.Labels["aws_account_id"] = accountID
	if cfg.Network == core.NetworkTailscale && cfg.Tailscale.Enabled && strings.TrimSpace(cfg.Tailscale.Hostname) == "" {
		cfg.Tailscale.Hostname = core.RenderTailscaleHostname(cfg.Tailscale.HostnameTemplate, leaseID, slug, cfg.Provider)
	}
	target := sshTargetForBootstrap(cfg, server, leaseID, slug)
	if err := waitAWSAcquireReady(ctx, func(ctx context.Context) error {
		return client.CheckAcquireState(ctx, server.CloudID)
	}, func(ctx context.Context) error {
		return core.WaitForDirectBootstrap(ctx, cfg, server, &target, core.BootstrapWaitTimeout(cfg), func(ctx context.Context, target *core.SSHTarget, _ time.Duration) error {
			return bootstrapAWSWindowsDesktop(ctx, cfg, target, publicKey, b.RT.Stderr)
		})
	}); err != nil {
		return core.LeaseTarget{}, err
	}
	server.Labels["state"] = "ready"
	if err := client.SetTags(ctx, server.CloudID, server.Labels); err != nil {
		return core.LeaseTarget{}, fmt.Errorf("persist AWS lease identity tags: %w", err)
	}
	rollback = false
	return core.LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}, nil
}

const (
	fixedAWSCreateIntentVersion = core.FixedAWSCreateIntentVersion
	fixedAWSIntentPrepared      = "prepared"
	fixedAWSIntentAcquired      = "acquired"
	fixedAWSIntentReleased      = "released"
)

var fixedAWSLeaseKind = core.FixedLeaseKind{
	RemoveKeyAfterRejection: true,
	ClaimProvider:           core.FixedAWSClaimProvider,
	IntentVersion:           fixedAWSCreateIntentVersion,
	Label:                   "AWS",
	AfterTerminal:           func(claim core.LeaseClaim) error { return cleanupAWSLeaseSSH(claim.LeaseID) },
	TerminalIdentityLabels: []string{
		"crabbox", "created_by", "provider", "lease", "slug",
		"aws_account_id", "aws_region", "fixed_intent_sha256", "provider_key", "aws_key_pair_id",
	},
}

func (b *awsLeaseBackend) acquireFixed(ctx context.Context, req core.AcquireRequest) (core.LeaseTarget, error) {
	leaseID := strings.TrimSpace(req.RequestedLeaseID)
	if b.Cfg.Tailscale.Enabled && b.Cfg.Tailscale.AuthKey == "" {
		return core.LeaseTarget{}, core.Exit(2, "direct --tailscale requires %s to contain a Tailscale auth key; brokered mode uses coordinator OAuth secrets", b.Cfg.Tailscale.AuthKeyEnv)
	}
	cfg := b.Cfg
	var client awsClient
	var resolvedCfg core.Config
	var accountID, providerScope, publicKey, fingerprint string
	acquired, err := core.AcquireFixedResource(ctx, core.FixedAcquireOptions{
		LegacyRepoRoot: req.Repo.LegacyRoot,
		Kind:           fixedAWSLeaseKind,
		LeaseID:        leaseID,
		CheckpointID:   req.RequestedCheckpointID,
		RepoRoot:       req.Repo.Root,
		Reclaim:        req.Reclaim,
		TargetOS:       cfg.TargetOS,
		WindowsMode:    cfg.WindowsMode,
		TTL:            cfg.TTL,
		IdleTimeout:    cfg.IdleTimeout,
	}, core.FixedLeaseOperations[core.Server]{PlanDuringSubmit: true, Admission: &core.FixedAdmission{}, DeferredAdmission: true, DescribeIntent: func(ctx context.Context, claim *core.LeaseClaim, exists bool) (core.FixedLeaseBinding, error) {
		var err error
		client, err = newAWSClient(ctx, cfg)
		if err != nil {
			return core.FixedLeaseBinding{}, err
		}
		accountID, err = client.CallerAccountID(ctx)
		if err != nil {
			return core.FixedLeaseBinding{}, fmt.Errorf("bind fixed AWS lease account: %w", err)
		}
		providerScope = "account:" + accountID
		publicKey, err = core.PrepareFixedSSHKey(&cfg, leaseID, core.FixedKeyPolicy{})
		if err != nil {
			return core.FixedLeaseBinding{}, err
		}
		if cfg.AWSSSHTransport == core.AWSSSHTransportSSM {
			cfg.AWSSSHCIDRsPinned = false
			cfg.AWSSSHCIDRs = nil
		} else {
			cfg.AWSSSHCIDRsPinned = len(cfg.AWSSSHCIDRs) > 0
			ensureAWSSSHCIDRs(ctx, &cfg)
		}
		requestedSlug := core.NormalizeLeaseSlug(req.RequestedSlug)
		intentRequest := core.FixedAWSCreateIntentRequest{
			AccountID: accountID, RequestedSlug: requestedSlug, SSHPublicKey: publicKey, Keep: req.Keep,
		}
		// Old clients bound the implicit 400 GB value. Only recover that default
		// when the complete persisted fingerprint matches; never rewrite intent.
		if exists && claim.FixedCreateIntent != nil && cfg.AWSRootGB == 0 {
			legacy := cfg
			legacy.AWSRootGB = 400
			legacyFingerprint, fingerprintErr := core.FixedAWSCreateIntentFingerprint(legacy, intentRequest)
			if fingerprintErr != nil {
				return core.FixedLeaseBinding{}, fingerprintErr
			}
			if legacyFingerprint == claim.FixedCreateIntent.Fingerprint {
				cfg = legacy
			}
		}
		fingerprint, err = core.FixedAWSCreateIntentFingerprint(cfg, intentRequest)
		if err != nil {
			return core.FixedLeaseBinding{}, err
		}
		binding := core.FixedLeaseBinding{ProviderScope: providerScope, Fingerprint: fingerprint}
		if !exists {
			servers, err := b.listAcrossRegions(ctx)
			if err != nil {
				return core.FixedLeaseBinding{}, err
			}
			slug, err := core.AllocateDirectLeaseSlugContext(ctx, leaseID, requestedSlug, servers)
			if err != nil {
				return core.FixedLeaseBinding{}, err
			}
			binding.Slug = slug
		}
		return binding, nil
	}, ObserveExact: func(ctx context.Context, tx *core.FixedTransaction, _ core.FixedObserveMode) (core.FixedObservation[core.Server], error) {
		claim, intent := tx.Claim, tx.Claim.FixedCreateIntent
		servers, err := b.listAcrossRegions(ctx)
		if err != nil {
			return core.FixedObservation[core.Server]{}, err
		}
		matching := fixedAWSLeaseMatches(servers, leaseID)
		if len(matching) > 1 {
			return core.FixedObservation[core.Server]{Candidates: matching}, nil
		}
		pinned, err := fixedAWSAttemptFromIntent(intent)
		if err != nil {
			return core.FixedObservation[core.Server]{}, core.Exit(4, "lease_id_conflict: invalid fixed AWS attempt for lease %s: %v", leaseID, err)
		}
		resolvedCfg = cfg
		if len(matching) == 1 {
			server := matching[0]
			if (intent.State == fixedAWSIntentAcquired || claim.CloudID != "") && (claim.CloudID == "" || server.CloudID != claim.CloudID) {
				return core.FixedObservation[core.Server]{}, core.Exit(4, "lease_id_conflict: fixed lease %s resource %s does not match acquired CloudID %s", leaseID, core.Blank(server.CloudID, "<empty>"), core.Blank(claim.CloudID, "<empty>"))
			}
			if err := validateFixedAWSServer(server, leaseID, intent.Slug, fingerprint, accountID); err != nil {
				return core.FixedObservation[core.Server]{}, err
			}
			if pinned == nil {
				return core.FixedObservation[core.Server]{}, core.Exit(4, "lease_id_conflict: fixed AWS lease %s has no valid durable launch attempt after provisioning", leaseID)
			}
			if err := validateFixedAWSAttemptServer(server, leaseID, *pinned); err != nil {
				return core.FixedObservation[core.Server]{}, err
			}
			resolvedCfg = awsConfigForServer(cfg, server)
			return core.FixedObservation[core.Server]{Candidates: matching}, nil
		}
		if intent.State == fixedAWSIntentAcquired || claim.CloudID != "" {
			return core.FixedObservation[core.Server]{}, core.Exit(4, "lease_id_conflict: acquired fixed lease %s is missing its bound AWS instance", leaseID)
		}
		if pinned != nil {
			return core.FixedObservation[core.Server]{}, core.Exit(4, "lease_id_conflict: fixed AWS lease %s has an unresolved launch attempt; retry after provider inventory converges", leaseID)
		}
		return core.FixedObservation[core.Server]{CanSubmit: true}, nil
	},
		Submit: func(ctx context.Context, tx *core.FixedTransaction) (core.Server, error) {
			intent := tx.Claim.FixedCreateIntent
			createdAt, _ := time.Parse(time.RFC3339Nano, intent.CreatedAt)
			failed := tx.FailedAttemptSet()
			control := &core.AWSFixedCreateControl{CreatedAt: createdAt, IntentFingerprint: fingerprint, AccountID: accountID, FailedTokens: failed}
			control.BeforeAttempt = func(attempt core.AWSLaunchAttempt) error {
				return core.WriteFixedAttempt(intent, "aws", attempt, tx.Admit)
			}
			control.DefiniteFailure = func(attempt core.AWSLaunchAttempt) error {
				return tx.RejectAttempt(fixedAWSLeaseKind, attempt.ClientToken, control.TerminalRejection)
			}
			fmt.Fprintf(b.RT.Stderr, "provisioning provider=aws lease=%s slug=%s class=%s preferred_type=%s region=%s keep=%v market=%s strategy=%s fixed=true\n", leaseID, intent.Slug, cfg.Class, cfg.ServerType, cfg.AWSRegion, req.Keep, cfg.Capacity.Market, cfg.Capacity.Strategy)
			server, next, err := client.CreateServerWithFallbackControl(ctx, cfg, publicKey, leaseID, intent.Slug, req.Keep, func(format string, args ...any) { fmt.Fprintf(b.RT.Stderr, format, args...) }, control)
			if err != nil {
				if control.TerminalRejection && control.PinnedAttempt == nil {
					return core.Server{}, core.Exit(4, "lease_id_conflict: fixed AWS lease %s terminated after %v", leaseID, err)
				}
				return core.Server{}, err
			}
			resolvedCfg = next
			return annotateAWSServerRegion(server, resolvedCfg.AWSRegion), nil
		}, PrepareAccess: func(ctx context.Context, tx *core.FixedTransaction, server core.Server) (core.LeaseTarget, error) {
			claim, intent := tx.Claim, tx.Claim.FixedCreateIntent
			if err := validateFixedAWSServer(server, leaseID, intent.Slug, fingerprint, accountID); err != nil {
				return core.LeaseTarget{}, err
			}
			pinned, err := fixedAWSAttemptFromIntent(intent)
			if err != nil || pinned == nil {
				return core.LeaseTarget{}, core.Exit(4, "lease_id_conflict: fixed AWS lease %s has no valid durable launch attempt after provisioning", leaseID)
			}
			if err := validateFixedAWSAttemptServer(server, leaseID, *pinned); err != nil {
				return core.LeaseTarget{}, err
			}
			if claim.CloudID == "" {
				if err := tx.Bind(core.FixedResourceBinding{CloudID: server.CloudID, ImmutableID: server.ImmutableID, Labels: server.Labels}); err != nil {
					return core.LeaseTarget{}, err
				}
			} else if err := validateExactAWSClaim(server, leaseID, *claim); err != nil {
				return core.LeaseTarget{}, err
			}
			serverClient, err := newAWSClient(ctx, resolvedCfg)
			if err != nil {
				return core.LeaseTarget{}, err
			}
			server, err = serverClient.WaitForServer(ctx, server.CloudID, resolvedCfg.AWSSSHTransport != core.AWSSSHTransportSSM)
			if err != nil {
				return core.LeaseTarget{}, err
			}
			server = annotateAWSServerRegion(server, resolvedCfg.AWSRegion)
			if err := validateExactAWSClaim(server, leaseID, *claim); err != nil {
				return core.LeaseTarget{}, err
			}
			if err := validateFixedAWSServer(server, leaseID, intent.Slug, fingerprint, accountID); err != nil {
				return core.LeaseTarget{}, err
			}
			if err := validateFixedAWSAttemptServer(server, leaseID, *pinned); err != nil {
				return core.LeaseTarget{}, err
			}
			target := sshTargetForBootstrap(resolvedCfg, server, leaseID, intent.Slug)
			ctx = core.WithCheckpointReadinessLifetime(ctx, server)
			if err := waitAWSAcquireReady(ctx, func(ctx context.Context) error {
				if err := core.CheckCheckpointReadinessLifetime(ctx, server); err != nil {
					return err
				}
				return serverClient.CheckAcquireState(ctx, server.CloudID)
			}, func(ctx context.Context) error {
				return core.WaitForDirectBootstrap(ctx, resolvedCfg, server, &target, core.BootstrapWaitTimeout(resolvedCfg), func(ctx context.Context, target *core.SSHTarget, _ time.Duration) error {
					return bootstrapAWSWindowsDesktop(ctx, resolvedCfg, target, publicKey, b.RT.Stderr)
				})
			}); err != nil {
				return core.LeaseTarget{}, err
			}
			server.Labels["state"] = "ready"
			if err := serverClient.SetTags(ctx, server.CloudID, server.Labels); err != nil {
				return core.LeaseTarget{}, fmt.Errorf("persist AWS fixed lease identity tags: %w", err)
			}
			claim.ProviderScope = providerScope
			return core.LeaseTarget{Server: server, SSH: target, LeaseID: leaseID}, nil
		}})
	return core.CompleteFixedAcquisition(acquired, err, req)
}

func fixedAWSLeaseMatches(servers []core.LeaseView, leaseID string) []core.Server {
	var matching []core.Server
	for _, server := range servers {
		if server.Labels["lease"] == leaseID {
			matching = append(matching, server)
		}
	}
	return matching
}

func validateFixedAWSServer(server core.Server, leaseID, slug, fingerprint, accountID string) error {
	if server.CloudID == "" || !isCrabboxAWSLease(server) || server.Labels["lease"] != leaseID ||
		core.NormalizeLeaseSlug(server.Labels["slug"]) != slug ||
		server.Labels["fixed_intent_sha256"] != fingerprint ||
		server.Labels["aws_account_id"] != accountID {
		return core.Exit(4, "lease_id_conflict: AWS resource for lease %s does not match its fixed create intent", leaseID)
	}
	return nil
}

func validateFixedAWSAttemptServer(server core.Server, leaseID string, attempt core.AWSLaunchAttempt) error {
	if err := core.ValidateAWSFixedAttemptAttestation(server.Labels, attempt); err != nil {
		return core.Exit(4, "lease_id_conflict: AWS resource for lease %s does not match its durable launch attempt: %v", leaseID, err)
	}
	if strings.TrimSpace(server.ServerType.Name) != strings.TrimSpace(attempt.ServerType) ||
		awsServerRegion(server) != strings.TrimSpace(attempt.Region) ||
		strings.TrimSpace(server.Labels["provider_key"]) != core.ProviderKeyForLease(leaseID) ||
		strings.TrimSpace(server.Labels["aws_key_pair_id"]) != strings.TrimSpace(attempt.KeyPairID) ||
		strings.TrimSpace(server.HostID) != strings.TrimSpace(attempt.HostID) {
		return core.Exit(4, "lease_id_conflict: AWS resource for lease %s provider identity does not match its durable launch attempt", leaseID)
	}
	if err := validateFixedAWSAttemptProviderMetadata(server, attempt); err != nil {
		return core.Exit(4, "lease_id_conflict: AWS resource for lease %s provider metadata does not match its durable launch attempt: %v", leaseID, err)
	}
	return nil
}

func validateFixedAWSAttemptProviderMetadata(server core.Server, attempt core.AWSLaunchAttempt) error {
	metadata := server.ProviderMetadata
	require := func(key, expected string) error {
		if strings.TrimSpace(expected) == "" {
			return nil
		}
		actual, ok := metadata[key].(string)
		if !ok || strings.TrimSpace(actual) != strings.TrimSpace(expected) {
			return fmt.Errorf("%s=%q, want %q", key, actual, expected)
		}
		return nil
	}
	if err := require("region", attempt.Region); err != nil {
		return err
	}
	if err := require("availabilityZone", attempt.AvailabilityZone); err != nil {
		return err
	}
	if err := require("subnetID", attempt.SubnetID); err != nil {
		return err
	}
	if err := require("imageID", attempt.ImageID); err != nil {
		return err
	}
	if err := require("market", attempt.Market); err != nil {
		return err
	}
	groups, ok := metadata["securityGroupIDs"].([]string)
	if !ok || !slices.Contains(groups, attempt.SecurityGroupID) {
		return fmt.Errorf("securityGroupIDs=%v do not contain %q", groups, attempt.SecurityGroupID)
	}
	return nil
}

func fixedAWSAttemptFromIntent(intent *core.FixedCreateIntent) (*core.AWSLaunchAttempt, error) {
	return core.ReadFixedAttempt[core.AWSLaunchAttempt](intent, core.FixedAttemptFormat{JSONKey: "aws",
		Required: []string{"region", "serverType", "imageID", "securityGroupID", "clientToken", "parametersSHA256"},
	})
}

func (b *awsLeaseBackend) Resolve(ctx context.Context, req core.ResolveRequest) (core.LeaseTarget, error) {
	if strings.HasPrefix(req.ID, "i-") {
		var lastErr error
		for _, cfg := range awsRegionConfigs(b.Cfg) {
			client, err := newAWSClient(ctx, cfg)
			if err != nil {
				return core.LeaseTarget{}, err
			}
			server, err := client.GetServer(ctx, req.ID)
			if err != nil {
				lastErr = err
				if isAWSResolveNotFound(err) {
					continue
				}
				return core.LeaseTarget{}, err
			}
			server = annotateAWSServerRegion(server, cfg.AWSRegion)
			cfg = awsConfigForServer(cfg, server)
			if !isCrabboxAWSLease(server) {
				return core.LeaseTarget{}, core.Exit(4, "lease/server not found: %s (instance exists but is not Crabbox-managed)", req.ID)
			}
			leaseID := core.Blank(server.Labels["lease"], req.ID)
			target := awsSSHTarget(cfg, server, server.PublicNet.IPv4.IP)
			return b.ResolvedLeaseTarget(server, target, leaseID, req.ReleaseOnly && !req.CheckpointAccess)
		}
		if lastErr != nil {
			return core.LeaseTarget{}, lastErr
		}
	}
	servers, err := b.listAcrossRegions(ctx)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if req.ReleaseOnly && core.IsCanonicalLeaseID(req.ID) {
		claim, exists, err := core.ReadLeaseClaimWithPresence(req.ID)
		if err != nil {
			return core.LeaseTarget{}, err
		}
		if exists && claim.FixedCreateIntent != nil && claim.FixedCreateIntent.State == fixedAWSIntentReleased {
			return b.resolveTerminalRelease(ctx, req, claim, servers)
		}
	}
	if server, leaseID, err := core.FindServerByAlias(servers, req.ID); err != nil {
		return core.LeaseTarget{}, err
	} else if leaseID != "" {
		cfg := awsConfigForServer(b.Cfg, server)
		target := awsSSHTarget(cfg, server, server.PublicNet.IPv4.IP)
		return b.ResolvedLeaseTarget(server, target, leaseID, req.ReleaseOnly && !req.CheckpointAccess)
	}
	return core.LeaseTarget{}, core.Exit(4, "lease/server not found: %s", req.ID)
}

func (b *awsLeaseBackend) ResolveRunLeaseUnderClaim(ctx context.Context, req core.ResolveRequest, original core.LeaseClaim) (core.LeaseTarget, error) {
	// The held claim already identifies the instance and region. Reuse the
	// direct resolver without inventory discovery or cross-region fallback.
	bound := *b
	bound.Cfg = awsConfigForServer(b.Cfg, core.Server{Labels: original.Labels})
	bound.Cfg.Capacity.Regions = nil
	req.ID = original.CloudID
	lease, err := bound.Resolve(ctx, req)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	// Fixed leases retain their acquired/account fence. Ordinary run admission
	// uses the endpoint policy, which preserves absent historical cleanup identity.
	if original.Provider == core.FixedAWSClaimProvider || original.FixedCreateIntent != nil {
		if err := bound.AuthorizeStatusTouchClaim(ctx, lease, original); err != nil {
			return core.LeaseTarget{}, err
		}
	}
	return lease, nil
}

func isCrabboxAWSLease(server core.Server) bool {
	labels := server.Labels
	return labels != nil &&
		labels["crabbox"] == "true" &&
		labels["created_by"] == "crabbox" &&
		labels["provider"] == "aws" &&
		core.IsCanonicalLeaseID(labels["lease"]) &&
		strings.TrimSpace(labels["slug"]) != ""
}

func (b *awsLeaseBackend) List(ctx context.Context, req core.ListRequest) ([]core.LeaseView, error) {
	_ = req
	return b.listAcrossRegions(ctx)
}

func (b *awsLeaseBackend) CheckpointSourceAbsent(ctx context.Context, req core.CheckpointSourceRequest) (bool, error) {
	cfg := b.Cfg
	cfg.AWSRegion = req.Resource.Image.Region
	if cfg.AWSRegion == "" || req.AccountID == "" {
		return false, core.Exit(2, "checkpoint source account or region is missing; retain operation")
	}
	client, err := newAWSClient(ctx, cfg)
	if err != nil {
		return false, err
	}
	account, err := client.CallerAccountID(ctx)
	if err != nil {
		return false, err
	}
	if account != req.AccountID {
		return false, core.Exit(2, "checkpoint source account changed")
	}
	source, err := client.GetServer(ctx, req.Capture.SourceID)
	if err != nil {
		var missing core.ExitError
		var apiErr smithy.APIError
		if errors.As(err, &missing) && missing.Code == 4 || errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound" {
			return true, nil
		}
		return false, err
	}
	if source.CloudID != req.Capture.SourceID {
		return false, core.Exit(2, "checkpoint source identity changed")
	}
	return source.Status == "terminated", nil
}

func (b *awsLeaseBackend) Doctor(ctx context.Context, _ core.DoctorRequest) (core.DoctorResult, error) {
	client, err := newAWSClient(ctx, b.Cfg)
	if err != nil {
		return core.DoctorResult{}, err
	}
	servers, err := client.ListCrabboxServers(ctx)
	if err != nil {
		return core.DoctorResult{}, err
	}
	result := core.InventoryDoctorResult("aws", len(servers))
	result.Message += fmt.Sprintf(" region=%s default_type=%s", b.Cfg.AWSRegion, b.Cfg.ServerType)
	result.Checks = append(result.Checks, core.DoctorCheck{
		Status:  "ok",
		Check:   "provider",
		Message: result.Message,
		Details: map[string]string{
			"provider":     "aws",
			"region":       b.Cfg.AWSRegion,
			"default_type": b.Cfg.ServerType,
		},
	})
	result.Checks = append(result.Checks, client.CapacityDoctorChecks(ctx, b.Cfg)...)
	return result, nil
}

func (b *awsLeaseBackend) ReleaseLease(ctx context.Context, req core.ReleaseLeaseRequest) error {
	_, err := b.ReleaseLeaseWithOutcome(ctx, req)
	return err
}

func (b *awsLeaseBackend) ReleaseLeaseWithOutcome(ctx context.Context, req core.ReleaseLeaseRequest) (core.ReleaseLeaseOutcome, error) {
	var outcome core.ReleaseLeaseOutcome
	err := b.releaseLease(ctx, req, &outcome)
	return outcome, err
}

func (b *awsLeaseBackend) releaseLease(ctx context.Context, req core.ReleaseLeaseRequest, outcome *core.ReleaseLeaseOutcome) error {
	if !isCrabboxAWSLease(req.Lease.Server) || req.Lease.LeaseID != req.Lease.Server.Labels["lease"] {
		return core.Exit(4, "refusing to release AWS instance %s without matching canonical Crabbox ownership tags", req.Lease.Server.DisplayID())
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(req.Lease.LeaseID)
	if err != nil {
		return err
	}
	snapshot, _, _ := core.ServerLeaseClaimSnapshot(req.Lease.Server)
	if (claim.FixedCreateIntent != nil && claim.FixedCreateIntent.State == fixedAWSIntentReleased) ||
		(snapshot.FixedCreateIntent != nil && snapshot.FixedCreateIntent.State == fixedAWSIntentReleased) ||
		req.Lease.Server.Status == fixedAWSIntentReleased {
		return b.releaseTerminalReceipt(ctx, req, outcome)
	}
	if strings.TrimSpace(req.Lease.Server.Labels["fixed_intent_sha256"]) != "" && (!exists || !fixedAWSLeaseKind.IsFixedClaim(claim)) {
		return core.Exit(4, "refusing to release fixed AWS lease %s without its durable create intent", req.Lease.LeaseID)
	}
	exact, err := requireExactAWSClaim(req.Lease.Server, req.Lease.LeaseID)
	if err != nil {
		return err
	}
	if err := core.AuthorizeCheckpointRelease(exact, req.CheckpointID); err != nil {
		return err
	}
	releaseCfg := awsConfigForServer(b.Cfg, req.Lease.Server)
	if fixedAWSLeaseKind.IsFixedClaim(exact) {
		return core.DeleteFixedResource(ctx, fixedAWSLeaseKind, exact, core.FixedLeaseOperations[core.Server]{
			ObserveExact: func(ctx context.Context, tx *core.FixedTransaction, _ core.FixedObserveMode) (core.FixedObservation[core.Server], error) {
				if err := core.AuthorizeCheckpointRelease(*tx.Claim, req.CheckpointID); err != nil {
					return core.FixedObservation[core.Server]{}, err
				}
				if err := validateExactAWSClaim(req.Lease.Server, req.Lease.LeaseID, *tx.Claim); err != nil {
					return core.FixedObservation[core.Server]{}, err
				}
				return core.FixedObservation[core.Server]{Candidates: []core.Server{req.Lease.Server}}, nil
			},
			DeleteExact: func(ctx context.Context, tx *core.FixedTransaction, server core.Server) error {
				if releaseCfg.AWSSSHTransport != core.AWSSSHTransportSSM && req.GuardedRemoteCleanup != nil {
					req.GuardedRemoteCleanup(ctx, req.Lease)
				}
				err := deleteReleaseServer(ctx, awsConfigForServer(b.Cfg, server), server, *tx.Claim, b.RT.Stderr)
				outcome.Terminal = awsProviderCleanupTerminal(err)
				return err
			},
		})
	}
	var providerKeyErr error
	if err := core.RemoveLeaseClaimIfUnchangedAfter(req.Lease.LeaseID, exact, func() error {
		if err := core.AuthorizeCheckpointRelease(exact, req.CheckpointID); err != nil {
			return err
		}
		if releaseCfg.AWSSSHTransport != core.AWSSSHTransportSSM && req.GuardedRemoteCleanup != nil {
			req.GuardedRemoteCleanup(ctx, req.Lease)
		}
		if err := deleteReleaseServer(ctx, releaseCfg, req.Lease.Server, exact, b.RT.Stderr); err != nil {
			if awsProviderCleanupTerminal(err) {
				outcome.Terminal = true
				providerKeyErr = err
				return nil
			}
			return err
		}
		outcome.Terminal = true
		return nil
	}); err != nil {
		return err
	}
	return providerKeyErr
}

func (b *awsLeaseBackend) ReleaseLeaseMessage(lease core.LeaseTarget) string {
	return fmt.Sprintf("deleted lease=%s server=%s name=%s", lease.LeaseID, lease.Server.DisplayID(), lease.Server.Name)
}

func (b *awsLeaseBackend) RetainLeaseClaimAfterRelease(lease core.LeaseTarget) bool {
	retained, err := b.retainLeaseClaimAfterRelease(lease, core.LeaseClaim{})
	return retained || err != nil
}

func (b *awsLeaseBackend) RetainLeaseClaimAfterReleaseWithClaim(lease core.LeaseTarget, previous core.LeaseClaim) (bool, error) {
	return b.retainLeaseClaimAfterRelease(lease, previous)
}

func (b *awsLeaseBackend) retainLeaseClaimAfterRelease(lease core.LeaseTarget, previous core.LeaseClaim) (bool, error) {
	serverFingerprint := strings.TrimSpace(lease.Server.Labels["fixed_intent_sha256"])
	return fixedAWSLeaseKind.RetainClaimAfterRelease(lease.LeaseID, previous, serverFingerprint != "", func(claim core.LeaseClaim) error {
		return validateAWSTerminalReceipt(claim, lease.LeaseID)
	}, func(claim core.LeaseClaim) error {
		if serverFingerprint != "" && serverFingerprint != claim.FixedCreateIntent.Fingerprint {
			return core.Exit(4, "lease_id_conflict: fixed AWS lease %s server tag differs from its terminal tombstone", lease.LeaseID)
		}
		return nil
	})
}

func (b *awsLeaseBackend) Cleanup(ctx context.Context, req core.CleanupRequest) error {
	servers, err := b.List(ctx, core.ListRequest{Options: req.Options})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, server := range servers {
		if !isCrabboxAWSLease(server) {
			fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=canonical Crabbox ownership tags missing\n", server.DisplayID(), server.Name)
			continue
		}
		shouldDelete, reason := core.ShouldCleanupServer(server, now)
		if !shouldDelete {
			fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=%s\n", server.DisplayID(), server.Name, reason)
			continue
		}
		if req.DryRun {
			fmt.Fprintf(b.RT.Stderr, "delete server id=%s name=%s\n", server.DisplayID(), server.Name)
			continue
		}
		claim, claimErr := requireExactAWSClaim(server, server.Labels["lease"])
		if claimErr != nil {
			fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=exact local claim missing or stale\n", server.DisplayID(), server.Name)
			continue
		}
		cfg := awsConfigForServer(b.Cfg, server)
		client, err := newAWSClient(ctx, cfg)
		if err != nil {
			return err
		}
		if matches, err := awsClaimMatchesCurrentAccount(ctx, client, claim); err != nil {
			return fmt.Errorf("verify AWS cleanup account for %s: %w", server.DisplayID(), err)
		} else if !matches && strings.TrimSpace(claim.Labels["aws_account_id"]) != "" {
			fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=current AWS account differs from exact local claim\n", server.DisplayID(), server.Name)
			continue
		}
		live, err := client.GetServer(ctx, server.CloudID)
		if err != nil {
			if isAWSResolveNotFound(err) {
				cleanupKeyID, keyErr := resolveAWSCleanupKeyID(ctx, client, server, claim)
				if keyErr != nil {
					if core.IsAWSCleanupKeyOwnershipError(keyErr) {
						fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=%v\n", server.DisplayID(), server.Name, keyErr)
						continue
					}
					return fmt.Errorf("re-read AWS cleanup key for missing instance %s: %w", server.DisplayID(), keyErr)
				}
				if err := finalizeAWSKeyRecovery(ctx, client, cfg, claim, cleanupKeyID, nil); err != nil {
					return err
				}
				fmt.Fprintf(b.RT.Stderr, "delete missing server recovery id=%s name=%s\n", server.DisplayID(), server.Name)
				continue
			}
			return fmt.Errorf("re-read AWS cleanup candidate %s: %w", server.DisplayID(), err)
		}
		if err := validateAWSCleanupLiveServer(server, live); err != nil {
			fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=%v\n", server.DisplayID(), server.Name, err)
			continue
		}
		if shouldDelete, reason := core.ShouldCleanupServer(live, now); !shouldDelete {
			fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=live instance %s\n", server.DisplayID(), server.Name, reason)
			continue
		}
		cleanupKeyID, err := resolveAWSCleanupKeyID(ctx, client, live, claim)
		if err != nil {
			if core.IsAWSCleanupKeyOwnershipError(err) {
				fmt.Fprintf(b.RT.Stderr, "skip server id=%s name=%s reason=%v\n", server.DisplayID(), server.Name, err)
				continue
			}
			return fmt.Errorf("re-read AWS cleanup key %s: %w", core.ServerProviderKey(live), err)
		}
		fmt.Fprintf(b.RT.Stderr, "delete server id=%s name=%s\n", live.DisplayID(), live.Name)
		if err := deleteClaimedAWSServerWithClient(ctx, client, cfg, live, claim, cleanupKeyID); err != nil {
			return err
		}
	}
	return b.cleanupOrphanedAWSClaims(ctx, req.DryRun)
}

func (b *awsLeaseBackend) listAcrossRegions(ctx context.Context) ([]core.LeaseView, error) {
	var all []core.LeaseView
	for _, cfg := range awsRegionConfigs(b.Cfg) {
		client, err := newAWSClient(ctx, cfg)
		if err != nil {
			return nil, err
		}
		servers, err := client.ListCrabboxServers(ctx)
		if err != nil {
			return nil, err
		}
		for _, server := range servers {
			all = append(all, annotateAWSServerRegion(server, cfg.AWSRegion))
		}
	}
	return all, nil
}

func chooseAWSRegion(ctx context.Context, cfg core.Config, stderr io.Writer) core.Config {
	if cfg.Provider != "aws" || cfg.Capacity.Market != "spot" || len(cfg.Capacity.Regions) < 2 {
		return cfg
	}
	client, err := core.NewAWSClient(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "warning: spot placement score unavailable: %v\n", err)
		return cfg
	}
	scores, err := client.SpotPlacementScores(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "warning: spot placement score unavailable: %v\n", err)
		return cfg
	}
	if len(scores) == 0 {
		return cfg
	}
	best := ""
	if scores[0].Region != nil {
		best = *scores[0].Region
	}
	score := int32(0)
	if scores[0].Score != nil {
		score = *scores[0].Score
	}
	if best != "" && best != cfg.AWSRegion {
		fmt.Fprintf(stderr, "selected aws region=%s spot_score=%d previous=%s\n", best, score, cfg.AWSRegion)
		cfg.AWSRegion = best
	}
	return cfg
}

var newAWSClient = func(ctx context.Context, cfg core.Config) (awsClient, error) {
	return core.NewAWSClient(ctx, cfg)
}

var ensureAWSSSHCIDRs = core.EnsureAWSSSHCIDRs

// bootstrapSSHHost returns the address used for the acquisition readiness probe.
// Strict Tailscale mode cannot fall back to the public address, which can be
// unreachable from same-account EC2 operators even after cloud-init succeeds.
func bootstrapSSHHost(cfg core.Config, publicIP, leaseID, slug string) string {
	if cfg.Network != core.NetworkTailscale || !cfg.Tailscale.Enabled {
		return publicIP
	}
	hostname := strings.TrimSpace(cfg.Tailscale.Hostname)
	if hostname == "" {
		hostname = core.RenderTailscaleHostname(cfg.Tailscale.HostnameTemplate, leaseID, slug, cfg.Provider)
	}
	if hostname == "" {
		return publicIP
	}
	return hostname
}

func sshTargetForBootstrap(cfg core.Config, server core.Server, leaseID, slug string) core.SSHTarget {
	return awsSSHTarget(cfg, server, bootstrapSSHHost(cfg, server.PublicNet.IPv4.IP, leaseID, slug))
}

func awsSSHTarget(cfg core.Config, server core.Server, directHost string) core.SSHTarget {
	if cfg.AWSSSHTransport != core.AWSSSHTransportSSM {
		return core.SSHTargetFromConfig(cfg, directHost)
	}
	target := core.SSHTargetFromConfig(cfg, server.CloudID)
	target.NoControlMaster = true
	target.SSHConfigProxy = true
	paths, dependencyErr := resolveAWSSSMExecutables()
	target.PrepareConnection = func(ctx context.Context) error {
		if dependencyErr != nil {
			return dependencyErr
		}
		return paths.verify(ctx)
	}
	if dependencyErr == nil {
		target.ProxyCommand = awsSSMProxyCommand(cfg.AWSRegion, paths)
	} else {
		// Every SSH entry point must fail closed, including command renderers.
		target.ProxyCommand = core.SSHProxyCommand("/bin/sh", "-c", "exit 1")
	}
	target.ReadinessErrorPatterns = []core.SSHReadinessErrorPattern{
		{Fragment: "aws: not found", Message: "AWS SSM SSH transport requires the AWS CLI in PATH"},
		{Fragment: "SessionManagerPlugin is not found", Message: "AWS SSM SSH transport requires the Session Manager plugin"},
		{Fragment: "AccessDeniedException", Message: "AWS SSM SSH transport was denied by AWS; check ssm:StartSession and ssmmessages:OpenDataChannel permissions"},
	}
	return target
}

func awsSSMProxyCommand(region string, paths awsSSMExecutables) string {
	words := []string{
		strings.ReplaceAll(paths.aws, "%", "%%"), "ssm", "start-session",
		"--target", "%h",
		"--document-name", "AWS-StartSSHSession",
		"--parameters", "portNumber=%p",
	}
	if region = strings.TrimSpace(region); region != "" {
		words = append(words, "--region", strings.ReplaceAll(region, "%", "%%"))
	}
	// AWS CLI discovers the plugin by name. Pin its directory before the
	// original PATH inside a POSIX shell, after the login shell's startup.
	// Credentials remain inherited environment; none are serialized here.
	searchPath := filepath.Dir(paths.plugin) + ":" + paths.searchPath
	command := "PATH=" + core.SSHProxyCommand(strings.ReplaceAll(searchPath, "%", "%%")) + " exec " + core.SSHProxyCommand(words...)
	return core.SSHProxyCommand("/bin/sh", "-c", command)
}

var bootstrapAWSWindowsDesktop = core.BootstrapAWSWindowsDesktop

func deleteReleaseServer(ctx context.Context, cfg core.Config, server core.Server, claim core.LeaseClaim, stderr io.Writer) error {
	if !isCrabboxAWSLease(server) {
		return core.Exit(4, "refusing to delete AWS instance %s without canonical Crabbox ownership tags", server.DisplayID())
	}
	client, err := newAWSClient(ctx, cfg)
	if err != nil {
		return err
	}
	if cfg.AWSSSHTransport == core.AWSSSHTransportSSM {
		matches, err := awsClaimMatchesCurrentAccount(ctx, client, claim)
		if err != nil {
			return fmt.Errorf("verify AWS SSM teardown account: %w", err)
		}
		if !matches {
			return core.Exit(4, "refusing AWS SSM teardown because the current account does not match the exact local claim")
		}
	}
	return deleteAWSReleaseServerWithClient(ctx, client, cfg, server, claim, stderr)
}

func deleteAWSReleaseServerWithClient(ctx context.Context, client awsClient, cfg core.Config, server core.Server, claim core.LeaseClaim, stderr io.Writer) error {
	return teardownAWSServerWithClient(ctx, client, cfg, claim.LeaseID, server.CloudID, false, true, func() error {
		keyName := core.ServerProviderKey(server)
		if !core.ValidCrabboxProviderKey(keyName) {
			fmt.Fprintf(stderr, "skip provider key name=%s reason=not a canonical Crabbox provider key\n", keyName)
			return nil
		}
		if strings.TrimSpace(claim.Labels["aws_key_pair_id"]) == "" {
			fmt.Fprintf(stderr, "skip provider key name=%s reason=no retained immutable key identity\n", keyName)
			return nil
		}
		cleanupKeyID, err := resolveAWSCleanupKeyID(ctx, client, server, claim)
		if err != nil {
			if core.IsAWSCleanupKeyOwnershipError(err) {
				fmt.Fprintf(stderr, "skip provider key name=%s reason=%v\n", keyName, err)
				return nil
			}
			return &awsProviderKeyCleanupError{keyName: core.ServerProviderKey(server), err: err}
		}
		if cleanupKeyID == "" {
			return nil
		}
		if err := client.DeleteCleanupSSHKeyID(ctx, cleanupKeyID); err != nil {
			return &awsProviderKeyCleanupError{keyName: core.ServerProviderKey(server), err: err}
		}
		return nil
	})
}

func requireExactAWSClaim(server core.Server, expectedLeaseID string) (core.LeaseClaim, error) {
	claim, exists, err := core.ReadLeaseClaimWithPresence(expectedLeaseID)
	if err != nil {
		return core.LeaseClaim{}, err
	}
	if !exists {
		return core.LeaseClaim{}, core.Exit(2, "aws lease=%s has no exact local claim; refusing destructive operation", expectedLeaseID)
	}
	return claim, validateExactAWSClaim(server, expectedLeaseID, claim)
}

func validateExactAWSClaim(server core.Server, expectedLeaseID string, claim core.LeaseClaim) error {
	if claim.FixedCreateIntent != nil && claim.FixedCreateIntent.State == fixedAWSIntentReleased {
		return core.Exit(4, "lease_id_conflict: AWS lease %s is terminal; refusing another operation", expectedLeaseID)
	}
	if server.Provider != "aws" || !isCrabboxAWSLease(server) ||
		claim.LeaseID != expectedLeaseID ||
		!isAWSClaimProvider(claim.Provider) ||
		claim.CloudID == "" ||
		claim.CloudID != server.CloudID ||
		claim.Slug == "" ||
		claim.Slug != server.Labels["slug"] ||
		server.Labels["lease"] != expectedLeaseID ||
		awsServerRegion(server) == "" ||
		strings.TrimSpace(claim.Labels["aws_region"]) != awsServerRegion(server) {
		return core.Exit(2, "refusing to operate on AWS instance %s from a missing or stale exact local claim", server.DisplayID())
	}
	expectedProviderKey := strings.TrimSpace(claim.Labels["provider_key"])
	if expectedProviderKey == "" {
		expectedProviderKey = core.ProviderKeyForLease(expectedLeaseID)
	}
	if strings.TrimSpace(core.ServerProviderKey(server)) != expectedProviderKey {
		return core.Exit(2, "refusing to operate on AWS instance %s whose provider key differs from its exact local claim", server.DisplayID())
	}
	return nil
}

func deleteClaimedAWSServerWithClient(ctx context.Context, client awsClient, cfg core.Config, server core.Server, claim core.LeaseClaim, cleanupKeyID string) error {
	if err := core.AuthorizeCheckpointRelease(claim, ""); err != nil {
		return err
	}
	return finalizeAWSLeaseAfterCleanup(claim, func() error {
		if err := core.AuthorizeCheckpointRelease(claim, ""); err != nil {
			return err
		}
		notFoundTerminal := !fixedAWSLeaseKind.IsFixedClaim(claim) || claim.FixedCreateIntent.State != fixedAWSIntentPrepared
		return deleteAWSCleanupServerWithClient(ctx, client, cfg, server, cleanupKeyID, notFoundTerminal)
	})
}

func resolveAWSCleanupKeyID(ctx context.Context, client awsClient, server core.Server, claim core.LeaseClaim) (string, error) {
	keyName := core.ServerProviderKey(server)
	expectedKeyID := strings.TrimSpace(claim.Labels["aws_key_pair_id"])
	if !core.ValidCrabboxProviderKey(keyName) || expectedKeyID == "" {
		return "", nil
	}
	keyPairID, err := client.ResolveCleanupSSHKeyID(ctx, keyName)
	if err != nil || keyPairID == "" {
		return keyPairID, err
	}
	if keyPairID != expectedKeyID {
		return "", core.NewAWSCleanupKeyOwnershipError(fmt.Sprintf("AWS cleanup key %q identity %q does not match exact claim identity %q", keyName, keyPairID, expectedKeyID))
	}
	return keyPairID, nil
}

func awsClaimMatchesCurrentAccount(ctx context.Context, client awsClient, claim core.LeaseClaim) (bool, error) {
	expectedAccountID := strings.TrimSpace(claim.Labels["aws_account_id"])
	if expectedAccountID == "" {
		return false, nil
	}
	accountID, err := client.CallerAccountID(ctx)
	if err != nil {
		return false, err
	}
	return accountID == expectedAccountID, nil
}

func isAWSTerminalServer(server core.Server) bool {
	switch strings.ToLower(strings.TrimSpace(server.Status)) {
	case "shutting-down", "terminated":
		return true
	default:
		return false
	}
}

func (b *awsLeaseBackend) cleanupOrphanedAWSClaims(ctx context.Context, dryRun bool) error {
	claims, err := core.ListLeaseClaimsContext(ctx)
	if err != nil {
		return err
	}
	for _, claim := range claims {
		if !isAWSClaimProvider(claim.Provider) || !core.IsCanonicalLeaseID(claim.LeaseID) {
			continue
		}
		// Released receipts retain identity after provider cleanup. Canonical stop
		// retries any pending local SSH cleanup without repeating provider deletion.
		if claim.FixedCreateIntent != nil && claim.FixedCreateIntent.State == fixedAWSIntentReleased {
			continue
		}
		labels := claim.Labels
		if labels == nil || labels["lease"] != claim.LeaseID || labels["provider"] != "aws" || strings.TrimSpace(labels["aws_region"]) == "" ||
			!strings.HasPrefix(claim.CloudID, "i-") || !core.ValidCrabboxProviderKey(core.ServerProviderKey(core.Server{Labels: labels})) ||
			strings.TrimSpace(labels["aws_key_pair_id"]) == "" || strings.TrimSpace(labels["aws_account_id"]) == "" {
			continue
		}
		server := core.Server{CloudID: claim.CloudID, Provider: "aws", Name: claim.Slug, Labels: labels}
		client, err := newAWSClient(ctx, awsConfigForServer(b.Cfg, server))
		if err != nil {
			return err
		}
		matchesAccount, err := awsClaimMatchesCurrentAccount(ctx, client, claim)
		if err != nil {
			return fmt.Errorf("verify AWS account for orphaned claim %s: %w", claim.LeaseID, err)
		}
		if !matchesAccount {
			fmt.Fprintf(b.RT.Stderr, "skip orphaned AWS claim lease=%s reason=current AWS account differs from exact local claim\n", claim.LeaseID)
			continue
		}
		var terminal *core.Server
		if live, err := client.GetServer(ctx, claim.CloudID); err == nil {
			if !isAWSTerminalServer(live) {
				continue
			}
			terminal = &live
		} else if !isAWSResolveNotFound(err) {
			return fmt.Errorf("re-read orphaned AWS claim %s: %w", claim.LeaseID, err)
		}
		cleanupKeyID, err := resolveAWSCleanupKeyID(ctx, client, server, claim)
		if err != nil {
			if core.IsAWSCleanupKeyOwnershipError(err) {
				fmt.Fprintf(b.RT.Stderr, "skip orphaned AWS claim lease=%s reason=%v\n", claim.LeaseID, err)
				continue
			}
			return fmt.Errorf("re-read AWS cleanup key for orphaned claim %s: %w", claim.LeaseID, err)
		}
		if dryRun {
			fmt.Fprintf(b.RT.Stderr, "delete orphaned AWS key recovery lease=%s key=%s\n", claim.LeaseID, core.ServerProviderKey(server))
			continue
		}
		if err := finalizeAWSKeyRecovery(ctx, client, awsConfigForServer(b.Cfg, server), claim, cleanupKeyID, terminal); err != nil {
			return err
		}
		fmt.Fprintf(b.RT.Stderr, "delete orphaned AWS key recovery lease=%s key=%s\n", claim.LeaseID, core.ServerProviderKey(server))
	}
	return nil
}

func finalizeAWSKeyRecovery(ctx context.Context, client awsClient, cfg core.Config, claim core.LeaseClaim, cleanupKeyID string, terminal *core.Server) error {
	if terminal != nil {
		if !isAWSTerminalServer(*terminal) {
			return core.Exit(4, "AWS lease %s has no observed terminal instance", claim.LeaseID)
		}
		if err := validateExactAWSClaim(*terminal, claim.LeaseID, claim); err != nil {
			return err
		}
	} else if fixedAWSLeaseKind.IsFixedClaim(claim) && claim.FixedCreateIntent.State == fixedAWSIntentPrepared {
		// A new allocation can be temporarily invisible. Keep its cleanup authority
		// until full release succeeds or the exact instance is observed terminal.
		return core.Exit(4, "AWS lease %s instance visibility is unresolved; retaining its claim and key; retry when the exact instance is visible, or arrange operator recovery if it remains absent", claim.LeaseID)
	}
	if err := core.AuthorizeCheckpointRelease(claim, ""); err != nil {
		return err
	}
	return finalizeAWSLeaseAfterCleanup(claim, func() error {
		if err := core.AuthorizeCheckpointRelease(claim, ""); err != nil {
			return err
		}
		return teardownAWSServerWithClient(ctx, client, cfg, claim.LeaseID, claim.CloudID, true, true, func() error {
			return client.DeleteCleanupSSHKeyID(ctx, cleanupKeyID)
		})
	})
}

func isAWSClaimProvider(provider string) bool {
	return provider == "aws" || provider == core.FixedAWSClaimProvider
}

func deleteAWSCleanupServerWithClient(ctx context.Context, client awsClient, cfg core.Config, server core.Server, cleanupKeyID string, notFoundTerminal bool) error {
	return teardownAWSServerWithClient(ctx, client, cfg, server.Labels["lease"], server.CloudID, false, notFoundTerminal, func() error {
		if cleanupKeyID != "" {
			if err := client.DeleteCleanupSSHKeyID(ctx, cleanupKeyID); err != nil {
				return &awsProviderKeyCleanupError{keyName: core.ServerProviderKey(server), err: err}
			}
		}
		return nil
	})
}

func validateAWSCleanupLiveServer(expected, live core.Server) error {
	cloudID := strings.TrimSpace(expected.CloudID)
	if cloudID == "" || strings.TrimSpace(live.CloudID) != cloudID {
		return fmt.Errorf("live cloud id %q does not match cleanup candidate %q", live.CloudID, expected.CloudID)
	}
	if !isCrabboxAWSLease(live) {
		return errors.New("live instance no longer has canonical Crabbox ownership tags")
	}
	expectedLeaseID := strings.TrimSpace(expected.Labels["lease"])
	if liveLeaseID := strings.TrimSpace(live.Labels["lease"]); liveLeaseID != expectedLeaseID {
		return fmt.Errorf("live instance lease %q does not match cleanup candidate lease %q", liveLeaseID, expectedLeaseID)
	}
	expectedProviderKey := strings.TrimSpace(core.ServerProviderKey(expected))
	if liveProviderKey := strings.TrimSpace(core.ServerProviderKey(live)); liveProviderKey != expectedProviderKey {
		return fmt.Errorf("live instance provider key %q does not match cleanup candidate provider key %q", liveProviderKey, expectedProviderKey)
	}
	return nil
}

type awsProviderKeyCleanupError struct {
	keyName string
	err     error
}

func (e *awsProviderKeyCleanupError) Error() string {
	return fmt.Sprintf("deleted aws instance but failed to delete provider key %s; provider key may be orphaned: %v", e.keyName, e.err)
}

func (e *awsProviderKeyCleanupError) Unwrap() error { return e.err }

type awsSSMTeardownError struct {
	sessionErr  error
	providerErr error
}

func (e *awsSSMTeardownError) Error() string {
	return errors.Join(e.sessionErr, e.providerErr).Error()
}

func (e *awsSSMTeardownError) Unwrap() []error {
	if e.providerErr == nil {
		return []error{e.sessionErr}
	}
	return []error{e.sessionErr, e.providerErr}
}

func terminateOwnedAWSSMSessionsForTeardown(ctx context.Context, client awsClient, cfg core.Config, cloudID string) error {
	if cfg.AWSSSHTransport != core.AWSSSHTransportSSM {
		return nil
	}
	if err := client.TerminateOwnedSSMSessions(ctx, cloudID); err != nil {
		return fmt.Errorf("terminate owned AWS SSM sessions for %s: %w", cloudID, err)
	}
	return nil
}

func teardownAWSServerWithClient(ctx context.Context, client awsClient, cfg core.Config, leaseID, cloudID string, instanceAbsent, notFoundTerminal bool, cleanupKey func() error) error {
	var localErr error
	if cfg.AWSSSHTransport == core.AWSSSHTransportSSM && strings.TrimSpace(leaseID) != "" {
		if err := core.RemoveStoredTestboxConnectionArtifactsContext(ctx, leaseID); err != nil {
			localErr = fmt.Errorf("close local AWS SSM SSH connections for %s: %w", leaseID, err)
		}
	}
	sessionErr := terminateOwnedAWSSMSessionsForTeardown(ctx, client, cfg, cloudID)
	preDeleteErr := errors.Join(localErr, sessionErr)
	if !instanceAbsent {
		if err := client.DeleteServer(ctx, cloudID); err != nil && !(notFoundTerminal && isAWSTerminateNotFound(err)) {
			return joinAWSSSMTeardownError(preDeleteErr, fmt.Errorf("terminate AWS instance %s: %w", cloudID, err))
		}
	}
	return joinAWSSSMTeardownError(preDeleteErr, cleanupKey())
}

func joinAWSSSMTeardownError(sessionErr, providerErr error) error {
	if sessionErr == nil {
		return providerErr
	}
	return &awsSSMTeardownError{sessionErr: sessionErr, providerErr: providerErr}
}

func awsProviderCleanupTerminal(err error) bool {
	if err == nil {
		return true
	}
	var sessionErr *awsSSMTeardownError
	if errors.As(err, &sessionErr) {
		return false
	}
	var keyErr *awsProviderKeyCleanupError
	return errors.As(err, &keyErr)
}

func cleanupAWSCreatedResources(ctx context.Context, stderr io.Writer, cfg core.Config, leaseID, cloudID, keyPairID string) error {
	client, err := newAWSClient(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "warning: create aws cleanup client for %s region=%s: %v\n", cloudID, cfg.AWSRegion, err)
		return fmt.Errorf("create aws cleanup client for %s region=%s: %w", cloudID, cfg.AWSRegion, err)
	}
	if strings.TrimSpace(cloudID) == "" {
		if strings.TrimSpace(keyPairID) == "" {
			return nil
		}
		return client.DeleteCleanupSSHKeyID(ctx, keyPairID)
	}
	err = teardownAWSServerWithClient(ctx, client, cfg, leaseID, cloudID, false, false, func() error {
		if strings.TrimSpace(keyPairID) == "" {
			return nil
		}
		if err := client.DeleteCleanupSSHKeyID(ctx, keyPairID); err != nil {
			return fmt.Errorf("cleanup aws key pair %s after acquire failure: %w", keyPairID, err)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "warning: cleanup aws instance %s after acquire failure: %v\n", cloudID, err)
	}
	return err
}

func awsRegionConfigs(cfg core.Config) []core.Config {
	regions := uniqueAWSRegions(append([]string{cfg.AWSRegion}, cfg.Capacity.Regions...))
	if len(regions) == 0 {
		regions = []string{cfg.AWSRegion}
	}
	configs := make([]core.Config, 0, len(regions))
	for _, region := range regions {
		next := cfg
		next.AWSRegion = region
		configs = append(configs, next)
	}
	return configs
}

func uniqueAWSRegions(regions []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, region := range regions {
		region = strings.TrimSpace(region)
		if region == "" {
			continue
		}
		if _, ok := seen[region]; ok {
			continue
		}
		seen[region] = struct{}{}
		out = append(out, region)
	}
	return out
}

func awsServerRegion(server core.Server) string {
	if server.Labels == nil {
		return ""
	}
	return strings.TrimSpace(server.Labels["aws_region"])
}

func annotateAWSServerRegion(server core.Server, region string) core.Server {
	region = strings.TrimSpace(region)
	if region == "" {
		return server
	}
	if server.Labels == nil {
		server.Labels = map[string]string{}
	}
	if server.ProviderMetadata == nil {
		server.ProviderMetadata = map[string]any{}
	}
	server.ProviderMetadata["region"] = region
	if strings.TrimSpace(server.Labels["aws_region"]) == "" {
		server.Labels["aws_region"] = region
	}
	return server
}

func awsConfigForServer(cfg core.Config, server core.Server) core.Config {
	if region := awsServerRegion(server); region != "" {
		cfg.AWSRegion = region
	}
	cfg.AWSSSHTransport = core.AWSSSHTransportDirect
	if strings.TrimSpace(server.Labels["aws_ssh_transport"]) == core.AWSSSHTransportSSM {
		cfg.AWSSSHTransport = core.AWSSSHTransportSSM
	}
	return cfg
}

func isAWSResolveNotFound(err error) bool {
	var exitErr core.ExitError
	if core.AsExitError(err, &exitErr) && exitErr.Code == 4 {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "InvalidInstanceID.NotFound") ||
		strings.Contains(message, "aws instance not found")
}

func isAWSTerminateNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound" ||
		strings.Contains(err.Error(), "InvalidInstanceID.NotFound")
}

// Keep post-create validation inside the ordinary acquisition rollback owner.
// Fixed acquisitions already bind and validate the exact attempt's instance type.
func validateResourceConstrainedAWSServer(cfg core.Config, server core.Server) error {
	if cfg.Capacity.MinVCPUs == 0 && cfg.Capacity.MinMemoryMiB == 0 {
		return nil
	}
	if server.ServerType.Name == "" || server.ServerType.Name != cfg.ServerType {
		return core.Exit(5, "AWS resource-constrained acquisition returned unverified instance type %q for requested %q", server.ServerType.Name, cfg.ServerType)
	}
	return nil
}

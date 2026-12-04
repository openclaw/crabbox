package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

type fakeAWSClient struct {
	mu               sync.Mutex
	servers          []core.Server
	created          core.Server
	createCalls      int
	createSlugs      []string
	createCfg        core.Config
	createErr        error
	waitErr          error
	waitPublicIP     []bool
	acquireStateErr  error
	get              map[string]core.Server
	getErrs          map[string]error
	getErr           error
	getIDs           []string
	deletedInstances []string
	deleteServerErr  error
	terminatedSSM    []string
	terminateSSMErr  error
	teardownEvents   []string
	deletedKeys      []string
	deleteKeyErr     error
	validatedKeys    []string
	validateKeyErr   error
	resolvedKeyID    string
	accountID        string
	accountErr       error
	tagged           []string
	tagLabels        []map[string]string
	setTagsErr       error
	controlCreate    func(*core.AWSFixedCreateControl, core.Config, string, string) (core.Server, core.Config, error)
}

func (c *fakeAWSClient) ListCrabboxServers(context.Context) ([]core.Server, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]core.Server(nil), c.servers...), nil
}

func (c *fakeAWSClient) CreateServerWithFallback(_ context.Context, cfg core.Config, _, leaseID, slug string, _ bool, _ func(string, ...any)) (core.Server, core.Config, error) {
	c.createCalls++
	c.createSlugs = append(c.createSlugs, slug)
	if c.createErr != nil {
		return core.Server{}, core.Config{}, c.createErr
	}
	if c.created.CloudID == "" {
		c.created = awsTestServer("i-created", leaseID, slug, "us-east-1")
		if cfg.TTL > 0 {
			c.created.Labels["ttl_secs"] = fmt.Sprint(int(cfg.TTL.Seconds()))
		}
	}
	if c.created.Labels["provider_key"] == "" {
		c.created.Labels["provider_key"] = cfg.ProviderKey
	}
	if c.created.Labels["aws_key_pair_id"] == "" {
		c.created.Labels["aws_key_pair_id"] = "key-id-for-" + cfg.ProviderKey
	}
	if c.createCfg.AWSRegion == "" {
		c.createCfg = cfg
		c.createCfg.AWSRegion = "us-east-1"
	}
	return c.created, c.createCfg, nil
}

func (c *fakeAWSClient) CreateServerWithFallbackControl(ctx context.Context, cfg core.Config, publicKey, leaseID, slug string, keep bool, logf func(string, ...any), control *core.AWSFixedCreateControl) (core.Server, core.Config, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.controlCreate != nil {
		return c.controlCreate(control, cfg, leaseID, slug)
	}
	c.createCalls++
	c.createSlugs = append(c.createSlugs, slug)
	attempt := core.AWSLaunchAttempt{
		Region: cfg.AWSRegion, ServerType: cfg.ServerType, Market: cfg.Capacity.Market,
		ImageID: "ami-fixed", SecurityGroupID: "sg-fixed", KeyPairID: "key-id-for-" + cfg.ProviderKey,
		ClientToken: "fixed-token", ParametersSHA256: strings.Repeat("a", 64),
	}
	if control.BeforeAttempt != nil {
		if err := control.BeforeAttempt(attempt); err != nil {
			return core.Server{}, cfg, err
		}
	}
	server := fixedAWSTestServer(control, cfg, leaseID, slug, attempt)
	c.created = server
	c.servers = []core.Server{server}
	c.createCfg = cfg
	return server, cfg, nil
}

func (c *fakeAWSClient) WaitForServer(_ context.Context, _ string, requirePublicIP bool) (core.Server, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waitPublicIP = append(c.waitPublicIP, requirePublicIP)
	if c.waitErr != nil {
		return core.Server{}, c.waitErr
	}
	return c.created, nil
}

func (c *fakeAWSClient) CheckAcquireState(context.Context, string) error {
	return c.acquireStateErr
}

func (c *fakeAWSClient) GetServer(_ context.Context, id string) (core.Server, error) {
	c.getIDs = append(c.getIDs, id)
	if err := c.getErrs[id]; err != nil {
		return core.Server{}, err
	}
	if c.getErr != nil {
		return core.Server{}, c.getErr
	}
	if c.get != nil {
		if server, ok := c.get[id]; ok {
			return server, nil
		}
	}
	for _, server := range c.servers {
		if server.CloudID == id {
			return server, nil
		}
	}
	return core.Server{}, core.Exit(4, "aws instance not found: %s", id)
}

func (c *fakeAWSClient) DeleteServer(_ context.Context, id string) error {
	c.teardownEvents = append(c.teardownEvents, "instance")
	c.deletedInstances = append(c.deletedInstances, id)
	return c.deleteServerErr
}

func (c *fakeAWSClient) TerminateOwnedSSMSessions(_ context.Context, id string) error {
	c.teardownEvents = append(c.teardownEvents, "ssm")
	c.terminatedSSM = append(c.terminatedSSM, id)
	return c.terminateSSMErr
}

func (c *fakeAWSClient) DeleteSSHKey(_ context.Context, name string) error {
	c.deletedKeys = append(c.deletedKeys, name)
	return c.deleteKeyErr
}

func (c *fakeAWSClient) ResolveCleanupSSHKeyID(_ context.Context, name string) (string, error) {
	c.validatedKeys = append(c.validatedKeys, name)
	if c.validateKeyErr != nil {
		return "", c.validateKeyErr
	}
	if c.resolvedKeyID != "" {
		return c.resolvedKeyID, nil
	}
	return "key-id-for-" + name, nil
}

func (c *fakeAWSClient) DeleteCleanupSSHKeyID(_ context.Context, keyPairID string) error {
	c.teardownEvents = append(c.teardownEvents, "key")
	c.deletedKeys = append(c.deletedKeys, keyPairID)
	return c.deleteKeyErr
}

func (c *fakeAWSClient) CallerAccountID(context.Context) (string, error) {
	if c.accountErr != nil {
		return "", c.accountErr
	}
	if c.accountID != "" {
		return c.accountID, nil
	}
	return "123456789012", nil
}

func (c *fakeAWSClient) SetTags(_ context.Context, id string, labels map[string]string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tagged = append(c.tagged, id)
	c.tagLabels = append(c.tagLabels, maps.Clone(labels))
	if c.setTagsErr != nil {
		return c.setTagsErr
	}
	for i := range c.servers {
		if c.servers[i].CloudID == id {
			c.servers[i].Labels = maps.Clone(c.servers[i].Labels)
			maps.Copy(c.servers[i].Labels, labels)
		}
	}
	return nil
}

func (c *fakeAWSClient) CapacityDoctorChecks(context.Context, core.Config) []core.DoctorCheck {
	return nil
}

func (c *fakeAWSClient) SpotPlacementScores(context.Context, core.Config) ([]ec2types.SpotPlacementScore, error) {
	return nil, nil
}

func TestLeaseSSHAWSInvalidStateRootPreventsAcquireAndFallback(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		mode := "ordinary"
		if fixed {
			mode = "fixed"
		}
		for _, rootKind := range []string{"relative", "regular-file"} {
			t.Run(mode+"/"+rootKind, func(t *testing.T) {
				dirs := testutil.IsolateUserDirs(t)
				t.Chdir(dirs.Root)
				selected := "relative-state"
				wantError := "must be absolute"
				if rootKind == "regular-file" {
					selected = filepath.Join(dirs.Root, "state-file")
					if err := os.WriteFile(selected, []byte("benign state-root marker\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					wantError = selected
					if runtime.GOOS == "windows" && !fixed {
						wantError = "private directory path contains a symlink or non-directory component"
					}
				}
				t.Setenv("XDG_STATE_HOME", selected)
				before := snapshotAWSStateFixture(t, dirs.Root)
				fake := &fakeAWSClient{}
				oldClient := newAWSClient
				newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
				t.Cleanup(func() { newAWSClient = oldClient })
				backend := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
				req := core.AcquireRequest{Repo: core.Repo{Root: dirs.Root}}
				if fixed {
					req.RequestedLeaseID = "cbx_abcdef151607"
				}
				lease, err := backend.Acquire(t.Context(), req)
				if err == nil || !strings.Contains(err.Error(), wantError) {
					t.Fatalf("acquisition error=%v, want selected-root rejection containing %q", err, wantError)
				}
				if !reflect.DeepEqual(lease, core.LeaseTarget{}) {
					t.Fatal("invalid state root returned an acquired lease")
				}
				// Both fake create entrypoints encompass instance/key provisioning;
				// inventory/account reads are permitted but no mutation may begin.
				if fake.createCalls != 0 || len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 || len(fake.tagged) != 0 || len(fake.validatedKeys) != 0 {
					t.Fatal("invalid state root reached provider provisioning or cleanup")
				}
				if !reflect.DeepEqual(snapshotAWSStateFixture(t, dirs.Root), before) {
					t.Fatal("invalid state root changed isolated state, default config/home, or relative fallback paths")
				}
			})
		}
	}
}

type awsStateFixtureMetadata struct {
	Mode    os.FileMode
	Size    int64
	ModTime int64
}

func snapshotAWSStateFixture(t *testing.T, root string) map[string]awsStateFixtureMetadata {
	t.Helper()
	snapshot := make(map[string]awsStateFixtureMetadata)
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		snapshot[path] = awsStateFixtureMetadata{info.Mode(), info.Size(), info.ModTime().UnixNano()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestAWSAcquireCleansUpCreatedServerAndKeyOnIPFailure(t *testing.T) {
	testutil.IsolateUserDirs(t)
	ipErr := errors.New("ip unavailable")
	fake := &fakeAWSClient{
		created:   awsTestServer("i-created", "cbx_created", "created", "us-west-2"),
		createCfg: core.Config{Provider: "aws", AWSRegion: "us-west-2"},
		waitErr:   ipErr,
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", AWSRegion: "us-west-2"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.acquireOnce(context.Background(), false, "")
	if !errors.Is(err, ipErr) {
		t.Fatalf("err=%v, want IP failure", err)
	}
	if len(fake.deletedInstances) != 1 || fake.deletedInstances[0] != "i-created" {
		t.Fatalf("deleted instances=%v, want created instance cleanup", fake.deletedInstances)
	}
	if len(fake.deletedKeys) != 1 || fake.deletedKeys[0] != fake.created.Labels["aws_key_pair_id"] {
		t.Fatalf("deleted keys=%v, want immutable created key cleanup", fake.deletedKeys)
	}
}

func TestAWSFixedAcquireAllowsReleaseAfterReadinessFailure(t *testing.T) {
	for _, phase := range []string{"public IP", "SSH bootstrap", "EC2 terminal"} {
		t.Run(phase, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			fake := &fakeAWSClient{}
			t.Cleanup(installFixedAWSTestClient(t, fake))
			readinessErr := errors.New("readiness interrupted")
			bootstrapCalls, acquiredCalls := 0, 0
			bootstrapAWSWindowsDesktop = func(context.Context, core.Config, *core.SSHTarget, string, io.Writer) error {
				bootstrapCalls++
				return readinessErr
			}
			if phase == "public IP" {
				fake.waitErr = readinessErr
			}
			if phase == "EC2 terminal" {
				readinessErr = &core.AWSAcquireStateError{InstanceID: "i-created", State: "terminated", Reason: "Server.SpotInstanceTermination"}
				fake.acquireStateErr = readinessErr
			}
			cfg := fixedAWSTestConfig()
			req := core.AcquireRequest{
				Repo: core.Repo{Root: t.TempDir()}, Keep: true,
				RequestedLeaseID: "cbx_abcdef123485", RequestedSlug: "interrupted-readiness",
				OnAcquired: func(core.LeaseTarget) error { acquiredCalls++; return nil },
			}
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			if _, err := backend.Acquire(t.Context(), req); !errors.Is(err, readinessErr) {
				t.Fatalf("acquire error=%v, want interrupted readiness", err)
			}
			pending, err := core.ReadLeaseClaim(req.RequestedLeaseID)
			if err != nil {
				t.Fatal(err)
			}
			restarted := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			lease, err := restarted.Resolve(t.Context(), core.ResolveRequest{ID: req.RequestedLeaseID, ReleaseOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.AuthorizeStatusTouchClaim(t.Context(), lease, pending); err == nil || !strings.Contains(err.Error(), "no acquired fixed intent") {
				t.Fatalf("pending claim authorized normal use: %v", err)
			}
			if err := restarted.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: lease}); err != nil {
				t.Fatalf("release after %s failure: %v", phase, err)
			}
			if pending.CloudID != fake.created.CloudID || pending.FixedCreateIntent.State != fixedAWSIntentPrepared ||
				pending.Labels["aws_account_id"] != "123456789012" || pending.Labels["aws_region"] != cfg.AWSRegion ||
				pending.Labels["aws_key_pair_id"] != fake.created.Labels["aws_key_pair_id"] || pending.SSHHost != "" || pending.SSHPort != 0 {
				t.Fatalf("pending claim lost resource identity or published readiness: %+v", pending)
			}
			terminal, err := core.ReadLeaseClaim(req.RequestedLeaseID)
			if err != nil {
				t.Fatal(err)
			}
			assertAWSReceiptIdentity(t, terminal, pending)
			if err := validateAWSTerminalReceipt(terminal, req.RequestedLeaseID); err != nil {
				t.Fatal(err)
			}
			wantBootstrap := 0
			if phase == "SSH bootstrap" {
				wantBootstrap = 1
			}
			if fake.createCalls != 1 || bootstrapCalls != wantBootstrap || acquiredCalls != 0 || len(fake.tagged) != 0 ||
				len(fake.deletedInstances) != 1 || fake.deletedInstances[0] != pending.CloudID || len(fake.deletedKeys) != 1 {
				t.Fatalf("unexpected recovery effects: creates=%d bootstrap=%d acquired=%d tags=%v instances=%v keys=%v",
					fake.createCalls, bootstrapCalls, acquiredCalls, fake.tagged, fake.deletedInstances, fake.deletedKeys)
			}
		})
	}
}

func TestAWSFixedAcquireRejectsChangedCloudIDAfterIPWait(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	fake.controlCreate = func(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, slug string) (core.Server, core.Config, error) {
		fake.createCalls++
		attempt := fixedAWSTestAttempt(cfg)
		if err := control.BeforeAttempt(attempt); err != nil {
			return core.Server{}, cfg, err
		}
		created := fixedAWSTestServer(control, cfg, leaseID, slug, attempt)
		fake.servers = []core.Server{created}
		fake.created = created
		fake.created.CloudID = "i-copied-tags-after-wait"
		return created, cfg, nil
	}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123486", RequestedSlug: "bound-before-wait"}
	_, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req)
	if err == nil {
		t.Fatal("accepted a different instance with copied tags after IP wait")
	}
	claim, err := core.ReadLeaseClaim(req.RequestedLeaseID)
	if err != nil || claim.CloudID != fake.servers[0].CloudID || claim.FixedCreateIntent.State != fixedAWSIntentPrepared {
		t.Fatalf("post-wait replacement changed the bound claim: %+v err=%v", claim, err)
	}
	if len(fake.tagged) != 0 || fake.createCalls != 1 {
		t.Fatalf("post-wait replacement became ready: tags=%v creates=%d", fake.tagged, fake.createCalls)
	}
}

func TestAWSFixedAcquireReplaysSameLeaseAndRejectsIntentDrift(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	repo := t.TempDir()
	req := core.AcquireRequest{
		Repo: core.Repo{Root: repo}, Keep: true, RequestedLeaseID: "cbx_abcdef123456",
		RequestedCheckpointID: "chk_fixed_aws", RequestedSlug: "fixed-aws",
	}

	first := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := first.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Touch(context.Background(), core.TouchRequest{Lease: lease, State: "running"}); err != nil {
		t.Fatal(err)
	}
	// The command default is already resolved into req.Keep before acquisition.
	cfg.WarmupKeep = !cfg.WarmupKeep
	second := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	replayed, err := second.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if lease.LeaseID != req.RequestedLeaseID || replayed.Server.CloudID != lease.Server.CloudID || fake.createCalls != 1 {
		t.Fatalf("lease=%#v replay=%#v creates=%d", lease, replayed, fake.createCalls)
	}
	claim, err := core.ReadLeaseClaim(req.RequestedLeaseID)
	if err != nil || claim.FixedCreateIntent == nil || claim.FixedCreateIntent.CheckpointID != req.RequestedCheckpointID {
		t.Fatalf("fixed AWS checkpoint intent=%#v err=%v", claim.FixedCreateIntent, err)
	}
	for _, checkpointID := range []string{"chk_other_aws", ""} {
		drifted := req
		drifted.RequestedCheckpointID = checkpointID
		_, err := second.Acquire(context.Background(), drifted)
		if err == nil || !strings.Contains(err.Error(), req.RequestedCheckpointID) || !strings.Contains(err.Error(), core.Blank(checkpointID, "<none>")) {
			t.Fatalf("checkpoint drift=%q err=%v", checkpointID, err)
		}
		if fake.createCalls != 1 {
			t.Fatalf("creates=%d after checkpoint drift, want 1", fake.createCalls)
		}
	}
	for _, acquired := range []core.LeaseTarget{lease, replayed} {
		for _, want := range []string{"systemctl cat crabbox-workspace-ready.service", "test -f /run/crabbox/workspace-ready", "timeout 20m cloud-init status --wait", "/usr/local/bin/crabbox-ready"} {
			if !strings.Contains(acquired.SSH.ReadyCheck, want) {
				t.Fatalf("fixed AWS acquisition/replay ready check=%q, missing %q", acquired.SSH.ReadyCheck, want)
			}
		}
	}

	drifted := req
	drifted.RequestedSlug = "different-slug"
	if _, err := second.Acquire(context.Background(), drifted); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
		t.Fatalf("drift err=%v", err)
	}
	if fake.createCalls != 1 {
		t.Fatalf("creates=%d after drift, want 1", fake.createCalls)
	}

	duplicate := fake.servers[0]
	duplicate.CloudID = "i-fixed-duplicate"
	fake.servers = append(fake.servers, duplicate)
	if _, err := second.Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "multiple AWS resources") {
		t.Fatalf("duplicate err=%v", err)
	}
	if fake.createCalls != 1 {
		t.Fatalf("creates=%d after duplicate detection, want 1", fake.createCalls)
	}
}

func TestAWSFixedAcquireRejectsBoundIdentityDrift(t *testing.T) {
	for _, state := range []string{fixedAWSIntentPrepared, fixedAWSIntentAcquired} {
		for _, field := range []string{"instance ID", "provider key"} {
			t.Run(state+"/"+field, func(t *testing.T) {
				testutil.IsolateUserDirs(t)
				fake := &fakeAWSClient{}
				t.Cleanup(installFixedAWSTestClient(t, fake))
				cfg := fixedAWSTestConfig()
				req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123481", RequestedSlug: "identity-bound"}
				if state == fixedAWSIntentPrepared {
					fake.waitErr = errors.New("readiness interrupted")
				}
				_, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req)
				if !errors.Is(err, fake.waitErr) {
					t.Fatalf("initial acquisition: %v", err)
				}
				before, err := core.ReadLeaseClaim(req.RequestedLeaseID)
				if err != nil {
					t.Fatal(err)
				}
				impostor := fake.created
				impostor.Labels = maps.Clone(impostor.Labels)
				if field == "instance ID" {
					impostor.CloudID = "i-copied-fixed-tags"
				} else {
					impostor.Labels["provider_key"] = core.ProviderKeyForLease("cbx_abcdef987654")
				}
				fake.servers, fake.created, fake.waitErr = []core.Server{impostor}, impostor, nil
				if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req); err == nil {
					t.Fatal("accepted changed bound identity")
				}
				after, err := core.ReadLeaseClaim(req.RequestedLeaseID)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("rejected replay changed durable ownership: before=%+v after=%+v err=%v", before, after, err)
				}
				if fake.createCalls != 1 {
					t.Fatalf("replay creates=%d, want one original allocation", fake.createCalls)
				}
			})
		}
	}
}

func TestAWSFixedAcquireConflictsOnExplicitSSHCIDRDrift(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	repo := t.TempDir()
	req := core.AcquireRequest{Repo: core.Repo{Root: repo}, Keep: true, RequestedLeaseID: "cbx_abcdef123468", RequestedSlug: "cidr-drift"}
	firstCfg := fixedAWSTestConfig()
	firstCfg.AWSSSHCIDRs = []string{"198.51.100.10/32"}
	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, firstCfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	creates := fake.createCalls
	secondCfg := fixedAWSTestConfig()
	secondCfg.AWSSSHCIDRs = []string{"203.0.113.20/32"}
	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, secondCfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
		t.Fatalf("explicit CIDR drift err=%v", err)
	}
	if fake.createCalls != creates {
		t.Fatalf("explicit CIDR drift called create: before=%d after=%d", creates, fake.createCalls)
	}
}

func TestAWSFixedAcquireIgnoresDiscoveredUnpinnedSSHCIDRDrift(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	oldEnsure := ensureAWSSSHCIDRs
	detected := "198.51.100.10/32"
	var pinnedValues []bool
	ensureAWSSSHCIDRs = func(_ context.Context, cfg *core.Config) {
		pinnedValues = append(pinnedValues, cfg.AWSSSHCIDRsPinned)
		if len(cfg.AWSSSHCIDRs) == 0 {
			cfg.AWSSSHCIDRs = []string{detected}
		}
	}
	defer func() { ensureAWSSSHCIDRs = oldEnsure }()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123469", RequestedSlug: "cidr-discovered"}
	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	detected = "203.0.113.20/32"
	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(pinnedValues) != 2 || pinnedValues[0] || pinnedValues[1] {
		t.Fatalf("discovered CIDR pin states=%v, want two unpinned calls", pinnedValues)
	}
	if fake.createCalls != 1 || len(fake.servers) != 1 {
		t.Fatalf("discovered CIDR replay creates=%d resources=%d, want one", fake.createCalls, len(fake.servers))
	}
}

func TestAWSFixedAcquireConflictsOnCacheVolumeDrift(t *testing.T) {
	for _, test := range []struct {
		name    string
		leaseID string
		mutate  func(*core.CacheVolumeConfig)
	}{
		{name: "name", leaseID: "cbx_abcdef12347a", mutate: func(volume *core.CacheVolumeConfig) { volume.Name = "npm" }},
		{name: "key", leaseID: "cbx_abcdef12347b", mutate: func(volume *core.CacheVolumeConfig) { volume.Key = "repo-npm" }},
		{name: "path", leaseID: "cbx_abcdef12347c", mutate: func(volume *core.CacheVolumeConfig) { volume.Path = "/var/cache/npm" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			fake := &fakeAWSClient{}
			restore := installFixedAWSTestClient(t, fake)
			defer restore()
			req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: test.leaseID, RequestedSlug: "cache-drift"}
			firstCfg := fixedAWSTestConfig()
			firstCfg.Cache.Volumes = []core.CacheVolumeConfig{{
				Name: "pnpm", Key: "repo-pnpm", Path: "/var/cache/pnpm", SizeGB: 40, Required: true,
			}}
			if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, firstCfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			creates := fake.createCalls
			secondCfg := firstCfg
			secondCfg.Cache.Volumes = append([]core.CacheVolumeConfig(nil), firstCfg.Cache.Volumes...)
			test.mutate(&secondCfg.Cache.Volumes[0])
			if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, secondCfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
				t.Fatalf("cache %s drift err=%v", test.name, err)
			}
			if fake.createCalls != creates {
				t.Fatalf("cache %s drift called create: before=%d after=%d", test.name, creates, fake.createCalls)
			}
		})
	}
}

func TestAWSFixedAcquireClaimDoesNotPersistSecrets(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	const secret = "sentinel-fixed-aws-secret"
	cfg := fixedAWSTestConfig()
	cfg.CoordToken = secret
	cfg.CoordAdminToken = secret
	cfg.Access.ClientID = secret
	cfg.Access.ClientSecret = secret
	cfg.Access.Token = secret
	cfg.Tailscale.Enabled = true
	cfg.Tailscale.AuthKey = secret
	cfg.Tailscale.AuthKeyEnv = "SECRET_ENV"
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef12347d", RequestedSlug: "secret-free"}
	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID)
	if err != nil || !exists {
		t.Fatalf("read fixed claim: exists=%t err=%v", exists, err)
	}
	data, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatalf("fixed claim persisted secret material: %s", data)
	}
	if fake.createCalls != 1 {
		t.Fatalf("creates=%d, want one", fake.createCalls)
	}
}

func TestAWSFixedAcquireRejectsPriorFingerprintVersion(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef12347e", RequestedSlug: "old-version"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := backend.Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := core.WithDurableLeaseClaimLock(req.RequestedLeaseID, func(claim *core.LeaseClaim, exists bool, persist func() error) error {
		if !exists || claim.FixedCreateIntent == nil {
			t.Fatal("fixed claim missing")
		}
		claim.FixedCreateIntent.Version = fixedAWSCreateIntentVersion - 1
		return persist()
	}); err != nil {
		t.Fatal(err)
	}
	creates := fake.createCalls
	if _, err := backend.Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
		t.Fatalf("old fingerprint version replay err=%v", err)
	}
	if fake.createCalls != creates {
		t.Fatalf("old fingerprint version replay called create: before=%d after=%d", creates, fake.createCalls)
	}
}

func TestAWSFixedAcquireRejectsAcquiredLeaseWhenBoundInstanceIsMissing(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123460", RequestedSlug: "acquired-missing"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := backend.Acquire(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	creates := fake.createCalls
	fake.servers = nil

	restarted := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := restarted.Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") || !strings.Contains(err.Error(), "missing its bound AWS instance") {
		t.Fatalf("missing acquired replay err=%v", err)
	}
	if fake.createCalls != creates {
		t.Fatalf("missing acquired replay called create: before=%d after=%d", creates, fake.createCalls)
	}
	if err := restarted.cleanupOrphanedAWSClaims(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID)
	if err != nil || !exists || claim.FixedCreateIntent == nil || claim.FixedCreateIntent.State != fixedAWSIntentReleased {
		t.Fatalf("missing acquired cleanup did not retain terminal tombstone: exists=%t claim=%#v err=%v", exists, claim, err)
	}
	if fake.createCalls != creates {
		t.Fatalf("missing acquired cleanup called create: before=%d after=%d", creates, fake.createCalls)
	}
}

func TestAWSFixedReleasePersistsTerminalTombstoneAndRejectsReplay(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123461", RequestedSlug: "released-fixed"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := backend.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.ClaimLeaseTargetForRepoConfig(lease.LeaseID, req.RequestedSlug, cfg, lease.Server, lease.SSH, req.Repo.Root, cfg.IdleTimeout, false); err != nil {
		t.Fatal(err)
	}
	liveClaim, exists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID)
	if err != nil || !exists {
		t.Fatalf("read fixed claim: exists=%t err=%v", exists, err)
	}
	if liveClaim.Provider != core.FixedAWSClaimProvider {
		t.Fatalf("fixed claim provider=%q, want downgrade-safe marker", liveClaim.Provider)
	}
	if resolved, ok, err := core.ResolveLeaseClaimForProvider(req.RequestedLeaseID, "aws"); err != nil || !ok || resolved.Provider != core.FixedAWSClaimProvider {
		t.Fatalf("new client did not resolve fixed marker as AWS: claim=%#v ok=%t err=%v", resolved, ok, err)
	}
	legacyVisible := 0
	for _, candidate := range mustListAWSClaims(t) {
		if candidate.Provider == "aws" {
			legacyVisible++
		}
	}
	if legacyVisible != 0 {
		t.Fatalf("legacy-style Provider==aws cleanup saw %d fixed claim(s)", legacyVisible)
	}
	strippedLease := lease
	strippedLease.Server.Labels = maps.Clone(lease.Server.Labels)
	delete(strippedLease.Server.Labels, "fixed_intent_sha256")
	creates := fake.createCalls
	if outcome, err := backend.ReleaseLeaseWithOutcome(context.Background(), core.ReleaseLeaseRequest{Lease: strippedLease}); err != nil || !outcome.Terminal {
		t.Fatalf("fixed deletion outcome=%+v err=%v", outcome, err)
	}
	retained, err := backend.RetainLeaseClaimAfterReleaseWithClaim(strippedLease, liveClaim)
	if err != nil {
		t.Fatal(err)
	}
	if !retained {
		core.RemoveLeaseClaim(strippedLease.LeaseID)
		t.Fatal("fixed AWS outer release cleanup would erase its terminal tombstone")
	}
	if !backend.RetainLeaseClaimAfterRelease(strippedLease) {
		t.Fatal("legacy retention hook did not fail closed on the durable fixed tombstone")
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || claim.FixedCreateIntent == nil {
		t.Fatalf("fixed release removed its tombstone: exists=%t claim=%#v", exists, claim)
	}
	if claim.Provider != core.FixedAWSClaimProvider {
		t.Fatalf("terminal provider=%q, want downgrade-safe marker", claim.Provider)
	}
	intent := claim.FixedCreateIntent
	if intent.Version != fixedAWSCreateIntentVersion || intent.Fingerprint == "" || intent.ProviderScope == "" || intent.Slug != req.RequestedSlug || intent.State != fixedAWSIntentReleased {
		t.Fatalf("terminal intent=%#v", intent)
	}
	assertAWSReceiptIdentity(t, claim, liveClaim)

	if err := backend.cleanupOrphanedAWSClaims(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, stillExists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID); err != nil || !stillExists {
		t.Fatalf("automatic orphan cleanup removed fixed tombstone: exists=%t err=%v", stillExists, err)
	}
	restarted := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := restarted.Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("released fixed replay err=%v", err)
	}
	if fake.createCalls != creates {
		t.Fatalf("released fixed replay called create: before=%d after=%d", creates, fake.createCalls)
	}
	if len(fake.deletedInstances) != 1 {
		t.Fatalf("deleted instances=%v, want one release", fake.deletedInstances)
	}
}

func TestAWSFixedReleaseSkipsSameNameReplacementProviderKey(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	cfg := fixedAWSTestConfig()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123482", RequestedSlug: "fixed-replacement"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := backend.Acquire(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.ClaimLeaseTargetForRepoConfig(lease.LeaseID, req.RequestedSlug, cfg, lease.Server, lease.SSH, req.Repo.Root, cfg.IdleTimeout, false); err != nil {
		t.Fatal(err)
	}
	fake.resolvedKeyID = "key-replacement-id"

	outcome, err := backend.ReleaseLeaseWithOutcome(t.Context(), core.ReleaseLeaseRequest{Lease: lease})
	if err != nil || !outcome.Terminal {
		t.Fatalf("release outcome=%+v err=%v", outcome, err)
	}
	if !slices.Equal(fake.deletedInstances, []string{lease.Server.CloudID}) {
		t.Fatalf("deleted instances=%v, want original instance", fake.deletedInstances)
	}
	if !slices.Equal(fake.validatedKeys, []string{core.ServerProviderKey(lease.Server)}) {
		t.Fatalf("validated keys=%v, want immutable identity check", fake.validatedKeys)
	}
	if len(fake.deletedKeys) != 0 {
		t.Fatalf("deleted replacement provider key: %v", fake.deletedKeys)
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(lease.LeaseID)
	if err != nil || !exists || claim.FixedCreateIntent == nil || claim.FixedCreateIntent.State != fixedAWSIntentReleased {
		t.Fatalf("terminal claim=%+v exists=%t err=%v", claim, exists, err)
	}
}

func TestAWSOrdinaryReleaseKeepsLegacyClaimDeletionBehavior(t *testing.T) {
	testutil.IsolateUserDirs(t)
	server := awsTestServer("i-ordinary-release", "cbx_abcdef12347f", "ordinary-release", "us-east-1")
	server.Labels["provider_key"] = core.ProviderKeyForLease(server.Labels["lease"])
	fake := &fakeAWSClient{servers: []core.Server{server}}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	if err := core.ClaimLeaseTargetForConfig(server.Labels["lease"], server.Labels["slug"], cfg, server, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	previous, exists, err := core.ReadLeaseClaimWithPresence(server.Labels["lease"])
	if err != nil || !exists {
		t.Fatalf("read ordinary claim: exists=%t err=%v", exists, err)
	}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease := core.LeaseTarget{LeaseID: server.Labels["lease"], Server: server}
	if err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: lease}); err != nil {
		t.Fatal(err)
	}
	retained, err := backend.RetainLeaseClaimAfterReleaseWithClaim(lease, previous)
	if err != nil {
		t.Fatal(err)
	}
	if retained {
		t.Fatal("ordinary AWS release unexpectedly retained its claim")
	}
	if backend.RetainLeaseClaimAfterRelease(lease) {
		t.Fatal("ordinary AWS legacy retention hook unexpectedly retained its claim")
	}
	if _, exists, err := core.ReadLeaseClaimWithPresence(server.Labels["lease"]); err != nil || exists {
		t.Fatalf("ordinary AWS claim exists=%t err=%v, want deleted", exists, err)
	}
	if len(fake.deletedInstances) != 1 || fake.deletedInstances[0] != server.CloudID {
		t.Fatalf("deleted instances=%v, want ordinary instance", fake.deletedInstances)
	}
	if len(fake.validatedKeys) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("legacy release used an unbound provider key: validated=%v deleted=%v", fake.validatedKeys, fake.deletedKeys)
	}
}

func TestAWSOrdinaryReleaseSkipsSameNameReplacementProviderKey(t *testing.T) {
	testutil.IsolateUserDirs(t)
	server := awsTestServer("i-ordinary-release", "cbx_abcdef123481", "ordinary-release", "us-east-1")
	server.Labels["provider_key"] = core.ProviderKeyForLease(server.Labels["lease"])
	fake := &fakeAWSClient{
		servers:       []core.Server{server},
		resolvedKeyID: "key-replacement-id",
	}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	cfg := fixedAWSTestConfig()
	claimAWSCleanupServer(t, cfg, server)

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease := core.LeaseTarget{LeaseID: server.Labels["lease"], Server: server}
	if err := backend.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: lease}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fake.deletedInstances, []string{server.CloudID}) {
		t.Fatalf("deleted instances=%v, want original instance", fake.deletedInstances)
	}
	if !slices.Equal(fake.validatedKeys, []string{server.Labels["provider_key"]}) {
		t.Fatalf("validated keys=%v, want immutable identity check", fake.validatedKeys)
	}
	if len(fake.deletedKeys) != 0 {
		t.Fatalf("deleted replacement provider key: %v", fake.deletedKeys)
	}
}

func TestAWSOrdinaryReleaseDeletesMatchingProviderKeyByImmutableID(t *testing.T) {
	testutil.IsolateUserDirs(t)
	server := awsTestServer("i-ordinary-release", "cbx_abcdef123483", "ordinary-release", "us-east-1")
	server.Labels["provider_key"] = core.ProviderKeyForLease(server.Labels["lease"])
	fake := &fakeAWSClient{servers: []core.Server{server}}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	cfg := fixedAWSTestConfig()
	claimAWSCleanupServer(t, cfg, server)

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease := core.LeaseTarget{LeaseID: server.Labels["lease"], Server: server}
	if err := backend.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: lease}); err != nil {
		t.Fatal(err)
	}
	expectedKeyID := "key-id-for-" + server.Labels["provider_key"]
	if !slices.Equal(fake.deletedKeys, []string{expectedKeyID}) {
		t.Fatalf("deleted keys=%v, want immutable id %q", fake.deletedKeys, expectedKeyID)
	}
}

func TestAWSReleaseRejectsFixedTagWithoutDurableClaim(t *testing.T) {
	testutil.IsolateUserDirs(t)
	server := awsTestServer("i-fixed-no-claim", "cbx_abcdef123480", "fixed-no-claim", "us-east-1")
	server.Labels["fixed_intent_sha256"] = strings.Repeat("a", 64)
	fake := &fakeAWSClient{servers: []core.Server{server}}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: core.LeaseTarget{LeaseID: server.Labels["lease"], Server: server}})
	if err == nil || !strings.Contains(err.Error(), "without its durable create intent") {
		t.Fatalf("release err=%v", err)
	}
	if len(fake.deletedInstances) != 0 {
		t.Fatalf("fixed-looking server deleted without durable claim: %v", fake.deletedInstances)
	}
}

func TestAWSOrdinaryReleaseRejectsMissingOrStaleExactClaim(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*core.Server)
		seed   bool
	}{
		{name: "missing claim"},
		{name: "different instance", seed: true, mutate: func(server *core.Server) { server.CloudID = "i-replacement" }},
		{name: "different region", seed: true, mutate: func(server *core.Server) { server.Labels["aws_region"] = "us-west-2" }},
		{name: "different provider key", seed: true, mutate: func(server *core.Server) { server.Labels["provider_key"] = "crabbox-cbx-000000000000" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			server := awsTestServer("i-ordinary-owned", "cbx_abcdef1234aa", "ordinary-owned", "us-east-1")
			server.Labels["provider_key"] = core.ProviderKeyForLease(server.Labels["lease"])
			fake := &fakeAWSClient{servers: []core.Server{server}}
			restore := installFixedAWSTestClient(t, fake)
			defer restore()
			cfg := fixedAWSTestConfig()
			if test.seed {
				if err := core.ClaimLeaseTargetForConfig(server.Labels["lease"], server.Labels["slug"], cfg, server, core.SSHTarget{}, time.Hour); err != nil {
					t.Fatal(err)
				}
				test.mutate(&server)
			}
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: core.LeaseTarget{LeaseID: server.Labels["lease"], Server: server}})
			if err == nil || !strings.Contains(err.Error(), "exact local claim") {
				t.Fatalf("release err=%v, want exact-claim rejection", err)
			}
			if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
				t.Fatalf("destructive calls escaped claim fence: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
			}
		})
	}
}

func mustListAWSClaims(t *testing.T) []core.LeaseClaim {
	t.Helper()
	claims, err := core.ListLeaseClaims()
	if err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestAWSFixedAcquireRecoversCommitThenTimeoutAfterFreshBackend(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	resourceCount := 0
	fake.controlCreate = func(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, slug string) (core.Server, core.Config, error) {
		fake.createCalls++
		attempt := fixedAWSTestAttempt(cfg)
		if err := control.BeforeAttempt(attempt); err != nil {
			return core.Server{}, cfg, err
		}
		server := fixedAWSTestServer(control, cfg, leaseID, slug, attempt)
		fake.created = server
		fake.servers = []core.Server{server}
		resourceCount = 1
		return core.Server{}, cfg, errors.New("transport closed after RunInstances committed")
	}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123457", RequestedSlug: "commit-timeout"}
	cfg := fixedAWSTestConfig()
	cfg.Tailscale.AuthKey = "fixed-intent-secret-must-not-persist"

	first := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := first.Acquire(context.Background(), req); err == nil {
		t.Fatal("expected uncertain create error")
	}
	claim, err := core.ReadLeaseClaim(req.RequestedLeaseID)
	if err != nil {
		t.Fatal(err)
	}
	claimJSON, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claimJSON), cfg.Tailscale.AuthKey) {
		t.Fatalf("fixed create claim persisted a secret: %s", claimJSON)
	}
	if claim.FixedCreateIntent == nil || len(claim.FixedCreateIntent.Attempt) == 0 {
		t.Fatalf("fixed create attempt was not persisted before the provider error: %#v", claim.FixedCreateIntent)
	}
	if claim.CloudID != "" {
		t.Fatal("ambiguous provider response published an unobserved instance identity")
	}
	attempt, err := fixedAWSAttemptFromIntent(claim.FixedCreateIntent)
	if err != nil || attempt == nil {
		t.Fatalf("read persisted fixed attempt: attempt=%#v err=%v", attempt, err)
	}
	if err := core.ValidateAWSFixedAttemptAttestation(fake.servers[0].Labels, *attempt); err != nil {
		t.Fatalf("created resource lacks exact attempt attestation: %v", err)
	}
	fake.controlCreate = nil
	second := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	fake.waitErr = errors.New("public IP readiness interrupted after adoption")
	if _, err := second.Acquire(t.Context(), req); !errors.Is(err, fake.waitErr) {
		t.Fatalf("adopted instance readiness: %v", err)
	}
	claim, err = core.ReadLeaseClaim(req.RequestedLeaseID)
	if err != nil || claim.CloudID != fake.created.CloudID || claim.FixedCreateIntent.State != fixedAWSIntentPrepared {
		t.Fatalf("adopted instance was not bound before readiness: %+v err=%v", claim, err)
	}
	fake.waitErr = nil
	lease, err := second.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if lease.Server.CloudID != "i-fixed" || fake.createCalls != 1 || resourceCount != 1 {
		t.Fatalf("lease=%#v creates=%d resources=%d", lease, fake.createCalls, resourceCount)
	}
}

func TestAWSFixedAcquireTerminalizesDefinitiveProviderRejection(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	fake.controlCreate = func(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, _ string) (core.Server, core.Config, error) {
		fake.createCalls++
		attempt := fixedAWSTestAttempt(cfg)
		if err := control.BeforeAttempt(attempt); err != nil {
			return core.Server{}, cfg, err
		}
		control.PinnedAttempt = &attempt
		control.TerminalRejection = true
		if err := control.DefiniteFailure(attempt); err != nil {
			return core.Server{}, cfg, err
		}
		control.PinnedAttempt = nil
		return core.Server{}, cfg, errors.New("AWS RunInstances rejected request (Blocked)")
	}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123488", RequestedSlug: "terminal-rejection"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)

	_, err := backend.Acquire(context.Background(), req)
	var exitErr core.ExitError
	if !core.AsExitError(err, &exitErr) || exitErr.Code != 4 || !strings.Contains(err.Error(), "lease_id_conflict") {
		t.Fatalf("err=%v, want terminal lease conflict", err)
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID)
	if err != nil || !exists || claim.FixedCreateIntent == nil {
		t.Fatalf("claim=%#v exists=%t err=%v", claim, exists, err)
	}
	if err := fixedAWSLeaseKind.ValidateTerminalClaim(claim, core.LeaseClaim{}, req.RequestedLeaseID, nil); err != nil {
		t.Fatalf("terminal claim: %v", err)
	}
	if _, err := backend.Resolve(t.Context(), core.ResolveRequest{ID: req.RequestedLeaseID, ReleaseOnly: true}); err == nil {
		t.Fatal("no-allocation rejection became a successful stop receipt")
	}
	keyPath, err := core.TestboxKeyPath(req.RequestedLeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("stored key survived terminal no-allocation result: %v", err)
	}
	creates := fake.createCalls
	if _, err := backend.Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal replay err=%v", err)
	}
	if fake.createCalls != creates {
		t.Fatalf("terminal replay called create: before=%d after=%d", creates, fake.createCalls)
	}
}

func TestAWSFixedAcquireRejectsMismatchedOrMissingAttemptAttestation(t *testing.T) {
	for _, tag := range []string{
		"fixed_attempt_region",
		"fixed_attempt_az",
		"fixed_attempt_subnet",
		"fixed_attempt_type",
		"fixed_attempt_market",
		"fixed_attempt_image",
		"fixed_attempt_sg",
		"fixed_attempt_host",
		"fixed_attempt_key_pair",
		"fixed_attempt_token_sha256",
		"fixed_attempt_sha256",
	} {
		for _, mutation := range []string{"missing", "mismatched"} {
			t.Run(strings.TrimPrefix(tag, "fixed_attempt_")+"/"+mutation, func(t *testing.T) {
				testutil.IsolateUserDirs(t)
				fake := &fakeAWSClient{}
				fake.controlCreate = func(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, slug string) (core.Server, core.Config, error) {
					fake.createCalls++
					attempt := fixedAWSTestAttempt(cfg)
					attempt.AvailabilityZone = "us-east-1a"
					attempt.SubnetID = "subnet-fixed"
					attempt.HostID = "h-fixed"
					if err := control.BeforeAttempt(attempt); err != nil {
						return core.Server{}, cfg, err
					}
					fake.created = fixedAWSTestServer(control, cfg, leaseID, slug, attempt)
					return core.Server{}, cfg, errors.New("transport closed after ambiguous fixed create")
				}
				restore := installFixedAWSTestClient(t, fake)
				defer restore()
				cfg := fixedAWSTestConfig()
				req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123482", RequestedSlug: "attempt-attested"}
				if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err == nil {
					t.Fatal("expected ambiguous create error")
				}
				candidate := fake.created
				candidate.Labels = maps.Clone(fake.created.Labels)
				if mutation == "missing" {
					delete(candidate.Labels, tag)
				} else {
					candidate.Labels[tag] += "-other"
				}
				fake.servers = []core.Server{candidate}
				fake.controlCreate = nil
				creates := fake.createCalls

				_, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req)
				if err == nil || !strings.Contains(err.Error(), "lease_id_conflict") || !strings.Contains(err.Error(), "durable launch attempt") {
					t.Fatalf("%s %s attestation replay err=%v", tag, mutation, err)
				}
				if fake.createCalls != creates {
					t.Fatalf("%s %s attestation replay called create: before=%d after=%d", tag, mutation, creates, fake.createCalls)
				}
				claim, err := core.ReadLeaseClaim(req.RequestedLeaseID)
				if err != nil || claim.CloudID != "" || len(claim.Labels) != 0 {
					t.Fatalf("unattested resource was bound to the pending claim: %+v err=%v", claim, err)
				}
			})
		}
	}
}

func TestAWSFixedAcquireRejectsCopiedAttemptTagsWhenProviderIdentityDiffers(t *testing.T) {
	for _, field := range []string{"instance type", "observed region", "provider key", "key pair ID"} {
		t.Run(field, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			fake := &fakeAWSClient{}
			fake.controlCreate = func(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, slug string) (core.Server, core.Config, error) {
				fake.createCalls++
				attempt := fixedAWSTestAttempt(cfg)
				if err := control.BeforeAttempt(attempt); err != nil {
					return core.Server{}, cfg, err
				}
				fake.created = fixedAWSTestServer(control, cfg, leaseID, slug, attempt)
				return core.Server{}, cfg, errors.New("transport closed after ambiguous fixed create")
			}
			t.Cleanup(installFixedAWSTestClient(t, fake))
			cfg := fixedAWSTestConfig()
			cfg.Capacity.Regions = []string{"eu-west-1"}
			req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123484", RequestedSlug: "provider-attested"}
			if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req); err == nil {
				t.Fatal("expected ambiguous create error")
			}
			candidate := fake.created
			candidate.Labels = maps.Clone(candidate.Labels)
			otherRegion := &fakeAWSClient{}
			switch field {
			case "instance type":
				candidate.ServerType.Name = "m7i.xlarge"
			case "provider key":
				candidate.Labels["provider_key"] = core.ProviderKeyForLease("cbx_abcdef987654")
			case "key pair ID":
				candidate.Labels["aws_key_pair_id"] = "key-id-other"
			}
			if field == "observed region" {
				otherRegion.servers = []core.Server{candidate}
			} else {
				fake.servers = []core.Server{candidate}
			}
			fake.created = candidate
			newAWSClient = func(_ context.Context, regionCfg core.Config) (awsClient, error) {
				if regionCfg.AWSRegion == "eu-west-1" {
					return otherRegion, nil
				}
				return fake, nil
			}
			fake.controlCreate = nil
			_, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req)
			if err == nil || !strings.Contains(err.Error(), "lease_id_conflict") || !strings.Contains(err.Error(), "provider") {
				t.Fatalf("copied attempt tags with wrong %s: %v", field, err)
			}
			claim, err := core.ReadLeaseClaim(req.RequestedLeaseID)
			if err != nil || claim.CloudID != "" || len(claim.Labels) != 0 || fake.createCalls != 1 {
				t.Fatalf("unattested resource was bound or recreated: claim=%+v creates=%d err=%v", claim, fake.createCalls, err)
			}
		})
	}
}

func TestAWSFixedAcquireWaitsForDelayedVisibilityWithoutResubmitting(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	providerCalls := 0
	resourceCount := 0
	fake.controlCreate = func(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, slug string) (core.Server, core.Config, error) {
		providerCalls++
		attempt := fixedAWSTestAttempt(cfg)
		if providerCalls != 1 {
			return core.Server{}, cfg, errors.New("persisted fixed attempt was resubmitted")
		}
		if err := control.BeforeAttempt(attempt); err != nil {
			return core.Server{}, cfg, err
		}
		fake.created = fixedAWSTestServer(control, cfg, leaseID, slug, attempt)
		resourceCount = 1
		return core.Server{}, cfg, errors.New("transport closed before instance became visible")
	}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123458", RequestedSlug: "delayed-visible"}

	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err == nil {
		t.Fatal("expected first transport error")
	}
	if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") || !strings.Contains(err.Error(), "inventory converges") {
		t.Fatalf("first replay err=%v", err)
	}
	if providerCalls != 1 || resourceCount != 1 {
		t.Fatalf("first replay providerCalls=%d resources=%d", providerCalls, resourceCount)
	}
	fake.servers = []core.Server{fake.created}
	lease, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if lease.Server.CloudID != "i-fixed" || providerCalls != 1 || resourceCount != 1 {
		t.Fatalf("lease=%#v providerCalls=%d resources=%d", lease, providerCalls, resourceCount)
	}
}

func TestAWSFixedAcquireSerializesConcurrentReplay(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123459", RequestedSlug: "concurrent"}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, err := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req)
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if fake.createCalls != 1 || len(fake.servers) != 1 {
		t.Fatalf("creates=%d servers=%d", fake.createCalls, len(fake.servers))
	}
}

func TestAWSFixedAcquireOnAcquiredCanReenterClaimLock(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	repo := t.TempDir()
	callbackCalled := make(chan struct{}, 1)
	req := core.AcquireRequest{
		Repo: core.Repo{Root: repo}, Keep: true, RequestedLeaseID: "cbx_abcdef123466", RequestedSlug: "callback-reentry",
		OnAcquired: func(acquired core.LeaseTarget) error {
			if err := core.ClaimLeaseTargetForRepoConfig(
				acquired.LeaseID, "callback-reentry", cfg, acquired.Server, acquired.SSH,
				repo, cfg.IdleTimeout, false,
			); err != nil {
				return err
			}
			callbackCalled <- struct{}{}
			return nil
		},
	}
	type acquireResult struct {
		lease core.LeaseTarget
		err   error
	}
	result := make(chan acquireResult, 1)
	go func() {
		lease, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(context.Background(), req)
		result <- acquireResult{lease: lease, err: err}
	}()

	// Acquire does real claim-lock and state-file work (~1.3s unloaded), so this budget
	// only has to sit far enough above that to survive a loaded runner and the race
	// detector's slowdown. A genuine deadlock still fails the test, just later.
	timeout := 60 * time.Second
	if testing.Short() {
		timeout = 10 * time.Second
	}
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.lease.LeaseID != req.RequestedLeaseID {
			t.Fatalf("lease=%#v", got.lease)
		}
	case <-time.After(timeout):
		t.Fatalf("fixed OnAcquired did not return within %s; the callback is likely deadlocked re-entering the claim lock", timeout)
	}
	select {
	case <-callbackCalled:
	default:
		t.Fatal("OnAcquired callback was not called")
	}
	claim, exists, err := core.ReadLeaseClaimWithPresence(req.RequestedLeaseID)
	if err != nil || !exists || claim.FixedCreateIntent == nil || claim.FixedCreateIntent.State != fixedAWSIntentAcquired {
		t.Fatalf("claim=%#v exists=%t err=%v", claim, exists, err)
	}
	if fake.createCalls != 1 || len(fake.servers) != 1 {
		t.Fatalf("creates=%d resources=%d, want one", fake.createCalls, len(fake.servers))
	}
}

func fixedAWSTestConfig() core.Config {
	cfg := core.BaseConfig()
	cfg.Provider = "aws"
	cfg.TargetOS = "linux"
	cfg.AWSRegion = "us-east-1"
	cfg.ServerType = "m7i.large"
	cfg.Capacity.Market = "on-demand"
	return cfg
}

func fixedAWSTestAttempt(cfg core.Config) core.AWSLaunchAttempt {
	return core.AWSLaunchAttempt{
		Region: cfg.AWSRegion, ServerType: cfg.ServerType, Market: cfg.Capacity.Market,
		ImageID: "ami-fixed", SecurityGroupID: "sg-fixed", KeyPairID: "key-id-for-" + cfg.ProviderKey,
		ClientToken: "fixed-token", ParametersSHA256: strings.Repeat("a", 64),
	}
}

func fixedAWSTestServer(control *core.AWSFixedCreateControl, cfg core.Config, leaseID, slug string, attempt core.AWSLaunchAttempt) core.Server {
	server := awsTestServer("i-fixed", leaseID, slug, cfg.AWSRegion)
	server.Labels["ttl_secs"] = fmt.Sprint(int(cfg.TTL.Seconds()))
	server.ServerType.Name = attempt.ServerType
	server.HostID = attempt.HostID
	server.ProviderMetadata = map[string]any{
		"region":           attempt.Region,
		"availabilityZone": attempt.AvailabilityZone,
		"subnetID":         attempt.SubnetID,
		"imageID":          attempt.ImageID,
		"securityGroupIDs": []string{attempt.SecurityGroupID},
		"market":           attempt.Market,
	}
	server.Labels["fixed_intent_sha256"] = control.IntentFingerprint
	server.Labels["aws_account_id"] = control.AccountID
	server.Labels["aws_key_pair_id"] = attempt.KeyPairID
	server.Labels["provider_key"] = cfg.ProviderKey
	if cfg.AWSSSHTransport == core.AWSSSHTransportSSM {
		server.Labels["aws_ssh_transport"] = core.AWSSSHTransportSSM
	}
	for key, value := range core.AWSFixedAttemptAttestationLabels(attempt) {
		server.Labels[key] = value
	}
	return server
}

func TestAWSFixedAcquireRejectsSSHTransportDrift(t *testing.T) {
	for index, test := range []struct {
		name    string
		initial string
		drifted string
	}{
		{name: "direct to SSM", initial: core.AWSSSHTransportDirect, drifted: core.AWSSSHTransportSSM},
		{name: "SSM to direct", initial: core.AWSSSHTransportSSM, drifted: core.AWSSSHTransportDirect},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			fake := &fakeAWSClient{}
			t.Cleanup(installFixedAWSTestClient(t, fake))
			cfg := fixedAWSTestConfig()
			cfg.AWSSSHTransport = test.initial
			req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: fmt.Sprintf("cbx_abcdef12349%d", index), RequestedSlug: "transport-drift"}
			if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			cfg.AWSSSHTransport = test.drifted
			if _, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
				t.Fatalf("transport drift err=%v, want lease_id_conflict", err)
			}
			if fake.createCalls != 1 {
				t.Fatalf("transport drift creates=%d, want 1", fake.createCalls)
			}
		})
	}
}

func TestAWSFixedSSMAcquireIgnoresDirectSSHCIDRsOnReplay(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	oldEnsure := ensureAWSSSHCIDRs
	detections := 0
	ensureAWSSSHCIDRs = func(context.Context, *core.Config) { detections++ }
	t.Cleanup(func() { ensureAWSSSHCIDRs = oldEnsure })

	cfg := fixedAWSTestConfig()
	cfg.AWSSSHTransport = core.AWSSSHTransportSSM
	cfg.AWSSSHCIDRs = []string{"198.51.100.7/32"}
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123495", RequestedSlug: "ssm-cidr-free"}
	first := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := first.Acquire(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if detections != 0 || fake.createCfg.AWSSSHCIDRsPinned || len(fake.createCfg.AWSSSHCIDRs) != 0 {
		t.Fatalf("SSM fixed acquire detections=%d pinned=%t CIDRs=%v, want no direct CIDR state", detections, fake.createCfg.AWSSSHCIDRsPinned, fake.createCfg.AWSSSHCIDRs)
	}

	cfg.AWSSSHCIDRs = []string{"203.0.113.9/32"}
	replayed, err := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend).Acquire(t.Context(), req)
	if err != nil {
		t.Fatalf("SSM replay with irrelevant CIDR drift: %v", err)
	}
	if replayed.Server.CloudID == "" || fake.createCalls != 1 || detections != 0 {
		t.Fatalf("SSM replay=%#v creates=%d detections=%d", replayed, fake.createCalls, detections)
	}
}

func installFixedAWSTestClient(t *testing.T, fake *fakeAWSClient) func() {
	t.Helper()
	oldClient := newAWSClient
	oldBootstrap := bootstrapAWSWindowsDesktop
	oldDependencies := checkAWSSSMDependencies
	checkAWSSSMDependencies = func(context.Context) error { return nil }
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	bootstrapAWSWindowsDesktop = func(context.Context, core.Config, *core.SSHTarget, string, io.Writer) error { return nil }
	return func() {
		newAWSClient = oldClient
		bootstrapAWSWindowsDesktop = oldBootstrap
		checkAWSSSMDependencies = oldDependencies
	}
}

func TestAWSFixedCleanupRetainsPreparedClaimWhileInstanceVisibilityIsUncertain(t *testing.T) {
	for _, boundary := range []string{"describe", "terminate", "observed terminal", "wrong terminal identity"} {
		t.Run(boundary, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			fake := &fakeAWSClient{waitErr: context.Canceled}
			t.Cleanup(installFixedAWSTestClient(t, fake))
			req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef12348a", RequestedSlug: "pending-visibility"}
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			if _, err := backend.Acquire(t.Context(), req); !errors.Is(err, context.Canceled) {
				t.Fatalf("initial readiness cancellation: %v", err)
			}
			before, err := core.ReadLeaseClaim(req.RequestedLeaseID)
			if err != nil || before.CloudID == "" || before.FixedCreateIntent.State != fixedAWSIntentPrepared {
				t.Fatalf("missing prepared allocation: %+v err=%v", before, err)
			}
			missing := &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: "allocated instance has not propagated"}
			switch boundary {
			case "describe":
				fake.getErr = missing
				err = backend.cleanupOrphanedAWSClaims(t.Context(), false)
			case "terminate":
				fake.deleteServerErr = missing
				err = deleteClaimedAWSServerWithClient(t.Context(), fake, core.Config{}, fake.created, before, before.Labels["aws_key_pair_id"])
			default:
				terminal := fake.created
				terminal.Status = "terminated"
				if boundary == "wrong terminal identity" {
					terminal.CloudID = "i-other"
				}
				fake.get = map[string]core.Server{before.CloudID: terminal}
				err = backend.cleanupOrphanedAWSClaims(t.Context(), false)
			}
			after, readErr := core.ReadLeaseClaim(req.RequestedLeaseID)
			if boundary == "observed terminal" {
				if err != nil || readErr != nil || after.FixedCreateIntent.State != fixedAWSIntentReleased || len(fake.deletedKeys) != 1 {
					t.Fatalf("observed terminal instance was not recovered: claim=%+v keys=%v err=%v readErr=%v", after, fake.deletedKeys, err, readErr)
				}
				assertAWSReceiptIdentity(t, after, before)
				return
			}
			if readErr != nil || !reflect.DeepEqual(before, after) || len(fake.deletedKeys) != 0 {
				t.Fatalf("uncertain %s discarded allocation custody: before=%+v after=%+v keys=%v err=%v readErr=%v", boundary, before, after, fake.deletedKeys, err, readErr)
			}
			if boundary == "terminate" && !errors.Is(err, missing) {
				t.Fatalf("uncertain termination error=%v, want provider error", err)
			}
		})
	}
}

func TestAWSPreparedLeaseRetainsCustodyAfterPartialReleaseAndLostVisibility(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{waitErr: context.Canceled}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef12348b", RequestedSlug: "partial-release"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := backend.Acquire(t.Context(), req); !errors.Is(err, context.Canceled) {
		t.Fatalf("initial readiness cancellation: %v", err)
	}
	before, err := core.ReadLeaseClaim(req.RequestedLeaseID)
	if err != nil || before.FixedCreateIntent == nil || before.FixedCreateIntent.State != fixedAWSIntentPrepared {
		t.Fatalf("missing prepared allocation: %+v err=%v", before, err)
	}
	lease, err := backend.Resolve(t.Context(), core.ResolveRequest{ID: req.RequestedLeaseID, ReleaseOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	keyErr := errors.New("key cleanup denied")
	fake.deleteKeyErr = keyErr
	outcome, err := backend.ReleaseLeaseWithOutcome(t.Context(), core.ReleaseLeaseRequest{Lease: lease})
	if !outcome.Terminal || !errors.Is(err, keyErr) {
		t.Fatalf("partial release outcome=%+v err=%v", outcome, err)
	}
	fake.servers = nil
	fake.getErr = &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: "instance no longer visible"}
	fake.deleteKeyErr = nil
	if err := backend.cleanupOrphanedAWSClaims(t.Context(), false); err == nil || !strings.Contains(err.Error(), "retaining its claim and key") {
		t.Fatalf("missing instance must leave explicit recovery obligation: %v", err)
	}
	after, err := core.ReadLeaseClaim(req.RequestedLeaseID)
	if err != nil || !reflect.DeepEqual(before, after) || len(fake.deletedInstances) != 1 || len(fake.deletedKeys) != 1 {
		t.Fatalf("partial release lost custody: claim=%+v instances=%v keys=%v err=%v", after, fake.deletedInstances, fake.deletedKeys, err)
	}
	keyPath, err := core.TestboxKeyPath(req.RequestedLeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("local key no longer available for recovery: %v", err)
	}
}

func TestAWSAcquireRollbackRetainsKeyWhenTerminationIsUncertain(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{
		waitErr:         context.Canceled,
		deleteServerErr: &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound", Message: "allocated instance has not propagated"},
	}
	t.Cleanup(installFixedAWSTestClient(t, fake))
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, fixedAWSTestConfig(), core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if _, err := backend.acquireOnce(t.Context(), false, "uncertain-rollback"); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquisition error=%v, want cancellation", err)
	}
	if len(fake.deletedInstances) != 1 || len(fake.deletedKeys) != 0 || !strings.Contains(stderr.String(), "warning: cleanup aws instance") {
		t.Fatalf("uncertain rollback instances=%v keys=%v stderr=%q", fake.deletedInstances, fake.deletedKeys, stderr.String())
	}
}

func TestAWSAcquireBindsImmutableProviderKeyID(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	oldEnsure := ensureAWSSSHCIDRs
	detections := 0
	ensureAWSSSHCIDRs = func(_ context.Context, cfg *core.Config) {
		detections++
		if len(cfg.AWSSSHCIDRs) == 0 {
			cfg.AWSSSHCIDRs = []string{"198.51.100.7/32"}
		}
	}
	oldBootstrap := bootstrapAWSWindowsDesktop
	bootstrapAWSWindowsDesktop = func(context.Context, core.Config, *core.SSHTarget, string, io.Writer) error { return nil }
	t.Cleanup(func() {
		newAWSClient = oldClient
		ensureAWSSSHCIDRs = oldEnsure
		bootstrapAWSWindowsDesktop = oldBootstrap
	})

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", TargetOS: "linux", AWSRegion: "us-east-1"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := backend.acquireOnce(context.Background(), false, "bound-key")
	if err != nil {
		t.Fatal(err)
	}
	if detections != 1 || len(fake.createCfg.AWSSSHCIDRs) != 1 || fake.createCfg.AWSSSHCIDRs[0] != "198.51.100.7/32" {
		t.Fatalf("direct AWS outbound CIDR detections=%d provisioned CIDRs=%v, want one detection and [198.51.100.7/32]", detections, fake.createCfg.AWSSSHCIDRs)
	}
	for _, want := range []string{"systemctl cat crabbox-workspace-ready.service", "test -f /run/crabbox/workspace-ready", "timeout 20m cloud-init status --wait", "/usr/local/bin/crabbox-ready"} {
		if !strings.Contains(lease.SSH.ReadyCheck, want) {
			t.Fatalf("direct AWS acquisition ready check=%q, missing %q", lease.SSH.ReadyCheck, want)
		}
	}
	keyName := core.ServerProviderKey(lease.Server)
	if got, want := lease.Server.Labels["aws_key_pair_id"], "key-id-for-"+keyName; got != want {
		t.Fatalf("key pair id=%q, want %q", got, want)
	}
	if got := lease.Server.Labels["aws_account_id"]; got != "123456789012" {
		t.Fatalf("account id=%q, want acquisition account binding", got)
	}
	if len(fake.validatedKeys) != 0 {
		t.Fatalf("validated keys=%v, want create-time key binding without name re-resolution", fake.validatedKeys)
	}
}

func TestAWSSSMAcquireReadinessFailureDoesNotFallBackToDirectAccess(t *testing.T) {
	testutil.IsolateUserDirs(t)
	readinessFailures := []struct {
		name string
		err  error
	}{
		{name: "missing AWS CLI", err: errors.New("AWS CLI is not installed")},
		{name: "missing Session Manager plugin", err: errors.New("SessionManagerPlugin is not found")},
		{name: "StartSession access denied", err: errors.New("AccessDeniedException: not authorized to perform ssm:StartSession")},
	}
	for _, test := range readinessFailures {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeAWSClient{}
			oldClient := newAWSClient
			newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
			oldEnsure := ensureAWSSSHCIDRs
			detections := 0
			ensureAWSSSHCIDRs = func(context.Context, *core.Config) { detections++ }
			oldBootstrap := bootstrapAWSWindowsDesktop
			var target core.SSHTarget
			bootstrapAWSWindowsDesktop = func(_ context.Context, _ core.Config, candidate *core.SSHTarget, _ string, _ io.Writer) error {
				target = *candidate
				return test.err
			}
			t.Cleanup(func() {
				newAWSClient = oldClient
				ensureAWSSSHCIDRs = oldEnsure
				bootstrapAWSWindowsDesktop = oldBootstrap
			})

			cfg := core.Config{Provider: "aws", TargetOS: "linux", AWSRegion: "us-west-2", AWSSSHTransport: core.AWSSSHTransportSSM}
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			_, err := backend.acquireOnce(t.Context(), false, "ssm-no-fallback")
			if !errors.Is(err, test.err) {
				t.Fatalf("acquisition error=%v, want original readiness error %v", err, test.err)
			}
			if detections != 0 || len(fake.createCfg.AWSSSHCIDRs) != 0 {
				t.Fatalf("direct CIDR fallback detections=%d CIDRs=%v, want none", detections, fake.createCfg.AWSSSHCIDRs)
			}
			if !reflect.DeepEqual(fake.waitPublicIP, []bool{false}) {
				t.Fatalf("public-IP waits=%v, want private instance wait only", fake.waitPublicIP)
			}
			if target.Host != fake.created.CloudID || target.ProxyCommand == "" || !target.SSHConfigProxy {
				t.Fatalf("readiness target=%#v, want instance-id SSM proxy target", target)
			}
			if len(fake.deletedInstances) != 1 || len(fake.terminatedSSM) != 1 || len(fake.deletedKeys) != 1 {
				t.Fatalf("rollback instances=%v sessions=%v keys=%v, want exact owned cleanup", fake.deletedInstances, fake.terminatedSSM, fake.deletedKeys)
			}
		})
	}
}

func TestAWSAcquireRollsBackWhenCleanupIdentityTagsFail(t *testing.T) {
	testutil.IsolateUserDirs(t)
	tagErr := errors.New("tag write failed")
	fake := &fakeAWSClient{setTagsErr: tagErr}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	oldBootstrap := bootstrapAWSWindowsDesktop
	bootstrapAWSWindowsDesktop = func(context.Context, core.Config, *core.SSHTarget, string, io.Writer) error { return nil }
	t.Cleanup(func() {
		newAWSClient = oldClient
		bootstrapAWSWindowsDesktop = oldBootstrap
	})

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", TargetOS: "linux", AWSRegion: "us-east-1"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.acquireOnce(context.Background(), false, "tag-failure")
	if !errors.Is(err, tagErr) {
		t.Fatalf("err=%v, want tag failure", err)
	}
	if len(fake.deletedInstances) != 1 || len(fake.deletedKeys) != 1 || fake.deletedKeys[0] != fake.created.Labels["aws_key_pair_id"] {
		t.Fatalf("rollback instances=%v keys=%v, want exact instance and key cleanup", fake.deletedInstances, fake.deletedKeys)
	}
}

func TestAWSAcquireDoesNotDeleteProviderKeyByNameOnCreateFailure(t *testing.T) {
	testutil.IsolateUserDirs(t)
	createErr := errors.New("capacity unavailable")
	east := &fakeAWSClient{createErr: createErr}
	west := &fakeAWSClient{}
	oldClient := newAWSClient
	newAWSClient = func(_ context.Context, cfg core.Config) (awsClient, error) {
		switch cfg.AWSRegion {
		case "us-east-1":
			return east, nil
		case "us-west-2":
			return west, nil
		default:
			t.Fatalf("unexpected region %q", cfg.AWSRegion)
			return nil, nil
		}
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	cfg.Capacity.Regions = []string{"us-east-1", "us-west-2"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.acquireOnce(context.Background(), false, "")
	if !errors.Is(err, createErr) {
		t.Fatalf("err=%v, want create failure", err)
	}
	if len(east.deletedKeys) != 0 || len(west.deletedKeys) != 0 {
		t.Fatalf("east keys=%v west keys=%v, want no unsafe name-based cleanup", east.deletedKeys, west.deletedKeys)
	}
}

func TestLeaseSSHAWSReleaseOnlyResolveBypassesGuestKey(t *testing.T) {
	testutil.IsolateUserDirs(t)
	const leaseID = "cbx_0123456789ab"
	namespace := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(namespace, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", namespace)
	server := awsTestServer("i-release", leaseID, "release-only", "us-west-2")
	fake := &fakeAWSClient{servers: []core.Server{server}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", AWSRegion: "us-west-2"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	for _, id := range []string{server.CloudID, server.Labels["slug"]} {
		t.Run(id, func(t *testing.T) {
			lease, err := backend.Resolve(t.Context(), core.ResolveRequest{ID: id, ReleaseOnly: true})
			if err != nil || lease.LeaseID != leaseID || lease.Server.CloudID != server.CloudID || lease.Server.Labels["aws_region"] != "us-west-2" {
				t.Fatalf("release identity=%#v err=%v", lease, err)
			}
			if _, err := backend.Resolve(t.Context(), core.ResolveRequest{ID: id}); err == nil {
				t.Fatal("guest resolution accepted the invalid generated namespace")
			}
		})
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatal("resolve performed provider cleanup")
	}
}

func TestAWSResolveAndReleaseUseFallbackRegion(t *testing.T) {
	testutil.IsolateUserDirs(t)
	east := &fakeAWSClient{}
	west := &fakeAWSClient{servers: []core.Server{awsTestServer("i-west", "cbx_fedcba654321", "west", "us-west-2")}}
	west.servers[0].Labels["provider_key"] = "crabbox-cbx-fedcba654321"
	west.servers[0].Labels["aws_key_pair_id"] = "key-id-for-crabbox-cbx-fedcba654321"
	oldClient := newAWSClient
	newAWSClient = func(_ context.Context, cfg core.Config) (awsClient, error) {
		switch cfg.AWSRegion {
		case "us-east-1":
			return east, nil
		case "us-west-2":
			return west, nil
		default:
			t.Fatalf("unexpected region %q", cfg.AWSRegion)
			return nil, nil
		}
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1", SSHUser: "alice", SSHPort: "2222", SSHKey: "configured-key"}
	cfg.Capacity.Regions = []string{"us-east-1", "us-west-2"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := backend.Resolve(context.Background(), core.ResolveRequest{ID: "west"})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Server.CloudID != "i-west" || lease.Server.Labels["aws_region"] != "us-west-2" {
		t.Fatalf("lease=%#v, want west-region server", lease.Server)
	}
	if lease.SSH.User != "alice" || lease.SSH.Port != "2222" || lease.SSH.Key != "configured-key" {
		t.Fatalf("resolved SSH target: %#v", lease.SSH)
	}
	if err := core.ClaimLeaseTargetForConfig(lease.LeaseID, lease.Server.Labels["slug"], cfg, lease.Server, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: lease}); err != nil {
		t.Fatal(err)
	}
	if len(east.deletedInstances) != 0 || len(east.deletedKeys) != 0 {
		t.Fatalf("east cleanup should be untouched: instances=%v keys=%v", east.deletedInstances, east.deletedKeys)
	}
	if len(west.deletedInstances) != 1 || west.deletedInstances[0] != "i-west" {
		t.Fatalf("west deleted instances=%v, want i-west", west.deletedInstances)
	}
	if len(west.deletedKeys) != 1 || west.deletedKeys[0] != west.servers[0].Labels["aws_key_pair_id"] {
		t.Fatalf("west deleted keys=%v, want immutable provider key id", west.deletedKeys)
	}
}

func TestAWSResolveUsesPersistedSSHTransport(t *testing.T) {
	testutil.IsolateUserDirs(t)
	const leaseID = "cbx_0a1b2c3d4e5f"
	base := awsTestServer("i-transport", leaseID, "transport", "us-west-2")
	base.PublicNet.IPv4.IP = "203.0.113.42"

	for _, test := range []struct {
		name             string
		configured       string
		persisted        string
		wantHost         string
		wantProxyCommand bool
	}{
		{name: "persisted SSM overrides current direct", configured: core.AWSSSHTransportDirect, persisted: core.AWSSSHTransportSSM, wantHost: base.CloudID, wantProxyCommand: true},
		{name: "legacy unlabeled lease stays direct under current SSM", configured: core.AWSSSHTransportSSM, wantHost: base.PublicNet.IPv4.IP},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := base
			server.Labels = maps.Clone(base.Labels)
			if test.persisted != "" {
				server.Labels["aws_ssh_transport"] = test.persisted
			}
			fake := &fakeAWSClient{servers: []core.Server{server}}
			oldClient := newAWSClient
			newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
			t.Cleanup(func() { newAWSClient = oldClient })

			cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2", AWSSSHTransport: test.configured}
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			for _, id := range []string{server.CloudID, server.Labels["slug"]} {
				lease, err := backend.Resolve(t.Context(), core.ResolveRequest{ID: id, ReleaseOnly: true})
				if err != nil {
					t.Fatalf("resolve %s: %v", id, err)
				}
				if lease.SSH.Host != test.wantHost || (lease.SSH.ProxyCommand != "") != test.wantProxyCommand {
					t.Fatalf("resolve %s target host=%q proxy=%q, want host=%q proxy=%t", id, lease.SSH.Host, lease.SSH.ProxyCommand, test.wantHost, test.wantProxyCommand)
				}
			}
		})
	}
}

func TestAWSResolveRawInstanceRejectsExternalServer(t *testing.T) {
	external := core.Server{
		CloudID:  "i-external",
		Provider: "aws",
		Name:     "prod-db",
		Labels:   map[string]string{},
	}
	external.PublicNet.IPv4.IP = "203.0.113.44"
	fake := &fakeAWSClient{servers: []core.Server{external}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", AWSRegion: "us-east-1"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := backend.Resolve(context.Background(), core.ResolveRequest{ID: "i-external", ReleaseOnly: true})
	if err == nil || !strings.Contains(err.Error(), "not Crabbox-managed") {
		t.Fatalf("lease=%#v err=%v, want not Crabbox-managed rejection", lease, err)
	}

	if err == nil {
		_ = backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: lease})
	}
	if len(fake.deletedInstances) != 0 {
		t.Fatalf("deleted instances=%v, want no release for external raw instance", fake.deletedInstances)
	}
}

func TestIsCrabboxAWSLeaseRequiresCanonicalTags(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{name: "crabbox", mutate: func(labels map[string]string) { delete(labels, "crabbox") }},
		{name: "created by", mutate: func(labels map[string]string) { delete(labels, "created_by") }},
		{name: "provider", mutate: func(labels map[string]string) { delete(labels, "provider") }},
		{name: "lease", mutate: func(labels map[string]string) { labels["lease"] = "cbx_not-canonical" }},
		{name: "slug", mutate: func(labels map[string]string) { labels["slug"] = " " }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := awsTestServer("i-managed", "cbx_123456abcdef", "managed", "us-east-1")
			test.mutate(server.Labels)
			if isCrabboxAWSLease(server) {
				t.Fatalf("labels=%v, want ownership rejection", server.Labels)
			}
		})
	}
}

func TestAWSResolveRawInstanceRejectsWrongProviderLabel(t *testing.T) {
	server := awsTestServer("i-wrong-provider", "cbx_123456abcdef", "wrong-provider", "us-east-1")
	server.Labels["provider"] = "gcp"
	fake := &fakeAWSClient{servers: []core.Server{server}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", AWSRegion: "us-east-1"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.Resolve(context.Background(), core.ResolveRequest{ID: "i-wrong-provider", ReleaseOnly: true})
	if err == nil || !strings.Contains(err.Error(), "not Crabbox-managed") {
		t.Fatalf("err=%v, want wrong-provider rejection", err)
	}
}

func TestAWSResolveRawInstanceRejectsMissingProviderLabelForRelease(t *testing.T) {
	server := awsTestServer("i-managed", "cbx_123456abcdef", "managed", "us-east-1")
	delete(server.Labels, "provider")
	fake := &fakeAWSClient{servers: []core.Server{server}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", AWSRegion: "us-east-1"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.Resolve(context.Background(), core.ResolveRequest{ID: "i-managed", ReleaseOnly: true})
	if err == nil || !strings.Contains(err.Error(), "not Crabbox-managed") {
		t.Fatalf("err=%v, want missing-provider rejection", err)
	}
}

func TestAWSReleaseRejectsForgedOrMismatchedOwnership(t *testing.T) {
	for _, test := range []struct {
		name    string
		mutate  func(*core.LeaseTarget)
		message string
	}{
		{
			name: "missing created-by tag",
			mutate: func(lease *core.LeaseTarget) {
				delete(lease.Server.Labels, "created_by")
			},
			message: "canonical Crabbox ownership tags",
		},
		{
			name: "mismatched lease tag",
			mutate: func(lease *core.LeaseTarget) {
				lease.LeaseID = "cbx_fedcba654321"
			},
			message: "matching canonical Crabbox ownership tags",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &fakeAWSClient{}
			oldClient := newAWSClient
			newAWSClient = func(context.Context, core.Config) (awsClient, error) {
				return fake, nil
			}
			t.Cleanup(func() { newAWSClient = oldClient })

			lease := core.LeaseTarget{
				Server:  awsTestServer("i-managed", "cbx_123456abcdef", "managed", "us-east-1"),
				LeaseID: "cbx_123456abcdef",
			}
			test.mutate(&lease)
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{Provider: "aws", AWSRegion: "us-east-1"}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: lease})
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("err=%v, want %q", err, test.message)
			}
			if len(fake.deletedInstances) != 0 {
				t.Fatalf("deleted instances=%v, want no destructive call", fake.deletedInstances)
			}
		})
	}
}

func TestAWSReleaseRemovesClaimWhenProviderKeyDeletionFails(t *testing.T) {
	testutil.IsolateUserDirs(t)
	leaseID := "cbx_abcdef123456"
	keyName := "crabbox-cbx-abcdef123456"
	server := awsTestServer("i-partial", leaseID, "partial-release", "us-west-2")
	server.Labels["provider_key"] = keyName
	server.Labels["aws_key_pair_id"] = "key-id-for-" + keyName
	cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2"}
	if err := core.ClaimLeaseTargetForRepoConfig(leaseID, "partial-release", cfg, server, core.SSHTarget{}, t.TempDir(), time.Minute, false); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	keyErr := errors.New("iam denied key deletion")
	fake := &fakeAWSClient{deleteKeyErr: keyErr}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	outcome, err := backend.ReleaseLeaseWithOutcome(context.Background(), core.ReleaseLeaseRequest{Lease: core.LeaseTarget{Server: server, LeaseID: leaseID}})
	if !outcome.Terminal {
		t.Errorf("key cleanup error hid confirmed instance deletion: %+v", outcome)
	}
	if !errors.Is(err, keyErr) {
		t.Fatalf("err=%v, want wrapped key deletion error", err)
	}
	if !strings.Contains(err.Error(), "provider key may be orphaned") || !strings.Contains(err.Error(), keyName) {
		t.Fatalf("err=%q, want orphaned provider key diagnostic", err)
	}
	if len(fake.deletedInstances) != 1 || fake.deletedInstances[0] != "i-partial" {
		t.Fatalf("deleted instances=%v, want terminated instance", fake.deletedInstances)
	}
	if len(fake.deletedKeys) != 1 || fake.deletedKeys[0] != server.Labels["aws_key_pair_id"] {
		t.Fatalf("deleted keys=%v, want failed immutable provider key cleanup attempt", fake.deletedKeys)
	}
	if claim, ok, err := core.ResolveLeaseClaim(leaseID); err != nil || ok || claim.LeaseID != "" {
		t.Fatalf("claim=%+v ok=%v err=%v, want removed claim after instance termination", claim, ok, err)
	}
}

func TestAWSSSMReleaseSkipsGuestSSHAndSurfacesSessionCleanupFailure(t *testing.T) {
	testutil.IsolateUserDirs(t)
	leaseID := "cbx_0abcde123456"
	keyName := core.ProviderKeyForLease(leaseID)
	server := awsTestServer("i-0123456789abcdef0", leaseID, "ssm-release", "us-west-2")
	server.Labels["aws_account_id"] = "123456789012"
	server.Labels["aws_ssh_transport"] = core.AWSSSHTransportSSM
	server.Labels["provider_key"] = keyName
	server.Labels["aws_key_pair_id"] = "key-id-for-" + keyName
	cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2", AWSSSHTransport: core.AWSSSHTransportSSM}
	if err := core.ClaimLeaseTargetForRepoConfig(leaseID, "ssm-release", cfg, server, core.SSHTarget{}, t.TempDir(), time.Minute, false); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	sessionErr := errors.New("ssm terminate denied")
	keyErr := errors.New("key cleanup denied")
	fake := &fakeAWSClient{terminateSSMErr: sessionErr, deleteKeyErr: keyErr}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	remoteCleanupCalls := 0
	outcome, err := backend.ReleaseLeaseWithOutcome(t.Context(), core.ReleaseLeaseRequest{
		Lease: core.LeaseTarget{Server: server, LeaseID: leaseID},
		GuardedRemoteCleanup: func(context.Context, core.LeaseTarget) {
			remoteCleanupCalls++
		},
	})
	if remoteCleanupCalls != 0 {
		t.Fatalf("SSM destructive release made %d guest SSH cleanup call(s)", remoteCleanupCalls)
	}
	if outcome.Terminal {
		t.Fatalf("unverified SSM cleanup produced a terminal outcome: %+v", outcome)
	}
	if !errors.Is(err, sessionErr) || !errors.Is(err, keyErr) {
		t.Fatalf("err=%v, want both session and key cleanup failures", err)
	}
	if !slices.Equal(fake.terminatedSSM, []string{server.CloudID}) || !slices.Equal(fake.deletedInstances, []string{server.CloudID}) || !slices.Equal(fake.deletedKeys, []string{server.Labels["aws_key_pair_id"]}) {
		t.Fatalf("cleanup order inputs sessions=%v instances=%v keys=%v", fake.terminatedSSM, fake.deletedInstances, fake.deletedKeys)
	}
	if !slices.Equal(fake.teardownEvents, []string{"ssm", "instance", "key"}) {
		t.Fatalf("teardown events=%v, want session then instance then key", fake.teardownEvents)
	}
	if _, err := core.ReadLeaseClaim(leaseID); err != nil {
		t.Fatalf("unverified cleanup removed retry authority: %v", err)
	}
}

func TestAWSDirectReleasePreservesGuardedGuestCleanup(t *testing.T) {
	testutil.IsolateUserDirs(t)
	leaseID := "cbx_0fedcb654321"
	server := awsTestServer("i-direct-release", leaseID, "direct-release", "us-west-2")
	server.Labels["provider_key"] = core.ProviderKeyForLease(leaseID)
	server.Labels["aws_key_pair_id"] = "key-id-for-" + server.Labels["provider_key"]
	cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2"}
	if err := core.ClaimLeaseTargetForRepoConfig(leaseID, "direct-release", cfg, server, core.SSHTarget{}, t.TempDir(), time.Minute, false); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	fake := &fakeAWSClient{}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	remoteCleanupCalls := 0
	err := backend.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{
		Lease: core.LeaseTarget{Server: server, LeaseID: leaseID},
		GuardedRemoteCleanup: func(context.Context, core.LeaseTarget) {
			remoteCleanupCalls++
		},
	})
	if err != nil || remoteCleanupCalls != 1 {
		t.Fatalf("err=%v remote cleanup calls=%d, want preserved direct guest cleanup", err, remoteCleanupCalls)
	}
}

func TestAWSSSMAcquireRollbackContinuesAfterSessionCleanupFailure(t *testing.T) {
	testutil.IsolateUserDirs(t)
	sessionErr := errors.New("describe sessions denied")
	fake := &fakeAWSClient{terminateSSMErr: sessionErr}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2", AWSSSHTransport: core.AWSSSHTransportSSM}
	err := cleanupAWSCreatedResources(t.Context(), io.Discard, cfg, "cbx_012345abcdef", "i-rollback", "key-rollback")
	if !errors.Is(err, sessionErr) {
		t.Fatalf("err=%v, want surfaced session cleanup failure", err)
	}
	if !slices.Equal(fake.teardownEvents, []string{"ssm", "instance", "key"}) {
		t.Fatalf("rollback teardown events=%v, want session failure not to block instance/key cleanup", fake.teardownEvents)
	}
}

func TestAWSSSMReleaseRejectsAccountMismatchBeforeTeardown(t *testing.T) {
	testutil.IsolateUserDirs(t)
	leaseID := "cbx_0123abcdef45"
	server := awsTestServer("i-account-mismatch", leaseID, "account-mismatch", "us-west-2")
	server.Labels["aws_account_id"] = "123456789012"
	server.Labels["aws_ssh_transport"] = core.AWSSSHTransportSSM
	server.Labels["provider_key"] = core.ProviderKeyForLease(leaseID)
	server.Labels["aws_key_pair_id"] = "key-id-for-" + server.Labels["provider_key"]
	cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2", AWSSSHTransport: core.AWSSSHTransportSSM}
	if err := core.ClaimLeaseTargetForRepoConfig(leaseID, "account-mismatch", cfg, server, core.SSHTarget{}, t.TempDir(), time.Minute, false); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	fake := &fakeAWSClient{accountID: "999999999999"}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	err := backend.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: core.LeaseTarget{Server: server, LeaseID: leaseID}})
	if err == nil || !strings.Contains(err.Error(), "current account does not match") {
		t.Fatalf("err=%v, want account scope rejection", err)
	}
	if len(fake.teardownEvents) != 0 {
		t.Fatalf("account mismatch reached destructive teardown: %v", fake.teardownEvents)
	}
}

func TestAWSSSMReleaseTreatsAbsentExactInstanceAsIdempotent(t *testing.T) {
	testutil.IsolateUserDirs(t)
	leaseID := "cbx_0a1b2c3d4e5f"
	server := awsTestServer("i-already-absent", leaseID, "already-absent", "us-west-2")
	server.Labels["provider_key"] = core.ProviderKeyForLease(leaseID)
	server.Labels["aws_key_pair_id"] = "key-id-for-" + server.Labels["provider_key"]
	claim := core.LeaseClaim{LeaseID: leaseID, Labels: maps.Clone(server.Labels)}
	fake := &fakeAWSClient{deleteServerErr: errors.New("InvalidInstanceID.NotFound")}
	err := deleteAWSReleaseServerWithClient(t.Context(), fake, core.Config{AWSSSHTransport: core.AWSSSHTransportSSM}, server, claim, io.Discard)
	if err != nil {
		t.Fatalf("idempotent absent release: %v", err)
	}
	if !slices.Equal(fake.teardownEvents, []string{"ssm", "instance", "key"}) {
		t.Fatalf("teardown events=%v, want absent instance to continue key cleanup", fake.teardownEvents)
	}
}

func TestAWSTouchUsesFallbackRegion(t *testing.T) {
	testutil.IsolateUserDirs(t)
	east := &fakeAWSClient{}
	west := &fakeAWSClient{}
	oldClient := newAWSClient
	newAWSClient = func(_ context.Context, cfg core.Config) (awsClient, error) {
		switch cfg.AWSRegion {
		case "us-east-1":
			return east, nil
		case "us-west-2":
			return west, nil
		default:
			t.Fatalf("unexpected region %q", cfg.AWSRegion)
			return nil, nil
		}
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := fixedAWSTestConfig()
	const leaseID = "cbx_abcdef123498"
	server := awsTestServer("i-west", leaseID, "west", "us-west-2")
	server.Labels["provider_key"] = core.ProviderKeyForLease(leaseID)
	server.Labels["aws_account_id"] = "123456789012"
	if err := core.ClaimLeaseTargetForConfig(leaseID, "west", cfg, server, core.SSHTarget{}, 45*time.Minute); err != nil {
		t.Fatal(err)
	}
	claim, err := core.ReadLeaseClaim(leaseID)
	if err != nil {
		t.Fatal(err)
	}
	core.SetServerLeaseClaimSnapshot(&server, claim, true)
	west.servers = []core.Server{server}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := backend.Touch(context.Background(), core.TouchRequest{Lease: core.LeaseTarget{Server: server, LeaseID: leaseID}, State: "ready"}); err != nil {
		t.Fatal(err)
	}
	if len(east.tagged) != 0 {
		t.Fatalf("east tagged=%v, want untouched", east.tagged)
	}
	if len(west.tagged) != 1 || west.tagged[0] != "i-west" {
		t.Fatalf("west tagged=%v, want i-west", west.tagged)
	}
}

func TestAWSCleanupRequiresExactClaimForFallbackRegionServer(t *testing.T) {
	testutil.IsolateUserDirs(t)
	tagOnly := awsTestServer("i-tag-only", "cbx_111111111111", "tag-only", "us-west-2")
	tagOnly.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	staleClaim := awsTestServer("i-stale", "cbx_333333333333", "stale", "us-west-2")
	staleClaim.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	owned := awsTestServer("i-owned", "cbx_444444444444", "owned", "us-west-2")
	owned.Labels["provider_key"] = "crabbox-cbx-444444444444"
	owned.Labels["aws_key_pair_id"] = "key-id-for-crabbox-cbx-444444444444"
	owned.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	unowned := awsTestServer("i-unowned", "cbx_222222222222", "unowned", "us-west-2")
	delete(unowned.Labels, "created_by")
	unowned.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	east := &fakeAWSClient{}
	west := &fakeAWSClient{servers: []core.Server{unowned, tagOnly, staleClaim, owned}}
	oldClient := newAWSClient
	newAWSClient = func(_ context.Context, cfg core.Config) (awsClient, error) {
		switch cfg.AWSRegion {
		case "us-east-1":
			return east, nil
		case "us-west-2":
			return west, nil
		default:
			t.Fatalf("unexpected region %q", cfg.AWSRegion)
			return nil, nil
		}
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	cfg.Capacity.Regions = []string{"us-east-1", "us-west-2"}
	claimCfg := core.Config{Provider: "aws", AWSRegion: "us-west-2"}
	staleOriginal := awsTestServer("i-stale-original", staleClaim.Labels["lease"], staleClaim.Labels["slug"], "us-west-2")
	if err := core.ClaimLeaseTargetForConfig(staleClaim.Labels["lease"], staleClaim.Labels["slug"], claimCfg, staleOriginal, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := core.ClaimLeaseTargetForConfig(owned.Labels["lease"], owned.Labels["slug"], claimCfg, owned, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "skip server id=i-unowned") || !strings.Contains(stderr.String(), "canonical Crabbox ownership tags missing") {
		t.Fatalf("stderr=%q, want unowned skip diagnostic", stderr.String())
	}
	if !strings.Contains(stderr.String(), "skip server id=i-tag-only") || !strings.Contains(stderr.String(), "skip server id=i-stale") || !strings.Contains(stderr.String(), "exact local claim missing or stale") {
		t.Fatalf("stderr=%q, want missing and stale claim skip diagnostics", stderr.String())
	}
	if len(east.deletedInstances) != 0 || len(east.deletedKeys) != 0 {
		t.Fatalf("east cleanup should be untouched: instances=%v keys=%v", east.deletedInstances, east.deletedKeys)
	}
	if len(west.deletedInstances) != 1 || west.deletedInstances[0] != "i-owned" {
		t.Fatalf("west deleted instances=%v, want i-owned", west.deletedInstances)
	}
	if len(west.deletedKeys) != 1 || west.deletedKeys[0] != "key-id-for-crabbox-cbx-444444444444" {
		t.Fatalf("west deleted keys=%v, want owned provider key", west.deletedKeys)
	}
	if _, ok, err := core.ResolveLeaseClaim(owned.Labels["lease"]); err != nil || ok {
		t.Fatalf("owned claim ok=%v err=%v, want removed after deletion", ok, err)
	}
	claim, ok, err := core.ResolveLeaseClaim(staleClaim.Labels["lease"])
	if err != nil || !ok || claim.CloudID != "i-stale-original" {
		t.Fatalf("stale claim=%+v ok=%v err=%v, want unchanged", claim, ok, err)
	}
}

func TestAWSCleanupDryRunRetainsExactClaim(t *testing.T) {
	testutil.IsolateUserDirs(t)
	server := awsTestServer("i-dry-run", "cbx_555555555555", "dry-run", "us-west-2")
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{servers: []core.Server{server}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		return fake, nil
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-west-2"}
	if err := core.ClaimLeaseTargetForConfig(server.Labels["lease"], server.Labels["slug"], cfg, server, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("dry-run cleanup mutated provider: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
	}
	claim, ok, err := core.ResolveLeaseClaim(server.Labels["lease"])
	if err != nil || !ok || claim.CloudID != server.CloudID {
		t.Fatalf("claim=%+v ok=%v err=%v, want retained", claim, ok, err)
	}
	if !strings.Contains(stderr.String(), "delete server id=i-dry-run") {
		t.Fatalf("stderr=%q, want report-only delete candidate", stderr.String())
	}
}

func TestAWSCleanupRejectsProviderKeyChangedFromExactClaim(t *testing.T) {
	isolateAWSClaimState(t)
	original := awsTestServer("i-stale", "cbx_666666666666", "stale", "us-east-1")
	original.Labels["provider_key"] = "crabbox-cbx-666666666666"
	original.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	candidate := original
	candidate.Labels = maps.Clone(original.Labels)
	candidate.Labels["provider_key"] = "crabbox-cbx-777777777777"
	fake := &fakeAWSClient{servers: []core.Server{candidate}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, original)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.getIDs) != 1 || fake.getIDs[0] != original.CloudID || len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("cleanup crossed changed claim key: gets=%v instances=%v keys=%v", fake.getIDs, fake.deletedInstances, fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "exact local claim missing or stale") {
		t.Fatalf("stderr=%q, want stale exact-claim skip", stderr.String())
	}
	assertAWSClaimCloudID(t, original.Labels["lease"], original.CloudID)
}

func TestAWSCleanupRevalidatesLiveOwnershipBeforeDelete(t *testing.T) {
	isolateAWSClaimState(t)
	snapshot := awsTestServer("i-stale", "cbx_111111111111", "stale", "us-east-1")
	snapshot.Labels["provider_key"] = "crabbox-cbx-111111111111"
	snapshot.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	live := snapshot
	live.Labels = maps.Clone(snapshot.Labels)
	delete(live.Labels, "created_by")
	fake := &fakeAWSClient{
		servers: []core.Server{snapshot},
		get:     map[string]core.Server{snapshot.CloudID: live},
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, snapshot)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.getIDs) != 2 || fake.getIDs[0] != snapshot.CloudID || fake.getIDs[1] != snapshot.CloudID {
		t.Fatalf("live lookups=%v, want destructive revalidation plus exact orphan check for %s", fake.getIDs, snapshot.CloudID)
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("cleanup crossed changed ownership: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "live instance no longer has canonical Crabbox ownership tags") {
		t.Fatalf("stderr=%q, want changed-ownership skip", stderr.String())
	}
	assertAWSClaimCloudID(t, snapshot.Labels["lease"], snapshot.CloudID)
}

func TestAWSCleanupRejectsChangedLiveProviderKey(t *testing.T) {
	isolateAWSClaimState(t)
	snapshot := awsTestServer("i-stale", "cbx_111111111111", "stale", "us-east-1")
	snapshot.Labels["provider_key"] = "crabbox-cbx-111111111111"
	snapshot.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	live := snapshot
	live.Labels = maps.Clone(snapshot.Labels)
	live.Labels["provider_key"] = "crabbox-cbx-222222222222"
	fake := &fakeAWSClient{
		servers: []core.Server{snapshot},
		get:     map[string]core.Server{snapshot.CloudID: live},
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, snapshot)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("cleanup trusted changed provider key: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "live instance provider key") {
		t.Fatalf("stderr=%q, want changed-provider-key skip", stderr.String())
	}
	assertAWSClaimCloudID(t, snapshot.Labels["lease"], snapshot.CloudID)
}

func TestAWSCleanupSkipsUnownedLiveProviderKey(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-stale", "cbx_111111111111", "stale", "us-east-1")
	server.Labels["provider_key"] = "crabbox-cbx-111111111111"
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{
		servers:        []core.Server{server},
		get:            map[string]core.Server{server.CloudID: server},
		validateKeyErr: core.NewAWSCleanupKeyOwnershipError("provider key ownership changed"),
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("cleanup crossed provider-key ownership mismatch: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "provider key ownership changed") {
		t.Fatalf("stderr=%q, want provider-key ownership skip", stderr.String())
	}
	assertAWSClaimCloudID(t, server.Labels["lease"], server.CloudID)
}

func TestAWSCleanupSkipsSameNameReplacementProviderKey(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-stale", "cbx_111111111111", "stale", "us-east-1")
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{
		servers:       []core.Server{server},
		get:           map[string]core.Server{server.CloudID: server},
		resolvedKeyID: "key-replacement-id",
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("cleanup deleted replacement resources: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "does not match exact claim identity") {
		t.Fatalf("stderr=%q, want immutable key mismatch", stderr.String())
	}
	assertAWSClaimCloudID(t, server.Labels["lease"], server.CloudID)
}

func TestAWSCleanupLegacyClaimSkipsUnboundProviderKey(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-legacy", "cbx_111111111111", "legacy", "us-east-1")
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{servers: []core.Server{server}, get: map[string]core.Server{server.CloudID: server}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	if err := core.ClaimLeaseTargetForConfig(server.Labels["lease"], server.Labels["slug"], cfg, server, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 1 || len(fake.validatedKeys) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("legacy cleanup instances=%v validated_keys=%v deleted_keys=%v", fake.deletedInstances, fake.validatedKeys, fake.deletedKeys)
	}
	assertAWSClaimMissing(t, server.Labels["lease"])
}

func TestAWSCleanupRevalidatesLiveEligibilityBeforeDelete(t *testing.T) {
	isolateAWSClaimState(t)
	snapshot := awsTestServer("i-renewed", "cbx_111111111111", "renewed", "us-east-1")
	snapshot.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	live := snapshot
	live.Labels = maps.Clone(snapshot.Labels)
	live.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(time.Hour))
	fake := &fakeAWSClient{servers: []core.Server{snapshot}, get: map[string]core.Server{snapshot.CloudID: live}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, snapshot)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 0 {
		t.Fatalf("cleanup deleted renewed instance: %v", fake.deletedInstances)
	}
	if !strings.Contains(stderr.String(), "reason=live instance") {
		t.Fatalf("stderr=%q, want renewed-live skip", stderr.String())
	}
	assertAWSClaimCloudID(t, snapshot.Labels["lease"], snapshot.CloudID)
}

func TestAWSCleanupContinuesWhenLiveCandidateAlreadyGone(t *testing.T) {
	isolateAWSClaimState(t)
	missing := awsTestServer("i-missing", "cbx_111111111111", "missing", "us-east-1")
	remaining := awsTestServer("i-remaining", "cbx_222222222222", "remaining", "us-east-1")
	for _, server := range []*core.Server{&missing, &remaining} {
		server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	}
	fake := &fakeAWSClient{
		servers: []core.Server{missing, remaining},
		get:     map[string]core.Server{remaining.CloudID: remaining},
		getErrs: map[string]error{missing.CloudID: core.Exit(4, "aws instance not found: %s", missing.CloudID)},
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, missing)
	claimAWSCleanupServer(t, cfg, remaining)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 1 || fake.deletedInstances[0] != remaining.CloudID {
		t.Fatalf("deleted=%v, want only remaining candidate", fake.deletedInstances)
	}
	if !strings.Contains(stderr.String(), "delete missing server recovery") {
		t.Fatalf("stderr=%q, want already-gone recovery", stderr.String())
	}
	wantKeys := []string{
		"key-id-for-" + core.ServerProviderKey(missing),
		"key-id-for-" + core.ServerProviderKey(remaining),
	}
	if len(fake.deletedKeys) != len(wantKeys) || fake.deletedKeys[0] != wantKeys[0] || fake.deletedKeys[1] != wantKeys[1] {
		t.Fatalf("deleted keys=%v, want %v", fake.deletedKeys, wantKeys)
	}
	assertAWSClaimMissing(t, missing.Labels["lease"])
	assertAWSClaimMissing(t, remaining.Labels["lease"])
}

func TestAWSCleanupRetainsMissingInstanceClaimWhenKeyOwnershipDrifts(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-missing", "cbx_111111111111", "missing", "us-east-1")
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{
		servers:        []core.Server{server},
		getErrs:        map[string]error{server.CloudID: core.Exit(4, "aws instance not found: %s", server.CloudID)},
		validateKeyErr: core.NewAWSCleanupKeyOwnershipError("replacement key"),
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedKeys) != 0 {
		t.Fatalf("deleted replacement key: %v", fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "replacement key") {
		t.Fatalf("stderr=%q, want key ownership skip", stderr.String())
	}
	assertAWSClaimCloudID(t, server.Labels["lease"], server.CloudID)
}

func TestAWSCleanupRetainsMissingInstanceClaimWhenKeyDeleteFails(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-missing", "cbx_111111111111", "missing", "us-east-1")
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	deleteErr := errors.New("delete key failed")
	fake := &fakeAWSClient{
		servers:      []core.Server{server},
		getErrs:      map[string]error{server.CloudID: core.Exit(4, "aws instance not found: %s", server.CloudID)},
		deleteKeyErr: deleteErr,
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); !errors.Is(err, deleteErr) {
		t.Fatalf("error=%v, want %v", err, deleteErr)
	}
	assertAWSClaimCloudID(t, server.Labels["lease"], server.CloudID)

	fake.servers = nil
	fake.deleteKeyErr = nil
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	assertAWSClaimMissing(t, server.Labels["lease"])
}

func TestAWSCleanupRecoversKeyForTerminalInstance(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-terminal", "cbx_111111111111", "terminal", "us-east-1")
	server.Status = "terminated"
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{get: map[string]core.Server{server.CloudID: server}}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedKeys) != 1 {
		t.Fatalf("deleted keys=%v, want terminal instance key recovery", fake.deletedKeys)
	}
	assertAWSClaimMissing(t, server.Labels["lease"])
}

func TestAWSCleanupOrphanRecoverySkipsDifferentAWSAccount(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-other-account", "cbx_111111111111", "other-account", "us-east-1")
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{accountID: "999999999999"}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	var stderr strings.Builder
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.getIDs) != 0 || len(fake.deletedKeys) != 0 {
		t.Fatalf("cross-account recovery read/deleted resources: gets=%v keys=%v", fake.getIDs, fake.deletedKeys)
	}
	if !strings.Contains(stderr.String(), "current AWS account differs") {
		t.Fatalf("stderr=%q, want account mismatch diagnostic", stderr.String())
	}
	assertAWSClaimCloudID(t, server.Labels["lease"], server.CloudID)
}

func TestAWSCleanupCopiedLeaseTagDoesNotSuppressOrphanRecovery(t *testing.T) {
	isolateAWSClaimState(t)
	claimed := awsTestServer("i-claimed", "cbx_111111111111", "claimed", "us-east-1")
	claimed.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	copy := awsTestServer("i-copy", claimed.Labels["lease"], "copy", "us-east-1")
	copy.Labels["expires_at"] = claimed.Labels["expires_at"]
	fake := &fakeAWSClient{
		servers: []core.Server{copy},
		getErrs: map[string]error{claimed.CloudID: core.Exit(4, "aws instance not found: %s", claimed.CloudID)},
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, claimed)
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.deletedInstances) != 0 || len(fake.deletedKeys) != 1 {
		t.Fatalf("cleanup instances=%v keys=%v, want only exact orphan key recovery", fake.deletedInstances, fake.deletedKeys)
	}
	assertAWSClaimMissing(t, claimed.Labels["lease"])
}

func TestAWSCleanupRetainsKeyAfterUncertainTerminationThenRecoversMissingInstance(t *testing.T) {
	isolateAWSClaimState(t)
	server := awsTestServer("i-raced", "cbx_333333333333", "raced", "us-east-1")
	server.Labels["provider_key"] = "crabbox-cbx-333333333333"
	server.Labels["expires_at"] = core.LeaseLabelTime(time.Now().Add(-time.Hour))
	fake := &fakeAWSClient{
		servers:         []core.Server{server},
		get:             map[string]core.Server{server.CloudID: server},
		deleteServerErr: core.Exit(4, "aws instance not found: %s", server.CloudID),
	}
	oldClient := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	claimAWSCleanupServer(t, cfg, server)
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if err := backend.Cleanup(context.Background(), core.CleanupRequest{}); !errors.Is(err, fake.deleteServerErr) {
		t.Fatalf("uncertain termination error=%v, want %v", err, fake.deleteServerErr)
	}
	if len(fake.deletedKeys) != 0 {
		t.Fatalf("uncertain termination deleted keys=%v", fake.deletedKeys)
	}
	assertAWSClaimCloudID(t, server.Labels["lease"], server.CloudID)
	fake.servers = nil
	fake.get = nil
	fake.getErr = core.Exit(4, "aws instance not found: %s", server.CloudID)
	if err := backend.Cleanup(t.Context(), core.CleanupRequest{}); err != nil {
		t.Fatalf("later missing-instance recovery: %v", err)
	}
	if len(fake.deletedKeys) != 1 || fake.deletedKeys[0] != "key-id-for-"+server.Labels["provider_key"] {
		t.Fatalf("deleted keys=%v, want raced instance key cleanup", fake.deletedKeys)
	}
	assertAWSClaimMissing(t, server.Labels["lease"])
}

func isolateAWSClaimState(t *testing.T) {
	t.Helper()
	testutil.IsolateUserDirs(t)
}

func claimAWSCleanupServer(t *testing.T, cfg core.Config, server core.Server) {
	t.Helper()
	server.Labels = maps.Clone(server.Labels)
	if server.Labels["aws_key_pair_id"] == "" {
		server.Labels["aws_key_pair_id"] = "key-id-for-" + core.ServerProviderKey(server)
	}
	if server.Labels["aws_account_id"] == "" {
		server.Labels["aws_account_id"] = "123456789012"
	}
	if err := core.ClaimLeaseTargetForConfig(server.Labels["lease"], server.Labels["slug"], cfg, server, core.SSHTarget{}, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func assertAWSClaimCloudID(t *testing.T, leaseID, cloudID string) {
	t.Helper()
	claim, ok, err := core.ResolveLeaseClaim(leaseID)
	if err != nil || !ok || claim.CloudID != cloudID {
		t.Fatalf("claim=%+v ok=%v err=%v, want cloud id %q", claim, ok, err, cloudID)
	}
}

func assertAWSClaimMissing(t *testing.T, leaseID string) {
	t.Helper()
	if claim, ok, err := core.ResolveLeaseClaim(leaseID); err != nil || ok {
		t.Fatalf("claim=%+v ok=%v err=%v, want removed", claim, ok, err)
	}
}

func TestAWSAcquireSuffixesSlugCollisionsAcrossRegions(t *testing.T) {
	testutil.IsolateUserDirs(t)
	stopErr := errors.New("stop after create")
	east := &fakeAWSClient{waitErr: stopErr}
	west := &fakeAWSClient{servers: []core.Server{awsTestServer("i-west", "cbx_west", "taken", "us-west-2")}}
	oldClient := newAWSClient
	newAWSClient = func(_ context.Context, cfg core.Config) (awsClient, error) {
		switch cfg.AWSRegion {
		case "us-east-1":
			return east, nil
		case "us-west-2":
			return west, nil
		default:
			t.Fatalf("unexpected region %q", cfg.AWSRegion)
			return nil, nil
		}
	}
	t.Cleanup(func() { newAWSClient = oldClient })

	cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1"}
	cfg.Capacity.Regions = []string{"us-east-1", "us-west-2"}
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.acquireOnce(context.Background(), false, "taken")
	if !errors.Is(err, stopErr) {
		t.Fatalf("err=%v, want controlled stop after create", err)
	}
	if len(east.createSlugs) != 1 {
		t.Fatalf("create slugs=%v, want one provisioning attempt", east.createSlugs)
	}
	if east.createSlugs[0] == "taken" || !strings.HasPrefix(east.createSlugs[0], "taken-") {
		t.Fatalf("create slug=%q, want suffixed collision slug", east.createSlugs[0])
	}
}

func awsTestServer(id, leaseID, slug, region string) core.Server {
	server := core.Server{
		CloudID:  id,
		Provider: "aws",
		Name:     slug,
		Labels: map[string]string{
			"crabbox":    "true",
			"created_by": "crabbox",
			"lease":      leaseID,
			"slug":       slug,
			"provider":   "aws",
			"aws_region": region,
		},
	}
	server.PublicNet.IPv4.IP = "203.0.113.20"
	return server
}

func TestBootstrapSSHHostRespectsNetworkMode(t *testing.T) {
	t.Parallel()
	base := core.Config{Provider: "aws"}
	base.Tailscale.Enabled = true
	base.Tailscale.HostnameTemplate = "crabbox-{slug}"
	for _, test := range []struct {
		name    string
		network core.NetworkMode
		enabled bool
		want    string
	}{
		{name: "auto", network: core.NetworkAuto, enabled: true, want: "203.0.113.10"},
		{name: "public", network: core.NetworkPublic, enabled: true, want: "203.0.113.10"},
		{name: "strict tailscale", network: core.NetworkTailscale, enabled: true, want: "crabbox-blue"},
		{name: "tailscale not provisioned", network: core.NetworkTailscale, enabled: false, want: "203.0.113.10"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := base
			cfg.Network = test.network
			cfg.Tailscale.Enabled = test.enabled
			if got := bootstrapSSHHost(cfg, "203.0.113.10", "cbx_testlease", "blue"); got != test.want {
				t.Fatalf("got %q want %q", got, test.want)
			}
		})
	}
}

func TestAWSAcquireUsesTailscaleHostnameForStrictModeAndExitNode(t *testing.T) {
	for _, test := range []struct {
		name        string
		network     core.NetworkMode
		want        string
		exit        string
		failTailnet bool
	}{
		{name: "auto exit node", network: core.NetworkAuto, exit: "100.100.100.100", want: "crabbox-bootstrap"},
		{name: "auto exit node fallback", network: core.NetworkAuto, exit: "100.100.100.100", failTailnet: true, want: "203.0.113.20"},
		{name: "public exit node", network: core.NetworkPublic, exit: "100.100.100.100", want: "203.0.113.20"},
		{name: "auto", network: core.NetworkAuto, want: "203.0.113.20"},
		{name: "public", network: core.NetworkPublic, want: "203.0.113.20"},
		{name: "tailscale", network: core.NetworkTailscale, want: "crabbox-bootstrap"},
	} {
		t.Run(test.name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			fake := &fakeAWSClient{}
			oldClient := newAWSClient
			newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
			oldBootstrap := bootstrapAWSWindowsDesktop
			var bootstrapHost string
			bootstrapAWSWindowsDesktop = func(_ context.Context, _ core.Config, target *core.SSHTarget, _ string, _ io.Writer) error {
				bootstrapHost = target.Host
				if test.failTailnet && target.Host == "crabbox-bootstrap" {
					return errors.New("tailnet unavailable")
				}
				if test.name == "auto exit node" && target.Host == "203.0.113.20" {
					return errors.New("asymmetric public path")
				}
				return nil
			}
			t.Cleanup(func() {
				newAWSClient = oldClient
				bootstrapAWSWindowsDesktop = oldBootstrap
			})

			cfg := core.Config{Provider: "aws", TargetOS: "linux", AWSRegion: "us-east-1", Network: test.network}
			cfg.Tailscale.ExitNode = test.exit
			cfg.Tailscale.Enabled = true
			cfg.Tailscale.AuthKey = "test-auth-key"
			cfg.Tailscale.HostnameTemplate = "crabbox-{slug}"
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			if _, err := backend.acquireOnce(context.Background(), false, "bootstrap"); err != nil {
				t.Fatal(err)
			}
			if bootstrapHost != test.want {
				t.Fatalf("bootstrap host=%q, want %q", bootstrapHost, test.want)
			}
		})
	}
}

func TestAWSAcquireStopsFreshRetryAfterRollbackFailure(t *testing.T) {
	for _, failure := range []string{"none", "instance", "key", "client"} {
		t.Run(failure, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			primary := core.Exit(5, "timed out waiting for SSH: fixture")
			debt := errors.New("cleanup unavailable")
			fake := &fakeAWSClient{}
			if failure == "instance" {
				fake.deleteServerErr = debt
			}
			if failure == "key" {
				fake.deleteKeyErr = debt
			}
			oldClient, oldBootstrap := newAWSClient, bootstrapAWSWindowsDesktop
			bootstrapReached := false
			newAWSClient = func(ctx context.Context, _ core.Config) (awsClient, error) {
				if failure == "client" && bootstrapReached {
					if _, bounded := ctx.Deadline(); bounded {
						return nil, debt
					}
				}
				return fake, nil
			}
			bootstrapAWSWindowsDesktop = func(context.Context, core.Config, *core.SSHTarget, string, io.Writer) error {
				bootstrapReached = true
				return primary
			}
			t.Cleanup(func() { newAWSClient = oldClient; bootstrapAWSWindowsDesktop = oldBootstrap })
			var stderr bytes.Buffer
			cfg := core.Config{Provider: "aws", AWSRegion: "us-east-1", AWSSSHCIDRs: []string{"198.51.100.7/32"}}
			b := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: &stderr}).(*awsLeaseBackend)
			_, err := b.Acquire(context.Background(), core.AcquireRequest{})
			want := 1
			if failure == "none" {
				want = 2
			}
			if fake.createCalls != want || !errors.Is(err, primary) {
				t.Fatalf("creates=%d error=%v", fake.createCalls, err)
			}
			wantCleanup := want
			if failure == "client" {
				wantCleanup = 0
			}
			wantKeyCleanup := wantCleanup
			if failure == "instance" {
				wantKeyCleanup = 0
			}
			if len(fake.deletedInstances) != wantCleanup || len(fake.deletedKeys) != wantKeyCleanup {
				t.Fatalf("cleanup changed: instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
			}
			for _, id := range fake.deletedInstances {
				if id != fake.created.CloudID {
					t.Fatalf("wrong instance cleanup: %v", fake.deletedInstances)
				}
			}
			for _, id := range fake.deletedKeys {
				if id != fake.created.Labels["aws_key_pair_id"] {
					t.Fatalf("wrong key cleanup: %v", fake.deletedKeys)
				}
			}
			if failure != "none" && (!errors.Is(err, debt) || strings.Contains(stderr.String(), "retrying with fresh lease")) {
				t.Fatalf("cleanup debt lost: error=%v stderr=%s", err, stderr.String())
			}
		})
	}
}

func TestAWSConfigShowCompletePassiveSection(t *testing.T) {
	projector, ok := any(Provider{}).(core.ProviderConfigShowProjector)
	if !ok {
		t.Fatal("actual provider has no passive config-show projector")
	}
	for _, tc := range []struct {
		name  string
		input core.Config
		want  map[string]any
		text  string
	}{
		{name: "nil", input: core.Config{}, want: map[string]any{"stockImage": false, "region": "", "ami": "", "securityGroupId": "", "subnetId": "", "instanceProfile": "", "rootGB": int32(0), "sshCIDRs": []string(nil)}, text: "aws region= root_gb=0 ssh_cidrs=-\n"},
		{name: "empty", input: core.Config{AWSSSHCIDRs: []string{}}, want: map[string]any{"stockImage": false, "region": "", "ami": "", "securityGroupId": "", "subnetId": "", "instanceProfile": "", "rootGB": int32(0), "sshCIDRs": []string{}}, text: "aws region= root_gb=0 ssh_cidrs=-\n"},
		{name: "raw-references-list", input: core.Config{AWSRegion: "raw-region", AWSAMI: "image-reference", AWSSGID: "group-reference", AWSSubnetID: "subnet-reference", AWSProfile: "guest-profile-reference", AWSRootGB: 2147483647, AWSSSHCIDRs: []string{"second", "first", "second", " "}}, want: map[string]any{"stockImage": false, "region": "raw-region", "ami": "image-reference", "securityGroupId": "group-reference", "subnetId": "subnet-reference", "instanceProfile": "guest-profile-reference", "rootGB": int32(2147483647), "sshCIDRs": []string{"second", "first", "second", " "}}, text: "aws region=raw-region root_gb=2147483647 ssh_cidrs=second,first,second, \n"},
		{name: "whitespace-empty-elements", input: core.Config{AWSRegion: " ", AWSAMI: " ", AWSSGID: " ", AWSSubnetID: " ", AWSProfile: " ", AWSRootGB: -1, AWSSSHCIDRs: []string{"", ""}}, want: map[string]any{"stockImage": false, "region": " ", "ami": " ", "securityGroupId": " ", "subnetId": " ", "instanceProfile": " ", "rootGB": int32(-1), "sshCIDRs": []string{"", ""}}, text: "aws region=  root_gb=-1 ssh_cidrs=,\n"},
	} {
		for _, selected := range []string{"aws", "static"} {
			t.Run(tc.name+"/"+selected, func(t *testing.T) {
				cfg := tc.input
				cfg.Provider = selected
				before := cfg
				before.AWSSSHCIDRs = slices.Clone(cfg.AWSSSHCIDRs)
				section := projector.ConfigShowSection(cfg)
				if section.JSONKey != "aws" || section.TextLabel != "aws" || !reflect.DeepEqual(section.Providers, []string{"aws"}) {
					t.Fatalf("section metadata=%#v", section)
				}
				wantOrder := []string{"region", "ami", "stockImage", "securityGroupId", "subnetId", "instanceProfile", "rootGB", "sshCIDRs"}
				if len(section.Fields) != len(wantOrder) {
					t.Fatalf("field count=%d want %d", len(section.Fields), len(wantOrder))
				}
				got := map[string]any{}
				line := section.TextLabel
				for i, field := range section.Fields {
					if field.JSONName != wantOrder[i] {
						t.Fatalf("field %d name=%q want %q", i, field.JSONName, wantOrder[i])
					}
					got[field.JSONName] = field.JSONValue
					if field.TextName != "" {
						line += " " + field.TextName + "=" + field.TextValue
					}
				}
				line += "\n"
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("public fields=%#v want %#v", got, tc.want)
				}
				if line != tc.text {
					t.Fatalf("text=%q want %q", line, tc.text)
				}
				if !reflect.DeepEqual(cfg, before) {
					t.Fatal("projection mutated supplied configuration")
				}
			})
		}
	}
}

func TestAWSFixedAcquirePreservesLegacyRootDefault(t *testing.T) {
	testutil.IsolateUserDirs(t)
	fake := &fakeAWSClient{}
	restore := installFixedAWSTestClient(t, fake)
	defer restore()
	cfg := fixedAWSTestConfig()
	cfg.Class = "tiny"
	cfg.AWSRootGB = 400
	req := core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}, Keep: true, RequestedLeaseID: "cbx_abcdef123456", RequestedSlug: "fixed-root"}
	first := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	lease, err := first.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AWSRootGB = 0
	replay := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	replayed, err := replay.Acquire(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Server.CloudID != lease.Server.CloudID || fake.createCalls != 1 {
		t.Fatalf("legacy root replay allocated: calls=%d", fake.createCalls)
	}
	cfg.AWSRootGB = 40
	drift := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	if _, err := drift.Acquire(context.Background(), req); err == nil || !strings.Contains(err.Error(), "lease_id_conflict") {
		t.Fatalf("explicit root drift: %v", err)
	}
}

func TestAWSStockImageRequiresBroker(t *testing.T) {
	for _, tc := range []struct {
		name        string
		coordinator string
		mode        core.BrokerMode
		allowed     bool
	}{
		{"direct", "", core.BrokerModeManaged, false},
		{"managed", "https://coordinator.example", core.BrokerModeManaged, true},
		{"registered direct", "https://coordinator.example", core.BrokerModeRegistered, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (Provider{}).Configure(core.Config{AWSStockImage: true, Coordinator: tc.coordinator, BrokerMode: tc.mode}, core.Runtime{})
			if tc.allowed {
				if err != nil {
					t.Fatalf("brokered stock source rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "requires brokered AWS") {
				t.Fatalf("stock source must not silently use direct image selection: %v", err)
			}
		})
	}
}

func TestAWSResourceConstrainedAcquireRetainsRollbackOnUnverifiedType(t *testing.T) {
	for _, actual := range []string{"", "t3.small"} {
		t.Run(actual, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			cfg := core.Config{Provider: "aws", TargetOS: core.TargetLinux, AWSRegion: "us-west-2", ServerType: "c7a.2xlarge", Capacity: core.CapacityConfig{MinVCPUs: 8}}
			fake := &fakeAWSClient{created: awsTestServer("i-created", "cbx_created", "created", "us-west-2"), createCfg: cfg}
			fake.created.ServerType.Name = actual
			oldClient := newAWSClient
			newAWSClient = func(context.Context, core.Config) (awsClient, error) { return fake, nil }
			t.Cleanup(func() { newAWSClient = oldClient })
			backend := NewAWSLeaseBackend(core.ProviderSpec{}, cfg, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
			_, err := backend.acquireOnce(context.Background(), false, "")
			if err == nil || !strings.Contains(err.Error(), "unverified instance type") {
				t.Fatalf("err=%v", err)
			}
			if !slices.Equal(fake.deletedInstances, []string{"i-created"}) || len(fake.deletedKeys) != 1 {
				t.Fatalf("cleanup instances=%v keys=%v", fake.deletedInstances, fake.deletedKeys)
			}
		})
	}
}

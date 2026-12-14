package colab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const workdir = "/content/crabbox"
const cleanupLimit = 90 * time.Second

type runtimeClient interface {
	preflight(context.Context) error
	create(context.Context, string, string) (string, error)
	exists(context.Context, string, string) (bool, error)
	stop(context.Context, string, string) error
	upload(context.Context, string, string, string, string) error
	exec(context.Context, string, string, []string, io.Writer, io.Writer) (int, error)
}

type backend struct {
	spec    core.ProviderSpec
	cfg     core.Config
	rt      core.Runtime
	connect func() (runtimeClient, error)
}

var _ core.DelegatedRunBackend = (*backend)(nil)

func NewColabBackend(spec core.ProviderSpec, cfg core.Config, rt core.Runtime) core.Backend {
	cfg.Provider = providerName
	if rt.Stderr == nil {
		rt.Stderr = io.Discard
	}
	return &backend{spec: spec, cfg: cfg, rt: rt, connect: func() (runtimeClient, error) { return newTransport() }}
}

func (b *backend) Spec() core.ProviderSpec { return b.spec }

func (b *backend) Warmup(context.Context, core.WarmupRequest) error {
	return core.Exit(2, "colab supports one-shot runs only")
}

func (b *backend) Doctor(ctx context.Context, _ core.DoctorRequest) (core.DoctorResult, error) {
	c, err := b.connect()
	if err != nil {
		return core.DoctorResult{}, err
	}
	if err = c.preflight(ctx); err != nil {
		return core.DoctorResult{}, err
	}
	rows, err := inventory(ctx, c)
	if err != nil {
		return core.DoctorResult{}, err
	}
	return core.InventoryDoctorResult(providerName, len(rows)), nil
}

func sessionName(id string) string { return "crabbox-" + strings.TrimPrefix(id, "cbx_") }

func (b *backend) acquire(ctx context.Context, c runtimeClient, r core.RunRequest) (core.LeaseClaim, error) {
	id := core.NewLeaseID()
	slug, err := core.AllocateClaimLeaseSlug(id, r.RequestedSlug)
	if err != nil {
		return core.LeaseClaim{}, err
	}
	name := sessionName(id)
	endpoint, err := c.create(ctx, name, gpu(b.cfg))
	if err != nil || endpoint == "" {
		if err == nil {
			err = errors.New("missing endpoint")
		}
		return core.LeaseClaim{}, fmt.Errorf("colab create failed; inspect colab sessions for %s before retrying: %w", name, err)
	}
	labels := map[string]string{"provider": providerName, "lease": id, "slug": slug, "target": "linux", "session": name, "accelerator": core.Blank(gpu(b.cfg), "CPU")}
	server := core.Server{Provider: providerName, CloudID: endpoint, Labels: labels}
	claim, err := core.ClaimLeaseTargetForRepoConfigScopeIfUnchangedDurableAfterContext(ctx, id, slug, b.cfg, name, server, core.SSHTarget{}, r.Repo.Root, b.cfg.IdleTimeout, false, core.LeaseClaim{}, false, func() error {
		ok, e := c.exists(ctx, name, endpoint)
		if e != nil {
			return e
		}
		if !ok {
			return errors.New("colab session disappeared before claim publication")
		}
		return nil
	})
	if err != nil {
		rollback := core.CleanupLeaseClaimIfUnchangedAfter(id, core.LeaseClaim{}, false, func() error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
			defer cancel()
			return c.stop(cleanup, name, endpoint)
		})
		if rollback != nil {
			return core.LeaseClaim{}, fmt.Errorf("inspect colab session %s; rollback unconfirmed: %w", name, errors.Join(err, rollback))
		}
		return core.LeaseClaim{}, err
	}
	return claim, nil
}

func (b *backend) Run(ctx context.Context, r core.RunRequest) (core.RunResult, error) {
	var c runtimeClient
	var claim core.LeaseClaim
	var script string
	if b.cfg.TTL > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.cfg.TTL)
		defer cancel()
	}
	return shared.RunDelegatedSandbox(ctx, r, shared.DelegatedSandboxLifecycle{
		Provider: providerName, Runtime: b.rt, Workdir: workdir, TTL: b.cfg.TTL, CleanupTimeout: cleanupLimit,
		Preflight: func(ctx context.Context) error {
			if r.ID != "" || r.ReuseLease || r.Reclaim || r.Keep || r.KeepOnFailure || r.SyncOnly {
				return core.Exit(2, "colab requires a new one-shot run without retention or reuse")
			}
			if strings.TrimSpace(r.Repo.Root) == "" || len(r.Command) == 0 {
				return core.Exit(2, "colab requires a repository root and command")
			}
			for key := range r.Env {
				if core.IsRunExecutionMetadataEnvName(key) || (!r.EnvSummary && (key == "CI" || key == "NODE_OPTIONS")) {
					continue
				}
				return core.Exit(2, "colab does not support environment forwarding")
			}
			if r.EnvHelper != "" || core.HasDelegatedRunDownloadRequests(r) || r.ChecksumSync {
				return core.Exit(2, "colab does not support environment helpers, downloads or checksum sync")
			}
			if err := core.RejectDelegatedSyncOptionsForSpec(b.spec, r); err != nil {
				return err
			}
			intent, err := core.ParseCommandIntent(r.Command, r.ShellMode, r.CommandLiteralArgs)
			if err != nil {
				return err
			}
			script = "cd " + core.ShellQuote(workdir) + " && " + intent.ShellSource()
			c, err = b.connect()
			if err != nil {
				return err
			}
			return c.preflight(ctx)
		},
		Workspace: func() shared.SandboxWorkspace {
			w := core.NewArchiveWorkspace(b.cfg, b.rt, r, providerName, workdir)
			w.RemoteArchivePrefix = "crabbox-colab-sync-"
			w.Upload = func(ctx context.Context, path string, src io.Reader) error {
				f, ok := src.(*os.File)
				if !ok {
					return errors.New("colab requires a local sync archive")
				}
				return core.WithLeaseClaimUnchangedContext(ctx, claim.LeaseID, claim, func() error { return c.upload(ctx, claim.ProviderScope, claim.CloudID, f.Name(), path) })
			}
			w.Exec = func(ctx context.Context, cmd string) error {
				code, err := execute(ctx, c, claim, cmd, io.Discard, b.rt.Stderr)
				if err == nil && code != 0 {
					return core.Exit(code, "colab workspace setup failed")
				}
				return err
			}
			return w
		},
		Acquire: func(ctx context.Context) (shared.DelegatedSandbox, error) {
			var err error
			claim, err = b.acquire(ctx, c, r)
			if err != nil {
				return shared.DelegatedSandbox{}, err
			}
			fmt.Fprintf(b.rt.Stderr, "leased %s slug=%s provider=colab\n", claim.LeaseID, claim.Slug)
			return shared.DelegatedSandbox{LeaseID: claim.LeaseID, Slug: claim.Slug, CleanupCommand: "crabbox stop --provider colab --id " + claim.LeaseID}, nil
		},
		Command: func(context.Context) (shared.DelegatedSandboxCommand, error) {
			return shared.DelegatedSandboxCommand{OutputScope: core.RunOutputProvider, Run: func(ctx context.Context, out, errOut io.Writer) (int, error) {
				return execute(ctx, c, claim, script, out, errOut)
			}}, nil
		},
		Cleanup: func(ctx context.Context) error { return release(ctx, c, claim) },
	})
}

func execute(ctx context.Context, c runtimeClient, claim core.LeaseClaim, script string, out, errOut io.Writer) (int, error) {
	// Only fence admission: stop must be able to interrupt a running command.
	// The transport rechecks the endpoint and never creates on exec.
	if err := core.WithLeaseClaimUnchangedContext(ctx, claim.LeaseID, claim, func() error { return nil }); err != nil {
		return 1, err
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				current, present, err := core.ReadLeaseClaimWithPresence(claim.LeaseID)
				if err != nil || !present || current.Revision != claim.Revision {
					cancel(errors.New("Colab lease stopped or ownership changed"))
					return
				}
			}
		}
	}()
	code, err := c.exec(runCtx, claim.ProviderScope, claim.CloudID, []string{"bash", "-c", script}, out, errOut)
	cancel(nil)
	<-done
	if err != nil && errors.Is(err, context.Canceled) {
		return 1, context.Cause(runCtx)
	}
	return code, err
}

package colab

import (
	"context"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

func binding(c core.LeaseClaim) (shared.ClaimBinding, error) {
	if !core.IsCanonicalLeaseID(c.LeaseID) || c.Revision == "" || c.CloudID == "" || c.Slug == "" {
		return shared.ClaimBinding{}, shared.ErrStrictClaimMismatch
	}
	name := sessionName(c.LeaseID)
	want := shared.ClaimBinding{Provider: providerName, LeaseID: c.LeaseID, Slug: c.Slug, CloudID: c.CloudID, ProviderScope: name, ExactProviderScope: true, RequiredLabels: map[string]string{"session": name}}
	return want, shared.ValidateClaimBinding(c, want)
}

func resolve(id string) (core.LeaseClaim, error) {
	if id == "" {
		return core.LeaseClaim{}, core.Exit(2, "colab requires a claimed lease ID or slug")
	}
	c, ok, exact, err := core.ResolveLeaseClaimForProviderWithExact(id, providerName)
	if err != nil {
		return c, err
	}
	if !ok || (exact || core.IsCanonicalLeaseID(id)) && (!exact || id != c.LeaseID) {
		return c, shared.ErrStrictClaimMismatch
	}
	_, err = binding(c)
	return c, err
}

func release(ctx context.Context, t runtimeClient, c core.LeaseClaim) error {
	want, err := binding(c)
	if err != nil {
		return err
	}
	return shared.RemoveExactClaimAfterContext(ctx, c, want, func() error {
		ctx, cancel := context.WithTimeout(ctx, cleanupLimit)
		defer cancel()
		return t.stop(ctx, c.ProviderScope, c.CloudID)
	})
}

func (b *backend) Stop(ctx context.Context, r core.StopRequest) error {
	c, err := resolve(r.ID)
	if err != nil {
		return err
	}
	t, err := b.connect()
	if err != nil {
		return err
	}
	return release(ctx, t, c)
}

func (b *backend) Status(ctx context.Context, r core.StatusRequest) (core.StatusView, error) {
	c, err := resolve(r.ID)
	if err != nil {
		return core.StatusView{}, err
	}
	t, err := b.connect()
	if err != nil {
		return core.StatusView{}, err
	}
	return shared.PollStatus(ctx, r, func() time.Time { return core.ClockNow(b.rt.Clock) }, func(ctx context.Context) (core.StatusView, bool, error) {
		ok, err := t.exists(ctx, c.ProviderScope, c.CloudID)
		if err != nil {
			return core.StatusView{}, false, err
		}
		if !ok {
			return core.StatusView{}, false, core.Exit(4, "colab assignment not found")
		}
		return core.StatusView{ID: c.LeaseID, Slug: c.Slug, Provider: providerName, TargetOS: "linux", State: "running", ServerID: c.CloudID, ServerType: c.Labels["accelerator"], Labels: c.Labels, Ready: true}, false, nil
	}, func() error { return core.Exit(5, "colab status timed out") })
}

func (b *backend) List(ctx context.Context, _ core.ListRequest) ([]core.LeaseView, error) {
	t, err := b.connect()
	if err != nil {
		return nil, err
	}
	return inventory(ctx, t)
}

func inventory(ctx context.Context, t runtimeClient) ([]core.LeaseView, error) {
	claims, err := core.ListLeaseClaims()
	if err != nil {
		return nil, err
	}
	rows := []core.LeaseView{}
	for _, c := range claims {
		if c.Provider != providerName {
			continue
		}
		if _, err := binding(c); err != nil {
			return nil, err
		}
		ok, err := t.exists(ctx, c.ProviderScope, c.CloudID)
		if err != nil {
			return nil, err
		}
		if ok {
			s := core.Server{Provider: providerName, Name: c.ProviderScope, CloudID: c.CloudID, Status: "running", Labels: c.Labels}
			s.ServerType.Name = c.Labels["accelerator"]
			rows = append(rows, s)
		}
	}
	return rows, nil
}

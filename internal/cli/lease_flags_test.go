package cli

import (
	"context"
	"errors"
	"io"
	"testing"
)

type policyAdmissionTestProvider struct {
	Provider
	backend Backend
}

func (p policyAdmissionTestProvider) Configure(Config, Runtime) (Backend, error) {
	return p.backend, nil
}

type policyAdmissionTestBackend struct {
	spec         ProviderSpec
	resolveCalls int
	resolveErr   error
}

func (b *policyAdmissionTestBackend) Spec() ProviderSpec { return b.spec }
func (b *policyAdmissionTestBackend) Resolve(context.Context, ResolveRequest) (LeaseTarget, error) {
	b.resolveCalls++
	return LeaseTarget{}, b.resolveErr
}

type policyAdmissionCapableTestBackend struct {
	*policyAdmissionTestBackend
	observed    SSHKEXPolicy
	validateErr error
}

func (b *policyAdmissionCapableTestBackend) ValidateSSHLoginPolicy(_ context.Context, req ResolveRequest, policy SSHKEXPolicy) error {
	if req.SSHKEXPolicy != policy {
		return errors.New("request lost policy")
	}
	b.observed = policy
	return b.validateErr
}

func TestLoginKEXAdmissionPrecedesProviderResolve(t *testing.T) {
	original := providerRegistry["ssh"]
	t.Cleanup(func() { providerRegistry["ssh"] = original })
	resolved := errors.New("reached owning resolver")
	base := &policyAdmissionTestBackend{spec: original.Spec(), resolveErr: resolved}
	cfg := baseConfig()
	setProviderSelection(&cfg, "ssh", providerSelectionFlag)
	cfg.Static.Host = "127.0.0.1"
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	req := ResolveRequest{SSHKEXPolicy: SSHKEXHybridRequired, NoLocalStateMutations: true}
	providerRegistry["ssh"] = policyAdmissionTestProvider{Provider: original, backend: base}
	var policyErr *SSHKEXPolicyError
	if _, err := app.resolveSSHLeaseWithRequestConfig(context.Background(), &cfg, req, true); !errors.As(err, &policyErr) || base.resolveCalls != 0 {
		t.Fatalf("unsupported provider reached Resolve: calls=%d err=%v", base.resolveCalls, err)
	}
	denied := errors.New("route not admitted")
	capable := &policyAdmissionCapableTestBackend{policyAdmissionTestBackend: base, validateErr: denied}
	providerRegistry["ssh"] = policyAdmissionTestProvider{Provider: original, backend: capable}
	if _, err := app.resolveSSHLeaseWithRequestConfig(context.Background(), &cfg, req, true); !errors.Is(err, denied) || base.resolveCalls != 0 || capable.observed != req.SSHKEXPolicy {
		t.Fatalf("provider policy admission: calls=%d observed=%s err=%v", base.resolveCalls, capable.observed, err)
	}
	capable.validateErr = nil
	if _, err := app.resolveSSHLeaseWithRequestConfig(context.Background(), &cfg, req, true); !errors.Is(err, resolved) || base.resolveCalls != 1 {
		t.Fatalf("admitted request did not reach Resolve once: calls=%d err=%v", base.resolveCalls, err)
	}
	providerRegistry["ssh"] = policyAdmissionTestProvider{Provider: original, backend: base}
	req.SSHKEXPolicy = SSHKEXProviderDefault
	if _, err := app.resolveSSHLeaseWithRequestConfig(context.Background(), &cfg, req, true); !errors.Is(err, resolved) || base.resolveCalls != 2 {
		t.Fatalf("legacy backend compatibility: calls=%d err=%v", base.resolveCalls, err)
	}
}

func TestLoginKEXInvalidFlagRejectedBeforeResolution(t *testing.T) {
	for _, command := range []string{"ssh", "connect"} {
		app := App{Stdout: io.Discard, Stderr: io.Discard}
		if _, err := app.resolveSSHCommandTarget(context.Background(), command, []string{"--ssh-kex-policy=prefer-hybrid"}, false); err == nil || err.Error() != "invalid SSH KEX policy; expected provider-default, hybrid-required, or classical-only" {
			t.Fatalf("%s invalid flag error=%v", command, err)
		}
	}
}

func TestLeaseRoutingSkipsUnrelatedClaimsForAnEmptyIdentifier(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := leaseClaimPath("cbx_1257aaaa0010")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, "{")

	fs := newFlagSet("test", io.Discard)
	cfg := Config{Provider: "hetzner"}
	if err := autoRouteLeaseProviderForIdentifier(&cfg, fs, ""); err != nil || cfg.Provider != "hetzner" {
		t.Fatalf("empty identifier: provider=%q, err=%v", cfg.Provider, err)
	}

	err = autoRouteLeaseProviderForIdentifier(&cfg, fs, "some-slug")
	var claimErr *leaseClaimFileError
	if !errors.As(err, &claimErr) || claimErr.code != "invalid_json" {
		t.Fatalf("named identifier: got %v, want invalid claim JSON", err)
	}
}

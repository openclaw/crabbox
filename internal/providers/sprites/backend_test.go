package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

func TestSpritesSSHTargetUsesSpriteProxy(t *testing.T) {
	target := spritesSSHTarget("crabbox-blue-lobster-12345678", "/tmp/key")
	if target.User != "sprite" || target.Host != "crabbox-blue-lobster-12345678" || target.Port != "22" {
		t.Fatalf("target=%#v", target)
	}
	if !target.SSHConfigProxy || target.ProxyCommand != "sprite proxy -s %h -W 22" {
		t.Fatalf("proxy target=%#v", target)
	}
}

func TestSpritesLabelsRoundTripLeaseAndSlug(t *testing.T) {
	labels := spritesAPILabels("cbx_abcdef123456", "blue-lobster")
	sprite := spritesInfo{Name: "crabbox-blue-lobster-12345678", Labels: labels}
	if !isCrabboxSprite(sprite) {
		t.Fatal("expected crabbox sprite")
	}
	if got := spritesLeaseID(sprite); got != "cbx_abcdef123456" {
		t.Fatalf("lease=%q", got)
	}
	if got := spritesSlug("cbx_abcdef123456", sprite); got != "blue-lobster" {
		t.Fatalf("slug=%q", got)
	}
}

func TestSpritesObservationOmitsUnavailableHistory(t *testing.T) {
	testutil.IsolateUserDirs(t)
	cfg := core.BaseConfig()
	cfg.Provider, cfg.TTL, cfg.IdleTimeout = spritesProvider, 2*time.Hour, 45*time.Minute
	cfg.Sprites.WorkRoot = "/home/sprite/crabbox"
	b := &spritesBackend{cfg: cfg}
	sprite := spritesInfo{
		ID: "sprite-observed", Name: "crabbox-observed", Organization: "example-org", Status: "cold",
		URL: "https://sprite.example.test", Labels: spritesAPILabels("cbx_abcdef123456", "observed"),
	}
	server := b.spriteToServer(sprite, nil)
	if server.CloudID != sprite.Name || server.Status != "cold" || server.Labels["sprites_resource_id"] != sprite.ID || server.Labels["url"] != sprite.URL {
		t.Fatalf("native facts changed: %#v", server)
	}
	for _, key := range []string{"created_at", "updated_at", "last_touched_at", "expires_at", "ttl_secs", "idle_timeout", "idle_timeout_secs", "keep"} {
		if value, exists := server.Labels[key]; exists {
			t.Errorf("observation invented %s=%q from reader configuration", key, value)
		}
	}
}

func TestSpritesObservationAndClaimPublicationUseRecordedPolicy(t *testing.T) {
	cfg := core.BaseConfig()
	cfg.Provider, cfg.TTL, cfg.IdleTimeout = spritesProvider, 2*time.Hour, 45*time.Minute
	cfg.Sprites.WorkRoot = "/home/sprite/crabbox"
	b := &spritesBackend{cfg: cfg}
	sprite := spritesInfo{ID: "sprite-observed", Name: "crabbox-observed", Status: "cold", Labels: spritesAPILabels("cbx_abcdef123456", "observed")}
	history := core.LeaseClaim{
		IdleTimeoutSeconds: 300, LastUsedAt: "2026-01-02T03:04:05Z",
		Labels: map[string]string{
			"created_at": "1767320000", "last_touched_at": "1767320100", "expires_at": "1767320400",
			"idle_timeout": "300", "idle_timeout_secs": "300", "ttl_secs": "600", "keep": "false",
		},
	}
	before, _ := json.Marshal(history)
	observed := b.spriteToServer(sprite, &history)
	if observed.Labels["idle_timeout_secs"] != "300" || observed.Labels["ttl_secs"] != "600" || observed.Labels["keep"] != "false" || observed.Labels["last_touched_at"] != core.LeaseLabelTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("observation did not use recorded history: %v", observed.Labels)
	}
	for _, key := range []string{"created_at", "expires_at"} {
		if _, exists := observed.Labels[key]; exists {
			t.Errorf("local policy %s was presented as native history", key)
		}
	}
	prepared := b.claimServer(sprite, history.Labels)
	for key, want := range history.Labels {
		if got := prepared.Labels[key]; got != want {
			t.Errorf("endpoint publication changed %s=%q, want %q", key, got, want)
		}
	}
	prepared.Labels["keep"] = "true"
	after, _ := json.Marshal(history)
	if string(before) != string(after) {
		t.Fatal("projection mutated recorded history")
	}
}

func TestCrabboxSpriteOwnershipRequiresLabels(t *testing.T) {
	sprite := spritesInfo{Name: "crabbox-handmade"}
	if isCrabboxSprite(sprite) {
		t.Fatal("prefix-only sprite should not be treated as Crabbox-owned")
	}
	if !isLegacyCrabboxSpriteName(sprite) {
		t.Fatal("expected legacy Crabbox name recognition")
	}
}

func TestCleanSpritesWorkRootRejectsBroadPaths(t *testing.T) {
	for _, path := range []string{"/", "/home", "/home/sprite", "/tmp", "relative"} {
		if err := cleanSpritesWorkRoot(path); err == nil {
			t.Fatalf("expected %q to be rejected", path)
		}
	}
	if err := cleanSpritesWorkRoot("/home/sprite/crabbox"); err != nil {
		t.Fatalf("work root rejected: %v", err)
	}
}

func TestResolveSpriteNameAcceptsSprPrefix(t *testing.T) {
	backend := &spritesBackend{client: &fakeSpritesAPI{
		get: spritesInfo{Name: "crabbox-blue-lobster-12345678", Labels: spritesAPILabels("cbx_abcdef123456", "blue-lobster")},
	}}
	name, leaseID, slug, err := backend.resolveSpriteName(context.Background(), "spr_crabbox-blue-lobster-12345678", false)
	if err != nil {
		t.Fatal(err)
	}
	if name != "crabbox-blue-lobster-12345678" || leaseID != "cbx_abcdef123456" || slug != "blue-lobster" {
		t.Fatalf("name=%q lease=%q slug=%q", name, leaseID, slug)
	}
}

func TestResolveSpriteNameRejectsPrefixOnlyWithoutReclaim(t *testing.T) {
	backend := &spritesBackend{client: &fakeSpritesAPI{
		get: spritesInfo{Name: "crabbox-handmade"},
	}}
	_, _, _, err := backend.resolveSpriteName(context.Background(), "crabbox-handmade", false)
	if err == nil || !strings.Contains(err.Error(), "has no Crabbox labels") {
		t.Fatalf("err=%v, want prefix-only reclaim error", err)
	}
}

func TestResolveSpriteNameAcceptsPrefixOnlyWithReclaim(t *testing.T) {
	backend := &spritesBackend{client: &fakeSpritesAPI{
		get: spritesInfo{Name: "crabbox-handmade"},
	}}
	name, leaseID, _, err := backend.resolveSpriteName(context.Background(), "crabbox-handmade", true)
	if err != nil {
		t.Fatal(err)
	}
	if name != "crabbox-handmade" || leaseID != "spr_crabbox-handmade" {
		t.Fatalf("name=%q lease=%q", name, leaseID)
	}
}

func TestResolveSpriteNameUsesAdoptedSpriteNameFromClaim(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := core.ClaimLeaseForRepoProvider("spr_handmade-sprite", "adopted", spritesProvider, t.TempDir(), 0, true); err != nil {
		t.Fatal(err)
	}
	backend := &spritesBackend{client: &fakeSpritesAPI{}}
	name, leaseID, slug, err := backend.resolveSpriteName(context.Background(), "adopted", false)
	if err != nil {
		t.Fatal(err)
	}
	if name != "handmade-sprite" || leaseID != "spr_handmade-sprite" || slug != "adopted" {
		t.Fatalf("name=%q lease=%q slug=%q", name, leaseID, slug)
	}
}

func TestResolveSpriteNameAcceptsProviderlessCrabboxClaim(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := core.ClaimLeaseForRepoProvider("cbx_abcdef123456", "blue-lobster", "", t.TempDir(), 0, true); err != nil {
		t.Fatal(err)
	}
	backend := &spritesBackend{client: &fakeSpritesAPI{}}
	name, leaseID, slug, err := backend.resolveSpriteName(context.Background(), "blue-lobster", false)
	if err != nil {
		t.Fatal(err)
	}
	if name != "crabbox-blue-lobster-c80c2195" || leaseID != "cbx_abcdef123456" || slug != "blue-lobster" {
		t.Fatalf("name=%q lease=%q slug=%q", name, leaseID, slug)
	}
}

func TestResolveSpriteNameRejectsOtherProviderClaim(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := core.ClaimLeaseForRepoProvider("cbx_abcdef123456", "blue-lobster", "aws", t.TempDir(), 0, true); err != nil {
		t.Fatal(err)
	}
	backend := &spritesBackend{client: &fakeSpritesAPI{}}
	_, _, _, err := backend.resolveSpriteName(context.Background(), "blue-lobster", false)
	if err == nil || !strings.Contains(err.Error(), "provider=aws") {
		t.Fatalf("err=%v", err)
	}
}

func TestResolveReleaseOnlySkipsSpriteCLIAndBootstrap(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	repoRoot := t.TempDir()
	cfg := core.Config{Provider: spritesProvider, Sprites: core.SpritesConfig{WorkRoot: "/home/sprite/crabbox"}}
	server := core.Server{Provider: spritesProvider, CloudID: "unhealthy-sprite", Name: "unhealthy-sprite", Labels: map[string]string{
		"provider": spritesProvider, "lease": "spr_unhealthy-sprite", "slug": "unhealthy", "name": "unhealthy-sprite",
		"sprites_ownership": "adopted", "sprites_resource_id": "sprite-immutable-1",
	}}
	if err := core.ClaimLeaseTargetForRepoConfig("spr_unhealthy-sprite", "unhealthy", cfg, server, core.SSHTarget{}, repoRoot, 0, true); err != nil {
		t.Fatal(err)
	}
	api := &fakeSpritesAPI{get: spritesInfo{ID: "sprite-immutable-1", Name: "unhealthy-sprite"}}
	runner := &recordingRunner{}
	backend := &spritesBackend{
		cfg:    cfg,
		rt:     core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: runner},
		client: api,
	}
	lease, err := backend.Resolve(context.Background(), core.ResolveRequest{ID: "unhealthy", ReleaseOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("release-only resolve should not call sprite CLI: %#v", runner.calls)
	}
	if lease.LeaseID != "spr_unhealthy-sprite" || lease.Server.Name != "unhealthy-sprite" {
		t.Fatalf("lease=%#v", lease)
	}
	if err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: lease, Force: true}); err != nil {
		t.Fatal(err)
	}
	if api.deleted != "unhealthy-sprite" {
		t.Fatalf("deleted=%q", api.deleted)
	}
	if _, ok, err := core.ResolveLeaseClaim("unhealthy"); err != nil || ok {
		t.Fatalf("claim still resolves ok=%t err=%v", ok, err)
	}
}

func TestReleaseLeaseRejectsUnclaimedPrefixOnlySprite(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	api := &fakeSpritesAPI{get: spritesInfo{Name: "crabbox-handmade"}}
	backend := &spritesBackend{client: api}
	err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{
		Lease: core.LeaseTarget{
			LeaseID: "spr_crabbox-handmade",
			Server:  core.Server{Name: "crabbox-handmade"},
		},
		Force: true,
	})
	if err == nil || !strings.Contains(err.Error(), "no exact local ownership claim") {
		t.Fatalf("ReleaseLease err=%v, want missing exact ownership claim", err)
	}
	if api.deleted != "" {
		t.Fatalf("deleted prefix-only sprite %q", api.deleted)
	}
}

func TestSpritesReleaseRequiresExactScopedClaimAndLiveOwnership(t *testing.T) {
	for _, tc := range []struct {
		name          string
		claimedName   string
		claimedAPIURL string
		live          spritesInfo
		deleteErr     error
		wantErr       string
		wantDeleted   bool
	}{
		{name: "exact claim", claimedName: "sprite-owned", live: spritesInfo{Name: "sprite-owned", Labels: spritesAPILabels("cbx_abcdef123456", "owned")}, wantDeleted: true},
		{name: "wrong resource", claimedName: "sprite-other", live: spritesInfo{Name: "sprite-owned"}, wantErr: "cloud ID mismatch"},
		{name: "wrong endpoint", claimedName: "sprite-owned", claimedAPIURL: "https://other.sprites.test", live: spritesInfo{Name: "sprite-owned"}, wantErr: "provider scope mismatch"},
		{name: "live identity mismatch", claimedName: "sprite-owned", live: spritesInfo{Name: "sprite-other"}, wantErr: "live sprite identity"},
		{name: "live lease mismatch", claimedName: "sprite-owned", live: spritesInfo{Name: "sprite-owned", Labels: spritesAPILabels("cbx_999999999999", "other")}, wantErr: "live lease"},
		{name: "missing live ownership", claimedName: "sprite-owned", live: spritesInfo{Name: "sprite-owned"}, wantErr: "without exact Crabbox ownership labels"},
		{name: "failed deletion retains claim", claimedName: "sprite-owned", live: spritesInfo{Name: "sprite-owned", Labels: spritesAPILabels("cbx_abcdef123456", "owned")}, deleteErr: errors.New("provider unavailable"), wantErr: "provider unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			cfg := core.Config{Provider: spritesProvider, Sprites: core.SpritesConfig{WorkRoot: "/home/sprite/crabbox"}}
			claimCfg := cfg
			claimCfg.Sprites.APIURL = tc.claimedAPIURL
			claimedServer := core.Server{Provider: spritesProvider, CloudID: tc.claimedName, Name: tc.claimedName, Labels: map[string]string{
				"provider": spritesProvider, "lease": "cbx_abcdef123456", "slug": "owned", "name": tc.claimedName,
			}}
			if err := core.ClaimLeaseTargetForRepoConfig("cbx_abcdef123456", "owned", claimCfg, claimedServer, core.SSHTarget{}, t.TempDir(), time.Minute, false); err != nil {
				t.Fatal(err)
			}
			api := &fakeSpritesAPI{get: tc.live, deleteErr: tc.deleteErr}
			backend := &spritesBackend{cfg: cfg, client: api, rt: core.Runtime{Stderr: io.Discard}}
			err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: core.LeaseTarget{
				LeaseID: "cbx_abcdef123456", Server: core.Server{Name: "sprite-owned", Labels: map[string]string{"slug": "owned"}},
			}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v, want %q", err, tc.wantErr)
				}
				if _, exists, claimErr := core.ReadLeaseClaimWithPresence("cbx_abcdef123456"); claimErr != nil || !exists {
					t.Fatalf("claim exists=%t err=%v", exists, claimErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := api.deleted != ""; got != tc.wantDeleted {
				t.Fatalf("deleted=%q wantDeleted=%t", api.deleted, tc.wantDeleted)
			}
		})
	}
}

func TestSpritesLegacyReleaseRequiresExplicitImmutableAdoption(t *testing.T) {
	for _, tc := range []struct {
		name       string
		adopted    bool
		claimID    string
		liveID     string
		wantDelete bool
	}{
		{name: "legacy claim without adoption", claimID: "sprite-id-1", liveID: "sprite-id-1"},
		{name: "adopted without immutable identity", adopted: true},
		{name: "adopted identity changed", adopted: true, claimID: "sprite-id-1", liveID: "sprite-id-2"},
		{name: "explicit immutable adoption", adopted: true, claimID: "sprite-id-1", liveID: "sprite-id-1", wantDelete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			cfg := core.Config{Provider: spritesProvider}
			labels := map[string]string{"provider": spritesProvider, "lease": "spr_legacy", "slug": "legacy", "name": "legacy"}
			if tc.adopted {
				labels["sprites_ownership"] = "adopted"
			}
			if tc.claimID != "" {
				labels["sprites_resource_id"] = tc.claimID
			}
			server := core.Server{Provider: spritesProvider, CloudID: "legacy", Name: "legacy", Labels: labels}
			if err := core.ClaimLeaseTargetForRepoConfig("spr_legacy", "legacy", cfg, server, core.SSHTarget{}, t.TempDir(), time.Minute, false); err != nil {
				t.Fatal(err)
			}
			api := &fakeSpritesAPI{get: spritesInfo{ID: tc.liveID, Name: "legacy"}}
			backend := &spritesBackend{cfg: cfg, client: api, rt: core.Runtime{Stderr: io.Discard}}
			err := backend.ReleaseLease(context.Background(), core.ReleaseLeaseRequest{Lease: core.LeaseTarget{
				LeaseID: "spr_legacy", Server: core.Server{Name: "legacy", Labels: map[string]string{"slug": "legacy"}},
			}})
			if tc.wantDelete != (err == nil) || tc.wantDelete != (api.deleted == "legacy") {
				t.Fatalf("err=%v deleted=%q wantDelete=%t", err, api.deleted, tc.wantDelete)
			}
		})
	}
}

func TestAcquireKeepFailurePreservesRetainedSpriteKey(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	api := &fakeSpritesAPI{}
	runner := &recordingRunner{failContains: "exec -s", err: errors.New("bootstrap failed")}
	backend := &spritesBackend{
		cfg:    core.Config{Sprites: core.SpritesConfig{WorkRoot: "/home/sprite/crabbox"}},
		rt:     core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: runner},
		client: api,
	}

	_, err := backend.Acquire(context.Background(), core.AcquireRequest{Keep: true, Repo: core.Repo{Root: t.TempDir()}})
	if err == nil || !strings.Contains(err.Error(), "bootstrap failed") {
		t.Fatalf("Acquire err=%v, want bootstrap failure", err)
	}
	if api.deleted != "" {
		t.Fatalf("kept failed acquire should not delete sprite, deleted=%q", api.deleted)
	}
	leaseID := spritesLeaseID(spritesInfo{Labels: api.createdLabels})
	keyPath, err := core.TestboxKeyPath(leaseID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("kept Sprite SSH key missing: %v", err)
	}
	t.Cleanup(func() { core.RemoveStoredTestboxKey(leaseID) })
}

func TestAcquireFailureDeletesReturnedSpriteName(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	api := &fakeSpritesAPI{create: spritesInfo{Name: "canonical-sprite"}}
	runner := &recordingRunner{failContains: "exec -s", err: errors.New("bootstrap failed")}
	backend := &spritesBackend{
		cfg:    core.Config{Sprites: core.SpritesConfig{WorkRoot: "/home/sprite/crabbox"}},
		rt:     core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: runner},
		client: api,
	}

	_, err := backend.Acquire(context.Background(), core.AcquireRequest{Repo: core.Repo{Root: t.TempDir()}})
	if err == nil || !strings.Contains(err.Error(), "bootstrap failed") {
		t.Fatalf("Acquire err=%v, want bootstrap failure", err)
	}
	if api.createdName == api.deleted {
		t.Fatalf("test did not exercise renamed sprite; created=%q deleted=%q", api.createdName, api.deleted)
	}
	if api.deleted != "canonical-sprite" {
		t.Fatalf("deleted=%q, want returned sprite name", api.deleted)
	}
}

func TestSpritesRejectsTailscale(t *testing.T) {
	cfg := core.Config{Sprites: core.SpritesConfig{Token: "test-token"}}
	cfg.Tailscale.Enabled = true
	_, err := NewSpritesBackend(Provider{}.Spec(), cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: &recordingRunner{}})
	if err == nil || !strings.Contains(err.Error(), "--tailscale is not supported for provider=sprites") {
		t.Fatalf("err=%v", err)
	}
}

func TestSpritesRejectsUnsafeWorkRootBeforeBackend(t *testing.T) {
	cfg := core.Config{Sprites: core.SpritesConfig{Token: "test-token", WorkRoot: "/tmp"}}
	_, err := NewSpritesBackend(Provider{}.Spec(), cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: &recordingRunner{}})
	if err == nil || !strings.Contains(err.Error(), "too broad") {
		t.Fatalf("err=%v", err)
	}
}

func TestSpritesRejectsUnsafeAPIURLBeforeBackend(t *testing.T) {
	cfg := core.Config{Sprites: core.SpritesConfig{
		Token:    "test-token",
		APIURL:   "http://api.sprites.dev",
		WorkRoot: "/home/sprite/crabbox",
	}}
	_, err := NewSpritesBackend(Provider{}.Spec(), cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: &recordingRunner{}})
	if err == nil || !strings.Contains(err.Error(), "must use HTTPS") {
		t.Fatalf("err=%v", err)
	}
}

func TestSpritesAPIURLValidation(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "canonical https", raw: "HTTPS://API.SPRITES.DEV:443/tenant/", want: "https://api.sprites.dev/tenant"},
		{name: "escaped path", raw: "https://api.sprites.dev/tenant%2F/", want: "https://api.sprites.dev/tenant%2F"},
		{name: "localhost", raw: "http://localhost:8080/", want: "http://localhost:8080"},
		{name: "ipv4 loopback", raw: "http://127.0.0.2:8080/api", want: "http://127.0.0.2:8080/api"},
		{name: "ipv6 loopback", raw: "http://[::1]:80/", want: "http://[::1]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, _, err := validateSpritesAPIURL(test.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("url=%q want %q", got, test.want)
			}
		})
	}

	for _, test := range []struct {
		name string
		raw  string
	}{
		{name: "public http", raw: "http://api.sprites.dev"},
		{name: "relative", raw: "/v1/sprites"},
		{name: "schemeless", raw: "api.sprites.dev"},
		{name: "missing host", raw: "https:///v1/sprites"},
		{name: "opaque", raw: "https:api.sprites.dev"},
		{name: "other scheme", raw: "ftp://api.sprites.dev"},
		{name: "userinfo", raw: "https://token@api.sprites.dev"},
		{name: "query", raw: "https://api.sprites.dev?region=us"},
		{name: "bare query", raw: "https://api.sprites.dev?"},
		{name: "fragment", raw: "https://api.sprites.dev#fragment"},
		{name: "malformed port", raw: "https://api.sprites.dev:bad"},
		{name: "loopback lookalike", raw: "http://localhost.example.com"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, _, err := validateSpritesAPIURL(test.raw); err == nil {
				t.Fatalf("expected %q to be rejected", test.raw)
			}
		})
	}
}

func TestSpritesClientDefaultsAPIURL(t *testing.T) {
	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: "test-token"}}, core.Runtime{})
	if err != nil {
		t.Fatal(err)
	}
	if got := client.(*spritesClient).apiURL; got != "https://api.sprites.dev" {
		t.Fatalf("apiURL=%q", got)
	}
}

func TestSpritesClientRejectsCrossOriginRedirect(t *testing.T) {
	targetRequests := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests++
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/capture", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: "test-token", APIURL: origin.URL}}, core.Runtime{HTTP: origin.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListSprites(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "redirect changed API origin") {
		t.Fatalf("err=%v", err)
	}
	if targetRequests != 0 {
		t.Fatalf("target requests=%d", targetRequests)
	}
}

func TestSpritesClientPreservesAuthOnSameOriginRedirect(t *testing.T) {
	var redirected bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sprites" {
			http.Redirect(w, r, srv.URL+"/redirected", http.StatusTemporaryRedirect)
			return
		}
		redirected = true
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("auth=%q", got)
		}
		_ = json.NewEncoder(w).Encode(spritesListResponse{})
	}))
	defer srv.Close()

	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: "test-token", APIURL: srv.URL}}, core.Runtime{HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListSprites(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if !redirected {
		t.Fatal("same-origin redirect was not followed")
	}
}

func TestSpritesClientPreservesCustomRedirectPolicy(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	source := srv.Client()
	source.Timeout = 3 * time.Second
	source.CheckRedirect = func(*http.Request, []*http.Request) error {
		called = true
		return errors.New("custom redirect stop")
	}

	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: "test-token", APIURL: srv.URL}}, core.Runtime{HTTP: source})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListSprites(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "custom redirect stop") {
		t.Fatalf("err=%v", err)
	}
	if !called {
		t.Fatal("custom redirect policy was not called")
	}
	secured := client.(*spritesClient).httpClient
	if secured == source || secured.Timeout != source.Timeout || secured.Transport != source.Transport {
		t.Fatal("HTTP client settings were not preserved in a clone")
	}
}

func TestSpritesSameOriginUsesEffectiveDefaultPorts(t *testing.T) {
	a, _ := url.Parse("https://api.sprites.dev/path")
	b, _ := url.Parse("https://API.SPRITES.DEV:443/other")
	c, _ := url.Parse("http://api.sprites.dev:443/other")
	if !sameSpritesOrigin(a, b) {
		t.Fatal("default HTTPS port should be the same origin")
	}
	if sameSpritesOrigin(a, c) {
		t.Fatal("scheme change should not be the same origin")
	}
}

func TestSpritesClientLifecycleRequests(t *testing.T) {
	var sawCreate bool
	var sawDelete bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("auth=%q", got)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites":
			sawCreate = true
			var body struct {
				Name   string   `json:"name"`
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Name != "crabbox-blue-lobster-12345678" || len(body.Labels) == 0 {
				t.Fatalf("create body=%#v", body)
			}
			_ = json.NewEncoder(w).Encode(spritesInfo{Name: body.Name, Status: "cold", Labels: body.Labels})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sprites":
			if r.URL.Query().Get("prefix") != "crabbox-" {
				t.Fatalf("prefix=%q", r.URL.Query().Get("prefix"))
			}
			_ = json.NewEncoder(w).Encode(spritesListResponse{Sprites: []spritesInfo{{Name: "crabbox-blue-lobster-12345678", Labels: []string{"crabbox"}}}})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sprites/crabbox-blue-lobster-12345678":
			sawDelete = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: "test-token", APIURL: srv.URL}}, core.Runtime{HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	sprite, err := client.CreateSprite(context.Background(), "crabbox-blue-lobster-12345678", []string{"crabbox"})
	if err != nil {
		t.Fatal(err)
	}
	if sprite.Name != "crabbox-blue-lobster-12345678" {
		t.Fatalf("sprite=%#v", sprite)
	}
	items, err := client.ListSprites(context.Background(), "crabbox-")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items=%#v", items)
	}
	if err := client.DeleteSprite(context.Background(), "crabbox-blue-lobster-12345678"); err != nil {
		t.Fatal(err)
	}
	if !sawCreate || !sawDelete {
		t.Fatalf("sawCreate=%t sawDelete=%t", sawCreate, sawDelete)
	}
}

func TestSpritesClientRedactsErrorResponseCredentials(t *testing.T) {
	const token = "sprites-provider-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Fatalf("auth=%q", got)
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"request denied","authorization":"Bearer `+token+`","clientSecret":"secondary-secret","url":"https://user:pass@example.test/?token=query-secret"}`)
	}))
	defer srv.Close()

	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: token, APIURL: srv.URL}}, core.Runtime{HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListSprites(context.Background(), "")
	if err == nil {
		t.Fatal("expected Sprites API error")
	}
	text := err.Error()
	for _, leaked := range []string{token, "secondary-secret", "user", "pass", "query-secret"} {
		if strings.Contains(text, leaked) {
			t.Fatalf("Sprites error leaked %q: %s", leaked, text)
		}
	}
	if !strings.Contains(text, "request denied") || !strings.Contains(text, "[redacted]") {
		t.Fatalf("Sprites error lost useful diagnostic context: %s", text)
	}
}

func TestSpritesClientRedactsErrorStatusText(t *testing.T) {
	const token = "sprites-provider-secret"
	httpClient := &http.Client{Transport: spritesRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Fatalf("auth=%q", got)
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Status:     "401 Bearer " + token,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"message":"denied"}`)),
			Request:    r,
		}, nil
	})}
	client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: token}}, core.Runtime{HTTP: httpClient})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListSprites(context.Background(), "")
	if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("Sprites status redaction err=%v", err)
	}
}

type spritesRoundTripFunc func(*http.Request) (*http.Response, error)

func (f spritesRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestSpritesClientRejectsBadPagination(t *testing.T) {
	for name, response := range map[string]spritesListResponse{
		"missing token": {HasMore: true},
		"repeated token": {
			HasMore:               true,
			NextContinuationToken: "same",
		},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/sprites" {
					t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
				}
				requests++
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer srv.Close()

			client, err := newSpritesClient(core.Config{Sprites: core.SpritesConfig{Token: "test-token", APIURL: srv.URL}}, core.Runtime{HTTP: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.ListSprites(context.Background(), "crabbox-")
			if err == nil {
				t.Fatal("expected pagination error")
			}
			if name == "repeated token" && requests != 2 {
				t.Fatalf("requests=%d want 2", requests)
			}
			if name == "missing token" && requests != 1 {
				t.Fatalf("requests=%d want 1", requests)
			}
		})
	}
}

func TestSpritesEnsureCLIUsesSpriteBinary(t *testing.T) {
	runner := &recordingRunner{}
	backend := &spritesBackend{rt: core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: runner}}
	if err := backend.ensureCLI(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 || runner.calls[0] != "sprite --version" {
		t.Fatalf("calls=%#v", runner.calls)
	}
}

func TestSpritesBootstrapInstallsFullSyncToolchain(t *testing.T) {
	runner := &recordingRunner{}
	backend := &spritesBackend{rt: core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Exec: runner}}
	if err := backend.bootstrapSSH(context.Background(), "crabbox-blue-lobster-12345678", "ssh-ed25519 AAAAtest"); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("calls=%#v", runner.calls)
	}
	call := runner.calls[0]
	for _, want := range []string{"openssh-server", "git", "rsync", "tar", "python3", "command -v python3"} {
		if !strings.Contains(call, want) {
			t.Fatalf("bootstrap command missing %q: %s", want, call)
		}
	}
}

func TestSpritesTouchHoldsResolvedLeaseWithClampedTimeout(t *testing.T) {
	testutil.IsolateUserDirs(t)
	for _, tc := range []struct {
		name       string
		requested  time.Duration
		configured time.Duration
		want       time.Duration
	}{
		{name: "configured idle window", requested: 30 * time.Minute, configured: 45 * time.Minute, want: 30 * time.Minute},
		{name: "minimum", requested: 10 * time.Second, configured: time.Hour, want: time.Minute},
		{name: "maximum", requested: 4 * time.Hour, configured: time.Hour, want: time.Hour},
		{name: "unset uses configured", configured: 30 * time.Minute, want: 30 * time.Minute},
		{name: "unset defaults", want: 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := core.Config{Provider: spritesProvider, IdleTimeout: tc.configured, Sprites: core.SpritesConfig{KeepAwake: true}}
			b := &spritesBackend{cfg: cfg}
			var gotName string
			var gotTimeout time.Duration
			b.holdTask = func(_ context.Context, name string, timeout time.Duration) error {
				gotName, gotTimeout = name, timeout
				return nil
			}
			lease := core.LeaseTarget{LeaseID: "cbx_touchtest", Server: core.Server{
				CloudID: "crabbox-test", Labels: map[string]string{"name": "crabbox-test"},
			}}
			_, err := b.Touch(t.Context(), core.TouchRequest{Lease: lease, State: "active", IdleTimeout: tc.requested})
			if err != nil {
				t.Fatal(err)
			}
			if gotName != "crabbox-test" || gotTimeout != tc.want {
				t.Fatalf("hold name=%q timeout=%s, want name=crabbox-test timeout=%s", gotName, gotTimeout, tc.want)
			}
		})
	}
}

func TestSpritesTouchPropagatesHoldFailure(t *testing.T) {
	testutil.IsolateUserDirs(t)
	b := &spritesBackend{cfg: core.Config{Sprites: core.SpritesConfig{KeepAwake: true}}}
	wantErr := errors.New("task unavailable")
	b.holdTask = func(context.Context, string, time.Duration) error { return wantErr }
	lease := core.LeaseTarget{LeaseID: "cbx_touchtest", Server: core.Server{CloudID: "crabbox-test"}}
	if _, err := b.Touch(t.Context(), core.TouchRequest{Lease: lease}); !errors.Is(err, wantErr) {
		t.Fatalf("Touch err=%v, want wrapped hold error", err)
	}
}

func TestSpritesPrepareLeaseHoldsAfterSSHReady(t *testing.T) {
	cfg := core.Config{Provider: spritesProvider, IdleTimeout: 20 * time.Minute, Sprites: core.SpritesConfig{KeepAwake: true, WorkRoot: "/home/sprite/crabbox"}}
	var calls int
	b := &spritesBackend{
		cfg:     cfg,
		rt:      core.Runtime{Stderr: io.Discard, Exec: &recordingRunner{}},
		waitSSH: func(context.Context, *core.SSHTarget, io.Writer, string, time.Duration) error { return nil },
		holdTask: func(_ context.Context, name string, timeout time.Duration) error {
			calls++
			if name != "crabbox-test" || timeout != 20*time.Minute {
				t.Fatalf("hold name=%q timeout=%s", name, timeout)
			}
			return nil
		},
	}
	if _, err := b.prepareLease(t.Context(), spritesInfo{Name: "crabbox-test"}, "cbx_preparetest", "test", nil, "/tmp/key", "ssh-ed25519 test"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("hold calls=%d, want one", calls)
	}
}

func TestSpritesHoldTaskScriptContainsNoCredentialsOrEnvironmentValues(t *testing.T) {
	runner := &recordingRunner{}
	cfg := core.Config{IdleTimeout: time.Hour, Sprites: core.SpritesConfig{Token: "secret-token"}}
	b := &spritesBackend{cfg: cfg, rt: core.Runtime{Exec: runner, Stderr: io.Discard}}
	if err := b.holdSpriteTask(t.Context(), "crabbox-test", 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("requests=%d, want one", len(runner.requests))
	}
	args := strings.Join(runner.requests[0].Args, " ")
	for _, forbidden := range []string{"secret-token", "SPRITE_TOKEN", "SPRITES_API_URL", "$", "${"} {
		if strings.Contains(args, forbidden) {
			t.Errorf("hold task argv contains %q: %s", forbidden, args)
		}
	}
	for _, want := range []string{"exec -s crabbox-test", "/.sprite/api.sock", "tasks/crabbox-lease", `"expire":1800`} {
		if !strings.Contains(args, want) {
			t.Errorf("hold task argv missing %q: %s", want, args)
		}
	}
}

func TestSpritesHoldTaskErrorIncludesExitCode(t *testing.T) {
	runner := &recordingRunner{failContains: "tasks/crabbox-lease", err: errors.New("process exited")}
	b := &spritesBackend{rt: core.Runtime{Exec: runner, Stderr: io.Discard}}
	err := b.holdSpriteTask(t.Context(), "crabbox-test", 30*time.Minute)
	if err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Fatalf("hold task err=%v, want exit code", err)
	}
}

type recordingRunner struct {
	calls        []string
	requests     []core.LocalCommandRequest
	failContains string
	err          error
}

func (r *recordingRunner) Run(_ context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
	call := strings.Join(append([]string{req.Name}, req.Args...), " ")
	r.calls = append(r.calls, call)
	r.requests = append(r.requests, req)
	if r.failContains != "" && strings.Contains(call, r.failContains) {
		err := r.err
		if err == nil {
			err = errors.New("command failed")
		}
		return core.LocalCommandResult{ExitCode: 1, Stderr: err.Error()}, err
	}
	return core.LocalCommandResult{}, nil
}

type fakeSpritesAPI struct {
	organization    string
	organizationErr error
	create          spritesInfo
	get             spritesInfo
	list            []spritesInfo
	createdName     string
	createdLabels   []string
	deleted         string
	deleteErr       error
}

func (f *fakeSpritesAPI) GetOrganization(context.Context) (string, error) {
	return f.organization, f.organizationErr
}

func (f *fakeSpritesAPI) CreateSprite(_ context.Context, name string, labels []string) (spritesInfo, error) {
	f.createdName = name
	f.createdLabels = labels
	if f.create.Name != "" || len(f.create.Labels) > 0 || f.create.ID != "" {
		sprite := f.create
		if len(sprite.Labels) == 0 {
			sprite.Labels = labels
		}
		return sprite, nil
	}
	return spritesInfo{Name: name, Labels: labels}, nil
}

func (f *fakeSpritesAPI) GetSprite(context.Context, string) (spritesInfo, error) {
	return f.get, nil
}

func (f *fakeSpritesAPI) ListSprites(context.Context, string) ([]spritesInfo, error) {
	return f.list, nil
}

func (f *fakeSpritesAPI) DeleteSprite(_ context.Context, name string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = name
	return nil
}

func TestJSONRequestAdoptionEnvelope(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "capture")
	var typedNil *struct{ Value string }
	const base = "https://api.example.test/base"
	sentinel := errors.New("synthetic captured transport stop")
	for _, tc := range []struct {
		name        string
		body        any
		want        string
		query, fail bool
	}{
		{name: "nil"},
		{name: "typed nil", body: typedNil, want: "null\n"},
		{name: "JSON bytes", body: map[string]string{"message": "<&>"}, want: "{\"message\":\"\\u003c\\u0026\\u003e\"}\n"},
		{name: "query without body", query: true},
		{name: "transport error", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			endpoint := "/records"
			if tc.query {
				endpoint += "?limit=2&prefix=two+words"
			}
			var query url.Values
			if tc.query {
				query = url.Values{"limit": []string{"2"}, "prefix": []string{"two words"}}
			}
			headers := http.Header{"Authorization": []string{"Bearer synthetic-token"}}
			headers.Set("Accept", "application/json")
			if tc.body != nil {
				headers.Set("Content-Type", "application/json")
			}
			transport := &http.Client{Transport: testutil.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				testutil.RequireRequestEnvelope(t, req, ctx, http.MethodPost, base+endpoint, tc.want, headers)
				if tc.fail {
					return nil, sentinel
				}
				return &http.Response{StatusCode: 204, Header: http.Header{"X-Capture": []string{"yes"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
			})}
			c := &spritesClient{apiURL: base, token: "synthetic-token", httpClient: transport}
			var gotHeaders http.Header
			err := c.doJSON(ctx, http.MethodPost, "/records", query, tc.body, nil)
			if tc.fail {
				if !errors.Is(err, sentinel) || gotHeaders != nil {
					t.Fatalf("error/headers=%v %v", err, gotHeaders)
				}
			} else if err != nil {
				t.Fatal(err)
			}

			if calls != 1 {
				t.Fatalf("calls=%d", calls)
			}
		})
	}
}

func TestSpritesBindingFlagsAndPrevalidation(t *testing.T) {
	for _, provider := range []string{spritesProvider, "fixture-other", " Sprites "} {
		for _, raw := range []string{"", "  ", "fixture"} {
			cfg := core.BaseConfig()
			cfg.Provider = provider
			before := cfg
			fs := flag.NewFlagSet("fixture", flag.ContinueOnError)
			values := RegisterSpritesProviderFlags(fs, cfg)
			count := 0
			fs.VisitAll(func(*flag.Flag) { count++ })
			if count != 3 || fs.Lookup("sprites-token") != nil {
				t.Fatal("flag surface changed")
			}
			if err := ApplySpritesProviderFlags(&cfg, fs, values); err != nil || !reflect.DeepEqual(cfg, before) {
				t.Fatalf("unvisited flags changed configuration: %v", err)
			}
			if err := fs.Set("sprites-api-url", raw); err != nil {
				t.Fatal(err)
			}
			if err := fs.Set("sprites-work-root", raw); err != nil {
				t.Fatal(err)
			}
			if err := ApplySpritesProviderFlags(&cfg, fs, struct{}{}); err != nil || !reflect.DeepEqual(cfg, before) {
				t.Fatal("foreign values changed configuration")
			}
			want := before
			want.Sprites.APIURL, want.Sprites.WorkRoot = raw, raw
			core.RecordProviderFlagInputs(&want, true, "sprites")
			if err := ApplySpritesProviderFlags(&cfg, fs, values); err != nil || !reflect.DeepEqual(cfg, want) {
				t.Fatalf("provider=%q raw=%q: assignment or validation phase changed: %v", provider, raw, err)
			}
		}
	}
	for _, name := range []string{"class", "type", "target", "tailscale", "root"} {
		for _, foreign := range []bool{false, true} {
			cfg := core.BaseConfig()
			cfg.Provider = spritesProvider
			fs := flag.NewFlagSet("fixture", flag.ContinueOnError)
			fs.String("class", "", "")
			fs.String("type", "", "")
			values := RegisterSpritesProviderFlags(fs, cfg)
			wantError := ""
			switch name {
			case "class", "type":
				if err := fs.Set(name, "fixture"); err != nil {
					t.Fatal(err)
				}
				wantError = "--" + name + " is not supported for provider=sprites"
			case "target":
				cfg.TargetOS, wantError = "windows", "provider=sprites supports target=linux only"
			case "tailscale":
				cfg.Tailscale.Enabled, wantError = true, "--tailscale is not supported"
			case "root":
				cfg.Sprites.WorkRoot, wantError = "relative-fixture", "sprites.workRoot"
			}
			if err := fs.Set("sprites-work-root", "/home/sprite/fixture"); err != nil {
				t.Fatal(err)
			}
			before := cfg
			if foreign {
				values = struct{}{}
			}
			err := ApplySpritesProviderFlags(&cfg, fs, values)
			if err == nil || !strings.Contains(err.Error(), wantError) || !reflect.DeepEqual(cfg, before) {
				t.Fatalf("%s foreign=%v: prevalidation changed: %v", name, foreign, err)
			}
		}
	}
}

func TestSpritesKeepAwakeDefaultsOff(t *testing.T) {
	testutil.IsolateUserDirs(t)
	b := &spritesBackend{cfg: core.Config{Sprites: core.SpritesConfig{WorkRoot: "/home/sprite/crabbox"}}, rt: core.Runtime{Stderr: io.Discard, Exec: &recordingRunner{}}, waitSSH: func(context.Context, *core.SSHTarget, io.Writer, string, time.Duration) error { return nil }, holdTask: func(context.Context, string, time.Duration) error {
		t.Fatal("default called billable keep-awake")
		return nil
	}}
	if _, err := b.Touch(t.Context(), core.TouchRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.prepareLease(t.Context(), spritesInfo{Name: "crabbox-test"}, "cbx_default", "test", nil, "/tmp/key", "ssh-ed25519 test"); err != nil {
		t.Fatal(err)
	}
}

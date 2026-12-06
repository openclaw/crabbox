package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func coordinatorRunClaimFixture(t *testing.T) (*coordinatorLeaseBackend, Config, ResolveRequest) {
	t.Helper()
	isolateTestUserDirs(t)
	cfg := baseConfig()
	cfg.Provider = "aws"
	const id = "cbx_0123456789ab"
	remote := CoordinatorLease{ID: id, Provider: "aws", CloudID: "i-fixture", ServerID: 42, Slug: "fixture", State: "active", Host: "192.0.2.10", SSHPort: "22", TargetOS: targetLinux, Keep: true, IdleTimeoutSeconds: 900}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/leases/"+id {
			t.Errorf("unexpected coordinator request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"lease": remote})
	}))
	t.Cleanup(server.Close)
	cfg.Coordinator = server.URL
	backend := &coordinatorLeaseBackend{spec: ProviderSpec{Name: "aws"}, cfg: cfg, coord: &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}}
	key, err := TestboxKeyPath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("fixture-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, ssh, _ := leaseToServerTarget(remote, cfg)
	req := ResolveRequest{ID: id, Repo: Repo{Root: "/fixture"}, Prepare: true}
	if err := ClaimLeaseTargetForRepoConfig(id, remote.Slug, cfg, s, ssh, req.Repo.Root, cfg.IdleTimeout, false); err != nil {
		t.Fatal(err)
	}
	return backend, cfg, req
}

// Exercise run's admission and its legacy fallback, with the first run paused
// after resolution and a sibling publishing before the old guarded write.
func TestCoordinatorRunClaimConcurrentAdmission(t *testing.T) {
	backend, cfg, req := coordinatorRunClaimFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	first, second := make(chan error, 1), make(chan error, 1)
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	run := func(pause bool) error {
		local := cfg
		admit := func(*LeaseTarget) error {
			if pause {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		lease, admitted, err := admitRunLeaseUnderClaim(ctx, backend, req, &local, nil, admit)
		if err != nil || admitted {
			return err
		}
		lease, err = resolveSSHLeaseTarget(ctx, backend, req)
		if err != nil {
			return err
		}
		if err := admit(&lease); err != nil {
			return err
		}
		return app.claimRunLeaseTargetForRepoAndRegister(ctx, req.ID, ServerSlug(lease.Server), &local, &lease.Server, lease.SSH, req.Repo.Root, false, true, nil)
	}
	go func() { first <- run(true) }()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("first run failed before admission: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	path, err := leaseClaimPath(req.ID)
	if err != nil {
		t.Fatal(err)
	}
	lockPath, err := leaseClaimLockPath(path)
	if err != nil {
		t.Fatal(err)
	}
	mu := claimMutationMutex(lockPath)
	unfenced := mu.TryLock()
	if unfenced {
		mu.Unlock()
	}
	go func() { second <- run(false) }()
	var secondErr error
	if unfenced {
		// On the old path, force the sibling write between snapshot and CAS.
		secondErr = <-second
	}
	close(release)
	firstErr := <-first
	if !unfenced {
		secondErr = <-second
	}
	if firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent kept run admissions: first=%v second=%v", firstErr, secondErr)
	}
}

func TestCoordinatorRunClaimRejectsReassignedOwner(t *testing.T) {
	for _, replacement := range []string{"repository", "resource", "resource generation", "provider", "scope", "reservation"} {
		t.Run(replacement, func(t *testing.T) {
			backend, cfg, req := coordinatorRunClaimFixture(t)
			if err := mutateLeaseClaim(req.ID, func(claim *leaseClaim) error {
				switch replacement {
				case "repository":
					claim.RepoRoot = "/other"
				case "resource":
					claim.CloudID = "i-replacement"
				case "resource generation":
					claim.CloudNumericID++
				case "provider":
					claim.Provider = "hetzner"
				case "scope":
					claim.ProviderScope = "other"
					req.Options.ProviderScope = "expected"
				case "reservation":
					claim.CheckpointCapture = &CheckpointCaptureBinding{ID: "chk_fixture"}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			called := false
			_, admitted, err := admitRunLeaseUnderClaim(t.Context(), backend, req, &cfg, nil, func(*LeaseTarget) error { called = true; return nil })
			if !admitted || err == nil || called {
				t.Fatalf("replacement admitted=%t callback=%t error=%v", admitted, called, err)
			}
			if !strings.Contains(err.Error(), "claim") && !strings.Contains(err.Error(), "claimed") && !strings.Contains(err.Error(), "scope") && !strings.Contains(err.Error(), "checkpoint") && !strings.Contains(err.Error(), "identity") {
				t.Fatalf("unexpected refusal: %v", err)
			}
		})
	}
}

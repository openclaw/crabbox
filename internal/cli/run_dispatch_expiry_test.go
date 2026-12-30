package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestRunCommandLeaseValidityAtDispatch(t *testing.T) {
	for _, name := range []string{"expired during setup", "renewed during setup", "renewed during bootstrap", "startup marker missing", "preparation failure", "guest lease refusal"} {
		renewed := name != "expired during setup"
		bootstrap := name == "renewed during bootstrap"
		missingStart := name == "startup marker missing"
		preparationFailure := name == "preparation failure"
		guestRefusal := name == "guest lease refusal"
		t.Run(name, func(t *testing.T) {
			dir := setupRunCleanupWorkspaceOwnerTest(t)
			marker := filepath.Join(dir, "executed")
			t.Setenv("DISPATCH_MARKER", marker)
			installWorkspaceOwnerAwareSSH(t, filepath.Join(dir, "ssh"), `#!/bin/sh
case "$1" in *dispatch-marker*) if test -n "$CRABBOX_FAKE_LEASE_REFUSAL"; then : > "$DISPATCH_MARKER.refused"; marker=${1#*'CRABBOX_OWNER_SETUP_V1 '}; marker=$(printf '%.32s' "$marker"); printf 'short setup diagnostic\n' >&2; printf 'CRABBOX_OWNER_SETUP_V1 %s failed lease\n' "$marker" >&2; exit 7; fi; printf 'executed\n' >> "$DISPATCH_MARKER"; printf 'executed\n'; test -z "$CRABBOX_FAKE_NO_START" || sleep 6;; esac
exit 0
`)
			if missingStart || guestRefusal {
				t.Setenv("CRABBOX_FAKE_NO_START", "1")
			}
			if guestRefusal {
				t.Setenv("CRABBOX_FAKE_LEASE_REFUSAL", "1")
			}
			port := startTCPReadinessFixture(t)
			var mu sync.Mutex
			var lease CoordinatorLease
			var run CoordinatorRun
			var receipt terminalRunReceipt
			var expires, ack time.Time
			starts := 0
			var retainedStderr strings.Builder
			extended := false
			released := false
			provider := replacementRunProvider{}
			coord := &CoordinatorClient{BaseURL: "http://dispatch.invalid", Token: "fixture"}
			coord.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				var response any
				parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
				switch {
				case req.URL.Path == "/v1/control":
					response = map[string]any{}
				case req.Method == http.MethodPost && req.URL.Path == "/v1/leases":
					var input struct{ LeaseID, Slug string }
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						return nil, err
					}
					expires = time.Now().Add(time.Minute)
					lease = CoordinatorLease{ID: input.LeaseID, Slug: input.Slug, Provider: provider.Spec().Name, Owner: "alice", Org: "example", TargetOS: targetLinux, Host: "127.0.0.1", SSHUser: "crabbox", SSHPort: port, SSHHostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICFNHmH+uXzuQadD4Pg9JhPQvl5fkM4L9spUDQ/mI+pc", WorkRoot: "/work", State: "active", ExpiresAt: expires.Format(time.RFC3339Nano)}
					snapshot := lease
					if bootstrap {
						snapshot.ExpiresAt = time.Now().Add(-time.Second).Format(time.RFC3339Nano)
					}
					response = map[string]any{"lease": snapshot}
				case len(parts) >= 3 && parts[1] == "leases":
					if guestRefusal {
						if _, err := os.Stat(marker + ".refused"); err == nil {
							lease.ExpiresAt = time.Now().Add(-time.Second).Format(time.RFC3339Nano)
						}
					}
					if missingStart && len(parts) == 4 && parts[3] == "heartbeat" {
						var beat struct{ ExtendWhileRunning bool }
						if err := json.NewDecoder(req.Body).Decode(&beat); err != nil {
							return nil, err
						}
						if _, err := os.Stat(marker); err == nil && beat.ExtendWhileRunning {
							extended = true
						}
					}
					if len(parts) == 4 && parts[3] == "release" {
						released = true
						lease.State = "released"
						lease.Host, lease.SSHHostKey = "", ""
						lease.CleanupStatus = "complete"
						lease.CleanupCompletedAt = time.Now().Format(time.RFC3339Nano)
					}
					response = map[string]any{"lease": lease}
				case len(parts) >= 3 && parts[1] == "runs":
					switch {
					case len(parts) == 3:
						var input CoordinatorRun
						if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
							return nil, err
						}
						run = CoordinatorRun{ID: parts[2], Owner: "alice", Org: "example", State: "running", Phase: "starting", Command: input.Command, CommandSHA256: input.CommandSHA256, LeaseBinding: true, EventCount: 1}
						response = map[string]any{"run": run}
					case parts[3] == "lease":
						expires = time.Now().Add(time.Second)
						lease.ExpiresAt = expires.Format(time.RFC3339Nano)
						ack = time.Now()
						run.LeaseID, run.LeaseIDs, run.Slug, run.Provider = lease.ID, []string{lease.ID}, runEvidenceLeaseSlug(lease.ID, lease.Slug), lease.Provider
						response = map[string]any{"run": run}
					case parts[3] == "events":
						var input CoordinatorRunEventInput
						json.NewDecoder(req.Body).Decode(&input)
						if input.Type == "command.started" {
							starts++
						}
						if input.Type == "stderr" {
							retainedStderr.WriteString(input.Data)
						}
						response = map[string]any{"event": CoordinatorRunEvent{RunID: run.ID, Seq: 1}}
					case parts[3] == "finish":
						var input struct{ Receipt terminalRunReceipt }
						json.NewDecoder(req.Body).Decode(&input)
						receipt = input.Receipt
						response = map[string]any{"run": CoordinatorRun{ID: run.ID, State: "succeeded"}}
					case parts[3] == "receipt":
						response = map[string]any{"receipt": receipt}
					default:
						response = map[string]any{"run": run}
					}
				default:
					t.Errorf("unexpected route: %s %s", req.Method, req.URL.Path)
				}
				return coordinatorAsyncResponse(http.StatusOK, response)
			})}
			provider.coord = coord
			RegisterProvider(provider)
			t.Cleanup(func() { delete(providerRegistry, provider.Spec().Name) })
			if preparationFailure {
				runEnvProfileTestEvidenceHook = func(ctx context.Context, _ RunFailureEvidenceRequest) (RunFailureEvidenceCollector, error) {
					owner := workspaceOwnerFromContext(ctx)
					owner.mu.Lock()
					owner.renewErr = errors.New("fixture workspace witness preparation failed")
					owner.mu.Unlock()
					return func(context.Context) (RunFailureEvidence, error) {
						owner.mu.Lock()
						owner.renewErr = nil
						owner.mu.Unlock()
						return RunFailureEvidence{}, nil
					}, nil
				}
				t.Cleanup(func() { runEnvProfileTestEvidenceHook = nil })
			}
			var stderr bytes.Buffer
			app := App{Stdout: io.Discard, Stderr: &stderr}
			app.sshReadinessWaiter = func(ctx context.Context, target *SSHTarget, out io.Writer, phase string, timeout time.Duration) error {
				mu.Lock()
				end := expires
				bound := !ack.IsZero()
				mu.Unlock()
				if !bound {
					t.Fatal("setup did not follow matching confirmation")
				}
				if err := sleepContext(ctx, time.Until(end.Add(time.Millisecond))); err != nil {
					return err
				}
				if renewed {
					mu.Lock()
					lease.ExpiresAt = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
					mu.Unlock()
				}
				return nil
			}
			app.workspaceOwnerAcquirer = func(ctx context.Context, target SSHTarget, id string, out io.Writer) (*workspaceOwner, error) {
				remote := newRunCleanupWorkspaceOwnerTransport(0, nil)
				remote.unblockRenewal()
				remote.backendReturned.Store(true)
				return remote.acquire(ctx, target, id, out)
			}
			receiptPath := filepath.Join(dir, "receipt.json")
			err := app.runCommand(t.Context(), []string{"--provider", provider.Spec().Name, "--no-sync", "--no-hydrate", "--idle-timeout=15s", "--stop-after", "always", "--keep=" + strconv.FormatBool(preparationFailure), "--attest", receiptPath, "--", "dispatch-marker"})
			contents, _ := os.ReadFile(marker)
			mu.Lock()
			defer mu.Unlock()
			t.Logf("ack before expiry=%s; dispatch marker=%q starts=%d released=%t error=%v", expires.Sub(ack), contents, starts, released, err)
			if ack.IsZero() || !ack.Before(expires) {
				t.Fatal("fixture failed to confirm before expiry")
			}
			if !released {
				t.Fatalf("test lease not released: %v\n%s", err, stderr.String())
			}
			if guestRefusal {
				if ExitCodeForError(err, 1) != 7 || len(contents) != 0 || starts != 0 || !strings.Contains(retainedStderr.String(), "short setup diagnostic") {
					t.Fatalf("guest refusal lost exit 7 or setup history: receipt=%+v error=%v", receipt, err)
				}
			} else if preparationFailure {
				data, readErr := os.ReadFile(receiptPath)
				var local terminalRunReceipt
				if readErr != nil || json.Unmarshal(data, &local) != nil || local != receipt || ExitCodeForError(err, 1) != 7 || len(contents) != 0 || starts != 0 || receipt.ExitCode != 7 || verifyTerminalRunReceiptSignature(receipt) != nil {
					t.Fatalf("preparation failure lost status or receipt: receipt=%+v err=%v", receipt, err)
				}
			} else if renewed {
				wantStarts := 1
				if missingStart {
					wantStarts = 0
					if !extended {
						t.Error("no runtime extension heartbeat for markerless workload")
					}
				}
				if err != nil || string(contents) != "executed\n" || starts != wantStarts || receipt == (terminalRunReceipt{}) {
					t.Fatalf("renewed run not dispatched once: %v\n%s", err, stderr.String())
				}
			} else if err == nil || len(contents) != 0 || starts != 0 || strings.Contains(stderr.String(), "running on ") {
				t.Fatalf("expired lease reached dispatch: %v\n%s", err, stderr.String())
			}
		})
	}
}

func TestRunLeaseFractionalCutoffIsNoStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(200 * time.Millisecond)
		expires := time.Now().Truncate(time.Second).Add(900 * time.Millisecond)
		admitted := false
		before := &sshBeforeDispatch{readExpiry: func(context.Context) (time.Time, error) { return expires, nil }, admit: func(context.Context) (func(), func(), error) { admitted = true; return nil, nil, nil }}
		code, err := runSSHStreamResult(t.Context(), SSHTarget{TargetOS: targetLinux}, "unexpected", io.Discard, io.Discard, before)
		var setup *workspaceOwnerSetupError
		if code != 7 || admitted || !errors.As(err, &setup) || setup.phase != "lease" {
			t.Fatalf("fractional cutoff lost no-start outcome: code=%d admitted=%t error=%v", code, admitted, err)
		}
	})
}

func TestCurrentRunLeaseExpiry(t *testing.T) {
	for name, change := range map[string]func(*CoordinatorLease){
		"renewed":              nil,
		"legacy omission":      nil,
		"conflicting provider": func(l *CoordinatorLease) { l.Provider = "gcp" },
		"id":                   func(l *CoordinatorLease) { l.ID = "cbx_bbbbbbbbbbbb" },
		"provider":             func(l *CoordinatorLease) { l.Provider = "" },
		"slug":                 func(l *CoordinatorLease) { l.Slug = "other" },
		"cloud":                func(l *CoordinatorLease) { l.CloudID = "other" },
		"server":               func(l *CoordinatorLease) { l.ServerID++ },
		"generation":           func(l *CoordinatorLease) { l.CreatedAt = "other" },
		"ended":                func(l *CoordinatorLease) { l.State = "released" },
		"cleanup":              func(l *CoordinatorLease) { l.CleanupStartedAt = time.Now().Format(time.RFC3339Nano) },
		"invalid":              func(l *CoordinatorLease) { l.ExpiresAt = "invalid" },
		"expired":              func(l *CoordinatorLease) { l.ExpiresAt = time.Now().Format(time.RFC3339Nano) },
		"late response": func(l *CoordinatorLease) {
			l.ExpiresAt = time.Now().Add(time.Second).Format(time.RFC3339Nano)
			time.Sleep(time.Second)
		},
		"canceled": nil, "read failure": nil,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lease := CoordinatorLease{ID: "cbx_aaaaaaaaaaaa", Provider: "aws", Slug: "fixture", State: "active", CloudID: "machine", ServerID: 1, CreatedAt: "created", ExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
				if name == "legacy omission" {
					lease.Provider = ""
				}
				server, _, _ := leaseToServerTarget(lease, Config{Provider: "aws"})
				server.Labels["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				coord := &CoordinatorClient{BaseURL: "http://fixture.invalid", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if change != nil {
						change(&lease)
					}
					switch name {
					case "canceled":
						cancel()
					case "read failure":
						return nil, errors.New("offline")
					}
					return coordinatorAsyncResponse(http.StatusOK, map[string]any{"lease": lease})
				})}}
				expires, err := currentRunLeaseExpiry(ctx, coord, "cbx_aaaaaaaaaaaa", "aws", server)
				if name == "renewed" || name == "legacy omission" {
					if err != nil || !expires.After(time.Now()) {
						t.Fatalf("renewal lost: %v %v", expires, err)
					}
				} else if err == nil {
					t.Fatal("invalid lease accepted")
				}
				if name == "canceled" && !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation lost: %v", err)
				}
			})
		})
	}
}

func TestCurrentRunLeaseExpiryRedactsDisplay(t *testing.T) {
	const secret = "private-coordinator-response"
	cause := CoordinatorHTTPError{Method: "GET", Path: "/v1/leases/fixture", StatusCode: http.StatusServiceUnavailable, Message: secret}
	wrapped := runLeaseReadError{Exit(7, "safe display"), cause}
	var response CoordinatorHTTPError
	if wrapped.Error() != "safe display" || ExitCodeForError(wrapped, 0) != 7 || !errors.As(wrapped, &response) || coordinatorReadRetryReason(wrapped) == "" {
		t.Fatal("safe display lost the typed retry cause")
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		cause.StatusCode = status
		coord := &CoordinatorClient{BaseURL: "http://fixture.invalid", Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, cause })}}
		_, err := currentRunLeaseExpiry(t.Context(), coord, "cbx_aaaaaaaaaaaa", "aws", Server{})
		if err == nil || strings.Contains(err.Error(), secret) || ExitCodeForError(err, 0) != 7 || !errors.As(err, &response) || response.StatusCode != status || status == http.StatusUnauthorized && !strings.Contains(err.Error(), "crabbox login") {
			t.Fatalf("lease read lost safe display or retry type: %v", err)
		}
	}
}

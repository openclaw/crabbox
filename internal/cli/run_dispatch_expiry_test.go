package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestRunCommandLeaseValidityAtDispatch(t *testing.T) {
	for _, name := range []string{"expired during setup", "renewed during setup", "renewed during bootstrap", "startup marker missing", "preparation failure"} {
		renewed := name != "expired during setup"
		bootstrap := name == "renewed during bootstrap"
		missingStart := name == "startup marker missing"
		preparationFailure := name == "preparation failure"
		t.Run(name, func(t *testing.T) {
			dir := setupRunCleanupWorkspaceOwnerTest(t)
			marker := filepath.Join(dir, "executed")
			t.Setenv("DISPATCH_MARKER", marker)
			installWorkspaceOwnerAwareSSH(t, filepath.Join(dir, "ssh"), `#!/bin/sh
case "$1" in *dispatch-marker*) printf 'executed\n' >> "$DISPATCH_MARKER"; printf 'executed\n';; esac
exit 0
`)
			if missingStart {
				sshPath := filepath.Join(dir, "ssh")
				wrapper, err := os.ReadFile(sshPath)
				if err != nil {
					t.Fatal(err)
				}
				before := wrapper
				wrapper = bytes.ReplaceAll(wrapper, []byte("started\\n"), []byte("missing\\n"))
				if bytes.Equal(before, wrapper) {
					t.Fatal("startup marker fixture was not changed")
				}
				if err := os.WriteFile(sshPath, wrapper, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			_, port, _ := net.SplitHostPort(listener.Addr().String())
			var mu sync.Mutex
			var lease CoordinatorLease
			var run CoordinatorRun
			var receipt terminalRunReceipt
			var expires, ack time.Time
			starts := 0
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
					expires = time.Now().Add(3 * time.Second)
					lease = CoordinatorLease{ID: input.LeaseID, Slug: input.Slug, Provider: provider.Spec().Name, Owner: "alice", Org: "example", TargetOS: targetLinux, Host: "127.0.0.1", SSHUser: "crabbox", SSHPort: port, SSHHostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICFNHmH+uXzuQadD4Pg9JhPQvl5fkM4L9spUDQ/mI+pc", WorkRoot: "/work", State: "active", ExpiresAt: expires.Format(time.RFC3339Nano)}
					response = map[string]any{"lease": lease}
					if bootstrap {
						snapshot := lease
						snapshot.ExpiresAt = time.Now().Add(-time.Second).Format(time.RFC3339Nano)
						response = map[string]any{"lease": snapshot}
					}
				case len(parts) >= 3 && parts[1] == "leases":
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
						var input struct{ Command []string }
						if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
							return nil, err
						}
						run = CoordinatorRun{ID: parts[2], Owner: "alice", Org: "example", State: "running", Phase: "starting", Command: input.Command, LeaseBinding: true, EventCount: 1}
						response = map[string]any{"run": run}
					case parts[3] == "lease":
						if err := sleepContext(req.Context(), time.Until(expires.Add(-time.Second))); err != nil {
							return nil, err
						}
						ack = time.Now()
						run.LeaseID, run.LeaseIDs, run.Slug, run.Provider = lease.ID, []string{lease.ID}, lease.Slug, lease.Provider
						response = map[string]any{"run": run}
					case parts[3] == "events":
						var input CoordinatorRunEventInput
						json.NewDecoder(req.Body).Decode(&input)
						if input.Type == "command.started" {
							starts++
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
				body, err := json.Marshal(response)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, err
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
			var stdout, stderr bytes.Buffer
			app := App{Stdout: &stdout, Stderr: &stderr}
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
			keep := "false"
			if preparationFailure {
				keep = "true"
			}
			err = app.runCommand(t.Context(), []string{"--provider", provider.Spec().Name, "--no-sync", "--no-hydrate", "--stop-after", "always", "--keep=" + keep, "--attest", receiptPath, "--", "dispatch-marker"})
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
			if preparationFailure {
				data, readErr := os.ReadFile(receiptPath)
				var local terminalRunReceipt
				json.Unmarshal(data, &local)
				if readErr != nil || local != receipt || ExitCodeForError(err, 1) != 7 || len(contents) != 0 || starts != 0 || receipt.ExitCode != 7 || verifyTerminalRunReceiptSignature(receipt) != nil {
					t.Fatalf("preparation failure lost status or receipt: receipt=%+v err=%v", receipt, err)
				}
			} else if renewed {
				wantStarts := 1
				if missingStart {
					wantStarts = 0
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

func TestCurrentRunLeaseExpiry(t *testing.T) {
	for _, name := range []string{"renewed", "id", "provider", "slug", "cloud", "server", "generation", "ended", "cleanup", "invalid", "expired", "late response", "canceled", "read failure"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lease := CoordinatorLease{ID: "cbx_aaaaaaaaaaaa", Provider: "aws", Slug: "fixture", State: "active", CloudID: "machine", ServerID: 1, CreatedAt: "created", ExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
				server, _, _ := leaseToServerTarget(lease, Config{Provider: "aws"})
				server.Labels["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				coord := &CoordinatorClient{BaseURL: "http://fixture.invalid", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch name {
					case "id":
						lease.ID = "cbx_bbbbbbbbbbbb"
					case "provider":
						lease.Provider = ""
					case "slug":
						lease.Slug = "other"
					case "cloud":
						lease.CloudID = "other"
					case "server":
						lease.ServerID++
					case "generation":
						lease.CreatedAt = "other"
					case "ended":
						lease.State = "released"
					case "cleanup":
						lease.CleanupStartedAt = time.Now().Format(time.RFC3339Nano)
					case "invalid":
						lease.ExpiresAt = "invalid"
					case "expired":
						lease.ExpiresAt = time.Now().Format(time.RFC3339Nano)
					case "late response":
						lease.ExpiresAt = time.Now().Add(time.Second).Format(time.RFC3339Nano)
						time.Sleep(time.Second)
					case "canceled":
						cancel()
					case "read failure":
						return nil, errors.New("offline")
					}
					body, _ := json.Marshal(map[string]any{"lease": lease})
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
				})}}
				expires, err := currentRunLeaseExpiry(ctx, coord, "cbx_aaaaaaaaaaaa", "aws", server)
				if name == "renewed" {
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

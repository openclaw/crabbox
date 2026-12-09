package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type pollingStatusBackend struct {
	*statusResolveRecordingBackend
	coordinator *CoordinatorClient
}

func (b *pollingStatusBackend) Status(ctx context.Context, req StatusRequest) (statusView, error) {
	lease, err := b.coordinator.GetLease(ctx, req.ID)
	return statusView{ID: lease.ID, State: lease.State, Ready: lease.State == "active"}, err
}

func TestCoordinatorLeaseWaitsUseTheirExistingDeadline(t *testing.T) {
	for _, command := range []string{"status", "activation"} {
		t.Run(command, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				client := &CoordinatorClient{BaseURL: "https://coordinator.test", readRetryWriter: io.Discard, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					body := `{"lease":{"id":"cbx_abcdef123456","provider":"aws","state":"active","host":"192.0.2.1"}}`
					code := 200
					header := make(http.Header)
					if calls <= 6 {
						code = 503
						header.Set("Retry-After", "20")
						body = `{"retryable":true}`
					}
					return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}}
				var err error
				if command == "status" {
					previous := testAWSBackendOverride
					testAWSBackendOverride = &pollingStatusBackend{statusResolveRecordingBackend: &statusResolveRecordingBackend{}, coordinator: client}
					defer func() { testAWSBackendOverride = previous }()
					err = (App{Stdout: io.Discard, Stderr: io.Discard}).status(t.Context(), []string{"--provider", "aws", "--id", "cbx_abcdef123456", "--wait", "--wait-timeout", "3m"})
				} else {
					ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
					defer cancel()
					backend := &coordinatorLeaseBackend{coord: client, cfg: Config{Provider: "aws"}}
					_, err = backend.waitForCoordinatorLeaseActivation(ctx, Config{Provider: "aws"}, "cbx_abcdef123456", CoordinatorLease{State: "provisioning"}, func(CoordinatorLease) {})
				}
				if err != nil || calls != 7 || time.Since(start) < 120*time.Second {
					t.Fatalf("%s wait abandoned: calls=%d elapsed=%s err=%v", command, calls, time.Since(start), err)
				}
			})
		})
	}
}

func TestCoordinatorPollContextDoesNotReplayMutations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ctx = withCoordinatorPollReads(ctx)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		calls := 0
		client := &CoordinatorClient{BaseURL: "https://coordinator.test", Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"retryable":true}`)), Request: r}, nil
		})}}
		err := client.do(ctx, method, "/v1/leases", nil, nil)
		if err == nil || calls != 1 {
			t.Fatalf("%s replayed: calls=%d err=%v", method, calls, err)
		}
	}
}

func TestEgressRecoveryReadsUseExistingDeadline(t *testing.T) {
	for _, mode := range []string{"reconnect", "initial-host"} {
		for _, failure := range []string{"503", "429", "transport"} {
			t.Run(mode+"/"+failure, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					ctx, cancel := context.WithTimeout(t.Context(), egressRunReconnectWait)
					defer cancel()
					reads, mutations := 0, 0
					client := &CoordinatorClient{BaseURL: "https://coordinator.test", readRetryWriter: io.Discard, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method != http.MethodGet {
							mutations++
						}
						reads++
						if failure == "transport" {
							return nil, io.ErrUnexpectedEOF
						}
						code := 503
						if failure == "429" {
							code = 429
						}
						return &http.Response{StatusCode: code, Header: http.Header{"Retry-After": []string{"5"}}, Body: io.NopCloser(strings.NewReader(`{"retryable":true}`)), Request: r}, nil
					})}}
					app := App{Stderr: io.Discard}
					var err error
					if mode == "reconnect" {
						_, err = app.reconnectRunEgress(ctx, client, SSHTarget{}, "lease", "session", "", nil)
					} else {
						_, err = app.retryInitialEgressHost(ctx, client, "lease", "session", "", nil, 0)
					}
					if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != egressRunReconnectWait || reads > 8 || mutations != 0 {
						t.Fatalf("recovery abandoned or hammered: reads=%d mutations=%d elapsed=%s err=%v", reads, mutations, time.Since(start), err)
					}
				})
			})
		}
	}
}

func TestCoordinatorAvailabilityWaitSurvivesUnavailableReads(t *testing.T) {
	for _, route := range []string{"checkpoint", "verification", "image"} {
		for _, failure := range []string{"503", "429", "transport"} {
			t.Run(route+"/"+failure, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					checkpoint := managedCheckpointFixture("chk_poll")
					calls := 0
					client := &CoordinatorClient{BaseURL: "https://coordinator.test", readRetryWriter: io.Discard, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method != http.MethodGet {
							t.Fatalf("wait replayed a mutation: %s", r.Method)
						}
						body := map[string]any{"checkpoint": checkpoint, "image": CoordinatorImage{ID: checkpoint.Image.ID, State: "available"}}
						code := 200
						header := make(http.Header)
						verify := r.URL.Query().Get("verify") == "true"
						if route == "image" || route == "verification" && verify || route == "checkpoint" && !verify {
							calls++
							if calls <= 6 {
								if failure == "transport" {
									return nil, io.ErrUnexpectedEOF
								}
								code = 503
								if failure == "429" {
									code = 429
								}
								header.Set("Retry-After", "20")
								body = map[string]any{"error": "coordinator_overloaded", "retryable": true}
							}
						}
						data, _ := json.Marshal(body)
						return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(string(data))), Request: r}, nil
					})}}
					var image CoordinatorImage
					var err error
					if route == "image" {
						image, err = waitForImage(t.Context(), client, checkpoint.Image.ID, CoordinatorImageRef{}, 3*time.Minute, io.Discard)
					} else {
						image, err = waitForCheckpointImage(t.Context(), client, checkpoint.ID, "", 3*time.Minute, io.Discard)
					}
					if err != nil || image.State != "available" || calls != 7 {
						t.Fatalf("wait abandoned capture: image=%+v calls=%d elapsed=%s err=%v", image, calls, time.Since(start), err)
					}
					if failure != "transport" && time.Since(start) != 120*time.Second {
						t.Fatalf("Retry-After was shortened: elapsed=%s", time.Since(start))
					}
				})
			})
		}
	}
}

func TestCheckpointPollRetryAfterStopsAtExistingDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		client := &CoordinatorClient{BaseURL: "https://coordinator.test", readRetryWriter: io.Discard, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": []string{"3600"}}, Body: io.NopCloser(strings.NewReader(`{"retryable":true}`)), Request: r}, nil
		})}}
		_, err := waitForCheckpointImage(context.Background(), client, "chk_poll", "", 17*time.Second, io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) || ExitCodeForError(err, 0) != 5 || calls != 1 || time.Since(start) != 17*time.Second {
			t.Fatalf("deadline/Retry-After lost: calls=%d elapsed=%s err=%v", calls, time.Since(start), err)
		}
	})
}

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestRunCommandOutputFollowsStartup(t *testing.T) {
	for _, witnessed := range []bool{true, false} {
		t.Run(fmt.Sprint(witnessed), func(t *testing.T) {
			var mu sync.Mutex
			var events []string
			client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var event CoordinatorRunEventInput
				json.NewDecoder(req.Body).Decode(&event)
				mu.Lock()
				events = append(events, event.Type)
				mu.Unlock()
				return coordinatorAsyncResponse(200, map[string]any{"event": CoordinatorRunEvent{Seq: 1}})
			})}}
			rec := &runRecorder{coord: client, runID: "run_fixture", stderr: io.Discard}
			writer := rec.StreamWriter("stdout")
			rec.publisher.holdOutput()
			writer.Write([]byte(strings.Repeat("x", runEventOutputMaxBytes+runEventOutputChunkBytes)))
			if rec.publisher.events != nil {
				t.Fatal("output published before startup was settled")
			}
			if witnessed {
				rec.Event("command.started", "command", "true")
			}
			rec.publisher.releaseOutput(rec.runID)
			rec.waitForEvents(time.Second)
			want := []string{"stdout", "stdout", "stdout", "stdout", "output.truncated"}
			if witnessed {
				want = append([]string{"command.started"}, want...)
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(events, want) {
				t.Fatalf("event order=%v want=%v", events, want)
			}
		})
	}
}

func TestRunRecorderPhaseDoesNotDelayWorkload(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(started)
		<-release
		io.WriteString(w, `{"event":{"type":"command.started"}}`)
	}))
	defer server.Close()
	rec := &runRecorder{coord: &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}, runID: "run_123", stderr: io.Discard}
	returned := make(chan struct{})
	go func() { rec.Event("command.started", "command", "printf hello"); close(returned) }()
	<-started
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Error("workload admission waited for best-effort phase publication")
	}
	close(release)
	<-returned
	rec.waitForEvents(time.Second)
}

func TestRunRecorderEventPublisherJoinsBeforeTerminal(t *testing.T) {
	for _, action := range []string{"finish", "failed", "early return"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eventStarted := make(chan struct{})
				canceled := make(chan struct{})
				release := make(chan struct{})
				finished := make(chan struct{})
				var stderr strings.Builder
				client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var input CoordinatorRunEventInput
					if strings.HasSuffix(req.URL.Path, "/events") {
						json.NewDecoder(req.Body).Decode(&input)
					}
					if input.Type == "stdout" {
						close(eventStarted)
						<-req.Context().Done()
						close(canceled)
						<-release
						return nil, req.Context().Err()
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"},"event":{"type":"run.failed"}}`)), Header: make(http.Header), Request: req}, nil
				})}}
				rec := &runRecorder{coord: client, runID: "run_123", stderr: &stderr}
				writer := rec.StreamWriter("stdout")
				writer.Write([]byte("hello"))
				writer.Flush()
				<-eventStarted
				go func() {
					if action == "finish" {
						rec.Finish(context.Background(), SSHTarget{}, 0, 0, 0, "hello", false, nil, FailureClassification{}, nil)
					} else if action == "failed" {
						rec.Failed(errors.New("setup failed"))
					} else {
						rec.Failed(nil)
					}
					close(finished)
				}()
				<-canceled
				time.Sleep(2 * time.Second)
				select {
				case <-finished:
					t.Error("terminal operation returned while its event publisher was still running")
				default:
				}
				close(release)
				<-finished
				if !strings.Contains(stderr.String(), "diagnostics dropped") {
					t.Errorf("lost diagnostics have no visible outcome: %s", stderr.String())
				}
				rec.waitForEvents(time.Second)
			})
		})
	}
}

func TestRunRecorderOrdersEventsAcrossLeaseReplacementAndFinish(t *testing.T) {
	var mu sync.Mutex
	var observed []string
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var input CoordinatorRunEventInput
		if strings.HasSuffix(req.URL.Path, "/events") {
			json.NewDecoder(req.Body).Decode(&input)
		}
		if input.Type == "lease.replace.started" {
			close(started)
			<-release
		}
		kind := input.Type
		if kind == "" {
			kind = "finish"
		}
		mu.Lock()
		observed = append(observed, kind+":"+req.Header.Get("Authorization"))
		mu.Unlock()
		io.WriteString(w, `{"run":{"id":"run_123"},"event":{"type":"accepted"}}`)
	}))
	defer server.Close()
	rec := &runRecorder{coord: &CoordinatorClient{BaseURL: server.URL, Token: "old", Client: server.Client()}, runID: "run_123", leaseID: "cbx_old", stderr: io.Discard}
	writer := rec.StreamWriter("stdout")
	rec.Event("lease.replace.started", "leasing", "")
	<-started
	rec.UseCoordinator(&CoordinatorClient{BaseURL: server.URL, Token: "new", Client: server.Client()})
	attached := make(chan error, 1)
	go func() { attached <- rec.AttachLease(t.Context(), "cbx_new", "new-slug", Config{}) }()
	select {
	case <-attached:
		t.Error("replacement admitted before its authoritative lease attachment")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-attached; err != nil {
		t.Fatal(err)
	}
	rec.Event("command.started", "command", "")
	writer.Write([]byte("hello"))
	writer.Flush()
	if err := rec.Finish(context.Background(), SSHTarget{}, 0, 0, 0, "hello", false, nil, FailureClassification{}, nil); err != nil {
		t.Fatal(err)
	}
	rec.Event("lease.released", "released", "")
	mu.Lock()
	defer mu.Unlock()
	want := []string{"lease.replace.started:Bearer old", "lease.created:Bearer new", "command.started:Bearer new", "stdout:Bearer new", "finish:Bearer new", "lease.released:Bearer new"}
	if !reflect.DeepEqual(observed, want) {
		t.Fatalf("event order/coordinator=%v, want %v", observed, want)
	}
}

func TestRunRecorderBindsReplacementWhileEventEndpointIsUnavailable(t *testing.T) {
	const first, next = "cbx_000000000001", "cbx_000000000002"
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var bindings []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		run := CoordinatorRun{ID: admissionTestRunID, Owner: "alice", Org: "example", Command: []string{"command"}, CommandSHA256: commandSHA256([]string{"true"}), State: "running", Phase: "starting", EventCount: 1, LeaseBinding: true, EventAppendIdempotent: true}
		switch req.URL.Path {
		case "/v1/runs/" + admissionTestRunID:
			var body map[string]any
			json.NewDecoder(req.Body).Decode(&body)
			if body["leaseBinding"] != true || body["leaseID"] != "" {
				t.Errorf("initial admission: %v", body)
			}
		case "/v1/runs/" + admissionTestRunID + "/lease":
			q := req.URL.Query()
			bindings = append(bindings, q.Get("previousLeaseID")+":"+q.Get("leaseID"))
			run.LeaseID, run.Provider, run.Slug = q.Get("leaseID"), "aws", runEvidenceLeaseSlug(q.Get("leaseID"), q.Get("leaseID"))
			run.LeaseIDs = []string{run.LeaseID}
		case "/v1/runs/" + admissionTestRunID + "/events":
			if req.Method != http.MethodPut {
				t.Errorf("unexpected event method: %s", req.Method)
			}
			once.Do(func() { close(started) })
			<-release
			http.Error(w, "append unavailable", 503)
			return
		default:
			http.NotFound(w, req)
			return
		}
		json.NewEncoder(w).Encode(CoordinatorRunResponse{Run: run})
	}))
	defer server.Close()
	rec := newRunRecorder(t.Context(), &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}, Config{}, []string{"true"}, "", io.Discard, false, admissionTestRunID, CoordinatorRunSource{})
	defer rec.Failed(nil)
	defer close(release)
	cfg := Config{Provider: "aws"}
	if err := rec.AttachLease(t.Context(), first, first, cfg, runLeaseGrant{expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := rec.AttachLease(ctx, next, next, cfg, runLeaseGrant{expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := rec.requireHandle(); err != nil {
		t.Fatal(err)
	}
	if rec.leaseID != next || !reflect.DeepEqual(bindings, []string{":" + first, first + ":" + next}) {
		t.Fatalf("lease=%s binds=%v", rec.leaseID, bindings)
	}
}

func TestRunRecorderWaitsForLeaseRetryAfter(t *testing.T) {
	t.Run("overload", func(t *testing.T) { testLeaseRetryAfter(t, 6, 0, time.Minute, false) })
	t.Run("timeout after overload", func(t *testing.T) { testLeaseRetryAfter(t, 3, 1, time.Minute, false) })
	t.Run("short backoff fits after timeouts", func(t *testing.T) { testLeaseRetryAfter(t, 0, 2, 22750*time.Millisecond, false) })
	t.Run("retry after exceeds grant", func(t *testing.T) { testLeaseRetryAfter(t, 4, 0, 19*time.Second, true) })
	t.Run("renewed during overload", func(t *testing.T) { testLeaseRetryAfter(t, 6, 0, 4*time.Second, false, true) })
}

func testLeaseRetryAfter(t *testing.T, overloads, timeouts int, ttl time.Duration, wantOverload bool, renewal ...bool) {
	synctest.Test(t, func(t *testing.T) {
		const id = "cbx_000000000001"
		run := CoordinatorRun{ID: admissionTestRunID, Owner: "alice", Org: "example", Command: []string{"command"}, CommandSHA256: commandSHA256([]string{"true"}), State: "running", LeaseBinding: true}
		var retryAt time.Time
		expires := time.Now().Add(ttl)
		current := expires
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			if req.URL.Path == "/v1/runs/"+run.ID+"/events" {
				io.WriteString(w, `{"event":{"seq":2}}`)
				return w.Result(), nil
			}
			if req.Method != http.MethodPut || req.URL.Path != "/v1/runs/"+run.ID+"/lease" || req.URL.Query().Get("leaseID") != id {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			}
			if time.Now().Before(retryAt) {
				t.Errorf("retried lease binding %s early", time.Until(retryAt))
			}
			if len(renewal) > 0 {
				current = time.Now().Add(time.Minute)
			}
			if overloads > 0 {
				overloads--
				retryAt = time.Now().Add(5 * time.Second)
				w.Header().Set("Retry-After", "5")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, `{"error":"coordinator_overloaded","message":"The coordinator is overloaded. Please retry shortly.","retryable":true}`)
			} else if timeouts > 0 {
				timeouts--
				<-req.Context().Done()
				return nil, req.Context().Err()
			} else {
				run.LeaseID, run.LeaseIDs, run.Slug, run.Provider = id, []string{id}, runEvidenceLeaseSlug(id, "first"), "aws"
				json.NewEncoder(w).Encode(CoordinatorRunResponse{Run: run})
			}
			return w.Result(), nil
		})}}
		rec := &runRecorder{coord: client, command: []string{"true"}, stderr: io.Discard}
		rec.attachRun(run)
		defer rec.Failed(nil)
		var refresh func(context.Context) (time.Time, error)
		if len(renewal) > 0 {
			refresh = func(context.Context) (time.Time, error) { return current, nil }
		}
		err := rec.AttachLease(t.Context(), id, "first", Config{Provider: "aws"}, runLeaseGrant{expires, refresh})
		if wantOverload {
			if ExitCodeForError(err, 0) != 7 || !strings.Contains(err.Error(), "coordinator_overloaded") || rec.leaseID != "" || !time.Now().Before(expires) {
				t.Fatalf("expected overload before expiry, lease=%q, err=%v", rec.leaseID, err)
			}
			return
		}
		if err != nil || rec.leaseID != id {
			t.Fatalf("lease=%q, err=%v", rec.leaseID, err)
		}
	})
}

func TestRunLeaseDiscoversRenewalAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		old := began.Add(4 * time.Second)
		renewed := began.Add(time.Minute)
		reads, puts := 0, 0
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			puts++
			if puts == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return coordinatorAsyncResponse(200, map[string]any{"run": CoordinatorRun{ID: "accepted"}})
		})}}
		grant := runLeaseGrant{expires: old, read: func(ctx context.Context) (time.Time, error) {
			reads++
			if reads == 1 {
				return old, nil
			}
			if err := sleepContext(ctx, 2*time.Second); err != nil {
				return time.Time{}, err
			}
			return renewed, nil
		}}
		run, err := client.bindRunLease(t.Context(), "run_fixture", "", "cbx_000000000001", grant)
		if err != nil || run.ID != "accepted" || puts != 2 || time.Since(began) != 6*time.Second {
			t.Fatalf("slow renewal lost: reads=%d puts=%d elapsed=%s error=%v", reads, puts, time.Since(began), err)
		}
	})
}

func TestRunLeaseRenewalReadCrossesOldExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		old := began.Add(5 * time.Second)
		renewed := began.Add(time.Minute)
		reads, puts := 0, 0
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			puts++
			if puts == 1 {
				if err := sleepContext(req.Context(), 4*time.Second); err != nil {
					return nil, err
				}
				w := httptest.NewRecorder()
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"coordinator_overloaded","retryable":true}`)
				return w.Result(), nil
			}
			if time.Since(began) < 9*time.Second {
				t.Error("retried before Retry-After")
			}
			return coordinatorAsyncResponse(200, map[string]any{"run": CoordinatorRun{ID: "accepted"}})
		})}}
		grant := runLeaseGrant{expires: old, read: func(ctx context.Context) (time.Time, error) {
			reads++
			if reads == 1 {
				return old, nil
			}
			if err := sleepContext(ctx, 2*time.Second); err != nil {
				return time.Time{}, err
			}
			return renewed, nil
		}}
		run, err := client.bindRunLease(t.Context(), "run_fixture", "", "cbx_000000000001", grant)
		if err != nil || run.ID != "accepted" || puts != 2 {
			t.Fatalf("renewal read interrupted: reads=%d puts=%d elapsed=%s error=%v", reads, puts, time.Since(began), err)
		}
	})
}

func TestRunLeaseMalformedAcknowledgementStopsEarly(t *testing.T) {
	for _, body := range []string{"{invalid", "{", ""} {
		t.Run(fmt.Sprintf("body=%q", body), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				puts := 0
				client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					puts++
					w := httptest.NewRecorder()
					io.WriteString(w, body)
					return w.Result(), nil
				})}}
				_, err := client.bindRunLease(t.Context(), "run_fixture", "", "cbx_000000000001", runLeaseGrant{expires: began.Add(time.Hour)})
				if err == nil || puts != runAdmissionAttempts || time.Since(began) >= time.Minute {
					t.Fatalf("malformed acknowledgement retained lease: puts=%d elapsed=%s error=%v", puts, time.Since(began), err)
				}
			})
		})
	}
}

func TestRunLeaseInterruptedSuccessBodyRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		puts := 0
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			puts++
			if puts <= 5 {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(io.MultiReader(strings.NewReader("{"), iotest.ErrReader(io.ErrUnexpectedEOF))), Request: req}, nil
			}
			return coordinatorAsyncResponse(200, map[string]any{"run": CoordinatorRun{ID: "accepted"}})
		})}}
		run, err := client.bindRunLease(t.Context(), "run_fixture", "", "cbx_000000000001", runLeaseGrant{expires: time.Now().Add(time.Minute)})
		if err != nil || run.ID != "accepted" || puts != 6 {
			t.Fatalf("interrupted response did not recover: puts=%d error=%v", puts, err)
		}
	})
}

func TestRunLeaseRetriesContinuePastAdmissionAttempts(t *testing.T) {
	for _, status := range []int{429, 502, 504, 424} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					attempts++
					w := httptest.NewRecorder()
					if attempts <= 5 {
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(status)
						io.WriteString(w, `{"error":"github_verification_unavailable","retryable":true}`)
					} else {
						io.WriteString(w, `{"run":{"id":"accepted"}}`)
					}
					return w.Result(), nil
				})}}
				run, err := client.bindRunLease(t.Context(), "run_fixture", "", "cbx_000000000001", runLeaseGrant{expires: time.Now().Add(time.Minute)})
				if err != nil || run.ID != "accepted" || attempts != 6 {
					t.Fatalf("retryable confirmation stopped early: attempts=%d error=%v", attempts, err)
				}
			})
		})
	}
}

func TestRunRecorderRecoversFromSharedLeaseOverload(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		ttl, outage                time.Duration
		stall, refuse, wantFailure bool
	}{
		{name: "shared outage", ttl: time.Minute, outage: 15 * time.Second},
		{name: "expired", ttl: 12 * time.Second, outage: 15 * time.Second, wantFailure: true},
		{name: "slow refresh", ttl: 14 * time.Second, outage: 5 * time.Second, stall: true},
		{name: "initial timeout", ttl: time.Minute, stall: true},
		{name: "initial expiry", ttl: time.Second, stall: true, wantFailure: true},
		{name: "initial refusal", ttl: time.Minute, refuse: true, wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const id = "cbx_000000000001"
				expires := time.Now().Add(tc.ttl)
				run := CoordinatorRun{ID: admissionTestRunID, Command: []string{"command"}, CommandSHA256: commandSHA256(nil), State: "running", LeaseBinding: true}
				lease := CoordinatorLease{ID: id, Slug: "first", Provider: "aws", State: "active", ExpiresAt: expires.Format(time.RFC3339Nano)}
				server, _, _ := leaseToServerTarget(lease, Config{Provider: "aws"})
				var recoverAt time.Time
				client := &CoordinatorClient{BaseURL: "https://example.test", readRetryWriter: io.Discard, Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/events") {
						return coordinatorAsyncResponse(200, map[string]any{"event": CoordinatorRunEvent{Seq: 2}})
					}
					if req.Method == http.MethodGet {
						if tc.refuse {
							return coordinatorAsyncResponse(403, nil)
						}
						if tc.stall && (tc.outage == 0 || !recoverAt.IsZero()) {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						if recoverAt.IsZero() || !time.Now().Before(recoverAt) {
							return coordinatorAsyncResponse(200, map[string]any{"lease": lease})
						}
					} else if recoverAt.IsZero() {
						recoverAt = time.Now().Add(tc.outage)
					}
					if time.Now().Before(recoverAt) {
						res, err := coordinatorAsyncResponse(http.StatusServiceUnavailable, map[string]string{"error": "coordinator_overloaded"})
						res.Header.Set("Retry-After", "5")
						return res, err
					}
					run.LeaseID, run.LeaseIDs, run.Slug, run.Provider = id, []string{id}, runEvidenceLeaseSlug(id, lease.Slug), lease.Provider
					return coordinatorAsyncResponse(200, CoordinatorRunResponse{Run: run})
				})}}
				rec := &runRecorder{coord: client, stderr: io.Discard}
				rec.attachRun(run)
				defer rec.Failed(nil)
				err := rec.AttachLease(t.Context(), id, lease.Slug, Config{Provider: "aws"}, runLeaseGrant{expires, func(ctx context.Context) (time.Time, error) {
					return currentRunLeaseExpiry(ctx, client, id, "aws", server)
				}})
				if tc.wantFailure {
					if ExitCodeForError(err, 0) != 7 || rec.leaseID != "" || run.LeaseID != "" {
						t.Fatalf("invalid grant admitted: lease=%q err=%v", rec.leaseID, err)
					}
				} else if err != nil || rec.leaseID != id {
					t.Fatalf("lost confirmation: lease=%q err=%v", rec.leaseID, err)
				}
			})
		})
	}
}

func TestRunRecorderRejectsLateLeaseConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "cbx_000000000001"
		run := CoordinatorRun{ID: admissionTestRunID, Command: []string{"command"}, CommandSHA256: commandSHA256(nil), State: "running", LeaseBinding: true}
		expires := time.Now().Add(time.Second)
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			run.LeaseID, run.LeaseIDs = id, []string{id}
			w := httptest.NewRecorder()
			json.NewEncoder(w).Encode(CoordinatorRunResponse{Run: run})
			return w.Result(), nil
		})}}
		rec := &runRecorder{coord: client, stderr: io.Discard}
		rec.attachRun(run)
		defer rec.Failed(nil)
		err := rec.AttachLease(t.Context(), id, "", Config{}, runLeaseGrant{expires: expires})
		if ExitCodeForError(err, 0) != 7 || rec.leaseID != "" || !time.Now().Equal(expires) {
			t.Fatalf("late confirmation: lease=%q, now=%v, err=%v", rec.leaseID, time.Now(), err)
		}
	})
}

func TestRunRecorderRejectsInvalidBindingWithoutLegacyFallback(t *testing.T) {
	const id = "cbx_000000000001"
	for name, invalidate := range map[string]func(*CoordinatorRun){
		"forbidden": nil,
		"conflict":  nil,
		"run":       func(r *CoordinatorRun) { r.ID = "other" },
		"owner":     func(r *CoordinatorRun) { r.Owner = "other" },
		"org":       func(r *CoordinatorRun) { r.Org = "other" },
		"terminal":  func(r *CoordinatorRun) { r.State = "succeeded" },
		"lease":     func(r *CoordinatorRun) { r.LeaseID = "other" },
		"slug":      func(r *CoordinatorRun) { r.Slug = "other" },
		"provider":  func(r *CoordinatorRun) { r.Provider = "other" },
		"command":   func(r *CoordinatorRun) { r.Command = []string{"other"} },
		"audit":     func(r *CoordinatorRun) { r.LeaseIDs = nil },
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPut || req.URL.Path != "/v1/runs/"+admissionTestRunID+"/lease" {
					t.Errorf("unexpected fallback: %s %s", req.Method, req.URL.Path)
				}
				if invalidate == nil {
					if name == "conflict" {
						http.Error(w, "run_lease_conflict", http.StatusConflict)
						return
					}
					http.NotFound(w, req)
					return
				}
				run := CoordinatorRun{ID: admissionTestRunID, Owner: "alice", Org: "example", Command: []string{"command"}, CommandSHA256: commandSHA256([]string{"true"}), State: "running", LeaseBinding: true, LeaseID: id, LeaseIDs: []string{id}, Slug: runEvidenceLeaseSlug(id, "first"), Provider: "aws"}
				invalidate(&run)
				json.NewEncoder(w).Encode(CoordinatorRunResponse{Run: run})
			}))
			defer server.Close()
			rec := &runRecorder{coord: &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}, runID: admissionTestRunID, runOwner: "alice", runOrg: "example", command: []string{"true"}, leaseBinding: true, stderr: io.Discard}
			err := rec.AttachLease(t.Context(), id, "first", Config{Provider: "aws"}, runLeaseGrant{expires: time.Now().Add(time.Minute)})
			if ExitCodeForError(err, 0) != 7 || rec.leaseID != "" {
				t.Fatalf("admitted mismatched binding: %v", err)
			}
			if hint := map[string]string{"forbidden": "permission to manage", "conflict": "crabbox doctor --from-run " + admissionTestRunID}[name]; hint != "" && (!strings.Contains(err.Error(), "command did not start") || !strings.Contains(err.Error(), hint)) {
				t.Errorf("refusal lacks recovery guidance: %v", err)
			}
		})
	}
}

func TestRunRecorderExistingLeaseCreateDoesNotWaitForDiagnostic(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/runs/"+admissionTestRunID {
			io.WriteString(w, `{"run":{"id":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","leaseID":"cbx_existing","slug":"existing","provider":"aws","state":"running","phase":"starting","command":["command"],"commandSHA256":"`+commandSHA256([]string{"true"})+`"}}`)
			return
		}
		close(started)
		<-release
		io.WriteString(w, `{"event":{"type":"lease.created"}}`)
	}))
	defer server.Close()
	cfg := Config{Provider: "aws"}
	rec := newRunRecorder(context.Background(), &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}, cfg, []string{"true"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
	attached := make(chan error, 1)
	go func() { attached <- rec.AttachLease(t.Context(), "cbx_existing", "existing", cfg) }()
	<-started
	select {
	case err := <-attached:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("authoritative CreateRun binding waited for diagnostic publication")
	}
	close(release)
	rec.waitForEvents(time.Second)
	if err := rec.requireHandle(); err != nil {
		t.Fatal(err)
	}
}

func TestRunRecorderBindingIgnoresDiagnosticBacklog(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprint("full=", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				diagnosticDone := false
				client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var input CoordinatorRunEventInput
					json.NewDecoder(req.Body).Decode(&input)
					if input.Type == "command.started" {
						close(started)
						select {
						case <-time.After(8 * time.Second):
						case <-req.Context().Done():
							time.Sleep(time.Second)
						}
						diagnosticDone = true
						if err := req.Context().Err(); err != nil {
							return nil, err
						}
					}
					if input.Type == "lease.created" {
						if !diagnosticDone {
							t.Error("binding overtook diagnostic publisher join")
						}
						deadline, ok := req.Context().Deadline()
						if !ok || deadline.Sub(time.Now()) != runRecorderRequestTimeout {
							t.Error("binding did not receive its own HTTP request budget")
						}
						select {
						case <-time.After(3 * time.Second):
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"event":{"type":"accepted"}}`)), Header: make(http.Header), Request: req}, nil
				})}}
				rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard}
				rec.Event("command.started", "command", "")
				<-started
				if full {
					for range runEventOutputQueueSize {
						rec.Event("sync.finished", "synced", "")
					}
				}
				if err := rec.AttachLease(t.Context(), "cbx_replacement", "replacement", Config{Provider: "aws"}); err != nil {
					t.Errorf("healthy binding rejected by diagnostic backlog: %v", err)
				}
				rec.Failed(nil)
			})
		})
	}
}

func TestRunRecorderMissingBindingEndpointFailsAdmission(t *testing.T) {
	for _, oldLease := range []string{"", "cbx_initial"} {
		t.Run("old="+oldLease, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls++
				http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			}))
			defer server.Close()
			rec := &runRecorder{coord: &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}, runID: "run_123", leaseID: oldLease, stderr: io.Discard}
			err := rec.AttachLease(t.Context(), "cbx_next", "next", Config{Provider: "aws"})
			if ExitCodeForError(err, 0) != 7 || !strings.Contains(err.Error(), "lease attribution") {
				t.Fatalf("unbound run was admitted without a valid binding: %v", err)
			}
			if calls != 1 || rec.leaseID != oldLease {
				t.Fatalf("failed binding changed attribution: calls=%d lease=%q", calls, rec.leaseID)
			}
			rec.Failed(nil)
		})
	}
}

func TestRunEventAppendRecovery(t *testing.T) {
	for _, scenario := range []string{"slow", "503", "lost acknowledgement", "timeout", "permanent", "legacy", "exhausted", "budget", "unsupported", "429", "github_verification_unavailable", "other_dependency"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests []map[string]any
				client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var input map[string]any
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					requests = append(requests, input)
					wantMethod := http.MethodPut
					if scenario == "legacy" {
						wantMethod = http.MethodPost
					}
					if req.Method != wantMethod {
						t.Errorf("method=%s, want %s", req.Method, wantMethod)
					}
					if scenario == "budget" {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					if len(requests) == 1 {
						switch scenario {
						case "slow":
							select {
							case <-time.After(3 * time.Second):
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
						case "timeout":
							<-req.Context().Done()
							return nil, req.Context().Err()
						case "lost acknowledgement":
							return nil, io.ErrUnexpectedEOF
						case "github_verification_unavailable", "other_dependency":
							body := fmt.Sprintf(`{"error":%q}`, scenario)
							return &http.Response{StatusCode: 424, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Retry-After": {"2"}}, Request: req}, nil
						}
					}
					code := 201
					if scenario == "unsupported" {
						code = 404
					}
					if scenario == "429" && len(requests) == 1 {
						code = 429
					}
					if scenario == "exhausted" || ((scenario == "503" || scenario == "legacy") && len(requests) == 1) {
						code = 503
					}
					if scenario == "permanent" {
						code = 403
					}
					return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"event":{"seq":2}}`)), Header: make(http.Header), Request: req}, nil
				})}}
				var run CoordinatorRun
				json.Unmarshal([]byte(fmt.Sprintf(`{"id":"run_123","eventAppendIdempotent":%t}`, scenario != "legacy")), &run)
				var diagnostics strings.Builder
				rec := &runRecorder{coord: client, stderr: &diagnostics}
				rec.attachRun(run)
				startedAt := time.Now()
				rec.publisher.Enqueue(client, rec.runID, "stdout", "hello")
				rec.waitForEvents(40 * time.Second)
				want := 2
				if scenario == "slow" || scenario == "permanent" || scenario == "legacy" || scenario == "unsupported" || scenario == "other_dependency" {
					want = 1
				}
				if scenario == "exhausted" || scenario == "budget" {
					want = 3
				}
				if len(requests) != want {
					t.Fatalf("requests=%d, want %d; %s", len(requests), want, diagnostics.String())
				}
				if scenario != "legacy" {
					if id, ok := requests[0]["id"].(string); !ok || len(id) != 32 {
						t.Fatalf("missing stable event ID: %v", requests[0])
					}
					for _, input := range requests[1:] {
						if !reflect.DeepEqual(input, requests[0]) {
							t.Fatal("retry changed append payload")
						}
					}
				}
				if scenario == "budget" && time.Since(startedAt) != 30*time.Second {
					t.Fatalf("retry budget=%v", time.Since(startedAt))
				}
				if scenario == "github_verification_unavailable" && time.Since(startedAt) < 2*time.Second {
					t.Fatal("retried before Retry-After")
				}
				failed := scenario == "permanent" || scenario == "legacy" || scenario == "exhausted" || scenario == "budget" || scenario == "other_dependency"
				if strings.Contains(diagnostics.String(), "append failed") != failed {
					t.Fatalf("unexpected diagnostics: %s", diagnostics.String())
				}
			})
		})
	}
}

func TestRunRecorderIdempotentDrainPreservesEventOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var observed []string
		var ids []string
		started := make(chan struct{})
		var diagnostics strings.Builder
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			kind := "finish"
			if strings.HasSuffix(req.URL.Path, "/events") {
				var input CoordinatorRunEventInput
				if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
					t.Fatal(err)
				}
				kind = input.Type
				ids = append(ids, input.ID)
			}
			observed = append(observed, req.Method+":"+kind)
			code := http.StatusOK
			if len(observed) == 1 {
				close(started)
				select {
				case <-time.After(3 * time.Second):
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				code = http.StatusServiceUnavailable
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"},"event":{"seq":2}}`)), Header: make(http.Header), Request: req}, nil
		})}}
		rec := &runRecorder{coord: client, stderr: &diagnostics}
		rec.attachRun(CoordinatorRun{ID: "run_123", EventAppendIdempotent: true})
		rec.publisher.Enqueue(client, rec.runID, "stdout", "hello")
		<-started
		rec.Event("command.finished", "finished", "")
		if err := rec.Finish(context.Background(), SSHTarget{}, 0, 0, 0, "hello", false, nil, FailureClassification{}, nil); err != nil {
			t.Fatal(err)
		}
		want := []string{"PUT:stdout", "PUT:stdout", "PUT:command.finished", "POST:finish"}
		if !reflect.DeepEqual(observed, want) {
			t.Fatalf("publication order=%v, want %v", observed, want)
		}
		if ids[0] == "" || ids[0] != ids[1] || ids[1] == ids[2] {
			t.Fatalf("wrong idempotency keys: %v", ids)
		}
		if strings.Contains(diagnostics.String(), "warning:") {
			t.Fatalf("recovered append warned: %s", diagnostics.String())
		}
	})
}

func TestRunRecorderStalledDiagnosticDrainBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		joined := false
		var diagnostics strings.Builder
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/events") {
				close(started)
				<-req.Context().Done()
				joined = true
				return nil, req.Context().Err()
			}
			if !joined {
				t.Error("terminal record overtook diagnostic cancellation")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"}}`)), Header: make(http.Header), Request: req}, nil
		})}}
		rec := &runRecorder{coord: client, stderr: &diagnostics}
		rec.attachRun(CoordinatorRun{ID: "run_123", EventAppendIdempotent: true})
		rec.Event("command.finished", "finished", "")
		<-started
		start := time.Now()
		if err := rec.Finish(t.Context(), SSHTarget{}, 0, 0, 0, "", false, nil, FailureClassification{}, nil); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != runEventDrainTimeout || !rec.terminalConfirmed || !strings.Contains(diagnostics.String(), "drain deadline") {
			t.Fatalf("elapsed=%s confirmed=%t diagnostics=%s", time.Since(start), rec.terminalConfirmed, &diagnostics)
		}
	})
}

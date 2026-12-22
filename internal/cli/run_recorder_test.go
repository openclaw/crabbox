package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestCoordinatorRunSource(t *testing.T) {
	head := strings.Repeat("a", 40)
	synced := Repo{RemoteURL: "git@github.com:Example/Project.git", Head: strings.ToUpper(head)}
	if got := coordinatorRunSource(synced, FreshPRSpec{}, false, nil); got != (CoordinatorRunSource{Repository: "example/project", Head: head}) {
		t.Fatalf("workspace source=%#v", got)
	}
	if got := coordinatorRunSource(synced, FreshPRSpec{Owner: "Example", Repo: "Other", Number: 123}, false, nil); got != (CoordinatorRunSource{Repository: "example/other"}) {
		t.Fatalf("fresh PR source=%#v", got)
	}
	if got := coordinatorRunSource(synced, FreshPRSpec{}, true, nil); got != (CoordinatorRunSource{}) {
		t.Fatalf("no-sync source=%#v", got)
	}
	if got := coordinatorRunSource(Repo{RemoteURL: "https://private.example/hidden/project", Head: "main"}, FreshPRSpec{}, false, nil); got != (CoordinatorRunSource{}) {
		t.Fatalf("unsupported source=%#v", got)
	}
	if got := coordinatorRunSource(Repo{RemoteURL: "../private-project", Head: head}, FreshPRSpec{}, false, nil); got != (CoordinatorRunSource{Head: head}) {
		t.Fatalf("local source=%#v", got)
	}
	tokenRepo := FreshPRSpec{Owner: "example", Repo: "ghp_" + strings.Repeat("z", 36), Number: 1}
	if got := coordinatorRunSource(synced, tokenRepo, false, nil); got != (CoordinatorRunSource{}) {
		t.Fatal("source retained a GitHub token")
	}
	secrets := []string{"Project", head}
	if got := coordinatorRunSource(synced, FreshPRSpec{}, false, secrets); got != (CoordinatorRunSource{}) {
		t.Fatal("source retained a configured repository component or normalized revision credential")
	}
}

func TestRunRecorderCapturesTelemetryOnlyWithRunHandle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	for _, test := range []struct {
		name        string
		coordinator bool
		runID       string
	}{
		{name: "direct"},
		{name: "awaiting run handle", coordinator: true},
		{name: "recorded", coordinator: true, runID: "run_123"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			callsPath := filepath.Join(dir, "calls")
			if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nprintf 'telemetry\\n' >> \"$CRABBOX_FAKE_TELEMETRY_CALLS\"\nprintf 'cpuCount=2\\n'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CRABBOX_FAKE_TELEMETRY_CALLS", callsPath)
			posts := 0
			posted := make(chan struct{}, 1)
			var client *CoordinatorClient
			if test.coordinator {
				client = &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodPost || req.URL.Path != "/v1/runs/run_123/telemetry" {
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					var body struct {
						Telemetry LeaseTelemetry `json:"telemetry"`
					}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Telemetry.CPUCount == nil || *body.Telemetry.CPUCount != 2 {
						t.Fatalf("telemetry=%+v error=%v", body.Telemetry, err)
					}
					posts++
					posted <- struct{}{}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"}}`)), Header: make(http.Header)}, nil
				})}}
			}
			rec := newRunRecorder(t.Context(), client, Config{}, []string{"true"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
			rec.runID = test.runID
			target := SSHTarget{User: "runner", Host: "example.test", Port: "22", FallbackPorts: []string{}}
			rec.CaptureTelemetryStart(t.Context(), target)
			rec.CaptureTelemetryStart(t.Context(), target)
			rec.StartTelemetrySampler(t.Context(), target)
			rec.StartTelemetrySampler(t.Context(), target)
			if test.runID != "" {
				<-posted
			}
			rec.stopTelemetrySampler()
			if rec.telemetryRequested != (test.runID != "") {
				t.Fatalf("telemetry requested=%t run=%q", rec.telemetryRequested, test.runID)
			}
			calls, err := os.ReadFile(callsPath)
			if test.runID == "" {
				if !os.IsNotExist(err) || posts != 0 || rec.telemetryStart != nil || len(rec.telemetrySnapshot()) != 0 {
					t.Fatalf("unrecorded run collected telemetry: SSH=%q posts=%d error=%v", calls, posts, err)
				}
			} else if err != nil || string(calls) != "telemetry\n" || posts != 1 || len(rec.telemetrySnapshot()) != 1 {
				t.Fatalf("recorded run needs one start sample: SSH=%q posts=%d error=%v", calls, posts, err)
			}
		})
	}
}

func TestRunRecorderTelemetryUploadDoesNotBlockCommandAdmission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nprintf 'cpuCount=2\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	synctest.Test(t, func(t *testing.T) {
		posting := make(chan struct{})
		release := make(chan struct{})
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost || req.URL.Path != "/v1/runs/run_123/telemetry" {
				return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			}
			close(posting)
			<-release
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"}}`)), Header: make(http.Header)}, nil
		})}}
		rec := newRunRecorder(t.Context(), client, Config{}, []string{"true"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
		rec.runID = "run_123"
		target := SSHTarget{User: "runner", Host: "example.test", Port: "22", FallbackPorts: []string{}}
		admitted := make(chan struct{})
		go func() {
			rec.CaptureTelemetryStart(t.Context(), target)
			rec.StartTelemetrySampler(t.Context(), target)
			close(admitted)
		}()
		<-posting
		synctest.Wait()
		select {
		case <-admitted:
		default:
			t.Error("best-effort telemetry upload blocked command admission")
		}
		close(release)
		<-admitted
		rec.stopTelemetrySampler()
		if rec.telemetryStart == nil || len(rec.telemetrySnapshot()) != 1 {
			t.Fatal("command admission lost the pre-command telemetry baseline")
		}
	})
}

func TestRunRecorderSlowInitialUploadPreservesSamplingCadence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nprintf 'cpuCount=2\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		var posts []time.Duration
		sampled := make(chan struct{})
		client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			posts = append(posts, time.Since(started))
			if len(posts) == 1 {
				time.Sleep(5 * time.Second)
			} else {
				close(sampled)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"}}`)), Header: make(http.Header)}, nil
		})}}
		rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard, telemetryStart: &LeaseTelemetry{CapturedAt: "2026-05-02T00:00:00Z"}}
		rec.StartTelemetrySampler(t.Context(), SSHTarget{User: "runner", Host: "example.test", Port: "22", FallbackPorts: []string{}})
		<-sampled
		rec.stopTelemetrySampler()
		if len(posts) != 2 || posts[0] != 0 || posts[1] != runTelemetrySampleInterval {
			t.Fatalf("telemetry publication shifted sampling cadence: %v", posts)
		}
	})
}

func TestRunRecorderJoinsTelemetryBeforeTerminalOrReplacement(t *testing.T) {
	for _, action := range []string{"finish", "failed", "replacement"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				posting := make(chan struct{})
				cancelled := make(chan struct{})
				release := make(chan struct{})
				var samplerDone <-chan struct{}
				receipt := runRecorderTestReceipt(t)
				baseline := &LeaseTelemetry{CapturedAt: "2026-05-02T00:00:00Z"}
				var terminalCalls []string
				client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/runs/run_123/telemetry" {
						close(posting)
						<-req.Context().Done()
						close(cancelled)
						// Cancellation alone is not a join: the transport still owns work.
						<-release
						return nil, req.Context().Err()
					}
					select {
					case <-samplerDone:
					default:
						t.Error("terminal publication overtook the telemetry owner")
					}
					terminalCalls = append(terminalCalls, req.URL.Path)
					body := `{"run":{"id":"run_123"}}`
					switch req.URL.Path {
					case "/v1/runs/run_123/finish":
						var input struct {
							Telemetry *RunTelemetrySummary `json:"telemetry"`
						}
						if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Telemetry == nil || input.Telemetry.Start == nil || *input.Telemetry.Start != *baseline {
							t.Errorf("terminal summary lost baseline: %+v, error=%v", input.Telemetry, err)
						}
					case "/v1/runs/run_123/receipt":
						encoded, _ := json.Marshal(map[string]any{"receipt": receipt})
						body = string(encoded)
					case "/v1/runs/run_123/events":
						body = `{"event":{"runID":"run_123","seq":1,"type":"run.failed"}}`
					default:
						t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})}}
				rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard, telemetryStart: baseline, telemetrySamples: []*LeaseTelemetry{baseline}}
				rec.StartTelemetrySampler(t.Context(), SSHTarget{})
				samplerDone = rec.telemetryDone
				<-posting
				completed := make(chan struct{})
				go func() {
					defer close(completed)
					switch action {
					case "finish":
						if err := rec.Finish(t.Context(), SSHTarget{}, 1, 0, 100*time.Millisecond, "", false, nil, FailureClassification{}, &receipt); err != nil {
							t.Errorf("Finish: %v", err)
						}
					case "failed":
						rec.Failed(errors.New("command preparation failed"))
					case "replacement":
						rec.resetTelemetryForLeaseReplacement()
					}
				}()
				<-cancelled
				time.Sleep(2 * time.Second)
				select {
				case <-completed:
					t.Error("operation returned while telemetry publication was still owned")
				default:
				}
				close(release)
				<-completed
				select {
				case <-samplerDone:
				default:
					t.Fatal("telemetry sampler was not joined")
				}
				if rec.warned {
					t.Error("normal sampler cancellation consumed the diagnostic warning slot")
				}
				if action == "finish" && (len(terminalCalls) != 2 || terminalCalls[0] != "/v1/runs/run_123/finish" || terminalCalls[1] != "/v1/runs/run_123/receipt" || !rec.finished) {
					t.Fatalf("terminal receipt was not committed and verified: %v", terminalCalls)
				}
				if action == "replacement" && (rec.telemetryStart != nil || len(rec.telemetrySnapshot()) != 0 || rec.telemetryDone != nil || len(terminalCalls) != 0) {
					t.Fatal("replacement retained the old telemetry owner or samples")
				}
				if action == "replacement" {
					nextPosted := make(chan struct{})
					next := &LeaseTelemetry{CapturedAt: "2026-05-02T00:01:00Z"}
					rec.UseCoordinator(&CoordinatorClient{BaseURL: "https://replacement.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						var input struct {
							Telemetry LeaseTelemetry `json:"telemetry"`
						}
						if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Telemetry != *next || req.URL.Path != "/v1/runs/run_456/telemetry" {
							t.Errorf("replacement published an old sample or run: %+v, error=%v", input.Telemetry, err)
						}
						close(nextPosted)
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_456"}}`)), Header: make(http.Header)}, nil
					})}})
					rec.runID = "run_456"
					rec.telemetryStart = next
					rec.recordTelemetrySample(next)
					rec.StartTelemetrySampler(t.Context(), SSHTarget{})
					<-nextPosted
					rec.stopTelemetrySampler()
					if samples := rec.telemetrySnapshot(); len(samples) != 1 || samples[0] != next {
						t.Fatal("replacement sample set contains old lease telemetry")
					}
				}
			})
		})
	}
}

func TestRunRecorderRedactsCoordinatorDiagnosticEvents(t *testing.T) {
	const (
		configuredSecret = "configured-provider-fixture-value"
		runtimeSecret    = "runtime-provider-fixture-value"
	)
	t.Setenv("AWS_SESSION_TOKEN", runtimeSecret)

	message := strings.Join([]string{
		"provider request failed region=eu",
		"configured=" + configuredSecret,
		"runtime=" + runtimeSecret,
		"Authorization: Bearer minted-provider-fixture-value",
		strings.Join([]string{
			"https://fixture-user",
			"fixture-password@example.test/path?token=query-fixture-value&region=eu",
		}, ":"),
		`{"clientSecret":"json-fixture-value","message":"quota exceeded"}`,
	}, "\n")

	for _, test := range []struct {
		name   string
		kind   string
		phase  string
		record func(*runRecorder)
	}{
		{
			name:  "hydration failure",
			kind:  "actions.hydrate.failed",
			phase: "hydrate",
			record: func(rec *runRecorder) {
				rec.Event("actions.hydrate.failed", "hydrate", message)
			},
		},
		{
			name:  "lease replacement failure",
			kind:  "lease.replace.failed",
			phase: "leasing",
			record: func(rec *runRecorder) {
				rec.Event("lease.replace.failed", "leasing", message)
			},
		},
		{
			name:  "terminal run failure",
			kind:  "run.failed",
			phase: "failed",
			record: func(rec *runRecorder) {
				rec.Failed(errors.New(message))
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var events []CoordinatorRunEventInput
			client := &CoordinatorClient{
				BaseURL: "https://example.test",
				Client:  &http.Client{Transport: runEventRecordingRoundTripper{events: &events}},
			}
			rec := newRunRecorder(context.Background(), client, Config{
				Morph: MorphConfig{APIKey: configuredSecret},
			}, []string{"go", "test"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
			rec.runID = "run_123"

			test.record(rec)
			rec.waitForEvents(time.Second)

			if len(events) != 1 {
				t.Fatalf("events=%v, want one posted diagnostic", events)
			}
			event := events[0]
			if event.Type != test.kind || event.Phase != test.phase {
				t.Fatalf("event=%#v, want type=%q phase=%q", event, test.kind, test.phase)
			}
			for _, leaked := range []string{
				configuredSecret,
				runtimeSecret,
				"minted-provider-fixture-value",
				"fixture-user",
				"fixture-password",
				"query-fixture-value",
				"json-fixture-value",
			} {
				if strings.Contains(event.Message, leaked) {
					t.Fatalf("coordinator diagnostic leaked %q: %s", leaked, event.Message)
				}
			}
			for _, preserved := range []string{"provider request failed", "region=eu", "quota exceeded", diagnosticRedaction} {
				if !strings.Contains(event.Message, preserved) {
					t.Fatalf("coordinator diagnostic lost %q: %s", preserved, event.Message)
				}
			}
		})
	}
}

func TestRunRecorderPreservesRawStreamEventData(t *testing.T) {
	const configuredSecret = "configured-output-fixture-value"
	var events []CoordinatorRunEventInput
	client := &CoordinatorClient{
		BaseURL: "https://example.test",
		Client:  &http.Client{Transport: runEventRecordingRoundTripper{events: &events}},
	}
	rec := newRunRecorder(context.Background(), client, Config{
		Morph: MorphConfig{APIKey: configuredSecret},
	}, []string{"go", "test"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
	rec.runID = "run_123"

	stdout := rec.StreamWriter("stdout")
	if _, err := stdout.Write([]byte("caller-owned output " + configuredSecret)); err != nil {
		t.Fatal(err)
	}
	stdout.Flush()
	rec.waitForEvents(time.Second)

	if len(events) != 1 || events[0].Type != "stdout" {
		t.Fatalf("events=%#v, want one stdout event", events)
	}
	if !strings.Contains(events[0].Data, configuredSecret) {
		t.Fatalf("caller-owned stdout was unexpectedly rewritten: %#v", events[0])
	}
}

func TestRunRecorderRedactsRefreshedRuntimeDiagnosticSecrets(t *testing.T) {
	const (
		originalSecret  = "original-runtime-fixture-value"
		refreshedSecret = "refreshed-runtime-fixture-value"
	)
	t.Setenv("AWS_SESSION_TOKEN", originalSecret)

	var events []CoordinatorRunEventInput
	client := &CoordinatorClient{
		BaseURL: "https://example.test",
		Client:  &http.Client{Transport: runEventRecordingRoundTripper{events: &events}},
	}
	rec := newRunRecorder(context.Background(), client, Config{}, []string{"go", "test"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
	rec.runID = "run_123"
	t.Setenv("AWS_SESSION_TOKEN", refreshedSecret)

	rec.Event("actions.hydrate.failed", "hydrate", "original="+originalSecret+" refreshed="+refreshedSecret+" region=eu")

	rec.waitForEvents(time.Second)
	if len(events) != 1 {
		t.Fatalf("events=%#v, want one posted diagnostic", events)
	}
	for _, leaked := range []string{originalSecret, refreshedSecret} {
		if strings.Contains(events[0].Message, leaked) {
			t.Fatalf("runtime diagnostic leaked %q after refresh: %s", leaked, events[0].Message)
		}
	}
	if !strings.Contains(events[0].Message, "region=eu") {
		t.Fatalf("runtime diagnostic lost routing context: %s", events[0].Message)
	}
}

func TestRunRecorderRedactsDiagnosticSecretsAfterLateCoordinatorAttachment(t *testing.T) {
	const (
		configuredSecret = "late-configured-provider-fixture-value"
		originalSecret   = "late-original-runtime-fixture-value"
		refreshedSecret  = "late-refreshed-runtime-fixture-value"
	)
	t.Setenv("AWS_SESSION_TOKEN", originalSecret)

	rec := newRunRecorder(context.Background(), nil, Config{
		Morph: MorphConfig{APIKey: configuredSecret},
	}, []string{"go", "test"}, "", io.Discard, true, admissionTestRunID, CoordinatorRunSource{})
	t.Setenv("AWS_SESSION_TOKEN", refreshedSecret)

	var events []CoordinatorRunEventInput
	rec.UseCoordinator(&CoordinatorClient{
		BaseURL: "https://example.test",
		Client:  &http.Client{Transport: runEventRecordingRoundTripper{events: &events}},
	})
	rec.runID = "run_123"
	rec.Event("actions.hydrate.failed", "hydrate", strings.Join([]string{
		"configured=" + configuredSecret,
		"original=" + originalSecret,
		"refreshed=" + refreshedSecret,
		"region=eu",
	}, " "))

	rec.waitForEvents(time.Second)
	if len(events) != 1 {
		t.Fatalf("events=%#v, want one posted diagnostic", events)
	}
	for _, leaked := range []string{configuredSecret, originalSecret, refreshedSecret} {
		if strings.Contains(events[0].Message, leaked) {
			t.Fatalf("late-attached coordinator diagnostic leaked %q: %s", leaked, events[0].Message)
		}
	}
	if !strings.Contains(events[0].Message, "region=eu") {
		t.Fatalf("late-attached coordinator diagnostic lost routing context: %s", events[0].Message)
	}
}

func TestRunRecorderRedactsPersistedCoordinatorDiagnosticEvents(t *testing.T) {
	coordinatorURL := strings.TrimSpace(os.Getenv("CRABBOX_RUN_RECORDER_PROOF_URL"))
	if coordinatorURL == "" {
		t.Skip("set CRABBOX_RUN_RECORDER_PROOF_URL to verify a running coordinator")
	}

	const (
		configuredSecret = "persisted-configured-provider-fixture-value"
		originalSecret   = "persisted-original-runtime-fixture-value"
		refreshedSecret  = "persisted-refreshed-runtime-fixture-value"
	)
	t.Setenv("AWS_SESSION_TOKEN", originalSecret)
	requestedRunID, identityErr := newRunID()
	if identityErr != nil {
		t.Fatal(identityErr)
	}
	cfg := Config{
		Provider:   "aws",
		Class:      "standard",
		ServerType: "t3.small",
		Morph:      MorphConfig{APIKey: configuredSecret},
	}
	client := &CoordinatorClient{
		BaseURL: coordinatorURL,
		Token:   os.Getenv("CRABBOX_RUN_RECORDER_PROOF_TOKEN"),
		Client:  &http.Client{Timeout: 10 * time.Second},
	}
	rec := newRunRecorder(context.Background(), nil, cfg, []string{"go", "test"}, "security-redaction-proof", io.Discard, true, requestedRunID, CoordinatorRunSource{})
	t.Setenv("AWS_SESSION_TOKEN", refreshedSecret)
	rec.UseCoordinator(client)
	run, err := client.CreateRun(context.Background(), requestedRunID, "", cfg, rec.command, rec.label, rec.source)
	if err != nil {
		t.Fatalf("create coordinator run: %v", err)
	}
	rec.attachRun(run)
	rec.Event("actions.hydrate.failed", "hydrate", strings.Join([]string{
		"configured=" + configuredSecret,
		"original=" + originalSecret,
		"refreshed=" + refreshedSecret,
		"region=eu",
	}, " "))

	rec.waitForEvents(time.Second)
	events, err := client.RunEvents(context.Background(), run.ID, 0, 20)
	if err != nil {
		t.Fatalf("read persisted coordinator events: %v", err)
	}
	for _, event := range events {
		if event.Type != "actions.hydrate.failed" {
			continue
		}
		for _, leaked := range []string{configuredSecret, originalSecret, refreshedSecret} {
			if strings.Contains(event.Message, leaked) {
				t.Fatalf("persisted coordinator event leaked %q: %s", leaked, event.Message)
			}
		}
		if !strings.Contains(event.Message, "region=eu") || !strings.Contains(event.Message, diagnosticRedaction) {
			t.Fatalf("persisted coordinator event lost diagnostic context: %s", event.Message)
		}
		t.Logf("persisted coordinator run=%s event=%s message=%q", run.ID, event.Type, event.Message)
		return
	}
	t.Fatalf("persisted coordinator events missing diagnostic: %#v", events)
}

func TestRunEventStreamWriterCapsOutputEvents(t *testing.T) {
	t.Setenv("CRABBOX_OWNER", "test@example.com")
	var events []CoordinatorRunEventInput
	client := &CoordinatorClient{
		BaseURL: "https://example.test",
		Client:  &http.Client{Transport: runEventRecordingRoundTripper{events: &events}},
	}
	rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard}
	stdout := rec.StreamWriter("stdout")
	chunk := bytes.Repeat([]byte("x"), runEventOutputChunkBytes)
	for i := 0; i < runEventOutputMaxBytes/runEventOutputChunkBytes+10; i++ {
		n, err := stdout.Write(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if n != len(chunk) {
			t.Fatalf("Write returned %d, want %d", n, len(chunk))
		}
	}
	stdout.Flush()
	rec.waitForEvents(time.Second)

	var outputBytes, outputEvents, truncatedEvents int
	for _, event := range events {
		switch event.Type {
		case "stdout":
			outputEvents++
			outputBytes += len(event.Data)
			if len(event.Data) > runEventOutputChunkBytes {
				t.Fatalf("stdout event data length=%d, want <=%d", len(event.Data), runEventOutputChunkBytes)
			}
		case "output.truncated":
			truncatedEvents++
		default:
			t.Fatalf("unexpected event type %q", event.Type)
		}
	}
	if outputBytes != runEventOutputMaxBytes {
		t.Fatalf("outputBytes=%d, want %d", outputBytes, runEventOutputMaxBytes)
	}
	if outputEvents != runEventOutputMaxBytes/runEventOutputChunkBytes {
		t.Fatalf("outputEvents=%d, want %d", outputEvents, runEventOutputMaxBytes/runEventOutputChunkBytes)
	}
	if truncatedEvents != 1 {
		t.Fatalf("truncatedEvents=%d, want 1", truncatedEvents)
	}

	before := len(events)
	if _, err := stdout.Write(chunk); err != nil {
		t.Fatal(err)
	}
	stdout.Flush()
	if len(events) != before {
		t.Fatalf("events after cap=%d, want %d", len(events), before)
	}
}

func TestRunEventStreamWriterDoesNotBlockOnCoordinatorPost(t *testing.T) {
	started := make(chan struct{})
	releaseCtx, releasePost := context.WithCancel(context.Background())
	client := &CoordinatorClient{
		BaseURL: "https://example.test",
		Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			close(started)
			select {
			case <-releaseCtx.Done():
				// Success keeps the worker alive until its queue is closed.
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"event":{"runID":"run_123","seq":1,"type":"stdout"}}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			case <-req.Context().Done():
				return nil, context.Cause(req.Context())
			}
		})},
	}
	rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard}
	stdout := rec.StreamWriter("stdout")
	var joined chan struct{}
	t.Cleanup(func() {
		releasePost()
		rec.waitForEvents(time.Second)
		if joined != nil {
			select {
			case <-joined:
			case <-time.After(time.Second):
				t.Error("output event queue did not join during cleanup")
			}
		}
	})
	chunk := bytes.Repeat([]byte("x"), runEventOutputChunkBytes)

	start := time.Now()
	n, err := stdout.Write(chunk)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(chunk) {
		t.Fatalf("Write returned %d, want %d", n, len(chunk))
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("Write blocked for %s", elapsed)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("output event post did not start")
	}
	releasePost()
	joined = make(chan struct{})
	go func() {
		<-rec.publisher.done
		close(joined)
	}()
	rec.waitForEvents(time.Second)
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("output event queue did not join")
	}
}

func TestRunRecorderDoesNotRetryUnsupportedAdmissionAfterLease(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPut {
			t.Errorf("anonymous admission request: %s", r.Method)
		}
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
	}))
	defer server.Close()
	rec := newRunRecorder(t.Context(), &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}, Config{}, []string{"true"}, "", io.Discard, false, admissionTestRunID, CoordinatorRunSource{})
	err := rec.AttachLease(t.Context(), "cbx_target", "target", Config{})
	if calls != 1 || rec.createPending || err == nil || !strings.Contains(err.Error(), "upgrade the coordinator") || !strings.Contains(err.Error(), admissionTestRunID) {
		t.Fatalf("unsupported admission was retried or lost diagnosis: calls=%d pending=%v err=%v", calls, rec.createPending, err)
	}
}

func TestRunRecorderHistoryAvailabilityRequiresRecordedRunID(t *testing.T) {
	if !((*runRecorder)(nil)).historyIsUnavailable() {
		t.Fatal("nil recorder reported history available")
	}
	if !(&runRecorder{}).historyIsUnavailable() {
		t.Fatal("local-only recorder reported history available")
	}
	if (&runRecorder{runID: "run_123"}).historyIsUnavailable() {
		t.Fatal("recorded coordinator run reported history unavailable")
	}
	if !(&runRecorder{runID: "run_123", historyUnavailable: true}).historyIsUnavailable() {
		t.Fatal("failed coordinator history reported available")
	}
}

type runRecorderTestResponse struct {
	status int
	body   string
}

type runRecorderCreateResponder func(call int) runRecorderTestResponse

type runRecorderCreateHarness struct {
	client *CoordinatorClient
	config Config
	stderr bytes.Buffer

	mu           sync.Mutex
	createBodies []map[string]any
	eventBody    map[string]any
}

func newRunRecorderCreateHarness(t *testing.T, eventResponse *runRecorderTestResponse, responder runRecorderCreateResponder) *runRecorderCreateHarness {
	t.Helper()
	harness := &runRecorderCreateHarness{config: Config{Provider: "aws", Class: "standard", ServerType: "t3.small"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response runRecorderTestResponse
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/"+admissionTestRunID:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			harness.mu.Lock()
			harness.createBodies = append(harness.createBodies, body)
			call := len(harness.createBodies)
			harness.mu.Unlock()
			response = responder(call)
		case eventResponse != nil && r.Method == http.MethodPost && r.URL.Path == "/v1/runs/run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/events":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			harness.mu.Lock()
			harness.eventBody = body
			harness.mu.Unlock()
			response = *eventResponse
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		if response.status != http.StatusOK {
			http.Error(w, response.body, response.status)
			return
		}
		_, _ = w.Write([]byte(response.body))
	}))
	t.Cleanup(server.Close)
	harness.client = &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}
	disableRunAdmissionBackoff(t)
	return harness
}

// Admission backoff timing is covered with synthetic time; real-server tests skip the sleeps.
// Callers must not be parallel tests: this swaps a package-level hook.
func disableRunAdmissionBackoff(t *testing.T) {
	t.Helper()
	previous := runAdmissionRetryDelay
	runAdmissionRetryDelay = func(int, error) time.Duration { return 0 }
	t.Cleanup(func() { runAdmissionRetryDelay = previous })
}

func (h *runRecorderCreateHarness) snapshot(t *testing.T) ([]map[string]any, map[string]any) {
	t.Helper()
	h.mu.Lock()
	createBodies := append([]map[string]any(nil), h.createBodies...)
	eventBody := h.eventBody
	h.mu.Unlock()
	for i, body := range createBodies {
		createBodies[i] = cloneRunRecorderRequestBody(t, body)
	}
	return createBodies, cloneRunRecorderRequestBody(t, eventBody)
}

func cloneRunRecorderRequestBody(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	if body == nil {
		return nil
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var clone map[string]any
	if err := json.Unmarshal(data, &clone); err != nil {
		t.Fatal(err)
	}
	return clone
}

func TestRunRecorderDefersCreateForExplicitLeaseRuns(t *testing.T) {
	harness := newRunRecorderCreateHarness(
		t,
		&runRecorderTestResponse{status: http.StatusOK, body: `{"event":{"runID":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","seq":1,"type":"lease.created","leaseID":"cbx_abcdef123456","createdAt":"2026-05-02T00:00:01Z"}}`},
		func(_ int) runRecorderTestResponse {
			return runRecorderTestResponse{status: http.StatusOK, body: `{"run":{"id":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","leaseID":"cbx_abcdef123456","owner":"bob@example.com","org":"elsewhere","provider":"aws","class":"standard","serverType":"t3.small","command":["test"],"commandSHA256":"` + commandSHA256([]string{"pnpm", "test"}) + `","state":"running","phase":"starting","logBytes":0,"logTruncated":false,"startedAt":"2026-05-02T00:00:00Z"}}`}
		},
	)
	rec := newRunRecorder(context.Background(), harness.client, harness.config, []string{"pnpm", "test"}, "", &harness.stderr, true, admissionTestRunID, CoordinatorRunSource{})
	rec.Event("leasing.started", "leasing", "")
	createBodies, _ := harness.snapshot(t)
	if len(createBodies) != 0 {
		t.Fatalf("create requests before lease=%d want 0", len(createBodies))
	}

	rec.AttachLease(t.Context(), "cbx_abcdef123456", "blue-lobster", harness.config)
	createBodies, _ = harness.snapshot(t)

	if len(createBodies) != 1 {
		t.Fatalf("create requests=%d want 1", len(createBodies))
	}
	if got := createBodies[0]["leaseID"]; got != "cbx_abcdef123456" {
		t.Fatalf("create leaseID=%#v", got)
	}
	rec.waitForEvents(time.Second)
	_, eventBody := harness.snapshot(t)
	if got := eventBody["type"]; got != "lease.created" {
		t.Fatalf("event body=%#v", eventBody)
	}
	if text := harness.stderr.String(); strings.Contains(text, "warning:") || !strings.Contains(text, "recording run run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") {
		t.Fatalf("stderr=%q", text)
	}
}

func TestRunRecorderRecoversTransientCreateBeforeLease(t *testing.T) {
	harness := newRunRecorderCreateHarness(
		t,
		&runRecorderTestResponse{status: http.StatusOK, body: `{"event":{"runID":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","seq":1,"type":"lease.created","createdAt":"2026-05-02T00:00:01Z"}}`},
		func(call int) runRecorderTestResponse {
			if call == 1 {
				return runRecorderTestResponse{status: http.StatusInternalServerError, body: `{"error":"temporary_unavailable"}`}
			}
			return runRecorderTestResponse{status: http.StatusOK, body: `{"run":{"id":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","leaseID":"cbx_abcdef123456","owner":"alice@example.com","org":"example-org","provider":"aws","class":"standard","serverType":"t3.small","command":["test"],"commandSHA256":"` + commandSHA256([]string{"go", "test"}) + `","state":"running","phase":"starting","logBytes":0,"logTruncated":false,"startedAt":"2026-05-02T00:00:00Z"}}`}
		},
	)
	rec := newRunRecorder(context.Background(), harness.client, harness.config, []string{"go", "test"}, "", &harness.stderr, false, admissionTestRunID, CoordinatorRunSource{})
	rec.Event("leasing.started", "leasing", "")
	rec.AttachLease(t.Context(), "cbx_abcdef123456", "blue-lobster", harness.config)
	createBodies, _ := harness.snapshot(t)

	if len(createBodies) != 2 {
		t.Fatalf("create requests=%d want 2", len(createBodies))
	}
	if got := createBodies[0]["leaseID"]; got != "" {
		t.Fatalf("first create leaseID=%#v want empty", got)
	}
	if got := createBodies[1]["leaseID"]; got != "" {
		t.Fatalf("second create leaseID=%#v", got)
	}
	rec.waitForEvents(time.Second)
	_, eventBody := harness.snapshot(t)
	if got := eventBody["type"]; got != "lease.created" {
		t.Fatalf("event body=%#v", eventBody)
	}
	text := harness.stderr.String()
	for _, want := range []string{
		"run admission attempt " + admissionTestRunID,
		"recording run run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stderr missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "run history unavailable") || rec.historyUnavailable {
		t.Fatalf("history should have recovered, stderr=%q unavailable=%v", text, rec.historyUnavailable)
	}
}

func TestRunRecorderMarksHistoryUnavailableAfterPersistentCreateFailure(t *testing.T) {
	harness := newRunRecorderCreateHarness(t, nil, func(call int) runRecorderTestResponse {
		if call == 1 {
			return runRecorderTestResponse{status: http.StatusInternalServerError, body: `{"error":"temporary_unavailable"}`}
		}
		return runRecorderTestResponse{status: http.StatusServiceUnavailable, body: `{"error":"still_unavailable"}`}
	})
	rec := newRunRecorder(context.Background(), harness.client, harness.config, []string{"go", "test"}, "", &harness.stderr, false, admissionTestRunID, CoordinatorRunSource{})
	rec.AttachLease(t.Context(), "cbx_abcdef123456", "blue-lobster", harness.config)
	createBodies, _ := harness.snapshot(t)

	if len(createBodies) != 2*runAdmissionAttempts {
		t.Fatalf("create requests=%d want %d", len(createBodies), 2*runAdmissionAttempts)
	}
	if rec.runID != "" || !rec.historyUnavailable {
		t.Fatalf("recorder runID=%q historyUnavailable=%v", rec.runID, rec.historyUnavailable)
	}
	text := harness.stderr.String()
	for _, want := range []string{
		"run admission attempt " + admissionTestRunID,
		"failed before lease:",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stderr missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "recording run") {
		t.Fatalf("stderr should not record a run:\n%s", text)
	}
}

func TestRunRecorderRetriesFailedLeaseCreateOnReplacementLease(t *testing.T) {
	harness := newRunRecorderCreateHarness(
		t,
		&runRecorderTestResponse{status: http.StatusOK, body: `{"event":{"runID":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","seq":1,"type":"lease.created","createdAt":"2026-05-02T00:00:01Z"}}`},
		func(call int) runRecorderTestResponse {
			// Both the recorder's own admission and the first lease attach exhaust their attempts.
			if call <= 2*runAdmissionAttempts {
				return runRecorderTestResponse{status: http.StatusServiceUnavailable, body: `{"error":"temporary_unavailable"}`}
			}
			return runRecorderTestResponse{status: http.StatusOK, body: `{"run":{"id":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","leaseID":"cbx_replacement123","owner":"alice@example.com","org":"example-org","provider":"aws","class":"standard","serverType":"t3.small","command":["test"],"commandSHA256":"` + commandSHA256([]string{"go", "test"}) + `","state":"running","phase":"starting","logBytes":0,"logTruncated":false,"startedAt":"2026-05-02T00:00:00Z"}}`}
		},
	)
	rec := newRunRecorder(context.Background(), harness.client, harness.config, []string{"go", "test"}, "", &harness.stderr, false, admissionTestRunID, CoordinatorRunSource{})
	rec.AttachLease(t.Context(), "cbx_initial123456", "blue-lobster", harness.config)
	if rec.runID != "" || !rec.createPending || !rec.historyUnavailable {
		t.Fatalf("after failed attach runID=%q createPending=%v historyUnavailable=%v", rec.runID, rec.createPending, rec.historyUnavailable)
	}

	rec.AttachLease(t.Context(), "cbx_replacement123", "green-lobster", harness.config)
	createBodies, _ := harness.snapshot(t)

	if len(createBodies) != 2*runAdmissionAttempts+1 {
		t.Fatalf("create requests=%d want %d", len(createBodies), 2*runAdmissionAttempts+1)
	}
	if got := createBodies[runAdmissionAttempts]["leaseID"]; got != "" {
		t.Fatalf("first lease-time create leaseID=%#v", got)
	}
	if got := createBodies[2*runAdmissionAttempts]["leaseID"]; got != "" {
		t.Fatalf("replacement create leaseID=%#v", got)
	}
	rec.waitForEvents(time.Second)
	_, eventBody := harness.snapshot(t)
	if got := eventBody["leaseID"]; got != "cbx_replacement123" {
		t.Fatalf("lease.created body=%#v", eventBody)
	}
	if rec.runID != "run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || rec.createPending || rec.historyUnavailable {
		t.Fatalf("recovered recorder runID=%q createPending=%v historyUnavailable=%v", rec.runID, rec.createPending, rec.historyUnavailable)
	}
	text := harness.stderr.String()
	for _, want := range []string{
		"run admission attempt " + admissionTestRunID,
		"failed before lease:",
		"recording run run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("stderr missing %q:\n%s", want, text)
		}
	}
}

func TestRunRecorderAttachLeaseUsesResolvedCoordinator(t *testing.T) {
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		if r.Method != http.MethodPost || r.URL.Path != "/v1/runs/run_123/events" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"event":{"runID":"run_123","seq":1,"type":"lease.created","createdAt":"2026-05-02T00:00:01Z"}}`))
	}))
	defer server.Close()

	rec := &runRecorder{
		coord:  &CoordinatorClient{BaseURL: server.URL, Token: "user-token", Client: server.Client()},
		runID:  "run_123",
		stderr: io.Discard,
	}
	rec.UseCoordinator(&CoordinatorClient{
		BaseURL: server.URL,
		Token:   "admin-token",
		Client:  server.Client(),
	})
	rec.AttachLease(t.Context(), "cbx_abcdef123456", "blue-lobster", Config{
		Provider:   "aws",
		Class:      "standard",
		ServerType: "t3.small",
	})

	if authorization != "Bearer admin-token" {
		t.Fatalf("authorization=%q, want resolved admin token", authorization)
	}
}

func TestRunRecorderSuppressesMissingEventEndpoint(t *testing.T) {
	var stderr bytes.Buffer
	var eventRequests int
	var finishRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/runs/"+admissionTestRunID:
			_, _ = w.Write([]byte(`{"run":{"id":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","leaseID":"cbx_abcdef123456","slug":"blue-lobster","owner":"peter@example.com","org":"openclaw","provider":"aws","class":"standard","serverType":"t3.small","command":["test"],"commandSHA256":"` + commandSHA256([]string{"pnpm", "test"}) + `","state":"running","phase":"starting","logBytes":0,"logTruncated":false,"startedAt":"2026-05-02T00:00:00Z"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/events":
			eventRequests++
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/finish":
			finishRequests++
			_, _ = w.Write([]byte(`{"run":{"id":"run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","leaseID":"cbx_abcdef123456","slug":"blue-lobster","owner":"peter@example.com","org":"openclaw","provider":"aws","class":"standard","serverType":"t3.small","command":["test"],"commandSHA256":"` + commandSHA256([]string{"pnpm", "test"}) + `","state":"succeeded","phase":"completed","exitCode":0,"logBytes":0,"logTruncated":false,"startedAt":"2026-05-02T00:00:00Z","finishedAt":"2026-05-02T00:00:01Z"}}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}
	rec := newRunRecorder(context.Background(), client, Config{
		Provider:   "aws",
		Class:      "standard",
		ServerType: "t3.small",
	}, []string{"pnpm", "test"}, "", &stderr, true, admissionTestRunID, CoordinatorRunSource{})
	if rec.runID != "" || rec.finished {
		t.Fatalf("existing-lease run must defer its handle until lease resolution: %#v", rec)
	}
	err := rec.AttachLease(t.Context(), "cbx_abcdef123456", "blue-lobster", Config{
		Provider:   "aws",
		Class:      "standard",
		ServerType: "t3.small",
	})
	if err != nil {
		t.Fatalf("existing authoritative binding needs no event endpoint: %v", err)
	}
	stdout := rec.StreamWriter("stdout")
	if _, err := stdout.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	stdout.Flush()
	rec.waitForEvents(time.Second)
	if err := rec.Finish(context.Background(), SSHTarget{TargetOS: targetWindows}, 0, time.Second, time.Second, "ok", false, nil, FailureClassification{}, nil); err != nil {
		t.Fatal(err)
	}

	if eventRequests != 1 {
		t.Fatalf("event requests=%d, want 1", eventRequests)
	}
	if finishRequests != 1 {
		t.Fatalf("finish requests=%d, want 1", finishRequests)
	}
	if text := stderr.String(); strings.Contains(text, "warning:") || !strings.Contains(text, "recording run run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") {
		t.Fatalf("stderr=%q", text)
	}
}

func TestRunRecorderRequiresCoordinatorHandleBeforeExecution(t *testing.T) {
	rec := &runRecorder{coord: &CoordinatorClient{}}
	err := rec.requireHandle()
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 || !strings.Contains(exitErr.Message, "coordinator run handle") {
		t.Fatalf("requireHandle error=%v", err)
	}
	rec.runID = "run_123"
	if err := rec.requireHandle(); err != nil {
		t.Fatalf("coordinator handle rejected: %v", err)
	}
}

func TestRunRecorderFinishFailureDiagnostics(t *testing.T) {
	const transportDetail = "synthetic-private-transport-detail"
	receipt := runRecorderTestReceipt(t)
	t.Setenv("CRABBOX_OWNER", "alice@example.com")
	for _, test := range []struct {
		name            string
		finishStatus    int
		finishError     bool
		stallPhase      string
		receiptStatus   int
		receiptDelay    time.Duration
		finishAfter     string
		receiptAfter    string
		wantFinish      int
		wantReceipt     int
		wantElapsed     time.Duration
		wantDiagnostics []string
	}{
		{
			name: "finish deadline", stallPhase: "finish", wantFinish: 1,
			wantElapsed:     runRecorderFinishTimeout,
			wantDiagnostics: []string{"submit terminal result", "coordinator POST: context deadline exceeded"},
		},
		{
			name: "receipt deadline after rejected finish", finishStatus: 503, stallPhase: "receipt",
			wantFinish: 1, wantReceipt: 1, wantElapsed: runRecorderFinishTimeout,
			wantDiagnostics: []string{"submit terminal result", "finish unavailable", "verify persisted terminal receipt", "coordinator GET: context deadline exceeded"},
		},
		{
			name: "deadline during retry wait", finishStatus: 503, receiptStatus: 503,
			receiptDelay: runRecorderFinishTimeout - runRecorderFinishRetry/2,
			wantFinish:   1, wantReceipt: 1, wantElapsed: runRecorderFinishTimeout,
			wantDiagnostics: []string{"finish unavailable", "receipt unavailable", "context deadline exceeded"},
		},
		{
			name: "retryable finish and missing receipt", finishStatus: 503, receiptStatus: 404,
			wantFinish: 3, wantReceipt: 3, wantElapsed: 2 * runRecorderFinishRetry,
			wantDiagnostics: []string{"finish unavailable", "receipt unavailable"},
		},
		{
			name: "overload cooldown on finish and readback", finishStatus: 503, receiptStatus: 503,
			finishAfter: "2", receiptAfter: "5", wantFinish: 3, wantReceipt: 3, wantElapsed: 10 * time.Second,
			wantDiagnostics: []string{"finish unavailable", "receipt unavailable"},
		},
		{
			name: "run finish keeps ordinary cooldown cap", finishStatus: 503, receiptStatus: 503,
			finishAfter: "60", receiptAfter: "60", wantFinish: 3, wantReceipt: 3, wantElapsed: 16 * time.Second,
			wantDiagnostics: []string{"finish unavailable", "receipt unavailable"},
		},
		{
			name: "transport failure and missing receipt", finishError: true, receiptStatus: 404,
			wantFinish: 3, wantReceipt: 3, wantElapsed: 2 * runRecorderFinishRetry,
			wantDiagnostics: []string{"submit terminal result", "coordinator POST: HTTP request failed", "receipt unavailable"},
		},
		{
			name: "permanent finish and retryable receipt", finishStatus: 400, receiptStatus: 503,
			wantFinish: 1, wantReceipt: 1,
			wantDiagnostics: []string{"finish unavailable", "receipt unavailable"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var finishRequests, receiptRequests int
				client := &CoordinatorClient{
					BaseURL: "https://example.test",
					Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						deadline, ok := req.Context().Deadline()
						if !ok || !deadline.Equal(start.Add(runRecorderFinishTimeout)) {
							t.Fatalf("request deadline=%v, want original finish deadline", deadline)
						}
						phase, code, after := "finish", test.finishStatus, test.finishAfter
						switch {
						case req.Method == http.MethodPost && req.URL.Path == "/v1/runs/run_123/finish":
							finishRequests++
							if test.finishError {
								return nil, errors.New(transportDetail)
							}
						case req.Method == http.MethodGet && req.URL.Path == "/v1/runs/run_123/receipt":
							receiptRequests++
							phase, code, after = "receipt", test.receiptStatus, test.receiptAfter
							time.Sleep(test.receiptDelay)
						default:
							t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
						}
						if phase == test.stallPhase {
							<-req.Context().Done()
							return nil, fmt.Errorf("%s: %w", transportDetail, req.Context().Err())
						}
						return &http.Response{
							StatusCode: code, Body: io.NopCloser(strings.NewReader(phase + " unavailable")),
							Header: http.Header{"Retry-After": {after}}, Request: req,
						}, nil
					})},
				}
				rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard}
				err := rec.Finish(t.Context(), SSHTarget{}, 1, 0, 100*time.Millisecond, "", false, nil, FailureClassification{}, &receipt)
				var exitErr ExitError
				if !AsExitError(err, &exitErr) || exitErr.Code != 7 || rec.finished {
					t.Fatalf("Finish error=%v recorded=%v, want unrecorded exit 7", err, rec.finished)
				}
				if strings.Contains(exitErr.Message, transportDetail) {
					t.Error("terminal failure diagnostics included private transport details")
				}
				if finishRequests != test.wantFinish || receiptRequests != test.wantReceipt || time.Since(start) != test.wantElapsed {
					t.Fatalf("finish=%d receipt=%d elapsed=%s", finishRequests, receiptRequests, time.Since(start))
				}
				for _, want := range append(test.wantDiagnostics, fmt.Sprintf("after %d attempts", test.wantFinish), "recover with `crabbox receipt run_123`") {
					if !strings.Contains(exitErr.Message, want) {
						t.Errorf("Finish lost %q: %s", want, exitErr.Message)
					}
				}
			})
		})
	}
}

func TestRunRecorderFinishAndReceiptShareOriginalDeadlineBeyondReadAttempt(t *testing.T) {
	receipt := runRecorderTestReceipt(t)
	t.Setenv("CRABBOX_OWNER", "alice@example.com")
	for _, slowPhase := range []string{"finish", "receipt"} {
		t.Run(slowPhase, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var finishRequests, receiptRequests int
				var progress bytes.Buffer
				client := &CoordinatorClient{BaseURL: "https://example.test", readRetryWriter: &progress, Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					deadline, ok := req.Context().Deadline()
					if !ok || !deadline.Equal(start.Add(runRecorderFinishTimeout)) {
						t.Fatalf("%s %s deadline=%v, want original finish deadline", req.Method, req.URL.Path, deadline)
					}
					var phase, body string
					var code int
					switch {
					case req.Method == http.MethodPost && req.URL.Path == "/v1/runs/run_123/finish":
						finishRequests++
						phase, code, body = "finish", http.StatusOK, `{"run":{"id":"run_123"}}`
					case req.Method == http.MethodGet && req.URL.Path == "/v1/runs/run_123/receipt":
						receiptRequests++
						phase, code = "receipt", http.StatusOK
						encoded, err := json.Marshal(map[string]any{"receipt": receipt})
						if err != nil {
							t.Fatal(err)
						}
						body = string(encoded)
					default:
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					if phase == slowPhase {
						if err := sleepContext(req.Context(), 35*time.Second); err != nil {
							return nil, err
						}
					}
					return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard}
				err := rec.Finish(t.Context(), SSHTarget{}, 1, 0, 100*time.Millisecond, "", false, nil, FailureClassification{}, &receipt)
				if err != nil || !rec.finished || !rec.terminalConfirmed || finishRequests != 1 || receiptRequests != 1 || time.Since(start) != 35*time.Second || progress.Len() != 0 {
					t.Fatalf("err=%v finished=%v confirmed=%v finish=%d receipt=%d elapsed=%s retries=%q", err, rec.finished, rec.terminalConfirmed, finishRequests, receiptRequests, time.Since(start), progress.String())
				}
			})
		})
	}
}

func TestRunRecorderFinishRetriesIdenticalCommit(t *testing.T) {
	var attempts int
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/runs/run_123/finish" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		attempts++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
		if attempts == 1 {
			http.Error(w, "retry", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"run":{"id":"run_123"}}`))
	}))
	defer server.Close()

	rec := &runRecorder{
		coord:  &CoordinatorClient{BaseURL: server.URL, Client: server.Client()},
		runID:  "run_123",
		stderr: io.Discard,
	}
	if err := rec.Finish(context.Background(), SSHTarget{}, 7, time.Second, 2*time.Second, "failed\n", false, nil, FailureClassification{}, nil); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if attempts != 2 || !rec.finished {
		t.Fatalf("attempts=%d finished=%v", attempts, rec.finished)
	}
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("finish retries changed payload: %q %q", bodies[0], bodies[1])
	}
}

func runRecorderTestReceipt(t *testing.T) terminalRunReceipt {
	t.Helper()
	setAttestTestHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	startedAt := time.Now().UTC().Add(-time.Second)
	receipt, err := buildTerminalRunReceipt("", terminalRunReceiptInput{
		Provider:          "aws",
		RunID:             "run_123",
		Command:           []string{"false"},
		CommandDisplay:    "false",
		ExitCode:          1,
		CommandMs:         100,
		StartedAt:         startedAt,
		EndedAt:           startedAt.Add(100 * time.Millisecond),
		LogSHA256:         sha256Digest(nil),
		RetainedLogSHA256: sha256Digest(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func TestRunRecorderFinishVerifiesPersistedReceiptAfterSuccess(t *testing.T) {
	receipt := runRecorderTestReceipt(t)
	var finishRequests, receiptRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/run_123/finish":
			finishRequests++
			_, _ = w.Write([]byte(`{"run":{"id":"run_123"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123/receipt":
			receiptRequests++
			_ = json.NewEncoder(w).Encode(map[string]any{"receipt": receipt})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	rec := &runRecorder{
		coord:  &CoordinatorClient{BaseURL: server.URL, Client: server.Client()},
		runID:  "run_123",
		stderr: io.Discard,
	}
	if err := rec.Finish(context.Background(), SSHTarget{}, 1, 0, 100*time.Millisecond, "", false, nil, FailureClassification{}, &receipt); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if finishRequests != 1 || receiptRequests != 1 || !rec.finished {
		t.Fatalf("finish=%d receipt=%d finished=%v", finishRequests, receiptRequests, rec.finished)
	}
}

func TestRunRecorderFinishRejectsLegacySuccessWithoutReceiptPersistence(t *testing.T) {
	receipt := runRecorderTestReceipt(t)
	var finishRequests, receiptRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/run_123/finish":
			finishRequests++
			_, _ = w.Write([]byte(`{"run":{"id":"run_123"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123/receipt":
			receiptRequests++
			http.NotFound(w, r)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	rec := &runRecorder{
		coord:  &CoordinatorClient{BaseURL: server.URL, Client: server.Client()},
		runID:  "run_123",
		stderr: io.Discard,
	}
	err := rec.Finish(context.Background(), SSHTarget{}, 1, 0, 100*time.Millisecond, "", false, nil, FailureClassification{}, &receipt)
	var exitErr ExitError
	if !AsExitError(err, &exitErr) || exitErr.Code != 7 || !strings.Contains(exitErr.Message, "verify persisted terminal receipt") {
		t.Fatalf("Finish error=%v, want fail-closed receipt verification", err)
	}
	if finishRequests != 1 || receiptRequests != 1 || rec.finished {
		t.Fatalf("finish=%d receipt=%d finished=%v", finishRequests, receiptRequests, rec.finished)
	}
}

func TestRunRecorderFinishRecoversCommittedReceiptAfterLostResponse(t *testing.T) {
	receipt := runRecorderTestReceipt(t)
	var finishRequests, receiptRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs/run_123/finish":
			finishRequests++
			if finishRequests == 1 {
				_, _ = w.Write([]byte(`{`))
			} else {
				_, _ = w.Write([]byte(`{"run":{"id":"run_123"}}`))
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123/receipt":
			receiptRequests++
			_ = json.NewEncoder(w).Encode(map[string]any{"receipt": receipt})
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	rec := &runRecorder{
		coord:  &CoordinatorClient{BaseURL: server.URL, Client: server.Client()},
		runID:  "run_123",
		stderr: io.Discard,
	}
	if err := rec.Finish(context.Background(), SSHTarget{}, 1, 0, 100*time.Millisecond, "", false, nil, FailureClassification{}, &receipt); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if finishRequests != 2 || receiptRequests != 2 || !rec.finished {
		t.Fatalf("finish=%d receipt=%d finished=%v", finishRequests, receiptRequests, rec.finished)
	}
}

func TestRunRecorderFreezesTelemetryBeforeGuestCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell ssh fixture")
	}
	dir := t.TempDir()
	callsPath := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nprintf 'telemetry\\n' >> \"$CRABBOX_FAKE_TELEMETRY_CALLS\"\nprintf 'cpuCount=2\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_FAKE_TELEMETRY_CALLS", callsPath)
	finished := false
	client := &CoordinatorClient{BaseURL: "https://example.test", Client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/runs/run_123/finish" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		finished = true
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"run":{"id":"run_123"}}`)), Header: make(http.Header)}, nil
	})}}
	rec := &runRecorder{coord: client, runID: "run_123", stderr: io.Discard}
	target := SSHTarget{User: "runner", Host: "example.test", Port: "22", FallbackPorts: []string{}}
	rec.CaptureTelemetryEnd(t.Context(), target)
	if rec.telemetryEnd == nil || !rec.telemetryEndFrozen {
		t.Fatal("final sample not frozen")
	}
	rec.CaptureTelemetryEnd(t.Context(), target)
	if err := rec.Finish(t.Context(), target, 0, 0, 0, "", false, nil, FailureClassification{}, nil); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil || string(calls) != "telemetry\n" || !finished {
		t.Fatalf("finish collected new guest telemetry: calls=%q finished=%t err=%v", calls, finished, err)
	}
}

func TestRunRecorderResetTelemetryForLeaseReplacement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(done)
	}()
	rec := &runRecorder{
		telemetryStart:     &LeaseTelemetry{CapturedAt: "2026-05-02T00:00:00Z"},
		telemetryRequested: true,
		telemetryEnd:       &LeaseTelemetry{CapturedAt: "2026-05-02T00:00:02Z"},
		telemetryEndFrozen: true,
		telemetrySamples:   []*LeaseTelemetry{{CapturedAt: "2026-05-02T00:00:01Z"}},
		telemetryCancel:    cancel,
		telemetryDone:      done,
	}

	rec.resetTelemetryForLeaseReplacement()

	if rec.telemetryStart != nil || rec.telemetryRequested || rec.telemetryEnd != nil || rec.telemetryEndFrozen || rec.telemetryCancel != nil || rec.telemetryDone != nil || len(rec.telemetrySamples) != 0 {
		t.Fatalf("telemetry not reset: %#v", rec)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("telemetry sampler was not stopped")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type runEventRecordingRoundTripper struct {
	events *[]CoordinatorRunEventInput
}

func (t runEventRecordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Path != "/v1/runs/run_123/events" {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Status:     "404 Not Found",
			Body:       io.NopCloser(strings.NewReader(`{"error":"not_found"}`)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	}
	var event CoordinatorRunEventInput
	if err := json.NewDecoder(req.Body).Decode(&event); err != nil {
		return nil, err
	}
	*t.events = append(*t.events, event)
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Body:       io.NopCloser(strings.NewReader(`{"event":{"runID":"run_123","seq":1,"type":"stdout","createdAt":"2026-05-02T00:00:00Z"}}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

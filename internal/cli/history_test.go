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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

func TestHistoryJSONPreservesLeaseAttribution(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/runs" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
		_, _ = w.Write([]byte(`{"runs":[{"id":"run_123","leaseID":"cbx_2","leaseIDs":["cbx_1","cbx_2"],"owner":"bob@example.com","org":"elsewhere","leaseOwners":[{"owner":"alice@example.com","org":"example-org"},{"owner":"bob@example.com","org":"elsewhere"}],"provider":"aws","class":"standard","serverType":"t3.small","command":["true"],"state":"succeeded","logBytes":0,"logTruncated":false,"startedAt":"2026-05-02T00:00:00Z"}]}`))
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.history(context.Background(), []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	var runs []CoordinatorRun
	if err := json.Unmarshal(stdout.Bytes(), &runs); err != nil {
		t.Fatalf("decode history JSON: %v", err)
	}
	if len(runs) != 1 || len(runs[0].LeaseIDs) != 2 || runs[0].LeaseIDs[0] != "cbx_1" {
		t.Fatalf("lease IDs not preserved: %#v", runs)
	}
	if len(runs[0].LeaseOwners) != 2 || runs[0].LeaseOwners[0].Owner != "alice@example.com" {
		t.Fatalf("lease owners not preserved: %#v", runs[0].LeaseOwners)
	}
}

func TestEventsCommandPassesPagination(t *testing.T) {
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.String()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/runs/run_123/events" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"events":[{"runID":"run_123","seq":5,"type":"sync.finished","phase":"synced","createdAt":"2026-05-02T00:00:00Z"}]}`))
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.events(context.Background(), []string{"run_123", "--after", "4", "--limit", "25"}); err != nil {
		t.Fatal(err)
	}
	if path != "/v1/runs/run_123/events?after=4&limit=25" {
		t.Fatalf("path=%q", path)
	}
	if !bytes.Contains(stdout.Bytes(), []byte("sync.finished")) {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestAttachCommandReplaysOutputAndStopsWhenRunFinished(t *testing.T) {
	eventCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123/events":
			eventCalls++
			if got := r.URL.Query().Get("after"); got != "" {
				t.Errorf("first after=%q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []map[string]any{
				{"runID": "run_123", "seq": 1, "type": "stdout", "stream": "stdout", "data": "hello\n", "createdAt": "2026-05-02T00:00:00Z"},
				{"runID": "run_123", "seq": 2, "type": "stderr", "stream": "stderr", "data": "warn\n", "createdAt": "2026-05-02T00:00:01Z"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123":
			_, _ = io.WriteString(w, `{"run":{"id":"run_123","state":"succeeded","eventCount":2}}`)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.attach(context.Background(), []string{"run_123", "--poll", "1ms"}); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "hello\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if stderr.String() != "warn\n" {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if eventCalls != 1 {
		t.Fatalf("eventCalls=%d, want 1", eventCalls)
	}
}

func TestAttachCommandStreamsOverControlWebSocket(t *testing.T) {
	controlCalls := 0
	eventCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			controlCalls++
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept control websocket: %v", err)
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var msg map[string]any
				if err := json.Unmarshal(data, &msg); err != nil {
					t.Errorf("control message JSON: %v", err)
					return
				}
				if msg["type"] == "subscribe_run" {
					if msg["runID"] != "run_123" {
						t.Errorf("runID=%v", msg["runID"])
					}
					_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"run_events","runID":"run_123","events":[{"runID":"run_123","seq":1,"type":"stdout","stream":"stdout","data":"hello ws\n","createdAt":"2026-05-02T00:00:00Z"}],"nextSeq":1}`))
				}
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123":
			_, _ = io.WriteString(w, `{"run":{"id":"run_123","state":"succeeded","eventCount":1}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123/events":
			eventCalls++
			_, _ = w.Write([]byte(`{"events":[]}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.attach(context.Background(), []string{"run_123", "--poll", "50ms"}); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "hello ws\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
	if controlCalls != 1 {
		t.Fatalf("controlCalls=%d, want 1", controlCalls)
	}
	if eventCalls != 0 {
		t.Fatalf("HTTP eventCalls=%d, want websocket attach to avoid polling events", eventCalls)
	}
}

func TestAttachCommandDrainsControlWebSocketBacklogPages(t *testing.T) {
	controlSubscribes := 0
	eventCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/control":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept control websocket: %v", err)
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var msg map[string]any
				if err := json.Unmarshal(data, &msg); err != nil {
					t.Errorf("control message JSON: %v", err)
					return
				}
				if msg["type"] != "subscribe_run" {
					continue
				}
				controlSubscribes++
				after := int(msg["after"].(float64))
				events := make([]map[string]any, 0, coordinatorControlRunEventLimit)
				start, end := after+1, after+coordinatorControlRunEventLimit
				if after >= coordinatorControlRunEventLimit {
					end = after + 1
				}
				for seq := start; seq <= end; seq++ {
					events = append(events, map[string]any{
						"runID":     "run_123",
						"seq":       seq,
						"type":      "stdout",
						"stream":    "stdout",
						"data":      fmt.Sprintf("line %03d\n", seq),
						"createdAt": "2026-05-02T00:00:00Z",
					})
				}
				if err := conn.Write(r.Context(), websocket.MessageText, mustJSON(t, map[string]any{
					"type":    "run_events",
					"runID":   "run_123",
					"events":  events,
					"nextSeq": events[len(events)-1]["seq"],
				})); err != nil {
					t.Errorf("write control events: %v", err)
					return
				}
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123":
			_, _ = io.WriteString(w, `{"run":{"id":"run_123","state":"succeeded","eventCount":101}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_123/events":
			eventCalls++
			_, _ = w.Write([]byte(`{"events":[]}`))
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")

	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.attach(context.Background(), []string{"run_123", "--poll", "50ms"}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(stdout.Bytes(), []byte("line 001\n")) || !bytes.Contains(stdout.Bytes(), []byte("line 101\n")) {
		t.Fatalf("stdout missing backlog boundary lines: %q", stdout.String())
	}
	if controlSubscribes < 2 {
		t.Fatalf("controlSubscribes=%d, want backlog page follow-up", controlSubscribes)
	}
	if eventCalls != 0 {
		t.Fatalf("HTTP eventCalls=%d, want websocket attach to avoid polling events", eventCalls)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestAttachCommandDrainsHTTPBacklogWithoutIdleWait(t *testing.T) {
	t.Run("with event count", func(t *testing.T) { testAttachHTTPBacklog(t, true) })
	t.Run("without event count", func(t *testing.T) { testAttachHTTPBacklog(t, false) })
}

func testAttachHTTPBacklog(t *testing.T, includeEventCount bool) {
	t.Helper()
	const last = coordinatorControlRunEventLimit + 1
	runResponse := `{"run":{"state":"succeeded"}}`
	if includeEventCount {
		runResponse = fmt.Sprintf(`{"run":{"state":"succeeded","eventCount":%d}}`, last)
	}
	var sampled atomic.Bool
	var want strings.Builder
	for seq := 1; seq <= last; seq++ {
		fmt.Fprintln(&want, seq)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/control":
			http.NotFound(w, r)
		case "/v1/runs/run_123":
			sampled.Store(true)
			_, _ = io.WriteString(w, runResponse)
		case "/v1/runs/run_123/events":
			if !sampled.Load() {
				t.Error("events requested before the run was sampled")
			}
			after := 0
			if value := r.URL.Query().Get("after"); value != "" {
				after, _ = strconv.Atoi(value)
			}
			if after != 0 && after != coordinatorControlRunEventLimit {
				t.Errorf("unexpected cursor %d", after)
				http.Error(w, "bad cursor", http.StatusBadRequest)
				return
			}
			var events []CoordinatorRunEvent
			for seq := after + 1; seq <= min(after+coordinatorControlRunEventLimit, last); seq++ {
				events = append(events, CoordinatorRunEvent{Seq: seq, Type: "stdout", Data: fmt.Sprintln(seq)})
			}
			_ = json.NewEncoder(w).Encode(CoordinatorRunEventsResponse{Events: events})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := app.attach(ctx, []string{"run_123", "--poll", "1h"}); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != want.String() {
		t.Fatalf("replayed %q", stdout.String())
	}
}

func TestAttachCommandRecoversMissingControlEvents(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pushAhead bool
		count     int
	}{
		{"disconnect", false, 13},
		{"live push ahead of replay", true, 13},
		{"coordinator without count", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/control":
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.CloseNow()
					if _, _, err := conn.Read(r.Context()); err != nil {
						t.Error(err)
						return
					}
					if err := conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"run_events","runID":"run_123","events":[{"seq":11,"type":"stdout","data":"a"}]}`)); err != nil {
						t.Error(err)
						return
					}
					_, data, err := conn.Read(r.Context())
					var ack struct {
						Type string
						Seq  int
					}
					if err != nil || json.Unmarshal(data, &ack) != nil || ack.Type != "ack" || ack.Seq != 11 {
						t.Errorf("ack=%q, err=%v", data, err)
						return
					}
					if tc.pushAhead {
						if err := conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"run_events","runID":"run_123","events":[{"seq":13,"type":"stdout","data":"c"}]}`)); err != nil {
							t.Error(err)
						}
					}
				case "/v1/runs/run_123":
					_ = json.NewEncoder(w).Encode(CoordinatorRunResponse{Run: CoordinatorRun{State: "succeeded", EventCount: tc.count}})
				case "/v1/runs/run_123/events":
					if after := r.URL.Query().Get("after"); after != "11" {
						t.Errorf("resume after=%q, want 11", after)
					}
					_, _ = io.WriteString(w, `{"events":[{"seq":11,"type":"stdout","data":"a"},{"seq":12,"type":"stdout","data":"b"},{"seq":13,"type":"stdout","data":"c"}]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := app.attach(ctx, []string{"run_123", "--after", "10", "--poll", "1h"}); err != nil {
				t.Fatal(err)
			}
			if stdout.String() != "abc" {
				t.Fatalf("stdout=%q, want abc", stdout.String())
			}
		})
	}
}

type shortAttachWriter struct{}

func (shortAttachWriter) Write(p []byte) (int, error) {
	return len(p) / 2, nil
}

func TestAttachReplayCommitsOnlyWrittenEvents(t *testing.T) {
	for _, stream := range []string{"stdout", "stderr", "command.finished"} {
		t.Run(stream, func(t *testing.T) {
			replay := attachReplay{after: 7, stdout: shortAttachWriter{}, stderr: shortAttachWriter{}}
			err := replay.writeEvents([]CoordinatorRunEvent{{Seq: 8, Type: stream, Data: "partial"}})
			if !errors.Is(err, io.ErrShortWrite) || replay.after != 7 {
				t.Fatalf("after=%d err=%v", replay.after, err)
			}
		})
	}
}

func TestEventsCommandPrintsCoordinatorSteps(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/leases/cbx_abcdef123456/events" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"events":[{"phase":"coordinator_step","at":"2026-01-01T00:00:00Z","source":"coordinator","step":"aws.image","durationMs":0,"count":2,"errors":1}]}`))
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	for _, jsonOutput := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		app := App{Stdout: &stdout, Stderr: &stderr}
		args := []string{"cbx_abcdef123456"}
		want := "step=aws.image durationMs=0 count=2 errors=1"
		if jsonOutput {
			args = append(args, "--json")
			want = `"durationMs":0`
		}
		if err := app.events(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(stdout.Bytes(), []byte(want)) {
			t.Fatalf("output=%s", stdout.String())
		}
	}
}

func TestLogsJSONPreservesStoragePressureEviction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/runs/run_evicted/logs":
			_, _ = w.Write([]byte("log evicted under storage pressure\n"))
		case "/v1/runs/run_evicted":
			_, _ = w.Write([]byte(`{"run":{"id":"run_evicted","state":"succeeded","logBytes":123,"logEvicted":"storage_pressure"}}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	if err := app.logs(context.Background(), []string{"run_evicted", "--json"}); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Run map[string]any `json:"run"`
		Log string         `json:"log"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Run["logEvicted"] != "storage_pressure" || result.Log != "log evicted under storage pressure\n" {
		t.Fatalf("eviction state missing: %s", stdout.String())
	}
}

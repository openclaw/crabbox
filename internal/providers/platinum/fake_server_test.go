package platinum

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

const (
	testAPIKey = "pt_test_not_a_real_key"
	testOrgID  = "org_test01"
)

type fakeCommandResult struct {
	stdout, stderr string
	exitCode       int
	signal         int
	timedOut       bool
	startStatus    int
}

type fakeSandbox struct {
	ID       string
	Name     string
	State    string
	Region   string
	OrgID    string
	Metadata map[string]any
	reads    int
}

type fakeProcess struct {
	sandboxID string
	req       processRequest
	result    fakeCommandResult
	killed    bool
}

type fakeUpload struct {
	sandboxID     string
	path          string
	size          int
	contentLength int64
}

type fakePlatinum struct {
	t      *testing.T
	server *httptest.Server

	mu            sync.Mutex
	orgID         string
	nextID        int
	sandboxes     map[string]*fakeSandbox
	processes     map[string]*fakeProcess
	created       []createSandboxRequest
	deleted       []string
	uploads       []fakeUpload
	killed        []string
	streams       int
	identities    int
	provisionGets int
	createState   string
	readyState    string
	dropStreams   int
	hangStreams   bool
	streamStarted chan string
	onCommand     func(source string, req processRequest) fakeCommandResult
	onCreate      func()
	createOutcome string
	// killStatus, when set, answers every process DELETE with this status (and killCode) instead of stopping it.
	killStatus int
	killCode   string
	// streamStatus, when set, answers the output stream of every process whose command contains streamMatch with
	// this status and streamCode.
	streamStatus int
	streamCode   string
	streamMatch  string
	failGets     int
}

func newFakePlatinum(t *testing.T) *fakePlatinum {
	t.Helper()
	f := &fakePlatinum{
		t:           t,
		orgID:       testOrgID,
		sandboxes:   map[string]*fakeSandbox{},
		processes:   map[string]*fakeProcess{},
		createState: "running",
		readyState:  "running",
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakePlatinum) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
		writeFakeError(w, http.StatusUnauthorized, "invalid api key", "unauthorized")
		return
	}
	if r.Header.Get("User-Agent") != platinumUserAgent {
		writeFakeError(w, http.StatusForbidden, "unexpected user agent", "forbidden")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/auth/me":
		f.mu.Lock()
		f.identities++
		org := f.orgID
		f.mu.Unlock()
		writeFakeJSON(w, http.StatusOK, map[string]any{"orgId": org, "role": "org"})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
		f.create(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes":
		f.list(w, r)
	case len(parts) == 3 && parts[0] == "v1" && parts[1] == "sandboxes":
		f.sandboxRoute(w, r, parts[2])
	case len(parts) == 4 && parts[3] == "files" && r.Method == http.MethodPut:
		f.upload(w, r, parts[2])
	case len(parts) == 4 && parts[3] == "processes" && r.Method == http.MethodPost:
		f.startProcess(w, r, parts[2])
	case len(parts) == 6 && parts[3] == "processes" && parts[5] == "stream":
		f.stream(w, r, parts[4])
	case len(parts) == 5 && parts[3] == "processes" && r.Method == http.MethodDelete:
		f.mu.Lock()
		if status, code := f.killStatus, f.killCode; status != 0 {
			f.mu.Unlock()
			writeFakeError(w, status, "process stop refused", code)
			return
		}
		if proc := f.processes[parts[4]]; proc != nil {
			proc.killed = true
		}
		f.killed = append(f.killed, parts[4])
		f.mu.Unlock()
		writeFakeJSON(w, http.StatusOK, map[string]any{"ok": true, "handle": parts[4]})
	default:
		writeFakeError(w, http.StatusNotFound, "no such route", "not_found")
	}
}

func (f *fakePlatinum) create(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("wait_for_state") != "running" {
		f.t.Errorf("create without wait_for_state=running: %s", r.URL.RawQuery)
	}
	var req createSandboxRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeError(w, http.StatusBadRequest, err.Error(), "invalid_body")
		return
	}
	if f.onCreate != nil {
		f.onCreate()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createOutcome == "rejected" {
		writeFakeError(w, http.StatusForbidden, "api key lacks sandbox access", "forbidden")
		return
	}
	f.nextID++
	id := fmt.Sprintf("sbx_TEST%022d", f.nextID)
	metadata := map[string]any{"agent": map[string]any{"ready": true}}
	for key, value := range req.Metadata {
		metadata[key] = value
	}
	f.sandboxes[id] = &fakeSandbox{ID: id, Name: req.Name, State: f.createState, Region: core.Blank(req.Region, "eu-west"), OrgID: f.orgID, Metadata: metadata}
	f.created = append(f.created, req)
	switch f.createOutcome {
	case "lost":
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	case "unavailable":
		writeFakeError(w, http.StatusServiceUnavailable, "upstream timed out", "unavailable")
		return
	}
	writeFakeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": req.Name, "state": f.createState, "region": "eu-west"})
}

func (f *fakePlatinum) list(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if r.URL.Query().Get("paginated") != "true" || limit <= 0 {
		writeFakeError(w, http.StatusBadRequest, "paginated list expected", "invalid_query")
		return
	}
	f.mu.Lock()
	ids := make([]string, 0, len(f.sandboxes))
	for id := range f.sandboxes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := []any{}
	for i := offset; i < len(ids) && i < offset+limit; i++ {
		rows = append(rows, f.sandboxes[ids[i]].row())
	}
	hasMore := offset+limit < len(ids)
	f.mu.Unlock()
	writeFakeJSON(w, http.StatusOK, map[string]any{"rows": rows, "total": len(ids), "has_more": hasMore, "limit": limit, "offset": offset})
}

func (f *fakePlatinum) sandboxRoute(w http.ResponseWriter, r *http.Request, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.sandboxes[id]
	if sb == nil {
		writeFakeError(w, http.StatusNotFound, "sandbox not found", platinumNotFoundCode)
		return
	}
	switch r.Method {
	case http.MethodGet:
		if f.failGets > 0 {
			f.failGets--
			writeFakeError(w, http.StatusServiceUnavailable, "temporarily unavailable", "unavailable")
			return
		}
		sb.reads++
		if sb.State == "provisioning" {
			f.provisionGets++
			sb.State = f.readyState
		}
		writeFakeJSON(w, http.StatusOK, sb.row())
	case http.MethodDelete:
		delete(f.sandboxes, id)
		f.deleted = append(f.deleted, id)
		writeFakeJSON(w, http.StatusOK, map[string]any{"id": id, "state": "stopping"})
	default:
		writeFakeError(w, http.StatusMethodNotAllowed, "method not allowed", "method_not_allowed")
	}
}

func (f *fakePlatinum) upload(w http.ResponseWriter, r *http.Request, id string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeFakeError(w, http.StatusBadRequest, err.Error(), "invalid_body")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sandboxes[id] == nil {
		writeFakeError(w, http.StatusNotFound, "sandbox not found", platinumNotFoundCode)
		return
	}
	if r.URL.Query().Get("resume") != "true" {
		f.t.Errorf("upload without resume=true: %s", r.URL.RawQuery)
	}
	f.uploads = append(f.uploads, fakeUpload{sandboxID: id, path: r.URL.Query().Get("path"), size: len(body), contentLength: r.ContentLength})
	writeFakeJSON(w, http.StatusOK, map[string]any{"ok": true, "size": len(body), "mode": "600"})
}

func (f *fakePlatinum) startProcess(w http.ResponseWriter, r *http.Request, id string) {
	var req processRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeError(w, http.StatusBadRequest, err.Error(), "invalid_body")
		return
	}
	if r.URL.Query().Get("resume") != "true" {
		f.t.Errorf("process start without resume=true: %s", r.URL.RawQuery)
	}
	source := ""
	if len(req.Cmd) == 5 && req.Cmd[0] == "/bin/sh" && req.Cmd[1] == "-c" && req.Cmd[2] == shellLauncher && req.Cmd[3] == "crabbox" {
		source = req.Cmd[4]
	} else {
		f.t.Errorf("unexpected process argv %#v", req.Cmd)
	}
	f.mu.Lock()
	onCommand := f.onCommand
	f.mu.Unlock()
	result := fakeCommandResult{}
	if onCommand != nil {
		result = onCommand(source, req)
	}
	if result.startStatus != 0 {
		writeFakeError(w, result.startStatus, "process limit reached", "rate_limited")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sandboxes[id] == nil {
		writeFakeError(w, http.StatusNotFound, "sandbox not found", platinumNotFoundCode)
		return
	}
	handle := fmt.Sprintf("p_%016d", len(f.processes)+1)
	f.processes[handle] = &fakeProcess{sandboxID: id, req: req, result: result}
	writeFakeJSON(w, http.StatusCreated, map[string]any{"handle": handle, "pid": 100 + len(f.processes), "pty": false})
}

func (f *fakePlatinum) stream(w http.ResponseWriter, r *http.Request, handle string) {
	query := r.URL.Query()
	if query.Get("encoding") != "base64" || query.Get("max_seconds") == "" {
		f.t.Errorf("stream query=%s", r.URL.RawQuery)
	}
	stdoutOffset, _ := strconv.Atoi(query.Get("stdout_offset"))
	stderrOffset, _ := strconv.Atoi(query.Get("stderr_offset"))
	f.mu.Lock()
	f.streams++
	proc := f.processes[handle]
	drop := f.dropStreams > 0
	if drop {
		f.dropStreams--
	}
	hang := f.hangStreams
	started := f.streamStarted
	streamStatus, streamCode := f.streamStatus, f.streamCode
	if proc == nil || len(proc.req.Cmd) == 0 || !strings.Contains(proc.req.Cmd[len(proc.req.Cmd)-1], f.streamMatch) {
		streamStatus = 0
	}
	f.mu.Unlock()
	if streamStatus != 0 {
		writeFakeError(w, streamStatus, "process output unavailable", streamCode)
		return
	}
	if proc == nil {
		writeFakeError(w, http.StatusNotFound, "no such process in this sandbox", platinumProcessMissing)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if hang {
		if started != nil {
			started <- handle
		}
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
		return
	}
	id := 0
	writeFrame := func(event string, payload map[string]any) {
		id++
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\nid: %d\n\n", event, data, id)
		if flusher != nil {
			flusher.Flush()
		}
	}
	out, errOut := []byte(proc.result.stdout), []byte(proc.result.stderr)
	if drop {
		half := len(out) / 2
		if stdoutOffset < half {
			writeFrame("stdout", map[string]any{"type": "stdout", "data": base64.StdEncoding.EncodeToString(out[stdoutOffset:half]), "encoding": "base64", "offset": half})
		}
		return
	}
	if stdoutOffset < len(out) {
		writeFrame("stdout", map[string]any{"type": "stdout", "data": base64.StdEncoding.EncodeToString(out[stdoutOffset:]), "encoding": "base64", "offset": len(out)})
	}
	if stderrOffset < len(errOut) {
		writeFrame("stderr", map[string]any{"type": "stderr", "data": base64.StdEncoding.EncodeToString(errOut[stderrOffset:]), "encoding": "base64", "offset": len(errOut)})
	}
	exitFrame := map[string]any{"type": "exit", "exit_code": proc.result.exitCode, "timed_out": proc.result.timedOut, "stdout_offset": len(out), "stderr_offset": len(errOut)}
	if proc.result.signal != 0 {
		exitFrame["signal"] = proc.result.signal
	}
	writeFrame("exit", exitFrame)
}

func (sb *fakeSandbox) row() map[string]any {
	var name any
	if sb.Name != "" {
		name = sb.Name
	}
	return map[string]any{
		"id": sb.ID, "name": name, "state": sb.State, "region": sb.Region, "orgId": sb.OrgID,
		"metadata": sb.Metadata, "cpu": 1, "ramMb": 512, "createdAt": time.Unix(1797975000, 0).UTC().Format(time.RFC3339),
	}
}

func (f *fakePlatinum) sandbox(id string) *fakeSandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sandboxes[id]
}

func (f *fakePlatinum) processRequests() []processRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	handles := make([]string, 0, len(f.processes))
	for handle := range f.processes {
		handles = append(handles, handle)
	}
	sort.Strings(handles)
	out := make([]processRequest, 0, len(handles))
	for _, handle := range handles {
		out = append(out, f.processes[handle].req)
	}
	return out
}

func writeFakeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeFakeError(w http.ResponseWriter, status int, message, code string) {
	writeFakeJSON(w, status, map[string]any{"error": message, "code": code})
}

func newTestBackend(t *testing.T, fake *fakePlatinum) *backend {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CRABBOX_PLATINUM_API_KEY", "")
	t.Setenv("PLATINUM_API_KEY", testAPIKey)
	t.Setenv("CRABBOX_ENV_ALLOW", "")
	cfg := testConfig()
	cfg.Platinum.BaseURL = fake.server.URL
	cfg.IdleTimeout = time.Minute
	cfg.TTL = 30 * time.Minute
	rt := core.Runtime{Stdout: io.Discard, Stderr: io.Discard, HTTP: fake.server.Client()}
	b := NewPlatinumBackend((Provider{}).Spec(), cfg, rt).(*backend)
	b.readyIntervalOverride = time.Millisecond
	b.cleanupTimeoutOverride = 5 * time.Second
	return b
}

func testConfig() core.Config {
	cfg := core.Config{}
	cfg.Provider = providerName
	cfg.Platinum.BaseURL = defaultBaseURL
	cfg.Platinum.Template = core.PlatinumConfigDefaultTemplate
	cfg.Platinum.Workdir = defaultWorkdir
	return cfg
}

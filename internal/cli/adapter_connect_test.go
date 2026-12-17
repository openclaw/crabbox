package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

const adapterRelayTestDeadlineMS int64 = 4_102_444_800_000

func TestAdapterRelayForwardsOnlyAllowedLocalRequestData(t *testing.T) {
	body := " {\n  \"id\": \"fleet-a-is-101\"\n}\n"
	var gotMethod, gotPath, gotBody, gotAuthorization, gotIdempotency, gotCookie, gotAccess string
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.RequestURI()
		data, _ := io.ReadAll(r.Body)
		gotBody = string(data)
		gotAuthorization = r.Header.Get("Authorization")
		gotIdempotency = r.Header.Get("Idempotency-Key")
		gotCookie = r.Header.Get("Cookie")
		gotAccess = r.Header.Get("CF-Access-Client-Secret")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "{\"id\":\"fleet-a-is-101\",\"status\":\"provisioning\"}\n")
	}))
	defer local.Close()

	relay := adapterRelay{
		localBaseURL:   local.URL,
		loadLocalToken: func() (string, error) { return "local-secret", nil },
		client:         local.Client(),
	}
	response := relay.handle(context.Background(), adapterRelayRequest{
		Type:       "request",
		ID:         "req-1",
		Method:     http.MethodPost,
		Path:       "/v1/workspaces",
		DeadlineMS: adapterRelayTestDeadlineMS,
		Headers: map[string]string{
			"Authorization":           "Bearer remote-secret",
			"Cookie":                  "session=remote-secret",
			"CF-Access-Client-Secret": "remote-access-secret",
			"Content-Type":            "application/json",
			"Idempotency-Key":         "fleet-a-is-101",
		},
		Body: &body,
	})

	if gotMethod != http.MethodPost || gotPath != "/v1/workspaces" || gotBody != body {
		t.Fatalf("local request method=%q path=%q body=%q", gotMethod, gotPath, gotBody)
	}
	if gotAuthorization != "Bearer local-secret" || gotIdempotency != "fleet-a-is-101" {
		t.Fatalf("local auth=%q idempotency=%q", gotAuthorization, gotIdempotency)
	}
	if gotCookie != "" || gotAccess != "" {
		t.Fatalf("remote credentials reached local adapter cookie=%q access=%q", gotCookie, gotAccess)
	}
	if response.Type != "response" || response.ID != "req-1" || response.Status != http.StatusAccepted {
		t.Fatalf("response=%#v", response)
	}
	if response.Headers["content-type"] != "application/json; charset=utf-8" || response.Body != "{\"id\":\"fleet-a-is-101\",\"status\":\"provisioning\"}\n" {
		t.Fatalf("response headers=%v body=%q", response.Headers, response.Body)
	}
}

func TestAdapterRelayRouteAllowlist(t *testing.T) {
	for _, test := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodPost, "/v1/workspaces", true},
		{http.MethodGet, "/v1/workspaces/fleet-a-is-101", true},
		{http.MethodDelete, "/v1/workspaces/fleet-a-is-101", true},
		{http.MethodPost, "/v1/workspaces/fleet-a-is-101/connections/desktop", true},
		{http.MethodPost, "/v1/workspaces/fleet-a-is-101/connections/native-vnc", true},
		{http.MethodGet, "/healthz", false},
		{http.MethodPut, "/v1/workspaces/fleet-a-is-101", false},
		{http.MethodPost, "/v1/workspaces/fleet-a-is-101/reboot", false},
		{http.MethodGet, "/v1/workspaces/fleet-a-is-101?full=1", false},
		{http.MethodGet, "/v1/workspaces/fleet-a-is-101%2Fother", false},
		{http.MethodDelete, "/v1/workspaces/../other", false},
	} {
		if got := adapterRelayRouteAllowed(test.method, test.path); got != test.want {
			t.Errorf("route %s %s allowed=%v want=%v", test.method, test.path, got, test.want)
		}
		if canonical, ok := adapterRelayCanonicalPath(test.method, test.path); ok && canonical != test.path {
			t.Errorf("route %s %s canonical=%q", test.method, test.path, canonical)
		}
	}
}

func TestAdapterRelayRejectsBodiesAndResponsesOver64KiB(t *testing.T) {
	var calls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, strings.Repeat("x", adapterRelayMaxBodyBytes+1))
	}))
	defer local.Close()
	relay := adapterRelay{
		localBaseURL:   local.URL,
		loadLocalToken: func() (string, error) { return "local-secret", nil },
		client:         local.Client(),
	}

	tooLarge := strings.Repeat("x", adapterRelayMaxBodyBytes+1)
	response := relay.handle(context.Background(), adapterRelayRequest{
		Type: "request", ID: "req-large", Method: http.MethodPost, Path: "/v1/workspaces", DeadlineMS: adapterRelayTestDeadlineMS, Body: &tooLarge,
	})
	if response.Status != http.StatusBadRequest || calls.Load() != 0 || !strings.Contains(response.Body, "body exceeds 64 KiB") {
		t.Fatalf("oversized request response=%#v calls=%d", response, calls.Load())
	}

	response = relay.handle(context.Background(), adapterRelayRequest{
		Type: "request", ID: "req-response-large", Method: http.MethodGet, Path: "/v1/workspaces/fleet-a-is-101", DeadlineMS: adapterRelayTestDeadlineMS,
	})
	if response.Status != http.StatusBadGateway || calls.Load() != 1 || !strings.Contains(response.Body, "response exceeds 64 KiB") {
		t.Fatalf("oversized local response=%#v calls=%d", response, calls.Load())
	}
}

func TestAdapterRelayRejectsExpiredRequestBeforeLocalDispatch(t *testing.T) {
	var calls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer local.Close()
	relay := adapterRelay{
		localBaseURL:   local.URL,
		loadLocalToken: func() (string, error) { return "local-secret", nil },
		client:         local.Client(),
	}
	request := adapterRelayRequest{
		Type: "request", ID: "request-expired", Method: http.MethodPost, Path: "/v1/workspaces", DeadlineMS: time.Now().Add(-time.Second).UnixMilli(),
	}
	response := relay.handle(context.Background(), request)
	if response.Status != http.StatusGatewayTimeout || calls.Load() != 0 || !strings.Contains(response.Body, "adapter_timeout") {
		t.Fatalf("expired response=%#v calls=%d", response, calls.Load())
	}
	request.ID = "request-missing-deadline"
	request.DeadlineMS = 0
	if err := validateAdapterRelayRequest(request); err == nil || !strings.Contains(err.Error(), "deadlineMs") {
		t.Fatalf("missing deadline validation error=%v", err)
	}
}

func TestAdapterRelayUsesEarlierCoordinatorDeadlineForLocalRequest(t *testing.T) {
	deadlineMS := time.Now().Add(2 * time.Second).UnixMilli()
	var gotDeadline time.Time
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var ok bool
		gotDeadline, ok = request.Context().Deadline()
		if !ok {
			t.Fatal("local adapter request has no deadline")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Request:    request,
		}, nil
	})}
	relay := adapterRelay{
		localBaseURL:   "http://adapter.local",
		loadLocalToken: func() (string, error) { return "local-secret", nil },
		client:         client,
	}
	response := relay.handle(context.Background(), adapterRelayRequest{
		Type: "request", ID: "request-deadline", Method: http.MethodGet, Path: "/v1/workspaces/fleet-a-is-101", DeadlineMS: deadlineMS,
	})
	if response.Status != http.StatusOK {
		t.Fatalf("response=%#v", response)
	}
	if gotDeadline.UnixMilli() != deadlineMS {
		t.Fatalf("local deadline=%s want Unix ms %d", gotDeadline, deadlineMS)
	}
}

func TestAdapterRelayRejectsRemoteBodyOnDelete(t *testing.T) {
	body := `{}`
	err := validateAdapterRelayRequest(adapterRelayRequest{
		Type: "request", ID: "req-delete", Method: http.MethodDelete, Path: "/v1/workspaces/fleet-a-is-101", DeadlineMS: adapterRelayTestDeadlineMS, Body: &body,
	})
	if err == nil || !strings.Contains(err.Error(), "body is not allowed") {
		t.Fatalf("delete body validation error=%v", err)
	}
	empty := ""
	if err := validateAdapterRelayRequest(adapterRelayRequest{
		Type: "request", ID: "req-delete-empty", Method: http.MethodDelete, Path: "/v1/workspaces/fleet-a-is-101", DeadlineMS: adapterRelayTestDeadlineMS, Body: &empty,
	}); err != nil {
		t.Fatalf("explicit empty delete body rejected: %v", err)
	}
}

func TestAdapterRelayReloadsLocalTokenForEveryRequest(t *testing.T) {
	token := "first-token"
	var authorizations []string
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{}`)
	}))
	defer local.Close()
	relay := adapterRelay{
		localBaseURL:   local.URL,
		loadLocalToken: func() (string, error) { return token, nil },
		client:         local.Client(),
	}
	request := adapterRelayRequest{Type: "request", ID: "request-1", Method: http.MethodGet, Path: "/v1/workspaces/fleet-a-is-101", DeadlineMS: adapterRelayTestDeadlineMS}
	if response := relay.handle(context.Background(), request); response.Status != http.StatusOK {
		t.Fatalf("first response=%#v", response)
	}
	token = "rotated-token"
	request.ID = "request-2"
	if response := relay.handle(context.Background(), request); response.Status != http.StatusOK {
		t.Fatalf("second response=%#v", response)
	}
	want := []string{"Bearer first-token", "Bearer rotated-token"}
	if len(authorizations) != len(want) || authorizations[0] != want[0] || authorizations[1] != want[1] {
		t.Fatalf("authorizations=%v want=%v", authorizations, want)
	}
}

func TestAdapterRelayDoesNotCallLocalServiceWhenTokenReloadFails(t *testing.T) {
	var calls atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer local.Close()
	relay := adapterRelay{
		localBaseURL:   local.URL,
		loadLocalToken: func() (string, error) { return "", errors.New("token rotated badly") },
		client:         local.Client(),
	}
	response := relay.handle(context.Background(), adapterRelayRequest{
		Type: "request", ID: "request-1", Method: http.MethodGet, Path: "/v1/workspaces/fleet-a-is-101", DeadlineMS: adapterRelayTestDeadlineMS,
	})
	if response.Status != http.StatusBadGateway || calls.Load() != 0 || !strings.Contains(response.Body, "adapter_auth_unavailable") {
		t.Fatalf("response=%#v calls=%d", response, calls.Load())
	}
}

func TestAdapterRelayDesktopTimeoutCoversConnectionSetup(t *testing.T) {
	desktop := adapterRelayRequest{Method: http.MethodPost, Path: "/v1/workspaces/fleet-a-is-101/connections/desktop"}
	if got := adapterRelayTimeoutForRequest(desktop, 11*time.Minute); got != 11*time.Minute {
		t.Fatalf("desktop timeout=%s", got)
	}
	nativeVNC := adapterRelayRequest{Method: http.MethodPost, Path: "/v1/workspaces/fleet-a-is-101/connections/native-vnc"}
	if got := adapterRelayTimeoutForRequest(nativeVNC, 11*time.Minute); got != 11*time.Minute {
		t.Fatalf("native VNC timeout=%s", got)
	}
	ordinary := adapterRelayRequest{Method: http.MethodGet, Path: "/v1/workspaces/fleet-a-is-101"}
	if got := adapterRelayTimeoutForRequest(ordinary, 11*time.Minute); got != 9*time.Second {
		t.Fatalf("ordinary timeout=%s", got)
	}
}

func TestConfiguredAdapterCoordinatorClientAcceptsTokenCommand(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRABBOX_COORDINATOR", "https://coordinator.example")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "")
	t.Setenv("CRABBOX_COORDINATOR_TOKEN_COMMAND", `["token-helper","--scope","adapter"]`)
	coord, err := configuredAdapterCoordinatorClient()
	if err != nil {
		t.Fatalf("token-command coordinator rejected: %v", err)
	}
	if coord == nil || strings.Join(coord.TokenCommand, " ") != "token-helper --scope adapter" {
		t.Fatalf("coordinator=%#v", coord)
	}
}

func TestAdapterRelayServesDeleteWhileDesktopRequestIsInFlight(t *testing.T) {
	t.Run("default", func(t *testing.T) { testRelayDuringDelete(t, false) })
	if adapterConnectHostSupported() == nil {
		t.Run("stalled-snapshot", func(t *testing.T) { testRelayDuringDelete(t, true) })
	}
}

func testRelayDuringDelete(t *testing.T, metrics bool) {
	t.Setenv("CRABBOX_ADAPTER_METRICS_FILE", "")
	if metrics {
		file := t.TempDir() + "/metrics.json"
		if err := os.WriteFile(file, []byte(`{"observedAt":`+strconv.FormatInt(time.Now().Unix(), 10)+`,"capacity":{"workers":8,"fresh":7,"paused":1,"slots":16,"assigned":3,"cores":256,"memoryBytes":1234}}`), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CRABBOX_ADAPTER_METRICS_FILE", file)
	}
	posting := make(chan string, 1)
	done := make(chan struct{})
	defer close(done)
	desktopStarted := make(chan struct{})
	releaseDesktop := make(chan struct{})
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/connections/desktop"):
			close(desktopStarted)
			<-releaseDesktop
			_, _ = io.WriteString(w, `{"url":"https://desktop.example"}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"stopping"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer local.Close()

	serverErr := make(chan error, 1)
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/adapters/mac-lab/snapshot":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer coordinator-token" {
				t.Error("invalid snapshot request")
			}
			_, _ = io.Copy(io.Discard, r.Body)
			posting <- r.Header.Get("X-Crabbox-Pool-Generation")
			select {
			case <-r.Context().Done():
			case <-done:
			case <-time.After(6 * time.Second):
			}
		case "/v1/adapters/mac-lab/ticket":
			_, _ = io.WriteString(w, `{"ticket":"adapter-ticket"}`)
		case "/v1/adapters/mac-lab/agent":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				serverErr <- err
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "test complete")
			release := func() {
				select {
				case <-releaseDesktop:
				default:
					close(releaseDesktop)
				}
			}
			defer release()
			if metrics {
				select {
				case generation := <-posting:
					if len(generation) != 32 || generation != r.Header.Get("X-Crabbox-Pool-Generation") {
						serverErr <- errors.New("snapshot generation mismatch")
						return
					}
				case <-time.After(2 * time.Second):
					serverErr <- errors.New("missing parallel snapshot")
					return
				}
			}
			requests := []string{
				`{"type":"request","id":"desktop","method":"POST","path":"/v1/workspaces/fleet-a-is-101/connections/desktop","deadlineMs":4102444800000}`,
				`{"type":"request","id":"delete","method":"DELETE","path":"/v1/workspaces/fleet-a-is-101","deadlineMs":4102444800000}`,
			}
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(requests[0])); err != nil {
				serverErr <- err
				return
			}
			select {
			case <-desktopStarted:
			case <-r.Context().Done():
				serverErr <- r.Context().Err()
				return
			}
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(requests[1])); err != nil {
				serverErr <- err
				return
			}
			_, data, err := conn.Read(r.Context())
			if err != nil {
				serverErr <- err
				return
			}
			var first adapterRelayResponse
			if err := json.Unmarshal(data, &first); err != nil {
				serverErr <- err
				return
			}
			if first.ID != "delete" || first.Status != http.StatusAccepted {
				serverErr <- errors.New("delete was blocked behind desktop setup")
				return
			}
			release()
			_, data, err = conn.Read(r.Context())
			if err != nil {
				serverErr <- err
				return
			}
			var second adapterRelayResponse
			if err := json.Unmarshal(data, &second); err != nil {
				serverErr <- err
				return
			}
			if second.ID != "desktop" || second.Status != http.StatusOK {
				serverErr <- errors.New("desktop response missing after cancellation request")
				return
			}
			serverErr <- nil
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordinator.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := connectAdapterRelay(ctx, &CoordinatorClient{
		BaseURL: coordinator.URL,
		Token:   "coordinator-token",
		Client:  coordinator.Client(),
	}, "mac-lab", local.URL, "/test/adapter.sock", func() (string, error) {
		return "local-token", nil
	}, local.Client(), 150*time.Second, io.Discard)
	var closeError websocket.CloseError
	if err == nil || !errors.As(err, &closeError) || closeError.Code != websocket.StatusNormalClosure {
		t.Fatalf("relay close error=%v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestConnectAdapterRelayUsesTicketHeaderAndRelaysResponse(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/workspaces/fleet-a-is-101" {
			t.Errorf("local request=%s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer local-token" {
			t.Errorf("local authorization=%q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"fleet-a-is-101","status":"ready"}`)
	}))
	defer local.Close()

	result := make(chan adapterRelayResponse, 1)
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/adapters/mac-lab/ticket":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer coordinator-token" {
				t.Errorf("ticket request method=%s auth=%q", r.Method, r.Header.Get("Authorization"))
			}
			if r.Header.Get("CF-Access-Client-Id") != "access-client" || r.Header.Get("CF-Access-Client-Secret") != "access-secret" || r.Header.Get("cf-access-token") != "access-token" {
				t.Errorf("ticket request missing Access credentials: %#v", r.Header)
			}
			var ticketRequest struct {
				DesktopTimeoutMS int64 `json:"desktopTimeoutMs"`
			}
			if err := json.NewDecoder(r.Body).Decode(&ticketRequest); err != nil {
				t.Errorf("decode ticket request: %v", err)
			} else if ticketRequest.DesktopTimeoutMS != 155_000 {
				t.Errorf("ticket desktop timeout=%d want=155000", ticketRequest.DesktopTimeoutMS)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ticket":"adapter-ticket","adapterID":"mac-lab"}`)
		case "/v1/adapters/mac-lab/agent":
			if got := r.Header.Get("Authorization"); got != "Bearer adapter-ticket" {
				t.Errorf("agent authorization=%q", got)
			}
			if r.Header.Get("CF-Access-Client-Id") != "access-client" || r.Header.Get("CF-Access-Client-Secret") != "access-secret" || r.Header.Get("cf-access-token") != "access-token" {
				t.Errorf("agent handshake missing Access credentials: %#v", r.Header)
			}
			if r.URL.RawQuery != "" {
				t.Errorf("agent ticket leaked into query: %q", r.URL.RawQuery)
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept adapter websocket: %v", err)
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "test complete")
			request := `{"type":"request","id":"request-1","method":"GET","path":"/v1/workspaces/fleet-a-is-101","deadlineMs":4102444800000,"headers":{"authorization":"Bearer remote-token"}}`
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(request)); err != nil {
				t.Errorf("write adapter request: %v", err)
				return
			}
			_, data, err := conn.Read(r.Context())
			if err != nil {
				t.Errorf("read adapter response: %v", err)
				return
			}
			var response adapterRelayResponse
			if err := json.Unmarshal(data, &response); err != nil {
				t.Errorf("decode adapter response: %v", err)
				return
			}
			result <- response
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordinator.Close()

	baseCoordinatorClient := coordinator.Client()
	coordinatorTarget := coordinator.URL
	displayCoordinatorURL := strings.Replace(coordinator.URL, "http://", "http://status-user:status-password@", 1) + "/broker?token=query-secret#fragment-secret"
	var coordinatorRequests atomic.Int32
	coordinatorClient := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		coordinatorRequests.Add(1)
		rewritten := request.Clone(request.Context())
		target := *request.URL
		target.Scheme = "http"
		target.Host = strings.TrimPrefix(coordinatorTarget, "http://")
		target.User = nil
		target.RawQuery = ""
		target.Fragment = ""
		switch request.Method {
		case http.MethodPost:
			target.Path = "/v1/adapters/mac-lab/ticket"
		case http.MethodGet:
			target.Path = "/v1/adapters/mac-lab/agent"
		default:
			t.Fatalf("unexpected coordinator request method=%s", request.Method)
		}
		rewritten.URL = &target
		rewritten.Host = ""
		return baseCoordinatorClient.Transport.RoundTrip(rewritten)
	})}
	coord := &CoordinatorClient{
		BaseURL: displayCoordinatorURL,
		Token:   "coordinator-token",
		Client:  coordinatorClient,
		Access:  AccessConfig{ClientID: "access-client", ClientSecret: "access-secret", Token: "access-token"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var status bytes.Buffer
	err := connectAdapterRelay(
		ctx,
		coord,
		"mac-lab",
		local.URL,
		"/test/adapter.sock",
		func() (string, error) { return "local-token", nil },
		local.Client(),
		150*time.Second,
		&status,
	)
	var closeError websocket.CloseError
	if err == nil || !errors.As(err, &closeError) || closeError.Code != websocket.StatusNormalClosure {
		t.Fatalf("relay close error=%v", err)
	}
	select {
	case response := <-result:
		if response.Type != "response" || response.ID != "request-1" || response.Status != http.StatusOK || response.Body != `{"id":"fleet-a-is-101","status":"ready"}` {
			t.Fatalf("relayed response=%#v", response)
		}
	case <-time.After(time.Second):
		t.Fatal("coordinator did not receive adapter response")
	}
	if got := coordinatorRequests.Load(); got != 2 {
		t.Fatalf("configured coordinator transport requests=%d want ticket+websocket", got)
	}
	statusText := status.String()
	if want := "coordinator=" + redactedConfigURL(displayCoordinatorURL); !strings.Contains(statusText, want) {
		t.Fatalf("relay status=%q want %q", statusText, want)
	}
	for _, secret := range []string{"status-user", "status-password", "query-secret", "fragment-secret"} {
		if strings.Contains(statusText, secret) {
			t.Fatalf("relay status leaked %q: %q", secret, statusText)
		}
	}
}

func TestConnectAdapterRelayBoundsTicketAcquisition(t *testing.T) {
	var deadline time.Time
	coord := &CoordinatorClient{
		BaseURL: "https://coordinator.example",
		Token:   "coordinator-token",
		Client: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var ok bool
			deadline, ok = request.Context().Deadline()
			if !ok {
				t.Fatal("ticket request did not carry the relay handshake deadline")
			}
			return nil, errors.New("stop after deadline inspection")
		})},
	}
	started := time.Now()
	err := connectAdapterRelay(
		context.Background(), coord, "mac-lab", "http://127.0.0.1", "/test/adapter.sock",
		func() (string, error) { return "local-token", nil }, http.DefaultClient, 150*time.Second, io.Discard,
	)
	if err == nil || !strings.Contains(err.Error(), "create adapter ticket") {
		t.Fatalf("relay ticket error=%v", err)
	}
	remaining := deadline.Sub(started)
	if remaining <= 0 || remaining > adapterRelayHandshakeTimeout+time.Second {
		t.Fatalf("ticket deadline remaining=%s handshake timeout=%s", remaining, adapterRelayHandshakeTimeout)
	}
}

func TestAdapterRelayLoopStopsCleanlyWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := runAdapterRelayLoop(ctx, io.Discard, func(context.Context) error {
		calls++
		cancel()
		return errors.New("disconnected")
	})
	if err != nil || calls != 1 {
		t.Fatalf("loop error=%v calls=%d", err, calls)
	}
}

func TestAdapterRelayBackoffIsBounded(t *testing.T) {
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for attempt, expected := range want {
		if got := adapterRelayBackoff(attempt); got != expected {
			t.Errorf("attempt=%d delay=%s want=%s", attempt, got, expected)
		}
	}
}

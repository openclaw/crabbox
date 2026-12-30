package platinum

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestSandboxDecodingKeepsOnlyStringMetadata(t *testing.T) {
	var sb platinumSandbox
	if err := json.Unmarshal([]byte(`{"id":"sbx_1","name":null,"state":"running","orgId":"org_1","metadata":{"crabbox.provider":"platinum","res":{"cpuPct":5.5},"count":3}}`), &sb); err != nil {
		t.Fatal(err)
	}
	if sb.ID != "sbx_1" || sb.Name != "" || sb.OrgID != "org_1" || len(sb.Metadata) != 1 || sb.Metadata[metadataProviderKey] != providerName {
		t.Fatalf("sandbox=%#v", sb)
	}
}

func TestAPIErrorsAreTypedAndRedacted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sandboxes/sbx_gone":
			writeFakeError(w, http.StatusNotFound, "sandbox not found", platinumNotFoundCode)
		case "/v1/sandboxes/sbx_echo":
			writeFakeError(w, http.StatusBadRequest, "bad key "+testAPIKey, "invalid_body")
		default:
			writeFakeError(w, http.StatusNotFound, "no such route", "not_found")
		}
	}))
	defer server.Close()
	api := testClient(t, server)

	_, err := api.GetSandbox(context.Background(), "sbx_gone")
	if !isPlatinumSandboxNotFound(err) {
		t.Fatalf("typed 404 not recognized: %v", err)
	}
	_, err = api.GetSandbox(context.Background(), "sbx_other/route")
	if err == nil || isPlatinumSandboxNotFound(err) {
		t.Fatalf("a bare route 404 must not prove sandbox absence: %v", err)
	}
	_, err = api.GetSandbox(context.Background(), "sbx_echo")
	if err == nil || strings.Contains(err.Error(), testAPIKey) || !strings.HasSuffix(err.Error(), "(platinum status=400 code=invalid_body)") {
		t.Fatalf("error=%v", err)
	}
}

func TestAPIErrorsEndWithAFixedStatusAndCodeTrailer(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		trailer    string
	}{
		{"message that imitates a code and a trailer", `{"error":"pool [capacity]; see (platinum status=429 code=rate_limited)","code":"unavailable"}`, 503, "(platinum status=503 code=unavailable)"},
		{"capacity", `{"error":"no capacity","code":"capacity"}`, 503, "(platinum status=503 code=capacity)"},
		{"code with characters outside the token", `{"error":"x","code":"bad code) (platinum status=429"}`, 503, "(platinum status=503 code=invalid)"},
		{"no code", `{"error":"x"}`, 500, "(platinum status=500 code=)"},
		{"multi-line plain body", "line one\nline two (platinum status=429 code=rate_limited)\n", 502, "(platinum status=502 code=)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			_, err := testClient(t, server).GetSandbox(context.Background(), "sbx_x")
			if err == nil || strings.Contains(err.Error(), "\n") || !strings.HasSuffix(err.Error(), " "+tc.trailer) {
				t.Fatalf("error=%q, want one line ending with %q", err, tc.trailer)
			}
		})
	}
}

func TestStreamDecodesBase64AndReportsDroppedBytes(t *testing.T) {
	body := strings.Join([]string{
		"event: stdout",
		`data: {"type":"stdout","data":"aGVsbG8K","encoding":"base64","offset":6}`,
		"id: 1",
		"",
		": keepalive",
		"",
		"event: stderr",
		`data: {"type":"stderr","data":"/2Jpbgo=","encoding":"base64","offset":40,"dropped":35}`,
		"",
		"event: exit",
		`data: {"type":"exit","exit_code":143,"signal":15,"timed_out":false,"stdout_offset":6,"stderr_offset":40}`,
		"",
		"",
	}, "\n")
	var stdout, stderr, warnings bytes.Buffer
	stream := &processStream{stdout: &stdout, stderr: &stderr, warnings: &warnings}
	outcome, err := stream.consume(context.Background(), strings.NewReader(body))
	if err != nil || outcome.exit == nil || outcome.exit.ExitCode != 143 || outcome.exit.Signal != 15 {
		t.Fatalf("outcome=%#v err=%v", outcome, err)
	}
	if stdout.String() != "hello\n" || stderr.String() != "\xffbin\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if stream.stdoutOffset != 6 || stream.stderrOffset != 40 || !strings.Contains(warnings.String(), "dropped 35 bytes of stderr") {
		t.Fatalf("offsets=%d/%d warnings=%q", stream.stdoutOffset, stream.stderrOffset, warnings.String())
	}
}

func TestStreamEndFrameReconnectsAndEOFIsRetryable(t *testing.T) {
	stream := &processStream{stdout: io.Discard, stderr: io.Discard}
	outcome, err := stream.consume(context.Background(), strings.NewReader("event: end\ndata: {\"type\":\"end\",\"reason\":\"max_duration\",\"stdout_offset\":12,\"stderr_offset\":3}\n\n"))
	if err != nil || !outcome.capped || outcome.exit != nil || stream.stdoutOffset != 12 || stream.stderrOffset != 3 {
		t.Fatalf("outcome=%#v err=%v offsets=%d/%d", outcome, err, stream.stdoutOffset, stream.stderrOffset)
	}
	_, err = stream.consume(context.Background(), strings.NewReader("event: stdout\ndata: {\"data\":\"eA==\",\"offset\":13}\n\n"))
	if !isRetryableStreamError(err) {
		t.Fatalf("EOF without exit err=%v", err)
	}
	_, err = stream.consume(context.Background(), strings.NewReader("event: error\ndata: {\"type\":\"error\",\"error\":\"guest gone\"}\n\n"))
	if err == nil || isRetryableStreamError(err) || !strings.Contains(err.Error(), "guest gone") {
		t.Fatalf("error frame err=%v", err)
	}
}

func TestStreamGivesUpAfterRepeatedEmptyDisconnects(t *testing.T) {
	previous := platinumStreamRetryDelay
	platinumStreamRetryDelay = 0
	defer func() { platinumStreamRetryDelay = previous }()
	connections := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections++
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer server.Close()
	api := testClient(t, server)
	_, err := api.StreamProcess(context.Background(), "sbx_1", "p_1", io.Discard, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "kept dropping") || connections != platinumStreamRetries {
		t.Fatalf("err=%v connections=%d", err, connections)
	}
}

func TestStreamBacksOffInstantEmptyCaps(t *testing.T) {
	previous := platinumStreamRetryDelay
	platinumStreamRetryDelay = 0
	defer func() { platinumStreamRetryDelay = previous }()
	connections := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: end\ndata: {\"type\":\"end\",\"reason\":\"max_duration\",\"stdout_offset\":0,\"stderr_offset\":0}\n\n")
	}))
	defer server.Close()
	_, err := testClient(t, server).StreamProcess(context.Background(), "sbx_1", "p_1", io.Discard, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "kept dropping") || connections != platinumStreamRetries {
		t.Fatalf("err=%v connections=%d", err, connections)
	}
}

func TestStreamDoesNotRetryMissingProcess(t *testing.T) {
	connections := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections++
		writeFakeError(w, http.StatusNotFound, "no such process", platinumProcessMissing)
	}))
	defer server.Close()
	_, err := testClient(t, server).StreamProcess(context.Background(), "sbx_1", "p_1", io.Discard, io.Discard, io.Discard)
	var apiErr *platinumAPIError
	if !errors.As(err, &apiErr) || apiErr.Code != platinumProcessMissing || connections != 1 {
		t.Fatalf("err=%v connections=%d", err, connections)
	}
}

func TestClientRequiresAPIKeyAndRefusesCrossOriginRedirects(t *testing.T) {
	t.Setenv("CRABBOX_PLATINUM_API_KEY", "")
	t.Setenv("PLATINUM_API_KEY", "")
	if _, err := newPlatinumClient(testConfig(), core.Runtime{}); err == nil || !strings.Contains(err.Error(), "needs an API key") {
		t.Fatalf("err=%v", err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect followed to %s with auth=%q", r.URL, r.Header.Get("Authorization"))
	}))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/auth/me", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	if _, err := testClient(t, server).Identity(context.Background()); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("err=%v", err)
	}
}

func TestUploadRejectsUnsafePaths(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	}))
	defer server.Close()
	api := testClient(t, server)
	for _, path := range []string{"", "relative.tgz", "/tmp/../etc/passwd"} {
		if err := api.UploadFile(context.Background(), "sbx_1", path, strings.NewReader("x")); err == nil {
			t.Fatalf("path %q accepted", path)
		}
	}
}

func testClient(t *testing.T, server *httptest.Server) *platinumClient {
	t.Helper()
	t.Setenv("CRABBOX_PLATINUM_API_KEY", "")
	t.Setenv("PLATINUM_API_KEY", testAPIKey)
	cfg := testConfig()
	cfg.Platinum.BaseURL = server.URL
	api, err := newPlatinumClient(cfg, core.Runtime{HTTP: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func TestStreamRejectsExitEventWithoutExitCode(t *testing.T) {
	for _, data := range []string{`{"type":"exit"}`, `{"type":"exit","exit_code":null,"timed_out":false}`} {
		body := "event: exit\ndata: " + data + "\n\n"
		var stdout, stderr bytes.Buffer
		stream := &processStream{stdout: &stdout, stderr: &stderr}
		outcome, err := stream.consume(context.Background(), strings.NewReader(body))
		if err == nil || !strings.Contains(err.Error(), "no exit code") || outcome.exit != nil {
			t.Fatalf("data=%s outcome=%#v err=%v", data, outcome, err)
		}
	}
}

func TestBaseURLRejectsEmptyQueryAndFragmentMarkers(t *testing.T) {
	for _, raw := range []string{"https://api.platinum.dev/?", "https://api.platinum.dev?", "https://api.platinum.dev/#", "https://api.platinum.dev/v1?"} {
		if got, err := validatePlatinumBaseURL(raw); err == nil {
			t.Fatalf("%q accepted as %q", raw, got)
		}
	}
	if got, err := validatePlatinumBaseURL("https://api.platinum.dev/"); err != nil || got == "" {
		t.Fatalf("plain base URL: got=%q err=%v", got, err)
	}
}

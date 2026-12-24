package platinum

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const (
	platinumRequestTimeout = 2 * time.Minute
	platinumListPageSize   = 200
	platinumMaxListPages   = 100
	platinumStreamSeconds  = 1800
	platinumStreamRetries  = 5
	platinumUserAgent      = "crabbox/" + providerName
	platinumNotFoundCode   = "sandbox_not_found"
	platinumProcessMissing = "process_not_found"
)

var platinumStreamRetryDelay = 250 * time.Millisecond

type platinumClient struct {
	http    *http.Client
	baseURL string
	apiKey  string
}

type platinumIdentity struct {
	OrgID string `json:"orgId"`
}

type createSandboxRequest struct {
	Template   string            `json:"template,omitempty"`
	Name       string            `json:"name,omitempty"`
	Region     string            `json:"region,omitempty"`
	CPU        int               `json:"cpu,omitempty"`
	RAMMB      int               `json:"ram_mb,omitempty"`
	DiskGB     int               `json:"disk_gb,omitempty"`
	TTLSeconds int               `json:"ttl_seconds,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

type platinumSandbox struct {
	ID       string
	Name     string
	State    string
	Region   string
	OrgID    string
	Metadata map[string]string
}

func (s *platinumSandbox) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID       string                     `json:"id"`
		Name     *string                    `json:"name"`
		State    string                     `json:"state"`
		Region   string                     `json:"region"`
		OrgID    string                     `json:"orgId"`
		Metadata map[string]json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = platinumSandbox{ID: raw.ID, State: raw.State, Region: raw.Region, OrgID: raw.OrgID}
	if raw.Name != nil {
		s.Name = *raw.Name
	}
	for key, value := range raw.Metadata {
		var text string
		if json.Unmarshal(value, &text) != nil {
			continue
		}
		if s.Metadata == nil {
			s.Metadata = map[string]string{}
		}
		s.Metadata[key] = text
	}
	return nil
}

type sandboxPage struct {
	Rows    []platinumSandbox `json:"rows"`
	HasMore bool              `json:"has_more"`
}

type processRequest struct {
	Cmd []string          `json:"cmd"`
	Cwd string            `json:"cwd,omitempty"`
	Env map[string]string `json:"env,omitempty"`
}

type processExit struct {
	ExitCode int
	Signal   int
	TimedOut bool
}

type platinumAPIError struct {
	StatusCode int
	Code       string
	// Message is the provider's message, whitespace-collapsed and with the API key redacted.
	Message string
	err     error
}

func (e *platinumAPIError) Error() string { return e.err.Error() }
func (e *platinumAPIError) Unwrap() error { return e.err }

func platinumAPIKey() string {
	return shared.FirstNonBlankTrimmed(os.Getenv("CRABBOX_PLATINUM_API_KEY"), os.Getenv("PLATINUM_API_KEY"))
}

func newPlatinumClient(cfg core.Config, rt core.Runtime) (*platinumClient, error) {
	baseURL, err := validatePlatinumBaseURL(cfg.Platinum.BaseURL)
	if err != nil {
		return nil, err
	}
	apiKey := platinumAPIKey()
	if apiKey == "" {
		return nil, core.Exit(2, "provider=platinum needs an API key; load CRABBOX_PLATINUM_API_KEY or PLATINUM_API_KEY from a secret manager")
	}
	httpClient := rt.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	trusted, err := url.Parse(baseURL)
	if err != nil {
		return nil, core.Exit(2, "provider=platinum base URL must be an absolute URL")
	}
	return &platinumClient{http: shared.SecureHTTPClient(httpClient, trusted, platinumRedirectError), baseURL: baseURL, apiKey: apiKey}, nil
}

func platinumRedirectError(destination *url.URL) error {
	return fmt.Errorf("platinum refused cross-origin redirect to %s", destination.Redacted())
}

func (c *platinumClient) BaseURL() string { return c.baseURL }

func (c *platinumClient) newRequest(ctx context.Context, method, apiPath string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+apiPath, body)
	if err != nil {
		return nil, core.HTTPRequestError("platinum", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("User-Agent", platinumUserAgent)
	return req, nil
}

func (c *platinumClient) doJSON(ctx context.Context, method, apiPath string, body, out any) error {
	requestCtx, cancel := context.WithTimeout(ctx, platinumRequestTimeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("platinum marshal %s: %w", apiPath, err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := c.newRequest(requestCtx, method, apiPath, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return core.HTTPRequestError("platinum", err)
	}
	// Closing a response body only releases the connection; its error carries nothing about the request's outcome.
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.apiError(method, apiPath, resp)
	}
	if out == nil {
		// The 2xx status is the answer; draining the unused body only lets the connection be reused, so a read error
		// there changes nothing.
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("platinum decode %s: %w", apiPath, err)
	}
	return nil
}

func (c *platinumClient) Identity(ctx context.Context) (platinumIdentity, error) {
	var identity platinumIdentity
	if err := c.doJSON(ctx, http.MethodGet, "/v1/auth/me", nil, &identity); err != nil {
		return platinumIdentity{}, err
	}
	if strings.TrimSpace(identity.OrgID) == "" {
		return platinumIdentity{}, core.Exit(5, "platinum /v1/auth/me returned no organization id")
	}
	return identity, nil
}

func (c *platinumClient) CreateSandbox(ctx context.Context, req createSandboxRequest) (platinumSandbox, error) {
	var sb platinumSandbox
	if err := c.doJSON(ctx, http.MethodPost, "/v1/sandboxes?wait_for_state=running&wait_timeout_ms=60000", req, &sb); err != nil {
		return platinumSandbox{}, err
	}
	if strings.TrimSpace(sb.ID) == "" {
		return platinumSandbox{}, core.Exit(5, "platinum create response omitted sandbox identity")
	}
	return sb, nil
}

func (c *platinumClient) GetSandbox(ctx context.Context, id string) (platinumSandbox, error) {
	var sb platinumSandbox
	if err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes/"+url.PathEscape(id), nil, &sb); err != nil {
		return platinumSandbox{}, err
	}
	if sb.ID != id {
		return platinumSandbox{}, core.Exit(5, "platinum lookup for sandbox %q returned sandbox %q", id, sb.ID)
	}
	return sb, nil
}

func (c *platinumClient) ListSandboxes(ctx context.Context) ([]platinumSandbox, error) {
	var out []platinumSandbox
	for page := 0; page < platinumMaxListPages; page++ {
		values := url.Values{}
		values.Set("paginated", "true")
		values.Set("limit", strconv.Itoa(platinumListPageSize))
		values.Set("offset", strconv.Itoa(page*platinumListPageSize))
		var rows sandboxPage
		if err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes?"+values.Encode(), nil, &rows); err != nil {
			return nil, err
		}
		out = append(out, rows.Rows...)
		if !rows.HasMore || len(rows.Rows) == 0 {
			return out, nil
		}
	}
	return nil, core.Exit(5, "platinum sandbox inventory exceeded %d entries", platinumListPageSize*platinumMaxListPages)
}

func (c *platinumClient) DeleteSandbox(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(id), nil, nil)
}

func (c *platinumClient) UploadFile(ctx context.Context, sandboxID, remotePath string, content io.Reader) error {
	if strings.TrimSpace(remotePath) == "" || !strings.HasPrefix(remotePath, "/") || strings.Contains(remotePath, "..") {
		return core.Exit(2, "platinum file path must be absolute and must not contain '..': %q", remotePath)
	}
	size := int64(-1)
	if seeker, ok := content.(io.Seeker); ok {
		end, err := seeker.Seek(0, io.SeekEnd)
		if err != nil {
			return core.Exit(6, "measure sync archive: %v", err)
		}
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return core.Exit(6, "rewind sync archive: %v", err)
		}
		size = end
	}
	values := url.Values{}
	values.Set("path", remotePath)
	values.Set("mode", "0600")
	values.Set("resume", "true")
	apiPath := "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/files?" + values.Encode()
	req, err := c.newRequest(ctx, http.MethodPut, apiPath, content)
	if err != nil {
		return err
	}
	if size >= 0 {
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return core.HTTPRequestError("platinum file upload", err)
	}
	// Closing a response body only releases the connection; its error carries nothing about the upload's outcome.
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.apiError(http.MethodPut, "/v1/sandboxes/"+sandboxID+"/files", resp)
	}
	// The 2xx status confirms the upload; draining the body only lets the connection be reused.
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (c *platinumClient) StartProcess(ctx context.Context, sandboxID string, req processRequest) (string, error) {
	var started struct {
		Handle string `json:"handle"`
	}
	apiPath := "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/processes?resume=true"
	if err := c.doJSON(ctx, http.MethodPost, apiPath, req, &started); err != nil {
		return "", err
	}
	if strings.TrimSpace(started.Handle) == "" {
		return "", core.Exit(5, "platinum process start returned no handle")
	}
	return started.Handle, nil
}

func (c *platinumClient) KillProcess(ctx context.Context, sandboxID, handle string) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(sandboxID)+"/processes/"+url.PathEscape(handle), nil, nil)
}

type processStream struct {
	stdout, stderr, warnings io.Writer
	stdoutOffset             int64
	stderrOffset             int64
}

type streamOutcome struct {
	exit     *processExit
	progress bool
	capped   bool
}

func (c *platinumClient) StreamProcess(ctx context.Context, sandboxID, handle string, stdout, stderr, warnings io.Writer) (processExit, error) {
	stream := &processStream{stdout: stdout, stderr: stderr, warnings: warnings}
	failures := 0
	var lastErr error
	for {
		connected := time.Now()
		outcome, err := c.streamOnce(ctx, sandboxID, handle, stream)
		if outcome.exit != nil {
			return *outcome.exit, nil
		}
		if err != nil && !isRetryableStreamError(err) {
			return processExit{}, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return processExit{}, ctxErr
		}
		if outcome.progress || outcome.capped && time.Since(connected) >= time.Second {
			failures = 0
		} else {
			failures++
		}
		if err != nil {
			lastErr = err
		}
		if failures >= platinumStreamRetries {
			if lastErr == nil {
				lastErr = errors.New("the stream ended without an exit event")
			}
			return processExit{}, core.Exit(5, "platinum process %s output stream kept dropping: %v", handle, lastErr)
		}
		if failures > 0 {
			if err := shared.SleepContext(ctx, time.Duration(failures)*platinumStreamRetryDelay); err != nil {
				return processExit{}, err
			}
		}
	}
}

type retryableStreamError struct{ err error }

func (e retryableStreamError) Error() string { return e.err.Error() }
func (e retryableStreamError) Unwrap() error { return e.err }

func isRetryableStreamError(err error) bool {
	var retryable retryableStreamError
	return errors.As(err, &retryable)
}

func (c *platinumClient) streamOnce(ctx context.Context, sandboxID, handle string, stream *processStream) (streamOutcome, error) {
	values := url.Values{}
	values.Set("stdout_offset", strconv.FormatInt(stream.stdoutOffset, 10))
	values.Set("stderr_offset", strconv.FormatInt(stream.stderrOffset, 10))
	values.Set("max_seconds", strconv.Itoa(platinumStreamSeconds))
	values.Set("encoding", "base64")
	apiPath := "/v1/sandboxes/" + url.PathEscape(sandboxID) + "/processes/" + url.PathEscape(handle) + "/stream?" + values.Encode()
	req, err := c.newRequest(ctx, http.MethodGet, apiPath, nil)
	if err != nil {
		return streamOutcome{}, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return streamOutcome{}, ctx.Err()
		}
		return streamOutcome{}, retryableStreamError{core.HTTPRequestError("platinum process stream", err)}
	}
	// Closing the stream body only releases the connection; the stream's outcome comes from its frames and read errors.
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := c.apiError(http.MethodGet, "/v1/sandboxes/"+sandboxID+"/processes/"+handle+"/stream", resp)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return streamOutcome{}, retryableStreamError{apiErr}
		}
		return streamOutcome{}, apiErr
	}
	return stream.consume(ctx, resp.Body)
}

type streamFrame struct {
	Data         string `json:"data"`
	Offset       int64  `json:"offset"`
	Dropped      int64  `json:"dropped"`
	ExitCode     *int   `json:"exit_code"`
	Signal       int    `json:"signal"`
	TimedOut     bool   `json:"timed_out"`
	StdoutOffset *int64 `json:"stdout_offset"`
	StderrOffset *int64 `json:"stderr_offset"`
	Error        string `json:"error"`
	Message      string `json:"message"`
}

func (s *processStream) consume(ctx context.Context, body io.Reader) (streamOutcome, error) {
	var outcome streamOutcome
	reader := bufio.NewReaderSize(body, 64*1024)
	event := ""
	var data strings.Builder
	for {
		line, readErr := reader.ReadString('\n')
		if line != "" || readErr == nil {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if event != "" || data.Len() > 0 {
					done, err := s.dispatch(event, data.String(), &outcome)
					if done || err != nil {
						return outcome, err
					}
				}
				event = ""
				data.Reset()
			case strings.HasPrefix(line, ":"):
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return outcome, ctx.Err()
			}
			if errors.Is(readErr, io.EOF) {
				return outcome, retryableStreamError{errors.New("the stream ended without an exit event")}
			}
			return outcome, retryableStreamError{fmt.Errorf("platinum read process stream: %w", readErr)}
		}
	}
}

func (s *processStream) dispatch(event, payload string, outcome *streamOutcome) (bool, error) {
	var frame streamFrame
	if strings.TrimSpace(payload) != "" {
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			return true, core.Exit(5, "platinum process stream sent an invalid %s frame", core.Blank(event, "unnamed"))
		}
	}
	switch event {
	case "stdout", "stderr":
		chunk, err := base64.StdEncoding.DecodeString(frame.Data)
		if err != nil {
			return true, core.Exit(5, "platinum process stream sent invalid base64 %s data", event)
		}
		writer, offset := s.stdout, &s.stdoutOffset
		if event == "stderr" {
			writer, offset = s.stderr, &s.stderrOffset
		}
		if frame.Dropped > 0 && s.warnings != nil {
			fmt.Fprintf(s.warnings, "warning: platinum dropped %d bytes of %s before Crabbox read them\n", frame.Dropped, event)
		}
		if len(chunk) > 0 {
			if _, err := writer.Write(chunk); err != nil {
				return true, fmt.Errorf("platinum write command %s: %w", event, err)
			}
			outcome.progress = true
		}
		if frame.Offset > *offset {
			*offset = frame.Offset
		} else if frame.Offset == 0 {
			*offset += int64(len(chunk)) + frame.Dropped
		}
	case "exit":
		s.absorbOffsets(frame)
		// Only an explicit integer is a command result: a missing or null exit_code must never read as success.
		if frame.ExitCode == nil {
			return true, core.Exit(5, "platinum process exit event carried no exit code")
		}
		outcome.exit = &processExit{ExitCode: *frame.ExitCode, Signal: frame.Signal, TimedOut: frame.TimedOut}
		return true, nil
	case "end":
		s.absorbOffsets(frame)
		outcome.capped = true
		return true, nil
	case "error":
		return true, core.Exit(5, "platinum process stream failed: %s", core.Blank(strings.TrimSpace(frame.Error), core.Blank(strings.TrimSpace(frame.Message), "the guest agent stopped answering")))
	}
	return false, nil
}

func (s *processStream) absorbOffsets(frame streamFrame) {
	if frame.StdoutOffset != nil && *frame.StdoutOffset > s.stdoutOffset {
		s.stdoutOffset = *frame.StdoutOffset
	}
	if frame.StderrOffset != nil && *frame.StderrOffset > s.stderrOffset {
		s.stderrOffset = *frame.StderrOffset
	}
}

func (c *platinumClient) apiError(method, apiPath string, resp *http.Response) error {
	// The status code already makes this an error; a failed read of the body only leaves its message shorter, and the
	// status and code trailer below are kept either way.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(body))
	var wrapped struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	code := ""
	if json.Unmarshal(body, &wrapped) == nil {
		msg = core.Blank(strings.TrimSpace(wrapped.Error), core.Blank(strings.TrimSpace(wrapped.Message), msg))
		code = strings.TrimSpace(wrapped.Code)
	}
	msg = strings.Join(strings.Fields(shared.RedactErrorSecrets(msg, c.apiKey)), " ")
	// The fixed trailer closes every provider error, so tools can read the status and code without parsing the
	// message; the code is limited to [a-z0-9_] so a message can never forge a later trailer.
	return &platinumAPIError{
		StatusCode: resp.StatusCode,
		Code:       code,
		Message:    msg,
		err:        core.Exit(5, "platinum %s %s failed: %s: %s (platinum status=%d code=%s)", method, apiPath, resp.Status, msg, resp.StatusCode, platinumErrorCodeToken(code)),
	}
}

func platinumErrorCodeToken(code string) string {
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return "invalid"
		}
	}
	return code
}

func isPlatinumSandboxNotFound(err error) bool {
	var apiErr *platinumAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Code == platinumNotFoundCode
}

func platinumEndpointScope(baseURL string) string {
	digest := sha256.Sum256([]byte(baseURL))
	return "endpoint-sha256:" + hex.EncodeToString(digest[:])
}

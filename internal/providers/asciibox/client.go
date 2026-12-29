package asciibox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openclaw/crabbox/internal/atomicfile"
	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

type api interface {
	Check(context.Context) error
	CreateBox(context.Context, createRequest) (boxData, error)
	waitForBoxReady(context.Context, boxData) (boxData, error)
	PrepareSSH(context.Context, string) error
	GetBox(context.Context, string) (boxData, error)
	ListBoxes(context.Context, bool) ([]boxData, error)
	GetDeletionOperation(context.Context, string, string) (boxDeletionOperation, error)
	ReleaseBox(context.Context, string, func(context.Context) error) (boxDeletionOperation, error)
}

type client struct {
	apiKey              string
	apiURL              string
	org                 string
	cliPath             string
	home                string
	runner              core.CommandRunner
	http                *http.Client
	releasePollInterval time.Duration
}

// Native inventories may be large, but partial output cannot prove cleanup.
const boxCommandOutputLimit = 8 << 20

type createRequest struct {
	NoSnapshots    bool
	Visibility     string
	NoEnv          bool
	TTL            time.Duration
	IdempotencyKey string
	Type           string
}

type boxIdentityError struct{ id string }

type boxNotFoundError struct{ id string }

func (e *boxNotFoundError) Error() string {
	return fmt.Sprintf("ascii-box %s not found (404)", e.id)
}

func (e *boxIdentityError) Error() string {
	return fmt.Sprintf("ascii-box info returned a different Box ID for %q", e.id)
}

type boxData struct {
	createdID           string
	claimCreatedAt      string
	allowIDOnlyRelease  bool
	deletionCompleted   bool
	deletionOperationID string
	Snapshots           *bool  `json:"snapshots,omitempty"`
	Visibility          string `json:"visibility,omitempty"`
	ID                  string `json:"id"`
	Name                string `json:"name,omitempty"`
	Type                string `json:"type,omitempty"`
	State               string `json:"state,omitempty"`
	Status              string `json:"status,omitempty"`
	MachineIP           string `json:"machineIp,omitempty"`
	MachineIPAlt        string `json:"machine_ip,omitempty"`
	PublicIP            string `json:"publicIp,omitempty"`
	IP                  string `json:"ip,omitempty"`
	SSHEndpoint         string `json:"sshEndpoint,omitempty"`
	SSHEndpointAlt      string `json:"ssh_endpoint,omitempty"`
	SSHUser             string `json:"sshUser,omitempty"`
	SSHUserAlt          string `json:"ssh_user,omitempty"`
	URL                 string `json:"url,omitempty"`
	DesktopURL          string `json:"desktopUrl,omitempty"`
	ArchiveAfter        any    `json:"archiveAfter,omitempty"`
	ExpiresAt           any    `json:"expiresAt,omitempty"`
	CreatedAt           any    `json:"createdAt,omitempty"`
	UpdatedAt           any    `json:"updatedAt,omitempty"`
}

var newAPI = func(cfg core.Config, rt core.Runtime) (api, error) {
	apiKey := strings.TrimSpace(cfg.AsciiBox.APIKey)
	if apiKey == "" {
		return nil, core.Exit(2, "provider=%s requires ASCII_BOX_API_KEY", providerName)
	}
	apiURL, err := validateAsciiBoxBaseURL(core.Blank(strings.TrimSpace(cfg.AsciiBox.BaseURL), "https://ascii.dev"))
	if err != nil {
		return nil, err
	}
	if rt.Exec == nil {
		return nil, core.Exit(2, "provider=%s requires a local command runner", providerName)
	}
	cliPath := resolveAsciiBoxCLI(strings.TrimSpace(cfg.AsciiBox.CLIPath))
	return &client{apiKey: apiKey, apiURL: apiURL, org: asciiBoxOrg(), cliPath: cliPath, home: asciiBoxCLIHome(), runner: rt.Exec, http: rt.HTTP}, nil
}

func validateAsciiBoxBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.Hostname() == "" || parsed.Opaque != "" {
		return "", core.Exit(2, "provider=%s API base URL must be an absolute HTTP(S) URL", providerName)
	}
	if parsed.User != nil {
		return "", core.Exit(2, "provider=%s API base URL must not contain userinfo", providerName)
	}
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return "", core.Exit(2, "provider=%s API base URL must not contain a query", providerName)
	}
	if parsed.Fragment != "" {
		return "", core.Exit(2, "provider=%s API base URL must not contain a fragment", providerName)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	hostname := canonicalAsciiBoxHostname(parsed.Hostname())
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !isAsciiBoxLoopbackHost(hostname)) {
		return "", core.Exit(2, "provider=%s API base URL must use HTTPS except for loopback HTTP", providerName)
	}
	port := parsed.Port()
	if (parsed.Scheme == "https" && port == "443") || (parsed.Scheme == "http" && port == "80") {
		port = ""
	}
	parsed.Host = hostname
	if strings.Contains(hostname, ":") {
		parsed.Host = "[" + hostname + "]"
	}
	if port != "" {
		parsed.Host = net.JoinHostPort(hostname, port)
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func canonicalAsciiBoxHostname(hostname string) string {
	hostname = strings.ToLower(hostname)
	if ip := net.ParseIP(strings.TrimSuffix(hostname, ".")); ip != nil {
		return ip.String()
	}
	return hostname
}

func isAsciiBoxLoopbackHost(hostname string) bool {
	if hostname == "localhost" {
		return true
	}
	ip := net.ParseIP(hostname)
	return ip != nil && ip.IsLoopback()
}

var newBoxLabelOption = regexp.MustCompile(`(?m)^[ \t]*--label[ \t]+<KEY=VALUE>([ \t\r]|$)`)

func (c *client) CreateBox(ctx context.Context, req createRequest) (boxData, error) {
	if req.IdempotencyKey != "" {
		return c.createKeyedBox(ctx, req)
	}
	if err := c.ensureConfig(ctx); err != nil {
		return boxData{}, fmt.Errorf("ascii-box CLI new failed: %s", c.formatError(core.LocalCommandResult{}, err))
	}
	args := []string{"new"}
	if req.NoSnapshots {
		args = append(args, "--no-snapshots")
	}
	if req.Visibility != "" {
		args = append(args, "--visibility", req.Visibility)
	}
	if req.NoEnv {
		args = append(args, "--no-env")
	}
	if req.Type != "" && req.Type != "default" {
		args = append(args, "--type", req.Type)
	}
	if req.TTL > 0 {
		args = append(args, "--ttl", fmt.Sprintf("%d", int(req.TTL.Round(time.Second).Seconds())))
	}
	// Label discovery is optional. Reserve most of a short caller deadline for new.
	budget := time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/4)
	}
	probe, cancel := context.WithTimeout(ctx, budget)
	help, helpErr := c.runPrepared(probe, "help", "new")
	cancel()
	if err := ctx.Err(); err != nil {
		return boxData{}, err
	}
	if helpErr == nil && (newBoxLabelOption.MatchString(help.Stdout) || newBoxLabelOption.MatchString(help.Stderr)) {
		args = append(args, "--label", "created_by=crabbox")
	}
	result, err := c.runPrepared(ctx, args...)
	if err != nil {
		partial, parseErr := decodeNewBox(result.Stdout)
		if partial.createdID != "" {
			if parseErr != nil {
				return partial, fmt.Errorf("ascii-box CLI new failed after creating %s: %s", partial.ID, c.formatError(result, err))
			}
			ready, waitErr := c.waitForBoxReady(ctx, partial)
			if waitErr == nil {
				return ready, nil
			}
			return ready, fmt.Errorf("ascii-box CLI new failed after creating %s: %s", partial.ID, c.formatError(result, err))
		}
		return boxData{}, fmt.Errorf("ascii-box CLI new failed: %s", c.formatError(result, err))
	}
	box, err := decodeNewBox(result.Stdout)
	if err != nil {
		return box, err
	}
	if strings.TrimSpace(box.ID) == "" {
		return boxData{}, fmt.Errorf("ascii-box CLI new response missing box id")
	}
	if !boxReadyForSSH(box) {
		return c.waitForBoxReady(ctx, box)
	}
	return box, nil
}

func (c *client) Check(ctx context.Context) error {
	result, err := c.run(ctx, "limits")
	if err != nil {
		return fmt.Errorf("ascii-box CLI limits failed: %s", c.formatError(result, err))
	}
	return nil
}

func (c *client) PrepareSSH(ctx context.Context, id string) error {
	result, err := c.runWithEnv(ctx, c.sshEnv(), "ssh", id, "--", "true")
	if err != nil {
		return fmt.Errorf("ascii-box CLI ssh setup failed: %s", c.formatError(result, err))
	}
	return nil
}

func (c *client) GetBox(ctx context.Context, id string) (boxData, error) {
	ctx = boxCleanupPhaseContext(ctx, "ownership-check")
	if err := c.ensureConfig(ctx); err != nil {
		return boxData{}, err
	}
	result, err := c.runPrepared(ctx, "info", id)
	if err != nil {
		if ctx.Err() == nil && core.IsPlainLocalCommandExit(result, err) && nativeBoxNotFound(result) {
			return boxData{}, &boxNotFoundError{id: id}
		}
		return boxData{}, fmt.Errorf("ascii-box CLI info failed: %s", c.formatError(result, err))
	}
	box, err := decodeBox([]byte(result.Stdout))
	if err == nil && (!concreteBoxID(box.ID) || concreteBoxID(id) && box.ID != id) {
		return boxData{}, &boxIdentityError{id: id}
	}
	return box, err
}

func nativeBoxNotFound(result core.LocalCommandResult) bool {
	// The JSON response is authoritative; the legacy alias warns on stderr.
	message := strings.TrimSpace(core.Blank(result.Stdout, result.Stderr))
	if strings.HasPrefix(message, "{") {
		duplicate, err := core.JSONHasDuplicateKeys(json.NewDecoder(strings.NewReader(message)))
		if err != nil || duplicate {
			return false
		}
	}
	var response struct {
		Status int `json:"status"`
	}
	if json.Unmarshal([]byte(message), &response) == nil {
		return response.Status == 404
	}
	// Older native CLIs report this diagnostic as plain text.
	return strings.EqualFold(message, "box not found (404)") || strings.EqualFold(message, "sandbox not found (404)")
}

func (c *client) ListBoxes(ctx context.Context, requireComplete bool) ([]boxData, error) {
	ctx = boxCleanupPhaseContext(ctx, "inventory-confirmation")
	result, err := c.run(ctx, "list", "--all")
	if err != nil {
		return nil, fmt.Errorf("ascii-box CLI list failed: %s", c.formatError(result, err))
	}
	return decodeBoxes([]byte(result.Stdout), requireComplete)
}

func (c *client) ReleaseBox(ctx context.Context, id string, validate func(context.Context) error) (boxDeletionOperation, error) {
	if !concreteBoxID(id) || validate == nil {
		return boxDeletionOperation{}, fmt.Errorf("ascii-box release requires a concrete ID and ownership validator")
	}
	ctx, cancel := context.WithTimeout(ctx, boxReleaseTimeout)
	defer cancel()
	if err := c.ensureConfig(ctx); err != nil {
		return boxDeletionOperation{}, fmt.Errorf("prepare ascii-box CLI release: %w", err)
	}
	if err := validate(ctx); err != nil {
		return boxDeletionOperation{}, err
	}
	stopResult, stopErr := c.runPrepared(ctx, "stop", id)
	if err := validate(ctx); err != nil {
		return boxDeletionOperation{}, err
	}
	deleteResult, deleteErr := c.runPrepared(ctx, "delete", id, "--yes")
	if deleteErr == nil {
		return c.waitForDeletion(ctx, id, deleteResult.Stdout)
	}
	if !c.snapshotGuardConflict(deleteResult, deleteErr) {
		return boxDeletionOperation{}, c.releaseError(stopResult, stopErr, deleteResult, deleteErr, "")
	}
	return c.releaseAfterSnapshotGuard(ctx, id, stopResult, stopErr, deleteResult, deleteErr, validate)
}

func (c *client) releaseAfterSnapshotGuard(
	ctx context.Context,
	id string,
	stopResult core.LocalCommandResult,
	stopErr error,
	deleteResult core.LocalCommandResult,
	deleteErr error,
	validate func(context.Context) error,
) (boxDeletionOperation, error) {
	if err := ctx.Err(); err != nil {
		return boxDeletionOperation{}, c.releaseError(
			stopResult,
			stopErr,
			deleteResult,
			deleteErr,
			"snapshot recovery: "+err.Error(),
		)
	}
	recoveryCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	recoveryCtx = boxCleanupPhaseContext(recoveryCtx, "snapshot-recovery")

	if err := validate(recoveryCtx); err != nil {
		return boxDeletionOperation{}, err
	}
	extendResult, extendErr := c.runPrepared(recoveryCtx, "extend", id, "--ttl", "1")
	if extendErr != nil {
		return boxDeletionOperation{}, c.releaseError(
			stopResult,
			stopErr,
			deleteResult,
			deleteErr,
			"snapshot recovery extend: "+c.formatError(extendResult, extendErr),
		)
	}

	pollInterval := c.releasePollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-recoveryCtx.Done():
			return boxDeletionOperation{}, c.releaseError(
				stopResult,
				stopErr,
				deleteResult,
				deleteErr,
				"snapshot recovery: "+recoveryCtx.Err().Error(),
			)
		case <-ticker.C:
			infoResult, infoErr := c.runPrepared(recoveryCtx, "info", id)
			if infoErr != nil {
				return boxDeletionOperation{}, c.releaseError(
					stopResult,
					stopErr,
					deleteResult,
					deleteErr,
					"snapshot recovery info: "+c.formatError(infoResult, infoErr),
				)
			}
			box, err := decodeBox([]byte(infoResult.Stdout))
			if err != nil {
				return boxDeletionOperation{}, c.releaseError(
					stopResult,
					stopErr,
					deleteResult,
					deleteErr,
					"snapshot recovery info: "+err.Error(),
				)
			}
			if !boxReadyForDelete(box) {
				continue
			}
			if err := validate(recoveryCtx); err != nil {
				return boxDeletionOperation{}, err
			}
			retryResult, retryErr := c.runPrepared(recoveryCtx, "delete", id, "--yes")
			if retryErr == nil {
				return c.waitForDeletion(ctx, id, retryResult.Stdout)
			}
			if c.snapshotGuardConflict(retryResult, retryErr) {
				continue
			}
			return boxDeletionOperation{}, c.releaseError(
				stopResult,
				stopErr,
				deleteResult,
				deleteErr,
				"snapshot recovery delete: "+c.formatError(retryResult, retryErr),
			)
		}
	}
}

type boxDeletionOperation struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	TargetID    string `json:"targetId"`
	Status      string `json:"status"`
	CompletedAt string `json:"completedAt"`
}

type boxDeletionIncompleteError struct {
	operation boxDeletionOperation
	err       error
}

func (e *boxDeletionIncompleteError) Error() string { return e.err.Error() }
func (e *boxDeletionIncompleteError) Unwrap() error { return e.err }

var boxDeletionIDRE = regexp.MustCompile(`^bdop_[a-f0-9]{32}$`)

func decodeBoxDeletionOperation(output, targetID, operationID string) (boxDeletionOperation, error) {
	var response struct {
		Operation *boxDeletionOperation `json:"operation"`
	}
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		return boxDeletionOperation{}, fmt.Errorf("decode ascii-box deletion operation: %w", err)
	}
	if response.Operation == nil {
		return boxDeletionOperation{}, fmt.Errorf("ascii-box deletion operation identity is missing or changed; retaining claim")
	}
	operation := *response.Operation
	if err := validateBoxDeletionOperation(operation, targetID, operationID); err != nil {
		return boxDeletionOperation{}, err
	}
	return operation, nil
}

// The renamed CLI reports deletion operations with kind "sandbox"; older Box
// CLIs reported "box". Accept exactly those two so the guard stays fail-closed
// on any other kind.
func boxDeletionKind(kind string) bool {
	return kind == "sandbox" || kind == "box"
}

func validateBoxDeletionOperation(operation boxDeletionOperation, targetID, operationID string) error {
	if !boxDeletionIDRE.MatchString(operation.ID) || !boxDeletionKind(operation.Kind) || operation.TargetID != targetID || operationID != "" && operation.ID != operationID {
		return fmt.Errorf("ascii-box deletion operation identity is missing or changed; retaining claim")
	}
	switch operation.Status {
	case "pending", "processing", "blocked":
	case "completed":
		completedAt, err := time.Parse(time.RFC3339Nano, operation.CompletedAt)
		if err != nil || completedAt.IsZero() {
			return fmt.Errorf("ascii-box deletion operation has no valid completion timestamp; retaining claim")
		}
	default:
		return fmt.Errorf("ascii-box deletion operation has an unknown status; retaining claim")
	}
	return nil
}

func (c *client) GetDeletionOperation(ctx context.Context, targetID, operationID string) (boxDeletionOperation, error) {
	ctx = boxCleanupPhaseContext(ctx, "deletion-operation")
	if !concreteBoxID(targetID) || !boxDeletionIDRE.MatchString(operationID) {
		return boxDeletionOperation{}, fmt.Errorf("ascii-box deletion lookup requires exact Box and operation IDs")
	}
	if err := ctx.Err(); err != nil {
		return boxDeletionOperation{}, err
	}
	result, err := c.run(ctx, "deletion", "status", operationID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return boxDeletionOperation{}, ctxErr
	}
	if err != nil {
		return boxDeletionOperation{}, fmt.Errorf("ascii-box deletion operation %s lookup failed; retaining claim: %s", operationID, c.formatError(result, err))
	}
	return decodeBoxDeletionOperation(result.Stdout, targetID, operationID)
}

func (c *client) waitForDeletion(ctx context.Context, targetID, output string) (receipt boxDeletionOperation, resultErr error) {
	operation, err := decodeBoxDeletionOperation(output, targetID, "")
	if err != nil {
		return operation, err
	}
	accepted := operation
	defer func() {
		if resultErr != nil {
			resultErr = &boxDeletionIncompleteError{operation: accepted, err: fmt.Errorf(
				"ascii-box cleanup phase=deletion-operation operation=%s last_observed_status=%s; retaining claim: %w",
				accepted.ID, operation.Status, resultErr,
			)}
		}
	}()
	operationID := operation.ID
	pollInterval := c.releasePollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return operation, err
		}
		if operation.Status == "completed" {
			return operation, nil
		}
		// Purge completion is independent of resource absence (Boat's stage contract).
		absent, err := boxAbsentAfterDeletion(ctx, c, boxData{ID: targetID})
		if err != nil {
			return operation, err
		}
		if absent {
			return operation, nil
		}
		select {
		case <-ctx.Done():
			return operation, ctx.Err()
		case <-ticker.C:
		}
		if err := ctx.Err(); err != nil {
			return operation, err
		}
		// An observable Box still needs its exact operation checked.
		nextOperation, err := c.GetDeletionOperation(ctx, targetID, operationID)
		if err != nil {
			return operation, err
		}
		operation = nextOperation
	}
}

func boxReadyForDelete(box boxData) bool {
	switch boxState(box) {
	case "stopping", "stopped", "terminated", "deleted", "archived":
		return true
	default:
		return false
	}
}

func (c *client) snapshotGuardConflict(result core.LocalCommandResult, err error) bool {
	message := strings.ToLower(c.formatError(result, err))
	return strings.Contains(message, "no successful snapshot") &&
		strings.Contains(message, "last 30 minutes")
}

func (c *client) releaseError(
	stopResult core.LocalCommandResult,
	stopErr error,
	deleteResult core.LocalCommandResult,
	deleteErr error,
	recovery string,
) error {
	if stopErr == nil && recovery == "" {
		return fmt.Errorf("ascii-box CLI delete failed: %s", c.formatError(deleteResult, deleteErr))
	}
	parts := make([]string, 0, 3)
	if stopErr != nil {
		parts = append(parts, "stop: "+c.formatError(stopResult, stopErr))
	}
	parts = append(parts, "delete: "+c.formatError(deleteResult, deleteErr))
	if recovery != "" {
		parts = append(parts, recovery)
	}
	return fmt.Errorf("ascii-box CLI release failed: %s", strings.Join(parts, "; "))
}

func (c *client) run(ctx context.Context, args ...string) (core.LocalCommandResult, error) {
	return c.runWithEnv(ctx, c.env(), args...)
}

func (c *client) runWithEnv(ctx context.Context, env []string, args ...string) (core.LocalCommandResult, error) {
	if err := c.ensureConfig(ctx); err != nil {
		return core.LocalCommandResult{}, err
	}
	return c.runPreparedWithEnv(ctx, env, args...)
}

func (c *client) runPrepared(ctx context.Context, args ...string) (core.LocalCommandResult, error) {
	return c.runPreparedWithEnv(ctx, c.env(), args...)
}

func (c *client) runPreparedWithEnv(ctx context.Context, env []string, args ...string) (core.LocalCommandResult, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cliTimeout(args))
		defer cancel()
	}
	argv := []string{"--no-update", "--json", "--org", core.Blank(c.org, "personal")}
	if c.apiURL != "" {
		argv = append(argv, "--api-url", c.apiURL)
	}
	argv = append(argv, args...)
	stopProgress := startBoxCommandProgress(ctx, boxCommandPhase(args))
	defer stopProgress()
	return c.runner.Run(ctx, core.LocalCommandRequest{
		Name:                   c.cliPath,
		Args:                   argv,
		Env:                    env,
		MaxCapturedOutputBytes: boxCommandOutputLimit,
	})
}

func cliTimeout(args []string) time.Duration {
	if len(args) == 0 {
		return 30 * time.Second
	}
	switch args[0] {
	case "new":
		return 5 * time.Minute
	case "ssh", "delete", "stop", "extend":
		return 2 * time.Minute
	default:
		return 30 * time.Second
	}
}

func (c *client) ensureConfig(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	result, err := c.runPrepared(ctx, "status")
	if err != nil {
		return fmt.Errorf("ascii-box CLI status failed: %s", c.formatError(result, err))
	}
	var cfg struct {
		Config struct {
			Path string `json:"path"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &cfg); err != nil {
		return fmt.Errorf("decode ascii-box CLI status: %w", err)
	}
	configPath := strings.TrimSpace(cfg.Config.Path)
	if configPath == "" {
		return fmt.Errorf("ascii-box CLI status response missing config path")
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(map[string]string{
		"api_url": c.apiURL,
		"token":   c.apiKey,
		"channel": "prod",
	}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := writePrivateFileAtomic(configPath, data); err != nil {
		return err
	}
	return nil
}

func writePrivateFileAtomic(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to overwrite symlink config file %s", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular config file %s", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	return atomicfile.WritePrivate(path, "."+filepath.Base(path)+".tmp-", data, os.Rename)
}

func (c *client) waitForBoxReady(ctx context.Context, box boxData) (boxData, error) {
	latest := box
	deadline := time.NewTimer(5 * time.Minute)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	if boxReadyForSSH(latest) {
		return latest, nil
	}
	var lastErr error
	_, err := shared.Poll(context.WithoutCancel(ctx), 0, 2*time.Second,
		func(context.Context, time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-deadline.C:
				if lastErr != nil {
					return fmt.Errorf("timed out waiting for ascii-box %s to become ready: %w", latest.ID, lastErr)
				}
				return fmt.Errorf("timed out waiting for ascii-box %s to become ready", latest.ID)
			case <-ticker.C:
				return nil
			}
		},
		func(context.Context) (boxData, error) { return c.GetBox(ctx, box.ID) },
		func(_ context.Context, refreshed boxData, fetchErr error) (bool, error) {
			if fetchErr != nil {
				var identityErr *boxIdentityError
				if errors.As(fetchErr, &identityErr) {
					return false, fetchErr
				}
				lastErr = fetchErr
				return false, nil
			}
			if refreshed.ID != box.ID || boxCreationTime(latest) != "" && !boxCreationTimeMatches(refreshed, core.Blank(latest.claimCreatedAt, boxCreationTime(latest))) {
				return false, fmt.Errorf("ascii-box identity changed during readiness")
			}
			latest = mergeBox(latest, refreshed)
			return boxReadyForSSH(latest), nil
		}, nil)
	return latest, err
}

func (c *client) env() []string {
	env := setEnv(os.Environ(), "HOME", c.home)
	for key, dir := range map[string]string{"XDG_CONFIG_HOME": ".config", "XDG_DATA_HOME": ".local/share", "XDG_STATE_HOME": ".local/state", "XDG_CACHE_HOME": ".cache"} {
		env = setEnv(env, key, filepath.Join(c.home, dir))
	}
	return setEnv(setEnv(env, "BOX_API_KEY", c.apiKey), "BOAT_API_KEY", c.apiKey)
}

func (c *client) sshEnv() []string {
	return setEnv(c.env(), "SSH_AUTH_SOCK", "")
}

func (c *client) formatError(result core.LocalCommandResult, err error) string {
	message := strings.TrimSpace(result.Stderr)
	if stdout := strings.TrimSpace(result.Stdout); stdout != "" {
		if message != "" {
			message += "\n"
		}
		message += stdout
	}
	if message == "" && err != nil {
		message = err.Error()
	}
	return redactBoxSecrets(core.Blank(message, "unknown error"))
}

var (
	boxTokenParamRE = regexp.MustCompile(`(?i)([?&](?:box_token|token|access_token|auth_token)=)[^&\s"']+`)
	// Legacy keys are "box_"-prefixed; the Boat rename issues "boat_" keys.
	// Match both so a live credential can never reach diagnostics unredacted.
	boxSecretRE = regexp.MustCompile(`bo(?:x|at)_[A-Za-z0-9_-]+`)
)

func redactBoxSecrets(value string) string {
	value = boxTokenParamRE.ReplaceAllString(value, "${1}REDACTED")
	return boxSecretRE.ReplaceAllStringFunc(value, func(secret string) string {
		prefix := secret[:strings.Index(secret, "_")+1]
		return prefix + "REDACTED"
	})
}

// ASCII renamed the Box CLI to Boat, so a current install ships only "boat".
// Fall forward to it when the configured bare name is the legacy default and
// that binary is not installed. An explicit path or any resolvable name is
// always honored as given.
func resolveAsciiBoxCLI(configured string) string {
	if configured == "" {
		configured = "box"
	}
	if configured != "box" || filepath.Base(configured) != configured {
		return configured
	}
	if _, err := asciiBoxCLILookPath("box"); err == nil {
		return "box"
	}
	if _, err := asciiBoxCLILookPath("boat"); err == nil {
		return "boat"
	}
	return "box"
}

var asciiBoxCLILookPath = exec.LookPath

func asciiBoxCLIHome() string {
	if configured := strings.TrimSpace(os.Getenv("CRABBOX_ASCII_BOX_HOME")); configured != "" {
		return core.ExpandUserPath(configured)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "crabbox", "ascii-box")
	}
	return filepath.Join(os.TempDir(), "crabbox-ascii-box")
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	set := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			out = append(out, prefix+value)
			set = true
			continue
		}
		out = append(out, entry)
	}
	if !set {
		out = append(out, prefix+value)
	}
	return out
}

func decodeNewBox(output string) (boxData, error) {
	var latest boxData
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var event struct {
			Event string `json:"event"`
			boxData
			Data boxData `json:"data"`
			Box  boxData `json:"box"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return latest, fmt.Errorf("decode ascii-box CLI new line: %w", err)
		}
		box := event.boxData
		if box.ID == "" {
			box = event.Data
		}
		if box.ID == "" {
			box = event.Box
		}
		if latest.createdID == "" && event.Event == "created" && concreteBoxID(box.ID) {
			latest.createdID = box.ID
		}
		if latest.createdID == "" && box.ID != "" {
			return latest, fmt.Errorf("ascii-box CLI new did not confirm creation of a concrete Box ID")
		}
		if box.ID != "" && box.ID != latest.createdID {
			return latest, fmt.Errorf("ascii-box CLI new changed its created Box ID")
		}
		if boxCreationTime(latest) != "" && box.CreatedAt != nil && !boxCreationTimeMatches(box, core.Blank(latest.claimCreatedAt, boxCreationTime(latest))) {
			return latest, fmt.Errorf("ascii-box CLI new changed its creation timestamp")
		}
		if box.ID != "" && event.Event != "error" {
			latest = mergeBox(latest, box)
		}
		if event.Event == "error" {
			return latest, fmt.Errorf("ascii-box CLI new failed: %s", redactBoxSecrets(string(line)))
		}
	}
	if err := scanner.Err(); err != nil {
		return latest, err
	}
	if latest.ID == "" {
		return boxData{}, fmt.Errorf("decode ascii-box CLI new: no box event")
	}
	return latest, nil
}

func mergeBox(base, update boxData) boxData {
	// Privacy must be confirmed by the latest metadata, not an earlier event.
	base.Snapshots = update.Snapshots
	base.Visibility = update.Visibility
	if update.Type != "" {
		base.Type = update.Type
	}
	if base.claimCreatedAt == "" {
		base.claimCreatedAt = core.Blank(boxCreationTime(base), boxCreationTime(update))
	}
	if update.ID != "" {
		base.ID = update.ID
	}
	if update.Name != "" {
		base.Name = update.Name
	}
	if update.State != "" {
		base.State = update.State
	}
	if update.Status != "" {
		base.Status = update.Status
	}
	if update.IP != "" {
		base.IP = update.IP
	}
	if update.MachineIP != "" {
		base.MachineIP = update.MachineIP
	}
	if update.MachineIPAlt != "" {
		base.MachineIPAlt = update.MachineIPAlt
	}
	if update.PublicIP != "" {
		base.PublicIP = update.PublicIP
	}
	if update.SSHEndpoint != "" {
		base.SSHEndpoint = update.SSHEndpoint
	}
	if update.SSHEndpointAlt != "" {
		base.SSHEndpointAlt = update.SSHEndpointAlt
	}
	if update.SSHUser != "" {
		base.SSHUser = update.SSHUser
	}
	if update.SSHUserAlt != "" {
		base.SSHUserAlt = update.SSHUserAlt
	}
	if update.URL != "" {
		base.URL = update.URL
	}
	if update.DesktopURL != "" {
		base.DesktopURL = update.DesktopURL
	}
	if update.ArchiveAfter != nil {
		base.ArchiveAfter = update.ArchiveAfter
	}
	if update.ExpiresAt != nil {
		base.ExpiresAt = update.ExpiresAt
	}
	if update.CreatedAt != nil {
		base.CreatedAt = update.CreatedAt
	}
	if update.UpdatedAt != nil {
		base.UpdatedAt = update.UpdatedAt
	}
	return base
}

func decodeBox(data []byte) (boxData, error) {
	// ASCII renamed Box to Boat and renamed the CLI's JSON envelope from "box"
	// to "sandbox". Accept either so one Crabbox build works against both the
	// renamed CLI and older installs.
	var wrapped struct {
		Sandbox boxData `json:"sandbox"`
		Box     boxData `json:"box"`
	}
	if err := json.Unmarshal(data, &wrapped); err == nil {
		if strings.TrimSpace(wrapped.Sandbox.ID) != "" {
			return wrapped.Sandbox, nil
		}
		if strings.TrimSpace(wrapped.Box.ID) != "" {
			return wrapped.Box, nil
		}
	}
	var box boxData
	if err := json.Unmarshal(data, &box); err != nil {
		return boxData{}, fmt.Errorf("decode ascii-box box: %w", err)
	}
	return box, nil
}

func decodeBoxes(data []byte, requireComplete bool) ([]boxData, error) {
	if requireComplete {
		duplicate, err := core.JSONHasDuplicateKeys(json.NewDecoder(bytes.NewReader(data)))
		if err != nil || duplicate {
			return nil, fmt.Errorf("ascii-box inventory is malformed or has duplicate fields")
		}
	}
	var wrapped struct {
		Sandboxes []boxData `json:"sandboxes"`
		Boxes     []boxData `json:"boxes"`
		PageInfo  struct {
			HasMore    bool   `json:"hasMore"`
			NextCursor string `json:"nextCursor"`
		} `json:"pageInfo"`
	}
	if err := json.Unmarshal(data, &wrapped); err == nil {
		// An empty but present array is a complete, empty inventory, so keep
		// nil-vs-empty significant when choosing between the two envelopes.
		// Reconcile both envelopes rather than choosing one. A transitional CLI
		// can report a resource under only one of them, and callers treat this
		// inventory as proof that a Box is really gone, so dropping either side
		// could authorize removing the claim of a Box that still exists.
		inventory := wrapped.Sandboxes
		if wrapped.Boxes != nil {
			if inventory == nil {
				inventory = wrapped.Boxes
			} else {
				inventory = reconcileBoxEnvelopes(inventory, wrapped.Boxes)
			}
		}
		if inventory != nil {
			if requireComplete && (wrapped.PageInfo.HasMore || wrapped.PageInfo.NextCursor != "") {
				return nil, fmt.Errorf("ascii-box inventory is paginated; cannot prove complete absence")
			}
			return completeBoxes(inventory)
		}
	}
	var boxes []boxData
	if err := json.Unmarshal(data, &boxes); err != nil {
		return nil, fmt.Errorf("decode ascii-box boxes: %w", err)
	}
	if boxes == nil {
		return nil, fmt.Errorf("ascii-box inventory response is missing boxes")
	}
	return completeBoxes(boxes)
}

// Union by identity, preserving order and merging the two reports of the same
// Box so neither envelope's fields are lost.
func reconcileBoxEnvelopes(primary, secondary []boxData) []boxData {
	merged := make([]boxData, 0, len(primary)+len(secondary))
	index := make(map[string]int, len(primary)+len(secondary))
	for _, group := range [][]boxData{primary, secondary} {
		for _, box := range group {
			id := strings.TrimSpace(box.ID)
			if at, ok := index[id]; ok && id != "" {
				merged[at] = mergeBox(merged[at], box)
				continue
			}
			if id != "" {
				index[id] = len(merged)
			}
			merged = append(merged, box)
		}
	}
	return merged
}

func completeBoxes(boxes []boxData) ([]boxData, error) {
	seen := make(map[string]bool, len(boxes))
	for _, box := range boxes {
		if !concreteBoxID(box.ID) || seen[box.ID] {
			return nil, fmt.Errorf("ascii-box inventory contains invalid or duplicate Box IDs")
		}
		seen[box.ID] = true
	}
	return boxes, nil
}

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type HetznerClient struct {
	Token   string
	Client  *http.Client
	BaseURL string
}

type HetznerHTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Detail     string
}

func (e HetznerHTTPError) Error() string {
	return fmt.Sprintf("hetzner %s %s: http %d: %s", e.Method, e.Path, e.StatusCode, e.Detail)
}

func IsHetznerNotFound(err error) bool {
	var httpErr HetznerHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

// privateNet carries a server's private-network IP from any provider. It
// implements UnmarshalJSON so it accepts:
//
//   - Hetzner's array shape (best-effort: IPv4.IP is taken from the first
//     attachment, dropped if the array is empty)
//   - The legacy struct shape `{"ipv4": {"ip": "..."}}` (kept for backward
//     compatibility with anything that JSON-marshals a Server via tools or
//     test fixtures)
//
// Azure / Proxmox set this field directly in Go (no JSON involved), so they
// are unaffected — see azure.go:903, proxmox.go:605.
type privateNet struct {
	IPv4 struct {
		IP string `json:"ip"`
	} `json:"ipv4"`
}

type ServerTypeInfo struct {
	Name         string `json:"name"`
	Architecture string `json:"architecture,omitempty"`
}

type ServerLocationInfo struct {
	Name string `json:"name"`
}

type ServerImageInfo struct {
	Architecture string `json:"architecture"`
}

func (p *privateNet) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	// Hetzner array shape — best effort: take the first attachment's IP.
	if trimmed[0] == '[' {
		var attachments []struct {
			IP string `json:"ip"`
		}
		if err := json.Unmarshal(data, &attachments); err != nil {
			return fmt.Errorf("private_net array: %w", err)
		}
		if len(attachments) > 0 {
			p.IPv4.IP = attachments[0].IP
		}
		return nil
	}
	// Legacy struct shape.
	type raw privateNet
	var r raw
	if err := json.Unmarshal(data, &r); err != nil {
		return fmt.Errorf("private_net struct: %w", err)
	}
	*p = privateNet(r)
	return nil
}

type Server struct {
	coordinatorCreatedAt string
	legacyProvider       bool
	LifetimePolicy       *LeaseLifetimePolicy `json:"lifetimePolicy,omitempty"`
	CloudID              string
	Provider             string
	HostID               string
	ImmutableID          string `json:"-"` // Provider-generated identity for same-name replacement checks.
	claimSnapshot        leaseClaim
	claimSnapshotSet     bool
	claimSnapshotExists  bool
	ID                   int64             `json:"id"`
	Name                 string            `json:"name"`
	Status               string            `json:"status"`
	Labels               map[string]string `json:"labels"`
	ProviderMetadata     map[string]any    `json:"provider_metadata,omitempty"`
	ImageEvidence        *ImageEvidence    `json:"imageEvidence,omitempty"`
	PublicNet            struct {
		IPv4 struct {
			IP string `json:"ip"`
		} `json:"ipv4"`
	} `json:"public_net"`
	// PrivateNet is set by Azure / Proxmox via direct field assignment
	// (azure.go:903, proxmox.go:605) and, on the Hetzner code path, via JSON
	// unmarshal of the API response. Hetzner returns `private_net` as an array
	// of network attachments (per docs.hetzner.cloud/#servers-get-all-servers),
	// while the original shape modeled it as a single struct — a mismatch that
	// crashed every Hetzner call with `cannot unmarshal array into Go struct
	// field`. The named `privateNet` type below absorbs both shapes:
	// best-effort populates IPv4.IP from the first array entry, and accepts
	// the legacy struct shape so direct field assignment in Azure / Proxmox
	// keeps the field shape unchanged for callers.
	PrivateNet privateNet          `json:"private_net"`
	ServerType ServerTypeInfo      `json:"server_type"`
	Location   *ServerLocationInfo `json:"location,omitempty"`
	Image      *ServerImageInfo    `json:"image,omitempty"`

	AzureUserAssignedIdentityIDs []string `json:"-"` // Observed VM attachments, never inferred from tags.
}

type HetznerImage struct {
	ID           int64             `json:"id"`
	Type         string            `json:"type"`
	Status       string            `json:"status"`
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Architecture string            `json:"architecture"`
	Labels       map[string]string `json:"labels"`
	CreatedFrom  *struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"created_from"`
}

type SSHKey struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"public_key"`
}

func (s Server) DisplayID() string {
	if s.CloudID != "" {
		return s.CloudID
	}
	return fmt.Sprint(s.ID)
}

func newHetznerClient() (*HetznerClient, error) {
	token := os.Getenv("HCLOUD_TOKEN")
	if token == "" {
		token = os.Getenv("HETZNER_TOKEN")
	}
	if token == "" {
		return nil, Exit(3, "HCLOUD_TOKEN or HETZNER_TOKEN is required")
	}
	return &HetznerClient{Token: token, Client: &http.Client{Timeout: 60 * time.Second}, BaseURL: "https://api.hetzner.cloud/v1"}, nil
}

func NewHetznerClient() (*HetznerClient, error) {
	return newHetznerClient()
}

func (c *HetznerClient) do(ctx context.Context, method, path string, body any, out any) error {
	var r io.Reader
	if body != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
		r = &buf
	}
	baseURL := strings.TrimRight(c.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.hetzner.cloud/v1"
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HetznerHTTPError{Method: method, Path: path, StatusCode: resp.StatusCode, Detail: summarizeJSON(data)}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return err
		}
	}
	return nil
}

func (c *HetznerClient) ListCrabboxServers(ctx context.Context) ([]Server, error) {
	var res struct {
		Servers []Server `json:"servers"`
	}
	q := url.Values{}
	q.Set("label_selector", "crabbox=true")
	q.Set("per_page", "100")
	err := c.do(ctx, http.MethodGet, "/servers?"+q.Encode(), nil, &res)
	return res.Servers, err
}

func (c *HetznerClient) EnsureSSHKey(ctx context.Context, name, publicKey string) (SSHKey, bool, error) {
	var list struct {
		SSHKeys []SSHKey `json:"ssh_keys"`
	}
	q := url.Values{}
	q.Set("name", name)
	if err := c.do(ctx, http.MethodGet, "/ssh_keys?"+q.Encode(), nil, &list); err != nil {
		return SSHKey{}, false, err
	}
	for _, key := range list.SSHKeys {
		if key.Name == name {
			if strings.TrimSpace(key.PublicKey) != strings.TrimSpace(publicKey) {
				return SSHKey{}, false, Exit(3, "hetzner ssh key %q exists with different public key", name)
			}
			return key, false, nil
		}
	}
	q = url.Values{}
	q.Set("per_page", "100")
	if err := c.do(ctx, http.MethodGet, "/ssh_keys?"+q.Encode(), nil, &list); err != nil {
		return SSHKey{}, false, err
	}
	for _, key := range list.SSHKeys {
		if strings.TrimSpace(key.PublicKey) == strings.TrimSpace(publicKey) {
			return key, false, nil
		}
	}

	body := map[string]any{
		"name":       name,
		"public_key": publicKey,
		"labels": map[string]string{
			"crabbox":    "true",
			"created_by": "crabbox",
		},
	}
	var created struct {
		SSHKey SSHKey `json:"ssh_key"`
	}
	if err := c.do(ctx, http.MethodPost, "/ssh_keys", body, &created); err != nil {
		return SSHKey{}, false, err
	}
	return created.SSHKey, true, nil
}

func (c *HetznerClient) DeleteSSHKey(ctx context.Context, name string) error {
	var list struct {
		SSHKeys []SSHKey `json:"ssh_keys"`
	}
	q := url.Values{}
	q.Set("name", name)
	if err := c.do(ctx, http.MethodGet, "/ssh_keys?"+q.Encode(), nil, &list); err != nil {
		return err
	}
	for _, key := range list.SSHKeys {
		if key.Name == name {
			return c.do(ctx, http.MethodDelete, fmt.Sprintf("/ssh_keys/%d", key.ID), nil, nil)
		}
	}
	return nil
}

func (c *HetznerClient) CreateServer(ctx context.Context, cfg Config, publicKey, leaseID, slug string, keep bool) (Server, error) {
	name := LeaseProviderName(leaseID, slug)
	if cfg.Tailscale.Enabled && cfg.Tailscale.Hostname == "" {
		cfg.Tailscale.Hostname = RenderTailscaleHostname(cfg.Tailscale.HostnameTemplate, leaseID, slug, cfg.Provider)
	}
	now := time.Now().UTC()
	labels := DirectLeaseLabels(cfg, leaseID, slug, "hetzner", "", keep, now)
	cfg = WithGuestLeaseExpiry(cfg, labels)
	userData, err := hetznerUserData(hetznerCloudInit(cfg, publicKey))
	if err != nil {
		return Server{}, err
	}
	body := map[string]any{
		"name":               name,
		"server_type":        cfg.ServerType,
		"image":              cfg.Image,
		"location":           cfg.Location,
		"labels":             labels,
		"ssh_keys":           []string{cfg.ProviderKey},
		"user_data":          userData,
		"start_after_create": true,
		"public_net": map[string]any{
			"enable_ipv4": true,
			"enable_ipv6": false,
		},
	}
	var res struct {
		Server Server `json:"server"`
	}
	if err := c.do(ctx, http.MethodPost, "/servers", body, &res); err != nil {
		return Server{}, err
	}
	return res.Server, nil
}

func (c *HetznerClient) CreateServerWithFallback(ctx context.Context, cfg Config, publicKey, leaseID, slug string, keep bool, logf func(string, ...any)) (Server, Config, error) {
	candidates := HetznerServerTypeCandidatesForConfig(cfg)
	if len(candidates) == 0 && cfg.ServerTypeExplicit && cfg.ServerType != "" {
		candidates = []string{cfg.ServerType}
	}
	if err := validateProvisioningCandidates(cfg, candidates); err != nil {
		return Server{}, cfg, err
	}
	attempts := make([]ProvisioningCandidate, 0, len(candidates))
	for i, serverType := range candidates {
		next := cfg
		next.ServerType = serverType
		attempt := ProvisioningCandidate{Config: next, FailureLabel: serverType}
		if i > 0 {
			attempt.FallbackMessage = fmt.Sprintf("fallback provisioning type=%s after quota/capacity rejection\n", serverType)
		}
		attempts = append(attempts, attempt)
	}
	return ProvisionServerCandidates(ctx, cfg, attempts, ServerProvisioner{
		Create: func(ctx context.Context, next Config) (Server, error) {
			return c.CreateServer(ctx, next, publicKey, leaseID, slug, keep)
		},
		CanRetry: isRetryableProvisioningError,
	}, logf)
}

func isRetryableProvisioningError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "dedicated_core_limit") ||
		strings.Contains(s, "resource_limit_exceeded") ||
		strings.Contains(s, "server_type_not_available") ||
		strings.Contains(s, "location_not_available")
}

func joinErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	msg := make([]string, 0, len(errs))
	for _, err := range errs {
		msg = append(msg, err.Error())
	}
	return errors.New(strings.Join(msg, "; "))
}

func (c *HetznerClient) GetServer(ctx context.Context, id int64) (Server, error) {
	var res struct {
		Server Server `json:"server"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/servers/%d", id), nil, &res); err != nil {
		return Server{}, err
	}
	return res.Server, nil
}

func (c *HetznerClient) DeleteServer(ctx context.Context, id int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/servers/%d", id), nil, nil)
}

func (c *HetznerClient) CreateServerSnapshot(ctx context.Context, serverID int64, description string, labels map[string]string) (HetznerImage, error) {
	body := struct {
		Type        string            `json:"type"`
		Description string            `json:"description"`
		Labels      map[string]string `json:"labels"`
	}{Type: "snapshot", Description: description, Labels: labels}
	var res struct {
		Image HetznerImage `json:"image"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/servers/%d/actions/create_image", serverID), body, &res); err != nil {
		return HetznerImage{}, err
	}
	return res.Image, nil
}

func (c *HetznerClient) GetImage(ctx context.Context, imageID int64) (HetznerImage, error) {
	var res struct {
		Image HetznerImage `json:"image"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/images/%d", imageID), nil, &res); err != nil {
		return HetznerImage{}, err
	}
	return res.Image, nil
}

func (c *HetznerClient) DeleteImage(ctx context.Context, imageID int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/images/%d", imageID), nil, nil)
}

func (c *HetznerClient) SetLabels(ctx context.Context, id int64, labels map[string]string) error {
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/servers/%d", id), map[string]any{"labels": hetznerTailscaleLabels(labels)}, nil)
}

func summarizeJSON(data []byte) string {
	var parsed any
	if json.Unmarshal(data, &parsed) == nil {
		if b, err := json.Marshal(parsed); err == nil {
			data = b
		}
	}
	s := strings.TrimSpace(string(data))
	if len(s) > 500 {
		return s[:500] + "..."
	}
	return s
}

func SummarizeJSON(data []byte) string {
	return summarizeJSON(data)
}

// Diagnostics must never invalidate the same write that renews lifecycle labels.
func hetznerTailscaleLabels(labels map[string]string) map[string]string {
	out := cloneStringMap(labels)
	if value, ok := out["tailscale_error"]; ok && value != "" {
		out["tailscale_error"] = sanitizeProviderLabelValue(value)
	}
	if value, ok := out["tailscale_fqdn"]; ok {
		value = strings.TrimSuffix(value, ".")
		if len(value) > 63 {
			delete(out, "tailscale_fqdn")
		} else {
			out["tailscale_fqdn"] = value
		}
	}
	return out
}

package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openclaw/crabbox/internal/prefixbuffer"
)

type CoordinatorClient struct {
	portablePool           bool
	BaseURL                string
	Token                  string
	TokenCommand           []string
	Access                 AccessConfig
	Client                 *http.Client
	readRetryWriter        io.Writer
	ChildEnvDenylist       []string
	admissionAuth          *coordinatorAdmissionAuth
	checkpointSupportMu    sync.Mutex
	checkpointSupportKnown bool
	checkpointSupported    bool
}

// Admission and original-finish recovery retain this in-memory header binding.
type coordinatorAdmissionAuth struct {
	captured bool
	headers  http.Header
	err      error
}

func (c *CoordinatorClient) hasConfiguredAuth() bool {
	return c != nil && (strings.TrimSpace(c.Token) != "" || len(c.TokenCommand) > 0)
}

// Allow the coordinator's 30-minute provisioning budget plus a response margin.
const coordinatorHTTPTimeout = 31 * time.Minute
const coordinatorControlTimeout = 30 * time.Second
const coordinatorTokenCommandTimeout = 15 * time.Second
const maxCoordinatorTokenBytes = 16 * 1024

type CoordinatorHTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Message    string
	retryAfter time.Duration
	// Diagnostics alone cannot authorize creation-rejection output.
	responseComplete        bool
	responseUnredirected    bool
	creationRejectionReason string
}

func (e CoordinatorHTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("coordinator %s %s: http %d: %s", e.Method, e.Path, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("coordinator %s %s: http %d", e.Method, e.Path, e.StatusCode)
}

func coordinatorResponseErrorCode(err error, status int) string {
	var httpErr CoordinatorHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != status {
		return ""
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(httpErr.Message), &body) != nil {
		return ""
	}
	return body.Error
}

type CoordinatorLeasePolicy struct {
	DefaultTTLSeconds         int    `json:"defaultTTLSeconds"`
	DefaultIdleTimeoutSeconds int    `json:"defaultIdleTimeoutSeconds"`
	MaxTTLSeconds             int    `json:"maxTTLSeconds"`
	Extension                 string `json:"extension"`
	AutoExtend                string `json:"autoExtend"`
	RuntimeExtension          bool   `json:"runtimeExtension"`
}

type CoordinatorLease struct {
	RuntimeAdapterDeleteRequestedAt string `json:"runtimeAdapterDeleteRequestedAt,omitempty"`

	PricingFallback              *CoordinatorPriceFallback          `json:"pricingFallback,omitempty"`
	LeasePolicy                  *CoordinatorLeasePolicy            `json:"leasePolicy,omitempty"`
	PolicyNotice                 string                             `json:"policyNotice,omitempty"`
	ImageEvidence                *ImageEvidence                     `json:"imageEvidence,omitempty"`
	LifetimePolicy               *LeaseLifetimePolicy               `json:"lifetimePolicy,omitempty"`
	CreationEvents               []CreationEvent                    `json:"creationEvents,omitempty"`
	ID                           string                             `json:"id"`
	Slug                         string                             `json:"slug,omitempty"`
	Provider                     string                             `json:"provider"`
	Lifecycle                    string                             `json:"lifecycle,omitempty"`
	RuntimeAdapterID             string                             `json:"runtimeAdapterID,omitempty"`
	RuntimeWorkspaceID           string                             `json:"runtimeAdapterWorkspaceID,omitempty"`
	RuntimeRegistrationID        string                             `json:"runtimeAdapterRegistrationID,omitempty"`
	TargetOS                     string                             `json:"target,omitempty"`
	Architecture                 string                             `json:"architecture,omitempty"`
	WindowsMode                  string                             `json:"windowsMode,omitempty"`
	Desktop                      bool                               `json:"desktop,omitempty"`
	DesktopEnv                   string                             `json:"desktopEnv,omitempty"`
	Browser                      bool                               `json:"browser,omitempty"`
	Code                         bool                               `json:"code,omitempty"`
	Network                      *LeaseNetworkDiagnostics           `json:"network,omitempty"`
	Tailscale                    *TailscaleMetadata                 `json:"tailscale,omitempty"`
	Region                       string                             `json:"region,omitempty"`
	ProviderProject              string                             `json:"providerProject,omitempty"`
	Owner                        string                             `json:"owner"`
	Org                          string                             `json:"org"`
	Share                        *CoordinatorShare                  `json:"share,omitempty"`
	Profile                      string                             `json:"profile"`
	Class                        string                             `json:"class"`
	Pond                         string                             `json:"pond,omitempty"`
	ExposedPorts                 []string                           `json:"exposedPorts,omitempty"`
	ServerType                   string                             `json:"serverType"`
	RequestedServerType          string                             `json:"requestedServerType,omitempty"`
	HostID                       string                             `json:"hostId,omitempty"`
	HostIDCompat                 string                             `json:"hostID,omitempty"`
	Market                       string                             `json:"market,omitempty"`
	ProvisioningAttempts         []ProvisioningAttempt              `json:"provisioningAttempts,omitempty"`
	Image                        *CoordinatorLeaseImage             `json:"image,omitempty"`
	ProvisioningTiming           *CoordinatorProvisioningTiming     `json:"provisioningTiming,omitempty"`
	CapacityHints                []CapacityHint                     `json:"capacityHints,omitempty"`
	ServerID                     int64                              `json:"serverID"`
	CloudID                      string                             `json:"cloudID"`
	ServerName                   string                             `json:"serverName"`
	Host                         string                             `json:"host"`
	SSHUser                      string                             `json:"sshUser"`
	SSHPort                      string                             `json:"sshPort"`
	SSHJump                      *SSHJump                           `json:"sshJump,omitempty"`
	SSHHostKey                   string                             `json:"sshHostKey,omitempty"`
	ProviderAccessExpiresAt      string                             `json:"providerAccessExpiresAt,omitempty"`
	SSHFallbackPorts             []string                           `json:"sshFallbackPorts,omitempty"`
	WorkRoot                     string                             `json:"workRoot"`
	Keep                         bool                               `json:"keep"`
	State                        string                             `json:"state"`
	TTLSeconds                   int                                `json:"ttlSeconds,omitempty"`
	IdleTimeoutSeconds           int                                `json:"idleTimeoutSeconds,omitempty"`
	CreatedAt                    string                             `json:"createdAt,omitempty"`
	UpdatedAt                    string                             `json:"updatedAt,omitempty"`
	LastTouchedAt                string                             `json:"lastTouchedAt,omitempty"`
	ExpiresAt                    string                             `json:"expiresAt"`
	Telemetry                    *LeaseTelemetry                    `json:"telemetry,omitempty"`
	TelemetryHistory             []*LeaseTelemetry                  `json:"telemetryHistory,omitempty"`
	CleanupAttempts              int                                `json:"cleanupAttempts,omitempty"`
	CleanupStatus                string                             `json:"cleanupStatus,omitempty"`
	ProviderCleanup              *ProviderCleanupEvidence           `json:"providerCleanup,omitempty"`
	CleanupStartedAt             string                             `json:"cleanupStartedAt,omitempty"`
	CleanupClaimExpiresAt        string                             `json:"cleanupClaimExpiresAt,omitempty"`
	CleanupFailedAt              string                             `json:"cleanupFailedAt,omitempty"`
	CleanupCompletedAt           string                             `json:"cleanupCompletedAt,omitempty"`
	CleanupError                 string                             `json:"cleanupError,omitempty"`
	CleanupRefusedSince          string                             `json:"cleanupRefusedSince,omitempty"`
	CleanupBlockedAt             string                             `json:"cleanupBlockedAt,omitempty"`
	DeferredCleanupBlocked       *CoordinatorDeferredCleanupBlocked `json:"deferredCleanupBlocked,omitempty"`
	CleanupRetryAt               string                             `json:"cleanupRetryAt,omitempty"`
	ProviderKeyCleanupPending    bool                               `json:"providerKeyCleanupPending,omitempty"`
	ProviderKeyCleanupID         string                             `json:"providerKeyCleanupID,omitempty"`
	ProvisioningRequestStartedAt string                             `json:"provisioningRequestStartedAt,omitempty"`
	ReleaseDeletesServer         *bool                              `json:"releaseDeletesServer,omitempty"`
	FailureError                 string                             `json:"failureError,omitempty"`
	ProvisioningPhase            string                             `json:"provisioningPhase,omitempty"`
	ProvisioningResourceMayExist *bool                              `json:"provisioningResourceMayExist,omitempty"`
	ProvisioningFailureRetryable *bool                              `json:"provisioningFailureRetryable,omitempty"`
	ProviderMetadata             map[string]any                     `json:"providerMetadata,omitempty"`
}

// LeaseNetworkDiagnostics retains broker records, not live ingress observations.
// Pointers preserve unknown fields separately from explicit false or empty values.
type LeaseNetworkDiagnostics struct {
	SSHSourceCIDRs         *[]string `json:"sshSourceCIDRs,omitempty"`
	SSHPinnedSourceCIDRs   *[]string `json:"sshPinnedSourceCIDRs,omitempty"`
	SSHSourceCIDRsComplete *bool     `json:"sshSourceCIDRsComplete,omitempty"`
	AWSSecurityGroupID     *string   `json:"awsSecurityGroupID,omitempty"`
	AWSSecurityGroupName   *string   `json:"awsSecurityGroupName,omitempty"`
	AWSSubnetID            *string   `json:"awsSubnetID,omitempty"`
	AWSPrivate             *bool     `json:"awsPrivate,omitempty"`
}

// ProviderCleanupEvidence is recorded broker evidence, not a live provider observation.
type ProviderCleanupEvidence struct {
	Version           int                          `json:"version"`
	Provider          string                       `json:"provider"`
	LeaseID           string                       `json:"leaseID"`
	ServerID          int64                        `json:"serverID"`
	DispatchStartedAt string                       `json:"dispatchStartedAt,omitempty"`
	DeleteNotFoundAt  string                       `json:"deleteNotFoundAt,omitempty"`
	Action            *ProviderCleanupAction       `json:"action,omitempty"`
	Confirmation      *ProviderCleanupConfirmation `json:"confirmation,omitempty"`
}

type ProviderCleanupAction struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}

type ProviderCleanupConfirmation struct {
	Method string `json:"method"`
	At     string `json:"at"`
}

type CoordinatorCanceledCreateAttestation struct {
	Version          int    `json:"version"`
	RequestedLeaseID string `json:"requestedLeaseID"`
	CreateAttemptID  string `json:"createAttemptID"`
	State            string `json:"state"`
}

type CoordinatorCanceledCreateResult struct {
	CanceledCreate CoordinatorCanceledCreateAttestation `json:"canceledCreate"`
	Lease          *CoordinatorLease                    `json:"lease,omitempty"`
}

type CoordinatorLeaseImage struct {
	ID         string `json:"id"`
	Source     string `json:"source"`
	Provider   string `json:"provider,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Region     string `json:"region,omitempty"`
	SourceID   string `json:"sourceID,omitempty"`
	PromotedAt string `json:"promotedAt,omitempty"`
	Revision   string `json:"revision,omitempty"`
}

type CoordinatorProvisioningTiming struct {
	RequestMs      int64                          `json:"requestMs"`
	NetworkReadyMs int64                          `json:"networkReadyMs,omitempty"`
	BootstrapMs    int64                          `json:"bootstrapMs,omitempty"`
	TotalMs        int64                          `json:"totalMs"`
	Phases         []CoordinatorProvisioningPhase `json:"phases,omitempty"`
}

type CoordinatorProvisioningPhase struct {
	Name string `json:"name"`
	Ms   int64  `json:"ms"`
}

func (timing *CoordinatorProvisioningTiming) UnmarshalJSON(data []byte) error {
	var raw struct {
		RequestMs      int64           `json:"requestMs"`
		NetworkReadyMs int64           `json:"networkReadyMs"`
		BootstrapMs    int64           `json:"bootstrapMs"`
		TotalMs        int64           `json:"totalMs"`
		Phases         json.RawMessage `json:"phases"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		*timing = CoordinatorProvisioningTiming{}
		return err
	}
	*timing = CoordinatorProvisioningTiming{
		RequestMs:      raw.RequestMs,
		NetworkReadyMs: raw.NetworkReadyMs,
		BootstrapMs:    raw.BootstrapMs,
		TotalMs:        raw.TotalMs,
		Phases:         decodeCoordinatorProvisioningPhases(raw.Phases),
	}
	return nil
}

func decodeCoordinatorProvisioningPhases(data json.RawMessage) []CoordinatorProvisioningPhase {
	if len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}
	var raw []struct {
		Name json.RawMessage `json:"name"`
		Ms   json.RawMessage `json:"ms"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	phases := make([]CoordinatorProvisioningPhase, 0, len(raw))
	for _, phase := range raw {
		var name string
		if err := json.Unmarshal(phase.Name, &name); err != nil {
			return nil
		}
		var ms int64
		if err := json.Unmarshal(phase.Ms, &ms); err != nil || ms <= 0 {
			return nil
		}
		phases = append(phases, CoordinatorProvisioningPhase{Name: name, Ms: ms})
	}
	return phases
}

type CoordinatorLeaseRegistration struct {
	Slug                  string   `json:"slug,omitempty"`
	Provider              string   `json:"provider"`
	TargetOS              string   `json:"target"`
	WindowsMode           string   `json:"windowsMode,omitempty"`
	Desktop               bool     `json:"desktop,omitempty"`
	DesktopEnv            string   `json:"desktopEnv,omitempty"`
	Browser               bool     `json:"browser,omitempty"`
	Code                  bool     `json:"code,omitempty"`
	CloudID               string   `json:"cloudID,omitempty"`
	ServerID              int64    `json:"serverID,omitempty"`
	ServerName            string   `json:"serverName,omitempty"`
	ServerType            string   `json:"serverType,omitempty"`
	Host                  string   `json:"host"`
	SSHUser               string   `json:"sshUser,omitempty"`
	SSHPort               string   `json:"sshPort,omitempty"`
	SSHFallbackPorts      []string `json:"sshFallbackPorts,omitempty"`
	WorkRoot              string   `json:"workRoot,omitempty"`
	Profile               string   `json:"profile,omitempty"`
	Class                 string   `json:"class,omitempty"`
	Pond                  string   `json:"pond,omitempty"`
	ExposedPorts          []string `json:"exposedPorts,omitempty"`
	TTLSeconds            int      `json:"ttlSeconds,omitempty"`
	IdleTimeoutSeconds    int      `json:"idleTimeoutSeconds,omitempty"`
	RuntimeAdapterID      string   `json:"runtimeAdapterID,omitempty"`
	RuntimeWorkspaceID    string   `json:"runtimeAdapterWorkspaceID,omitempty"`
	RuntimeRegistrationID string   `json:"runtimeAdapterRegistrationID,omitempty"`
}

type CoordinatorShareRole string

const (
	CoordinatorShareUse    CoordinatorShareRole = "use"
	CoordinatorShareManage CoordinatorShareRole = "manage"
)

type CoordinatorShare struct {
	Users     map[string]CoordinatorShareRole `json:"users,omitempty"`
	Org       CoordinatorShareRole            `json:"org,omitempty"`
	UpdatedAt string                          `json:"updatedAt,omitempty"`
	UpdatedBy string                          `json:"updatedBy,omitempty"`
}

type ProvisioningAttempt struct {
	DurationMS int64  `json:"durationMs,omitempty"`
	Region     string `json:"region,omitempty"`
	ServerType string `json:"serverType"`
	Market     string `json:"market,omitempty"`
	Category   string `json:"category,omitempty"`
	Message    string `json:"message"`
}

type CapacityHint struct {
	Code         string   `json:"code"`
	Message      string   `json:"message"`
	Action       string   `json:"action,omitempty"`
	Region       string   `json:"region,omitempty"`
	Market       string   `json:"market,omitempty"`
	Class        string   `json:"class,omitempty"`
	ServerType   string   `json:"serverType,omitempty"`
	RegionsTried []string `json:"regionsTried,omitempty"`
}

type CoordinatorMachine struct {
	ID         CoordinatorID     `json:"id"`
	Provider   string            `json:"provider"`
	CloudID    string            `json:"cloudID"`
	Name       string            `json:"name"`
	Status     string            `json:"status"`
	ServerType string            `json:"serverType"`
	Host       string            `json:"host"`
	Labels     map[string]string `json:"labels"`
}

// CoordinatorDeferredCleanupBlocked is diagnostic evidence, never deletion authority.
type CoordinatorDeferredCleanupBlocked struct {
	Name      string `json:"name"`
	Error     string `json:"error"`
	BlockedAt string `json:"blockedAt"`
	// RetryingAt means an explicit stop re-armed this candidate and retries continue.
	RetryingAt string `json:"retryingAt,omitempty"`
}

type CoordinatorLeaseCloudAudit struct {
	LeaseID                string                             `json:"leaseID"`
	Slug                   string                             `json:"slug,omitempty"`
	Provider               string                             `json:"provider"`
	State                  string                             `json:"state"`
	TargetOS               string                             `json:"target,omitempty"`
	Owner                  string                             `json:"owner"`
	Org                    string                             `json:"org"`
	Region                 string                             `json:"region,omitempty"`
	CloudID                string                             `json:"cloudID"`
	Host                   string                             `json:"host,omitempty"`
	ServerType             string                             `json:"serverType,omitempty"`
	ExpiresAt              string                             `json:"expiresAt,omitempty"`
	CleanupAttempts        int                                `json:"cleanupAttempts,omitempty"`
	CleanupError           string                             `json:"cleanupError,omitempty"`
	CleanupRetryAt         string                             `json:"cleanupRetryAt,omitempty"`
	CleanupBlockedAt       string                             `json:"cleanupBlockedAt,omitempty"`
	DeferredCleanupBlocked *CoordinatorDeferredCleanupBlocked `json:"deferredCleanupBlocked,omitempty"`
	CloudStatus            string                             `json:"cloudStatus"`
	CloudState             string                             `json:"cloudState,omitempty"`
	CloudHost              string                             `json:"cloudHost,omitempty"`
	CloudServerType        string                             `json:"cloudServerType,omitempty"`
	Message                string                             `json:"message,omitempty"`
}

type CoordinatorUsageResolutionRequest struct {
	Kind      string   `json:"kind"`
	AmountUSD *float64 `json:"amountUSD,omitempty"`
	Reason    string   `json:"reason"`
}

type CoordinatorUsageResolution struct {
	Kind      string  `json:"kind"`
	AmountUSD float64 `json:"amountUSD"`
	Reason    string  `json:"reason"`
	Actor     string  `json:"actor"`
	Timestamp string  `json:"timestamp"`
}

type CoordinatorUsageResolutionResponse struct {
	LeaseID     string                       `json:"leaseID"`
	Resolutions []CoordinatorUsageResolution `json:"resolutions"`
}

type CoordinatorUsageResponse struct {
	Usage  CoordinatorUsageSummary `json:"usage"`
	Limits CoordinatorCostLimits   `json:"limits"`
}

type CoordinatorCapacityResponse struct {
	Owner          string `json:"owner"`
	ActiveLeases   int    `json:"activeLeases"`
	EffectiveLimit int    `json:"effectiveLimit"`
	ObservedAt     string `json:"observedAt"`
	*CoordinatorCapacityAdmission
}

// A nil extension preserves the response from coordinators with owner-only capacity.
type CoordinatorCapacityAdmission struct {
	Fleet      CoordinatorCapacityDimension `json:"fleet"`
	Org        CoordinatorOrgCapacity       `json:"org"`
	Admissible bool                         `json:"admissible"`
	BlockedBy  *string                      `json:"blockedBy"`
}

type CoordinatorCapacityDimension struct {
	ActiveLeases int  `json:"activeLeases"`
	Limit        *int `json:"limit"`
}

type CoordinatorOrgCapacity struct {
	Key string `json:"key"`
	CoordinatorCapacityDimension
}

type CoordinatorMarketplaceStatusResponse struct {
	Marketplace CoordinatorMarketplaceStatus `json:"marketplace"`
	Owner       string                       `json:"owner,omitempty"`
	Org         string                       `json:"org,omitempty"`
}

type CoordinatorMarketplaceQuoteResponse struct {
	Quote       CoordinatorMarketplaceQuote  `json:"quote"`
	Marketplace CoordinatorMarketplaceStatus `json:"marketplace"`
	Owner       string                       `json:"owner,omitempty"`
	Org         string                       `json:"org,omitempty"`
}

type CoordinatorWhoami struct {
	Owner          string `json:"owner"`
	Org            string `json:"org"`
	Auth           string `json:"auth"`
	Admin          bool   `json:"admin,omitempty"`
	TokenExpiresAt string `json:"tokenExpiresAt,omitempty"`
}

type CoordinatorProviderReadiness struct {
	Provider   string        `json:"provider"`
	Configured bool          `json:"configured"`
	Missing    []string      `json:"missing,omitempty"`
	Message    string        `json:"message,omitempty"`
	Checks     []DoctorCheck `json:"checks,omitempty"`
}

type CoordinatorImage struct {
	ID                   string                           `json:"id"`
	Name                 string                           `json:"name"`
	State                string                           `json:"state"`
	Provider             string                           `json:"provider,omitempty"`
	Kind                 string                           `json:"kind,omitempty"`
	Region               string                           `json:"region,omitempty"`
	AccountID            string                           `json:"accountId,omitempty"`
	Project              string                           `json:"project,omitempty"`
	ResourceID           string                           `json:"resourceID,omitempty"`
	ResourceUniqueID     string                           `json:"resourceUniqueId,omitempty"`
	SnapshotIDs          []string                         `json:"snapshotIds,omitempty"`
	Snapshots            []string                         `json:"snapshots,omitempty"`
	Direct               bool                             `json:"direct,omitempty"`
	Target               string                           `json:"target,omitempty"`
	OSImage              string                           `json:"os,omitempty"`
	WindowsMode          string                           `json:"windowsMode,omitempty"`
	ServerType           string                           `json:"serverType,omitempty"`
	Architecture         string                           `json:"architecture,omitempty"`
	PromotedAt           string                           `json:"promotedAt,omitempty"`
	Revision             string                           `json:"revision,omitempty"`
	FastSnapshotRestores []CoordinatorFastSnapshotRestore `json:"fastSnapshotRestores,omitempty"`
	Capabilities         *imageCapabilities               `json:"capabilities,omitempty"`
	CatalogOnly          bool                             `json:"catalogOnly,omitempty"`
	VariantSelectors     *imageVariantSelectors           `json:"variantSelectors,omitempty"`
	managedCheckpoint    *coordinatorCheckpoint
	captureEstablished   bool
}

type CoordinatorImageDefaultState struct {
	State    string                              `json:"state"`
	ImageID  string                              `json:"imageId,omitempty"`
	Revision string                              `json:"revision,omitempty"`
	Aliases  []CoordinatorImageDefaultAliasState `json:"aliases,omitempty"`
}

type CoordinatorImageDefaultAliasState struct {
	Alias string          `json:"alias"`
	State string          `json:"state"`
	Image json.RawMessage `json:"image,omitempty"`
}

type CoordinatorImagePromotionResult struct {
	Image    *CoordinatorImage            `json:"image,omitempty"`
	Previous CoordinatorImageDefaultState `json:"previous"`
}

type CoordinatorFastSnapshotRestore struct {
	SnapshotID            string `json:"snapshotID"`
	AvailabilityZone      string `json:"availabilityZone"`
	State                 string `json:"state,omitempty"`
	StateTransitionReason string `json:"stateTransitionReason,omitempty"`
}

type CoordinatorMacHost struct {
	ID               string            `json:"id"`
	State            string            `json:"state"`
	Region           string            `json:"region"`
	AvailabilityZone string            `json:"availabilityZone"`
	InstanceType     string            `json:"instanceType"`
	AutoPlacement    string            `json:"autoPlacement"`
	AllocationTime   string            `json:"allocationTime,omitempty"`
	ReleaseTime      string            `json:"releaseTime,omitempty"`
	Tags             map[string]string `json:"tags,omitempty"`
}

type CoordinatorMacHostOffering struct {
	Region           string `json:"region"`
	AvailabilityZone string `json:"availabilityZone"`
	InstanceType     string `json:"instanceType"`
}

type CoordinatorMacHostAllocationDryRun struct {
	Region           string `json:"region"`
	AvailabilityZone string `json:"availabilityZone"`
	InstanceType     string `json:"instanceType"`
	OK               bool   `json:"ok"`
	Message          string `json:"message"`
}

type CoordinatorMacHostQuota struct {
	ServiceCode string  `json:"serviceCode,omitempty"`
	QuotaCode   string  `json:"quotaCode"`
	QuotaName   string  `json:"quotaName"`
	Value       float64 `json:"value"`
	Adjustable  bool    `json:"adjustable,omitempty"`
	GlobalQuota bool    `json:"globalQuota,omitempty"`
	Unit        string  `json:"unit,omitempty"`
}

type CoordinatorAWSIdentity struct {
	Account      string                      `json:"account"`
	ARN          string                      `json:"arn"`
	UserID       string                      `json:"userId"`
	Region       string                      `json:"region"`
	PolicyTarget *CoordinatorAWSPolicyTarget `json:"policyTarget,omitempty"`
}

type CoordinatorAWSPolicyTarget struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Source string `json:"source"`
}

type CoordinatorImageRef struct {
	Provider               string
	Region                 string
	Project                string
	Kind                   string
	Target                 string
	OSImage                string
	ServerType             string
	Architecture           string
	FastSnapshotRestore    bool
	FastSnapshotRestoreAZs []string
	Capabilities           imageCapabilities
	CatalogOnly            bool
	VariantSelectors       imageVariantSelectors
}

type CoordinatorCatalogImageRetirement struct {
	ImageID string `json:"imageID"`
	Retired int    `json:"retired"`
}

type CoordinatorGitHubLoginStart struct {
	LoginID   string `json:"loginID"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt"`
}

type CoordinatorGitHubLoginPoll struct {
	Status         string `json:"status"`
	Token          string `json:"token,omitempty"`
	Owner          string `json:"owner,omitempty"`
	Org            string `json:"org,omitempty"`
	Login          string `json:"login,omitempty"`
	Provider       string `json:"provider,omitempty"`
	TokenExpiresAt string `json:"tokenExpiresAt,omitempty"`
	Error          string `json:"error,omitempty"`
}

type CoordinatorWebVNCTicket struct {
	Ticket    string `json:"ticket"`
	LeaseID   string `json:"leaseID"`
	ExpiresAt string `json:"expiresAt"`
}

type CoordinatorWebVNCCredentialHandoff struct {
	Ticket    string `json:"ticket"`
	ExpiresAt string `json:"expiresAt"`
}

type CoordinatorWebVNCViewerBootstrap struct {
	Ticket    string `json:"ticket"`
	LeaseID   string `json:"leaseID"`
	ExpiresAt string `json:"expiresAt"`
}

type CoordinatorWebVNCEvent struct {
	At     string `json:"at"`
	Event  string `json:"event"`
	Reason string `json:"reason,omitempty"`
}

type CoordinatorWebVNCStatus struct {
	RemoteRetirementProtocol int                      `json:"remoteRetirementProtocol,omitempty"`
	LeaseID                  string                   `json:"leaseID"`
	Slug                     string                   `json:"slug,omitempty"`
	BridgeConnected          bool                     `json:"bridgeConnected"`
	ViewerConnected          bool                     `json:"viewerConnected"`
	ViewerCount              int                      `json:"viewerCount,omitempty"`
	ObserverCount            int                      `json:"observerCount,omitempty"`
	AvailableViewerSlots     int                      `json:"availableViewerSlots,omitempty"`
	ControllerLabel          string                   `json:"controllerLabel,omitempty"`
	Command                  string                   `json:"command"`
	Message                  string                   `json:"message,omitempty"`
	Events                   []CoordinatorWebVNCEvent `json:"events,omitempty"`
}

type CoordinatorWebVNCReset struct {
	LeaseID            string                   `json:"leaseID"`
	Slug               string                   `json:"slug,omitempty"`
	BridgeWasConnected bool                     `json:"bridgeWasConnected"`
	ViewerWasConnected bool                     `json:"viewerWasConnected"`
	Command            string                   `json:"command"`
	Events             []CoordinatorWebVNCEvent `json:"events,omitempty"`
}

type CoordinatorEgressTicket struct {
	Ticket    string `json:"ticket"`
	LeaseID   string `json:"leaseID"`
	Role      string `json:"role"`
	SessionID string `json:"sessionID"`
	ExpiresAt string `json:"expiresAt"`
}

type CoordinatorEgressStatus struct {
	LeaseID         string   `json:"leaseID"`
	Slug            string   `json:"slug,omitempty"`
	Active          bool     `json:"active"`
	SessionID       string   `json:"sessionID,omitempty"`
	Profile         string   `json:"profile,omitempty"`
	Allow           []string `json:"allow,omitempty"`
	HostConnected   *bool    `json:"hostConnected,omitempty"`
	ClientConnected *bool    `json:"clientConnected,omitempty"`
	CreatedAt       string   `json:"createdAt,omitempty"`
	UpdatedAt       string   `json:"updatedAt,omitempty"`
}

type CoordinatorRunsResponse struct {
	Runs []CoordinatorRun `json:"runs"`
}

type CoordinatorRunResponse struct {
	Run CoordinatorRun `json:"run"`
}

type CoordinatorRunLeaseOwner struct {
	Owner string `json:"owner"`
	Org   string `json:"org"`
}

type CoordinatorRunSource struct {
	Repository string `json:"repository,omitempty"`
	Head       string `json:"head,omitempty"`
}

type CoordinatorRun struct {
	LegacySlugSHA256          string                     `json:"legacySlugSHA256,omitempty"`
	CommandSHA256             string                     `json:"commandSHA256,omitempty"`
	LeaseBinding              bool                       `json:"leaseBinding,omitempty"`
	EventAppendIdempotent     bool                       `json:"eventAppendIdempotent,omitempty"`
	AdmissionFailedBeforeWork bool                       `json:"admissionFailedBeforeWork,omitempty"`
	ID                        string                     `json:"id"`
	LeaseID                   string                     `json:"leaseID"`
	LeaseIDs                  []string                   `json:"leaseIDs,omitempty"`
	Slug                      string                     `json:"slug,omitempty"`
	Owner                     string                     `json:"owner"`
	Org                       string                     `json:"org"`
	LeaseOwners               []CoordinatorRunLeaseOwner `json:"leaseOwners,omitempty"`
	Provider                  string                     `json:"provider"`
	TargetOS                  string                     `json:"target,omitempty"`
	WindowsMode               string                     `json:"windowsMode,omitempty"`
	Class                     string                     `json:"class"`
	ServerType                string                     `json:"serverType"`
	Command                   []string                   `json:"command"`
	Label                     string                     `json:"label,omitempty"`
	Source                    *CoordinatorRunSource      `json:"source,omitempty"`
	State                     string                     `json:"state"`
	Phase                     string                     `json:"phase,omitempty"`
	ExitCode                  *int                       `json:"exitCode,omitempty"`
	SyncMs                    int64                      `json:"syncMs,omitempty"`
	CommandMs                 int64                      `json:"commandMs,omitempty"`
	DurationMs                int64                      `json:"durationMs,omitempty"`
	LogBytes                  int64                      `json:"logBytes"`
	LogTruncated              bool                       `json:"logTruncated"`
	LogEvicted                string                     `json:"logEvicted,omitempty"`
	CommandStatus             *int                       `json:"commandStatus,omitempty"`
	CleanupFailure            string                     `json:"cleanupFailure,omitempty"`
	BlockedStage              string                     `json:"blockedStage,omitempty"`
	RetryLikely               string                     `json:"retryLikely,omitempty"`
	Results                   *TestResultSummary         `json:"results,omitempty"`
	Telemetry                 *RunTelemetrySummary       `json:"telemetry,omitempty"`
	StartedAt                 string                     `json:"startedAt"`
	LastEventAt               string                     `json:"lastEventAt,omitempty"`
	EventCount                int                        `json:"eventCount,omitempty"`
	EndedAt                   string                     `json:"endedAt,omitempty"`
}

type CoordinatorRunEventsResponse struct {
	Events []CoordinatorRunEvent `json:"events"`
}

type CoordinatorExternalRunner struct {
	ID                   string `json:"id"`
	Provider             string `json:"provider,omitempty"`
	Status               string `json:"status,omitempty"`
	Repo                 string `json:"repo,omitempty"`
	Workflow             string `json:"workflow,omitempty"`
	Job                  string `json:"job,omitempty"`
	Ref                  string `json:"ref,omitempty"`
	CreatedAt            string `json:"createdAt,omitempty"`
	Created              string `json:"created,omitempty"`
	ActionsRepo          string `json:"actionsRepo,omitempty"`
	ActionsRunID         string `json:"actionsRunID,omitempty"`
	ActionsRunURL        string `json:"actionsRunURL,omitempty"`
	ActionsRunStatus     string `json:"actionsRunStatus,omitempty"`
	ActionsRunConclusion string `json:"actionsRunConclusion,omitempty"`
	ActionsWorkflowName  string `json:"actionsWorkflowName,omitempty"`
	ActionsWorkflowURL   string `json:"actionsWorkflowURL,omitempty"`
}

type CoordinatorExternalRunnerSyncResponse struct {
	Runners []CoordinatorExternalRunner `json:"runners"`
	Stale   []CoordinatorExternalRunner `json:"stale"`
}

type CoordinatorReadyPoolEntry struct {
	BorrowHardDeadline string                          `json:"borrowHardDeadline,omitempty"`
	Key                string                          `json:"key"`
	LeaseID            string                          `json:"leaseID"`
	State              string                          `json:"state"`
	Owner              string                          `json:"owner"`
	Org                string                          `json:"org"`
	Repo               string                          `json:"repo,omitempty"`
	Ref                string                          `json:"ref,omitempty"`
	Commit             string                          `json:"commit,omitempty"`
	Fingerprint        string                          `json:"fingerprint,omitempty"`
	CompatibilityKey   string                          `json:"compatibilityKey,omitempty"`
	Identity           *CoordinatorReadyPoolIdentityV1 `json:"identity,omitempty"`
	Image              string                          `json:"image,omitempty"`
	Provider           string                          `json:"provider,omitempty"`
	TargetOS           string                          `json:"target,omitempty"`
	WindowsMode        string                          `json:"windowsMode,omitempty"`
	Class              string                          `json:"class,omitempty"`
	ServerType         string                          `json:"serverType,omitempty"`
	SSHHost            string                          `json:"sshHost,omitempty"`
	SSHUser            string                          `json:"sshUser,omitempty"`
	SSHPort            string                          `json:"sshPort,omitempty"`
	WorkRoot           string                          `json:"workRoot,omitempty"`
	BorrowedBy         string                          `json:"borrowedBy,omitempty"`
	BorrowedAt         string                          `json:"borrowedAt,omitempty"`
	BorrowHeartbeatAt  string                          `json:"borrowHeartbeatAt,omitempty"`
	BorrowExpiresAt    string                          `json:"borrowExpiresAt,omitempty"`
	BorrowToken        string                          `json:"borrowToken,omitempty"`
	LastReadyAt        string                          `json:"lastReadyAt,omitempty"`
	LastUsedAt         string                          `json:"lastUsedAt,omitempty"`
	LastResult         string                          `json:"lastResult,omitempty"`
	FailureCount       int                             `json:"failureCount,omitempty"`
	CreatedAt          string                          `json:"createdAt"`
	UpdatedAt          string                          `json:"updatedAt"`
	ExpiresAt          string                          `json:"expiresAt"`
}

type CoordinatorReadyPoolImageIdentity struct {
	Provider string `json:"provider"`
	Scope    string `json:"scope"`
	ID       string `json:"id"`
}

type CoordinatorReadyPoolIdentityV1 struct {
	Schema             string                            `json:"schema"`
	Image              CoordinatorReadyPoolImageIdentity `json:"image"`
	Architecture       string                            `json:"architecture"`
	SeedDigest         string                            `json:"seedDigest"`
	CacheCompatibility string                            `json:"cacheCompatibility"`
}

type CoordinatorReadyPoolResponse struct {
	Grant        *CoordinatorPoolGrant     `json:"grant,omitempty"`
	BorrowToken  string                    `json:"borrowToken,omitempty"`
	ReceiptToken string                    `json:"receiptToken,omitempty"`
	Entry        CoordinatorReadyPoolEntry `json:"entry"`
	Lease        CoordinatorLease          `json:"lease"`
}

type CoordinatorReadyPoolFillClaim struct {
	Token            string         `json:"token"`
	Key              string         `json:"key"`
	CompatibilityKey string         `json:"compatibilityKey,omitempty"`
	Criteria         map[string]any `json:"criteria"`
	CreatedAt        string         `json:"createdAt"`
	ExpiresAt        string         `json:"expiresAt"`
}

type CoordinatorReadyPoolCapacityCounts struct {
	Ready       int `json:"ready"`
	Busy        int `json:"busy"`
	Draining    int `json:"draining"`
	Quarantined int `json:"quarantined"`
	Stale       int `json:"stale"`
	InFlight    int `json:"inFlight"`
}

type CoordinatorReadyPoolCounters struct {
	BorrowRequests      int    `json:"borrowRequests"`
	WarmHits            int    `json:"warmHits"`
	WarmMisses          int    `json:"warmMisses"`
	FillClaimsCreated   int    `json:"fillClaimsCreated"`
	FillClaimsCompleted int    `json:"fillClaimsCompleted"`
	BorrowHeartbeats    int    `json:"borrowHeartbeats"`
	Quarantined         int    `json:"quarantined"`
	StalePruned         int    `json:"stalePruned"`
	UpdatedAt           string `json:"updatedAt"`
}

type CoordinatorReadyPoolReconcileResponse struct {
	Desired struct {
		Key              string         `json:"key"`
		CompatibilityKey string         `json:"compatibilityKey,omitempty"`
		Criteria         map[string]any `json:"criteria"`
		MinReady         int            `json:"minReady"`
		MaxReady         int            `json:"maxReady"`
		CreatedAt        string         `json:"createdAt"`
		UpdatedAt        string         `json:"updatedAt"`
	} `json:"desired"`
	Counts      CoordinatorReadyPoolCapacityCounts `json:"counts"`
	Satisfied   bool                               `json:"satisfied"`
	Reconciling bool                               `json:"reconciling"`
	Capped      bool                               `json:"capped"`
	Claim       *CoordinatorReadyPoolFillClaim     `json:"claim,omitempty"`
	Counters    CoordinatorReadyPoolCounters       `json:"counters"`
}

type CoordinatorRunEventResponse struct {
	Event CoordinatorRunEvent `json:"event"`
}

type CoordinatorRunEvent struct {
	RunID       string `json:"runID"`
	Seq         int    `json:"seq"`
	Type        string `json:"type"`
	Phase       string `json:"phase,omitempty"`
	Stream      string `json:"stream,omitempty"`
	Message     string `json:"message,omitempty"`
	Data        string `json:"data,omitempty"`
	LeaseID     string `json:"leaseID,omitempty"`
	Slug        string `json:"slug,omitempty"`
	Provider    string `json:"provider,omitempty"`
	TargetOS    string `json:"target,omitempty"`
	WindowsMode string `json:"windowsMode,omitempty"`
	Class       string `json:"class,omitempty"`
	ServerType  string `json:"serverType,omitempty"`
	ExitCode    *int   `json:"exitCode,omitempty"`
	CreatedAt   string `json:"createdAt"`
}

type CoordinatorRunEventInput struct {
	ID          string `json:"id,omitempty"`
	Type        string `json:"type,omitempty"`
	Phase       string `json:"phase,omitempty"`
	Stream      string `json:"stream,omitempty"`
	Message     string `json:"message,omitempty"`
	Data        string `json:"data,omitempty"`
	LeaseID     string `json:"leaseID,omitempty"`
	Slug        string `json:"slug,omitempty"`
	Provider    string `json:"provider,omitempty"`
	TargetOS    string `json:"target,omitempty"`
	WindowsMode string `json:"windowsMode,omitempty"`
	Class       string `json:"class,omitempty"`
	ServerType  string `json:"serverType,omitempty"`
	ExitCode    *int   `json:"exitCode,omitempty"`
}

type CoordinatorArtifactUploadRequest struct {
	EvidenceScope string                           `json:"evidenceScope,omitempty"`
	Prefix        string                           `json:"prefix,omitempty"`
	Files         []CoordinatorArtifactUploadInput `json:"files"`
}

type CoordinatorArtifactUploadInput struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
}

type CoordinatorArtifactUploadResponse struct {
	Backend      string                           `json:"backend"`
	Bucket       string                           `json:"bucket"`
	Prefix       string                           `json:"prefix"`
	ExpiresAt    string                           `json:"expiresAt"`
	AccessPolicy string                           `json:"accessPolicy,omitempty"`
	Files        []CoordinatorArtifactUploadGrant `json:"files"`
}

type CoordinatorArtifactUploadGrant struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	Upload struct {
		Method    string            `json:"method"`
		URL       string            `json:"url"`
		Headers   map[string]string `json:"headers"`
		ExpiresAt string            `json:"expiresAt"`
	} `json:"upload"`
	URL          string `json:"url"`
	AccessPolicy string `json:"accessPolicy,omitempty"`
}

type TestResultSummary struct {
	Format      string        `json:"format"`
	Files       []string      `json:"files"`
	Suites      int           `json:"suites"`
	Tests       int           `json:"tests"`
	Failures    int           `json:"failures"`
	Errors      int           `json:"errors"`
	Skipped     int           `json:"skipped"`
	TimeSeconds float64       `json:"timeSeconds"`
	Failed      []TestFailure `json:"failed"`
}

type TestFailure struct {
	Suite     string `json:"suite"`
	Name      string `json:"name"`
	Classname string `json:"classname,omitempty"`
	File      string `json:"file,omitempty"`
	Message   string `json:"message,omitempty"`
	Type      string `json:"type,omitempty"`
	Kind      string `json:"kind"`
}

type CoordinatorUsageSummary struct {
	Month            string                       `json:"month"`
	Scope            string                       `json:"scope"`
	Owner            string                       `json:"owner,omitempty"`
	Org              string                       `json:"org,omitempty"`
	Leases           int                          `json:"leases"`
	ActiveLeases     int                          `json:"activeLeases"`
	RuntimeSeconds   int64                        `json:"runtimeSeconds"`
	EstimatedUSD     float64                      `json:"estimatedUSD"`
	ReservedUSD      float64                      `json:"reservedUSD"`
	CommittedUSD     *float64                     `json:"committedUSD,omitempty"`
	ByOwner          []CoordinatorUsageGroup      `json:"byOwner"`
	ByOrg            []CoordinatorUsageGroup      `json:"byOrg"`
	ByProvider       []CoordinatorUsageGroup      `json:"byProvider"`
	ByServerType     []CoordinatorUsageGroup      `json:"byServerType"`
	ByMachine        []CoordinatorUsageGroup      `json:"byMachine"`
	PricingFallbacks []CoordinatorPricingFallback `json:"pricingFallbacks,omitempty"`
}

type CoordinatorPricingFallback struct {
	CoordinatorPriceFallback
	Provider   string `json:"provider"`
	ServerType string `json:"serverType"`
	Leases     int    `json:"leases"`
}

type CoordinatorPriceFallback struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type CoordinatorUsageGroup struct {
	Key            string   `json:"key"`
	Label          string   `json:"label,omitempty"`
	CPUSeconds     *int64   `json:"cpuSeconds,omitempty"`
	Leases         int      `json:"leases"`
	ActiveLeases   int      `json:"activeLeases"`
	RuntimeSeconds int64    `json:"runtimeSeconds"`
	EstimatedUSD   float64  `json:"estimatedUSD"`
	ReservedUSD    float64  `json:"reservedUSD"`
	CommittedUSD   *float64 `json:"committedUSD,omitempty"`
}

type CoordinatorCostLimits struct {
	MaxActiveLeases                 int      `json:"maxActiveLeases"`
	MaxActiveLeasesPerOwner         int      `json:"maxActiveLeasesPerOwner"`
	MaxActiveLeasesPerOrg           int      `json:"maxActiveLeasesPerOrg"`
	CapacityAdminOwners             []string `json:"capacityAdminOwners,omitempty"`
	MaxActiveLeasesPerCapacityAdmin int      `json:"maxActiveLeasesPerCapacityAdmin,omitempty"`
	MaxMonthlyUSD                   float64  `json:"maxMonthlyUSD"`
	MaxMonthlyUSDPerOwner           float64  `json:"maxMonthlyUSDPerOwner"`
	MaxMonthlyUSDPerOrg             float64  `json:"maxMonthlyUSDPerOrg"`
}

type CoordinatorMarketplaceStatus struct {
	Enabled                 bool                             `json:"enabled"`
	Mode                    string                           `json:"mode"`
	Currency                string                           `json:"currency"`
	CreditUnit              string                           `json:"creditUnit"`
	RequireCreditsForLeases bool                             `json:"requireCreditsForLeases"`
	SupportedProviders      []string                         `json:"supportedProviders"`
	Features                CoordinatorMarketplaceFeatures   `json:"features"`
	Settlement              CoordinatorMarketplaceSettlement `json:"settlement"`
	DecisionsRequired       []string                         `json:"decisionsRequired"`
}

type CoordinatorMarketplaceFeatures struct {
	Quotes           bool `json:"quotes"`
	Bidding          bool `json:"bidding"`
	Payments         bool `json:"payments"`
	CreditLedger     bool `json:"creditLedger"`
	LeaseEnforcement bool `json:"leaseEnforcement"`
}

type CoordinatorMarketplaceSettlement struct {
	PaymentProvider    string `json:"paymentProvider"`
	LedgerProvider     string `json:"ledgerProvider"`
	ProviderSettlement string `json:"providerSettlement"`
}

type CoordinatorMarketplaceQuoteRequest struct {
	Provider   string   `json:"provider,omitempty"`
	Providers  []string `json:"providers,omitempty"`
	Class      string   `json:"class,omitempty"`
	ServerType string   `json:"serverType,omitempty"`
	Target     string   `json:"target,omitempty"`
	TTLSeconds int      `json:"ttlSeconds,omitempty"`
	MaxCredits float64  `json:"maxCredits,omitempty"`
	Strategy   string   `json:"strategy,omitempty"`
}

type CoordinatorMarketplaceQuote struct {
	ID          string                                 `json:"id"`
	Mode        string                                 `json:"mode"`
	Currency    string                                 `json:"currency"`
	CreditUnit  string                                 `json:"creditUnit"`
	Strategy    string                                 `json:"strategy"`
	TTLSeconds  int                                    `json:"ttlSeconds"`
	Candidates  []CoordinatorMarketplaceQuoteCandidate `json:"candidates"`
	Selected    *CoordinatorMarketplaceQuoteCandidate  `json:"selected,omitempty"`
	RoutingPlan []CoordinatorMarketplaceRouteTier      `json:"routingPlan,omitempty"`
	Warnings    []string                               `json:"warnings"`
}

type CoordinatorMarketplaceRouteTier struct {
	Priority int                                     `json:"priority"`
	Active   bool                                    `json:"active"`
	Members  []CoordinatorMarketplaceRouteTierMember `json:"members"`
}

type CoordinatorMarketplaceRouteTierMember struct {
	Provider   string  `json:"provider"`
	RouteKey   string  `json:"routeKey"`
	Weight     float64 `json:"weight"`
	RouteShare float64 `json:"routeShare"`
}

type CoordinatorMarketplaceQuoteCandidate struct {
	Provider          string  `json:"provider"`
	Target            string  `json:"target"`
	Class             string  `json:"class"`
	ServerType        string  `json:"serverType"`
	Priority          int     `json:"priority"`
	Weight            float64 `json:"weight"`
	TTLSeconds        int     `json:"ttlSeconds"`
	CostHourlyUSD     float64 `json:"costHourlyUSD"`
	RetailHourlyUSD   float64 `json:"retailHourlyUSD"`
	EstimatedCostUSD  float64 `json:"estimatedCostUSD"`
	Credits           float64 `json:"credits"`
	MarginUSD         float64 `json:"marginUSD"`
	RouteKey          string  `json:"routeKey"`
	Available         bool    `json:"available"`
	UnavailableReason string  `json:"unavailableReason,omitempty"`
	RouteShare        float64 `json:"routeShare,omitempty"`
}

type CoordinatorID string

func (id *CoordinatorID) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*id = CoordinatorID(s)
		return nil
	}
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		*id = CoordinatorID(fmt.Sprint(n))
		return nil
	}
	return fmt.Errorf("invalid coordinator id: %s", string(data))
}

func newCoordinatorClient(cfg Config) (*CoordinatorClient, bool, error) {
	if cfg.Coordinator == "" {
		return nil, false, nil
	}
	if err := validateCoordinatorCredentialDestination(cfg); err != nil {
		return nil, true, err
	}
	base, err := url.Parse(cfg.Coordinator)
	if err != nil {
		return nil, true, Exit(2, "invalid CRABBOX_COORDINATOR: %v", err)
	}
	if base.Scheme == "" || base.Host == "" {
		return nil, true, Exit(2, "CRABBOX_COORDINATOR must be an absolute URL")
	}
	base.Path = strings.TrimRight(base.Path, "/")
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	dialContext := dialer.DialContext
	if cfg.Provider == "aws" {
		// Public AWS SSH uses IPv4. Let the broker observe that source family
		// for HTTP and WebSocket access refreshes without changing its CIDR policy.
		dialContext = coordinatorIPv4FirstDialer(dialer)
	}
	return &CoordinatorClient{
		BaseURL:          strings.TrimRight(base.String(), "/"),
		Token:            cfg.CoordToken,
		TokenCommand:     append([]string(nil), cfg.CoordTokenCommand...),
		Access:           cfg.Access,
		ChildEnvDenylist: externalDesktopChildEnvDenylist(cfg, cfg.TargetOS),
		Client: &http.Client{
			Timeout: coordinatorHTTPTimeout,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         dialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				// Custom dialing otherwise disables HTTP/2 and its independent streams.
				ForceAttemptHTTP2:     true,
				ResponseHeaderTimeout: coordinatorHTTPTimeout,
				IdleConnTimeout:       90 * time.Second,
			},
		},
	}, true, nil
}

func coordinatorIPv4FirstDialer(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" {
			return dialer.DialContext(ctx, network, address)
		}
		ctx, cancel := context.WithTimeout(ctx, dialer.Timeout)
		defer cancel()
		// Match net.Dialer's default fallback delay; IPv6-only coordinators and
		// proxies remain reachable. No HTTP request is sent until dialing succeeds.
		preferredCtx, preferredCancel := context.WithTimeout(ctx, 300*time.Millisecond)
		conn, err := dialer.DialContext(preferredCtx, "tcp4", address)
		preferredCancel()
		if err == nil {
			return conn, nil
		}
		return dialer.DialContext(ctx, network, address)
	}
}

func (c *CoordinatorClient) CreateLeaseWithAttempt(ctx context.Context, cfg Config, publicKey string, keep bool, leaseID, slug, createAttemptID string) (CoordinatorLease, error) {
	return c.createLease(ctx, cfg, publicKey, keep, leaseID, slug, createAttemptID, false)
}

func (c *CoordinatorClient) EnsureLease(ctx context.Context, cfg Config, publicKey string, keep bool, leaseID, slug string) (CoordinatorLease, error) {
	return c.createLease(ctx, cfg, publicKey, keep, leaseID, slug, "", true)
}

func (c *CoordinatorClient) createLease(ctx context.Context, cfg Config, publicKey string, keep bool, leaseID, slug, createAttemptID string, fixed bool) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	provider, err := ProviderFor(cfg.Provider)
	if err != nil {
		return CoordinatorLease{}, err
	}
	cfg.Provider = provider.Spec().Name
	if err := validateResourceRequirements(cfg); err != nil {
		return CoordinatorLease{}, err
	}
	if slug == "" {
		slug = NewLeaseSlug(leaseID)
	}
	capacity := map[string]any{}
	if cfg.Capacity.MinVCPUs > 0 {
		capacity["minVCPUs"] = cfg.Capacity.MinVCPUs
	}
	if cfg.Capacity.MinMemoryMiB > 0 {
		capacity["minMemoryMiB"] = cfg.Capacity.MinMemoryMiB
	}
	if cfg.Capacity.Market != "" && cfg.Capacity.Market != "spot" {
		capacity["market"] = cfg.Capacity.Market
	}
	if cfg.Capacity.Strategy != "" && cfg.Capacity.Strategy != "most-available" {
		capacity["strategy"] = cfg.Capacity.Strategy
	}
	if cfg.Capacity.Fallback != "" && cfg.Capacity.Fallback != "on-demand-after-120s" {
		capacity["fallback"] = cfg.Capacity.Fallback
	}
	if len(cfg.Capacity.Regions) > 0 {
		capacity["regions"] = cfg.Capacity.Regions
	}
	if len(cfg.Capacity.AvailabilityZones) > 0 {
		capacity["availabilityZones"] = cfg.Capacity.AvailabilityZones
	}
	if !cfg.Capacity.Hints {
		capacity["hints"] = false
	}
	req := map[string]any{
		"leaseID":                         leaseID,
		"slug":                            slug,
		"profile":                         cfg.Profile,
		"provider":                        cfg.Provider,
		"serveMachine":                    cfg.Serve.Machine,
		"target":                          cfg.TargetOS,
		"windowsMode":                     cfg.WindowsMode,
		"desktop":                         cfg.Desktop,
		"desktopEnv":                      normalizedDesktopEnv(cfg.DesktopEnv),
		"browser":                         cfg.Browser,
		"code":                            cfg.Code,
		"tailscale":                       cfg.Tailscale.Enabled,
		"tailscaleTags":                   cfg.Tailscale.Tags,
		"tailscaleHostname":               cfg.Tailscale.Hostname,
		"tailscaleExitNode":               cfg.Tailscale.ExitNode,
		"tailscaleExitNodeAllowLanAccess": cfg.Tailscale.ExitNodeAllowLANAccess,
		"class":                           cfg.Class,
		"serverType":                      cfg.ServerType,
		"serverTypeExplicit":              cfg.ServerTypeExplicit,
		"hostId":                          cfg.HostID,
		"hostID":                          cfg.HostID,
		"location":                        cfg.Location,
		"image":                           cfg.Image,
		"awsRegion":                       cfg.AWSRegion,
		"awsAMI":                          cfg.AWSAMI,
		"awsSnapshot":                     cfg.AWSSnapshot,
		"awsSGID":                         cfg.AWSSGID,
		"awsSubnetID":                     cfg.AWSSubnetID,
		"awsProfile":                      cfg.AWSProfile,
		"awsRootGB":                       cfg.AWSRootGB,
		"awsSSHCIDRs":                     cfg.AWSSSHCIDRs,
		"awsSSHCIDRsPinned":               cfg.AWSSSHCIDRsPinned,
		"awsMacHostID":                    cfg.AWSMacHostID,
		"sshUser":                         cfg.SSHUser,
		"sshPort":                         cfg.SSHPort,
		"sshFallbackPorts":                cfg.SSHFallbackPorts,
		"providerKey":                     cfg.ProviderKey,
		"workRoot":                        cfg.WorkRoot,
		"ttlSeconds":                      int(cfg.TTL.Seconds()),
		"idleTimeoutSeconds":              int(cfg.IdleTimeout.Seconds()),
		"keep":                            keep,
		"sshPublicKey":                    publicKey,
		"pond":                            cfg.Pond,
		"exposedPorts":                    cfg.ExposedPorts,
	}
	if !fixed {
		req["createAttemptID"] = createAttemptID
	}
	if cfg.LifetimePolicy != nil {
		req["lifetimePolicy"] = cfg.LifetimePolicy
	}
	nativePlacement := false
	if policy, ok := provider.(CoordinatorArchitecturePolicy); ok {
		nativePlacement = policy.CoordinatorSelectsArchitecture()
	}
	if cfg.architectureExplicit || (!nativePlacement && cfg.Provider != "daytona") {
		req["architecture"] = effectiveArchitectureForConfig(cfg)
	}
	if len(capacity) > 0 {
		req["capacity"] = capacity
	}
	if !imageRequirementsEmpty(cfg.imageRequirements) {
		req["imageRequirements"] = cfg.imageRequirements
	}
	if cfg.osImageExplicit {
		req["os"] = cfg.OSImage
	}
	if cfg.Provider == "aws" && cfg.AWSStockImage {
		req["awsUseStockImage"] = true
	}
	if contributor, ok := provider.(ProviderCoordinatorRequest); ok {
		for key, value := range contributor.CoordinatorRequestFields(cfg) {
			req[key] = value
		}
	}
	addCoordinatorAzureFields(req, cfg)
	addCoordinatorGCPFields(req, cfg)
	method := http.MethodPost
	path := "/v1/leases"
	checkpointClaim, checkpointBacked := checkpointLeaseClaimFromContext(ctx)
	if cfg.awsRegionOnly && (!fixed || checkpointBacked || cfg.Provider != "aws" || cfg.AWSRegion == "") {
		return CoordinatorLease{}, Exit(2, "regional binding requires an AWS region and a fixed non-checkpoint lease")
	}
	if fixed {
		method = http.MethodPut
		path = "/v1/leases/" + url.PathEscape(leaseID)
	} else if !imageRequirementsEmpty(cfg.imageRequirements) {
		// Older coordinators do not have this route, so mixed-version use fails closed.
		path = "/v1/leases/capability-aware"
	}
	if hasCapacityMinimums(cfg) {
		if checkpointBacked {
			return CoordinatorLease{}, Exit(2, "resource requirements are unsupported for checkpoint forks")
		}
		path = "/v1/leases/resource-constrained"
		if fixed {
			path = "/v1/leases/" + url.PathEscape(leaseID) + "/resource-constrained"
		}
	}
	if checkpointBacked {
		switch cfg.Provider {
		case "aws":
			delete(req, "azureLocation")
			delete(req, "gcpZone")
			delete(req, "gcpProject")
		case "azure":
			delete(req, "awsRegion")
			delete(req, "gcpZone")
			delete(req, "gcpProject")
		case "gcp":
			delete(req, "awsRegion")
			delete(req, "azureLocation")
			req["gcpProject"] = cfg.GCP.Project
			req["gcpZone"] = cfg.GCP.Zone
		}
		req["checkpointID"] = checkpointClaim.CheckpointID
		req["checkpointUseClaim"] = checkpointClaim.Token
		path = "/v1/leases/from-checkpoint"
		if fixed {
			path = "/v1/leases/" + url.PathEscape(leaseID) + "/from-checkpoint"
		}
	}
	if cfg.awsPreservePromotedRoot {
		if cfg.Provider != "aws" || cfg.TargetOS != targetLinux || checkpointBacked || (fixed && !cfg.awsRegionOnly) ||
			cfg.AWSStockImage || cfg.AWSAMI != "" || cfg.AWSSnapshot != "" || cfg.AWSRootGB != 0 ||
			!imageRequirementsEmpty(cfg.imageRequirements) || hasCapacityMinimums(cfg) {
			return CoordinatorLease{}, Exit(2, "AWS image refresh requires automatic promoted image selection and root size on a managed Linux lease")
		}
		// Older coordinators reject this route before allocating a class-sized root.
		path += "/aws-image-refresh"
	} else if cfg.awsRegionOnly {
		// Older coordinators reject this route before creating a lease.
		path = "/v1/leases/" + url.PathEscape(leaseID) + "/region-bound"
	}
	err = c.doWithHeaders(ctx, method, path, req, &res, http.Header{"Prefer": {"respond-async"}})
	if err == nil && checkpointBacked && checkpointClaim.LeaseCreated != nil {
		checkpointClaim.LeaseCreated()
	}
	if checkpointBacked && checkpointRouteUnsupported(err) {
		return CoordinatorLease{}, c.checkpointOperationError(ctx, err)
	}
	return res.Lease, err
}

func (c *CoordinatorClient) RegisterLease(ctx context.Context, leaseID string, input CoordinatorLeaseRegistration) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	err := c.do(ctx, http.MethodPut, "/v1/leases/"+url.PathEscape(leaseID)+"/registration", input, &res)
	return res.Lease, err
}

func (c *CoordinatorClient) UpdateLeaseTailscaleForProvider(ctx context.Context, id, expectedProvider string, meta TailscaleMetadata) (CoordinatorLease, error) {
	return c.updateLeaseTailscaleForGeneration(ctx, id, expectedProvider, "", meta)
}

func (c *CoordinatorClient) updateLeaseTailscaleForGeneration(ctx context.Context, id, expectedProvider, expectedCreatedAt string, meta TailscaleMetadata) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	expectedProvider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return res.Lease, err
	}
	body := struct {
		TailscaleMetadata
		ExpectedProvider  string `json:"expectedProvider,omitempty"`
		ExpectedCreatedAt string `json:"expectedCreatedAt,omitempty"`
	}{TailscaleMetadata: meta, ExpectedProvider: expectedProvider, ExpectedCreatedAt: expectedCreatedAt}
	err = c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/tailscale", body, &res)
	return res.Lease, err
}

func (c *CoordinatorClient) GetLease(ctx context.Context, id string) (CoordinatorLease, error) {
	return c.getLease(ctx, id, "")
}

func (c *CoordinatorClient) GetLeaseWithAuthoritativeProviderMetadata(ctx context.Context, id string) (CoordinatorLease, error) {
	return c.getLease(ctx, id, "?providerMetadata=authoritative")
}

func (c *CoordinatorClient) getLease(ctx context.Context, id, query string) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	path := "/v1/leases/" + url.PathEscape(id) + query
	err := c.doRead(ctx, path, &res)
	return res.Lease, err
}

func (c *CoordinatorClient) LeaseShare(ctx context.Context, id string) (CoordinatorShare, error) {
	var res struct {
		Share CoordinatorShare `json:"share"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/leases/"+url.PathEscape(id)+"/share", nil, &res)
	return res.Share, err
}

func (c *CoordinatorClient) UpdateLeaseShare(ctx context.Context, id string, share CoordinatorShare) (CoordinatorShare, error) {
	var res struct {
		Share CoordinatorShare `json:"share"`
	}
	err := c.do(ctx, http.MethodPut, "/v1/leases/"+url.PathEscape(id)+"/share", share, &res)
	return res.Share, err
}

func (c *CoordinatorClient) DeleteLeaseShare(ctx context.Context, id, user string, org bool) (CoordinatorShare, error) {
	var res struct {
		Share CoordinatorShare `json:"share"`
	}
	body := map[string]any{}
	if strings.TrimSpace(user) != "" {
		body["user"] = strings.TrimSpace(user)
	}
	if org {
		body["org"] = true
	}
	err := c.do(ctx, http.MethodDelete, "/v1/leases/"+url.PathEscape(id)+"/share", body, &res)
	return res.Share, err
}

func (c *CoordinatorClient) ReleaseLease(ctx context.Context, id string, deleteServer bool) (CoordinatorLease, error) {
	return c.ReleaseLeaseForProvider(ctx, id, deleteServer, "")
}

func (c *CoordinatorClient) ReleaseLeaseForProvider(ctx context.Context, id string, deleteServer bool, expectedProvider string) (CoordinatorLease, error) {
	res, err := c.releaseLeaseForProvider(ctx, id, deleteServer, expectedProvider, nil)
	return res.Lease, err
}

type coordinatorLeaseReleaseResponse struct {
	Lease  CoordinatorLease `json:"lease"`
	Status string           `json:"status,omitempty"`
}

func (c *CoordinatorClient) releaseLeaseForProvider(ctx context.Context, id string, deleteServer bool, expectedProvider string, binding *coordinatorAdapterReleaseBinding) (coordinatorLeaseReleaseResponse, error) {
	var res coordinatorLeaseReleaseResponse
	expectedProvider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return res, err
	}
	body := map[string]any{"delete": deleteServer}
	if expectedProvider != "" {
		body["expectedProvider"] = expectedProvider
	}
	action := "release"
	if binding != nil {
		action = "adapter-release"
		body["expectedRuntimeAdapterBinding"] = binding
	}
	err = c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/"+action, body, &res)
	return res, err
}

func (c *CoordinatorClient) CancelLeaseCreate(ctx context.Context, id, createAttemptID string) (CoordinatorCanceledCreateResult, error) {
	var result CoordinatorCanceledCreateResult
	err := c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/cancel-create", map[string]any{"createAttemptID": createAttemptID}, &result)
	return result, err
}

func (c *CoordinatorClient) CompleteRuntimeAdapterDeleteForProvider(ctx context.Context, id, expectedProvider, adapterID, workspaceID, registrationID string) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	expectedProvider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return res.Lease, err
	}
	body := map[string]any{
		"runtimeAdapterDeleteCompletion": map[string]string{
			"adapterID":      adapterID,
			"workspaceID":    workspaceID,
			"registrationID": registrationID,
			"status":         "absent",
		},
	}
	if expectedProvider != "" {
		body["expectedProvider"] = expectedProvider
	}
	err = c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/release", body, &res)
	return res.Lease, err
}

func (c *CoordinatorClient) CompleteLegacyRuntimeAdapterDeleteForProvider(ctx context.Context, id, expectedProvider, adapterID, workspaceID string) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	expectedProvider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return res.Lease, err
	}
	body := map[string]any{
		"runtimeAdapterLegacyDeleteCompletion": map[string]string{
			"adapterID":   adapterID,
			"workspaceID": workspaceID,
			"status":      "absent",
		},
	}
	if expectedProvider != "" {
		body["expectedProvider"] = expectedProvider
	}
	err = c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/release", body, &res)
	return res.Lease, err
}

func (c *CoordinatorClient) TouchLeaseForProvider(ctx context.Context, id, expectedProvider string) (CoordinatorLease, error) {
	return c.heartbeatLease(ctx, id, expectedProvider, nil, nil)
}

func (c *CoordinatorClient) TouchLeaseWithTelemetryForProvider(ctx context.Context, id, expectedProvider string, telemetry *LeaseTelemetry) (CoordinatorLease, error) {
	return c.heartbeatLease(ctx, id, expectedProvider, nil, telemetry)
}

func (c *CoordinatorClient) UpdateLeaseIdleTimeoutForProvider(ctx context.Context, id, expectedProvider string, idleTimeout time.Duration) (CoordinatorLease, error) {
	return c.heartbeatLease(ctx, id, expectedProvider, &idleTimeout, nil)
}

func (c *CoordinatorClient) UpdateLeaseIdleTimeoutWithTelemetryForProvider(ctx context.Context, id, expectedProvider string, idleTimeout time.Duration, telemetry *LeaseTelemetry) (CoordinatorLease, error) {
	return c.heartbeatLease(ctx, id, expectedProvider, &idleTimeout, telemetry)
}

func (c *CoordinatorClient) heartbeatLease(ctx context.Context, id, expectedProvider string, idleTimeout *time.Duration, telemetry *LeaseTelemetry, extendWhileRunning ...bool) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	expectedProvider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return res.Lease, err
	}
	// A heartbeat can wait for provider access changes; callers bound periodic touches.
	err = c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/heartbeat", heartbeatRequestBody(expectedProvider, idleTimeout, telemetry, extendWhileRunning...), &res)
	return res.Lease, err
}

func heartbeatRequestBody(expectedProvider string, idleTimeout *time.Duration, telemetry *LeaseTelemetry, extendWhileRunning ...bool) map[string]any {
	body := map[string]any{}
	if len(extendWhileRunning) > 0 && extendWhileRunning[0] {
		body["extendWhileRunning"] = true
	}
	if expectedProvider != "" {
		body["expectedProvider"] = expectedProvider
	}
	if idleTimeout != nil && *idleTimeout > 0 {
		body["idleTimeoutSeconds"] = int(idleTimeout.Seconds())
	}
	if telemetry != nil {
		body["telemetry"] = telemetry
	}
	return body
}

func canonicalCoordinatorMutationProvider(expectedProvider string) (string, error) {
	if expectedProvider == "" {
		return "", nil
	}
	return canonicalProviderName(expectedProvider)
}

func (c *CoordinatorClient) Pool(ctx context.Context, cfg Config) ([]CoordinatorMachine, error) {
	var res struct {
		Machines []CoordinatorMachine `json:"machines"`
	}
	path := "/v1/pool"
	if cfg.Provider != "" {
		path += "?provider=" + url.QueryEscape(cfg.Provider)
	}
	err := c.doRead(ctx, path, &res)
	return res.Machines, err
}

func (c *CoordinatorClient) Leases(ctx context.Context, state string, limit int) ([]CoordinatorLease, error) {
	return c.listLeases(ctx, state, limit, "", "")
}

// CurrentLeases negotiates bounded summary pages. Older coordinators keep their
// existing newest-first list contract; report its actual 500-row server cap.
func (c *CoordinatorClient) CurrentLeases(ctx context.Context, provider string) ([]CoordinatorLease, bool, error) {
	var leases []CoordinatorLease
	truncated, err := c.visitLeasePages(ctx, coordinatorLeaseQuery{provider: provider, current: true}, func(page []CoordinatorLease, _ bool) error {
		leases = append(leases, page...)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	slices.SortStableFunc(leases, func(a, b CoordinatorLease) int { return strings.Compare(b.CreatedAt, a.CreatedAt) })
	return leases, truncated, nil
}

func (c *CoordinatorClient) listLeases(ctx context.Context, state string, limit int, view, provider string) ([]CoordinatorLease, error) {
	var res struct {
		Leases []CoordinatorLease `json:"leases"`
	}
	values := url.Values{}
	if view != "" {
		values.Set("view", view)
	}
	if provider != "" {
		values.Set("provider", provider)
	}
	if state != "" {
		values.Set("state", state)
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/leases"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doRead(ctx, path, &res)
	return res.Leases, err
}

func (c *CoordinatorClient) ReadyPools(ctx context.Context) ([]CoordinatorReadyPoolEntry, error) {
	var res struct {
		Pools []CoordinatorReadyPoolEntry `json:"pools"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/ready-pools", nil, &res)
	return res.Pools, err
}

func (c *CoordinatorClient) ReadyPool(ctx context.Context, key string) ([]CoordinatorReadyPoolEntry, error) {
	var res struct {
		Pool []CoordinatorReadyPoolEntry `json:"pool"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/ready-pools/"+url.PathEscape(key), nil, &res)
	return res.Pool, err
}

func (c *CoordinatorClient) RegisterReadyPoolLease(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.do(ctx, http.MethodPost, "/v1/ready-pools/"+url.PathEscape(key)+"/register", input, &res)
	return res, err
}

func (c *CoordinatorClient) CheckTypedReadyPoolSupport(ctx context.Context, key string) error {
	if c.portablePool {
		var response struct {
			Schema  string `json:"schema"`
			Renewal bool   `json:"renewal"`
		}
		err := c.do(ctx, http.MethodGet, "/v1/ready-pools/"+url.PathEscape(key)+"/capabilities-access", nil, &response)
		if err != nil {
			return fmt.Errorf("portable ready pools are unsupported: %w", err)
		}
		if response.Schema != "crabbox-pool-access/v1" || response.Renewal {
			return fmt.Errorf("unsupported portable pool access contract")
		}
		return nil
	}
	var res struct {
		Schema string `json:"schema"`
	}
	if err := c.doTypedReadyPool(ctx, http.MethodGet, key, "identity", nil, &res); err != nil {
		return err
	}
	if res.Schema != readyPoolIdentitySchemaV1 {
		return fmt.Errorf("coordinator returned unsupported ready-pool identity schema %q", res.Schema)
	}
	return nil
}

func (c *CoordinatorClient) GenerateReadyPoolIdentity(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolIdentityV1, error) {
	var res struct {
		Identity CoordinatorReadyPoolIdentityV1 `json:"identity"`
	}
	err := c.doTypedReadyPool(ctx, http.MethodPost, key, "identity", input, &res)
	if err == nil {
		err = validateReadyPoolIdentity(res.Identity)
	}
	return res.Identity, err
}

func (c *CoordinatorClient) RegisterTypedReadyPoolLease(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.doTypedReadyPool(ctx, http.MethodPost, key, "register-identity", input, &res)
	return res, err
}

func (c *CoordinatorClient) BorrowReadyPoolLease(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.do(ctx, http.MethodPost, "/v1/ready-pools/"+url.PathEscape(key)+"/borrow", input, &res)
	return res, err
}

func (c *CoordinatorClient) BorrowTypedReadyPoolLease(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.doTypedReadyPool(ctx, http.MethodPost, key, "borrow-identity", input, &res)
	return res, err
}

func (c *CoordinatorClient) HeartbeatReadyPoolBorrow(ctx context.Context, key, leaseID, borrowToken string) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.do(ctx, http.MethodPost, "/v1/ready-pools/"+url.PathEscape(key)+"/heartbeat", map[string]any{
		"leaseID":     leaseID,
		"borrowToken": borrowToken,
	}, &res)
	return res, err
}

func (c *CoordinatorClient) ReconcileReadyPool(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolReconcileResponse, error) {
	var res CoordinatorReadyPoolReconcileResponse
	err := c.do(ctx, http.MethodPost, "/v1/ready-pools/"+url.PathEscape(key)+"/reconcile", input, &res)
	return res, err
}

func (c *CoordinatorClient) ReconcileTypedReadyPool(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolReconcileResponse, error) {
	var res CoordinatorReadyPoolReconcileResponse
	err := c.doTypedReadyPool(ctx, http.MethodPost, key, "reconcile-identity", input, &res)
	return res, err
}

func (c *CoordinatorClient) ReleaseReadyPoolFillClaim(ctx context.Context, key, claimToken string) error {
	var res struct {
		Released bool `json:"released"`
	}
	return c.do(ctx, http.MethodPost, "/v1/ready-pools/"+url.PathEscape(key)+"/release-fill-claim", map[string]any{
		"claimToken": claimToken,
	}, &res)
}

func (c *CoordinatorClient) ReleaseTypedReadyPoolFillClaim(ctx context.Context, key, claimToken string) error {
	var res struct {
		Released bool `json:"released"`
	}
	return c.doTypedReadyPool(ctx, http.MethodPost, key, "release-fill-claim-identity", map[string]any{
		"claimToken": claimToken,
	}, &res)
}

func (c *CoordinatorClient) ReturnReadyPoolLease(ctx context.Context, key, leaseID, result, reason, borrowToken string) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	body := map[string]any{"leaseID": leaseID}
	if result != "" {
		body["result"] = result
	}
	if reason != "" {
		body["reason"] = reason
	}
	if borrowToken != "" {
		body["borrowToken"] = borrowToken
	}
	err := c.do(ctx, http.MethodPost, "/v1/ready-pools/"+url.PathEscape(key)+"/return", body, &res)
	return res, err
}

func (c *CoordinatorClient) ReturnTypedReadyPoolLease(ctx context.Context, key string, input map[string]any) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.doTypedReadyPool(ctx, http.MethodPost, key, "return-identity", input, &res)
	return res, err
}

func (c *CoordinatorClient) HeartbeatTypedReadyPoolBorrow(ctx context.Context, key, leaseID, borrowToken string) (CoordinatorReadyPoolResponse, error) {
	var res CoordinatorReadyPoolResponse
	err := c.doTypedReadyPool(ctx, http.MethodPost, key, "heartbeat-identity", map[string]any{
		"leaseID": leaseID, "borrowToken": borrowToken,
	}, &res)
	return res, err
}

func (c *CoordinatorClient) TypedReadyPool(ctx context.Context, key string) ([]CoordinatorReadyPoolEntry, error) {
	var res struct {
		Pool []CoordinatorReadyPoolEntry `json:"pool"`
	}
	err := c.doTypedReadyPool(ctx, http.MethodGet, key, "entries-identity", nil, &res)
	return res.Pool, err
}

func (c *CoordinatorClient) doTypedReadyPool(ctx context.Context, method, key, action string, body any, out any) error {
	if c.portablePool && strings.HasSuffix(action, "-identity") {
		action = strings.TrimSuffix(action, "-identity") + "-access"
	}
	err := c.do(ctx, method, "/v1/ready-pools/"+url.PathEscape(key)+"/"+action, body, out)
	if readyPoolCoordinatorRouteUnsupported(err) {
		return fmt.Errorf("typed ready pools are unsupported by this coordinator: %w", err)
	}
	return err
}

func (c *CoordinatorClient) Capacity(ctx context.Context) (CoordinatorCapacityResponse, error) {
	// Pointers distinguish an explicit zero (limit off) from a missing field.
	var payload struct {
		Owner          string `json:"owner"`
		ActiveLeases   *int   `json:"activeLeases"`
		EffectiveLimit *int   `json:"effectiveLimit"`
		ObservedAt     string `json:"observedAt"`
		*CoordinatorCapacityAdmission
	}
	if err := c.do(ctx, http.MethodGet, "/v1/capacity", nil, &payload); err != nil {
		var httpErr CoordinatorHTTPError
		if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
			return CoordinatorCapacityResponse{}, fmt.Errorf("capacity is unsupported by this coordinator: %w", err)
		}
		return CoordinatorCapacityResponse{}, err
	}
	observedAt, err := time.Parse(time.RFC3339Nano, payload.ObservedAt)
	if strings.TrimSpace(payload.Owner) == "" || payload.ActiveLeases == nil || *payload.ActiveLeases < 0 ||
		payload.EffectiveLimit == nil || *payload.EffectiveLimit < 0 || err != nil || !strings.HasSuffix(payload.ObservedAt, "Z") || observedAt.IsZero() {
		return CoordinatorCapacityResponse{}, fmt.Errorf("invalid capacity response from coordinator")
	}
	return CoordinatorCapacityResponse{
		Owner: payload.Owner, ActiveLeases: *payload.ActiveLeases,
		EffectiveLimit: *payload.EffectiveLimit, ObservedAt: payload.ObservedAt,
		CoordinatorCapacityAdmission: payload.CoordinatorCapacityAdmission,
	}, nil
}

func (c *CoordinatorClient) ResolveUsage(ctx context.Context, leaseID string, input CoordinatorUsageResolutionRequest) (CoordinatorUsageResolutionResponse, error) {
	var res CoordinatorUsageResolutionResponse
	err := c.do(ctx, http.MethodPost, "/v1/admin/leases/"+url.PathEscape(leaseID)+"/usage-resolution", input, &res)
	return res, err
}

func (c *CoordinatorClient) Usage(ctx context.Context, scope, owner, org, month string) (CoordinatorUsageResponse, error) {
	var res CoordinatorUsageResponse
	values := url.Values{}
	if scope != "" {
		values.Set("scope", scope)
	}
	if owner != "" {
		values.Set("owner", owner)
	}
	if org != "" {
		values.Set("org", org)
	}
	if month != "" {
		values.Set("month", month)
	}
	path := "/v1/usage"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.do(ctx, http.MethodGet, path, nil, &res)
	return res, err
}

func (c *CoordinatorClient) MarketplaceStatus(ctx context.Context) (CoordinatorMarketplaceStatusResponse, error) {
	var res CoordinatorMarketplaceStatusResponse
	err := c.do(ctx, http.MethodGet, "/v1/marketplace/status", nil, &res)
	return res, err
}

func (c *CoordinatorClient) MarketplaceQuote(ctx context.Context, input CoordinatorMarketplaceQuoteRequest) (CoordinatorMarketplaceQuoteResponse, error) {
	var res CoordinatorMarketplaceQuoteResponse
	err := c.do(ctx, http.MethodPost, "/v1/marketplace/quotes", input, &res)
	return res, err
}

func (c *CoordinatorClient) Whoami(ctx context.Context) (CoordinatorWhoami, error) {
	var res CoordinatorWhoami
	err := c.doRead(ctx, "/v1/whoami", &res)
	return res, err
}

func (c *CoordinatorClient) ProviderReadiness(ctx context.Context, cfg Config) (CoordinatorProviderReadiness, error) {
	var res CoordinatorProviderReadiness
	provider, err := ProviderFor(cfg.Provider)
	if err != nil {
		return res, err
	}
	values := url.Values{}
	values.Set("target", cfg.TargetOS)
	values.Set("windowsMode", cfg.WindowsMode)
	values.Set("class", cfg.Class)
	values.Set("serverType", cfg.ServerType)
	values.Set("serverTypeExplicit", strconv.FormatBool(cfg.ServerTypeExplicit))
	values.Set("market", cfg.Capacity.Market)
	values.Set("fallback", cfg.Capacity.Fallback)
	values.Set("region", cfg.AWSRegion)
	path := "/v1/providers/" + url.PathEscape(provider.Spec().Name) + "/readiness"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err = c.doRead(ctx, path, &res)
	return res, err
}

func (c *CoordinatorClient) StartGitHubLogin(ctx context.Context, pollSecretHash, provider, loopbackRedirectURI string) (CoordinatorGitHubLoginStart, error) {
	var res CoordinatorGitHubLoginStart
	body := map[string]any{
		"pollSecretHash":      pollSecretHash,
		"loopbackRedirectURI": loopbackRedirectURI,
	}
	if provider != "" {
		body["provider"] = provider
	}
	err := c.do(ctx, http.MethodPost, "/v1/auth/github/start", body, &res)
	return res, err
}

func (c *CoordinatorClient) PollGitHubLogin(ctx context.Context, loginID, pollSecret, browserConfirmation string) (CoordinatorGitHubLoginPoll, error) {
	var res CoordinatorGitHubLoginPoll
	body := map[string]any{
		"loginID":    loginID,
		"pollSecret": pollSecret,
	}
	if browserConfirmation != "" {
		body["browserConfirmation"] = browserConfirmation
	}
	err := c.do(ctx, http.MethodPost, "/v1/auth/github/poll", body, &res)
	return res, err
}

func (c *CoordinatorClient) CreateWebVNCTicket(ctx context.Context, leaseID string) (CoordinatorWebVNCTicket, error) {
	var res CoordinatorWebVNCTicket
	err := c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(leaseID)+"/webvnc/ticket", map[string]any{}, &res)
	return res, err
}

func (c *CoordinatorClient) CreateWebVNCCredentialHandoff(ctx context.Context, leaseID, username, password string) (CoordinatorWebVNCCredentialHandoff, error) {
	var res CoordinatorWebVNCCredentialHandoff
	err := c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(leaseID)+"/webvnc/handoff", map[string]string{
		"username": username,
		"password": password,
	}, &res)
	return res, err
}

func (c *CoordinatorClient) CreateWebVNCViewerBootstrap(ctx context.Context, leaseID, credentialHandoffTicket string, takeControl bool) (CoordinatorWebVNCViewerBootstrap, error) {
	var res CoordinatorWebVNCViewerBootstrap
	body := map[string]any{}
	if strings.TrimSpace(credentialHandoffTicket) != "" {
		body["credentialHandoffTicket"] = strings.TrimSpace(credentialHandoffTicket)
	}
	if takeControl {
		body["takeControl"] = true
	}
	err := c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(leaseID)+"/webvnc/viewer-bootstrap", body, &res)
	return res, err
}

func (c *CoordinatorClient) WebVNCStatus(ctx context.Context, leaseID string) (CoordinatorWebVNCStatus, error) {
	var res CoordinatorWebVNCStatus
	err := c.do(ctx, http.MethodGet, "/v1/leases/"+url.PathEscape(leaseID)+"/webvnc/status", nil, &res)
	return res, err
}

func (c *CoordinatorClient) ResetWebVNC(ctx context.Context, leaseID string) (CoordinatorWebVNCReset, error) {
	var res CoordinatorWebVNCReset
	err := c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(leaseID)+"/webvnc/reset", map[string]any{}, &res)
	return res, err
}

func (c *CoordinatorClient) CreateEgressTicket(ctx context.Context, leaseID, role, sessionID, profile string, allow []string) (CoordinatorEgressTicket, error) {
	var res CoordinatorEgressTicket
	body := map[string]any{
		"role": role,
	}
	if strings.TrimSpace(sessionID) != "" {
		body["sessionID"] = strings.TrimSpace(sessionID)
	}
	if strings.TrimSpace(profile) != "" {
		body["profile"] = strings.TrimSpace(profile)
	}
	if len(allow) > 0 {
		body["allow"] = allow
	}
	err := c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(leaseID)+"/egress/ticket", body, &res)
	return res, err
}

func (c *CoordinatorClient) EgressStatus(ctx context.Context, leaseID string) (CoordinatorEgressStatus, error) {
	var res CoordinatorEgressStatus
	err := c.do(ctx, http.MethodGet, "/v1/leases/"+url.PathEscape(leaseID)+"/egress/status", nil, &res)
	return res, err
}

// ActiveAdminLeases reads every active lease for pool orphan detection.
// The bool reports a possibly truncated response from a legacy coordinator.
func (c *CoordinatorClient) ActiveAdminLeases(ctx context.Context) ([]CoordinatorLease, bool, error) {
	var leases []CoordinatorLease
	truncated, err := c.visitLeasePages(ctx, coordinatorLeaseQuery{admin: true, state: "active"}, func(page []CoordinatorLease, _ bool) error {
		leases = append(leases, page...)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return leases, truncated, err
}

func (c *CoordinatorClient) AdminLease(ctx context.Context, id string) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	if err := c.doRead(ctx, "/v1/admin/leases/"+url.PathEscape(id), &res); err != nil {
		if isCoordinatorNotFound(err) {
			return CoordinatorLease{}, fmt.Errorf("verify the lease ID and coordinator version. The lease may be missing or the coordinator may not support exact lookup: %w", err)
		}
		return CoordinatorLease{}, err
	}
	if res.Lease.ID != id {
		return CoordinatorLease{}, Exit(1, "coordinator returned a different lease ID")
	}
	return res.Lease, nil
}

func (c *CoordinatorClient) AdminLeases(ctx context.Context, state, owner, org string, limit int) ([]CoordinatorLease, error) {
	var res struct {
		Leases []CoordinatorLease `json:"leases"`
	}
	values := url.Values{}
	if state != "" {
		values.Set("state", state)
	}
	if owner != "" {
		values.Set("owner", owner)
	}
	if org != "" {
		values.Set("org", org)
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/admin/leases"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doRead(ctx, path, &res)
	return res.Leases, err
}

func (c *CoordinatorClient) AdminLeaseAudit(ctx context.Context, state, provider, owner, org string, limit int) ([]CoordinatorLeaseCloudAudit, error) {
	var res struct {
		Audits []CoordinatorLeaseCloudAudit `json:"audits"`
	}
	values := url.Values{}
	if state != "" {
		values.Set("state", state)
	}
	if provider != "" {
		values.Set("provider", provider)
	}
	if owner != "" {
		values.Set("owner", owner)
	}
	if org != "" {
		values.Set("org", org)
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/admin/lease-audit"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doRead(ctx, path, &res)
	return res.Audits, err
}

func (c *CoordinatorClient) AdminReleaseLeaseForProvider(ctx context.Context, id string, deleteServer bool, expectedProvider string) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	expectedProvider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return res.Lease, err
	}
	body := map[string]any{"delete": deleteServer}
	if expectedProvider != "" {
		body["expectedProvider"] = expectedProvider
	}
	err = c.do(ctx, http.MethodPost, "/v1/admin/leases/"+url.PathEscape(id)+"/release", body, &res)
	return res.Lease, err
}

func (c *CoordinatorClient) AdminDeleteLease(ctx context.Context, id string) (CoordinatorLease, error) {
	var res struct {
		Lease CoordinatorLease `json:"lease"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/admin/leases/"+url.PathEscape(id)+"/delete", map[string]any{}, &res)
	return res.Lease, err
}

// AdminHostReservation reads or clears coordinator host associations without changing provider resources.
func (c *CoordinatorClient) AdminHostReservation(ctx context.Context, region, hostID string, clear, force bool) (json.RawMessage, error) {
	values := adminHostScopeValues(region, "")
	if clear && force {
		values.Set("force", "true")
	}
	method := http.MethodGet
	if clear {
		// Older coordinators dispatch any host DELETE suffix as a Dedicated Host release.
		method = http.MethodPost
	}
	path := "/v1/admin/hosts/" + url.PathEscape(hostID) + "/reservation?" + values.Encode()
	var result json.RawMessage
	err := c.do(ctx, method, path, nil, &result)
	return result, err
}

func (c *CoordinatorClient) AdminMacHosts(ctx context.Context, region, serverType, state string) ([]CoordinatorMacHost, error) {
	var res struct {
		Hosts []CoordinatorMacHost `json:"hosts"`
	}
	values := adminHostScopeValues(region, serverType)
	if state != "" {
		values.Set("state", state)
	}
	path := "/v1/admin/hosts"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	legacyPath := "/v1/admin/mac-hosts"
	if encoded := legacyMacHostValues(region, serverType, state).Encode(); encoded != "" {
		legacyPath += "?" + encoded
	}
	err := c.doWithLegacyFallback(ctx, http.MethodGet, path, legacyPath, nil, &res)
	return res.Hosts, err
}

func (c *CoordinatorClient) AdminAWSIdentity(ctx context.Context, region string) (CoordinatorAWSIdentity, error) {
	var res struct {
		Identity CoordinatorAWSIdentity `json:"identity"`
	}
	values := url.Values{"provider": []string{"aws"}}
	if region != "" {
		values.Set("region", region)
	}
	path := "/v1/admin/providers/identity"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	legacyPath := "/v1/admin/aws-identity"
	if region != "" {
		legacyPath += "?region=" + url.QueryEscape(region)
	}
	err := c.doWithLegacyFallback(ctx, http.MethodGet, path, legacyPath, nil, &res)
	return res.Identity, err
}

func (c *CoordinatorClient) AdminMacHostOfferings(ctx context.Context, region, serverType string) ([]CoordinatorMacHostOffering, error) {
	var res struct {
		Offerings []CoordinatorMacHostOffering `json:"offerings"`
	}
	values := adminHostScopeValues(region, serverType)
	path := "/v1/admin/hosts/offerings"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	legacyPath := "/v1/admin/mac-hosts/offerings"
	if encoded := legacyMacHostValues(region, serverType, "").Encode(); encoded != "" {
		legacyPath += "?" + encoded
	}
	err := c.doWithLegacyFallback(ctx, http.MethodGet, path, legacyPath, nil, &res)
	return res.Offerings, err
}

func (c *CoordinatorClient) AdminMacHostQuotas(ctx context.Context, region, serverType string) ([]CoordinatorMacHostQuota, error) {
	var res struct {
		Quotas []CoordinatorMacHostQuota `json:"quotas"`
	}
	values := adminHostScopeValues(region, serverType)
	path := "/v1/admin/hosts/quota"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	legacyPath := "/v1/admin/mac-hosts/quota"
	if encoded := legacyMacHostValues(region, serverType, "").Encode(); encoded != "" {
		legacyPath += "?" + encoded
	}
	err := c.doWithLegacyFallback(ctx, http.MethodGet, path, legacyPath, nil, &res)
	return res.Quotas, err
}

func (c *CoordinatorClient) AdminAllocateMacHost(ctx context.Context, region, serverType, availabilityZone string) ([]CoordinatorMacHost, error) {
	var res struct {
		Hosts []CoordinatorMacHost `json:"hosts"`
	}
	values := adminHostScopeValues(region, "")
	path := "/v1/admin/hosts"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	body := map[string]any{"type": serverType}
	if availabilityZone != "" {
		body["availabilityZone"] = availabilityZone
	}
	legacyPath := "/v1/admin/mac-hosts"
	if region != "" {
		legacyPath += "?region=" + url.QueryEscape(region)
	}
	err := c.doWithLegacyFallback(ctx, http.MethodPost, path, legacyPath, body, &res)
	return res.Hosts, err
}

func (c *CoordinatorClient) AdminDryRunAllocateMacHost(ctx context.Context, region, serverType, availabilityZone string) ([]CoordinatorMacHostAllocationDryRun, error) {
	var res struct {
		Checks []CoordinatorMacHostAllocationDryRun `json:"checks"`
	}
	values := adminHostScopeValues(region, "")
	path := "/v1/admin/hosts/dry-run"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	body := map[string]any{"type": serverType}
	if availabilityZone != "" {
		body["availabilityZone"] = availabilityZone
	}
	legacyPath := "/v1/admin/mac-hosts/dry-run"
	if region != "" {
		legacyPath += "?region=" + url.QueryEscape(region)
	}
	err := c.doWithLegacyFallback(ctx, http.MethodPost, path, legacyPath, body, &res)
	return res.Checks, err
}

func (c *CoordinatorClient) AdminReleaseMacHost(ctx context.Context, region, hostID string) ([]string, error) {
	var res struct {
		Released []string `json:"released"`
	}
	values := adminHostScopeValues(region, "")
	path := "/v1/admin/hosts/" + url.PathEscape(hostID)
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	legacyPath := "/v1/admin/mac-hosts/" + url.PathEscape(hostID)
	if region != "" {
		legacyPath += "?region=" + url.QueryEscape(region)
	}
	err := c.doWithLegacyFallback(ctx, http.MethodDelete, path, legacyPath, nil, &res)
	return res.Released, err
}

func adminHostScopeValues(region, serverType string) url.Values {
	values := url.Values{
		"provider": []string{"aws"},
		"target":   []string{targetMacOS},
	}
	if region != "" {
		values.Set("region", region)
	}
	if serverType != "" {
		values.Set("type", serverType)
	}
	return values
}

func legacyMacHostValues(region, serverType, state string) url.Values {
	values := url.Values{}
	if region != "" {
		values.Set("region", region)
	}
	if serverType != "" {
		values.Set("type", serverType)
	}
	if state != "" {
		values.Set("state", state)
	}
	return values
}

func (c *CoordinatorClient) doWithLegacyFallback(ctx context.Context, method, path, legacyPath string, body any, out any) error {
	err := c.do(ctx, method, path, body, out)
	if err == nil || !isCoordinatorNotFound(err) {
		return err
	}
	legacyErr := c.do(ctx, method, legacyPath, body, out)
	if legacyErr == nil || !isCoordinatorNotFound(legacyErr) {
		return legacyErr
	}
	return CoordinatorHTTPError{
		Method:     method,
		Path:       path,
		StatusCode: http.StatusNotFound,
		Message:    fmt.Sprintf("endpoint not found; legacy compatibility route %s also returned 404", legacyPath),
	}
}

func isCoordinatorNotFound(err error) bool {
	var httpErr CoordinatorHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

func readyPoolCoordinatorRouteUnsupported(err error) bool {
	var httpErr CoordinatorHTTPError
	return errors.As(err, &httpErr) &&
		(httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed)
}

func (c *CoordinatorClient) CreateImage(ctx context.Context, leaseID, name string, noReboot bool, strategies ...string) (CoordinatorImage, error) {
	var res struct {
		Image CoordinatorImage `json:"image"`
	}
	req := map[string]any{
		"leaseID":  leaseID,
		"name":     name,
		"noReboot": noReboot,
	}
	if len(strategies) > 0 && strings.TrimSpace(strategies[0]) != "" {
		req["strategy"] = strings.TrimSpace(strategies[0])
	}
	err := c.do(ctx, http.MethodPost, "/v1/images", req, &res)
	return res.Image, err
}

func (c *CoordinatorClient) Image(ctx context.Context, imageID string, refs ...CoordinatorImageRef) (CoordinatorImage, error) {
	var res struct {
		Image CoordinatorImage `json:"image"`
	}
	err := c.do(ctx, http.MethodGet, imagePath(imageID, "", refs...), nil, &res)
	return res.Image, err
}

func (c *CoordinatorClient) PromoteImage(ctx context.Context, imageID string, refs ...CoordinatorImageRef) (CoordinatorImage, error) {
	var res struct {
		Image CoordinatorImage `json:"image"`
	}
	action := "promote"
	if len(refs) > 0 && refs[0].CatalogOnly {
		action = "promote-catalog"
	}
	req := map[string]any{}
	if action == "promote-catalog" {
		req["variantSelectors"] = refs[0].VariantSelectors
	}
	err := c.do(ctx, http.MethodPost, imagePath(imageID, action, refs...), req, &res)
	if err != nil {
		if action == "promote-catalog" && isCoordinatorNotFound(err) {
			return CoordinatorImage{}, fmt.Errorf("coordinator does not support catalog-only image promotion; upgrade the coordinator before publishing variant images (%w)", err)
		}
		return CoordinatorImage{}, err
	}
	if action == "promote-catalog" {
		if !res.Image.CatalogOnly {
			return CoordinatorImage{}, fmt.Errorf("coordinator did not confirm catalog-only promotion for %s", imageID)
		}
		if res.Image.VariantSelectors == nil || !imageVariantSelectorsEqual(*res.Image.VariantSelectors, refs[0].VariantSelectors) {
			return CoordinatorImage{}, fmt.Errorf("coordinator did not confirm variant selectors for %s", imageID)
		}
	}
	return res.Image, nil
}

func (c *CoordinatorClient) PromoteImageCAS(ctx context.Context, imageID string, expected CoordinatorImageDefaultState, clear, retireExpectedCatalog bool, restorePrevious *CoordinatorImageDefaultState, refs ...CoordinatorImageRef) (CoordinatorImagePromotionResult, error) {
	var res CoordinatorImagePromotionResult
	req := map[string]any{"expectedCurrent": expected}
	if clear {
		req["clearDefault"] = true
	}
	if retireExpectedCatalog {
		req["retireExpectedCatalog"] = true
	}
	if restorePrevious != nil {
		req["restorePrevious"] = restorePrevious
	}
	err := c.do(ctx, http.MethodPost, imagePath(imageID, "promote-cas", refs...), req, &res)
	if isCoordinatorNotFound(err) {
		return res, fmt.Errorf("coordinator does not support transactional image promotion; upgrade the coordinator before publishing images (%w)", err)
	}
	if err == nil && (res.Previous.State == "" || (!clear && res.Image == nil)) {
		return res, fmt.Errorf("coordinator did not return a transactional image promotion receipt")
	}
	return res, err
}

func (c *CoordinatorClient) FastSnapshotRestoreStatus(ctx context.Context, imageID string, refs ...CoordinatorImageRef) (CoordinatorImage, error) {
	var res struct {
		Image                CoordinatorImage                 `json:"image"`
		FastSnapshotRestores []CoordinatorFastSnapshotRestore `json:"fastSnapshotRestores"`
	}
	err := c.do(ctx, http.MethodGet, imagePath(imageID, "fast-snapshot-restore", refs...), nil, &res)
	if len(res.Image.FastSnapshotRestores) == 0 && len(res.FastSnapshotRestores) > 0 {
		res.Image.FastSnapshotRestores = res.FastSnapshotRestores
	}
	return res.Image, err
}

func (c *CoordinatorClient) DeleteImage(ctx context.Context, imageID string, refs ...CoordinatorImageRef) error {
	return c.do(ctx, http.MethodDelete, imagePath(imageID, "", refs...), nil, nil)
}

func (c *CoordinatorClient) RetireCatalogImage(ctx context.Context, imageID string, refs ...CoordinatorImageRef) (CoordinatorCatalogImageRetirement, error) {
	var res CoordinatorCatalogImageRetirement
	err := c.do(ctx, http.MethodDelete, imagePath(imageID, "promote-catalog", refs...), nil, &res)
	if err != nil {
		if isCoordinatorNotFound(err) {
			return CoordinatorCatalogImageRetirement{}, fmt.Errorf("coordinator does not support catalog-only image retirement; upgrade the coordinator before unpublishing variant images (%w)", err)
		}
		return CoordinatorCatalogImageRetirement{}, err
	}
	return res, nil
}

func (c *CoordinatorClient) RetirePromotedImage(ctx context.Context, imageID string, refs ...CoordinatorImageRef) (CoordinatorCatalogImageRetirement, error) {
	var res CoordinatorCatalogImageRetirement
	err := c.do(ctx, http.MethodDelete, imagePath(imageID, "promote", refs...), nil, &res)
	if err != nil {
		if isCoordinatorNotFound(err) {
			return CoordinatorCatalogImageRetirement{}, fmt.Errorf("coordinator does not support image promotion retirement; upgrade the coordinator before unpublishing promoted images (%w)", err)
		}
		return CoordinatorCatalogImageRetirement{}, err
	}
	return res, nil
}

func imagePath(imageID, action string, refs ...CoordinatorImageRef) string {
	path := "/v1/images/" + url.PathEscape(imageID)
	if action != "" {
		path += "/" + url.PathEscape(action)
	}
	values := url.Values{}
	if len(refs) > 0 {
		ref := refs[0]
		if strings.TrimSpace(ref.Provider) != "" {
			values.Set("provider", strings.TrimSpace(ref.Provider))
		}
		if strings.TrimSpace(ref.Region) != "" {
			values.Set("region", strings.TrimSpace(ref.Region))
		}
		if strings.TrimSpace(ref.Project) != "" {
			values.Set("project", strings.TrimSpace(ref.Project))
		}
		if strings.TrimSpace(ref.Kind) != "" {
			values.Set("kind", strings.TrimSpace(ref.Kind))
		}
		if strings.TrimSpace(ref.Target) != "" {
			values.Set("target", strings.TrimSpace(ref.Target))
		}
		if strings.TrimSpace(ref.OSImage) != "" {
			values.Set("os", strings.TrimSpace(ref.OSImage))
		}
		if strings.TrimSpace(ref.ServerType) != "" {
			values.Set("serverType", strings.TrimSpace(ref.ServerType))
		}
		if strings.TrimSpace(ref.Architecture) != "" {
			values.Set("architecture", strings.TrimSpace(ref.Architecture))
		}
		if ref.FastSnapshotRestore {
			values.Set("fastSnapshotRestore", "true")
		}
		for _, zone := range ref.FastSnapshotRestoreAZs {
			if strings.TrimSpace(zone) != "" {
				values.Add("fsrAz", strings.TrimSpace(zone))
			}
		}
		if ref.Capabilities.OSVersion != "" {
			values.Set("osVersion", ref.Capabilities.OSVersion)
		}
		addSortedImageVersions(func(value string) { values.Add("sdk", value) }, ref.Capabilities.SDKs)
		addSortedImageVersions(func(value string) { values.Add("runtime", value) }, ref.Capabilities.Runtimes)
		if ref.Capabilities.Browser {
			values.Set("browser", "true")
		}
		if ref.Capabilities.WebView2 {
			values.Set("webview2", "true")
		}
		if ref.Capabilities.Desktop {
			values.Set("desktop", "true")
		}
	}
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path
}

func runAdmissionBody(leaseID string, cfg Config, command []string, label string, source CoordinatorRunSource) map[string]any {
	body := map[string]any{
		"leaseBinding":  true,
		"leaseID":       leaseID,
		"provider":      cfg.Provider,
		"target":        cfg.TargetOS,
		"windowsMode":   cfg.WindowsMode,
		"class":         cfg.Class,
		"serverType":    cfg.ServerType,
		"command":       []string{workloadCategory(command)},
		"commandSHA256": commandSHA256(command),
	}
	if source != (CoordinatorRunSource{}) {
		body["source"] = source
	}
	return body
}

func (c *CoordinatorClient) CreateRun(ctx context.Context, runID, leaseID string, cfg Config, command []string, label string, source CoordinatorRunSource) (CoordinatorRun, error) {
	body := runAdmissionBody(leaseID, cfg, command, label, source)
	// Only identity-bound admission is replayed, within the caller's deadline.
	ctx, cancel := context.WithTimeout(ctx, runAdmissionBudget)
	defer cancel()
	if binding := c.admissionAuth; binding != nil {
		if !binding.captured {
			binding.captured = true
			binding.headers = make(http.Header)
			authCtx, stopAuth := context.WithTimeout(ctx, runRecorderRequestTimeout)
			binding.err = c.resolveRequestHeaders(authCtx, binding.headers)
			if authCtx.Err() != nil {
				binding.err = authCtx.Err()
			}
			stopAuth()
		}
		if binding.err != nil {
			if ctx.Err() != nil {
				return CoordinatorRun{}, ctx.Err()
			}
			return CoordinatorRun{}, binding.err
		}
	}
	var err error
	for attempt := 1; attempt <= runAdmissionAttempts && ctx.Err() == nil; attempt++ {
		var res CoordinatorRunResponse
		attemptCtx, stopAttempt := context.WithTimeout(ctx, runRecorderRequestTimeout)
		err = c.do(attemptCtx, http.MethodPut, "/v1/runs/"+url.PathEscape(runID), body, &res)
		stopAttempt()
		if err == nil {
			if ctx.Err() != nil {
				return CoordinatorRun{}, ctx.Err()
			}
			if res.Run.ID == runID && res.Run.CommandSHA256 == "" {
				return CoordinatorRun{}, Exit(7, "coordinator lacks command digest admission; upgrade the coordinator before using this CLI")
			}
			if res.Run.ID != runID || res.Run.State != "running" || res.Run.Phase != "starting" || !matchesRunCommand(res.Run, command) {
				return CoordinatorRun{}, Exit(7, "coordinator returned a mismatched or already-started run admission for %s", runID)
			}
			if res.Run.LeaseBinding && (res.Run.LeaseID != leaseID || res.Run.EventCount != 1 || (leaseID != "" && !slices.Contains(res.Run.LeaseIDs, leaseID))) {
				return CoordinatorRun{}, Exit(7, "coordinator returned a mismatched lease admission for %s", runID)
			}
			return res.Run, nil
		}
		if !runRecorderFinishRetryable(err) || attempt == runAdmissionAttempts || ctx.Err() != nil {
			break
		}
		delay := runAdmissionRetryDelay(attempt, err)
		deadline, _ := ctx.Deadline()
		if delay >= time.Until(deadline) {
			break
		}
		if attempt == 1 {
			reason := coordinatorReadRetryReason(err)
			if reason == "" {
				reason = "transient_error"
			}
			writer := c.readRetryWriter
			if writer == nil {
				writer = os.Stderr
			}
			fmt.Fprintf(writer, "coordinator run admission retry %d/%d reason=%s\n", attempt, runAdmissionAttempts-1, reason)
		}
		if sleepErr := sleepContext(ctx, delay); sleepErr != nil {
			return CoordinatorRun{}, sleepErr
		}
	}
	if ctx.Err() != nil {
		return CoordinatorRun{}, ctx.Err()
	}
	if isCoordinatorNotFoundError(err) {
		return CoordinatorRun{}, fmt.Errorf("coordinator run admission unavailable; upgrade the coordinator: %w", err)
	}
	return CoordinatorRun{}, err
}

// FailRunAdmission finalizes only the authenticated original admission, never a workload.
func (c *CoordinatorClient) FailRunAdmission(ctx context.Context, runID, leaseID string, cfg Config, command []string, label string, source CoordinatorRunSource, code int, message string) (CoordinatorRun, error) {
	body := map[string]any{"admission": runAdmissionBody(leaseID, cfg, command, label, source), "exitCode": code, "message": message}
	var res CoordinatorRunResponse
	if err := c.do(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/admission-failure", body, &res); err != nil {
		return CoordinatorRun{}, err
	}
	_, endedErr := time.Parse(time.RFC3339Nano, res.Run.EndedAt)
	if endedErr != nil || res.Run.ID != runID || !res.Run.AdmissionFailedBeforeWork || res.Run.State != "failed" || res.Run.Phase != "failed" || res.Run.ExitCode == nil || *res.Run.ExitCode != code || res.Run.CommandMs != 0 || !matchesRunCommand(res.Run, command) {
		return CoordinatorRun{}, Exit(7, "coordinator returned a mismatched admission failure for %s", runID)
	}
	return res.Run, nil
}

// Encode once: retries and recovery must submit the original finish, not rebuild it.
func encodeRunFinish(exitCode int, sync, command time.Duration, log string, truncated bool, results *TestResultSummary, telemetry *RunTelemetrySummary, classification FailureClassification, receipt *terminalRunReceipt) ([]byte, error) {
	log, changed := retainedRunLogText(log, maxRunLogBytes)
	truncated = truncated || changed
	logChunks := splitRunLogChunks(log)
	body := map[string]any{
		"exitCode":     exitCode,
		"syncMs":       sync.Milliseconds(),
		"commandMs":    command.Milliseconds(),
		"log":          runLogFallbackPreview(log),
		"logChunks":    logChunks,
		"logTruncated": truncated,
		"results":      results,
	}
	if telemetry != nil {
		body["telemetry"] = telemetry
	}
	if classification.CleanupFailure != "" {
		body["cleanupFailure"] = classification.CleanupFailure
	}
	if classification.CommandStatus != nil {
		body["commandStatus"] = *classification.CommandStatus
	}
	if classification.BlockedStage != "" {
		body["blockedStage"] = classification.BlockedStage
	}
	if classification.RetryLikely != "" {
		body["retryLikely"] = classification.RetryLikely
	}
	if receipt != nil {
		body["receipt"] = receipt
	}
	return json.Marshal(body)
}

func (c *CoordinatorClient) finishRunBytes(ctx context.Context, runID string, data []byte) (CoordinatorRun, error) {
	var res CoordinatorRunResponse
	// Use the ordinary authenticated, redirect-checked transport without re-encoding.
	err := c.doHTTP(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/finish", data, true, &res)
	return res.Run, err
}

func (c *CoordinatorClient) AppendRunTelemetry(ctx context.Context, runID string, telemetry *LeaseTelemetry) (CoordinatorRun, error) {
	var res CoordinatorRunResponse
	err := c.do(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/telemetry", map[string]any{
		"telemetry": telemetry,
	}, &res)
	return res.Run, err
}

func (c *CoordinatorClient) bindRunLease(ctx context.Context, runID, previous, leaseID string, grant runLeaseGrant) (CoordinatorRun, error) {
	if err := grant.refresh(ctx); err != nil {
		return CoordinatorRun{}, err
	}
	query := url.Values{"leaseID": {leaseID}, "previousLeaseID": {previous}}
	path := "/v1/runs/" + url.PathEscape(runID) + "/lease?" + query.Encode()
	var res CoordinatorRunResponse
	callerDeadline, bounded := ctx.Deadline()
	fits := func(at time.Time) bool {
		return at.Before(grant.expires) && (!bounded || at.Before(callerDeadline))
	}
	var validityErr error
	err := retryCoordinatorRequest(ctx, runRecorderRequestTimeout, func(attemptCtx context.Context) error {
		attemptCtx, cancel := context.WithDeadline(attemptCtx, grant.expires)
		defer cancel()
		res = CoordinatorRunResponse{}
		err := c.do(attemptCtx, http.MethodPut, path, nil, &res)
		deadline, _ := attemptCtx.Deadline()
		// Even a successful transport can race the deadline timer.
		if err == nil && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return err
	}, func(attempt int, err error) (time.Duration, bool) {
		retry := runRecorderFinishRetryable(err) || coordinatorResponseErrorCode(err, http.StatusFailedDependency) == "github_verification_unavailable"
		if attempt >= runAdmissionAttempts {
			var decode coordinatorResponseDecodeError
			retry = !errors.As(err, &decode) && coordinatorReadRetryReason(err) != "" || coordinatorResponseErrorCode(err, http.StatusFailedDependency) == "github_verification_unavailable"
		}
		if !retry || ctx.Err() != nil {
			return 0, false
		}
		failedAt := time.Now()
		delay := coordinatorReadDelay(attempt, err)
		if !fits(failedAt.Add(delay)) {
			delay = coordinatorReadDelay(1, err)
		}
		retryAt := failedAt.Add(delay)
		// Refresh during the backoff, not before a second full wait. A grant
		// that expired during the PUT may already have a legitimate renewal.
		if grant.read != nil {
			refreshCtx, cancel := context.WithTimeout(ctx, runRecorderRequestTimeout)
			refreshErr := grant.refresh(refreshCtx)
			cancel()
			if refreshErr != nil {
				validityErr = refreshErr
				return 0, false
			}
		}
		// Never shorten Retry-After or spend time on a PUT that cannot fit.
		if !fits(retryAt) || !fits(time.Now()) {
			return 0, false
		}
		return max(time.Until(retryAt), 0), true
	})
	if validityErr != nil {
		return CoordinatorRun{}, validityErr
	}
	return res.Run, err
}

func (c *CoordinatorClient) AppendRunEvent(ctx context.Context, runID string, input CoordinatorRunEventInput) (CoordinatorRunEvent, error) {
	var res CoordinatorRunEventResponse
	method := http.MethodPost
	if input.ID != "" {
		method = http.MethodPut
	}
	err := c.do(ctx, method, "/v1/runs/"+url.PathEscape(runID)+"/events", input, &res)
	return res.Event, err
}

func (c *CoordinatorClient) CreateArtifactUploads(ctx context.Context, input CoordinatorArtifactUploadRequest) (CoordinatorArtifactUploadResponse, error) {
	var res CoordinatorArtifactUploadResponse
	err := c.do(ctx, http.MethodPost, "/v1/artifacts/uploads", input, &res)
	return res, err
}

func (c *CoordinatorClient) SyncExternalRunners(ctx context.Context, provider string, runners []CoordinatorExternalRunner, inventoryScope string) (CoordinatorExternalRunnerSyncResponse, error) {
	var res CoordinatorExternalRunnerSyncResponse
	input := map[string]any{
		"provider": provider,
		"runners":  runners,
	}
	if inventoryScope != "" {
		input["inventoryScope"] = inventoryScope
	}
	err := c.do(ctx, http.MethodPost, "/v1/runners/sync", input, &res)
	return res, err
}

func (c *CoordinatorClient) RunEvents(ctx context.Context, runID string, after, limit int) ([]CoordinatorRunEvent, error) {
	var res CoordinatorRunEventsResponse
	values := url.Values{}
	if after > 0 {
		values.Set("after", strconv.Itoa(after))
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/runs/" + url.PathEscape(runID) + "/events"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doRead(ctx, path, &res)
	return res.Events, err
}

func (c *CoordinatorClient) Runs(ctx context.Context, leaseID, owner, org, state string, limit int) ([]CoordinatorRun, error) {
	var res CoordinatorRunsResponse
	values := url.Values{}
	if leaseID != "" {
		values.Set("leaseID", leaseID)
	}
	if owner != "" {
		values.Set("owner", owner)
	}
	if org != "" {
		values.Set("org", org)
	}
	if state != "" {
		values.Set("state", state)
	}
	if limit > 0 {
		values.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/runs"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doRead(ctx, path, &res)
	return res.Runs, err
}

func (c *CoordinatorClient) Run(ctx context.Context, runID string) (CoordinatorRun, error) {
	var res CoordinatorRunResponse
	err := c.doRead(ctx, "/v1/runs/"+url.PathEscape(runID), &res)
	return res.Run, err
}

// Pre-upgrade run summaries withhold the original slug and argv. For v2
// recovery, bind the caller-held slug against the coordinator's stored value.
func (c *CoordinatorClient) runForReceipt(ctx context.Context, runID string, original *terminalRunReceipt) (CoordinatorRun, error) {
	if original == nil || original.SchemaVersion != 2 {
		return c.Run(ctx, runID)
	}
	var res CoordinatorRunResponse
	if err := c.doRead(ctx, "/v1/runs/"+url.PathEscape(runID)+"?view=v2-binding", &res); err != nil {
		return CoordinatorRun{}, err
	}
	if res.Run.LegacySlugSHA256 != "" {
		if res.Run.LegacySlugSHA256 != sha256Digest([]byte(original.Slug)) {
			return CoordinatorRun{}, fmt.Errorf("historical receipt slug binding mismatch")
		}
		res.Run.Slug = original.Slug
	}
	return res.Run, nil
}

func (c *CoordinatorClient) RunLogs(ctx context.Context, runID string) (string, error) {
	var buf bytes.Buffer
	err := c.doRead(ctx, "/v1/runs/"+url.PathEscape(runID)+"/logs", &buf)
	return buf.String(), err
}

// RunReceipt participates in terminal-commit verification; its owner controls
// the deadline and replay policy, even though the transport is a GET.
func (c *CoordinatorClient) RunReceipt(ctx context.Context, runID string) (terminalRunReceipt, error) {
	receipt, _, err := c.readRunReceipt(ctx, runID, nil)
	return receipt, err
}

// During v2 recovery the caller holds the signed original. Ask for an
// independent read of its commitment after replaying the entire pinned finish.
func (c *CoordinatorClient) readRunReceipt(ctx context.Context, runID string, original *terminalRunReceipt) (terminalRunReceipt, bool, error) {
	var res struct {
		Receipt         json.RawMessage `json:"receipt"`
		SignatureSHA256 string          `json:"signatureSHA256"`
	}
	path := "/v1/runs/" + url.PathEscape(runID) + "/receipt"
	if original != nil && original.SchemaVersion == 2 {
		path += "?view=commitment"
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &res); err != nil {
		return terminalRunReceipt{}, false, err
	}
	if original != nil && original.SchemaVersion == 2 && res.SignatureSHA256 != "" {
		if res.SignatureSHA256 != sha256Digest([]byte(original.Signature)) || len(res.Receipt) != 0 {
			return terminalRunReceipt{}, false, fmt.Errorf("stored v2 receipt commitment differs from the original")
		}
		return *original, true, nil
	}
	receipt, err := decodeTerminalRunReceipt(res.Receipt)
	if err != nil {
		return terminalRunReceipt{}, false, fmt.Errorf("invalid terminal receipt: %w", err)
	}
	return receipt, false, nil
}

func (c *CoordinatorClient) Health(ctx context.Context) error {
	var res map[string]any
	return c.doRead(ctx, "/v1/health", &res)
}

// Control requests share one deadline across authentication and HTTP response bodies.
// Provisioning and image operations keep their budget.
func (c *CoordinatorClient) doControl(ctx context.Context, method, path string, body any, out any) error {
	if method == http.MethodGet && coordinatorPollReads(ctx) {
		return c.doRead(ctx, path, out)
	}
	ctx, cancel := context.WithTimeout(ctx, coordinatorControlTimeout)
	defer cancel()
	return c.do(ctx, method, path, body, out)
}

func (c *CoordinatorClient) do(ctx context.Context, method, path string, body any, out any) error {
	if method == http.MethodGet && coordinatorPollReads(ctx) {
		return c.doRead(ctx, path, out)
	}
	return c.doWithHeaders(ctx, method, path, body, out, nil)
}

func (c *CoordinatorClient) doWithHeaders(ctx context.Context, method, path string, body any, out any, headers http.Header) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	return c.doHTTPWithHeaders(ctx, method, path, data, body != nil, out, headers)
}

func (c *CoordinatorClient) doHTTP(ctx context.Context, method, path string, data []byte, hasBody bool, out any) error {
	return c.doHTTPWithHeaders(ctx, method, path, data, hasBody, out, nil)
}

func (c *CoordinatorClient) doHTTPWithHeaders(ctx context.Context, method, path string, data []byte, hasBody bool, out any, headers http.Header) error {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return HTTPRequestError("coordinator", err)
	}
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, values := range headers {
		req.Header[name] = append([]string(nil), values...)
	}
	if err := c.addRequestHeaders(ctx, req.Header); err != nil {
		return err
	}
	client := c.secureHTTPClient()
	redirected := false
	checkRedirect := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		redirected = true
		return checkRedirect(next, via)
	}
	resp, err := client.Do(req)
	if err != nil {
		return HTTPRequestError("coordinator", err)
	}
	defer resp.Body.Close()
	err = decodeCoordinatorResponse(method, path, resp.StatusCode, resp.Body, out)
	var response CoordinatorHTTPError
	if errors.As(err, &response) {
		response.retryAfter = coordinatorReadRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		response.responseUnredirected = !redirected
		response.creationRejectionReason = knownCreationRejectionReason(resp.Header.Values("Crabbox-Creation-Rejection-Reason"))
		return response
	}
	return err
}

func (c *CoordinatorClient) secureHTTPClient() *http.Client {
	trusted, _ := url.Parse(c.BaseURL)
	return OriginCheckedHTTPClient(c.Client, trusted, func(*url.URL) error {
		return errors.New("coordinator refused cross-origin redirect")
	})
}

func (c *CoordinatorClient) addRequestHeaders(ctx context.Context, headers http.Header) error {
	if binding := c.admissionAuth; binding != nil {
		if !binding.captured {
			return errors.New("original admission authentication was not captured")
		}
		if binding.err != nil {
			return binding.err
		}
		for name, values := range binding.headers {
			headers[name] = append([]string(nil), values...)
		}
		return ctx.Err()
	}
	return c.resolveRequestHeaders(ctx, headers)
}

func (c *CoordinatorClient) resolveRequestHeaders(ctx context.Context, headers http.Header) error {
	token, err := c.authorizationToken(ctx)
	if err != nil {
		return err
	}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	c.addAccessHeaders(headers)
	if owner := c.localCoordinatorOwner(ctx); owner != "" {
		headers.Set("X-Crabbox-Owner", owner)
	}
	if org := os.Getenv("CRABBOX_ORG"); org != "" {
		headers.Set("X-Crabbox-Org", org)
	}
	return ctx.Err()
}

func (c *CoordinatorClient) authorizationToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(c.TokenCommand) == 0 {
		return c.Token, nil
	}
	commandCtx, cancel := context.WithTimeout(ctx, coordinatorTokenCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(commandCtx, c.TokenCommand[0], c.TokenCommand[1:]...)
	configureBoundedCommandCancellation(cmd)
	c.applyChildEnvironment(cmd)
	output := prefixbuffer.NewLimited(maxCoordinatorTokenBytes)
	cmd.Stdout = &output
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrWaitDelay) {
			_ = cmd.Cancel()
		}
		if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
			return "", errors.New("coordinator token command timed out")
		}
		return "", fmt.Errorf("coordinator token command failed: %w", err)
	}
	if output.Exceeded() {
		return "", fmt.Errorf("coordinator token command output exceeds %d bytes", maxCoordinatorTokenBytes)
	}
	token := strings.TrimSuffix(output.String(), "\n")
	token = strings.TrimSuffix(token, "\r")
	if token == "" {
		return "", errors.New("coordinator token command returned an empty token")
	}
	if strings.TrimSpace(token) != token || strings.ContainsAny(token, "\r\n\x00") {
		return "", errors.New("coordinator token command must return exactly one token line")
	}
	return token, nil
}

func (c *CoordinatorClient) addAccessHeaders(header http.Header) {
	if c.Access.ClientID != "" && c.Access.ClientSecret != "" {
		header.Set("CF-Access-Client-Id", c.Access.ClientID)
		header.Set("CF-Access-Client-Secret", c.Access.ClientSecret)
	}
	if c.Access.Token != "" {
		header.Set("cf-access-token", c.Access.Token)
	}
}

type coordinatorResponseDecodeError struct{ error }

func (e coordinatorResponseDecodeError) Unwrap() error { return e.error }

type coordinatorResponseReader struct {
	io.Reader
	err error
}

func (r *coordinatorResponseReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func decodeCoordinatorResponse(method, path string, statusCode int, body io.Reader, out any) error {
	if statusCode < 200 || statusCode >= 300 {
		// Do not wait beyond the existing diagnostic cap. Reaching it cannot
		// establish EOF, so cap-sized bodies remain diagnostic-only.
		data, readErr := io.ReadAll(io.LimitReader(body, 600))
		complete := readErr == nil && len(data) < 600
		msg := strings.TrimSpace(string(data))
		return CoordinatorHTTPError{
			Method:           method,
			Path:             path,
			StatusCode:       statusCode,
			Message:          msg,
			responseComplete: complete,
		}
	}
	if out != nil {
		if buf, ok := out.(*bytes.Buffer); ok {
			_, err := io.Copy(buf, body)
			return err
		}
		reader := coordinatorResponseReader{Reader: body}
		if err := json.NewDecoder(&reader).Decode(out); err != nil {
			if reader.err != nil {
				return reader.err
			}
			return coordinatorResponseDecodeError{err}
		}
	}
	return nil
}

func isCoordinatorTransportError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// TLS identity and trust rejections are final, including hardened verifier policy.
	// A different transport or CA store must not override that decision.
	var verification *tls.CertificateVerificationError
	if errors.As(err, &verification) {
		return false
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func (c *CoordinatorClient) applyChildEnvironment(cmd *exec.Cmd) {
	if c != nil && cmd != nil && len(c.ChildEnvDenylist) > 0 {
		cmd.Env = childEnvironmentWithout(os.Environ(), c.ChildEnvDenylist...)
	}
}

func (c *CoordinatorClient) localCoordinatorOwner(ctx context.Context) string {
	var denied []string
	if c != nil {
		denied = c.ChildEnvDenylist
	}
	return localCoordinatorOwnerWithEnvironment(ctx, denied)
}

func localCoordinatorOwner() string {
	return localCoordinatorOwnerWithEnvironment(context.Background(), nil)
}

func localCoordinatorOwnerWithEnvironment(ctx context.Context, denied []string) string {
	if ctx.Err() != nil {
		return ""
	}
	for _, key := range []string{"CRABBOX_OWNER", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	cmd := exec.CommandContext(ctx, "git", "config", "--get", "user.email")
	configureBoundedCommandCancellation(cmd)
	gitEnv := repositoryGitEnvironment()
	if len(denied) > 0 {
		gitEnv = childEnvironmentWithout(gitEnv, denied...)
	}
	cmd.Env = gitEnv
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		_ = cmd.Cancel()
	}
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func leaseToServerTarget(lease CoordinatorLease, cfg Config) (Server, SSHTarget, string) {
	hostID := coordinatorLeaseHostID(lease)
	provider := strings.TrimSpace(lease.Provider)
	if provider == "" {
		provider = strings.TrimSpace(cfg.Provider)
	}
	server := Server{
		coordinatorCreatedAt: lease.CreatedAt,
		legacyProvider:       strings.TrimSpace(lease.Provider) == "",
		LifetimePolicy:       lease.LifetimePolicy,
		ImageEvidence:        CloneImageEvidence(lease.ImageEvidence),
		Provider:             provider,
		CloudID:              lease.CloudID,
		HostID:               hostID,
		ID:                   lease.ServerID,
		Name:                 lease.ServerName,
		Status:               lease.State,
		Labels: map[string]string{
			"lease":             lease.ID,
			"slug":              lease.Slug,
			"keep":              fmt.Sprint(lease.Keep),
			"target":            blank(lease.TargetOS, cfg.TargetOS),
			"provider":          provider,
			"server_type":       lease.ServerType,
			"host_id":           hostID,
			"windows_mode":      blank(lease.WindowsMode, cfg.WindowsMode),
			"desktop":           fmt.Sprint(lease.Desktop),
			"desktop_env":       normalizedDesktopEnv(lease.DesktopEnv),
			"browser":           fmt.Sprint(lease.Browser),
			"code":              fmt.Sprint(lease.Code),
			"work_root":         lease.WorkRoot,
			"expires_at":        lease.ExpiresAt,
			"last_touched_at":   lease.LastTouchedAt,
			"idle_timeout_secs": fmt.Sprint(lease.IdleTimeoutSeconds),
		},
	}
	if market := strings.TrimSpace(lease.Market); market != "" {
		server.Labels["market"] = market
	}
	if pond := NormalizePondName(lease.Pond); pond != "" {
		server.Labels[pondLabelKey] = pond
	}
	if exposedPorts := renderExposedPortsLabel(lease.ExposedPorts); exposedPorts != "" {
		server.Labels[pondExposedPortsLabelKey] = exposedPorts
	}
	if lease.Tailscale != nil {
		applyTailscaleMetadataToServer(&server, *lease.Tailscale)
	}
	server.PublicNet.IPv4.IP = lease.Host
	server.ServerType.Name = lease.ServerType
	if lease.SSHFallbackPorts != nil {
		cfg.SSHFallbackPorts = lease.SSHFallbackPorts
	}
	if lease.TargetOS != "" {
		cfg.TargetOS = lease.TargetOS
	}
	if lease.WindowsMode != "" {
		cfg.WindowsMode = lease.WindowsMode
	}
	cfg.Provider = provider
	target := sshTargetForLeaseConnection(cfg, lease.Host, lease.SSHUser, lease.SSHPort, lease.SSHHostKey, lease.SSHJump)
	if server.Provider == "daytona" {
		target.Key = ""
		target.ReadyCheck = "command -v git >/dev/null && command -v rsync >/dev/null && command -v tar >/dev/null"
		target.AuthSecret = true
		target.NetworkKind = NetworkPublic
	}
	return server, target, lease.ID
}

func coordinatorLeaseHostID(lease CoordinatorLease) string {
	return firstNonBlank(lease.HostID, lease.HostIDCompat)
}

func (c *CoordinatorClient) ExtendLease(ctx context.Context, id, expectedProvider string, req LeaseExtendRequest) (CoordinatorLease, error) {
	var response struct {
		Lease CoordinatorLease `json:"lease"`
	}
	provider, err := canonicalCoordinatorMutationProvider(expectedProvider)
	if err != nil {
		return response.Lease, err
	}
	body := map[string]any{"expectedProvider": provider}
	if req.TTL > 0 {
		body["ttlSeconds"] = int(req.TTL / time.Second)
	} else {
		body["extendBySeconds"] = int(req.By / time.Second)
	}
	if req.Reason != "" {
		body["reason"] = req.Reason
	}
	err = c.do(ctx, http.MethodPost, "/v1/leases/"+url.PathEscape(id)+"/extend", body, &response)
	return response.Lease, err
}

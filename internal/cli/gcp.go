package cli

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	gcpcompute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/googleapis/gax-go/v2"
	"github.com/openclaw/crabbox/internal/rootdisk"
	restcompute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

const (
	defaultGCPLinuxImage  = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2604-lts-amd64"
	gcpFirewallName       = "crabbox-ssh"
	gcpCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
)

type GCPClient struct {
	Project        string
	Zone           string
	Zones          []string
	Image          string
	Network        string
	Subnet         string
	Tags           []string
	SSHCIDRs       []string
	RootGB         int64
	ServiceAccount string
	SSHPort        string
	FallbackPorts  []string

	instances     *gcpcompute.InstancesClient
	firewalls     *gcpcompute.FirewallsClient
	inventory     *restcompute.InstancesService
	clientOptions []option.ClientOption
}

func NewGCPClient(ctx context.Context, cfg Config) (*GCPClient, error) {
	return newGCPClientWithOptions(ctx, cfg)
}

func newGCPClientWithOptions(ctx context.Context, cfg Config, opts ...option.ClientOption) (*GCPClient, error) {
	if cfg.GCP.Project == "" {
		return nil, Exit(3, "gcp project is required (set gcp.project, CRABBOX_GCP_PROJECT, GOOGLE_CLOUD_PROJECT, or GCP_PROJECT_ID)")
	}
	if cfg.GCP.Zone == "" {
		return nil, Exit(3, "gcp zone is required (set gcp.zone or CRABBOX_GCP_ZONE)")
	}
	inventory, err := restcompute.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("gcp inventory client: %w", err)
	}
	// An endpoint override supplies the same service root to both Compute clients.
	inventory.BasePath = strings.TrimSuffix(strings.TrimRight(inventory.BasePath, "/"), "/compute/v1") + "/compute/v1/"
	instances, err := gcpcompute.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("gcp instances client: %w", err)
	}
	firewalls, err := gcpcompute.NewFirewallsRESTClient(ctx, opts...)
	if err != nil {
		_ = instances.Close()
		return nil, fmt.Errorf("gcp firewalls client: %w", err)
	}
	cidrs := cfg.GCP.SSHCIDRs
	if len(cidrs) == 0 {
		cidrs = []string{"0.0.0.0/0"}
	}
	tags := uniqueStrings(cfg.GCP.Tags)
	if len(tags) == 0 {
		tags = []string{"crabbox-ssh"}
	}
	return &GCPClient{
		Project:        cfg.GCP.Project,
		Zone:           cfg.GCP.Zone,
		Zones:          uniqueStrings(append([]string{cfg.GCP.Zone}, cfg.Capacity.AvailabilityZones...)),
		Image:          blank(cfg.GCP.Image, defaultGCPLinuxImage),
		Network:        blank(cfg.GCP.Network, "default"),
		Subnet:         cfg.GCP.Subnet,
		Tags:           tags,
		SSHCIDRs:       cidrs,
		RootGB:         cfg.GCP.RootGB,
		ServiceAccount: cfg.GCP.ServiceAccount,
		SSHPort:        cfg.SSHPort,
		FallbackPorts:  cfg.SSHFallbackPorts,
		instances:      instances,
		firewalls:      firewalls,
		inventory:      inventory.Instances,
		clientOptions:  opts,
	}, nil
}

// Hyperdisk-only series: https://docs.cloud.google.com/compute/docs/general-purpose-machines
// https://docs.cloud.google.com/compute/docs/compute-optimized-machines
// https://docs.cloud.google.com/compute/docs/memory-optimized-machines
// https://docs.cloud.google.com/compute/docs/network-optimized-machines
// https://docs.cloud.google.com/compute/docs/accelerator-optimized-machines
// https://docs.cloud.google.com/compute/docs/storage-optimized-machines
// Keep worker/src/config.ts in sync; its parity test reads this canonical set.
var gcpHyperdiskOnlyFamilies = map[string]struct{}{
	"a3-ultragpu": {}, "a4": {}, "a4x": {}, "c4": {}, "c4a": {}, "c4d": {}, "c4n": {},
	"g4": {}, "h4d": {}, "m4": {}, "m4n": {}, "n4": {}, "n4a": {}, "n4d": {},
	"x4": {}, "x5": {}, "z4d": {},
}

func gcpBootDiskType(machineType string) string {
	name := machineType[strings.LastIndex(machineType, "/")+1:]
	family, rest, _ := strings.Cut(strings.ToLower(name), "-")
	variant, _, _ := strings.Cut(rest, "-")
	_, familyOnly := gcpHyperdiskOnlyFamilies[family]
	_, variantOnly := gcpHyperdiskOnlyFamilies[family+"-"+variant]
	if familyOnly || variantOnly {
		return "hyperdisk-balanced"
	}
	return "pd-balanced"
}

func gcpMachineTypeCandidatesForClass(class string) []string {
	cfg := Config{Provider: "gcp", TargetOS: targetLinux, Architecture: ArchitectureAMD64, Class: class, architectureExplicit: true}
	return GCPMachineTypeCandidatesForConfig(cfg)
}

func GCPMachineTypeCandidatesForConfig(cfg Config) []string {
	if cfg.ServerTypeExplicit {
		if strings.TrimSpace(cfg.ServerType) != "" {
			return []string{cfg.ServerType}
		}
	}
	if candidates, matched := providerClassCandidatesForConfig(cfg); matched {
		return appendUniqueExactStrings([]string{concreteStoredServerType(cfg)}, candidates...)
	}
	if IsCanonicalProviderClass(cfg.Class) {
		if storedType := concreteStoredServerType(cfg); storedType != "" {
			return []string{storedType}
		}
		return nil
	}
	return appendUniqueExactStrings([]string{concreteStoredServerType(cfg)}, cfg.Class)
}

func (c *GCPClient) CreateServerWithFallback(ctx context.Context, cfg Config, publicKey, leaseID, slug string, keep bool, logf func(string, ...any)) (Server, Config, error) {
	attempts, err := gcpProvisioningPlan(cfg)
	if err != nil {
		return Server{}, cfg, err
	}
	return ProvisionServerCandidates(ctx, cfg, attempts, ServerProvisioner{
		Create: func(ctx context.Context, next Config) (Server, error) {
			server, err := c.withZone(next.GCP.Zone).createServer(ctx, next, publicKey, leaseID, slug, keep)
			if err == nil {
				c.Zone = next.GCP.Zone
			}
			return server, err
		},
		CanRetry: isGCPFallbackProvisioningError,
	}, logf)
}

func gcpProvisioningPlan(cfg Config) ([]ProvisioningCandidate, error) {
	candidates := []string{cfg.ServerType}
	if !cfg.ServerTypeExplicit || cfg.ServerType == "" {
		candidates = GCPMachineTypeCandidatesForConfig(cfg)
	}
	if err := validateProvisioningCandidates(cfg, candidates); err != nil {
		return nil, err
	}
	zones := uniqueStrings(append([]string{cfg.GCP.Zone}, cfg.Capacity.AvailabilityZones...))
	var attempts []ProvisioningCandidate
	for marketIndex, market := range provisioningMarkets(cfg) {
		for _, zone := range zones {
			for i, machineType := range candidates {
				next := cfg
				next.GCP.Zone = zone
				next.ServerType = machineType
				next.Capacity.Market = market
				attempt := ProvisioningCandidate{Config: next, FailureLabel: zone + "/" + machineType}
				if marketIndex > 0 {
					attempt.FailureLabel = "on-demand " + attempt.FailureLabel
					attempt.FallbackMessage = fmt.Sprintf("fallback provisioning zone=%s type=%s market=on-demand after spot rejection\n", zone, machineType)
				} else if i > 0 || zone != cfg.GCP.Zone {
					attempt.FallbackMessage = fmt.Sprintf("fallback provisioning zone=%s type=%s after fallback-eligible provisioning error\n", zone, machineType)
				}
				attempts = append(attempts, attempt)
			}
		}
	}
	return attempts, nil
}

func (c *GCPClient) withZone(zone string) *GCPClient {
	next := *c
	next.Zone = zone
	return &next
}

func (c *GCPClient) createServer(ctx context.Context, cfg Config, publicKey, leaseID, slug string, keep bool) (server Server, err error) {
	if cfg.TargetOS != targetLinux {
		return Server{}, Exit(2, "gcp provider currently supports target=linux only")
	}
	image, rootGB, err := c.resolveRootDisk(ctx, cfg.Class)
	if err != nil {
		return Server{}, err
	}
	if err := c.EnsureFirewall(ctx); err != nil {
		return Server{}, err
	}
	name := LeaseProviderName(leaseID, slug)
	defer func() {
		if err != nil {
			_ = c.DeleteServer(context.Background(), name)
		}
	}()
	if cfg.Tailscale.Enabled && cfg.Tailscale.Hostname == "" {
		cfg.Tailscale.Hostname = RenderTailscaleHostname(cfg.Tailscale.HostnameTemplate, leaseID, slug, cfg.Provider)
	}
	labels := DirectLeaseLabels(cfg, leaseID, slug, "gcp", mapMarket(strings.EqualFold(cfg.Capacity.Market, "spot")), keep, time.Now().UTC())
	metadata := &computepb.Metadata{Items: []*computepb.Items{
		gcpMetadataItem("enable-oslogin", "FALSE"),
		gcpMetadataItem("ssh-keys", fmt.Sprintf("%s:%s", cfg.SSHUser, publicKey)),
		gcpMetadataItem("user-data", cloudInit(cfg, publicKey)),
	}}
	instance := &computepb.Instance{
		Name:        proto.String(name),
		Labels:      gcpLabels(labels),
		MachineType: proto.String(fmt.Sprintf("zones/%s/machineTypes/%s", c.Zone, cfg.ServerType)),
		Tags:        &computepb.Tags{Items: c.Tags},
		Metadata:    metadata,
		Disks: []*computepb.AttachedDisk{{
			Boot:       proto.Bool(true),
			AutoDelete: proto.Bool(true),
			Type:       proto.String("PERSISTENT"),
			InitializeParams: &computepb.AttachedDiskInitializeParams{
				SourceImage: proto.String(image),
				DiskSizeGb:  proto.Int64(rootGB),
				DiskType:    proto.String(fmt.Sprintf("zones/%s/diskTypes/%s", c.Zone, gcpBootDiskType(cfg.ServerType))),
			},
		}},
		NetworkInterfaces: []*computepb.NetworkInterface{{
			Network:       proto.String(c.networkSelfLink()),
			Subnetwork:    optionalString(c.subnetworkSelfLink()),
			AccessConfigs: []*computepb.AccessConfig{{Name: proto.String("External NAT"), Type: proto.String("ONE_TO_ONE_NAT")}},
		}},
		Scheduling: gcpScheduling(cfg),
	}
	if c.ServiceAccount != "" {
		instance.ServiceAccounts = []*computepb.ServiceAccount{{
			Email:  proto.String(c.ServiceAccount),
			Scopes: []string{gcpCloudPlatformScope},
		}}
	}
	op, err := c.instances.Insert(ctx, &computepb.InsertInstanceRequest{
		Project:          c.Project,
		Zone:             c.Zone,
		InstanceResource: instance,
	})
	if err != nil {
		return Server{}, fmt.Errorf("create gcp instance: %w", err)
	}
	if err := waitGCPOperation(ctx, op); err != nil {
		return Server{}, err
	}
	return c.GetServer(ctx, name)
}

func (c *GCPClient) resolveRootDisk(ctx context.Context, class string) (string, int64, error) {
	if c.RootGB > 0 {
		return c.Image, c.RootGB, nil
	}
	ref := strings.TrimPrefix(strings.TrimPrefix(c.Image, "https://www.googleapis.com/compute/v1/"), "https://compute.googleapis.com/compute/v1/")
	if strings.HasPrefix(ref, "global/") {
		ref = "projects/" + c.Project + "/" + ref
	}
	parts := strings.Split(ref, "/")
	if len(parts) < 5 || parts[0] != "projects" || parts[2] != "global" || parts[3] != "images" || (len(parts) != 5 && (len(parts) != 6 || parts[4] != "family")) {
		return "", 0, fmt.Errorf("resolve GCP root disk minimum: invalid image reference %q", c.Image)
	}
	images, err := gcpcompute.NewImagesRESTClient(ctx, c.clientOptions...)
	if err != nil {
		return "", 0, fmt.Errorf("gcp images client: %w", err)
	}
	defer images.Close()
	var image *computepb.Image
	if len(parts) == 6 {
		image, err = images.GetFromFamily(ctx, &computepb.GetFromFamilyImageRequest{Project: parts[1], Family: parts[5]})
	} else {
		image, err = images.Get(ctx, &computepb.GetImageRequest{Project: parts[1], Image: parts[4]})
	}
	if err != nil {
		return "", 0, fmt.Errorf("resolve GCP root disk minimum: %w", err)
	}
	if image.GetDiskSizeGb() <= 0 || image.GetName() == "" {
		return "", 0, fmt.Errorf("resolve GCP root disk minimum: image %s has no name or disk size", c.Image)
	}
	// Pin family resolution to the image whose minimum we inspected.
	return fmt.Sprintf("projects/%s/global/images/%s", parts[1], image.GetName()), max(rootdisk.DefaultGB(class), image.GetDiskSizeGb()), nil
}

func gcpScheduling(cfg Config) *computepb.Scheduling {
	scheduling := &computepb.Scheduling{}
	if seconds := gcpMaxRunDurationSeconds(cfg.TTL); seconds > 0 {
		scheduling.MaxRunDuration = &computepb.Duration{Seconds: proto.Int64(seconds)}
		scheduling.InstanceTerminationAction = proto.String("DELETE")
	}
	if strings.EqualFold(cfg.Capacity.Market, "spot") {
		scheduling.ProvisioningModel = proto.String("SPOT")
		scheduling.InstanceTerminationAction = proto.String("DELETE")
		scheduling.AutomaticRestart = proto.Bool(false)
		scheduling.OnHostMaintenance = proto.String("TERMINATE")
	}
	if scheduling.MaxRunDuration == nil && scheduling.ProvisioningModel == nil {
		return nil
	}
	return scheduling
}

func gcpMaxRunDurationSeconds(ttl time.Duration) int64 {
	const (
		min = 30 * time.Second
		max = 120 * 24 * time.Hour
	)
	if ttl < min || ttl > max {
		return 0
	}
	return int64(ttl.Round(time.Second) / time.Second)
}

func gcpMetadataItem(key, value string) *computepb.Items {
	return &computepb.Items{Key: proto.String(key), Value: proto.String(value)}
}

func (c *GCPClient) EnsureFirewall(ctx context.Context) error {
	ports := sshPortCandidates(c.SSHPort, c.FallbackPorts)
	name := gcpFirewallNameForPolicy(c.Network, c.SSHCIDRs, c.Tags, ports)
	firewall := &computepb.Firewall{
		Name:         proto.String(name),
		Description:  proto.String("Crabbox-managed SSH ingress"),
		Network:      proto.String(c.networkSelfLink()),
		Direction:    proto.String("INGRESS"),
		SourceRanges: c.SSHCIDRs,
		TargetTags:   c.Tags,
		Allowed:      []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: ports}},
	}
	existing, err := c.firewalls.Get(ctx, &computepb.GetFirewallRequest{Project: c.Project, Firewall: name})
	if err == nil {
		if !strings.Contains(existing.GetDescription(), "Crabbox-managed") {
			return fmt.Errorf("gcp firewall %q exists but is not Crabbox-managed; use a different CRABBOX_GCP_TAGS value or update the firewall manually", name)
		}
		op, err := c.firewalls.Update(ctx, &computepb.UpdateFirewallRequest{
			Project:          c.Project,
			Firewall:         name,
			FirewallResource: firewall,
		})
		if err != nil {
			return fmt.Errorf("update gcp firewall: %w", err)
		}
		return waitGCPOperation(ctx, op)
	}
	if !IsGCPNotFound(err) {
		return fmt.Errorf("get gcp firewall: %w", err)
	}
	op, err := c.firewalls.Insert(ctx, &computepb.InsertFirewallRequest{
		Project:          c.Project,
		FirewallResource: firewall,
	})
	if err != nil {
		return fmt.Errorf("create gcp firewall: %w", err)
	}
	return waitGCPOperation(ctx, op)
}

func (c *GCPClient) GetServer(ctx context.Context, name string) (Server, error) {
	instance, err := c.instances.Get(ctx, &computepb.GetInstanceRequest{
		Project:  c.Project,
		Zone:     c.Zone,
		Instance: name,
	})
	if err != nil {
		return Server{}, err
	}
	return gcpInstanceToServer(c.Zone, instance), nil
}

func (c *GCPClient) ListCrabboxServers(ctx context.Context) ([]Server, error) {
	return c.listCrabboxServers(ctx, true)
}

func (c *GCPClient) ListCrabboxServersComplete(ctx context.Context) ([]Server, error) {
	return c.listCrabboxServers(ctx, false)
}

func (c *GCPClient) listCrabboxServers(ctx context.Context, returnPartialSuccess bool) ([]Server, error) {
	if err := gax.ValidatePathExpressions(c.Project); err != nil {
		return nil, err
	}
	// The Compute client no longer exposes this REST option. Cleanup explicitly
	// requests a complete inventory before treating absent leases as gone.
	partialSuccess := googleapi.QueryParameter("returnPartialSuccess", strconv.FormatBool(returnPartialSuccess))
	call := c.inventory.AggregatedList(c.Project).Filter("labels.crabbox = true")
	call.Header().Set("x-goog-request-params", "project="+url.QueryEscape(c.Project))
	var servers []Server
	for {
		var page *restcompute.InstanceAggregatedList
		err := gax.Invoke(ctx, func(ctx context.Context, _ gax.CallSettings) error {
			var err error
			page, err = call.Context(ctx).Do(partialSuccess)
			return err
		}, c.instances.CallOptions.AggregatedList...)
		if IsGCPNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for scope, item := range page.Items {
			zone := gcpResourceName(scope)
			for _, instance := range item.Instances {
				if instance == nil {
					continue
				}
				instanceZone := zone
				if instance.Zone != "" {
					instanceZone = gcpResourceName(instance.Zone)
				}
				if instanceZone == "" {
					instanceZone = c.Zone
				}
				server := gcpInventoryInstanceToServer(instanceZone, instance)
				if IsCanonicalGCPServer(server) {
					servers = append(servers, server)
				}
			}
		}
		if page.NextPageToken == "" {
			break
		}
		call.PageToken(page.NextPageToken)
	}
	sort.Slice(servers, func(i, j int) bool {
		if servers[i].Labels["zone"] != servers[j].Labels["zone"] {
			return servers[i].Labels["zone"] < servers[j].Labels["zone"]
		}
		return servers[i].Name < servers[j].Name
	})
	return servers, nil
}

func IsCanonicalGCPServer(server Server) bool {
	labels := server.Labels
	if labels == nil {
		return false
	}
	leaseID := strings.TrimSpace(labels["lease"])
	slug := strings.TrimSpace(labels["slug"])
	return IsCanonicalLeaseID(leaseID) &&
		slug != "" &&
		server.Name == LeaseProviderName(leaseID, slug) &&
		labels["crabbox"] == "true" &&
		labels["created_by"] == "crabbox" &&
		labels["provider"] == "gcp"
}

func (c *GCPClient) DeleteServer(ctx context.Context, name string) error {
	op, err := c.instances.Delete(ctx, &computepb.DeleteInstanceRequest{
		Project:  c.Project,
		Zone:     c.Zone,
		Instance: name,
	})
	if IsGCPNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete gcp instance: %w", err)
	}
	return waitGCPOperation(ctx, op)
}

func (c *GCPClient) SetLabels(ctx context.Context, name string, labels map[string]string) error {
	encoded := gcpLabels(labels)
	if len(encoded) > 64 {
		return fmt.Errorf("GCP lease metadata requires %d labels; provider limit is 64", len(encoded))
	}
	instance, err := c.instances.Get(ctx, &computepb.GetInstanceRequest{
		Project:  c.Project,
		Zone:     c.Zone,
		Instance: name,
	})
	if err != nil {
		return err
	}
	op, err := c.instances.SetLabels(ctx, &computepb.SetLabelsInstanceRequest{
		Project:  c.Project,
		Zone:     c.Zone,
		Instance: name,
		InstancesSetLabelsRequestResource: &computepb.InstancesSetLabelsRequest{
			LabelFingerprint: proto.String(instance.GetLabelFingerprint()),
			Labels:           encoded,
		},
	})
	if err != nil {
		return fmt.Errorf("set gcp labels: %w", err)
	}
	return waitGCPOperation(ctx, op)
}

func waitGCPOperation(ctx context.Context, op *gcpcompute.Operation) error {
	if op == nil {
		return nil
	}
	return op.Wait(ctx)
}

func (c *GCPClient) networkSelfLink() string {
	if strings.Contains(c.Network, "/") {
		return c.Network
	}
	return fmt.Sprintf("projects/%s/global/networks/%s", c.Project, c.Network)
}

func (c *GCPClient) subnetworkSelfLink() string {
	if c.Subnet == "" {
		return ""
	}
	if strings.Contains(c.Subnet, "/") {
		return c.Subnet
	}
	return fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", c.Project, gcpRegionFromZone(c.Zone), c.Subnet)
}

func gcpFirewallNameForNetwork(network string) string {
	name := network
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" || name == "default" {
		return gcpFirewallName
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	suffix := strings.Trim(b.String(), "-")
	for strings.Contains(suffix, "--") {
		suffix = strings.ReplaceAll(suffix, "--", "-")
	}
	if suffix == "" {
		suffix = "custom"
	} else if suffix[0] < 'a' || suffix[0] > 'z' {
		suffix = "net-" + suffix
	}
	prefix := gcpFirewallName + "-"
	if len(prefix)+len(suffix) > 63 {
		suffix = strings.TrimRight(suffix[:63-len(prefix)], "-")
	}
	if suffix == "" {
		suffix = "custom"
	}
	return prefix + suffix
}

func gcpFirewallNameForPolicy(network string, sourceRanges, targetTags, ports []string) string {
	base := gcpFirewallNameForNetwork(network)
	if canonicalGCPFirewallPolicyPart(sourceRanges) == "0.0.0.0/0" &&
		canonicalGCPFirewallPolicyPart(targetTags) == "crabbox-ssh" &&
		canonicalGCPFirewallPolicyPart(ports) == "22,2222" {
		return base
	}
	return gcpFirewallNameWithSuffix(base, fnv32Hex(strings.Join([]string{
		canonicalGCPFirewallPolicyPart(sourceRanges),
		canonicalGCPFirewallPolicyPart(targetTags),
		canonicalGCPFirewallPolicyPart(ports),
	}, "|")))
}

func gcpFirewallNameWithSuffix(base, suffix string) string {
	maxBaseLen := 63 - len(suffix) - 1
	if len(base) > maxBaseLen {
		base = strings.TrimRight(base[:maxBaseLen], "-")
	}
	if base == "" {
		base = gcpFirewallName
	}
	return base + "-" + suffix
}

func canonicalGCPFirewallPolicyPart(values []string) string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return strings.Join(out, ",")
}

func fnv32Hex(value string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(value))
	return fmt.Sprintf("%08x", hash.Sum32())
}

func gcpRegionFromZone(zone string) string {
	if i := strings.LastIndex(zone, "-"); i > 0 {
		return zone[:i]
	}
	return zone
}

func gcpResourceName(value string) string {
	value = strings.TrimSpace(strings.TrimSuffix(value, "/"))
	if i := strings.LastIndex(value, "/"); i >= 0 {
		return value[i+1:]
	}
	return value
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return proto.String(value)
}

func gcpInstanceToServer(zone string, instance *computepb.Instance) Server {
	if instance == nil {
		return Server{Provider: "gcp", Labels: map[string]string{}}
	}
	s := gcpServerFromInstance(zone, instance.GetName(), instance.GetStatus(), instance.GetMachineType(), instance.GetId(), instance.Labels)
	for _, ni := range instance.GetNetworkInterfaces() {
		for _, ac := range ni.GetAccessConfigs() {
			if ac.GetNatIP() != "" {
				s.PublicNet.IPv4.IP = ac.GetNatIP()
				return s
			}
		}
	}
	return s
}

func gcpInventoryInstanceToServer(zone string, instance *restcompute.Instance) Server {
	s := gcpServerFromInstance(zone, instance.Name, instance.Status, instance.MachineType, instance.Id, instance.Labels)
	for _, ni := range instance.NetworkInterfaces {
		if ni == nil {
			continue
		}
		for _, ac := range ni.AccessConfigs {
			if ac != nil && ac.NatIP != "" {
				s.PublicNet.IPv4.IP = ac.NatIP
				return s
			}
		}
	}
	return s
}

func gcpServerFromInstance(zone, name, status, machineType string, id uint64, labels map[string]string) Server {
	decoded := decodeGCPTailscaleLabels(labels)
	if decoded == nil {
		decoded = make(map[string]string, 1)
	}
	decoded["zone"] = zone
	s := Server{Provider: "gcp", Name: name, CloudID: name, Status: status, ID: int64(id), Labels: decoded}
	s.ServerType.Name = gcpResourceName(machineType)
	return s
}

func gcpLabels(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		out[gcpLabelKey(key)] = gcpLabelValue(value)
	}
	encodeGCPTailscaleLabels(out, labels)
	return out
}

func gcpLabelKey(value string) string {
	out := gcpLabelValue(value)
	if out[0] < 'a' || out[0] > 'z' {
		out = "x" + out
		if len(out) > 63 {
			out = out[:63]
		}
	}
	return out
}

func gcpLabelValue(value string) string {
	value = strings.ToLower(sanitizeProviderLabelValue(value))
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return "unknown"
	}
	return out
}

func IsGCPNotFound(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

func isGCPFallbackProvisioningError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		if apiErr.Code == http.StatusForbidden {
			return isGCPQuotaOrCapacityError(apiErr)
		}
		if apiErr.Code == http.StatusTooManyRequests || apiErr.Code == http.StatusConflict || apiErr.Code >= 500 {
			return true
		}
		if (apiErr.Code == http.StatusBadRequest || apiErr.Code == http.StatusNotFound) && isGCPUnavailableMachineTypeMessage(apiErr.Message) {
			return true
		}
	}
	s := strings.ToLower(err.Error())
	return isGCPQuotaOrCapacityMessage(s) ||
		isGCPUnavailableMachineTypeMessage(s) ||
		isGCPDiskMachineIncompatibilityMessage(s) ||
		strings.Contains(s, "try again")
}

func isGCPDiskMachineIncompatibilityMessage(message string) bool {
	s := strings.ToLower(message)
	disk := strings.Contains(s, "disk type") || strings.Contains(s, "disktype") || strings.Contains(s, "disktypes/")
	machine := strings.Contains(s, "machine type") || strings.Contains(s, "machinetype")
	return disk && machine && (strings.Contains(s, "cannot be used") || strings.Contains(s, "not supported") || strings.Contains(s, "unsupported") || strings.Contains(s, "does not support"))
}

func isGCPQuotaOrCapacityError(apiErr *googleapi.Error) bool {
	if apiErr == nil {
		return false
	}
	var b strings.Builder
	b.WriteString(apiErr.Message)
	b.WriteByte(' ')
	b.WriteString(apiErr.Body)
	for _, item := range apiErr.Errors {
		b.WriteByte(' ')
		b.WriteString(item.Reason)
		b.WriteByte(' ')
		b.WriteString(item.Message)
	}
	return isGCPQuotaOrCapacityMessage(b.String())
}

func isGCPQuotaOrCapacityMessage(message string) bool {
	s := strings.ToLower(message)
	return strings.Contains(s, "quotaexceeded") ||
		strings.Contains(s, "quota exceeded") ||
		strings.Contains(s, "exceeded quota") ||
		strings.Contains(s, "quota '") ||
		strings.Contains(s, "rate limit") ||
		strings.Contains(s, "ratelimit") ||
		strings.Contains(s, "resource_pool_exhausted") ||
		strings.Contains(s, "does not have enough resources") ||
		strings.Contains(s, "capacity")
}

func isGCPUnavailableMachineTypeMessage(message string) bool {
	s := strings.ToLower(message)
	return strings.Contains(s, "/machinetypes/") ||
		strings.Contains(s, "resource.machinetype") ||
		(strings.Contains(s, "machine type") &&
			(strings.Contains(s, "does not exist") ||
				strings.Contains(s, "not found") ||
				strings.Contains(s, "invalid value")))
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

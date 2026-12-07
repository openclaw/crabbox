package aws

import (
	"flag"
	"strings"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

func init() {
	core.RegisterProvider(Provider{})
}

type Provider struct{}

func (Provider) BackendCapabilities() core.Backend { return &awsLeaseBackend{} }

func (Provider) SupportsResourceRequirements(cfg core.Config) bool {
	return cfg.TargetOS == core.TargetLinux && (cfg.Architecture == "" || cfg.Architecture == core.ArchitectureAMD64 || cfg.Architecture == core.ArchitectureARM64)
}

var (
	_ core.ProviderClassProfileProvider             = Provider{}
	_ core.ProviderClassSpecProvider                = Provider{}
	_ core.ProviderReadyPoolImageIdentityCapability = Provider{}
	_ core.ProviderSSHTargetConfigurer              = Provider{}
)

// AWS publishes C7 compute-optimized instances at 2 GiB/vCPU, M7/M8
// general-purpose instances at 4 GiB/vCPU, and R7/R8 memory-optimized instances
// in its EC2 instance-family tables:
// https://docs.aws.amazon.com/ec2/latest/instancetypes/co.html
// https://docs.aws.amazon.com/ec2/latest/instancetypes/gp.html
// https://docs.aws.amazon.com/ec2/latest/instancetypes/mo.html
var memoryGiBPerVCPU = map[string]int{
	"c7a":      2,
	"c7g":      2,
	"c7i":      2,
	"c8i":      2,
	"m7a":      4,
	"m7g":      4,
	"m7i":      4,
	"m8i":      4,
	"m8i-flex": 4,
	"r7a":      8,
	"r7g":      8,
	"r7i":      8,
	"r8i":      8,
}

var classProfiles = buildClassProfiles()

func (Provider) Spec() core.ProviderSpec {
	return core.ProviderSpec{
		Authentication: core.ProviderAuthentication{
			{Route: "direct", Methods: []core.ProviderAuthenticationMethod{core.ProviderAuthenticationSDKCredentials}, Description: "Direct access uses the AWS SDK credential chain."},
			{Route: "brokered", Methods: []core.ProviderAuthenticationMethod{core.ProviderAuthenticationCoordinator}, Description: "The client authenticates to the coordinator; cloud credentials remain server-side."},
		},
		Name:   "aws",
		Family: "aws",
		Kind:   core.ProviderKindSSHLease,
		Targets: []core.TargetSpec{
			{OS: core.TargetLinux},
			{OS: core.TargetWindows, WindowsMode: "normal"},
			{OS: core.TargetWindows, WindowsMode: "wsl2"},
			{OS: core.TargetMacOS},
		},
		Features:         core.FeatureSet{core.FeatureSSH, core.FeatureCrabboxSync, core.FeatureCleanup, core.FeatureDesktop, core.FeatureBrowser, core.FeatureCode, core.FeatureRunSession, core.FeatureTailscale},
		Coordinator:      core.CoordinatorSupported,
		ClassDisposition: core.ProviderClassDispositionMapped,
	}
}

type flagValues struct {
	NestedVirtualization *bool
}

func (Provider) RegisterFlags(fs *flag.FlagSet, defaults core.Config) any {
	return flagValues{
		NestedVirtualization: fs.Bool("aws-nested-virtualization", defaults.AWSNestedVirtualization, "AWS Linux: enable nested virtualization (/dev/kvm) on a supported Intel instance family (config: aws.nestedVirtualization, env: CRABBOX_AWS_NESTED_VIRTUALIZATION)"),
	}
}

func (Provider) ApplyFlags(cfg *core.Config, fs *flag.FlagSet, values any) error {
	cfg.AWSSSHTransport = strings.ToLower(strings.TrimSpace(cfg.AWSSSHTransport))
	if cfg.AWSSSHTransport == "" {
		cfg.AWSSSHTransport = core.AWSSSHTransportDirect
	}
	if cfg.AWSSSHTransport != core.AWSSSHTransportDirect && cfg.AWSSSHTransport != core.AWSSSHTransportSSM {
		return core.Exit(2, "aws sshTransport must be direct or ssm")
	}
	flags, _ := values.(flagValues)
	if fs != nil && flags.NestedVirtualization != nil && core.FlagWasSet(fs, "aws-nested-virtualization") {
		if cfg.AWSNestedVirtualization != *flags.NestedVirtualization && !cfg.ServerTypeExplicit {
			// Class selection depends on this option; let lease flags re-resolve it.
			cfg.ServerType = ""
		}
		cfg.AWSNestedVirtualization = *flags.NestedVirtualization
		core.RecordProviderFlagInputs(cfg, true, "aws")
	}
	if fs != nil && cfg.AWSNestedVirtualization {
		if pool := fs.Lookup("pool"); pool != nil && strings.TrimSpace(pool.Value.String()) != "" {
			return core.Exit(2, "aws.nestedVirtualization is unsupported with --pool; request a new lease so KVM capability can be guaranteed")
		}
	}
	return nil
}

func (Provider) ConfigureSSHTarget(target *core.SSHTarget, readyCommand string) {
	if target.TargetOS == core.TargetLinux {
		// The tmpfs marker proves this boot completed bootstrap, including any
		// optional cloud-final setup. Older guests retain their cloud-init gate.
		target.ReadinessStatus = awsLinuxReadinessStatus
		target.ReadyCheck = "if systemctl cat crabbox-workspace-ready.service >/dev/null 2>&1; then test -f /run/crabbox/workspace-ready; else timeout 20m cloud-init status --wait >/tmp/crabbox-cloud-init.log 2>&1; fi && " + readyCommand
	}
}

func (Provider) ReadyPoolImageIdentityMatchesLease(req core.ProviderReadyPoolImageIdentityRequest) bool {
	image := req.Lease.Image
	return req.Identity.Provider == "aws" &&
		req.Lease.Provider == "aws" &&
		image != nil &&
		image.Provider == "aws" &&
		image.Kind == "aws-ami" &&
		image.ID == req.Identity.ID &&
		image.Region == req.Identity.Scope &&
		req.Lease.Region == req.Identity.Scope
}

func (Provider) PrepareLeaseClaimEndpoint(existing core.LeaseClaim, provider, slug string, server core.Server, allowProviderMetadata bool) (core.Server, error) {
	_ = allowProviderMetadata
	if provider != "aws" {
		return core.Server{}, core.Exit(2, "refusing to rewrite AWS lease=%s as provider=%s", existing.LeaseID, provider)
	}
	if slug != existing.Slug || server.Labels["lease"] != existing.LeaseID || server.Labels["slug"] != existing.Slug {
		return core.Server{}, core.Exit(2, "refusing to rewrite AWS lease=%s with mismatched label identity", existing.LeaseID)
	}
	if existing.CloudID != "" && server.CloudID != "" && existing.CloudID != server.CloudID {
		return core.Server{}, core.Exit(2, "refusing to rewrite AWS lease=%s with stale instance identity", existing.LeaseID)
	}
	labels, conflict := shared.PreserveClaimIdentityLabels(server.Labels, existing.Labels, "aws_key_pair_id", "aws_account_id")
	if conflict != "" {
		return core.Server{}, core.Exit(2, "refusing to rewrite AWS lease=%s with mismatched %s", existing.LeaseID, conflict)
	}
	server.Labels = labels
	return server, nil
}

func (Provider) ServerTypeForConfig(cfg core.Config) string {
	candidates := awsCandidatesForConfig(cfg)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

func (Provider) ClassProfiles() []core.ProviderClassProfile {
	return classProfiles
}

func (Provider) ClassSpecs() []core.ClassSpec {
	return core.ProviderClassSpecsFromProfiles(classProfiles)
}

func buildClassProfiles() []core.ProviderClassProfile {
	profiles := make([]core.ProviderClassProfile, 0, 30)
	for _, class := range core.CanonicalProviderClasses() {
		profiles = append(profiles,
			awsClassProfile(class, core.TargetLinux, "", core.ProviderClassArchitectureAMD64, awsInstanceTypeCandidatesForClass(class)),
			awsClassProfile(class, core.TargetLinux, "", core.ProviderClassArchitectureARM64, awsARM64InstanceTypeCandidatesForClass(class)),
			awsClassProfile(class, core.TargetWindows, core.WindowsModeNormal, core.ProviderClassArchitectureAMD64, awsWindowsInstanceTypeCandidatesForClass(class)),
			awsClassProfile(class, core.TargetWindows, core.WindowsModeWSL2, core.ProviderClassArchitectureAMD64, awsWSL2InstanceTypeCandidatesForClass(class)),
			awsClassProfile(class, core.TargetMacOS, "", core.ProviderClassArchitectureMixed, awsMacOSInstanceTypeCandidates()),
		)
	}
	return profiles
}

func awsClassProfile(class, target, windowsMode string, architecture core.ProviderClassArchitecture, candidates []string) core.ProviderClassProfile {
	machines := make([]core.ProviderClassMachine, 0, len(candidates))
	for _, instanceType := range candidates {
		machineArchitecture := architecture
		if architecture == core.ProviderClassArchitectureMixed {
			machineArchitecture = core.ProviderClassArchitectureARM64
			if instanceType == "mac1.metal" {
				machineArchitecture = core.ProviderClassArchitectureAMD64
			}
		}
		machines = append(machines, awsClassMachine(instanceType, machineArchitecture))
	}
	return core.ProviderClassProfileFromMachines(class, target, windowsMode, architecture, machines)
}

func awsCandidatesForConfig(cfg core.Config) []string {
	if candidates, selected := (Provider{}).LaunchCandidateOverride(cfg); selected {
		return candidates
	}
	if candidates, matched := core.ProviderClassCandidatesForProfiles((Provider{}).ClassProfilesForConfig(cfg), cfg); matched {
		return candidates
	}
	if core.IsCanonicalProviderClass(cfg.Class) {
		return nil
	}
	if cfg.TargetOS == core.TargetMacOS {
		standard := cfg
		standard.Class = "standard"
		candidates, _ := core.ProviderClassCandidatesForProfiles(classProfiles, standard)
		return candidates
	}
	if cfg.TargetOS == core.TargetWindows {
		if cfg.WindowsMode == core.WindowsModeWSL2 {
			return awsWSL2InstanceTypeCandidatesForClass(cfg.Class)
		}
		return awsWindowsInstanceTypeCandidatesForClass(cfg.Class)
	}
	if cfg.Architecture == core.ArchitectureARM64 {
		return awsARM64InstanceTypeCandidatesForClass(cfg.Class)
	}
	return awsInstanceTypeCandidatesForClass(cfg.Class)
}

func awsClassMachine(instanceType string, architecture core.ProviderClassArchitecture) core.ProviderClassMachine {
	vcpus, memoryGiB := instanceShape(instanceType)
	machine := core.ProviderClassMachine{Type: instanceType, Architecture: architecture}
	if vcpus > 0 {
		machine.VCPU = &vcpus
	}
	if memoryGiB > 0 {
		machine.Memory = &core.ProviderMemory{Value: float64(memoryGiB), Unit: core.ProviderMemoryUnitGiB}
	}
	return machine
}

func instanceShape(instanceType string) (int, int) {
	vcpus := core.AWSInstanceTypeVCPUs(instanceType)
	if vcpus == 0 {
		return 0, 0
	}
	switch instanceType {
	case "t3.small", "t4g.small":
		return vcpus, 2
	case "t3.large":
		return vcpus, 8
	}
	family, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(instanceType)), ".")
	if !ok {
		return vcpus, 0
	}
	return vcpus, vcpus * memoryGiBPerVCPU[family]
}

func awsInstanceTypeCandidatesForClass(class string) []string {
	switch class {
	case "tiny":
		return []string{"m7a.large", "m7i.large", "c7a.xlarge", "c7i.xlarge", "t3.small"}
	case "small":
		return []string{"c7a.2xlarge", "c7i.2xlarge", "m7a.xlarge", "m7i.xlarge", "c7a.xlarge", "t3.small"}
	case "standard":
		return []string{"c7a.8xlarge", "c7i.8xlarge", "m7a.8xlarge", "m7i.8xlarge", "c7a.4xlarge", "t3.small"}
	case "fast":
		return []string{"c7a.16xlarge", "c7i.16xlarge", "m7a.16xlarge", "m7i.16xlarge", "c7a.12xlarge", "c7a.8xlarge", "t3.small"}
	case "large":
		return []string{"c7a.24xlarge", "c7i.24xlarge", "m7a.24xlarge", "m7i.24xlarge", "r7a.24xlarge", "c7a.16xlarge", "c7a.12xlarge", "t3.small"}
	case "beast":
		return []string{"c7a.48xlarge", "c7i.48xlarge", "m7a.48xlarge", "m7i.48xlarge", "r7a.48xlarge", "c7a.32xlarge", "c7i.32xlarge", "m7a.32xlarge", "c7a.24xlarge", "c7a.16xlarge", "t3.small"}
	default:
		return []string{class}
	}
}

func awsARM64InstanceTypeCandidatesForClass(class string) []string {
	switch class {
	case "tiny":
		return []string{"m7g.large", "c7g.xlarge", "r7g.large", "t4g.small"}
	case "small":
		return []string{"c7g.2xlarge", "m7g.xlarge", "r7g.large", "c7g.xlarge", "t4g.small"}
	case "standard":
		return []string{"c7g.8xlarge", "m7g.8xlarge", "r7g.8xlarge", "c7g.4xlarge", "t4g.small"}
	case "fast":
		return []string{"c7g.16xlarge", "m7g.16xlarge", "r7g.16xlarge", "c7g.12xlarge", "c7g.8xlarge", "t4g.small"}
	case "large", "beast":
		return []string{"c7g.16xlarge", "m7g.16xlarge", "r7g.16xlarge", "c7g.12xlarge", "t4g.small"}
	default:
		return []string{class}
	}
}

func awsWindowsInstanceTypeCandidatesForClass(class string) []string {
	switch class {
	case "tiny":
		return []string{"m7a.large", "m7i.large", "t3.large"}
	case "small":
		return []string{"c7a.2xlarge", "c7i.2xlarge", "m7a.xlarge", "m7i.xlarge", "t3.xlarge", "t3.large"}
	case "standard":
		return []string{"m7i.large", "m7a.large", "t3.large"}
	case "fast":
		return []string{"m7i.xlarge", "m7a.xlarge", "t3.xlarge", "t3.large"}
	case "large":
		return []string{"m7i.2xlarge", "m7a.2xlarge", "t3.2xlarge", "t3.large"}
	case "beast":
		return []string{"m7i.4xlarge", "m7a.4xlarge", "m7i.2xlarge", "t3.large"}
	default:
		return []string{class}
	}
}

func awsWSL2InstanceTypeCandidatesForClass(class string) []string {
	switch class {
	case "tiny":
		return []string{"m8i.large", "m8i-flex.large", "c8i.xlarge", "r8i.large"}
	case "small":
		return []string{"c8i.2xlarge", "m8i.xlarge", "m8i-flex.xlarge", "r8i.large", "c8i.xlarge", "m8i.large"}
	case "standard":
		return []string{"m8i.large", "m8i-flex.large", "c8i.large", "r8i.large"}
	case "fast":
		return []string{"m8i.xlarge", "m8i-flex.xlarge", "c8i.xlarge", "r8i.xlarge", "m8i.large"}
	case "large":
		return []string{"m8i.2xlarge", "m8i-flex.2xlarge", "c8i.2xlarge", "r8i.2xlarge", "m8i.large"}
	case "beast":
		return []string{"m8i.4xlarge", "m8i-flex.4xlarge", "c8i.4xlarge", "r8i.4xlarge", "m8i.2xlarge", "m8i.large"}
	default:
		return []string{class}
	}
}

func awsMacOSInstanceTypeCandidates() []string {
	return []string{"mac2.metal", "mac2-m2.metal", "mac2-m2pro.metal", "mac-m4.metal", "mac-m4pro.metal", "mac-m4max.metal", "mac2-m1ultra.metal", "mac-m3ultra.metal", "mac1.metal"}
}

func (p Provider) Configure(cfg core.Config, rt core.Runtime) (core.Backend, error) {
	if cfg.AWSStockImage && !core.ShouldUseCoordinator(cfg, p.Spec()) {
		return nil, core.Exit(2, "aws.stockImage requires brokered AWS leases")
	}
	return NewAWSLeaseBackend(p.Spec(), cfg, rt), nil
}

func (Provider) NativeCheckpointCapability(req core.NativeCheckpointRequest) (core.NativeCheckpointCapability, bool) {
	if req.Server.CloudID == "" {
		return core.NativeCheckpointCapability{}, false
	}
	targetOS := shared.FirstNonEmpty(req.Target.TargetOS, req.Config.TargetOS)
	strategy := core.NormalizeCheckpointStrategy(req.Strategy)
	if isWindowsNativeTarget(req) {
		if req.StrategyExplicit && strategy != core.CheckpointStrategyImage {
			return core.NativeCheckpointCapability{}, false
		}
		return core.NativeCheckpointCapability{
			Kind:         core.CheckpointKindAWSAMI,
			Direct:       req.Config.Coordinator == "",
			RetireSource: true,
		}, true
	}
	if targetOS != core.TargetLinux && targetOS != core.TargetMacOS {
		return core.NativeCheckpointCapability{}, false
	}
	if req.Config.Coordinator == "" {
		if targetOS != core.TargetMacOS && strategy != core.CheckpointStrategyImage {
			return core.NativeCheckpointCapability{}, false
		}
		return core.NativeCheckpointCapability{Kind: core.CheckpointKindAWSAMI, Direct: true, RetireSource: true}, true
	}
	if targetOS == core.TargetMacOS || strategy == core.CheckpointStrategyImage {
		return core.NativeCheckpointCapability{Kind: core.CheckpointKindAWSAMI, RetireSource: true}, true
	}
	return core.NativeCheckpointCapability{Kind: core.CheckpointKindAWSEBS, RetireSource: true}, true
}

func isWindowsNativeTarget(req core.NativeCheckpointRequest) bool {
	return shared.FirstNonEmpty(req.Target.TargetOS, req.Config.TargetOS) == core.TargetWindows && shared.FirstNonEmpty(req.Target.WindowsMode, req.Config.WindowsMode) == core.WindowsModeNormal
}

func (Provider) ApplyNativeCheckpointForkConfig(req core.NativeCheckpointForkRequest) error {
	cfg := req.Config
	switch req.Record.Kind {
	case core.CheckpointKindAWSAMI:
		cfg.AWSAMI = req.Record.ImageID
	case core.CheckpointKindAWSEBS:
		cfg.AWSSnapshot = req.Record.ImageID
	default:
		return core.Exit(2, "provider=aws does not support checkpoint kind=%s", req.Record.Kind)
	}
	if req.Record.Region != "" {
		cfg.AWSRegion = req.Record.Region
	}
	if cfg.TargetOS == core.TargetMacOS {
		if req.Record.Direct && req.Record.HostID != "" {
			cfg.HostID = req.Record.HostID
			cfg.AWSMacHostID = req.Record.HostID
		}
		if !req.MarketExplicit {
			cfg.Capacity.Market = "on-demand"
		}
		core.NormalizeTargetConfig(cfg)
	}
	return nil
}

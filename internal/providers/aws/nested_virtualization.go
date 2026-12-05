package aws

import (
	"sort"
	"strings"

	core "github.com/openclaw/crabbox/internal/cli"
)

// awsNestedVirtualizationFamilies lists the virtual instance families that
// accept CpuOptions.NestedVirtualization=enabled:
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/amazon-ec2-nested-virtualization.html
// Keep in sync with awsNestedVirtualizationFamilies in worker/src/config.ts.
var awsNestedVirtualizationFamilies = map[string]bool{
	"c7i": true, "c7i-flex": true, "c8i": true, "c8id": true, "c8i-flex": true,
	"m7i": true, "m7i-flex": true, "m8i": true, "m8id": true, "m8i-flex": true,
	"r7i": true, "r7iz": true, "r8i": true, "r8id": true, "r8i-flex": true,
	"x8i": true, "i7i": true, "i7ie": true,
}

// awsInstanceTypeSupportsLinuxNestedVirtualization reports whether a virtual
// instance type accepts CpuOptions.NestedVirtualization. Bare-metal sizes are
// excluded: they expose hardware virtualization without the CPU option.
func awsInstanceTypeSupportsLinuxNestedVirtualization(instanceType string) bool {
	family, size, _ := strings.Cut(strings.ToLower(strings.TrimSpace(instanceType)), ".")
	return awsNestedVirtualizationFamilies[family] && size != "" && !strings.HasPrefix(size, "metal")
}

// awsInstanceTypeIsBareMetal reports *.metal* sizes, which expose /dev/kvm to
// the guest directly.
func awsInstanceTypeIsBareMetal(instanceType string) bool {
	_, size, ok := strings.Cut(strings.ToLower(strings.TrimSpace(instanceType)), ".")
	return ok && strings.HasPrefix(size, "metal")
}

// awsInstanceTypeProvidesLinuxKVM reports whether an aws.nestedVirtualization
// Linux lease can use the instance type: a supported virtual family (with the
// CPU option) or a bare-metal size.
func awsInstanceTypeProvidesLinuxKVM(instanceType string) bool {
	return awsInstanceTypeSupportsLinuxNestedVirtualization(instanceType) || awsInstanceTypeIsBareMetal(instanceType)
}

// awsNestedVirtualizationInstanceTypeCandidatesForClass mirrors the default
// Linux amd64 class sizes using families that support nested virtualization.
// Keep in sync with awsNestedVirtualizationInstanceTypeCandidates in
// worker/src/config.ts.
func awsNestedVirtualizationInstanceTypeCandidatesForClass(class string) []string {
	switch class {
	case "tiny":
		return []string{"m8i.large", "m7i.large", "c8i.xlarge", "c7i.xlarge"}
	case "small":
		return []string{"c8i.2xlarge", "c7i.2xlarge", "m8i.xlarge", "m7i.xlarge", "c8i.xlarge", "c7i.xlarge"}
	case "standard":
		return []string{"c8i.8xlarge", "c7i.8xlarge", "m8i.8xlarge", "m7i.8xlarge", "c8i.4xlarge", "c7i.4xlarge"}
	case "fast":
		return []string{"c8i.16xlarge", "c7i.16xlarge", "m8i.16xlarge", "m7i.16xlarge", "c8i.12xlarge", "c7i.12xlarge", "c8i.8xlarge"}
	case "large":
		return []string{"c8i.24xlarge", "c7i.24xlarge", "m8i.24xlarge", "m7i.24xlarge", "r8i.24xlarge", "r7i.24xlarge", "c8i.16xlarge", "c7i.16xlarge"}
	case "beast":
		return []string{"c8i.48xlarge", "c7i.48xlarge", "m8i.48xlarge", "m7i.48xlarge", "r8i.48xlarge", "r7i.48xlarge", "c8i.32xlarge", "c8i.24xlarge", "c7i.24xlarge"}
	default:
		return nil
	}
}

// awsNestedVirtualizationFallbackInstanceType is the last-resort candidate for
// noncanonical class selectors, matching t3.small for ordinary Linux leases.
const awsNestedVirtualizationFallbackInstanceType = "m7i.large"

// awsLinuxNestedVirtualization reports an aws.nestedVirtualization Linux lease.
// Windows WSL2 leases always enable nested virtualization separately.
func awsLinuxNestedVirtualization(cfg core.Config) bool {
	return cfg.AWSNestedVirtualization && core.NormalizeTargetOS(cfg.TargetOS) == core.TargetLinux
}

func awsNestedVirtualizationFamilyList() string {
	families := make([]string, 0, len(awsNestedVirtualizationFamilies))
	for family := range awsNestedVirtualizationFamilies {
		families = append(families, family)
	}
	sort.Strings(families)
	return strings.Join(families, ", ")
}

// ValidateConfig admits aws.nestedVirtualization only where
// the lease can expose /dev/kvm: AWS Linux amd64 on a supported virtual family
// or a bare-metal size. Windows WSL2 already enables nested virtualization.
func (Provider) ValidateConfig(cfg core.Config) error {
	if !cfg.AWSNestedVirtualization {
		return nil
	}
	switch core.NormalizeTargetOS(cfg.TargetOS) {
	case core.TargetLinux:
	case core.TargetWindows:
		if cfg.WindowsMode == core.WindowsModeWSL2 {
			return nil
		}
		return core.Exit(2, "aws.nestedVirtualization requires target=linux; target=windows windows.mode=normal is not supported (windows.mode=wsl2 always enables it)")
	default:
		return core.Exit(2, "aws.nestedVirtualization requires target=linux; target=%s is not supported", cfg.TargetOS)
	}
	if core.EffectiveArchitectureForConfig(cfg) != core.ArchitectureAMD64 {
		return core.Exit(2, "aws.nestedVirtualization requires architecture=amd64; AWS supports nested virtualization only on Intel instance families")
	}
	if cfg.ServerTypeExplicit {
		if !awsInstanceTypeProvidesLinuxKVM(cfg.ServerType) {
			return core.Exit(2, "aws.nestedVirtualization requires an instance type with AWS nested virtualization (%s) or a *.metal* size; %s is not supported. Use --type c8i.2xlarge or omit --type and choose class=tiny|small|standard|fast|large|beast", awsNestedVirtualizationFamilyList(), cfg.ServerType)
		}
		return nil
	}
	if !core.IsCanonicalProviderClass(cfg.Class) && !awsInstanceTypeProvidesLinuxKVM(cfg.Class) {
		return core.Exit(2, "aws.nestedVirtualization requires class=tiny|small|standard|fast|large|beast or an instance type with AWS nested virtualization (%s); class=%s is not supported", awsNestedVirtualizationFamilyList(), cfg.Class)
	}
	return nil
}

func (Provider) CoordinatorRequestFields(cfg core.Config) map[string]any {
	if cfg.AWSNestedVirtualization {
		return map[string]any{"awsNestedVirtualization": true}
	}
	return nil
}

func (Provider) ClassProfilesForConfig(cfg core.Config) []core.ProviderClassProfile {
	if !awsLinuxNestedVirtualization(cfg) {
		return classProfiles
	}
	profiles := make([]core.ProviderClassProfile, 0, 6)
	for _, class := range core.CanonicalProviderClasses() {
		profiles = append(profiles, awsClassProfile(class, core.TargetLinux, "", core.ProviderClassArchitectureAMD64, awsNestedVirtualizationInstanceTypeCandidatesForClass(class)))
	}
	return profiles
}

func (Provider) LaunchCandidateOverride(cfg core.Config) ([]string, bool) {
	if !awsLinuxNestedVirtualization(cfg) {
		return nil, false
	}
	if cfg.ServerTypeExplicit {
		return []string{cfg.ServerType}, true
	}
	candidates, _ := core.ProviderClassCandidatesForProfiles((Provider{}).ClassProfilesForConfig(cfg), cfg)
	if !core.IsCanonicalProviderClass(cfg.Class) {
		candidates = []string{cfg.Class, awsNestedVirtualizationFallbackInstanceType}
	}
	if cfg.ServerType != cfg.Class && !core.IsCanonicalProviderClass(cfg.ServerType) && awsInstanceTypeProvidesLinuxKVM(cfg.ServerType) {
		candidates = append([]string{cfg.ServerType}, candidates...)
	}
	out := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if awsInstanceTypeProvidesLinuxKVM(candidate) && !seen[candidate] {
			out = append(out, candidate)
			seen[candidate] = true
		}
	}
	return out, true
}

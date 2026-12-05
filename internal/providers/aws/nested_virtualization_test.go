package aws

import (
	"flag"
	"io"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestAWSNestedVirtualizationFlag(t *testing.T) {
	fs := flag.NewFlagSet("warmup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	values := (Provider{}).RegisterFlags(fs, core.Config{})
	if err := fs.Parse([]string{"--aws-nested-virtualization"}); err != nil {
		t.Fatal(err)
	}
	cfg := core.Config{Provider: "aws", TargetOS: core.TargetLinux, Class: "beast", ServerType: "c7a.48xlarge", AWSSSHTransport: " SSM "}
	if err := (Provider{}).ApplyFlags(&cfg, fs, values); err != nil {
		t.Fatal(err)
	}
	if !cfg.AWSNestedVirtualization {
		t.Fatal("--aws-nested-virtualization did not enable aws.nestedVirtualization")
	}
	if cfg.AWSSSHTransport != core.AWSSSHTransportSSM {
		t.Fatalf("SSH transport=%q, want normalized SSM alongside nested virtualization", cfg.AWSSSHTransport)
	}
	if cfg.ServerType != "" {
		t.Fatalf("serverType=%q, want class selection to re-resolve", cfg.ServerType)
	}
	if got := (Provider{}).ServerTypeForConfig(cfg); got != "c8i.48xlarge" {
		t.Fatalf("ServerTypeForConfig=%q want c8i.48xlarge", got)
	}

	exact := core.Config{Provider: "aws", TargetOS: core.TargetLinux, Class: "beast", ServerType: "c8i.2xlarge", ServerTypeExplicit: true}
	if err := (Provider{}).ApplyFlags(&exact, fs, values); err != nil {
		t.Fatal(err)
	}
	if exact.ServerType != "c8i.2xlarge" {
		t.Fatalf("explicit serverType changed to %q", exact.ServerType)
	}
}

func TestAWSNestedVirtualizationFlagUnsetKeepsConfig(t *testing.T) {
	fs := flag.NewFlagSet("warmup", flag.ContinueOnError)
	values := (Provider{}).RegisterFlags(fs, core.Config{})
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	cfg := core.Config{Provider: "aws", TargetOS: core.TargetLinux, Class: "small", ServerType: "c8i.2xlarge", AWSNestedVirtualization: true}
	if err := (Provider{}).ApplyFlags(&cfg, fs, values); err != nil {
		t.Fatal(err)
	}
	if !cfg.AWSNestedVirtualization || cfg.ServerType != "c8i.2xlarge" {
		t.Fatalf("cfg changed without the flag: nested=%v serverType=%q", cfg.AWSNestedVirtualization, cfg.ServerType)
	}
	if got := (Provider{}).ServerTypeForConfig(core.Config{Provider: "aws", TargetOS: core.TargetLinux, Class: "small"}); got != "c7a.2xlarge" {
		t.Fatalf("default ServerTypeForConfig=%q want c7a.2xlarge", got)
	}
}

func TestAWSInstanceTypeNestedVirtualizationFamilies(t *testing.T) {
	for _, tc := range []struct {
		instanceType string
		virtual      bool
		kvm          bool
	}{
		{"c8i.2xlarge", true, true},
		{"C8I.2XLARGE", true, true},
		{"m8i-flex.large", true, true},
		{"m7i.large", true, true},
		{"m7i-flex.xlarge", true, true},
		{"c7i.4xlarge", true, true},
		{"c7i-flex.large", true, true},
		{"c8id.4xlarge", true, true},
		{"c8i-flex.large", true, true},
		{"m8id.large", true, true},
		{"r7i.large", true, true},
		{"r7iz.large", true, true},
		{"r8i.large", true, true},
		{"r8id.large", true, true},
		{"r8i-flex.large", true, true},
		{"x8i.large", true, true},
		{"i7i.large", true, true},
		{"i7ie.large", true, true},
		{"c7i.metal-24xl", false, true},
		{"m5.metal", false, true},
		{"c7a.2xlarge", false, false},
		{"m7a.large", false, false},
		{"t3.small", false, false},
		{"c7g.2xlarge", false, false},
		{"c8i", false, false},
		{"", false, false},
	} {
		if got := awsInstanceTypeSupportsLinuxNestedVirtualization(tc.instanceType); got != tc.virtual {
			t.Errorf("awsInstanceTypeSupportsLinuxNestedVirtualization(%q)=%v want %v", tc.instanceType, got, tc.virtual)
		}
		if got := awsInstanceTypeProvidesLinuxKVM(tc.instanceType); got != tc.kvm {
			t.Errorf("awsInstanceTypeProvidesLinuxKVM(%q)=%v want %v", tc.instanceType, got, tc.kvm)
		}
	}
}

func TestAWSNestedVirtualizationClassCandidatesStayInSupportedFamilies(t *testing.T) {
	for _, class := range core.CanonicalProviderClasses() {
		candidates := awsNestedVirtualizationInstanceTypeCandidatesForClass(class)
		if len(candidates) == 0 {
			t.Fatalf("class=%s has no nested virtualization candidates", class)
		}
		for _, candidate := range candidates {
			if !awsInstanceTypeSupportsLinuxNestedVirtualization(candidate) {
				t.Errorf("class=%s candidate %q lacks nested virtualization", class, candidate)
			}
		}
	}
	if !awsInstanceTypeSupportsLinuxNestedVirtualization(awsNestedVirtualizationFallbackInstanceType) {
		t.Fatalf("fallback %q lacks nested virtualization", awsNestedVirtualizationFallbackInstanceType)
	}
}

func TestAWSLaunchCandidatesWithNestedVirtualization(t *testing.T) {
	base := core.Config{Provider: "aws", TargetOS: core.TargetLinux, Architecture: core.ArchitectureAMD64, AWSNestedVirtualization: true}

	beast := base
	beast.Class = "beast"
	// A stored default from the non-nested table is dropped rather than launched.
	beast.ServerType = "c7a.48xlarge"
	got := core.AWSLaunchCandidates(beast)
	if len(got) == 0 || got[0] != "c8i.48xlarge" {
		t.Fatalf("beast candidates=%v want c8i.48xlarge first", got)
	}
	for _, candidate := range got {
		if !awsInstanceTypeSupportsLinuxNestedVirtualization(candidate) {
			t.Fatalf("candidate %q lacks nested virtualization: %v", candidate, got)
		}
	}

	literal := base
	literal.Class = "c8i.4xlarge"
	if got := core.AWSLaunchCandidates(literal); strings.Join(got, ",") != "c8i.4xlarge,m7i.large" {
		t.Fatalf("literal class candidates=%v", got)
	}

	exact := base
	exact.Class = "beast"
	exact.ServerType = "c8i.2xlarge"
	exact.ServerTypeExplicit = true
	if got := core.AWSLaunchCandidates(exact); strings.Join(got, ",") != "c8i.2xlarge" {
		t.Fatalf("exact candidates=%v", got)
	}

	off := base
	off.AWSNestedVirtualization = false
	off.Class = "beast"
	if got := core.AWSLaunchCandidates(off); got[0] != "c7a.48xlarge" || got[len(got)-1] != "t3.small" {
		t.Fatalf("default candidates changed: %v", got)
	}
}

func TestValidateProviderTargetAWSNestedVirtualization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*core.Config)
		want   string
	}{
		{name: "class", mutate: func(cfg *core.Config) { cfg.Class = "small" }},
		{name: "supported type", mutate: func(cfg *core.Config) { cfg.ServerType, cfg.ServerTypeExplicit = "c8i.2xlarge", true }},
		{name: "metal type", mutate: func(cfg *core.Config) { cfg.ServerType, cfg.ServerTypeExplicit = "c7i.metal-24xl", true }},
		{name: "wsl2", mutate: func(cfg *core.Config) { cfg.TargetOS, cfg.WindowsMode = core.TargetWindows, core.WindowsModeWSL2 }},
		{name: "unsupported type", mutate: func(cfg *core.Config) { cfg.ServerType, cfg.ServerTypeExplicit = "c7a.2xlarge", true }, want: "c7a.2xlarge is not supported"},
		{name: "unsupported class literal", mutate: func(cfg *core.Config) { cfg.Class = "t3.large" }, want: "class=t3.large is not supported"},
		{name: "arm64", mutate: func(cfg *core.Config) { cfg.Architecture = core.ArchitectureARM64 }, want: "requires architecture=amd64"},
		{name: "native windows", mutate: func(cfg *core.Config) { cfg.TargetOS = core.TargetWindows }, want: "requires target=linux"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := core.Config{TargetOS: core.TargetLinux, WindowsMode: core.WindowsModeNormal, Architecture: core.ArchitectureAMD64}
			cfg.Provider = "aws"
			cfg.TargetOS = core.TargetLinux
			cfg.Class = "beast"
			cfg.AWSNestedVirtualization = true
			tc.mutate(&cfg)
			err := (Provider{}).ValidateConfig(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestAWSNestedVirtualizationRejectsPool(t *testing.T) {
	for _, fromFlag := range []bool{false, true} {
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		fs.String("pool", "", "")
		cfg := core.Config{Provider: "aws", AWSNestedVirtualization: !fromFlag}
		values := (Provider{}).RegisterFlags(fs, cfg)
		args := []string{"--pool", "example"}
		if fromFlag {
			args = append(args, "--aws-nested-virtualization")
		}
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if err := (Provider{}).ApplyFlags(&cfg, fs, values); err == nil || !strings.Contains(err.Error(), "unsupported with --pool") {
			t.Fatalf("flag=%v: pool admission=%v", fromFlag, err)
		}
	}
}

func TestAWSNestedVirtualizationCoordinatorFields(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		fields := (Provider{}).CoordinatorRequestFields(core.Config{AWSNestedVirtualization: enabled})
		_, present := fields["awsNestedVirtualization"]
		if present != enabled {
			t.Fatalf("enabled=%v fields=%v", enabled, fields)
		}
	}
}

func TestAWSNestedVirtualizationPoolCanDisableConfiguredOption(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.String("pool", "", "")
	cfg := core.Config{Provider: "aws", AWSNestedVirtualization: true}
	values := (Provider{}).RegisterFlags(fs, cfg)
	if err := fs.Parse([]string{"--pool", "example", "--aws-nested-virtualization=false"}); err != nil {
		t.Fatal(err)
	}
	if err := (Provider{}).ApplyFlags(&cfg, fs, values); err != nil {
		t.Fatal(err)
	}
	if cfg.AWSNestedVirtualization {
		t.Fatal("explicit disable ignored")
	}
}

func TestAWSNestedVirtualizationClassProfileShapes(t *testing.T) {
	profiles := (Provider{}).ClassProfilesForConfig(core.Config{TargetOS: core.TargetLinux, AWSNestedVirtualization: true})
	for _, profile := range profiles {
		for _, machine := range append([]core.ProviderClassMachine{profile.Primary}, profile.Fallbacks...) {
			if machine.VCPU == nil || *machine.VCPU <= 0 || machine.Memory == nil || machine.Memory.Value <= 0 {
				t.Fatalf("class %s candidate %s lacks CPU/memory metadata", profile.Class, machine.Type)
			}
		}
	}
}

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestAWSCapacityRecommendationsWithNestedVirtualization(t *testing.T) {
	cfg := Config{Provider: "aws", TargetOS: targetLinux, Architecture: ArchitectureAMD64, AWSNestedVirtualization: true}
	recommendations := awsCapacityRecommendationCandidates(cfg)
	if len(recommendations) == 0 {
		t.Fatal("no recommendations")
	}
	for _, recommendation := range recommendations {
		if !strings.HasPrefix(recommendation.serverType, "c8i.") && !strings.HasPrefix(recommendation.serverType, "m8i.") {
			t.Fatalf("recommendation %+v lacks nested virtualization", recommendation)
		}
	}
}

func TestApplyAWSRunInstanceTargetOptionsLinuxNestedVirtualization(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want bool
	}{
		{"linux nested", Config{TargetOS: targetLinux, ServerType: "c8i.2xlarge", AWSNestedVirtualization: true}, true},
		{"linux metal", Config{TargetOS: targetLinux, ServerType: "c7i.metal-24xl", AWSNestedVirtualization: true}, false},
		{"linux default", Config{TargetOS: targetLinux, ServerType: "c8i.2xlarge"}, false},
		{"wsl2", Config{TargetOS: targetWindows, WindowsMode: windowsModeWSL2, ServerType: "m8i.large"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &ec2.RunInstancesInput{}
			applyAWSRunInstanceTargetOptions(input, tc.cfg)
			got := input.CpuOptions != nil && input.CpuOptions.NestedVirtualization == types.NestedVirtualizationSpecificationEnabled
			if got != tc.want {
				t.Fatalf("nested=%v want %v (CpuOptions=%#v)", got, tc.want, input.CpuOptions)
			}
		})
	}
}

func TestCoordinatorAWSNestedVirtualizationInput(t *testing.T) {
	for _, tc := range []struct {
		name, provider, file, env string
		want                      bool
		wantServerType            string
	}{
		{"environment", "aws", "", "1", true, "c8i.48xlarge"},
		{"file", "aws", "aws:\n  nestedVirtualization: true\n", "", true, "c8i.48xlarge"},
		{"environment overrides file", "aws", "aws:\n  nestedVirtualization: true\n", "0", false, "c7a.48xlarge"},
		{"unset", "aws", "", "", false, "c7a.48xlarge"},
		{"other provider", "gcp", "aws:\n  nestedVirtualization: true\n", "1", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			configPath := filepath.Join(home, "crabbox.yaml")
			t.Setenv("CRABBOX_CONFIG", configPath)
			t.Setenv("CRABBOX_AWS_NESTED_VIRTUALIZATION", tc.env)
			if err := os.WriteFile(configPath, []byte("provider: "+tc.provider+"\nclass: beast\n"+tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantServerType != "" && cfg.ServerType != tc.wantServerType {
				t.Fatalf("serverType=%q want %q", cfg.ServerType, tc.wantServerType)
			}
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				_, _ = w.Write([]byte(`{"lease":{"id":"cbx_123"}}`))
			}))
			defer server.Close()
			client := CoordinatorClient{BaseURL: server.URL, Client: server.Client()}
			if _, err := client.CreateLease(context.Background(), cfg, "ssh-ed25519 test", false, "cbx_123", "blue-crab"); err != nil {
				t.Fatal(err)
			}
			value, present := body["awsNestedVirtualization"]
			if tc.want && value != true {
				t.Fatalf("awsNestedVirtualization=%v, want true", value)
			}
			if !tc.want && present {
				t.Fatalf("awsNestedVirtualization must be omitted: %v", value)
			}
		})
	}
}

func TestLeaseFlagsRejectAWSNestedVirtualizationForOtherProviders(t *testing.T) {
	cfg := baseConfig()
	fs := newFlagSet("test", io.Discard)
	values := registerLeaseCreateFlags(fs, cfg)
	if fs.Lookup("aws-nested-virtualization") == nil {
		// Core tests register a stub AWS provider; mirror the real adapter flag.
		fs.Bool("aws-nested-virtualization", false, "")
	}
	if err := parseFlags(fs, []string{"--provider", "hetzner", "--aws-nested-virtualization"}); err != nil {
		t.Fatal(err)
	}
	err := applyLeaseCreateFlags(&cfg, fs, values)
	if err == nil || !strings.Contains(err.Error(), "--aws-nested-virtualization requires provider=aws") {
		t.Fatalf("err=%v", err)
	}
}

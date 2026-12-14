package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdminLeasesReadsExactCanonicalID(t *testing.T) {
	const id = "cbx_abcdef123456"
	for _, tc := range []struct {
		name     string
		args     []string
		status   int
		body     string
		requests int
	}{
		{name: "one result", args: []string{"--id", id}, status: 200, body: `{"lease":{"id":"cbx_abcdef123456","state":"released"}}`, requests: 1},
		{name: "unknown or old broker", args: []string{"--id", id}, status: 404, body: `{"error":"not_found"}`, requests: 1},
		{name: "different record", args: []string{"--id", id}, status: 200, body: `{"lease":{"id":"cbx_000000000001"}}`, requests: 1},
		{name: "empty id", args: []string{"--id="}},
		{name: "positional before id", args: []string{"stray", "--id", id}},
		{name: "id after flag terminator", args: []string{"--", "--id="}},
		{name: "slug", args: []string{"--id", "example-lease"}},
		{name: "list filter", args: []string{"--id", id, "--state", "released"}},
		{name: "default limit supplied", args: []string{"--id", id, "--limit", "100"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/admin/leases/"+id ||
					r.Header.Get("Authorization") != "Bearer fixture-admin" {
					t.Error("expected one exact GET with the configured admin credential")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "fixture-admin")
			var stdout, stderr bytes.Buffer
			app := App{Stdout: &stdout, Stderr: &stderr}
			err := app.Run(t.Context(), append([]string{"admin", "leases", "--json"}, tc.args...))
			if tc.name == "one result" {
				if err != nil {
					t.Fatalf("exact lease read: %v", err)
				}
				var leases []CoordinatorLease
				if err := json.Unmarshal(stdout.Bytes(), &leases); err != nil || len(leases) != 1 || leases[0].ID != id || leases[0].State != "released" {
					t.Fatalf("unexpected exact lease JSON: %s", stdout.String())
				}
			} else if err == nil || stdout.Len() != 0 {
				t.Fatalf("expected an error and no result, got %v and %q", err, stdout.String())
			}
			if tc.status == http.StatusNotFound &&
				(!isCoordinatorNotFound(err) || !strings.Contains(err.Error(), "verify the lease ID and coordinator version")) {
				t.Fatalf("expected a 404 with exact lookup guidance, got %v", err)
			}
			if requests != tc.requests {
				t.Errorf("requests = %d, want %d", requests, tc.requests)
			}
		})
	}
}

func TestAdminLeasesUsesConfiguredAuthorization(t *testing.T) {
	for _, tt := range []struct {
		name          string
		noCredentials bool
		tokenCommand  bool
		adminToken    string
		responseCode  int
	}{
		{name: "missing broker credentials", noCredentials: true, responseCode: http.StatusOK},
		{name: "configured session", responseCode: http.StatusOK},
		{name: "configured token command", tokenCommand: true, responseCode: http.StatusOK},
		{name: "explicit admin token overrides session", adminToken: "explicit-admin", responseCode: http.StatusOK},
		{name: "explicit admin token overrides command", tokenCommand: true, adminToken: "explicit-admin", responseCode: http.StatusOK},
		{name: "server denies non-admin session", responseCode: http.StatusForbidden},
		{name: "denied explicit token does not fall back", adminToken: "denied-admin", responseCode: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				wantToken := "configured-session"
				if tt.adminToken != "" {
					wantToken = tt.adminToken
				}
				if r.Method != http.MethodGet || r.URL.Path != "/v1/admin/leases" || r.Header.Get("Authorization") != "Bearer "+wantToken {
					t.Errorf("unexpected admin request: %s %s, authorization matched=%t", r.Method, r.URL.Path, r.Header.Get("Authorization") == "Bearer "+wantToken)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.responseCode)
				if tt.responseCode == http.StatusForbidden {
					_, _ = io.WriteString(w, `{"error":"forbidden"}`)
					return
				}
				_, _ = io.WriteString(w, `{"leases":[]}`)
			}))
			defer server.Close()
			broker := map[string]any{"url": server.URL, "token": "configured-session"}
			if tt.noCredentials {
				delete(broker, "token")
			}
			if tt.tokenCommand {
				broker["token"] = "superseded-session"
				command := []string{os.Args[0], "-test.run=^TestCoordinatorTokenCommandHelper$"}
				t.Setenv("CRABBOX_TOKEN_HELPER", "1")
				t.Setenv("CRABBOX_TOKEN_HELPER_VALUE", "configured-session")
				if tt.adminToken != "" {
					// An explicit admin credential must not execute the normal credential command.
					command = []string{filepath.Join(t.TempDir(), "must-not-run")}
				}
				encodedCommand, err := json.Marshal(command)
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("CRABBOX_COORDINATOR_TOKEN_COMMAND", string(encodedCommand))
			}
			if tt.adminToken != "" {
				broker["adminToken"] = tt.adminToken
			}
			config, err := json.Marshal(map[string]any{"broker": broker})
			if err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(configPath, config, 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRABBOX_CONFIG", configPath)
			app := App{Stdout: io.Discard, Stderr: io.Discard}
			err = app.adminLeases(context.Background(), []string{"--json"})
			if tt.noCredentials {
				var exitErr ExitError
				if !errors.As(err, &exitErr) || exitErr.Code != 2 || !strings.Contains(err.Error(), "broker authentication") {
					t.Errorf("err=%v, want missing broker authentication before request", err)
				}
				if requests != 0 {
					t.Errorf("requests=%d, want no unauthenticated admin request", requests)
				}
				return
			}
			if tt.responseCode == http.StatusForbidden {
				var httpErr CoordinatorHTTPError
				if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusForbidden {
					t.Fatalf("err=%v, want coordinator authorization denial", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if requests != 1 {
				t.Fatalf("requests=%d, want one authoritative admin request", requests)
			}
		})
	}
}

func TestAgentAdminCoordinatorClientSelectsExplicitToken(t *testing.T) {
	cfg := Config{
		Coordinator:       "https://broker.example.com",
		CoordToken:        "user-token",
		CoordAdminToken:   "admin-token",
		CoordTokenCommand: []string{"must-not-run"},
	}
	c, err := NewAdminCoordinatorClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "admin-token" || len(c.TokenCommand) != 0 {
		t.Fatal("explicit admin token did not replace ordinary authentication")
	}
	if cfg.CoordToken != "user-token" || len(cfg.CoordTokenCommand) != 1 {
		t.Fatal("changed caller authentication")
	}
	cfg.CoordAdminToken = ""
	cfg.CoordTokenCommand = nil
	c, err = NewAdminCoordinatorClient(cfg)
	if err != nil || c.Token != "user-token" {
		t.Fatalf("ordinary admin login fallback: client=%v err=%v", c != nil, err)
	}
	cfg.CoordToken = ""
	if _, err = NewAdminCoordinatorClient(cfg); err == nil || !strings.Contains(err.Error(), "broker authentication") {
		t.Fatalf("missing authentication error=%v", err)
	}
}

func TestAdminMacHostsRequiresForceForAllocate(t *testing.T) {
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err := app.adminMacHosts(context.Background(), []string{"allocate", "--availability-zone", "eu-west-1a"})
	if err == nil || !strings.Contains(err.Error(), "requires --force") {
		t.Fatalf("err=%v, want force requirement", err)
	}
}

func TestAdminMacHostsRequiresForceForRelease(t *testing.T) {
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err := app.adminMacHosts(context.Background(), []string{"release", "h-000000000001"})
	if err == nil || !strings.Contains(err.Error(), "requires --force") {
		t.Fatalf("err=%v, want force requirement", err)
	}
}

func TestAdminMacHostsReleaseAcceptsFlagsAfterHostID(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	var gotPath, gotRegion, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRegion = r.URL.Query().Get("region")
		gotAuth = r.Header.Get("Authorization")
		if r.Method != http.MethodDelete {
			t.Fatalf("method=%s, want DELETE", r.Method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"released": []string{"h-000000000001"}})
	}))
	defer server.Close()

	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin-token")
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.adminHosts(context.Background(), []string{"release", "h-000000000001", "--provider", "aws", "--target", "macos", "--region", "us-east-1", "--force"}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/admin/hosts/h-000000000001" || gotRegion != "us-east-1" {
		t.Fatalf("release request path=%q region=%q, want host route in us-east-1", gotPath, gotRegion)
	}
	if gotAuth != "Bearer admin-token" {
		t.Fatalf("auth=%q, want admin token", gotAuth)
	}
}

func TestAdminMacHostsRejectsMissingSubcommand(t *testing.T) {
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	err := app.adminMacHosts(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "usage: crabbox admin mac-hosts") {
		t.Fatalf("err=%v, want usage error", err)
	}
}

func TestAdminHostsRejectsUnsupportedScope(t *testing.T) {
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	err := app.adminHosts(context.Background(), []string{"policy", "--provider", "azure", "--target", "macos"})
	if err == nil || !strings.Contains(err.Error(), "currently supports --provider aws --target macos") {
		t.Fatalf("err=%v, want unsupported scope", err)
	}
}

func TestAdminMacHostsPolicyPrintsLifecyclePermissions(t *testing.T) {
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.adminMacHosts(context.Background(), []string{"policy"}); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{
		`"ec2:DescribeInstanceTypeOfferings"`,
		`"ec2:DescribeHosts"`,
		`"ec2:AllocateHosts"`,
		`"ec2:ReleaseHosts"`,
		`"ec2:CreateTags"`,
		`"ec2:CreateAction": "AllocateHosts"`,
		`"servicequotas:GetServiceQuota"`,
		`"servicequotas:ListServiceQuotas"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("policy missing %s:\n%s", want, out)
		}
	}
}

func TestAdminHostsPolicyPrintsLifecyclePermissions(t *testing.T) {
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.adminHosts(context.Background(), []string{"policy", "--provider", "aws", "--target", "macos"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), `"ec2:AllocateHosts"`) {
		t.Fatalf("policy missing host lifecycle permission:\n%s", stdout.String())
	}
}

func TestAdminAWSPolicyPrintsProviderPermissions(t *testing.T) {
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.adminAWSPolicy(nil); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{
		`"ec2:RunInstances"`,
		`"ec2:DescribeInstanceTypes"`,
		`"ec2:DescribeSpotPriceHistory"`,
		`"ec2:TerminateInstances"`,
		`"ec2:CreateSecurityGroup"`,
		`"ec2:CreateImage"`,
		`"ec2:RegisterImage"`,
		`"ec2:DeleteSnapshot"`,
		`"ec2:EnableFastSnapshotRestores"`,
		`"servicequotas:GetServiceQuota"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("policy missing %s:\n%s", want, out)
		}
	}
}

func TestAdminAWSPolicyCanIncludeMacHostPermissions(t *testing.T) {
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.adminAWSPolicy([]string{"--mac-hosts"}); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{
		`"ec2:RunInstances"`,
		`"ec2:DeleteVolume"`,
		`"ec2:ResourceTag/lease": "cbx_????????????"`,
		`"ec2:DescribeInstanceTypes"`,
		`"ec2:DescribeSpotPriceHistory"`,
		`"ec2:AllocateHosts"`,
		`"ec2:ReleaseHosts"`,
		`"ec2:CreateAction": "AllocateHosts"`,
		`"servicequotas:GetServiceQuota"`,
		`"servicequotas:ListServiceQuotas"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("combined policy missing %s:\n%s", want, out)
		}
	}
	var doc iamPolicyDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("combined policy is invalid JSON: %v\n%s", err, out)
	}
	if len(doc.Statement) < 6 {
		t.Fatalf("combined policy statements=%d, want provider plus mac-host statements", len(doc.Statement))
	}
}

func TestAdminProviderPoliciesAllowInstanceMetadataAndSpotPricing(t *testing.T) {
	for _, command := range []string{"aws-policy", "providers"} {
		for _, option := range [][]string{nil, {"--mac-hosts"}, {"--host-lifecycle"}, {"--target", "macos"}} {
			t.Run(command+"/"+strings.Join(option, "_"), func(t *testing.T) {
				var stdout bytes.Buffer
				app := App{Stdout: &stdout, Stderr: io.Discard}
				var err error
				if command == "aws-policy" {
					err = app.adminAWSPolicy(option)
				} else {
					err = app.adminProviders(context.Background(), append([]string{"policy", "--provider", "aws"}, option...))
				}
				if err != nil {
					t.Fatal(err)
				}
				var policy struct {
					Statement []struct {
						Effect   string
						Action   any
						Resource string
					}
				}
				if err := json.Unmarshal(stdout.Bytes(), &policy); err != nil {
					t.Fatal(err)
				}
				allowed := map[string]bool{}
				for _, statement := range policy.Statement {
					if statement.Effect != "Allow" || statement.Resource != "*" {
						continue
					}
					if actions, ok := statement.Action.([]any); ok {
						for _, action := range actions {
							if name, ok := action.(string); ok {
								allowed[name] = true
							}
						}
					}
				}
				for _, action := range []string{"ec2:DescribeInstanceTypes", "ec2:DescribeSpotPriceHistory"} {
					if !allowed[action] {
						t.Fatalf("policy does not allow %s on all resources", action)
					}
				}
			})
		}
	}
}

func TestAdminProvidersPolicyCanSelectMacOSHostPermissions(t *testing.T) {
	var stdout bytes.Buffer
	app := App{Stdout: &stdout, Stderr: io.Discard}
	if err := app.adminProviders(context.Background(), []string{"policy", "--provider", "aws", "--target", "macos"}); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	for _, want := range []string{`"ec2:RunInstances"`, `"ec2:AllocateHosts"`, `"servicequotas:ListServiceQuotas"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("combined provider policy missing %s:\n%s", want, out)
		}
	}
}

func TestSummarizeMacHostDryRunMessage(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "dry run",
			message: "<Error><Code>DryRunOperation</Code><Message>Request would have succeeded</Message></Error>",
			want:    "DryRunOperation: request would have succeeded",
		},
		{
			name:    "unauthorized",
			message: "<Error><Code>UnauthorizedOperation</Code><Message>provider authorization details omitted</Message></Error>",
			want:    "UnauthorizedOperation: coordinator AWS identity needs EC2 Mac host lifecycle permissions, including ec2:AllocateHosts and ec2:CreateTags",
		},
		{
			name:    "other aws code",
			message: "<Error><Code>HostLimitExceeded</Code><Message>limit exceeded</Message></Error>",
			want:    "HostLimitExceeded",
		},
		{
			name:    "blank",
			message: "",
			want:    "-",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := summarizeMacHostDryRunMessage(tt.message); got != tt.want {
				t.Fatalf("summary=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestSanitizeMacHostDryRunChecks(t *testing.T) {
	checks := sanitizeMacHostDryRunChecks([]CoordinatorMacHostAllocationDryRun{
		{
			Region:           "eu-west-1",
			AvailabilityZone: "eu-west-1b",
			InstanceType:     "mac2.metal",
			Message:          `<Error><Code>UnauthorizedOperation</Code><Message>User: arn:aws:iam::123456789012:user/example is not authorized. Encoded authorization failure message: secret</Message></Error>`,
		},
	})
	if len(checks) != 1 {
		t.Fatalf("checks=%#v", checks)
	}
	got := checks[0].Message
	if !strings.Contains(got, "UnauthorizedOperation: coordinator AWS identity needs EC2 Mac host lifecycle permissions") {
		t.Fatalf("message=%q", got)
	}
	if strings.Contains(got, "123456789012") || strings.Contains(got, "Encoded authorization") {
		t.Fatalf("message leaked provider details: %q", got)
	}
}

func TestAdminHostReservation(t *testing.T) {
	for _, tc := range []struct {
		name, action, method string
		force                bool
	}{
		{"inspect", "reservation", http.MethodGet, false},
		{"clear", "clear", http.MethodPost, false},
		{"force clear", "clear", http.MethodPost, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.Path != "/v1/admin/hosts/h-123abc/reservation" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if r.URL.Query().Get("region") != "eu-west-1" || r.URL.Query().Get("provider") != "aws" || r.URL.Query().Get("target") != "macos" {
					t.Errorf("unexpected scope: %s", r.URL.RawQuery)
				}
				if (r.URL.Query().Get("force") == "true") != tc.force {
					t.Error("incorrect force flag")
				}
				if r.Header.Get("Authorization") != "Bearer admin-token" {
					t.Error("missing admin auth")
				}
				_, _ = io.WriteString(w, `{"hostID":"h-123abc","reservations":[],"cleared":0}`)
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin-token")
			args := []string{tc.action, "h-123abc", "--region", "eu-west-1", "--json"}
			if tc.force {
				args = append(args, "--force")
			}
			var stdout bytes.Buffer
			app := App{Stdout: &stdout, Stderr: io.Discard}
			if err := app.adminMacHosts(context.Background(), args); err != nil {
				t.Fatal(err)
			}
			var result struct {
				HostID string `json:"hostID"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.HostID != "h-123abc" {
				t.Fatalf("unexpected output: %s (%v)", stdout.String(), err)
			}
		})
	}
}

func TestAdminHostReservationRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		{"reservation"}, {"clear"}, {"reservation", "h-123abc", "--force"},
		{"clear", "h-123abc", "extra"}, {"reservation", "h-123abc", "--provider", "gcp"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			app := App{Stdout: io.Discard, Stderr: io.Discard}
			if err := app.adminHosts(context.Background(), args); err == nil {
				t.Fatal("expected argument error")
			}
		})
	}
}

func TestAdminHostReservationPreservesConflict(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"host_in_use","message":"reservation references a provisioning lease"}`)
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "admin-token")
	app := App{Stdout: io.Discard, Stderr: io.Discard}
	if err := app.adminHosts(context.Background(), []string{"clear", "h-123abc"}); err == nil || !strings.Contains(err.Error(), "host_in_use") {
		t.Fatalf("expected host conflict, got %v", err)
	}
}

func TestAdminHostReservationClearCannotReleaseHostOnOlderCoordinator(t *testing.T) {
	var released bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Older coordinators dispatch host DELETE using only the first path segment.
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/admin/hosts/h-") {
			released = true
			_, _ = io.WriteString(w, `{"released":["h-123abc"]}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not_found"}`)
	}))
	defer server.Close()
	client := &CoordinatorClient{BaseURL: server.URL, Token: "synthetic-admin-token"}
	_, err := client.AdminHostReservation(context.Background(), "eu-west-1", "h-123abc", true, true)
	if err == nil {
		t.Fatal("expected unsupported-route error")
	}
	if released {
		t.Fatal("reservation clear released a Dedicated Host")
	}
}

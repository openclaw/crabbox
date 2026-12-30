package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gcpcompute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

func TestGCPBootDiskType(t *testing.T) {
	for _, test := range []struct{ machineType, want string }{
		{"c4-standard-32", "hyperdisk-balanced"},
		{"C4A-highcpu-8", "hyperdisk-balanced"},
		{"zones/z/machineTypes/c4-standard-4", "hyperdisk-balanced"},
		{"n4d-standard-8", "hyperdisk-balanced"},
		{"h4d-standard-192", "hyperdisk-balanced"},
		{"a4x-highgpu-4g", "hyperdisk-balanced"},
		{"c4n-standard-4", "hyperdisk-balanced"},
		{"m4n-megamem-28", "hyperdisk-balanced"},
		{"x5-688-12t-metal", "hyperdisk-balanced"},
		{"a3-ultragpu-8g", "hyperdisk-balanced"},
		{"a3-megagpu-8g", "pd-balanced"},
		{"a3-highgpu-8g", "pd-balanced"},
		{"a3-edgegpu-8g", "pd-balanced"},
		{"n2d-standard-4", "pd-balanced"},
		{"n2-standard-4", "pd-balanced"},
		{"c3-standard-4", "pd-balanced"},
		{"c4unknown-standard-4", "pd-balanced"},
		{"", "pd-balanced"},
	} {
		t.Run(test.machineType, func(t *testing.T) {
			if got := gcpBootDiskType(test.machineType); got != test.want {
				t.Fatalf("gcpBootDiskType(%q)=%q, want %q", test.machineType, got, test.want)
			}
		})
	}
}

func TestGCPCreateServerBootDiskType(t *testing.T) {
	for _, test := range []struct{ machineType, diskType string }{
		{"c4-standard-32", "hyperdisk-balanced"},
		{"c3-standard-22", "pd-balanced"},
		{"n2-standard-32", "pd-balanced"},
		{"n2d-standard-32", "pd-balanced"},
	} {
		t.Run(test.machineType, func(t *testing.T) {
			var inserted struct {
				Disks []struct {
					InitializeParams struct{ DiskType string }
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/firewalls"):
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"error":{"code":404}}`)
						return
					}
					_, _ = io.WriteString(w, `{"name":"firewall-op","status":"DONE"}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances"):
					if err := json.NewDecoder(r.Body).Decode(&inserted); err != nil {
						t.Error(err)
					}
					_, _ = io.WriteString(w, `{"name":"insert-op","status":"DONE"}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/firewall-op"):
					_, _ = io.WriteString(w, `{"name":"firewall-op","status":"DONE"}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/insert-op"):
					_, _ = io.WriteString(w, `{"name":"insert-op","status":"DONE"}`)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/instances/"):
					_, _ = io.WriteString(w, `{"id":"123","name":"runner","status":"RUNNING","networkInterfaces":[{"accessConfigs":[{"natIP":"192.0.2.10"}]}]}`)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			cfg := Config{TargetOS: targetLinux, ServerType: test.machineType, SSHUser: "ubuntu", GCP: GCPConfig{Project: "project", Zone: "europe-west2-a", RootGB: 400}}
			client, err := newGCPClientWithOptions(context.Background(), cfg, option.WithoutAuthentication(), option.WithEndpoint(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			defer client.instances.Close()
			defer client.firewalls.Close()
			if _, err := client.createServer(context.Background(), cfg, "ssh-ed25519 test", "cbx_abcdef123456", "runner", false); err != nil {
				t.Fatal(err)
			}
			want := "zones/europe-west2-a/diskTypes/" + test.diskType
			if len(inserted.Disks) != 1 || inserted.Disks[0].InitializeParams.DiskType != want {
				t.Fatalf("inserted disks=%+v, want %s", inserted.Disks, want)
			}
		})
	}
}

func TestGCPCreateServerTailscaleHostname(t *testing.T) {
	for _, test := range []struct {
		name, leaseID, slug, template, hostname, want string
	}{
		{name: "default blue", leaseID: "cbx_abcdef123456", slug: "blue-lobster", want: "crabbox-blue-lobster"},
		{name: "default red", leaseID: "cbx_fedcba654321", slug: "red-crab", want: "crabbox-red-crab"},
		{name: "all placeholders", leaseID: "cbx_abcdef123456", slug: "blue-lobster", template: "build-{id}-{slug}-{provider}", want: "build-cbx-abcdef123456-blue-lobster-gcp"},
		{name: "literal template", leaseID: "cbx_abcdef123456", slug: "blue-lobster", template: "fixed-name", want: "fixed-name"},
		{name: "preset hostname", leaseID: "cbx_abcdef123456", slug: "blue-lobster", hostname: "preset-name", want: "preset-name"},
	} {
		t.Run(test.name, func(t *testing.T) {
			type instanceRequest struct {
				Name     string
				Labels   map[string]string
				Metadata struct{ Items []struct{ Key, Value string } }
			}
			var inserted atomic.Pointer[instanceRequest]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/firewalls/"):
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"error":{"code":404}}`)
				case (r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/firewalls")) ||
					(r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/firewall-op")):
					_, _ = io.WriteString(w, `{"name":"firewall-op","status":"DONE"}`)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/instances"):
					request := new(instanceRequest)
					if err := json.NewDecoder(r.Body).Decode(request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					inserted.Store(request)
					_, _ = io.WriteString(w, `{"name":"insert-op","status":"DONE"}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/insert-op"):
					_, _ = io.WriteString(w, `{"name":"insert-op","status":"DONE"}`)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/instances/") && inserted.Load() != nil:
					request := inserted.Load()
					_ = json.NewEncoder(w).Encode(map[string]any{"name": request.Name, "status": "RUNNING", "labels": request.Labels})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			cfg := baseConfig()
			cfg.Provider = "gcp"
			cfg.ServerType = "n2-standard-2"
			cfg.ServerTypeExplicit = true
			cfg.GCP = GCPConfig{Project: "project", Zone: "europe-west2-a", RootGB: 100}
			cfg.Tailscale.Enabled = true
			cfg.Tailscale.Tags = []string{"tag:ci"}
			cfg.Tailscale.AuthKey = "tskey-auth-fake"
			cfg.Tailscale.Hostname = test.hostname
			if test.template != "" {
				cfg.Tailscale.HostnameTemplate = test.template
			}
			client, err := newGCPClientWithOptions(t.Context(), cfg, option.WithoutAuthentication(), option.WithEndpoint(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			defer client.instances.Close()
			defer client.firewalls.Close()
			lease, _, err := client.CreateServerWithFallback(t.Context(), cfg, "ssh-ed25519 test", test.leaseID, test.slug, false, t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			request := inserted.Load()
			if request == nil {
				t.Fatal("instance insert not observed")
			}
			if got := lease.Labels["tailscale_hostname"]; got != test.want {
				t.Errorf("decoded tailscale_hostname label = %q, want %q", got, test.want)
			}
			var userData string
			for _, item := range request.Metadata.Items {
				if item.Key == "user-data" {
					userData = item.Value
					break
				}
			}
			if wantArg := "--hostname=" + shellQuote(test.want); !strings.Contains(userData, wantArg) {
				t.Errorf("cloud-init is missing %s", wantArg)
			}
			if got := tailscaleTargetHost(serverTailscaleMetadata(lease)); got != test.want {
				t.Errorf("tailnet SSH hostname = %q, want %q", got, test.want)
			}
		})
	}
}

func TestGCPDiskMachineIncompatibilityFallback(t *testing.T) {
	for _, test := range []struct {
		message string
		want    bool
	}{
		{"pd-balanced disk type cannot be used by c4-standard-32 machine type.", true},
		{"disk type pd-balanced is not supported for machine type c4-standard-32", true},
		{"diskTypes/pd-balanced is unsupported by machineTypes/c4-standard-32", true},
		{"machine type c4-standard-32 does not support diskType pd-balanced", true},
		{"invalid source image", false},
		{"invalid network", false},
		{"invalid metadata", false},
		{"diskType pd-balanced is invalid", false},
	} {
		if got := isGCPFallbackProvisioningError(&googleapi.Error{Code: 400, Message: test.message}); got != test.want {
			t.Errorf("fallback(%q)=%v, want %v", test.message, got, test.want)
		}
	}
}

func TestGCPLabelsAreGoogleSafe(t *testing.T) {
	got := gcpLabels(map[string]string{
		"crabbox":      "true",
		"provider":     "gcp",
		"provider_key": "crabbox-steipete",
		"created_at":   "1777777777",
		"expires_at":   "1777779999",
		"ttl_secs":     "7200",
		"owner":        "Peter@OpenClaw.Org",
	})
	if got["owner"] != "peter_openclaw_org" {
		t.Fatalf("owner label=%q", got["owner"])
	}
	for key, want := range map[string]string{"created_at": "1777777777", "expires_at": "1777779999", "ttl_secs": "7200"} {
		if got[key] != want {
			t.Fatalf("numeric label value %s should be preserved, got %q", key, got[key])
		}
	}
	got = gcpLabels(map[string]string{"123": "456"})
	if got["x123"] != "456" {
		t.Fatalf("numeric label key should be prefixed while preserving value: %#v", got)
	}
}

func TestGCPInstanceToServer(t *testing.T) {
	server := gcpInstanceToServer("europe-west2-a", &computepb.Instance{
		Id:          proto.Uint64(123),
		Name:        proto.String("crabbox-blue"),
		Status:      proto.String("RUNNING"),
		MachineType: proto.String("https://www.googleapis.com/compute/v1/projects/p/zones/europe-west2-a/machineTypes/c4-standard-32"),
		Labels:      map[string]string{"crabbox": "true", "lease": "cbx_123"},
		NetworkInterfaces: []*computepb.NetworkInterface{{
			AccessConfigs: []*computepb.AccessConfig{{NatIP: proto.String("203.0.113.9")}},
		}},
	})
	if server.Provider != "gcp" || server.CloudID != "crabbox-blue" || server.PublicNet.IPv4.IP != "203.0.113.9" {
		t.Fatalf("server=%+v", server)
	}
	if server.ServerType.Name != "c4-standard-32" || server.Labels["zone"] != "europe-west2-a" {
		t.Fatalf("server metadata=%+v labels=%v", server.ServerType, server.Labels)
	}
}

func TestGCPInstanceToServerHandlesNilLabels(t *testing.T) {
	server := gcpInstanceToServer("europe-west2-a", &computepb.Instance{
		Name:   proto.String("crabbox-manual"),
		Status: proto.String("RUNNING"),
	})
	if server.Labels["zone"] != "europe-west2-a" {
		t.Fatalf("labels=%v", server.Labels)
	}
}

func TestIsCanonicalGCPServer(t *testing.T) {
	leaseID := "cbx_123456abcdef"
	slug := "blue-box"
	canonical := Server{
		Name: LeaseProviderName(leaseID, slug),
		Labels: map[string]string{
			"crabbox":    "true",
			"created_by": "crabbox",
			"provider":   "gcp",
			"lease":      leaseID,
			"slug":       slug,
		},
	}
	tests := []struct {
		name   string
		mutate func(*Server)
		want   bool
	}{
		{name: "canonical", mutate: func(*Server) {}, want: true},
		{name: "wrong name", mutate: func(server *Server) { server.Name = "crabbox-forged" }},
		{name: "invalid lease", mutate: func(server *Server) { server.Labels["lease"] = "cbx_invalid" }},
		{name: "missing slug", mutate: func(server *Server) { delete(server.Labels, "slug") }},
		{name: "missing creator", mutate: func(server *Server) { delete(server.Labels, "created_by") }},
		{name: "wrong provider", mutate: func(server *Server) { server.Labels["provider"] = "aws" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := canonical
			server.Labels = maps.Clone(canonical.Labels)
			test.mutate(&server)
			if got := IsCanonicalGCPServer(server); got != test.want {
				t.Fatalf("IsCanonicalGCPServer()=%v want %v server=%#v", got, test.want, server)
			}
		})
	}
}

func TestGCPFirewallNameForNetwork(t *testing.T) {
	cases := map[string]string{
		"default":                                   "crabbox-ssh",
		"projects/p/global/networks/default":        "crabbox-ssh",
		"crabbox-ci":                                "crabbox-ssh-crabbox-ci",
		"projects/p/global/networks/123_custom":     "crabbox-ssh-net-123-custom",
		"projects/p/global/networks/custom network": "crabbox-ssh-custom-network",
	}
	for network, want := range cases {
		if got := gcpFirewallNameForNetwork(network); got != want {
			t.Fatalf("network %q firewall=%q want %q", network, got, want)
		}
	}
}

func TestGCPFirewallNameForPolicy(t *testing.T) {
	if got := gcpFirewallNameForPolicy("default", []string{"0.0.0.0/0"}, []string{"crabbox-ssh"}, []string{"2222", "22"}); got != "crabbox-ssh" {
		t.Fatalf("default policy firewall=%q", got)
	}
	a := gcpFirewallNameForPolicy("default", []string{"198.51.100.7/32"}, []string{"crabbox-ssh"}, []string{"2222", "22"})
	b := gcpFirewallNameForPolicy("default", []string{"203.0.113.8/32"}, []string{"crabbox-ssh"}, []string{"2222", "22"})
	if a == "crabbox-ssh" || b == "crabbox-ssh" || a == b {
		t.Fatalf("policy firewalls should be distinct: a=%q b=%q", a, b)
	}
	if got := gcpFirewallNameForPolicy("crabbox-ci", []string{"198.51.100.7/32"}, []string{"crabbox-ssh"}, []string{"2222", "22"}); !strings.HasPrefix(got, "crabbox-ssh-crabbox-ci-") {
		t.Fatalf("custom network policy firewall=%q", got)
	}
	got := gcpFirewallNameForPolicy("this-is-a-very-long-custom-network-name-that-would-fill-the-firewall-name", []string{"198.51.100.7/32"}, []string{"crabbox-ssh"}, []string{"2222", "22"})
	if len(got) > 63 {
		t.Fatalf("firewall name should fit GCP limit, got len=%d name=%q", len(got), got)
	}
}

func TestGCPClientDefaultsBlankTags(t *testing.T) {
	client, err := newGCPClientWithOptions(context.Background(), Config{
		GCP: GCPConfig{Project: "project", Zone: "europe-west2-a", Tags: []string{"  "}},
	}, option.WithoutAuthentication(), option.WithEndpoint("http://127.0.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(client.Tags, []string{"crabbox-ssh"}) {
		t.Fatalf("tags=%v", client.Tags)
	}
}

func TestGCPSchedulingAppliesTTLDelete(t *testing.T) {
	got := gcpScheduling(Config{TTL: 90 * time.Minute})
	if got == nil || got.GetMaxRunDuration().GetSeconds() != 5400 || got.GetInstanceTerminationAction() != "DELETE" {
		t.Fatalf("scheduling=%#v", got)
	}
	if got := gcpScheduling(Config{TTL: 10 * time.Second}); got != nil {
		t.Fatalf("short TTL scheduling=%#v", got)
	}
	if got := gcpScheduling(Config{TTL: 121 * 24 * time.Hour}); got != nil {
		t.Fatalf("long TTL scheduling=%#v", got)
	}
	got = gcpScheduling(Config{TTL: 90 * time.Minute, Capacity: CapacityConfig{Market: "spot"}})
	if got.GetProvisioningModel() != "SPOT" || got.GetOnHostMaintenance() != "TERMINATE" || got.GetAutomaticRestart() {
		t.Fatalf("spot scheduling=%#v", got)
	}
	if got := gcpScheduling(Config{}); got != nil {
		t.Fatalf("empty scheduling=%#v", got)
	}
}

func TestGCPGetServerCancellationReachesHTTPTransport(t *testing.T) {
	received := make(chan string, 1)
	requestCanceled := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case received <- r.Method + " " + r.URL.Path:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case requestCanceled <- struct{}{}:
			default:
			}
			// Keep the response incomplete until cancellation assertions finish.
			<-release
		case <-release:
			_, _ = io.WriteString(w, `{"name":"readiness-instance","status":"RUNNING"}`)
		}
	}))
	defer server.Close()
	instances, err := gcpcompute.NewInstancesRESTClient(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(server.URL), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer instances.Close()
	client := &GCPClient{Project: "project", Zone: "us-central1-b", instances: instances}
	ctx, cancel := context.WithCancel(context.Background())
	var got Server
	var gotErr error
	done := make(chan struct{})
	go func() {
		got, gotErr = client.GetServer(ctx, "readiness-instance")
		close(done)
	}()
	defer func() {
		cancel()
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("GCP observation did not return during cleanup")
		}
	}()
	select {
	case request := <-received:
		if request != "GET /compute/v1/projects/project/zones/us-central1-b/instances/readiness-instance" {
			t.Fatalf("unexpected request: %s", request)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GCP observation did not reach the local HTTPS server")
	}
	started := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("GCP observation did not return after caller cancellation")
	}
	select {
	case <-requestCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("local HTTPS request did not observe cancellation")
	}
	if !errors.Is(gotErr, context.Canceled) || !reflect.DeepEqual(got, Server{}) {
		t.Fatalf("server=%+v error=%v, want zero server and cancellation", got, gotErr)
	}
	t.Logf("real Google SDK HTTPS request observed cancellation and returned in %s", time.Since(started))
}

func TestGCPListCrabboxServersAggregatesZones(t *testing.T) {
	var wantComplete atomic.Bool
	var retriedPage atomic.Bool
	fallbackLeaseID := "cbx_333333333333"
	fallbackSlug := "fallback-zone"
	fallbackName := LeaseProviderName(fallbackLeaseID, fallbackSlug)
	otherLeaseID := "cbx_444444444444"
	otherSlug := "other-zone"
	otherName := LeaseProviderName(otherLeaseID, otherSlug)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/compute/v1/projects/project/aggregated/instances" {
			t.Errorf("path=%q", r.URL.Path)
		}
		query := r.URL.Query()
		if query.Get("filter") != "labels.crabbox = true" || query.Get("returnPartialSuccess") != strconv.FormatBool(!wantComplete.Load()) {
			t.Errorf("filter=%q returnPartialSuccess=%q", query.Get("filter"), query.Get("returnPartialSuccess"))
		}
		items := map[string]any{
			"zones/europe-west2-b": map[string]any{
				"instances": []map[string]any{{
					"name":   fallbackName,
					"status": "RUNNING",
					"labels": map[string]string{
						"crabbox": "true", "created_by": "crabbox", "provider": "gcp",
						"lease": fallbackLeaseID, "slug": fallbackSlug,
					},
					"networkInterfaces": []map[string]any{{
						"accessConfigs": []map[string]string{{"natIP": "203.0.113.33"}},
					}},
				}, {
					"name":   "crabbox-forged",
					"status": "RUNNING",
					"labels": map[string]string{
						"crabbox": "true", "created_by": "crabbox", "provider": "gcp",
						"lease": "cbx_555555555555", "slug": "forged",
					},
				}},
			},
			"zones/us-central1-a": map[string]any{
				"instances": []map[string]any{{
					"name":   otherName,
					"status": "RUNNING",
					"labels": map[string]string{
						"crabbox": "true", "created_by": "crabbox", "provider": "gcp",
						"lease": otherLeaseID, "slug": otherSlug,
					},
				}},
			},
		}
		page := map[string]any{"items": items}
		switch query.Get("pageToken") {
		case "":
			delete(items, "zones/us-central1-a")
			page["nextPageToken"] = "second-page"
		case "second-page":
			if retriedPage.CompareAndSwap(false, true) {
				http.Error(w, "retry later", http.StatusServiceUnavailable)
				return
			}
			delete(items, "zones/europe-west2-b")
		default:
			t.Errorf("unexpected page token %q", query.Get("pageToken"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	var cfg Config
	cfg.GCP.Project = "project"
	cfg.GCP.Zone = "europe-west2-a"
	client, err := newGCPClientWithOptions(t.Context(), cfg, option.WithoutAuthentication(), option.WithEndpoint(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer client.instances.Close()
	defer client.firewalls.Close()
	servers, err := client.ListCrabboxServers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 2 {
		t.Fatalf("servers=%v", servers)
	}
	if servers[0].Name != fallbackName || servers[0].Labels["zone"] != "europe-west2-b" || servers[0].PublicNet.IPv4.IP != "203.0.113.33" {
		t.Fatalf("fallback server=%#v", servers[0])
	}
	if servers[1].Name != otherName || servers[1].Labels["zone"] != "us-central1-a" {
		t.Fatalf("other server=%#v", servers[1])
	}

	wantComplete.Store(true)
	complete, err := client.ListCrabboxServersComplete(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !retriedPage.Load() || !reflect.DeepEqual(complete, servers) {
		t.Fatalf("complete inventory differs from the retried partial inventory: %#v", complete)
	}
}

func TestGCPFallbackProvisioningErrorIncludesUnavailableMachineTypes(t *testing.T) {
	cases := []error{
		&googleapi.Error{
			Code:    http.StatusBadRequest,
			Message: "Invalid value for field 'resource.machineType': 'zones/us-central1-a/machineTypes/c4-standard-192'. The referenced resource does not exist.",
		},
		&googleapi.Error{
			Code:    http.StatusNotFound,
			Message: "The resource 'projects/p/zones/us-central1-a/machineTypes/c4-standard-192' was not found",
		},
		fmt.Errorf("create gcp instance: %w", &googleapi.Error{
			Code:    http.StatusBadRequest,
			Message: "Invalid value for field 'resource.machineType': 'zones/us-central1-a/machineTypes/c4-standard-192'. The referenced resource does not exist.",
		}),
		&googleapi.Error{
			Code:    http.StatusForbidden,
			Message: "Quota 'CPUS' exceeded. Limit: 24.0 in region europe-west2.",
		},
		&googleapi.Error{
			Code: http.StatusForbidden,
			Errors: []googleapi.ErrorItem{{
				Reason:  "rateLimitExceeded",
				Message: "Rate Limit Exceeded",
			}},
		},
	}
	for _, err := range cases {
		if !isGCPFallbackProvisioningError(err) {
			t.Fatalf("expected fallback-eligible error: %v", err)
		}
	}
	if isGCPFallbackProvisioningError(&googleapi.Error{Code: http.StatusBadRequest, Message: "invalid labels"}) {
		t.Fatal("unrelated bad request should not be fallback-eligible")
	}
	if isGCPFallbackProvisioningError(&googleapi.Error{Code: http.StatusForbidden, Message: "Required 'compute.instances.create' permission for project"}) {
		t.Fatal("permission 403 should not be fallback-eligible")
	}
	if isGCPFallbackProvisioningError(&googleapi.Error{Code: http.StatusForbidden, Body: "missing quota_project_id for credentials"}) {
		t.Fatal("quota project auth/config 403 should not be fallback-eligible")
	}
}

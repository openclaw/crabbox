package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

const fixtureAdapterWorkspacePath = "/v1/adapters/fixture-adapter/proxy/v1/workspaces"
const fixtureAdapterWorkspaceLease = "cbx_000000000001"

func TestAdapterWorkspaceCreateAndStatus(t *testing.T) {
	var first []byte
	writes := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + fixtureAdapterWorkspacePath:
			var body json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			var input controllerWorkspaceRequest
			if err := json.Unmarshal(body, &input); err != nil || input.ID != "fixture-workspace" || input.Runtime != "linux" || input.TTLSeconds != 720 || r.Header.Get("Idempotency-Key") != input.ID {
				t.Errorf("unexpected create body or idempotency key: %v", err)
			}
			if writes == 0 {
				first = body
			} else if !bytes.Equal(first, body) {
				t.Error("repeated workspace create changed request bytes")
			}
			writes++
		case "GET " + fixtureAdapterWorkspacePath + "/fixture-workspace":
		default:
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(controllerWorkspaceResponse{ID: "fixture-workspace", Status: "provisioning"})
	}))
	defer s.Close()
	c := &CoordinatorClient{BaseURL: s.URL, Client: s.Client()}
	input := controllerWorkspaceRequest{ID: "fixture-workspace", Runtime: "linux", TTLSeconds: 720}
	for range 2 {
		if _, err := c.createAdapterWorkspace(context.Background(), "fixture-adapter", input); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.adapterWorkspaceStatus(context.Background(), "fixture-adapter", "fixture-workspace"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.adapterWorkspaceStatus(context.Background(), "fixture/foreign", "fixture-workspace"); err == nil {
		t.Fatal("invalid adapter ID was accepted")
	}
}

func TestAdapterWorkspaceReleaseFencesRegistration(t *testing.T) {
	for _, tc := range []struct {
		name        string
		workspaceID string
		leaseID     string
		provider    string
		generation  string
		resource    string
		pending     bool
		wantPost    bool
	}{
		{"exact pending", "fixture-workspace", fixtureAdapterWorkspaceLease, "external", "fixture-generation", "fixture-resource", true, true},
		{"exact terminal", "fixture-workspace", fixtureAdapterWorkspaceLease, "external", "fixture-generation", "fixture-resource", false, true},
		{"wrong workspace", "other-workspace", fixtureAdapterWorkspaceLease, "external", "fixture-generation", "fixture-resource", false, false},
		{"wrong lease", "fixture-workspace", "cbx_000000000002", "external", "fixture-generation", "fixture-resource", false, false},
		{"wrong provider", "fixture-workspace", fixtureAdapterWorkspaceLease, "aws", "fixture-generation", "fixture-resource", false, false},
		{"missing generation", "fixture-workspace", fixtureAdapterWorkspaceLease, "external", "", "fixture-resource", false, false},
		{"wrong provider resource", "fixture-workspace", fixtureAdapterWorkspaceLease, "external", "fixture-generation", "other-resource", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := make(chan struct{}, 1)
			lease := CoordinatorLease{
				ID: tc.leaseID, Provider: tc.provider, Lifecycle: "registered", CloudID: tc.resource,
				RuntimeAdapterID: "fixture-adapter", RuntimeWorkspaceID: tc.workspaceID,
				RuntimeRegistrationID: tc.generation, State: "active",
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var status string
				switch r.Method + " " + r.URL.Path {
				case "GET " + fixtureAdapterWorkspacePath + "/fixture-workspace":
					json.NewEncoder(w).Encode(controllerWorkspaceResponse{ID: "fixture-workspace", Status: "ready", LeaseID: fixtureAdapterWorkspaceLease, Provider: "external", ProviderResourceID: "fixture-resource"})
					return
				case "GET /v1/leases/" + fixtureAdapterWorkspaceLease:
				case "POST /v1/leases/" + fixtureAdapterWorkspaceLease + "/adapter-release":
					posts <- struct{}{}
					var input struct {
						Delete           bool                             `json:"delete"`
						ExpectedProvider string                           `json:"expectedProvider"`
						Binding          coordinatorAdapterReleaseBinding `json:"expectedRuntimeAdapterBinding"`
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil || !input.Delete ||
						input.ExpectedProvider != "external" || input.Binding != (coordinatorAdapterReleaseBinding{"fixture-adapter", "fixture-workspace", "fixture-generation"}) {
						t.Errorf("wrong release fence: %v", err)
					}
					if tc.pending {
						status = "deleting"
						w.WriteHeader(http.StatusAccepted)
					} else {
						status = "deleted"
						lease.State = "released"
					}
				default:
					t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
					return
				}
				json.NewEncoder(w).Encode(coordinatorLeaseReleaseResponse{Lease: lease, Status: status})
			}))
			defer s.Close()
			c := &CoordinatorClient{BaseURL: s.URL, Client: s.Client()}
			result, err := c.releaseAdapterWorkspace(context.Background(), "fixture-adapter", "fixture-workspace")
			if (len(posts) == 1) != tc.wantPost || (err == nil) != tc.wantPost {
				t.Fatalf("want release=%v, posted=%d, error=%v", tc.wantPost, len(posts), err)
			}
			if tc.wantPost && ((tc.pending && result.Status != "release-pending") || (!tc.pending && result.Status != "released")) {
				t.Fatalf("wrong release status %q", result.Status)
			}
		})
	}
}

func TestAdapterWorkspaceReadbackRequiresNativeCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, workspace, lease, pending, want string
	}{
		{name: "retained despite broker release", workspace: "ready", lease: "released"},
		{name: "stopping despite broker expiry", workspace: "stopping", lease: "expired"},
		{name: "confirmed release", workspace: "stopped", lease: "released", want: "released"},
		{name: "confirmed stop after broker expiry", workspace: "stopped", lease: "expired", want: "expired"},
		{name: "confirmed adapter expiry after broker release", workspace: "expired", lease: "released", want: "released"},
		{name: "confirmed adapter and broker expiry", workspace: "expired", lease: "expired", want: "expired"},
		{name: "expiry cleanup pending", workspace: "stopping", lease: "expired", pending: "2026-01-01T00:00:00Z", want: "release-pending"},
		{name: "pending deletion wins over confirmed adapter expiry", workspace: "expired", lease: "expired", pending: "2026-01-01T00:00:00Z", want: "release-pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Errorf("readback dispatched a mutation: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(500)
					return
				}
				if r.URL.Path == fixtureAdapterWorkspacePath+"/fixture-workspace" {
					json.NewEncoder(w).Encode(controllerWorkspaceResponse{
						ID: "fixture-workspace", Status: tc.workspace, LeaseID: fixtureAdapterWorkspaceLease,
						Provider: "external", ProviderResourceID: "fixture-resource",
					})
					return
				}
				if r.URL.Path != "/v1/leases/"+fixtureAdapterWorkspaceLease {
					t.Errorf("unexpected readback route %s", r.URL.Path)
					w.WriteHeader(404)
					return
				}
				json.NewEncoder(w).Encode(coordinatorLeaseReleaseResponse{Lease: CoordinatorLease{
					ID: fixtureAdapterWorkspaceLease, Provider: "external", Lifecycle: "registered",
					CloudID: "fixture-resource", RuntimeAdapterID: "fixture-adapter",
					RuntimeWorkspaceID: "fixture-workspace", RuntimeRegistrationID: "fixture-generation",
					State: tc.lease, RuntimeAdapterDeleteRequestedAt: tc.pending,
				}})
			}))
			defer s.Close()
			c := &CoordinatorClient{BaseURL: s.URL, Client: s.Client()}
			got, err := c.releaseAdapterWorkspace(context.Background(), "fixture-adapter", "fixture-workspace")
			if (err != nil) != (tc.want == "") || got.Status != tc.want {
				t.Fatalf("want status %q, got %q with error %v", tc.want, got.Status, err)
			}
		})
	}
}

func TestAdapterWorkspaceCommandUsesSignedCoordinatorSession(t *testing.T) {
	for _, auth := range []string{"github", "device"} {
		t.Run(auth, func(t *testing.T) {
			clearConfigEnv(t)
			requests := make(chan string, 2)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.Method + " " + r.URL.Path
				if r.Header.Get("Authorization") != "Bearer fixture-session" {
					t.Error("command did not use the configured coordinator session")
				}
				switch r.URL.Path {
				case "/v1/whoami":
					json.NewEncoder(w).Encode(CoordinatorWhoami{Owner: "github:9000000000001", Org: "fixture-org", Auth: auth})
				case fixtureAdapterWorkspacePath:
					var input controllerWorkspaceRequest
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ID != "fixture-workspace" ||
						input.Runtime != "linux" || input.TTLSeconds != 900 || input.IdleTimeoutSeconds != 300 {
						t.Errorf("workspace flags were not forwarded exactly, parse error %v", err)
					}
					json.NewEncoder(w).Encode(controllerWorkspaceResponse{ID: input.ID, Status: "provisioning"})
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			t.Setenv("CRABBOX_COORDINATOR", s.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "fixture-session")
			var stdout, stderr bytes.Buffer
			app := App{Stdout: &stdout, Stderr: &stderr}
			err := app.Run(t.Context(), []string{
				"adapter", "workspace", "create", "--adapter", "fixture-adapter", "--id", "fixture-workspace",
				"--runtime", "linux", "--ttl-seconds", "900", "--idle-timeout-seconds", "300",
			})
			if auth != "github" {
				if err == nil || len(requests) != 1 || <-requests != "GET /v1/whoami" {
					t.Fatalf("non-GitHub identity reached workspace creation, error=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("workspace command returned %v, stderr=%s", err, stderr.String())
			}
			if len(requests) != 2 || <-requests != "GET /v1/whoami" ||
				<-requests != "POST "+fixtureAdapterWorkspacePath {
				t.Fatal("command did not check the signed session before workspace creation")
			}
			var response controllerWorkspaceResponse
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || response.ID != "fixture-workspace" ||
				response.Status != "provisioning" {
				t.Fatalf("unexpected workspace output: %v", err)
			}
		})
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestShareCommandsAcceptFlagsAfterPositionalLease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		requests string
		body     string
		jsonOut  bool
	}{
		{name: "share user after lease", args: []string{"share", "swift-crab", "--user", "github:12345", "--role", "manage"}, requests: "GET PUT", body: `"github:12345":"manage"`},
		{name: "share user with id flag", args: []string{"share", "--id", "swift-crab", "--user", "github:12345"}, requests: "GET PUT", body: `"github:12345":"use"`},
		{name: "share list json after lease", args: []string{"share", "swift-crab", "--list", "--json"}, requests: "GET", jsonOut: true},
		{name: "unshare all json after lease", args: []string{"unshare", "swift-crab", "--all", "--json"}, requests: "DELETE", jsonOut: true},
		{name: "unshare user after lease", args: []string{"unshare", "swift-crab", "--user", "github:12345"}, requests: "GET PUT", body: `"users":{"github:67890":"use"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			var requests []string
			var body string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/leases/swift-crab/share" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				requests = append(requests, r.Method)
				if r.Method == http.MethodPut {
					raw, _ := io.ReadAll(r.Body)
					body = string(raw)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"share": CoordinatorShare{Users: map[string]CoordinatorShareRole{"github:12345": CoordinatorShareUse, "github:67890": CoordinatorShareUse}}})
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "fixture-user")
			var stdout, stderr bytes.Buffer
			if err := (App{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), tc.args); err != nil {
				t.Fatalf("run: %v (stderr %q)", err, stderr.String())
			}
			if got := strings.Join(requests, " "); got != tc.requests {
				t.Fatalf("requests = %q, want %q", got, tc.requests)
			}
			if !strings.Contains(body, tc.body) {
				t.Fatalf("PUT body %q does not contain %q", body, tc.body)
			}
			if tc.jsonOut && !json.Valid(stdout.Bytes()) {
				t.Fatalf("stdout is not JSON: %q", stdout.String())
			}
		})
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestShareCommandsAcceptFlagsAfterPositionalLease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		requests string
		body     string
		jsonOut  bool
		wantErr  string
		lease    string
	}{
		{name: "share user after lease", args: []string{"share", "swift-crab", "--user", "github:12345", "--role", "manage"}, requests: "GET PUT", body: `"github:12345":"manage"`},
		{name: "share user with id flag", args: []string{"share", "--id", "swift-crab", "--user", "github:12345"}, requests: "GET PUT", body: `"github:12345":"use"`},
		{name: "share list json after lease", args: []string{"share", "swift-crab", "--list", "--json"}, requests: "GET", jsonOut: true},
		{name: "unshare all json after lease", args: []string{"unshare", "swift-crab", "--all", "--json"}, requests: "DELETE", jsonOut: true},
		{name: "unshare user after lease", args: []string{"unshare", "swift-crab", "--user", "github:12345"}, requests: "GET PUT", body: `"users":{"github:67890":"use"}`},
		{name: "unshare all with trailing id and no value", args: []string{"unshare", "swift-crab", "--all", "--id"}, wantErr: "flag needs an argument: -id"},
		{name: "share trailing user with no value", args: []string{"share", "swift-crab", "--user"}, wantErr: "flag needs an argument: -user"},
		{name: "unshare id after lease names another lease", args: []string{"unshare", "swift-crab", "--id", "blue-crab", "--all"}, wantErr: "lease given twice"},
		{name: "share id after lease names another lease", args: []string{"share", "swift-crab", "--id", "blue-crab", "--user", "github:12345"}, wantErr: "lease given twice"},
		{name: "unshare repeated id after lease names another lease", args: []string{"unshare", "swift-crab", "--id", "blue-crab", "--id", "swift-crab", "--all"}, wantErr: "lease given twice"},
		{name: "unshare id-first form keeps the explicit id", args: []string{"unshare", "--id", "blue-crab", "--all", "swift-crab", "--id", "swift-crab"}, lease: "blue-crab", requests: "DELETE"},
		{name: "unshare id-first form ignores flags after a positional", args: []string{"unshare", "--id", "blue-crab", "swift-crab", "--all"}, wantErr: "usage: crabbox unshare"},
		{name: "share id matches positional lease", args: []string{"share", "swift-crab", "--id", "swift-crab", "--list"}, requests: "GET"},
		{name: "unshare two positional leases", args: []string{"unshare", "swift-crab", "blue-crab", "--all"}, wantErr: "usage: crabbox unshare"},
		{name: "share two positional leases", args: []string{"share", "swift-crab", "blue-crab", "--user", "github:12345"}, wantErr: "usage: crabbox share"},
		{name: "share user followed by another flag", args: []string{"share", "swift-crab", "--user", "--json"}, wantErr: "flag needs an argument: -user"},
		{name: "share user followed by help", args: []string{"share", "swift-crab", "--user", "--help"}, wantErr: "flag needs an argument: -user"},
		{name: "share user followed by double-dash h", args: []string{"share", "swift-crab", "--user", "--h"}, wantErr: "flag needs an argument: -user"},
		{name: "unshare user followed by help with a value", args: []string{"unshare", "swift-crab", "--user", "--help=true"}, wantErr: "flag needs an argument: -user"},
		{name: "unshare dash-prefixed owner with id", args: []string{"unshare", "--id", "swift-crab", "--user", "-build-bot"}, requests: "GET PUT"},
		{name: "share dash-prefixed owner after lease", args: []string{"share", "swift-crab", "--user", "-build-bot"}, requests: "GET PUT", body: `"-build-bot":"use"`},
		{name: "unshare flag-named owner with id", args: []string{"unshare", "--id", "swift-crab", "--user", "--json"}, requests: "GET PUT"},
		{name: "share flag-named owner before lease", args: []string{"share", "--user", "--json", "swift-crab"}, requests: "GET PUT", body: `"--json":"use"`},
		{name: "share explicit user value starting with a dash", args: []string{"share", "swift-crab", "--user=--json"}, requests: "GET PUT", body: `"--json":"use"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			var mu sync.Mutex
			var requests []string
			var body string
			lease := tc.lease
			if lease == "" {
				lease = "swift-crab"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/leases/"+lease+"/share" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				requests = append(requests, r.Method)
				if r.Method == http.MethodPut {
					body = string(raw)
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"share": CoordinatorShare{Users: map[string]CoordinatorShareRole{"github:12345": CoordinatorShareUse, "github:67890": CoordinatorShareUse}}})
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "fixture-user")
			var stdout, stderr bytes.Buffer
			err := (App{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), tc.args)
			mu.Lock()
			gotRequests, gotBody := strings.Join(requests, " "), body
			mu.Unlock()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if gotRequests != "" {
					t.Fatalf("sent %q despite the usage error", gotRequests)
				}
				return
			}
			if err != nil {
				t.Fatalf("run: %v (stderr %q)", err, stderr.String())
			}
			if gotRequests != tc.requests {
				t.Fatalf("requests = %q, want %q", gotRequests, tc.requests)
			}
			if !strings.Contains(gotBody, tc.body) {
				t.Fatalf("PUT body %q does not contain %q", gotBody, tc.body)
			}
			if tc.jsonOut && !json.Valid(stdout.Bytes()) {
				t.Fatalf("stdout is not JSON: %q", stdout.String())
			}
		})
	}
}

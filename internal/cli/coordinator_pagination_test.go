package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCoordinatorCurrentLeasesPagesPastEmptyFilteredPage(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		query := r.URL.Query()
		if query.Get("limit") != "100" || query.Get("projection") != "summary" || query.Get("pagination") != "keyset-v1" || query.Get("view") != "current" || query.Get("provider") != "aws" {
			t.Errorf("query=%s", r.URL.RawQuery)
		}
		response := map[string]any{"pagination": "keyset-v1", "leases": []CoordinatorLease{}}
		switch query.Get("cursor") {
		case "":
			response["leases"] = []CoordinatorLease{{ID: "older", CreatedAt: "2026-01-01"}}
			response["nextCursor"] = "page/2+opaque="
		case "page/2+opaque=":
			response["nextCursor"] = "page3"
		case "page3":
			response["leases"] = []CoordinatorLease{{ID: "newer", CreatedAt: "2026-02-01"}}
		default:
			t.Errorf("unexpected cursor=%q", query.Get("cursor"))
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()
	cfg := baseConfig()
	cfg.Coordinator, cfg.CoordToken = server.URL, "synthetic-token"
	leases, truncated, err := mustNewCoordinatorClient(t, cfg).CurrentLeases(t.Context(), "aws")
	if err != nil || truncated || calls != 3 || len(leases) != 2 || leases[0].ID != "newer" || leases[1].ID != "older" {
		t.Fatalf("leases=%v truncated=%v calls=%d err=%v", leases, truncated, calls, err)
	}
}

func TestCoordinatorCurrentLeasesLegacyLimit(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		count := 100
		if calls == 2 {
			if r.URL.Query().Get("limit") != "500" {
				t.Errorf("query=%s", r.URL.RawQuery)
			}
			count = 500
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"leases": make([]CoordinatorLease, count)})
	}))
	defer server.Close()
	cfg := baseConfig()
	cfg.Coordinator, cfg.CoordToken = server.URL, "synthetic-token"
	leases, truncated, err := mustNewCoordinatorClient(t, cfg).CurrentLeases(t.Context(), "aws")
	if err != nil || !truncated || calls != 2 || len(leases) != 500 {
		t.Fatalf("len=%d truncated=%v calls=%d err=%v", len(leases), truncated, calls, err)
	}
}

func TestCoordinatorCurrentLeasesRejectsNonadvancingCursor(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"pagination": "keyset-v1", "nextCursor": "same", "leases": []CoordinatorLease{}})
	}))
	defer server.Close()
	cfg := baseConfig()
	cfg.Coordinator, cfg.CoordToken = server.URL, "synthetic-token"
	_, _, err := mustNewCoordinatorClient(t, cfg).CurrentLeases(t.Context(), "aws")
	if err == nil || !strings.Contains(err.Error(), "did not advance") || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestStreamListActiveAdminLeasesPagination(t *testing.T) {
	var activeCalls, provisioningCalls atomic.Int32
	var stderr strings.Builder
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pool" {
			_ = json.NewEncoder(w).Encode(map[string]any{"machines": []CoordinatorMachine{
				{ID: "first", Labels: map[string]string{"lease": "first"}},
				{ID: "last", Labels: map[string]string{"lease": "last"}},
				{ID: "pending", Labels: map[string]string{"lease": "pending"}},
				{ID: "unmatched", Labels: map[string]string{"lease": "expired"}},
			}})
			return
		}
		q := r.URL.Query()
		if r.URL.Path != "/v1/admin/leases" || q.Get("limit") != "100" || q.Get("pagination") != "keyset-v1" || q.Get("projection") != "summary" {
			t.Errorf("unexpected request %s", r.URL)
		}
		res := map[string]any{"pagination": "keyset-v1", "leases": []CoordinatorLease{}}
		if q.Get("state") == "provisioning" {
			provisioningCalls.Add(1)
			res["leases"] = []CoordinatorLease{{ID: "pending", State: "provisioning"}}
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		activeCalls.Add(1)
		if q.Get("state") != "active" {
			t.Errorf("unexpected state in %s", r.URL)
		}
		switch q.Get("cursor") {
		case "":
			res["leases"] = []CoordinatorLease{{ID: "first", State: "active"}}
			res["nextCursor"] = "page/2+opaque="
		case "page/2+opaque=":
			res["nextCursor"] = "third"
		case "third":
			res["leases"] = []CoordinatorLease{{ID: "last", State: "active"}}
		default:
			t.Errorf("unexpected cursor: %q", q.Get("cursor"))
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer server.Close()
	cfg := baseConfig()
	cfg.Coordinator, cfg.CoordAdminToken = server.URL, "synthetic-admin"
	backend := &coordinatorLeaseBackend{cfg: cfg, rt: Runtime{Stderr: &stderr}}
	var servers []Server
	err := backend.StreamList(t.Context(), ListRequest{All: true}, func(page ListPage) error {
		servers = append(servers, page.Servers...)
		return nil
	})
	if err != nil || len(servers) != 4 || activeCalls.Load() != 3 || provisioningCalls.Load() != 1 || stderr.Len() != 0 {
		t.Fatalf("servers=%v active calls=%d provisioning calls=%d err=%v warning=%s", servers, activeCalls.Load(), provisioningCalls.Load(), err, &stderr)
	}
	orphans := make(map[string]string, len(servers))
	for _, server := range servers {
		orphans[server.CloudID] = server.Labels["orphan"]
	}
	want := map[string]string{"first": "", "last": "", "pending": "", "unmatched": "orphan=no-active-lease"}
	if !maps.Equal(orphans, want) {
		t.Fatalf("orphan status=%v want %v", orphans, want)
	}
}

func TestStreamListActiveAdminLeasesLegacyAndFailureWarnings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		count   int
		failure bool
		warning string
	}{
		{name: "legacy complete", count: 12},
		{name: "legacy truncated", count: 500, warning: "warning: active lease lookup reached the legacy coordinator limit; orphan status may be incomplete\n"},
		{name: "failure", failure: true, warning: "warning: active lease lookup failed; orphan status unavailable: coordinator GET /v1/admin/leases?limit=100&pagination=keyset-v1&projection=summary&state=active: http 403: forbidden\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var stderr strings.Builder
			leases := make([]CoordinatorLease, tc.count)
			machines := make([]CoordinatorMachine, 0, tc.count+1)
			for i := range leases {
				id := fmt.Sprintf("lease-%d", i)
				leases[i] = CoordinatorLease{ID: id, State: "active"}
				machines = append(machines, CoordinatorMachine{ID: CoordinatorID(id), Labels: map[string]string{"lease": id}})
			}
			machines = append(machines, CoordinatorMachine{ID: "unmatched", Labels: map[string]string{"lease": "expired"}})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/pool" {
					_ = json.NewEncoder(w).Encode(map[string]any{"machines": machines})
					return
				}
				q := r.URL.Query()
				if r.URL.Path != "/v1/admin/leases" {
					t.Errorf("unexpected request %s", r.URL)
				}
				if q.Get("state") == "provisioning" {
					_ = json.NewEncoder(w).Encode(map[string]any{"pagination": "keyset-v1", "leases": []CoordinatorLease{}})
					return
				}
				call := calls.Add(1)
				if tc.failure {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				if call == 1 {
					if q.Get("pagination") != "keyset-v1" {
						t.Error("missing negotiation")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"leases": []CoordinatorLease{}})
					return
				}
				if call != 2 || q.Get("limit") != "500" || q.Get("pagination") != "" || q.Get("state") != "active" {
					t.Errorf("unexpected legacy call %d %s", call, r.URL)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"leases": leases})
			}))
			defer server.Close()
			cfg := baseConfig()
			cfg.Provider = ""
			cfg.Coordinator, cfg.CoordAdminToken = server.URL, "synthetic-admin"
			backend := &coordinatorLeaseBackend{cfg: cfg, rt: Runtime{Stderr: &stderr}}
			var servers []Server
			err := backend.StreamList(t.Context(), ListRequest{All: true}, func(page ListPage) error {
				servers = append(servers, page.Servers...)
				return nil
			})
			if err != nil || len(servers) != len(machines) {
				t.Fatalf("servers=%d want %d, err=%v", len(servers), len(machines), err)
			}
			if stderr.String() != tc.warning {
				t.Fatalf("warning=%q want %q", stderr.String(), tc.warning)
			}
			for i, lease := range leases {
				if server := servers[i]; server.CloudID != lease.ID || server.Labels["orphan"] != "" {
					t.Fatalf("matched lease %q emitted server %q with labels %v", lease.ID, server.CloudID, server.Labels)
				}
			}
			inventory := servers[len(servers)-1]
			if inventory.CloudID != "unmatched" {
				t.Fatalf("last server=%q want unmatched inventory", inventory.CloudID)
			}
			orphan, available := inventory.Labels["orphan"]
			if tc.failure {
				if available || calls.Load() != 1 {
					t.Fatalf("orphan available=%t calls=%d", available, calls.Load())
				}
			} else if orphan != "orphan=no-active-lease" || calls.Load() != 2 {
				t.Fatalf("orphan=%q calls=%d", orphan, calls.Load())
			}
		})
	}
}

func TestCoordinatorActiveAdminLeasesRejectsBrokenPagination(t *testing.T) {
	for _, changeMode := range []bool{false, true} {
		t.Run(fmt.Sprint(changeMode), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				mode := "keyset-v1"
				if changeMode && calls > 1 {
					mode = ""
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"pagination": mode, "nextCursor": "same"})
			}))
			defer server.Close()
			cfg := baseConfig()
			cfg.Coordinator, cfg.CoordToken = server.URL, "synthetic-token"
			_, _, err := mustNewCoordinatorClient(t, cfg).ActiveAdminLeases(t.Context())
			if err == nil || calls != 2 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type runLogDispositions struct {
	Retained int64 `json:"retained"`
	Evicted  int64 `json:"evicted"`
	Empty    int64 `json:"empty"`
	Unknown  int64 `json:"unknown"`
}

func TestAdminRunLogInventory(t *testing.T) {
	const cutoff = "2099-01-02T03:04:05.000000009Z"
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "incomplete"}[fail], func(t *testing.T) {
			clearConfigEnv(t)
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != "GET" || r.URL.Path != "/v1/admin/run-log-inventory" || r.Header.Get("Authorization") != "Bearer fixture-admin" || r.URL.Query().Get("cutoff") != cutoff {
					t.Errorf("unexpected inventory request")
				}
				cursor := r.URL.Query().Get("cursor")
				counts := map[string]runLogDispositions{}
				for _, name := range inventoryGroups {
					counts[name] = runLogDispositions{}
				}
				var next *string
				switch requests {
				case 1:
					if cursor != "" {
						t.Errorf("unexpected initial cursor")
					}
					opaque := "+fixture/opaque="
					next = &opaque
					counts["active"] = runLogDispositions{Empty: 32}
				case 2, 3:
					if cursor != "+fixture/opaque=" {
						t.Errorf("cursor not preserved")
					}
					if fail {
						http.Error(w, "restricted", http.StatusConflict)
						return
					}
					if requests == 2 {
						http.Error(w, "inventory_busy", http.StatusServiceUnavailable)
						return
					}
					counts["finishedBefore"] = runLogDispositions{Retained: 1}
				default:
					t.Errorf("unexpected page %d", requests)
					http.Error(w, "unexpected page", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"cutoff": cutoff, "counts": counts, "nextCursor": next})
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "fixture-admin")
			var out, stderr bytes.Buffer
			err := (App{Stdout: &out, Stderr: &stderr}).Run(t.Context(), []string{"admin", "run-log-inventory", "--before", cutoff, "--json"})
			if fail {
				if err == nil || out.Len() > 0 {
					t.Fatal("partial scan published")
				}
				return
			}
			var report struct {
				Cutoff string
				Counts map[string]runLogDispositions
			}
			if err != nil || json.Unmarshal(out.Bytes(), &report) != nil || report.Cutoff != cutoff || report.Counts["active"].Empty != 32 || report.Counts["finishedBefore"].Retained != 1 || strings.Contains(out.String(), "cursor") {
				t.Fatalf("unexpected scan %s, %v", out.String(), err)
			}
		})
	}
}

func TestRunLogInventoryRejectsIncompletePages(t *testing.T) {
	const cutoff = "2099-07-01T00:00:00Z"
	for _, change := range []func(*runLogInventoryPage){
		func(p *runLogInventoryPage) { p.NextCursor = nil },
		func(p *runLogInventoryPage) { p.NextCursor = json.RawMessage(`""`) },
		func(p *runLogInventoryPage) { p.NextCursor = json.RawMessage(`42`) },
		func(p *runLogInventoryPage) { p.NextCursor = json.RawMessage(`"continuation"`) },
		func(p *runLogInventoryPage) { delete(p.Counts, "active") },
		func(p *runLogInventoryPage) { delete(p.Counts["active"], "unknown") },
		func(p *runLogInventoryPage) { p.Counts["active"]["unknown"] = nil },
		func(p *runLogInventoryPage) { n := int64(-1); p.Counts["active"]["empty"] = &n },
		func(p *runLogInventoryPage) {
			n := int64(17)
			p.Counts["active"]["empty"] = &n
			p.Counts["active"]["evicted"] = &n
		},
	} {
		page := runLogInventoryPage{Cutoff: cutoff, NextCursor: json.RawMessage("null"), Counts: make(map[string]map[string]*int64)}
		for _, group := range inventoryGroups {
			page.Counts[group] = make(map[string]*int64)
			for _, disp := range inventoryDispositions {
				page.Counts[group][disp] = new(int64)
			}
		}
		change(&page)
		totals := make(map[string]map[string]int64)
		if _, err := page.accumulate(cutoff, totals); err == nil || len(totals) != 0 {
			t.Fatal("invalid page counted")
		}
	}
}

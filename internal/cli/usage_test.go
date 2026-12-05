package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestUsageCommittedCostCompatibility(t *testing.T) {
	for _, committed := range []string{"", `,"committedUSD":0`, `,"committedUSD":1.25`} {
		for _, jsonOut := range []bool{false, true} {
			t.Run(fmt.Sprintf("field=%s/json=%t", committed, jsonOut), func(t *testing.T) {
				clearConfigEnv(t)
				t.Chdir(t.TempDir())
				t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/usage" || r.URL.Query().Get("month") != "2026-05" {
						t.Errorf("unexpected request: %s", r.URL)
					}
					fmt.Fprintf(w, `{"usage":{"month":"2026-05","scope":"user","leases":1,"activeLeases":0,"runtimeSeconds":3600,"estimatedUSD":1.25,"reservedUSD":10%s,"byProvider":[{"key":"aws","leases":1,"activeLeases":0,"runtimeSeconds":3600,"estimatedUSD":1.25,"reservedUSD":10%s}]},"limits":{"maxMonthlyUSD":100}}`, committed, committed)
				}))
				defer server.Close()
				t.Setenv("CRABBOX_COORDINATOR", server.URL)
				t.Setenv("CRABBOX_COORDINATOR_TOKEN", "synthetic-usage-token")
				var out, stderr bytes.Buffer
				args := []string{"usage", "--month", "2026-05"}
				if jsonOut {
					args = append(args, "--json")
				}
				if err := (App{Stdout: &out, Stderr: &stderr}).Run(context.Background(), args); err != nil {
					t.Fatal(err)
				}
				if jsonOut {
					var response struct{ Usage map[string]any }
					if err := json.Unmarshal(out.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					if response.Usage["reservedUSD"] != float64(10) {
						t.Fatalf("reservation changed: %s", &out)
					}
					value, present := response.Usage["committedUSD"]
					group := response.Usage["byProvider"].([]any)[0].(map[string]any)
					if present != (committed != "") || value != group["committedUSD"] {
						t.Fatalf("committed field compatibility lost: %s", &out)
					}
					wantValue := float64(0)
					if strings.Contains(committed, "1.25") {
						wantValue = 1.25
					}
					if committed != "" && value != wantValue {
						t.Fatalf("wrong committed value: %s", &out)
					}
				} else {
					if !strings.Contains(out.String(), "reserved=$10.00") || !strings.Contains(out.String(), "fleet=$100.00") {
						t.Fatalf("legacy output lost: %s", &out)
					}
					want := ""
					if committed != "" {
						want = " committed=$0.00"
						if strings.Contains(committed, "1.25") {
							want = " committed=$1.25"
						}
					}
					if want == "" && strings.Contains(out.String(), "committed=") || want != "" && strings.Count(out.String(), want) != 2 {
						t.Fatalf("committed rendering mismatch: %s", &out)
					}
				}
			})
		}
	}
}

func TestUsageByMachine(t *testing.T) {
	for _, jsonOut := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOut), func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"usage":{"month":"2026-05","scope":"user","byMachine":[{"key":"machine-a","label":"build-mac","leases":3,"activeLeases":1,"runtimeSeconds":5400,"cpuSeconds":21600},{"key":"machine-b","leases":0,"activeLeases":0,"runtimeSeconds":0,"cpuSeconds":0}]}}`)
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "synthetic-usage-token")
			var out, stderr bytes.Buffer
			args := []string{"usage", "--month", "2026-05"}
			if jsonOut {
				args = append(args, "--json")
			}
			if err := (App{Stdout: &out, Stderr: &stderr}).Run(context.Background(), args); err != nil {
				t.Fatal(err)
			}
			if jsonOut {
				var result CoordinatorUsageResponse
				if err := json.Unmarshal(out.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				groups := result.Usage.ByMachine
				if len(groups) != 2 || groups[0].Key != "machine-a" || groups[0].Label != "build-mac" || groups[0].CPUSeconds == nil || *groups[0].CPUSeconds != 21600 || groups[1].CPUSeconds == nil || *groups[1].CPUSeconds != 0 {
					t.Fatalf("machine usage lost in JSON: %s", &out)
				}
			} else {
				for _, want := range []string{"by machine:", "build-mac (machine-a)", "leases=3", "active=1", "runtime=1h30m0s", "cpu-hours=6.00", "machine-b", "cpu-hours=0.00"} {
					if !strings.Contains(out.String(), want) {
						t.Fatalf("missing %q in %s", want, &out)
					}
				}
			}
		})
	}
	var out bytes.Buffer
	printUsageSummary(&out, CoordinatorUsageSummary{})
	if strings.Contains(out.String(), "by machine:") {
		t.Fatalf("empty machine section: %s", &out)
	}
}

func TestUsagePricingFallbackVisible(t *testing.T) {
	for _, reason := range []string{"permission_denied", "quote_error"} {
		for _, jsonOut := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%t", reason, jsonOut), func(t *testing.T) {
				clearConfigEnv(t)
				t.Chdir(t.TempDir())
				t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"usage":{"month":"2026-05","scope":"user","pricingFallbacks":[{"provider":"aws","serverType":"c7a.2xlarge","reason":%q,"message":"provider quote unavailable","leases":1}]}}`, reason)
				}))
				defer server.Close()
				t.Setenv("CRABBOX_COORDINATOR", server.URL)
				t.Setenv("CRABBOX_COORDINATOR_TOKEN", "synthetic-usage-token")
				var out bytes.Buffer
				args := []string{"--month", "2026-05"}
				if jsonOut {
					args = append(args, "--json")
				}
				if err := (App{Stdout: &out}).usage(context.Background(), args); err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"fallback", reason, "c7a.2xlarge"} {
					if !strings.Contains(strings.ToLower(out.String()), want) {
						t.Fatalf("missing %q: %s", want, &out)
					}
				}
			})
		}
	}
}

func TestUsageResolve(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		kind   string
		amount *float64
	}{
		{name: "verified", args: []string{"--cost", "2.25"}, kind: "verified-cost", amount: usageTestFloatPtr(2.25)},
		{name: "zero", args: []string{"--cost", "0"}, kind: "verified-cost", amount: usageTestFloatPtr(0)},
		{name: "estimate", args: []string{"--accept-estimate"}, kind: "accept-estimate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Chdir(t.TempDir())
			t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/admin/leases/cbx_000000000001/usage-resolution" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				var body struct {
					Kind      string
					AmountUSD *float64
					Reason    string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if body.Kind != tc.kind || body.Reason != "Invoice reviewed" || (body.AmountUSD == nil) != (tc.amount == nil) || body.AmountUSD != nil && *body.AmountUSD != *tc.amount {
					t.Errorf("unexpected body: %+v", body)
				}
				fmt.Fprintf(w, `{"leaseID":"cbx_000000000001","resolutions":[{"kind":%q,"amountUSD":2.25,"reason":"Invoice reviewed","actor":"admin@example.com","timestamp":"2026-12-04T00:00:00Z"}]}`, tc.kind)
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_ADMIN_TOKEN", "synthetic-admin-token")
			for _, jsonOut := range []bool{false, true} {
				var out, stderr bytes.Buffer
				args := append([]string{"usage", "resolve", "cbx_000000000001"}, tc.args...)
				args = append(args, "--reason", "Invoice reviewed")
				if jsonOut {
					args = append(args, "--json")
				}
				if err := (App{Stdout: &out, Stderr: &stderr}).Run(context.Background(), args); err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"cbx_000000000001", tc.kind, "2.25", "admin@example.com", "Invoice reviewed"} {
					if !strings.Contains(out.String(), want) {
						t.Errorf("missing %q: %s", want, out.String())
					}
				}
			}
		})
	}
}

func TestUsageResolveStillLive(t *testing.T) {
	clearConfigEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("CRABBOX_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	const message = "the lease is still running; stop it or wait for it to end, then resolve its final cost"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "lease_still_live", "message": message})
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_ADMIN_TOKEN", "synthetic-admin-token")
	var out, stderr bytes.Buffer
	err := (App{Stdout: &out, Stderr: &stderr}).Run(context.Background(), []string{
		"usage", "resolve", "cbx_000000000001", "--cost", "0", "--reason", "Review",
	})
	if err == nil || err.Error() != message {
		t.Fatalf("want verbatim running lease message, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected success output: %s", &out)
	}
}

func TestUsageResolveValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--cost", "1", "--reason", "x"},
		{"cbx_000000000001", "--reason", "x"},
		{"cbx_000000000001", "--cost", "1", "--accept-estimate", "--reason", "x"},
		{"cbx_000000000001", "--cost", "-1", "--reason", "x"},
		{"cbx_000000000001", "--cost", "NaN", "--reason", "x"},
		{"cbx_000000000001", "--cost", "+Inf", "--reason", "x"},
		{"cbx_000000000001", "--cost", "1"},
		{"cbx_000000000001", "--accept-estimate", "--reason", "  "},
		{"cbx_000000000001", "extra", "--accept-estimate", "--reason", "x"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			err := (App{Stdout: &out, Stderr: &stderr}).Run(context.Background(), append([]string{"usage", "resolve"}, args...))
			if err == nil || ExitCodeForError(err, 1) != 2 {
				t.Fatalf("want usage error, got %v", err)
			}
		})
	}
}

func usageTestFloatPtr(value float64) *float64 { return &value }

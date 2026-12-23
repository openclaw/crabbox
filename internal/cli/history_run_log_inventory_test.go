package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHistoryRunLogInventory(t *testing.T) {
	for _, mode := range []string{"supplied", "local", "other-coordinator", "unconfirmed", "invalid-counts"} {
		t.Run(mode, func(t *testing.T) {
			clearConfigEnv(t)
			const cutoff = "2099-01-01T00:00:00Z"
			const runID = "run_123456789abc"
			var requests int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				query := r.URL.Query()
				if r.Method != "GET" || r.URL.Path != "/v1/history/run-log-inventory" || r.Header.Get("Authorization") != "Bearer fixture-user" || query.Get("cutoff") != cutoff {
					t.Errorf("wrong coordinator route or identity")
				}
				want := []string{runID}
				if mode == "other-coordinator" || mode == "unconfirmed" {
					want = nil
				}
				if !slices.Equal(query["id"], want) {
					t.Errorf("wrong run selection: %v", query["id"])
				}
				counts := map[string]runLogDispositions{}
				for _, name := range inventoryGroups {
					counts[name] = runLogDispositions{}
				}
				verified := maps.Clone(counts)
				if len(want) > 0 {
					verified["active"] = runLogDispositions{Empty: 1}
				}
				if mode == "invalid-counts" {
					counts["active"] = runLogDispositions{Empty: 1}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"schemaVersion": 1, "scope": "supplied IDs only", "cutoff": cutoff, "counts": map[string]any{"githubVerifiedAtAdmission": verified, "attributionOnly": counts}})
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			t.Setenv("CRABBOX_COORDINATOR_TOKEN", "fixture-user")
			t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "fixture-admin")
			args := []string{"history", "run-log-inventory", "--json", "--before", cutoff}
			scope := "supplied IDs only"
			if mode == "supplied" || mode == "invalid-counts" {
				args = append(args, runID, runID)
			} else {
				scope = "locally recorded IDs only"
				args = append(args, "--local")
				record := readerLocalRecord(t, func(r *localHistoryRecord) {
					r.CoordinatorRunID = runID
					r.CoordinatorState = "recorded"
					r.CoordinatorReference = coordinatorHistoryReference(server.URL)
					if mode == "other-coordinator" {
						r.CoordinatorReference = coordinatorHistoryReference("https://other.example.test")
					}
					if mode == "unconfirmed" {
						r.CoordinatorState = "unknown"
					}
				})
				state, err := CrabboxStateDir()
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"log.txt", "results.json"} {
					path := filepath.Join(state, "history", "runs", record.ID, name)
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			var out, diag bytes.Buffer
			err := (App{Stdout: &out, Stderr: &diag}).Run(t.Context(), args)
			if requests != 1 {
				t.Fatalf("requests=%d, err=%v", requests, err)
			}
			if mode == "invalid-counts" {
				if err == nil || out.Len() != 0 {
					t.Fatal("published invalid aggregate")
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), scope) || strings.Contains(out.String(), runID) || diag.Len() != 0 {
				t.Fatalf("report=%s stderr=%s err=%v", out.String(), diag.String(), err)
			}
		})
	}
}

func TestHistoryRunLogInventoryLocalBatches(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("lastPageFails=%t", fail), func(t *testing.T) {
			clearConfigEnv(t)
			requests := 0
			var seen []string
			const cutoff = "2099-01-01T00:00:00Z"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Header.Get("Authorization") != "Bearer fixture-first" {
					t.Error("requester changed across inventory requests")
				}
				if requests == 1 {
					http.Error(w, "busy", http.StatusServiceUnavailable)
					return
				}
				ids := r.URL.Query()["id"]
				seen = append(seen, ids...)
				if requests == 2 && len(ids) != 16 || requests == 3 && len(ids) != 1 {
					t.Errorf("batch size %d", len(ids))
				}
				if requests == 3 && fail {
					http.Error(w, "unavailable", http.StatusConflict)
					return
				}
				counts := map[string]runLogDispositions{}
				for _, name := range inventoryGroups {
					counts[name] = runLogDispositions{}
				}
				attribution := maps.Clone(counts)
				attribution["active"] = runLogDispositions{Empty: int64(len(ids))}
				_ = json.NewEncoder(w).Encode(map[string]any{"schemaVersion": 1, "scope": "supplied IDs only", "cutoff": cutoff, "counts": map[string]any{"githubVerifiedAtAdmission": counts, "attributionOnly": attribution}})
			}))
			defer server.Close()
			t.Setenv("CRABBOX_COORDINATOR", server.URL)
			helperLog := filepath.Join(t.TempDir(), "helper-calls")
			t.Setenv("CRABBOX_TEST_INVENTORY_HELPER", helperLog)
			command, err := json.Marshal(synchronousTestHelperCommand("TestHistoryInventoryTokenHelper"))
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRABBOX_COORDINATOR_TOKEN_COMMAND", string(command))
			readerLocalRecord(t)
			state, err := CrabboxStateDir()
			if err != nil {
				t.Fatal(err)
			}
			runs := filepath.Join(state, "history", "runs")
			var want []string
			for i := 0; i < 18; i++ {
				id := fmt.Sprintf("run_%032x", i)
				coordinatorID := id
				if i == 17 {
					coordinatorID = want[0]
				} else {
					want = append(want, id)
				}
				row := map[string]any{"id": id, "schemaVersion": 1, "coordinatorReference": coordinatorHistoryReference(server.URL), "coordinatorRunId": coordinatorID, "coordinatorState": "recorded"}
				b, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(runs, id)
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "record.json"), b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err = (App{Stdout: &out, Stderr: io.Discard}).Run(t.Context(), []string{"history", "run-log-inventory", "--before", cutoff, "--local"})
			calls, readErr := os.ReadFile(helperLog)
			if readErr != nil || string(calls) != "1" {
				t.Fatal("expected one credential resolution")
			}
			if requests != 3 || !slices.Equal(seen, want) {
				t.Fatalf("wrong ID batches (%d requests); error=%v", requests, err)
			}
			if fail {
				if err == nil || out.Len() != 0 {
					t.Fatal("published partial aggregate")
				}
				return
			}
			if err != nil || !strings.Contains(out.String(), "empty=17") {
				t.Fatalf("report=%s err=%v", out.String(), err)
			}
		})
	}
}

func TestHistoryInventoryTokenHelper(t *testing.T) {
	path := os.Getenv("CRABBOX_TEST_INVENTORY_HELPER")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(90)
	}
	info, err := file.Stat()
	if err != nil {
		os.Exit(91)
	}
	if _, err := file.WriteString("1"); err != nil {
		os.Exit(92)
	}
	if err := file.Close(); err != nil {
		os.Exit(93)
	}
	token := "fixture-first"
	if info.Size() > 0 {
		token = "fixture-second"
	}
	fmt.Fprintln(os.Stdout, token)
	os.Exit(0)
}

func TestHistoryInventoryReadError(t *testing.T) {
	const private = "fixture-private-run-data"
	dns := &net.DNSError{Err: private, Name: private}
	certificate := &tls.CertificateVerificationError{Err: errors.New(private)}
	for _, test := range []struct {
		name  string
		err   error
		want  string
		cause error
	}{
		{"dns", HTTPRequestError("coordinator", &url.Error{Op: "Get", URL: "https://example.test/?id=" + private, Err: dns}), "DNS lookup failed", dns},
		{"certificate", HTTPRequestError("coordinator", &url.Error{Op: "Get", URL: private, Err: certificate}), "TLS certificate verification failed", certificate},
		{"cancel", errors.Join(context.Canceled, errors.New(private)), "canceled", context.Canceled},
		{"timeout", errors.Join(context.DeadlineExceeded, errors.New(private)), "timed out", context.DeadlineExceeded},
		{"http", CoordinatorHTTPError{Method: "GET", Path: private, StatusCode: 403, Message: private}, "run crabbox login", nil},
		{"response", errors.New(private), "check the coordinator version", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := inventoryReadError(test.err)
			if strings.Contains(got.Error(), private) || !strings.Contains(got.Error(), test.want) || !errors.Is(got, test.err) || test.cause != nil && !errors.Is(got, test.cause) {
				t.Fatalf("unexpected diagnostic: %q", got)
			}
		})
	}
}

func TestHistoryInventoryTLSFailureFromCLI(t *testing.T) {
	clearConfigEnv(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("untrusted connection reached handler") }))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "fixture-private-token")
	const id = "run_123456789abc"
	var out bytes.Buffer
	app := App{Stdout: &out, Stderr: io.Discard}
	err := app.Run(t.Context(), []string{"history", "run-log-inventory", "--before", "2099-01-01T00:00:00Z", id})
	var certificate *tls.CertificateVerificationError
	if !errors.As(err, &certificate) || !strings.Contains(err.Error(), "TLS certificate verification failed") || strings.Contains(err.Error(), server.URL) || strings.Contains(err.Error(), id) || strings.Contains(err.Error(), "fixture-private-token") || out.Len() != 0 {
		t.Fatalf("unexpected CLI diagnostic or output: %v", err)
	}
}

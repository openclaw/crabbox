package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminRunLogHold(t *testing.T) {
	const id = "run_000000000001"
	clearConfigEnv(t)
	var held bool
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/admin/runs/"+id+"/log-hold" || r.Header.Get("Authorization") != "Bearer fixture-admin" {
			t.Errorf("unexpected request to %q or incorrect credential", r.URL.Path)
		}
		if body, _ := io.ReadAll(r.Body); len(body) > 0 {
			t.Error("unexpected request body")
		}
		methods = append(methods, r.Method)
		held = held || r.Method == http.MethodPut
		fmt.Fprintf(w, `{"runID":%q,"held":%t,"status":"retained"}`, id, held)
	}))
	defer server.Close()
	t.Setenv("CRABBOX_COORDINATOR", server.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "fixture-user")
	t.Setenv("CRABBOX_COORDINATOR_ADMIN_TOKEN", "fixture-admin")
	var stdout, stderr bytes.Buffer
	app := App{Stdout: &stdout, Stderr: &stderr}
	for _, args := range [][]string{{id}, {id, "--apply"}, {"--json", id}} {
		stdout.Reset()
		if err := app.Run(t.Context(), append([]string{"admin", "run-log-hold"}, args...)); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), id) {
			t.Fatal("missing exact run ID")
		}
	}
	if strings.Join(methods, ",") != "GET,PUT,GET" || !strings.Contains(stdout.String(), `"held":true`) {
		t.Fatalf("methods %v, final readback %s", methods, stdout.String())
	}
	if err := app.Run(t.Context(), []string{"admin", "run-log-hold", "run_0", "--apply"}); err == nil || len(methods) != 3 {
		t.Fatal("accepted a partial ID")
	}
}

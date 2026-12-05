package main

import (
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEgressClaimExec(t *testing.T) {
	const token = "synthetic.AZ09_-~+/=="
	// Enter the real runtime dispatch in a subprocess: successful claim-exec
	// replaces it with the workload, retaining PID, argv and exit status.
	if i := slices.Index(os.Args, "--"); i >= 0 {
		args := os.Args[i+1:]
		if args[0] == "workload" {
			fmt.Print("workload:", os.Getpid())
			if os.Getenv("JOB_TOKEN") == token && slices.Equal(args[1:], []string{"a b", "&&", ""}) {
				os.Exit(42)
			}
			os.Exit(43)
		}
		os.Exit(run(args))
	}
	var posts, tunnels atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.ContentLength != 0 {
			t.Error("claim is not an unauthenticated empty POST")
		}
		switch r.URL.Path {
		case "/chunked":
			w.(http.Flusher).Flush()
			io.WriteString(w, token)
		case "/unframed":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n%s", token[:9])
			rw.Flush()
		case "/truncated":
			w.Header().Set("Content-Length", strconv.Itoa(len(token)))
			io.WriteString(w, token[:9])
		case "/ok":
			io.WriteString(w, token)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusTemporaryRedirect)
		case "/bad":
			fmt.Fprintln(w, token)
		case "/oversize":
			io.WriteString(w, strings.Repeat("A", 8193))
		case "/empty":
		case "/denied":
			http.Error(w, token, http.StatusForbidden)
		default:
			t.Error("unexpected claim path")
		}
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnels.Add(1)
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") != "" || r.Host != origin.Listener.Addr().String() && r.Host != "wrong.example:443" {
			t.Error("unexpected CONNECT destination or credentials")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\n\r\n")
		rw.Flush()
		go io.Copy(up, conn)
		io.Copy(conn, up)
	}))
	defer proxy.Close()
	ca := filepath.Join(t.TempDir(), "public.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const runTest = "-test.run=^TestEgressClaimExec$"
	for _, name := range []string{"ok", "chunked", "unframed", "truncated", "redirect", "bad", "oversize", "empty", "denied", "proxy-down", "wrong-host", "missing-ca"} {
		t.Run(name, func(t *testing.T) {
			listen, certFile := proxy.Listener.Addr().String(), ca
			locator := origin.URL + "/" + name
			wantTunnels, wantPosts := int32(1), int32(1)
			switch name {
			case "proxy-down":
				// A reachable origin would succeed if there were a direct fallback.
				refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }))
				defer refusing.Close()
				listen, locator = refusing.Listener.Addr().String(), origin.URL+"/ok"
				wantTunnels, wantPosts = 0, 0
			case "wrong-host":
				locator, wantPosts = "https://wrong.example/ok", 0
			case "missing-ca":
				certFile, wantTunnels, wantPosts = ca+".missing", 0, 0
			}
			beforeTunnels, beforePosts := tunnels.Load(), posts.Load()
			cmd := exec.CommandContext(t.Context(), exe, runTest, "--", "egress", "claim-exec", "--listen", listen, "--claim-env", "JOB_TOKEN="+locator, "--", exe, runTest, "--", "workload", "a b", "&&", "")
			cmd.Env = []string{"PATH=" + t.TempDir(), "NO_PROXY=*", "HTTPS_PROXY=http://user:unused@127.0.0.1:1", "SSL_CERT_FILE=" + certFile, "JOB_TOKEN=stale"}
			// Instrumented test binaries need the parent go test's output directory.
			if dir := os.Getenv("GOCOVERDIR"); dir != "" {
				cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
			}
			out, _ := cmd.CombinedOutput()
			if strings.Contains(string(out), token) {
				t.Fatal("claim response exposed in process output")
			}
			if name == "ok" || name == "chunked" {
				if cmd.ProcessState.ExitCode() != 42 || string(out) != "workload:"+strconv.Itoa(cmd.Process.Pid) {
					t.Fatalf("workload was not exec'd with the claimed environment and original arguments (exit %d)", cmd.ProcessState.ExitCode())
				}
			} else if cmd.ProcessState.ExitCode() == 0 || strings.Contains(string(out), "workload:") {
				t.Fatal("failed claim admitted workload")
			}
			if n, p := tunnels.Load()-beforeTunnels, posts.Load()-beforePosts; n != wantTunnels || p != wantPosts {
				t.Fatalf("CONNECTs=%d POSTs=%d, want %d/%d", n, p, wantTunnels, wantPosts)
			}
		})
	}
}

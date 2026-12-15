package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nhooyr.io/websocket"
)

// Real runtime, TCP reset, CONNECT and scoped Stop; the broker and SSH endpoint are local fixtures.
func TestPairedEgressRunReset(t *testing.T) {
	if runParallelCLIContract(t, 0) {
		return
	}
	runtime := os.Getenv("CRABBOX_TEST_COMPILED_RUNTIME")
	if runtime == "" {
		runtime = buildTestRemoteRuntime(t)
	}
	for _, tc := range []struct{ side, boundary string }{
		{"host", "recover"}, {"client", "recover"}, {"host", "overload-close"}, {"client", "overload-close"},
		// Both loss paths reach the same handoff. Stop on each side of its acknowledgement.
		{"host", "stop-before-delivery"}, {"client", "stop-after-ack"},
		{"client", "stop-connected"}, {"client", "exited"}, {"client", "replaced"}, {"client", "unavailable"}, {"client", "mint-failed"},
	} {
		t.Run(tc.side+"/"+tc.boundary, func(t *testing.T) { testPairedEgressRunReset(t, runtime, tc.side, tc.boundary) })
	}
}

func testPairedEgressRunReset(t *testing.T, runtime, side, boundary string) {
	clearConfigEnv(t)
	dir := t.TempDir()
	isolateRunTestUserDirs(t, dir)
	t.Chdir(dir)
	t.Setenv("XDG_STATE_HOME", "state")
	t.Setenv("CRABBOX_CONFIG", filepath.Join(dir, "missing.yaml"))
	// The guest can see its reset long before the host sees the broker close.
	shouldRecover := boundary == "recover" || boundary == "overload-close"
	delayedHost := side == "client" && boundary == "recover"
	timeout := 22 * time.Second
	if boundary == "exited" || boundary == "unavailable" {
		timeout += egressRunReconnectWait
	}
	if delayedHost {
		// Allow the host to hit its own deadline if guest recovery is broken.
		timeout += 2 * egressRunReconnectWait
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	const lease = "cbx_abcdef123456"
	session := newLocalEgressSessionID()
	const dest = "93.184.216.34"
	allow := []string{dest}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	// The fixture cannot reach any external SSH target or execute broad cleanup.
	ssh := "#!" + python + "\n" + `import os,subprocess,sys,urllib.request
s=sys.argv[-1]
if not any(x in s for x in ['--internal-run-ticket','--internal-stop-session']):
 print('unexpected fixture SSH command',file=sys.stderr);sys.exit(92)
cmd=['sh','-c',s.replace('/tmp/crabbox-egress-client',os.environ['FIXTURE_HELPER'])]
if '--internal-run-ticket' in s and 'FIXTURE_STOP' in os.environ:
 if os.environ['FIXTURE_STOP']=='stop-after-ack':
  subprocess.run(cmd,check=True)
  urllib.request.urlopen(os.environ['FIXTURE_STOP_URL']).close();sys.exit(0)
 urllib.request.urlopen(os.environ['FIXTURE_STOP_URL']).close()
os.execv('/bin/sh',cmd)
`
	writeExecutable(t, filepath.Join(dir, "ssh"), ssh)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FIXTURE_HELPER", runtime)
	// New bootstrap normally retires an old client. There is none in this isolated fixture.
	writeExecutable(t, filepath.Join(dir, "pkill"), "#!/bin/sh\nexit 0\n")
	target := SSHTarget{Host: "127.0.0.1", Port: "1", FallbackPorts: []string{}, User: "tester", TargetOS: targetLinux}
	type connKey struct{}
	var mu sync.Mutex
	sockets := map[string]*websocket.Conn{}
	tickets := map[string]string{}
	var seq, hosts int
	var faultTCP *net.TCPConn
	var resetHostNotice atomic.Bool
	var statusReads atomic.Int32
	lateOpen := make(chan bool, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := filepath.Base(r.URL.Path)
		if !strings.HasPrefix(r.URL.Path, "/v1/leases/"+lease+"/egress/") {
			http.NotFound(w, r)
			return
		}
		if role == "status" {
			attempt := statusReads.Add(1)
			overloadFirstRead := (side == "host" && boundary == "recover") || boundary == "replaced"
			if boundary == "unavailable" || (overloadFirstRead && attempt == 1) {
				if boundary == "unavailable" {
					w.Header().Set("Retry-After", "12") // only two waits fit the original 30-second budget
				}
				http.Error(w, "coordinator_overloaded", http.StatusServiceUnavailable)
				return
			}
			if delayedHost && attempt <= coordinatorReadAttempts {
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, "{")
				return
			}
			id := session
			if boundary == "replaced" {
				id = "replacement"
			}
			mu.Lock()
			h, c := sockets["host"] != nil, sockets["client"] != nil
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(CoordinatorEgressStatus{Active: true, LeaseID: lease, SessionID: id, HostConnected: &h, ClientConnected: &c})
			return
		}
		if role == "ticket" {
			var b struct {
				Role, SessionID string
				Allow           []string
			}
			if json.NewDecoder(r.Body).Decode(&b) != nil || b.SessionID != session || !slices.Equal(b.Allow, allow) {
				t.Error("ticket request escaped its binding")
				w.WriteHeader(403)
				return
			}
			mu.Lock()
			seq++
			if seq > 2 && boundary == "mint-failed" {
				mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			ticket := fmt.Sprintf("egress_%032x", seq)
			tickets[ticket] = b.Role
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(CoordinatorEgressTicket{Ticket: ticket, Role: b.Role, LeaseID: lease, SessionID: session})
			return
		}
		mu.Lock()
		ticket := r.Header.Get("X-Crabbox-Bridge-Ticket")
		valid := tickets[ticket] == role
		delete(tickets, ticket)
		mu.Unlock()
		if !valid {
			http.Error(w, "missing one-use ticket", 401)
			return
		}
		// Publish the socket before another broker operation can observe the
		// completed upgrade, as in the coordinator's egressAgent.
		mu.Lock()
		ws, e := websocket.Accept(w, r, nil)
		if e != nil {
			mu.Unlock()
			return
		}
		defer ws.CloseNow()
		sockets[role] = ws
		if role == "host" {
			hosts++
		}
		if role == side {
			faultTCP = r.Context().Value(connKey{}).(*net.TCPConn)
		}
		if hosts == 2 && sockets["host"] != nil && sockets["client"] != nil {
			_ = os.WriteFile("ready-again", nil, 0600)
		}
		mu.Unlock()
		peerRole := "host"
		if role == "host" {
			peerRole = "client"
		}
		for {
			typ, data, e := ws.Read(ctx)
			if e != nil {
				break
			}
			mu.Lock()
			peer := sockets[peerRole]
			mu.Unlock()
			if peer != nil {
				_ = peer.Write(ctx, typ, data)
			}
			if role == "client" && strings.Contains(string(data), `"id":"after-stop"`) {
				lateOpen <- peer != nil
			}
		}
		mu.Lock()
		var peer *websocket.Conn
		if sockets[role] == ws {
			delete(sockets, role)
			peer = sockets[peerRole]
			delete(sockets, peerRole)
		}
		mu.Unlock()
		if peer != nil {
			if delayedHost && role == "client" && resetHostNotice.CompareAndSwap(false, true) {
				_ = sleepContext(ctx, egressRunReconnectWait+time.Second)
			}
			_ = peer.Close(websocket.StatusInternalError, "egress "+role+" disconnected")
		}
	}))
	server.Config.ConnContext = func(c context.Context, n net.Conn) context.Context { return context.WithValue(c, connKey{}, n) }
	server.Start()
	defer server.Close()
	// Scoped Stop closes client admission and terminates the lease process. It
	// does NOT revoke broker tickets or clear the broker's active session. The
	// broker closes only the peer present when it processes the disconnect.
	stopped := make(chan time.Time, 1)
	stopWindow := boundary == "stop-after-ack" || boundary == "stop-before-delivery"
	if stopWindow {
		stopGate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			defer func() { stopped <- time.Now() }()
			if err := stopRemoteEgressClientSession(ctx, target, lease, session); err != nil {
				t.Error(err)
				http.Error(w, "scoped stop failed", 500)
				return
			}
			for {
				mu.Lock()
				gone := sockets["client"] == nil
				mu.Unlock()
				if gone {
					return
				}
				if sleepContext(ctx, 10*time.Millisecond) != nil {
					t.Error("broker did not observe the scoped client stop")
					return
				}
			}
		}))
		defer stopGate.Close()
		t.Setenv("FIXTURE_STOP", boundary)
		t.Setenv("FIXTURE_STOP_URL", stopGate.URL)
	}
	coord := &CoordinatorClient{BaseURL: server.URL, Client: server.Client()}
	var events []byte
	var guest *exec.Cmd
	guestDone := make(chan struct{})
	app := App{Stdout: io.Discard, Stderr: os.Stderr, Stdin: strings.NewReader("export default {}")}
	ticket, e := coord.CreateEgressTicket(ctx, lease, "client", session, "", allow)
	if e != nil {
		t.Fatal(e)
	}
	port := availableControllerListenerTestPort(t)
	listen := net.JoinHostPort("127.0.0.1", port)
	if side == "client" {
		// Run the same compiled child as bootstrap, with a process handle so
		// we can prove survival or terminate this exact guest without Stop.
		guest = exec.CommandContext(ctx, runtime, "egress", "client", egressTicketChildArg, egressRunClientArg, "--coordinator", server.URL, "--id", lease, "--session", session, "--listen", listen)
		guest.Stdin = strings.NewReader(ticket.Ticket)
		unlock, err := admitEgressClientSession(ctx, lease, session)
		if err != nil {
			t.Fatal(err)
		}
		err = guest.Start()
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = guest.Wait(); close(guestDone) }()
		defer func() { _ = guest.Process.Kill(); <-guestDone }()
	} else {
		remote := remoteEgressClientCommand(server.URL, lease, session, listen, true)
		remote = strings.ReplaceAll(remote, egressRemoteLog, filepath.Join(dir, "helper.log"))
		remote = strings.ReplaceAll(remote, egressRemoteBinary, runtime)
		boot := exec.CommandContext(ctx, "/bin/sh", "-c", remote)
		boot.Stdin = strings.NewReader(ticket.Ticket)
		if out, e := boot.CombinedOutput(); e != nil {
			t.Fatalf("bootstrap failed: %v %s", e, out)
		}
	}
	// Always clean the exact process, even after an assertion.
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		if err := exec.CommandContext(cleanup, runtime, "egress", "client", egressStopSessionArg, "--id", lease, "--session", session).Run(); err != nil {
			t.Errorf("fixture cleanup: %v", err)
		}
	}()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != dest+":443" || r.Header.Get("Proxy-Authorization") != "fixture-only" {
			t.Error("upstream contract mismatch")
			w.WriteHeader(403)
			return
		}
		conn, rw, _ := w.(http.Hijacker).Hijack()
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		_ = rw.Flush()
		b, e := rw.ReadByte()
		if e != nil {
			return
		}
		mu.Lock()
		events = append(events, b)
		first := len(events) == 1 && b == 'A'
		mu.Unlock()
		if first {
			switch boundary {
			case "overload-close":
				mu.Lock()
				ws := sockets[side]
				mu.Unlock()
				if err := ws.Close(websocket.StatusTryAgainLater, "Service overloaded; retry later."); err != nil {
					t.Error(err)
				}
			case "stop-connected":
				if err := stopRemoteEgressClientSession(ctx, target, lease, session); err != nil {
					t.Error(err)
				}
			case "exited":
				if err := guest.Process.Kill(); err != nil {
					t.Error(err)
				}
			default:
				mu.Lock()
				c := faultTCP
				mu.Unlock()
				if err := c.SetLinger(0); err != nil {
					t.Error(err)
				}
				if err := c.Close(); err != nil {
					t.Error(err)
				}
			}
			return
		}
		_, _ = conn.Write([]byte("!"))
	}))
	defer upstream.Close()
	h, e := app.connectEgressHost(ctx, coord, lease, "", session, "", allow)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { runModuleRuntimeTestWork = nil; runModuleRuntimeTestRequests = nil }()
	runModuleRuntimeTestRequests = nil
	var canceledByBridge bool
	runModuleRuntimeTestWork = func(workCtx context.Context) error {
		script := `import os,select,socket,sys,time
addr=('127.0.0.1',int(sys.argv[1]))
def dial():
 for _ in range(500):
  try: s=socket.create_connection(addr,0.2);break
  except OSError: time.sleep(.01)
 else: raise RuntimeError('proxy not listening')
 s.settimeout(8);return s
def connect(host):
 s=dial();s.sendall(f'CONNECT {host}:443 HTTP/1.1\r\nHost: {host}:443\r\n\r\n'.encode());h=b''
 while not h.endswith(b'\r\n\r\n'):
  b=s.recv(1);assert b;h+=b
 return s,h
partial=dial();partial.sendall(b'CONNECT example.com:443 HTTP/1.1\r\n')
s,h=connect(sys.argv[2]);assert b' 200 ' in h;s.sendall(b'A');assert s.recv(1)==b'';s.close()
`
		if shouldRecover {
			script += `
assert select.select([partial],[],[],2)[0], 'incomplete CONNECT survived bridge loss'
try: assert partial.recv(1)==b'', 'incomplete CONNECT received data after bridge loss'
except ConnectionResetError: pass
partial.close()
while not os.path.exists('ready-again'):
 time.sleep(.01)
s,h=connect('disallowed.invalid');assert b' 502 ' in h;s.close()
s,h=connect(sys.argv[2]);assert b' 200 ' in h;s.sendall(b'B');assert s.recv(1)==b'!';s.close()
`
		} else {
			script += "time.sleep(120)\n" // only the bridge should cancel this process
		}
		cmd := exec.CommandContext(workCtx, python, "-E", "-c", script, port, dest)
		out, e := cmd.CombinedOutput()
		if shouldRecover {
			if e != nil {
				return fmt.Errorf("controlled workload: %w: %s", e, out)
			}
			return nil
		}
		if workCtx.Err() == nil || e == nil {
			return fmt.Errorf("workload exited without bridge cancellation: %v", e)
		}
		if stopWindow {
			select {
			case at := <-stopped:
				if time.Since(at) > 3*time.Second {
					return errors.New("workload still running 3s after Stop")
				}
			case <-ctx.Done():
				return errors.New("scoped Stop did not complete")
			}
			mu.Lock()
			if len(sockets) != 0 {
				t.Error("original peers remained connected after Stop")
			}
			mu.Unlock()
			// A newly ticketed client must not forward even one open after Stop.
			probe, finish := context.WithTimeout(ctx, 2*time.Second)
			defer finish()
			client, err := connectEgressBridge(probe, coord, lease, "client", "", session, "", allow)
			if err != nil {
				return err
			}
			defer client.close()
			if err := client.writeJSON(probe, egressProxyMessage{Type: "open", ID: "after-stop", Host: dest, Port: "443"}); err != nil {
				return err
			}
			select {
			case routed := <-lateOpen:
				if routed {
					return errors.New("post-Stop client forwarded a proxy open to the original host")
				}
			case <-probe.Done():
				return errors.New("broker did not process post-Stop proxy open")
			}
		}
		canceledByBridge = true
		return workCtx.Err()
	}
	e = app.runWithEgress(ctx, h, allow, &egressUpstreamProxy{address: strings.TrimPrefix(upstream.URL, "http://"), authorization: "fixture-only"}, []string{"--provider", "module-runtime-test", "--script-stdin"}, func(ctx context.Context) (*egressBridge, error) {
		return app.reconnectRunEgress(ctx, coord, target, lease, session, "", allow)
	})
	if shouldRecover {
		if e != nil {
			log, _ := os.ReadFile(filepath.Join(dir, "helper.log"))
			t.Fatalf("%v; helper: %s", e, log)
		}
		if guest != nil {
			select {
			case <-guestDone:
				t.Fatal("original guest exited")
			default:
			}
		}
	} else if e == nil || !canceledByBridge || ctx.Err() != nil {
		t.Fatalf("%s did not cancel the run before its independent deadline: %v", boundary, e)
	}
	if boundary == "replaced" && statusReads.Load() != 2 {
		t.Fatalf("replacement must be rejected on the authoritative read after overload: %d reads", statusReads.Load())
	}
	if boundary == "unavailable" && (statusReads.Load() != 3 || !strings.Contains(e.Error(), context.DeadlineExceeded.Error())) {
		t.Fatalf("persistent overload did not exhaust the recovery window: %d reads, %v", statusReads.Load(), e)
	}
	if !stopWindow && boundary != "stop-connected" {
		if err := stopRemoteEgressClientSession(ctx, target, lease, session); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := runClientTicketPath(lease, session)
	if _, e = os.Stat(p); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("renewal socket survived cleanup")
	}
	if c, e := net.DialTimeout("tcp", listen, 100*time.Millisecond); e == nil {
		c.Close()
		t.Fatal("proxy survived cleanup")
	}
	mu.Lock()
	defer mu.Unlock()
	wantEvents := "A"
	if shouldRecover {
		wantEvents = "AB"
	}
	if string(events) != wantEvents || len(runModuleRuntimeTestRequests) != 1 || (!shouldRecover && !stopWindow && len(sockets) != 0) {
		t.Fatalf("after %s: upstream=%q starts=%d connected peers=%d", boundary, events, len(runModuleRuntimeTestRequests), len(sockets))
	}
	switch {
	case shouldRecover:
		if hosts != 2 || seq != 4 || len(tickets) != 0 {
			t.Fatalf("recovery did not use one fresh pair of tickets: hosts=%d issued=%d unused=%d", hosts, seq, len(tickets))
		}
	case boundary == "mint-failed" && seq != 3:
		t.Fatalf("recovery ticket attempts = %d, want one", seq-2)
	case (boundary == "replaced" || boundary == "unavailable") && seq != 2:
		t.Fatal("issued recovery ticket without an authoritative matching session")
	}
}

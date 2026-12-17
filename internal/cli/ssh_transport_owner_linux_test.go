//go:build linux

package cli

import (
	"bufio"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	sshTransportOwnerTestRole  = "CRABBOX_TEST_SSH_TRANSPORT_OWNER_ROLE"
	sshTransportOwnerTestDirs  = "CRABBOX_TEST_SSH_TRANSPORT_OWNER_DIRS"
	sshTransportOwnerTestLease = "cbx_0a1b2c3d4e5f"
	sshTransportOwnerTestUser  = "synthetic-transport-owner"
)

// A supervising parent runs the owner beside a subreaper-guarded CLI. Masters
// must outlive the CLI for reuse without becoming late writers in its tree.
func TestSSHTransportOwnerKeepsMastersOutsideGuardedTree(t *testing.T) {
	if role := os.Getenv(sshTransportOwnerTestRole); role != "" {
		runSSHTransportOwnerTestRole(role)
	}
	isolateTestUserDirs(t)
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH is unavailable")
	}
	dirs := map[string]string{}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		dirs[key] = os.Getenv(key)
	}
	encoded, err := json.Marshal(dirs)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(sshTransportOwnerTestDirs, string(encoded))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	server := newForwardSSHServer(t, sshTransportOwnerTestUser)
	server.enableReadinessSessions(t, t.TempDir(), true)
	if _, _, err := EnsureTestboxKey(sshTransportOwnerTestLease); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveStoredTestboxConnectionArtifacts(sshTransportOwnerTestLease) })
	// Both the guarded CLI and the owner resolve the lease through this broker.
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/leases/"+sshTransportOwnerTestLease {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"lease": CoordinatorLease{
			ID: sshTransportOwnerTestLease, Provider: "aws", State: "active", TargetOS: targetLinux,
			Host: "127.0.0.1", SSHPort: strconv.Itoa(server.port()), SSHUser: sshTransportOwnerTestUser, SSHHostKey: server.hostKey,
		}})
	}))
	t.Cleanup(broker.Close)
	t.Setenv("CRABBOX_COORDINATOR", broker.URL)
	t.Setenv("CRABBOX_COORDINATOR_TOKEN", "synthetic-owner-token")
	t.Setenv("CRABBOX_PROVIDER", "aws")
	lease, err := sshTransportOwnerTestTarget(ctx)
	if err != nil {
		t.Fatal(err)
	}
	controlPath := func(target SSHTarget) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "ssh", append(append([]string{"-G"}, sshBaseArgs(target)...), target.User+"@"+target.Host)...).Output()
		path, ok := parseSSHTransportControlPath(string(output))
		if err != nil || !ok {
			t.Fatalf("resolve control path: %v", err)
		}
		return path
	}
	workloadPath, ownerPath := controlPath(lease), workspaceOwnerControlPath(lease)
	handshakes := func() int {
		server.mu.Lock()
		defer server.mu.Unlock()
		return len(server.users)
	}
	master := func(path string) int {
		t.Helper()
		output, err := sshControlOperation(ctx, path, "check")
		var pid int
		if err != nil {
			return 0
		}
		if _, err := fmt.Sscanf(output, "Master running (pid=%d)", &pid); err != nil {
			t.Fatalf("unexpected master check output %q", output)
		}
		return pid
	}
	invoke := func(owner string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSHTransportOwnerKeepsMastersOutsideGuardedTree$")
		cmd.Env = append(os.Environ(), sshTransportOwnerTestRole+"=guard", sshTransportOwnerEnv+"="+owner)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		var result struct {
			Error   string
			Adopted []string
		}
		if err != nil || json.Unmarshal(output, &result) != nil || result.Error != "" {
			t.Fatalf("guarded CLI failed: err=%v result=%q client=%s", err, output, stderr.String())
		}
		if owner == "" && len(result.Adopted) == 0 {
			t.Fatal("guard did not adopt CLI-created persistent masters; the fixture cannot detect late writers")
		}
		if owner != "" && len(result.Adopted) != 0 {
			t.Fatalf("guarded CLI left descendants with an external owner: %v", result.Adopted)
		}
	}
	startOwner := func() (string, func()) {
		t.Helper()
		owner := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSHTransportOwnerKeepsMastersOutsideGuardedTree$")
		owner.Env = append(os.Environ(), sshTransportOwnerTestRole+"=owner")
		input, err := owner.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		output, err := owner.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr strings.Builder
		owner.Stderr = &stderr
		if err := owner.Start(); err != nil {
			t.Fatal(err)
		}
		var endpoint string
		var stopped sync.Once
		stop := func() {
			t.Helper()
			stopped.Do(func() {
				_ = input.Close()
				if err := owner.Wait(); err != nil {
					t.Errorf("owner exit: %v: %s", err, stderr.String())
				}
				if endpoint != "" {
					if _, err := os.Stat(filepath.Dir(endpoint)); !os.IsNotExist(err) {
						t.Errorf("owner endpoint remained after exit: %v", err)
					}
				}
			})
		}
		t.Cleanup(stop)
		endpoint, err = bufio.NewReader(output).ReadString('\n')
		endpoint = strings.TrimSpace(endpoint)
		if err != nil {
			stop()
			t.Fatalf("owner readiness=%q err=%v stderr=%s", endpoint, err, stderr.String())
		}
		return endpoint, stop
	}

	// Hold authentication until both owners launch for the same missing socket.
	request, _ := sshTransportOwnerRequestFor(lease)
	raceCtx, cancelRace := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRace()
	results := make(chan error, 2)
	for range 2 {
		owner := &sshTransportOwner{launches: map[string]*sshTransportOwnerLaunch{}, stderr: io.Discard, leases: map[string]SSHTarget{},
			resolve: func(context.Context, string) (SSHTarget, error) { return lease, nil }}
		go func() { results <- owner.ensure(raceCtx, request) }()
	}
	var raceErr error
	for handshakes() < 2 && raceErr == nil {
		raceErr = sleepContext(raceCtx, 10*time.Millisecond)
	}
	close(server.release)
	for range 2 {
		raceErr = errors.Join(raceErr, <-results)
	}
	if raceErr != nil {
		t.Fatalf("competing owners did not both join the published master: %v", raceErr)
	}
	if master(workloadPath) == 0 {
		t.Fatal("racing owners did not leave a reusable master")
	}
	if err := closeSSHControlMaster(ctx, workloadPath); err != nil {
		t.Fatal(err)
	}

	// The established failure: OpenSSH daemonizes masters into the guarded tree.
	invoke("")
	if err := closeLeaseSSHControlMasters(ctx, filepath.Dir(lease.Key)); err != nil {
		t.Fatal(err)
	}

	endpoint, stop := startOwner()
	stop()
	invoke(endpoint)
	if master(workloadPath) != 0 || master(ownerPath) != 0 {
		t.Fatal("unavailable owner left persistent fallback masters")
	}
	endpoint, stop = startOwner()
	before := handshakes()
	invoke(endpoint)
	workload, control := master(workloadPath), master(ownerPath)
	// A file transfer, a command and owner control share two connections.
	if workload == 0 || control == 0 || workload == control || handshakes()-before != 2 {
		t.Fatalf("owner did not create separate workload and owner-control masters: workload=%d control=%d handshakes=%d", workload, control, handshakes()-before)
	}
	invoke(endpoint)
	if master(workloadPath) != workload || master(ownerPath) != control || handshakes()-before != 2 {
		t.Fatal("second invocation did not reuse both lease masters")
	}
	for _, pid := range []int{workload, control} {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	for master(workloadPath) != 0 || master(ownerPath) != 0 {
		if err := sleepContext(ctx, 10*time.Millisecond); err != nil {
			t.Fatal("killed lease masters remained reachable")
		}
	}
	invoke(endpoint)
	lostWorkload, lostControl := workload, control
	workload, control = master(workloadPath), master(ownerPath)
	if workload == 0 || control == 0 || workload == lostWorkload || control == lostControl || handshakes()-before != 4 {
		t.Fatalf("owner did not replace lost masters: workload=%d control=%d handshakes=%d", workload, control, handshakes()-before)
	}
	stop()

	// The owner lives for one parent invocation; masters keep their usual lifetime.
	if master(workloadPath) != workload || master(ownerPath) != control {
		t.Fatal("masters did not outlive the owner process")
	}
	if err := RemoveStoredTestboxConnectionArtifacts(sshTransportOwnerTestLease); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{workload, control} {
		if master(workloadPath) != 0 || master(ownerPath) != 0 || unix.Kill(pid, 0) == nil && !sshTransportOwnerTestZombie(pid) {
			t.Fatalf("lease cleanup left master %d running", pid)
		}
	}
}

// Credentials, trust and proxy commands come from the owner's own resolution;
// the request only selects a resolved route.
func TestSSHTransportOwnerAdmitsOnlyResolvedRoutes(t *testing.T) {
	isolateTestUserDirs(t)
	key, _, err := EnsureTestboxKey(sshTransportOwnerTestLease)
	if err != nil {
		t.Fatal(err)
	}
	target := SSHTarget{User: "crabbox", Host: "203.0.113.10", Port: "22", Key: key, TargetOS: targetWindows,
		SSHHostKey: testOpenSSHPublicKey("ssh-ed25519", testBytes(32, 41)), ProxyCommand: "provider-proxy %h %p"}
	if err := prepareLeaseSSHTrust(&target, sshTransportOwnerTestLease); err != nil {
		t.Fatal(err)
	}
	providerKey := SSHTarget{User: "crabbox", Host: target.Host, Port: "22", TargetOS: targetLinux,
		Key: filepath.Join(t.TempDir(), "provider_ed25519"), leaseID: sshTransportOwnerTestLease}
	for name, resolved := range map[string]SSHTarget{"lease route": target, "provider key": providerKey} {
		owner := &sshTransportOwner{leases: map[string]SSHTarget{}, resolve: func(context.Context, string) (SSHTarget, error) { return resolved, nil }}
		request, ok := sshTransportOwnerRequestFor(resolved)
		if !ok || request.LeaseID != sshTransportOwnerTestLease {
			t.Fatalf("%s: client would not ask the owner: %+v", name, request)
		}
		got, err := owner.target(t.Context(), request)
		if err != nil || sshControlPath(got) != sshControlPath(resolved) || got.ProxyCommand != resolved.ProxyCommand {
			t.Fatalf("%s: owner did not launch the resolved route: err=%v", name, err)
		}
		if sshControlLeaseDirectory(resolved) == "" {
			request.OwnerControl, request.ControlPath = true, workspaceOwnerControlPath(resolved)
			if _, err := owner.target(t.Context(), request); err == nil {
				t.Fatal("owner control accepted credentials outside the lease directory")
			}
			continue
		}
		personal := resolved
		personal.Key, personal.DisableHostKeyChecking = filepath.Join(t.TempDir(), "id_ed25519"), true
		refusals := map[string]sshTransportOwnerRequest{
			"other credentials": {LeaseID: request.LeaseID, Host: request.Host, Port: request.Port, ControlPath: sshControlPath(personal)},
			"other port":        {LeaseID: request.LeaseID, Host: request.Host, Port: "2222", ControlPath: request.ControlPath},
			"other host":        {LeaseID: request.LeaseID, Host: "203.0.113.11", Port: request.Port, ControlPath: request.ControlPath},
		}
		for refusal, request := range refusals {
			if _, err := owner.target(t.Context(), request); err == nil {
				t.Errorf("%s: owner accepted %s", name, refusal)
			}
		}
	}
	// A command that cannot reach the owner, or gets no answer, keeps its own connection.
	// Unix socket paths are short; the per-test temporary directory may not be.
	socketDir, err := os.MkdirTemp("/tmp", "cbx-owner-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	// A stopped owner still accepts through the listen backlog but never answers.
	silent, err := net.Listen("unix", filepath.Join(socketDir, "silent"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = silent.Close() })
	limit := sshTransportOwnerAnswerLimit
	sshTransportOwnerAnswerLimit = 200 * time.Millisecond
	t.Cleanup(func() { sshTransportOwnerAnswerLimit = limit })
	t.Cleanup(func() { sshTransportOwnerSkipped.Store(false) })
	for _, endpoint := range []string{filepath.Join(socketDir, "absent"), silent.Addr().String()} {
		sshTransportOwnerSkipped.Store(false)
		t.Setenv(sshTransportOwnerEnv, endpoint)
		if err := ensureOwnedSSHControlMaster(t.Context(), target); err != nil {
			t.Fatalf("owner without an answer failed the command: %v", err)
		}
	}
	// Once the owner has not answered, later commands do not wait for it again.
	ended, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := ensureOwnedSSHControlMaster(ended, target); err != nil {
		t.Fatalf("command waited for an owner that had already not answered: %v", err)
	}
	// A command whose own context ends while waiting reports that, not a fallback.
	sshTransportOwnerSkipped.Store(false)
	if err := ensureOwnedSSHControlMaster(ended, target); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command deadline while waiting for the owner returned %v", err)
	}
	// A configured static host is admitted at owner startup, never by lease lookup.
	t.Setenv("CRABBOX_SSH_KEY", filepath.Join(t.TempDir(), "id_ed25519"))
	admitted, err := newSSHTransportOwner(App{}, []string{"--provider=ssh", "--static-host=203.0.113.20", "--static-user=crabbox", "--static-port=22"}, io.Discard, io.Discard)
	if err != nil || admitted.static == nil {
		t.Fatalf("flag-selected static host was not admitted: %v", err)
	}
	static := *admitted.static
	applyResolvedLeaseConfig(&Config{}, Server{Provider: staticProvider, Labels: map[string]string{"lease": "static_fixture"}}, &static)
	request, ok := sshTransportOwnerRequestFor(static)
	if !ok || !request.Static {
		t.Fatalf("static host did not select static admission: %+v", request)
	}
	if _, err := admitted.target(t.Context(), request); err != nil {
		t.Fatalf("flag-selected static route was refused: %v", err)
	}
	owner := &sshTransportOwner{leases: map[string]SSHTarget{}}
	if _, err := owner.target(t.Context(), sshTransportOwnerRequest{Static: true, User: "crabbox", Host: "203.0.113.10", Port: "22"}); !errors.Is(err, errSSHTransportOwnerUnadmitted) {
		t.Fatalf("owner without an admitted static host returned %v", err)
	}
}

func sshTransportOwnerTestTarget(ctx context.Context) (SSHTarget, error) {
	owner, err := newSSHTransportOwner(App{}, nil, io.Discard, io.Discard)
	if err != nil {
		return SSHTarget{}, err
	}
	return owner.resolve(ctx, sshTransportOwnerTestLease)
}

func runSSHTransportOwnerTestRole(role string) {
	// Every test process installs fresh user directories; roles share the parent's.
	var dirs map[string]string
	if err := json.Unmarshal([]byte(os.Getenv(sshTransportOwnerTestDirs)), &dirs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for key, value := range dirs {
		_ = os.Setenv(key, value)
	}
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	switch role {
	case "owner":
		if err := (App{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}).Run(context.Background(), []string{"__ssh-transport-owner"}); err != nil {
			fail(err)
		}
	case "guard":
		var result struct {
			Error   string
			Adopted []string
		}
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			result.Error = err.Error()
		} else {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSSHTransportOwnerKeepsMastersOutsideGuardedTree$")
			cmd.Env = append(os.Environ(), sshTransportOwnerTestRole+"=client")
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			if err := cmd.Run(); err != nil {
				result.Error = err.Error()
			}
			// Anything still parented here after the CLI exits is a live
			// descendant the supervising parent would have to wait for.
			entries, _ := os.ReadDir("/proc")
			for _, entry := range entries {
				stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
				_, fields, ok := strings.Cut(string(stat), ") ")
				parts := strings.Fields(fields)
				if err == nil && ok && len(parts) > 1 && parts[0] != "Z" && parts[1] == strconv.Itoa(os.Getpid()) {
					comm, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
					result.Adopted = append(result.Adopted, entry.Name()+":"+strings.TrimSpace(string(comm)))
				}
			}
		}
		_ = json.NewEncoder(os.Stdout).Encode(result)
	case "client":
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		target, err := sshTransportOwnerTestTarget(ctx)
		if err != nil {
			fail(err)
		}
		run := func(target SSHTarget) {
			if output, err := sshCommandContext(ctx, target, sshArgsNoInput(target, "exit 0")...).CombinedOutput(); err != nil {
				fail(fmt.Errorf("%w: %s", err, output))
			}
		}
		// File transfers use a private config on the same lease socket.
		session, err := newSSHTransportSession(ctx, target, false)
		if err != nil {
			fail(err)
		}
		output, err := exec.CommandContext(ctx, directSSHExecutable(), append(session.commandPrefix(), session.host(), "exit 0")...).CombinedOutput()
		if err := errors.Join(err, session.Close()); err != nil {
			fail(fmt.Errorf("%w: %s", err, output))
		}
		run(target)
		owned, closeOwned, err := startWorkspaceOwnerControl(ctx, target)
		if err != nil {
			fail(err)
		}
		run(owned)
		if err := closeOwned(); err != nil {
			fail(err)
		}
	}
	os.Exit(0)
}

func sshTransportOwnerTestZombie(pid int) bool {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	_, fields, ok := strings.Cut(string(stat), ") ")
	return err == nil && ok && strings.HasPrefix(fields, "Z")
}

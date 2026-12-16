//go:build linux

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	sshTransportOwnerTestRole  = "CRABBOX_TEST_SSH_TRANSPORT_OWNER_ROLE"
	sshTransportOwnerTestDirs  = "CRABBOX_TEST_SSH_TRANSPORT_OWNER_DIRS"
	sshTransportOwnerTestHost  = "CRABBOX_TEST_SSH_TRANSPORT_OWNER_STATIC"
	sshTransportOwnerTestLease = "cbx_0a1b2c3d4e5f"
	sshTransportOwnerTestUser  = "synthetic-transport-owner"
)

// A supervising parent runs the owner beside a subreaper-guarded CLI. Lease
// masters must outlive the CLI for reuse without becoming late writers.
func TestSSHTransportOwnerKeepsLeaseMastersOutsideGuardedTree(t *testing.T) {
	if role := os.Getenv(sshTransportOwnerTestRole); role != "" {
		// Every test process installs fresh user directories; roles share the parent's lease state.
		var dirs map[string]string
		if err := json.Unmarshal([]byte(os.Getenv(sshTransportOwnerTestDirs)), &dirs); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		for key, value := range dirs {
			_ = os.Setenv(key, value)
		}
	}
	switch os.Getenv(sshTransportOwnerTestRole) {
	case "owner":
		args := append([]string{"__ssh-transport-owner"}, strings.Fields(os.Getenv("CRABBOX_TEST_SSH_TRANSPORT_OWNER_ARGS"))...)
		if err := (App{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}).Run(context.Background(), args); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "guard":
		runSSHTransportOwnerTestGuard()
	case "client":
		runSSHTransportOwnerTestClient()
	}
	isolateTestUserDirs(t)
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH is unavailable")
	}
	dirs := map[string]string{}
	for _, key := range []string{"HOME", "home", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "APPDATA", "LOCALAPPDATA"} {
		dirs[key] = os.Getenv(key)
	}
	encodedDirs, err := json.Marshal(dirs)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(sshTransportOwnerTestDirs, string(encodedDirs))
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	server := newForwardSSHServer(t, sshTransportOwnerTestUser)
	close(server.release)
	server.enableReadinessSessions(t, t.TempDir(), true)
	if _, _, err := EnsureTestboxKey(sshTransportOwnerTestLease); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveStoredTestboxConnectionArtifacts(sshTransportOwnerTestLease) })
	t.Setenv("CRABBOX_TEST_SSH_TRANSPORT_OWNER_PORT", strconv.Itoa(server.port()))
	t.Setenv("CRABBOX_TEST_SSH_TRANSPORT_OWNER_HOST_KEY", server.hostKey)
	target, err := sshTransportOwnerTestTarget()
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := exec.CommandContext(ctx, "ssh", append(append([]string{"-G"}, sshBaseArgs(target)...), target.User+"@"+target.Host)...).Output()
	workloadPath, ok := parseSSHTransportControlPath(string(resolved))
	if err != nil || !ok {
		t.Fatalf("resolve workload control path: %v", err)
	}
	ownerPath := workspaceOwnerControlPath(target)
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
	invoke := func(owner string, static bool) []string {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSHTransportOwnerKeepsLeaseMastersOutsideGuardedTree$")
		cmd.Env = append(os.Environ(), sshTransportOwnerTestRole+"=guard", sshTransportOwnerEnv+"="+owner, sshTransportOwnerTestHost+"="+strconv.FormatBool(static))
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
		t.Logf("guarded CLI owner=%q adopted=%v client=%s", owner, result.Adopted, stderr.String())
		return result.Adopted
	}

	// The guard must observe the established failure: OpenSSH daemonizes the
	// masters into the guarded tree when the CLI creates them itself.
	if adopted := invoke("", false); len(adopted) == 0 {
		t.Fatal("guard did not adopt CLI-created persistent masters; the fixture cannot detect late writers")
	}
	if err := closeLeaseSSHControlMasters(ctx, filepath.Dir(target.Key)); err != nil {
		t.Fatal(err)
	}
	if master(workloadPath) != 0 || master(ownerPath) != 0 {
		t.Fatal("unsupervised masters survived lease control cleanup")
	}

	// A configured static host uses the shared non-lease socket, which has no
	// lease cleanup. The owner admits it from the same trusted configuration.
	staticKey := filepath.Join(t.TempDir(), "id_ed25519")
	if output, err := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", staticKey).CombinedOutput(); err != nil {
		t.Fatalf("create static key: %v: %s", err, output)
	}
	t.Setenv("CRABBOX_STATIC_HOST", "127.0.0.1")
	t.Setenv("CRABBOX_STATIC_PORT", strconv.Itoa(server.port()))
	t.Setenv("CRABBOX_STATIC_USER", sshTransportOwnerTestUser)
	t.Setenv("CRABBOX_SSH_KEY", staticKey)
	staticTarget, err := sshTransportOwnerStaticTarget()
	if err != nil {
		t.Fatal(err)
	}
	resolved, err = exec.CommandContext(ctx, "ssh", append(append([]string{"-G"}, sshBaseArgs(staticTarget)...), staticTarget.User+"@"+staticTarget.Host)...).Output()
	staticPath, ok := parseSSHTransportControlPath(string(resolved))
	if err != nil || !ok || !strings.HasPrefix(staticPath, "/tmp/crabbox-ssh-") {
		t.Fatalf("resolve static control path %q: %v", staticPath, err)
	}
	t.Cleanup(func() { _, _ = sshControlOperation(context.Background(), staticPath, "exit") })
	if adopted := invoke("", true); len(adopted) == 0 || master(staticPath) == 0 {
		t.Fatal("guard did not adopt the CLI-created static master")
	}
	if err := closeSSHControlMaster(ctx, staticPath); err != nil {
		t.Fatal(err)
	}

	// The launching parent selects the static host with the CLI's own flags;
	// the owner's environment does not name it.
	owner := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSHTransportOwnerKeepsLeaseMastersOutsideGuardedTree$")
	owner.Env = append(childEnvironmentWithout(os.Environ(), "CRABBOX_STATIC_HOST", "CRABBOX_STATIC_PORT", "CRABBOX_STATIC_USER"), sshTransportOwnerTestRole+"=owner",
		"CRABBOX_TEST_SSH_TRANSPORT_OWNER_ARGS=--provider=ssh --static-host=127.0.0.1 --static-port="+strconv.Itoa(server.port())+" --static-user="+sshTransportOwnerTestUser)
	ownerInput, err := owner.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	ownerOutput, err := owner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var ownerStderr strings.Builder
	owner.Stderr = &ownerStderr
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ownerInput.Close()
		_ = owner.Wait()
	})
	endpoint, err := bufio.NewReader(ownerOutput).ReadString('\n')
	endpoint = strings.TrimSpace(endpoint)
	if err != nil || !filepath.IsAbs(endpoint) {
		t.Fatalf("owner readiness=%q err=%v stderr=%s", endpoint, err, ownerStderr.String())
	}

	before := handshakes()
	if adopted := invoke(endpoint, false); len(adopted) != 0 {
		t.Fatalf("guarded CLI left descendants with an external owner: %v", adopted)
	}
	workload, control := master(workloadPath), master(ownerPath)
	if workload == 0 || control == 0 || workload == control {
		t.Fatalf("owner did not create separate workload and owner-control masters: workload=%d control=%d owner=%s", workload, control, ownerStderr.String())
	}
	if got := handshakes() - before; got != 2 {
		t.Fatalf("first supervised invocation authenticated %d connections, want 2", got)
	}

	if adopted := invoke(endpoint, false); len(adopted) != 0 {
		t.Fatalf("reused invocation left descendants: %v", adopted)
	}
	if master(workloadPath) != workload || master(ownerPath) != control || handshakes()-before != 2 {
		t.Fatal("second invocation did not reuse both lease masters")
	}

	if err := syscall.Kill(workload, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	for master(workloadPath) != 0 {
		if err := sleepContext(ctx, 10*time.Millisecond); err != nil {
			t.Fatal("killed workload master remained reachable")
		}
	}
	if adopted := invoke(endpoint, false); len(adopted) != 0 {
		t.Fatalf("reconnecting invocation left descendants: %v", adopted)
	}
	replacement := master(workloadPath)
	if replacement == 0 || replacement == workload || master(ownerPath) != control || handshakes()-before != 3 {
		t.Fatalf("lost workload master was not replaced by the owner: old=%d new=%d handshakes=%d", workload, replacement, handshakes()-before)
	}
	if err := syscall.Kill(control, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	for master(ownerPath) != 0 {
		if err := sleepContext(ctx, 10*time.Millisecond); err != nil {
			t.Fatal("killed owner-control master remained reachable")
		}
	}
	if adopted := invoke(endpoint, false); len(adopted) != 0 {
		t.Fatalf("reconnecting invocation left descendants: %v", adopted)
	}
	lostControl := control
	control = master(ownerPath)
	if control == 0 || control == lostControl || master(workloadPath) != replacement || handshakes()-before != 4 {
		t.Fatalf("lost owner-control master was not replaced by the owner: old=%d new=%d handshakes=%d", lostControl, control, handshakes()-before)
	}

	first := handshakes()
	if adopted := invoke(endpoint, true); len(adopted) != 0 {
		t.Fatalf("static invocation left descendants: %v", adopted)
	}
	staticMaster := master(staticPath)
	second := handshakes()
	if adopted := invoke(endpoint, true); len(adopted) != 0 {
		t.Fatalf("reused static invocation left descendants: %v", adopted)
	}
	if staticMaster == 0 || master(staticPath) != staticMaster || handshakes()-second != second-first-1 {
		t.Fatalf("owner did not create and reuse the static master: pid=%d first=%d second=%d owner=%s", staticMaster, second-first, handshakes()-second, ownerStderr.String())
	}

	// The launcher lives only for the parent invocation; masters keep their lease lifetime.
	if err := ownerInput.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Wait(); err != nil {
		t.Fatalf("owner exit: %v: %s", err, ownerStderr.String())
	}
	if _, err := os.Stat(filepath.Dir(endpoint)); !os.IsNotExist(err) {
		t.Fatalf("owner endpoint remained after exit: %v", err)
	}
	if master(workloadPath) != replacement || master(ownerPath) != control || master(staticPath) != staticMaster {
		t.Fatal("masters did not outlive the owner process")
	}
	if err := RemoveStoredTestboxConnectionArtifacts(sshTransportOwnerTestLease); err != nil {
		t.Fatal(err)
	}
	if master(workloadPath) != 0 || master(ownerPath) != 0 {
		t.Fatal("lease cleanup left a reachable master")
	}
	for _, pid := range []int{replacement, control} {
		if unix.Kill(pid, 0) == nil && !sshTransportOwnerTestZombie(pid) {
			t.Fatalf("lease cleanup left master %d running", pid)
		}
	}
}

func TestSSHTransportOwnerRefusesCredentialsOutsideLease(t *testing.T) {
	isolateTestUserDirs(t)
	key, _, err := EnsureTestboxKey(sshTransportOwnerTestLease)
	if err != nil {
		t.Fatal(err)
	}
	leaseDir := filepath.Dir(key)
	personal := filepath.Join(t.TempDir(), "id_ed25519")
	for name, request := range map[string]sshTransportOwnerRequest{
		"personal key with lease trust": {Key: personal, KnownHostsFile: filepath.Join(leaseDir, "known_hosts")},
		"lease key with outside trust":  {Key: key, KnownHostsFile: filepath.Join(t.TempDir(), "known_hosts")},
		"outside certificate":           {Key: key, CertificateFile: personal + "-cert.pub"},
	} {
		request.User, request.Host, request.Port = "fixture", "127.0.0.1", "22"
		if _, err := request.target(nil); err == nil {
			t.Errorf("%s: owner accepted credentials outside the lease", name)
		}
	}
	if _, err := (sshTransportOwnerRequest{User: "fixture", Host: "127.0.0.1", Port: "22", Key: key}).target(nil); err != nil {
		t.Fatalf("lease credentials were refused: %v", err)
	}
	static := SSHTarget{User: "fixture", Host: "127.0.0.1", Port: "22", Key: personal}
	for name, request := range map[string]sshTransportOwnerRequest{
		"unadmitted host":   {Host: "127.0.0.2"},
		"other credentials": {ControlPath: sshControlPath(SSHTarget{User: "fixture", Key: key})},
	} {
		request.Static, request.User, request.Port = true, "fixture", "22"
		if request.Host == "" {
			request.Host = "127.0.0.1"
		}
		if _, err := request.target(&static); err == nil {
			t.Errorf("%s: owner accepted a static request outside its admitted target", name)
		}
	}
}

func sshTransportOwnerStaticTarget() (SSHTarget, error) {
	cfg, err := loadConfigWithOverrides("", staticProvider)
	if err != nil {
		return SSHTarget{}, err
	}
	_, target, _, err := staticLease(cfg)
	return target, err
}

func sshTransportOwnerTestTarget() (SSHTarget, error) {
	key, err := TestboxKeyPath(sshTransportOwnerTestLease)
	if err != nil {
		return SSHTarget{}, err
	}
	target := SSHTarget{User: sshTransportOwnerTestUser, Host: "127.0.0.1", Port: os.Getenv("CRABBOX_TEST_SSH_TRANSPORT_OWNER_PORT"),
		Key: key, SSHHostKey: os.Getenv("CRABBOX_TEST_SSH_TRANSPORT_OWNER_HOST_KEY"), TargetOS: targetLinux}
	return target, prepareLeaseSSHTrust(&target, sshTransportOwnerTestLease)
}

func runSSHTransportOwnerTestGuard() {
	var result struct {
		Error   string
		Adopted []string
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		result.Error = err.Error()
	} else {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSSHTransportOwnerKeepsLeaseMastersOutsideGuardedTree$")
		cmd.Env = append(os.Environ(), sshTransportOwnerTestRole+"=client")
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			result.Error = err.Error()
		}
		// Anything still parented here after the CLI exits is a live descendant
		// the supervising parent would have to wait for.
		entries, _ := os.ReadDir("/proc")
		for _, entry := range entries {
			if _, err := strconv.Atoi(entry.Name()); err != nil {
				continue
			}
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
	os.Exit(0)
}

func runSSHTransportOwnerTestClient() {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	target, err := sshTransportOwnerTestTarget()
	if os.Getenv(sshTransportOwnerTestHost) == "true" {
		target, err = sshTransportOwnerStaticTarget()
	}
	if err != nil {
		fail(err)
	}
	run := func(target SSHTarget) {
		if output, err := sshCommandContext(ctx, target, sshArgsNoInput(target, "exit 0")...).CombinedOutput(); err != nil {
			fail(fmt.Errorf("%w: %s", err, output))
		}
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
	os.Exit(0)
}

func sshTransportOwnerTestZombie(pid int) bool {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	_, fields, ok := strings.Cut(string(stat), ") ")
	return err == nil && ok && strings.HasPrefix(fields, "Z")
}

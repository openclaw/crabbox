package boxcraft

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
	"golang.org/x/crypto/ssh"
)

const (
	templateID = "11111111-1111-4111-8111-111111111111"
	otherID    = "22222222-2222-4222-8222-222222222222"
	qemuPath   = "/usr/bin/qemu-system-x86_64"
)

type fakeMachine struct {
	machine
	state     string
	encrypted bool
}

type fakeBoxCraft struct {
	t        *testing.T
	mu       sync.Mutex
	library  string
	machines []*fakeMachine
	kept     []keptFolder
	calls    []string
	next     int
	kvm      string
	qemuErr  string
	before   map[string]func() error
	after    map[string]func() error
	keepDisk bool
	booting  int
}

func (f *fakeBoxCraft) Run(ctx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Name == qemuPath {
		input, err := io.ReadAll(req.Stdin)
		if err != nil || string(input) != "quit\n" {
			f.t.Errorf("QEMU probe input=%q err=%v, want a monitor quit", input, err)
		}
		if f.qemuErr != "" {
			return core.LocalCommandResult{ExitCode: 1, Stderr: f.qemuErr}, errors.New("exit status 1")
		}
		return core.LocalCommandResult{}, nil
	}
	if req.Name != "boxcraft-cli" {
		return core.LocalCommandResult{ExitCode: 127}, fmt.Errorf("exec: %q: executable file not found in $PATH", req.Name)
	}
	if len(req.Args) < 3 || req.Args[0] != "--library" || req.Args[1] != f.library {
		f.t.Errorf("command does not name the configured library: %q", req.Args)
	}
	if err := ctx.Err(); err != nil {
		return core.LocalCommandResult{ExitCode: -1}, err
	}
	args := req.Args[2:]
	f.calls = append(f.calls, strings.Join(args, " "))
	fail := func(err error) (core.LocalCommandResult, error) {
		return core.LocalCommandResult{ExitCode: 1, Stderr: "boxcraft-cli: " + err.Error()}, errors.New("exit status 1")
	}
	if hook := f.before[args[0]]; hook != nil {
		if err := hook(); err != nil {
			return fail(err)
		}
	}
	reply, err := f.dispatch(args)
	if hook := f.after[args[0]]; hook != nil && err == nil {
		err = hook()
	}
	if err != nil {
		return fail(err)
	}
	data, err := json.Marshal(reply)
	return core.LocalCommandResult{Stdout: string(data)}, err
}

func (f *fakeBoxCraft) dispatch(args []string) (any, error) {
	switch args[0] {
	case "host":
		return map[string]any{
			"backend": "KVM", "status": map[string]any{"state": f.kvm, "reason": "no access to /dev/kvm"},
			"qemu": map[string]any{"path": qemuPath, "version": "11.1.3"},
		}, nil
	case "list":
		machines := []machine{}
		for _, m := range f.machines {
			machines = append(machines, m.machine)
		}
		return machines, nil
	case "kept-disks":
		if len(args) == 1 {
			return map[string]any{"kept_disks": append([]keptFolder{}, f.kept...)}, nil
		}
		if len(args) != 4 || args[1] != "--delete" || args[3] != "--confirm" {
			return nil, fmt.Errorf("bad kept-disks command %q", args)
		}
		f.kept = slices.DeleteFunc(f.kept, func(folder keptFolder) bool { return folder.ID == args[2] })
		return map[string]any{}, nil
	}
	m := f.find(args[1])
	if m == nil {
		return nil, fmt.Errorf("Unknown machine %s", args[1])
	}
	switch args[0] {
	case "clone":
		if m.state != "off" || m.encrypted || len(m.DataDisks) != 0 {
			return nil, errors.New("this source cannot be cloned")
		}
		f.next++
		clone := &fakeMachine{state: "off", machine: machine{
			ID: fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", f.next), Disk: m.Disk,
			Config: machineConfig{Name: args[2], Network: m.Config.Network},
		}}
		f.machines = append(f.machines, clone)
		return clone.machine, nil
	case "edit":
		if m.state == "running" {
			return nil, errors.New("This machine is running. Power it off first.")
		}
		m.Config.Network = args[3]
		return m.machine, nil
	case "forward":
		rule := strings.Split(args[3], ":")
		host, _ := strconv.Atoi(rule[1])
		guest, _ := strconv.Atoi(rule[2])
		m.Forwards = []forward{{Protocol: rule[0], HostPort: host, GuestPort: guest}}
		return map[string]any{"id": m.ID, "forwards": m.Forwards}, nil
	case "start":
		m.state = "running"
	case "disk-encryption":
		return map[string]any{"id": m.ID, "encrypted": m.encrypted}, nil
	case "status":
		return map[string]any{"id": m.ID, "state": m.state}, nil
	case "guest-exec":
		if m.state != "running" {
			return nil, errors.New("machine is not running")
		}
		if strings.Contains(args[len(args)-1], "is-system-running") {
			state := "running"
			if f.booting > 0 {
				f.booting--
				state = "starting"
			}
			return map[string]any{"exit_code": 0, "stdout": state + "\n"}, nil
		}
		if f.booting > 0 {
			f.t.Error("guest identity changed before the guest finished booting")
		}
		return map[string]any{"exit_code": 0, "stdout": hostKey(f.t) + "\n" + fmt.Sprintf("%032x", f.next) + "\n", "stderr": ""}, nil
	case "power":
		if !slices.Equal(args[2:], []string{"off", "--confirm"}) {
			return nil, fmt.Errorf("bad power command %q", args)
		}
		if m.state != "running" {
			return nil, errors.New("Machine is not running")
		}
		m.state = "off"
	case "suspend":
		m.state = "off"
	case "remove":
		if m.state == "interrupted" {
			return nil, errors.New("A QEMU may still run this disk: qemu.pid is in its folder.")
		}
		if m.state != "off" || !slices.Equal(args[2:], []string{"--delete-files", "--confirm"}) {
			return nil, fmt.Errorf("bad remove command %q in state %s", args, m.state)
		}
		f.machines = slices.DeleteFunc(f.machines, func(candidate *fakeMachine) bool { return candidate == m })
		if f.keepDisk {
			f.kept = append(f.kept, keptFolder{ID: m.ID, Name: &m.Config.Name})
		}
	default:
		return nil, fmt.Errorf("unexpected command %q", args)
	}
	return map[string]any{}, nil
}

func (f *fakeBoxCraft) find(id string) *fakeMachine {
	for _, m := range f.machines {
		if m.ID == id {
			return m
		}
	}
	return nil
}

func (f *fakeBoxCraft) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			count++
		}
	}
	return count
}

func hostKey(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

type fixture struct {
	*backend
	fake  *fakeBoxCraft
	clock *fakeClock
	repo  core.Repo
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	testutil.IsolateUserDirs(t)
	dir := t.TempDir()
	library, key := filepath.Join(dir, "library.json"), filepath.Join(dir, "key")
	for _, path := range []string{library, key} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prepared := func(id, name string) *fakeMachine {
		return &fakeMachine{state: "off", machine: machine{ID: id, Config: machineConfig{Name: name, Network: "disconnected"}, Disk: &machineDisk{Architecture: "x86_64"}}}
	}
	fake := &fakeBoxCraft{
		t: t, library: library, kvm: "available",
		machines: []*fakeMachine{prepared(templateID, "template"), prepared(otherID, "someone else's machine")},
		before:   map[string]func() error{}, after: map[string]func() error{},
	}
	previous := waitForSSHReady
	waitForSSHReady = func(_ context.Context, target *core.SSHTarget, _ io.Writer, _ string, _ time.Duration) error {
		if target.Host != "127.0.0.1" || target.SSHHostKey == "" || target.FallbackPorts == nil || len(target.FallbackPorts) != 0 || target.DisableHostKeyChecking {
			t.Errorf("SSH attempted without a pinned loopback target: %+v", target)
		}
		return nil
	}
	t.Cleanup(func() { waitForSSHReady = previous })
	cfg := core.BaseConfig()
	cfg.Provider = providerName
	cfg.BoxCraft.Library, cfg.BoxCraft.Template, cfg.BoxCraft.SSHKey = library, templateID, key
	if err := (Provider{}).ApplyConfigDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Now().UTC().Truncate(time.Second)}
	configured, err := (Provider{}).Configure(cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard, Clock: clock, Exec: fake})
	if err != nil {
		t.Fatal(err)
	}
	b := configured.(*backend)
	b.hostOS, b.hostArch = "linux", "amd64"
	return fixture{backend: b, fake: fake, clock: clock, repo: core.Repo{Root: t.TempDir()}}
}

func (f fixture) acquire(t *testing.T, slug string, keep bool) core.LeaseTarget {
	t.Helper()
	lease, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo, RequestedSlug: slug, Keep: keep})
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func (f fixture) stop(t *testing.T, id string) error {
	t.Helper()
	lease, err := f.Resolve(t.Context(), core.ResolveRequest{ID: id, ReleaseOnly: true})
	if err != nil {
		return err
	}
	return f.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: lease})
}

func (f fixture) libraryMachines(t *testing.T) []machine {
	t.Helper()
	machines, err := f.machines(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return machines
}

func (f fixture) onlyRecord(t *testing.T) record {
	t.Helper()
	records, err := f.records()
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%+v err=%v, want exactly one", records, err)
	}
	return records[0]
}

func (f fixture) requireUntouched(t *testing.T) {
	t.Helper()
	for _, id := range []string{templateID, otherID} {
		m := f.fake.find(id)
		if m == nil || m.state != "off" || m.Config.Network != "disconnected" || len(m.Forwards) != 0 {
			t.Fatalf("machine %s was changed: %+v", id, m)
		}
	}
}

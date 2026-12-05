package utm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"golang.org/x/crypto/ssh"
)

type macOSFixture struct {
	base    *controlFixture
	actions []string
	address string
}

func (f *macOSFixture) Run(ctx context.Context, req core.LocalCommandRequest) (core.LocalCommandResult, error) {
	if req.Name == "/usr/bin/osascript" && len(req.Args) == 1 && req.Args[0] == "-" {
		data, _ := io.ReadAll(req.Stdin)
		script := string(data)
		if strings.Contains(script, "query ip targetVM") {
			f.actions = append(f.actions, "query-ip")
			return core.LocalCommandResult{Stdout: f.address}, nil
		}
		req.Stdin = strings.NewReader(script)
	}
	return f.base.Run(ctx, req)
}
func setupMacOS(t *testing.T) (*backend, *macOSFixture) {
	t.Helper()
	b, base := setup(t)
	b.cfg.UTM.Template = ""
	b.cfg.UTM.Acquisition = "ipsw"
	b.cfg.TargetOS = core.TargetMacOS
	b.cfg.UTM.SSHKey = ""
	f := &macOSFixture{base: base, address: "192.168.64.9"}
	b.rt.Exec = f
	ready := waitForSSHReady
	waitForSSHReady = func(ctx context.Context, target *core.SSHTarget, _ io.Writer, _ string, _ time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target.TargetOS != core.TargetMacOS || target.Host != f.address || target.Port != "22" || target.SSHHostKey == "" || !target.AuthoritativeKnownHosts || target.DisableHostKeyChecking || !strings.Contains(target.ReadyCheck, "sw_vers") || !strings.Contains(target.ReadyCheck, "ifconfig") || target.PrepareConnection == nil {
			return errors.New("missing pinned Darwin identity/trust")
		}
		return target.PrepareConnection(ctx)
	}
	t.Cleanup(func() { waitForSSHReady = ready })
	return b, f
}

// Model a pre-existing version-2 journal; production no longer creates macOS guests or keys.
func seedMacOS(t *testing.T, b *backend, f *macOSFixture) (core.LeaseTarget, error) {
	t.Helper()
	r := record{Version: 2, Acquisition: "ipsw", Backend: "apple", TargetOS: core.TargetMacOS,
		LeaseID: core.NewLeaseID(), Slug: "fixture-macos", AppPath: b.cfg.UTM.AppPath, OwnedName: "crabbox-utm-fixture", Token: "fixture",
		VMID: "aaaaaaaa-aaaa-4aaa-8aaa-000000000099", Architecture: "aarch64", MAC: "02:00:00:00:00:99", Port: 22, User: "fixture", WorkRoot: "/tmp/crabbox", State: "ready", Keep: true, Created: time.Now().UTC(), GeneratedKey: true, ImageVersion: "27.0.1", ImageBuild: "26A434", Address: f.address, Configured: true, InstallComplete: true, FirstBootSubmitted: true, AccountComplete: true, SSHReady: true}
	r.ImagePath = filepath.Join(t.TempDir(), "source.ipsw")
	if err := os.WriteFile(r.ImagePath, []byte("immutable fixture image"), 0600); err != nil {
		return core.LeaseTarget{}, err
	}
	path := f.base.bundlePath(r.VMID)
	r.BundlePath = filepath.Dir(path)
	if err := os.MkdirAll(r.BundlePath, 0700); err != nil {
		return core.LeaseTarget{}, err
	}
	v := vm{ID: r.VMID, Name: r.OwnedName, Backend: "apple", Status: "started", Configuration: configuration{Notes: r.marker(), Networks: []network{{Mode: "shared", Address: r.MAC}}}}
	f.base.vms = append(f.base.vms, v)
	doc := map[string]any{"Backend": "Apple", "Information": bundleInformation{UUID: r.VMID, Name: v.Name, Notes: r.marker()}, "System": map[string]any{"Architecture": "aarch64", "Boot": map[string]any{"OperatingSystem": "macOS"}}, "Network": []bundleNetwork{{Mode: "Shared", MacAddress: r.MAC}}}
	data, err := json.Marshal(doc)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		return core.LeaseTarget{}, err
	}
	dir, err := stateDir()
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return core.LeaseTarget{}, err
	}
	r.BundlePath, err = filepath.EvalSymlinks(r.BundlePath)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	public, err := b.generateMacOSKey(&r)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	r.SSHHostKey = public
	r.Labels = core.DirectLeaseLabels(b.cfg, r.LeaseID, r.Slug, "utm", "", true, r.Created)
	if err = saveRecord(r); err != nil {
		return core.LeaseTarget{}, err
	}
	lease := b.target(r, f.base.vms)
	claim, err := b.claimTarget(lease, r.Slug, "", false, core.LeaseClaim{}, false)
	if err != nil {
		return lease, err
	}
	core.SetServerLeaseClaimSnapshot(&lease.Server, claim, true)
	return lease, nil
}
func (b *backend) generateMacOSKey(r *record) (string, error) {
	dir, err := macOSKeyDir(*r)
	if err != nil {
		return "", err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	r.SSHKey = filepath.Join(dir, "id_ed25519")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, "crabbox-utm")
	if err != nil {
		return "", err
	}
	public, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	keyText := string(ssh.MarshalAuthorizedKey(public))
	for _, entry := range []struct {
		name string
		data []byte
	}{{"id_ed25519", pem.EncodeToMemory(block)}, {"id_ed25519.pub", []byte(keyText)}} {
		f, err := os.OpenFile(filepath.Join(dir, entry.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		_, writeErr := f.Write(entry.data)
		syncErr := f.Sync()
		closeErr := f.Close()
		for _, err := range []error{writeErr, syncErr, closeErr} {
			if err != nil {
				return "", err
			}
		}
	}
	if err = syncDir(dir); err != nil {
		return "", err
	}
	return strings.TrimSpace(keyText), nil
}

func TestMacOSConfigureDefersInputChecksForRetainedOperations(t *testing.T) {
	cfg := core.BaseConfig()
	cfg.UTM.Acquisition = "ipsw"
	cfg.TargetOS = core.TargetMacOS
	core.MarkTargetExplicit(&cfg)
	configured, err := (Provider{}).Configure(cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatal("retained configuration rejected")
	}
	b := configured.(*backend)
	if b.cfg.TargetOS != core.TargetMacOS || b.cfg.UTM.WorkRoot != "/tmp/crabbox" {
		t.Fatal("incorrect macOS platform defaults")
	}
	if _, err = b.Acquire(t.Context(), core.AcquireRequest{}); err == nil {
		t.Fatal("fresh macOS acquisition accepted")
	}
	cfg.UTM.Acquisition = "other"
	if _, err = (Provider{}).Configure(cfg, core.Runtime{}); err == nil {
		t.Fatal("unknown acquisition mode accepted")
	}
	cfg.UTM.Acquisition = "ipsw"
	cfg.TargetOS = core.TargetLinux
	if _, err = (Provider{}).Configure(cfg, core.Runtime{}); err == nil {
		t.Fatal("explicit Linux target admitted for IPSW")
	}
}
func TestMacOSDefaultsRespectExplicitPlatformAndWorkRoot(t *testing.T) {
	cfg := core.BaseConfig()
	cfg.UTM.Acquisition = "ipsw"
	cfg.UTM.WorkRoot = "/Users/fixture/work"
	if err := (Provider{}).ApplyConfigDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.TargetOS != core.TargetMacOS || cfg.WorkRoot != "/Users/fixture/work" {
		t.Fatal("macOS mode defaults did not route target/work root")
	}
	cfg.TargetOS = core.TargetLinux
	core.MarkTargetExplicit(&cfg)
	(Provider{}).ApplyConfigDefaults(&cfg)
	if cfg.TargetOS != core.TargetLinux {
		t.Fatal("explicit platform overwritten")
	}
}
func TestMacOSJournalModeAndPhaseValidationPreservesLegacy(t *testing.T) {
	b, f := setupMacOS(t)
	lease, err := seedMacOS(t, b, f)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := b.lookup(lease.LeaseID)
	for _, change := range []func(*record){func(r *record) { r.SourceID = sourceUUID }, func(r *record) { r.Backend = "qemu" }, func(r *record) { r.Port = 2222 }, func(r *record) { r.InstallComplete = false }, func(r *record) { r.FirstBootSubmitted = false }, func(r *record) { r.SSHHostKey = "" }} {
		broken := r
		change(&broken)
		if broken.validate() == nil {
			t.Fatal("invalid mode/phase journal accepted")
		}
	}
	legacy := record{Version: 1, LeaseID: "fixture-legacy", AppPath: "/Applications/UTM.app", SourceID: sourceUUID, OwnedName: "crabbox-utm-fixture", Token: "fixture", Port: 2222}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var restored record
	if err = json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if err = restored.validate(); err != nil || restored.isMacOS() {
		t.Fatal("legacy template journal rejected")
	}
}

func TestMacOSClaimFencedExecRefreshesOnlyLocalTarget(t *testing.T) {
	b, f := setupMacOS(t)
	lease, err := seedMacOS(t, b, f)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.lookup(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	path, err := recordPath(r.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.address = "192.168.64.11"
	target, err := b.macOSExecLeaseTarget(context.Background(), r, f.base.vms)
	if err != nil {
		t.Fatal(err)
	}
	if target.SSH.Host != f.address || target.SSH.SSHHostKey != r.SSHHostKey || target.LeaseID != r.LeaseID {
		t.Fatal("exec lost refreshed guest identity")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(original) {
		t.Fatal("claim-fenced exec rewrote ownership journal")
	}
	f.address = ""
	if _, err = b.macOSExecLeaseTarget(context.Background(), r, f.base.vms); err == nil {
		t.Fatal("exec reused stale address after ARP discovery failed")
	}
	f.address = "192.168.64.11"
	f.base.vms[len(f.base.vms)-1].Configuration.Notes = "changed"
	if _, err = b.macOSExecLeaseTarget(context.Background(), r, f.base.vms); err == nil {
		t.Fatal("exec accepted changed guest ownership")
	}
}

// The removed acquisition path must not reach host tooling, allocate state, or
// invoke OnAcquired, even with a completely configured runner.
func TestMacOSAcquisitionDeferredBeforeEffects(t *testing.T) {
	b, f := setupMacOS(t)
	called := false
	_, err := b.Acquire(t.Context(), core.AcquireRequest{OnAcquired: func(core.LeaseTarget) error { called = true; return nil }})
	if err == nil || !strings.Contains(err.Error(), "https://github.com/openclaw/crabbox/issues/2891") {
		t.Fatalf("missing deferred acquisition error: %v", err)
	}
	if called || len(f.actions) != 0 || len(f.base.actions) != 0 {
		t.Fatal("deferred acquisition caused host effects")
	}
	if records, err := b.records(); err != nil || len(records) != 0 {
		t.Fatalf("deferred acquisition allocated state: %v", err)
	}
	if _, err = b.Doctor(t.Context(), core.DoctorRequest{ProbeSSH: true}); err == nil || !strings.Contains(err.Error(), "operator-verified host keys") {
		t.Fatalf("doctor did not fail early: %v", err)
	}
	if len(f.actions) != 0 || len(f.base.actions) != 0 {
		t.Fatal("unsupported doctor ran host tooling")
	}
}

func TestMacOSRetainedHostKeyMismatchPreventsAuthentication(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH unavailable")
	}
	b, f := setupMacOS(t)
	lease, err := seedMacOS(t, b, f)
	if err != nil {
		t.Fatal(err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var authenticated atomic.Int32
	config := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			authenticated.Add(1)
			return nil, errors.New("unexpected password")
		},
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			authenticated.Add(1)
			return nil, errors.New("unexpected key authentication")
		},
	}
	config.AddHostKey(signer)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _, _, err = ssh.NewServerConn(conn, config)
		done <- err
	}()
	target := lease.SSH
	target.Host = "127.0.0.1"
	target.Port = strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = core.RunSSHOutput(ctx, target, "true")
	if err == nil {
		t.Fatal("impersonating host was accepted")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("SSH handshake did not terminate")
	}
	if authenticated.Load() != 0 {
		t.Fatalf("impersonating server received %d authentication attempts", authenticated.Load())
	}
	r, err := b.lookup(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if r.SSHHostKey != lease.SSH.SSHHostKey {
		t.Fatal("host mismatch rewrote trust")
	}
}

func TestMacOSRetainedReuseAndRemovalPreserveSource(t *testing.T) {
	b, f := setupMacOS(t)
	lease, err := seedMacOS(t, b, f)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.lookup(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(r.ImagePath)
	if err != nil {
		t.Fatal(err)
	}
	f.address = "192.168.64.10"
	retained, err := b.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID})
	if err != nil {
		t.Fatal(err)
	}
	if retained.SSH.Host != f.address || retained.SSH.SSHHostKey != r.SSHHostKey || retained.SSH.Key != r.SSHKey {
		t.Fatal("retained endpoint identity changed")
	}
	for _, action := range f.actions {
		if action != "query-ip" {
			t.Fatalf("retained access replayed %s", action)
		}
	}
	if err = b.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: retained}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(r.SSHKey); !os.IsNotExist(err) {
		t.Fatal("generated key remains")
	}
	if _, ok := findVM(f.base.vms, r.VMID); ok {
		t.Fatal("owned VM remains")
	}
	current, err := os.ReadFile(r.ImagePath)
	if err != nil || string(current) != string(original) {
		t.Fatal("operator image changed")
	}
	if records, err := b.records(); err != nil || len(records) != 0 {
		t.Fatal("released journal remains")
	}
}

func TestMacOSRetainedConnectionRejectsMissingOrMalformedPin(t *testing.T) {
	b, f := setupMacOS(t)
	lease, err := seedMacOS(t, b, f)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.lookup(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, pin := range []string{"", "not-a-host-key"} {
		r.SSHHostKey = pin
		target := b.target(r, f.base.vms).SSH
		if target.PrepareConnection == nil {
			t.Fatal("missing preparation fence")
		}
		if err = target.PrepareConnection(t.Context()); err == nil {
			t.Fatalf("invalid pin %q accepted", pin)
		}
	}
}

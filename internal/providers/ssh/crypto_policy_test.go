package ssh

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestStaticSSHLoginPolicyValidatesOfflineRoute(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	cfg := core.BaseConfig()
	cfg.Provider, cfg.TargetOS, cfg.WindowsMode = "ssh", core.TargetLinux, "normal"
	cfg.Static.ID, cfg.Static.Host, cfg.Static.User, cfg.Static.Port = "static_policy_test", "127.0.0.1", "alice", "2222"
	cfg.SSHKey = filepath.Join(dir, "identity")
	knownHosts := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(knownHosts, []byte("# existing owner-managed trust\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := NewStaticSSHLeaseBackend(Provider{}.Spec(), cfg, core.Runtime{Stderr: io.Discard}).(*staticLeaseBackend)
	request := core.ResolveRequest{ID: cfg.Static.ID, SSHKEXPolicy: core.SSHKEXHybridRequired}
	if err := backend.ValidateSSHLoginPolicy(context.Background(), request, request.SSHKEXPolicy); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := core.ReadLeaseClaimWithPresence(cfg.Static.ID); err != nil || exists {
		t.Fatalf("validation created claim: exists=%v err=%v", exists, err)
	}
	if err := os.Remove(knownHosts); err != nil {
		t.Fatal(err)
	}
	var policyErr *core.SSHKEXPolicyError
	if err := backend.ValidateSSHLoginPolicy(context.Background(), request, request.SSHKEXPolicy); !errors.As(err, &policyErr) {
		t.Fatalf("missing trust admitted: %v", err)
	}
	if err := backend.ValidateSSHLoginPolicy(context.Background(), request, core.SSHKEXProviderDefault); err != nil {
		t.Fatalf("legacy route changed: %v", err)
	}
	backend.Cfg.Static.StartCommand = []string{"never-execute"}
	if err := backend.ValidateSSHLoginPolicy(context.Background(), request, request.SSHKEXPolicy); !errors.As(err, &policyErr) {
		t.Fatalf("power hook admitted: %v", err)
	}
}

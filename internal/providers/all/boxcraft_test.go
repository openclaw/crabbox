package all

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

func TestBoxCraftDiscoveryAndConfigPrecedence(t *testing.T) {
	testutil.IsolateUserDirs(t)
	t.Chdir(t.TempDir())
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(config, []byte("provider: boxcraft\nboxcraft:\n  library: /srv/boxcraft/library.json\n  template: 11111111-1111-4111-8111-111111111111\n  user: from-file\n  sshKey: /srv/boxcraft/key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRABBOX_CONFIG", config)
	t.Setenv("CRABBOX_BOXCRAFT_USER", "from-environment")
	cfg, err := core.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BoxCraft.User != "from-environment" || cfg.BoxCraft.Library != "/srv/boxcraft/library.json" || cfg.Architecture != core.ArchitectureAMD64 || cfg.TargetOS != core.TargetLinux {
		t.Fatalf("config=%+v target=%s arch=%s", cfg.BoxCraft, cfg.TargetOS, cfg.Architecture)
	}
	provider := mustProvider(t, "boxcraft")
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	values := provider.RegisterFlags(flags, cfg)
	if err := flags.Parse([]string{"--boxcraft-user=from-flag"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.ApplyFlags(&cfg, flags, values); err != nil {
		t.Fatal(err)
	}
	if cfg.BoxCraft.User != "from-flag" || cfg.BoxCraft.SSHKey != "/srv/boxcraft/key" {
		t.Fatalf("flags replaced the wrong fields: %+v", cfg.BoxCraft)
	}
	var out bytes.Buffer
	if err := (core.App{Stdout: &out, Stderr: io.Discard}).Run(t.Context(), []string{"providers", "describe", "boxcraft", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("describe output is not JSON: %s", out.String())
	}
	architecture := provider.(core.ProviderArchitectureCapability)
	if !architecture.SupportsArchitecture(cfg, core.ArchitectureAMD64) || architecture.SupportsArchitecture(cfg, core.ArchitectureARM64) {
		t.Fatal("BoxCraft must admit amd64 only")
	}
}

func TestBoxCraftKeySelectionIgnoresRepositoryConfig(t *testing.T) {
	const refusal = "repository configuration cannot choose the BoxCraft SSH key"
	for name, test := range map[string]struct {
		user, repository, environment string
		refused                       bool
	}{
		"repository shared key":                         {repository: "ssh:\n  key: repo-key\n", refused: true},
		"repository shared key over the user's":         {user: "ssh:\n  key: /srv/user-key\n", repository: "ssh:\n  key: repo-key\n", refused: true},
		"user shared key":                               {user: "ssh:\n  key: /srv/user-key\n"},
		"dedicated key beats the repository's":          {user: "boxcraft:\n  library: /srv/library.json\n  sshKey: /srv/dedicated\n", repository: "ssh:\n  key: repo-key\n"},
		"environment shared key beats the repository's": {repository: "ssh:\n  key: repo-key\n", environment: "/srv/env-key"},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			t.Setenv("CRABBOX_BOXCRAFT_LIBRARY", "/srv/library.json")
			t.Setenv("CRABBOX_SSH_KEY", test.environment)
			t.Chdir(t.TempDir())
			configDir, err := os.UserConfigDir()
			if err != nil {
				t.Fatal(err)
			}
			userConfig := filepath.Join(configDir, "crabbox", "config.yaml")
			if err := os.MkdirAll(filepath.Dir(userConfig), 0o700); err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string]string{userConfig: "provider: boxcraft\n" + test.user, "crabbox.yaml": test.repository, "repo-key": "key"} {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := core.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			backend, err := mustProvider(t, "boxcraft").Configure(cfg, core.Runtime{Stdout: io.Discard, Stderr: io.Discard})
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.(core.SSHLeaseBackend).Acquire(t.Context(), core.AcquireRequest{})
			if err == nil || strings.Contains(err.Error(), refusal) != test.refused {
				t.Fatalf("acquire err=%v, want repository refusal=%t", err, test.refused)
			}
		})
	}
}

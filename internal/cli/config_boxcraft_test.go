package cli

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestBoxCraftHostInputsRequireTrustedFile(t *testing.T) {
	cfg := baseConfig()
	var trusted, repository fileConfig
	if err := yaml.Unmarshal([]byte(`boxcraft:
  cliPath: /opt/boxcraft/boxcraft-cli
  library: /host/boxcraft/library.json
  template: 11111111-1111-4111-8111-111111111111
  user: prepared
  sshKey: /host/prepared-key
`), &trusted); err != nil {
		t.Fatal(err)
	}
	if err := applyFileConfigWithTrust(&cfg, trusted, true); err != nil {
		t.Fatal(err)
	}
	want := BoxCraftConfig{
		CLIPath: "/opt/boxcraft/boxcraft-cli", Library: "/host/boxcraft/library.json", Template: "11111111-1111-4111-8111-111111111111",
		User: "prepared", SSHKey: "/host/prepared-key", WorkRoot: "/tmp/crabbox", StartupTimeout: 5 * time.Minute,
	}
	if cfg.BoxCraft != want {
		t.Fatalf("trusted config = %+v, want %+v", cfg.BoxCraft, want)
	}
	if err := yaml.Unmarshal([]byte(`boxcraft:
  cliPath: ./evil
  library: /repo/library.json
  template: 22222222-2222-4222-8222-222222222222
  user: other
  sshKey: /repo/other-key
  workRoot: /tmp/project
  startupTimeout: 2m
`), &repository); err != nil {
		t.Fatal(err)
	}
	if err := applyFileConfigWithTrust(&cfg, repository, false); err != nil {
		t.Fatal(err)
	}
	want.WorkRoot = "/tmp/project"
	want.StartupTimeout = 2 * time.Minute
	if cfg.BoxCraft != want {
		t.Fatalf("repository changed host-owned inputs: got %+v, want %+v", cfg.BoxCraft, want)
	}
}

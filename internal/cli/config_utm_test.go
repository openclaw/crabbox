package cli

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestUTMHostLifecycleConfigRequiresTrustedFile(t *testing.T) {
	cfg := baseConfig()
	var trusted, repository fileConfig
	if err := yaml.Unmarshal([]byte(`utm:
  appPath: /Applications/UTM.app
  storageRoot: /host/guests
  template: 11111111-1111-4111-8111-111111111111
  ipsw: /host/image.ipsw
  user: prepared
  sshKey: /host/prepared-key
`), &trusted); err != nil {
		t.Fatal(err)
	}
	if err := applyFileConfigWithTrust(&cfg, trusted, true); err != nil {
		t.Fatal(err)
	}
	want := cfg.UTM
	if err := yaml.Unmarshal([]byte(`utm:
  appPath: /repo/Other.app
  storageRoot: /repo/guests
  template: 22222222-2222-4222-8222-222222222222
  ipsw: /repo/image.ipsw
  user: other
  sshKey: /repo/other-key
  acquisition: ipsw
  workRoot: /tmp/project
  startupTimeout: 2m
  installTimeout: 20m
`), &repository); err != nil {
		t.Fatal(err)
	}
	if err := applyFileConfigWithTrust(&cfg, repository, false); err != nil {
		t.Fatal(err)
	}
	want.Acquisition = "ipsw"
	want.WorkRoot = "/tmp/project"
	want.StartupTimeout = 2 * time.Minute
	want.InstallTimeout = 20 * time.Minute
	if cfg.UTM != want {
		t.Fatalf("repository changed host-owned inputs: got %+v, want %+v", cfg.UTM, want)
	}
}

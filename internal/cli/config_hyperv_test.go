package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestHyperVNestedVirtualizationConfigPrecedence(t *testing.T) {
	cfg := baseConfig()
	if cfg.HyperV.NestedVirtualization {
		t.Fatal("nested virtualization must be off by default")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("hyperv:\n  nestedVirtualization: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := readFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyFileConfig(&cfg, file); err != nil || !cfg.HyperV.NestedVirtualization {
		t.Fatalf("YAML opt-in: value=%t err=%v", cfg.HyperV.NestedVirtualization, err)
	}
	t.Setenv("CRABBOX_HYPERV_NESTED_VIRTUALIZATION", "false")
	if err := applyEnv(&cfg); err != nil || cfg.HyperV.NestedVirtualization {
		t.Fatalf("env false override: value=%t err=%v", cfg.HyperV.NestedVirtualization, err)
	}
	for _, want := range []bool{true, false} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		flags := RegisterHyperVConfigFlags(fs, cfg.HyperV)
		if err := fs.Set("hyperv-nested-virtualization", fmt.Sprint(want)); err != nil {
			t.Fatal(err)
		}
		if _, err := flags.Apply(&cfg.HyperV, fs); err != nil || cfg.HyperV.NestedVirtualization != want {
			t.Fatalf("flag override: value=%t want=%t err=%v", cfg.HyperV.NestedVirtualization, want, err)
		}
	}
}

func TestApplyFileHyperVConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := `hyperv:
  image: D:\images\win11.vhdx
  user: Administrator
  workRoot: D:\crabbox-work
  cpus: 6
  memory: 4096
  switch: Lab Switch
  storage: E:\crabbox-hyperv
  guestPassword: file-secret
  initPassword: true
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := readFileConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseConfig()
	if err := applyFileConfig(&cfg, file); err != nil {
		t.Fatal(err)
	}
	if cfg.HyperV.Image != `D:\images\win11.vhdx` || cfg.HyperV.User != "Administrator" ||
		cfg.HyperV.WorkRoot != `D:\crabbox-work` || cfg.HyperV.CPUs != 6 || cfg.HyperV.Memory != 4096 ||
		cfg.HyperV.Switch != "Lab Switch" || cfg.HyperV.Storage != `E:\crabbox-hyperv` || cfg.HyperV.GuestPassword != "file-secret" {
		t.Fatalf("hyperv=%#v", cfg.HyperV)
	}
	if !cfg.HyperV.InitPassword {
		t.Fatal("hyperv.initPassword: true not applied from config file")
	}
}

// initPassword is a *bool in the file config so an absent key must leave the
// existing value alone while an explicit false must still win.
func TestApplyFileHyperVInitPasswordTriState(t *testing.T) {
	cfg := baseConfig()
	cfg.HyperV.InitPassword = true
	if err := applyFileConfig(&cfg, fileConfig{HyperV: &fileHyperVConfig{User: "keep"}}); err != nil {
		t.Fatal(err)
	}
	if !cfg.HyperV.InitPassword {
		t.Fatal("absent initPassword key must not reset the configured value")
	}
	explicitFalse := false
	if err := applyFileConfig(&cfg, fileConfig{HyperV: &fileHyperVConfig{InitPassword: &explicitFalse}}); err != nil {
		t.Fatal(err)
	}
	if cfg.HyperV.InitPassword {
		t.Fatal("explicit initPassword: false not applied")
	}
}

func TestHyperVEnvConfig(t *testing.T) {
	t.Setenv("CRABBOX_HYPERV_IMAGE", `E:\img\base.vhdx`)
	t.Setenv("CRABBOX_HYPERV_USER", "EnvUser")
	t.Setenv("CRABBOX_HYPERV_WORK_ROOT", `E:\work`)
	t.Setenv("CRABBOX_HYPERV_CPUS", "8")
	t.Setenv("CRABBOX_HYPERV_MEMORY", "2048")
	t.Setenv("CRABBOX_HYPERV_SWITCH", "Env Switch")
	t.Setenv("CRABBOX_HYPERV_STORAGE", `E:\env-hyperv`)
	t.Setenv("CRABBOX_HYPERV_GUEST_PASSWORD", "env-secret")
	t.Setenv("CRABBOX_HYPERV_INIT_PASSWORD", "true")
	cfg := baseConfig()
	if err := applyEnv(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.HyperV.Image != `E:\img\base.vhdx` || cfg.HyperV.User != "EnvUser" ||
		cfg.HyperV.WorkRoot != `E:\work` || cfg.HyperV.CPUs != 8 || cfg.HyperV.Memory != 2048 ||
		cfg.HyperV.Switch != "Env Switch" || cfg.HyperV.Storage != `E:\env-hyperv` || cfg.HyperV.GuestPassword != "env-secret" {
		t.Fatalf("hyperv=%#v", cfg.HyperV)
	}
	if !cfg.HyperV.InitPassword {
		t.Fatal("CRABBOX_HYPERV_INIT_PASSWORD=true not applied")
	}
}

// Lease disks and VM configuration are host-side writes, so only trusted
// sources may move them; repository config keeps its existing reach.
func TestRepositoryConfigCannotRedirectHyperVStorage(t *testing.T) {
	cfg := baseConfig()
	cfg.HyperV.Storage = `E:\trusted-hyperv`
	if err := applyFileConfigWithTrust(&cfg, fileConfig{HyperV: &fileHyperVConfig{
		Image:   `D:\repo\template.vhdx`,
		Storage: `C:\Windows\Temp\repo-hyperv`,
	}}, false); err != nil {
		t.Fatal(err)
	}
	if cfg.HyperV.Image != `D:\repo\template.vhdx` {
		t.Fatalf("repository image=%q, want repository override", cfg.HyperV.Image)
	}
	if cfg.HyperV.Storage != `E:\trusted-hyperv` {
		t.Fatalf("repository config redirected Hyper-V storage to %q", cfg.HyperV.Storage)
	}
}

func TestHyperVEnvInitPasswordFalseOverridesTrue(t *testing.T) {
	t.Setenv("CRABBOX_HYPERV_INIT_PASSWORD", "false")
	cfg := baseConfig()
	cfg.HyperV.InitPassword = true
	if err := applyEnv(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.HyperV.InitPassword {
		t.Fatal("CRABBOX_HYPERV_INIT_PASSWORD=false must override a configured true")
	}
}

func TestLoadConfigAppliesHyperVWindowsDefaults(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("provider: hyperv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRABBOX_CONFIG", path)
	t.Setenv("CRABBOX_PROVIDER", "")
	t.Setenv("CRABBOX_TARGET", "")
	t.Setenv("CRABBOX_TARGET_OS", "")
	t.Setenv("CRABBOX_WINDOWS_MODE", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TargetOS != targetWindows || cfg.WindowsMode != windowsModeNormal {
		t.Fatalf("target=%q windowsMode=%q, want windows/normal", cfg.TargetOS, cfg.WindowsMode)
	}
	if cfg.SSHUser != cfg.HyperV.User || cfg.SSHPort != "22" || cfg.WorkRoot != cfg.HyperV.WorkRoot {
		t.Fatalf("Hyper-V SSH defaults not applied: user=%q port=%q root=%q", cfg.SSHUser, cfg.SSHPort, cfg.WorkRoot)
	}
}

func TestLoadConfigPreservesExplicitHyperVTargetForCLIOverride(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("provider: hyperv\ntarget: linux\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRABBOX_CONFIG", path)
	t.Setenv("CRABBOX_PROVIDER", "")
	t.Setenv("CRABBOX_TARGET", "")
	t.Setenv("CRABBOX_TARGET_OS", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TargetOS != targetLinux || !IsTargetExplicit(&cfg) {
		t.Fatalf("explicit target was rewritten: target=%q explicit=%v", cfg.TargetOS, IsTargetExplicit(&cfg))
	}
}

func TestHyperVSizingSourceDecoding(t *testing.T) {
	for _, value := range []int{-2, 0, 3} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			clearConfigEnv(t)
			cfg := baseConfig()
			cfg.HyperV.CPUs, cfg.HyperV.Memory = 7, 7168
			if err := applyFileConfig(&cfg, fileConfig{HyperV: &fileHyperVConfig{CPUs: value, Memory: value}}); err != nil {
				t.Fatal(err)
			}
			wantCPU, wantMemory := 7, 7168
			if value > 0 {
				wantCPU, wantMemory = value, value
			}
			if cfg.HyperV.CPUs != wantCPU || cfg.HyperV.Memory != wantMemory {
				t.Fatal("file positive-only application changed")
			}
			t.Setenv("CRABBOX_HYPERV_CPUS", fmt.Sprint(value))
			t.Setenv("CRABBOX_HYPERV_MEMORY", fmt.Sprint(value))
			if err := applyEnv(&cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.HyperV.CPUs != value || cfg.HyperV.Memory != value {
				t.Fatal("environment signed values were not retained")
			}
			t.Setenv("CRABBOX_HYPERV_CPUS", "invalid")
			t.Setenv("CRABBOX_HYPERV_MEMORY", "invalid")
			if err := applyEnv(&cfg); err != nil {
				t.Fatal(err)
			}
			if cfg.HyperV.CPUs != value || cfg.HyperV.Memory != value {
				t.Fatal("malformed environment did not preserve prior values")
			}
		})
	}
}

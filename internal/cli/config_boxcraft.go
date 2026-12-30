package cli

import "time"

//go:generate go run ../../scripts/configgen -source config_boxcraft.go -output config_boxcraft_generated.go -type BoxCraftConfig -provider boxcraft

// BoxCraftConfig selects a prepared Linux VM template that BoxCraft clones on the local KVM host.
type BoxCraftConfig struct {
	CLIPath        string        `config:"cliPath" env:"CRABBOX_BOXCRAFT_CLI" flag:"boxcraft-cli" sources:"user,env,flag" help:"boxcraft-cli executable" default:"boxcraft-cli" fileIgnoreEmpty:"true" fileStorage:"value"`
	Library        string        `config:"library" env:"CRABBOX_BOXCRAFT_LIBRARY" flag:"boxcraft-library" sources:"user,env,flag" help:"absolute BoxCraft library file holding the template and lease clones" fileIgnoreEmpty:"true" fileStorage:"value"`
	Template       string        `config:"template" env:"CRABBOX_BOXCRAFT_TEMPLATE" flag:"boxcraft-template" sources:"user,env,flag" help:"powered-off Linux template UUID" fileIgnoreEmpty:"true" fileStorage:"value"`
	User           string        `config:"user" env:"CRABBOX_BOXCRAFT_USER" flag:"boxcraft-user" sources:"user,env,flag" help:"prepared guest SSH user" default:"crabbox" fileIgnoreEmpty:"true" fileStorage:"value"`
	SSHKey         string        `config:"sshKey" env:"CRABBOX_BOXCRAFT_SSH_KEY" flag:"boxcraft-ssh-key" sources:"user,env,flag" help:"private SSH key already authorized in the template" fileIgnoreEmpty:"true" fileStorage:"value"`
	WorkRoot       string        `config:"workRoot" env:"CRABBOX_BOXCRAFT_WORK_ROOT" flag:"boxcraft-work-root" sources:"user,repo,env,flag" help:"writable guest work root" default:"/tmp/crabbox" fileIgnoreEmpty:"true" fileStorage:"value"`
	StartupTimeout time.Duration `config:"startupTimeout" env:"CRABBOX_BOXCRAFT_STARTUP_TIMEOUT" flag:"boxcraft-startup-timeout" sources:"user,repo,env,flag" help:"bounded guest agent and authenticated SSH readiness timeout" default:"5m" duration:"positive-overlay" fileStorage:"value" flagDuration:"raw-positive"`
}

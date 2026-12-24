package cli

import "strings"

//go:generate go run ../../scripts/configgen -source config_platinum.go -output config_platinum_generated.go -type PlatinumConfig -provider platinum

type PlatinumConfig struct {
	BaseURL  string `config:"baseUrl" env:"CRABBOX_PLATINUM_BASE_URL" envAlias:"PLATINUM_BASE_URL" flag:"platinum-base-url" sources:"user,env,flag" help:"Trusted Platinum API base URL" default:"https://api.platinum.dev" fileIgnoreEmpty:"true" fileStorage:"value"`
	Template string `config:"template" env:"CRABBOX_PLATINUM_TEMPLATE" flag:"platinum-template" sources:"user,repo,env,flag" help:"Platinum template name or id" default:"pt-base"`
	Region   string `config:"region" env:"CRABBOX_PLATINUM_REGION" flag:"platinum-region" sources:"user,repo,env,flag" help:"Platinum region (empty = template or API default)"`
	CPU      int    `config:"cpu" env:"CRABBOX_PLATINUM_CPU" flag:"platinum-cpu" sources:"user,repo,env,flag" help:"Platinum vCPUs per sandbox (0 = template default)" nonnegative:"true"`
	RAMMB    int    `config:"ramMb" env:"CRABBOX_PLATINUM_RAM_MB" flag:"platinum-ram-mb" sources:"user,repo,env,flag" help:"Platinum memory per sandbox in MB (0 = template default)" nonnegative:"true"`
	DiskGB   int    `config:"diskGb" env:"CRABBOX_PLATINUM_DISK_GB" flag:"platinum-disk-gb" sources:"user,repo,env,flag" help:"Platinum disk per sandbox in GB (0 = template default)" nonnegative:"true"`
	Workdir  string `config:"workdir" env:"CRABBOX_PLATINUM_WORKDIR" flag:"platinum-workdir" sources:"user,repo,env,flag" help:"Absolute working directory inside the sandbox" default:"/workspace/crabbox"`
	// EnvironmentError keeps a CRABBOX_PLATINUM_* parse failure for the Platinum provider's validation, so it
	// cannot fail commands for other providers.
	EnvironmentError error `sources:"runtime"`
}

func applyPlatinumFileConfig(cfg *Config, file *filePlatinumConfig, trusted bool, source configInputSource) error {
	if file == nil {
		return nil
	}
	snapshot := *file
	if strings.TrimSpace(snapshot.BaseURL) == "" {
		snapshot.BaseURL = ""
	}
	applied, err := cfg.Platinum.applyFile(&snapshot, trusted)
	recordConfigInput(cfg, "platinum", source, applied.InputAccepted)
	return err
}

func applyPlatinumEnvironmentConfig(cfg *Config) error {
	applied, err := cfg.Platinum.applyEnv()
	recordConfigInput(cfg, "platinum", configInputEnvironment, applied.InputAccepted)
	cfg.Platinum.EnvironmentError = err
	return nil
}

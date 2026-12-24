package cli

import (
	"errors"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:generate go run ../../scripts/configgen -source config_platinum.go -output config_platinum_generated.go -type PlatinumConfig -provider platinum

type PlatinumConfig struct {
	BaseURL  string `config:"baseUrl" env:"CRABBOX_PLATINUM_BASE_URL" envAlias:"PLATINUM_BASE_URL" flag:"platinum-base-url" sources:"user,env,flag" help:"Trusted Platinum API base URL" default:"https://api.platinum.dev" fileIgnoreEmpty:"true" fileStorage:"value"`
	Template string `config:"template" env:"CRABBOX_PLATINUM_TEMPLATE" flag:"platinum-template" sources:"user,repo,env,flag" help:"Platinum template name or id" default:"pt-base"`
	Region   string `config:"region" env:"CRABBOX_PLATINUM_REGION" flag:"platinum-region" sources:"user,repo,env,flag" help:"Platinum region (empty = template or API default)"`
	CPU      int    `config:"cpu" env:"CRABBOX_PLATINUM_CPU" flag:"platinum-cpu" sources:"user,repo,env,flag" help:"Platinum vCPUs per sandbox (0 = template default)" nonnegative:"true"`
	RAMMB    int    `config:"ramMb" env:"CRABBOX_PLATINUM_RAM_MB" flag:"platinum-ram-mb" sources:"user,repo,env,flag" help:"Platinum memory per sandbox in MB (0 = template default)" nonnegative:"true"`
	DiskGB   int    `config:"diskGb" env:"CRABBOX_PLATINUM_DISK_GB" flag:"platinum-disk-gb" sources:"user,repo,env,flag" help:"Platinum disk per sandbox in GB (0 = template default)" nonnegative:"true"`
	Workdir  string `config:"workdir" env:"CRABBOX_PLATINUM_WORKDIR" flag:"platinum-workdir" sources:"user,repo,env,flag" help:"Absolute working directory inside the sandbox" default:"/workspace/crabbox"`
	// InputError keeps the first invalid platinum: config value or CRABBOX_PLATINUM_* variable for the Platinum
	// provider's validation, so it cannot fail commands for other providers.
	InputError error `sources:"runtime"`
}

// platinumFileSection decodes the platinum: section on its own: a malformed value there must not stop the rest of
// the file from loading. The raw section is kept so a rewritten user config preserves it unchanged.
type platinumFileSection struct {
	filePlatinumConfig
	raw       *yaml.Node
	decodeErr error
}

func (s *platinumFileSection) UnmarshalYAML(node *yaml.Node) error {
	s.raw = node
	if err := node.Decode(&s.filePlatinumConfig); err != nil {
		s.decodeErr = platinumFileDecodeError(node, err)
	}
	return nil
}

func (s platinumFileSection) MarshalYAML() (any, error) {
	if s.decodeErr != nil && s.raw != nil {
		return selfContainedYAMLNode(s.raw), nil
	}
	return s.filePlatinumConfig, nil
}

// selfContainedYAMLNode copies a subtree so it can be written without the rest of its document. Each node is copied
// once, in emission order; a node reached again (through an alias, a target shared with another alias, or a cycle)
// is written as an alias to its first copy, which gets a fresh anchor. Targets outside the subtree are copied in
// where they are first reached. The copy is linear in size, keeps the original sharing and cycles, puts every
// anchor before its aliases, and cannot fail to serialize or to parse back.
func selfContainedYAMLNode(root *yaml.Node) *yaml.Node {
	visits := map[*yaml.Node]int{}
	var count func(*yaml.Node)
	count = func(node *yaml.Node) {
		node = yamlAliasTarget(node)
		if node == nil {
			return
		}
		if visits[node]++; visits[node] > 1 {
			return
		}
		for _, child := range node.Content {
			count(child)
		}
	}
	count(root)
	anchors := map[*yaml.Node]*yaml.Node{}
	var emit func(*yaml.Node) *yaml.Node
	emit = func(node *yaml.Node) *yaml.Node {
		node = yamlAliasTarget(node)
		if node == nil {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
		}
		if copied, ok := anchors[node]; ok {
			return &yaml.Node{Kind: yaml.AliasNode, Value: copied.Anchor, Alias: copied}
		}
		copied := *node
		copied.Anchor, copied.Alias, copied.Content = "", nil, nil
		if visits[node] > 1 {
			copied.Anchor = "pt" + strconv.Itoa(len(anchors)+1)
			anchors[node] = &copied
		}
		for _, child := range node.Content {
			copied.Content = append(copied.Content, emit(child))
		}
		return &copied
	}
	return emit(root)
}

func yamlAliasTarget(node *yaml.Node) *yaml.Node {
	for hops := 0; node != nil && node.Kind == yaml.AliasNode; hops++ {
		if hops > 64 {
			return nil
		}
		node = node.Alias
	}
	return node
}

func platinumFileDecodeError(node *yaml.Node, err error) error {
	detail := err.Error()
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) && len(typeErr.Errors) > 0 {
		detail = strings.Join(typeErr.Errors, "; ")
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			var probe filePlatinumConfig
			pair := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: node.Content[i : i+2]}
			if pair.Decode(&probe) != nil {
				return Exit(2, "parse config: platinum.%s: %s", node.Content[i].Value, detail)
			}
		}
	}
	return Exit(2, "parse config: platinum: %s", detail)
}

func deferPlatinumInputError(cfg *Config, err error) {
	if err != nil && cfg.Platinum.InputError == nil {
		cfg.Platinum.InputError = err
	}
}

func applyPlatinumFileConfig(cfg *Config, file *platinumFileSection, trusted bool, source configInputSource) error {
	if file == nil {
		return nil
	}
	if file.decodeErr != nil {
		deferPlatinumInputError(cfg, file.decodeErr)
		return nil
	}
	snapshot := file.filePlatinumConfig
	if strings.TrimSpace(snapshot.BaseURL) == "" {
		snapshot.BaseURL = ""
	}
	applied, err := cfg.Platinum.applyFile(&snapshot, trusted)
	recordConfigInput(cfg, "platinum", source, applied.InputAccepted)
	deferPlatinumInputError(cfg, err)
	return nil
}

func applyPlatinumEnvironmentConfig(cfg *Config) error {
	applied, err := cfg.Platinum.applyEnv()
	recordConfigInput(cfg, "platinum", configInputEnvironment, applied.InputAccepted)
	deferPlatinumInputError(cfg, err)
	return nil
}

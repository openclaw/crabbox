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
// the file from loading. The raw section is kept so a rewritten user config preserves it.
type platinumFileSection struct {
	filePlatinumConfig
	raw       *yaml.Node
	decodeErr error
	// aliased marks a platinum: value that is itself an alias, so none of its content is lexically in the section.
	aliased bool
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
		if s.aliased {
			return unresolvedYAMLAlias(), nil
		}
		return selfContainedYAMLNode(s.raw), nil
	}
	return s.filePlatinumConfig, nil
}

// notePlatinumSectionAlias records whether the document's platinum: value is an alias. The decoder hands
// UnmarshalYAML the alias target, which lies elsewhere in the file, so only the document shows this.
func notePlatinumSectionAlias(file *fileConfig, data []byte) {
	if file.Platinum == nil || file.Platinum.decodeErr == nil {
		return
	}
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 {
		file.Platinum.aliased = true
		return
	}
	root := yamlAliasTarget(doc.Content[0])
	if root == nil || root.Kind != yaml.MappingNode {
		file.Platinum.aliased = true
		return
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "platinum" {
			file.Platinum.aliased = root.Content[i+1].Kind == yaml.AliasNode
		}
	}
}

// selfContainedYAMLNode copies an invalid platinum: subtree so it can be written without the rest of its document,
// and never copies anything from outside the subtree: other sections can hold credentials that a rewrite replaces.
// Each node of the subtree is copied once, in emission order; a node reached again (through an alias to it, a
// target shared by two aliases, or a cycle) is written as an alias to its first copy, which gets a fresh anchor.
// An alias to a node outside the subtree is written as an empty sequence, which carries no data and keeps the
// section invalid: it cannot decode into any Platinum field, as a key it cannot decode into a field name, and as a
// merge value it is written as [[]], which is not a mergeable map. The copy cannot fail to serialize or to parse back.
func selfContainedYAMLNode(root *yaml.Node) *yaml.Node {
	inside := map[*yaml.Node]bool{}
	var mark func(*yaml.Node)
	mark = func(node *yaml.Node) {
		if node == nil || inside[node] {
			return
		}
		inside[node] = true
		if node.Kind == yaml.AliasNode {
			return
		}
		for _, child := range node.Content {
			mark(child)
		}
	}
	mark(root)
	target := func(node *yaml.Node) *yaml.Node {
		if resolved := yamlAliasTarget(node); resolved != nil && inside[resolved] {
			return resolved
		}
		return nil
	}
	visits := map[*yaml.Node]int{}
	var count func(*yaml.Node)
	count = func(node *yaml.Node) {
		node = target(node)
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
		node = target(node)
		if node == nil {
			return unresolvedYAMLAlias()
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
		for i, child := range node.Content {
			if node.Kind == yaml.MappingNode && i%2 == 1 && target(child) == nil {
				if key := target(node.Content[i-1]); key != nil && key.Kind == yaml.ScalarNode && (key.Tag == "!!merge" || key.Value == "<<") {
					merge := unresolvedYAMLAlias()
					merge.Content = []*yaml.Node{unresolvedYAMLAlias()}
					copied.Content = append(copied.Content, merge)
					continue
				}
			}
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

func unresolvedYAMLAlias() *yaml.Node {
	return &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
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

package cli

import (
	"errors"
	"fmt"
	"io"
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

// platinumFileSection decodes the platinum: section on its own: an invalid value there must not stop the rest of
// the file from loading. A rewritten user config keeps the section only when it decoded and passed the value checks,
// and it is the document's literal top-level platinum: mapping with every alias inside it. Anything else (an
// invalid section, or one inherited through a YAML merge, an aliased key or an alias to another node) is omitted,
// so a rewrite can never copy content from elsewhere in the file, such as a broker token it is replacing.
type platinumFileSection struct {
	filePlatinumConfig
	line, column int
	decodeErr    error
	literal      bool
}

func (s *platinumFileSection) UnmarshalYAML(node *yaml.Node) error {
	s.line, s.column = node.Line, node.Column
	if err := node.Decode(&s.filePlatinumConfig); err != nil {
		s.decodeErr = platinumFileDecodeError(node, err)
		return nil
	}
	var check PlatinumConfig
	snapshot := platinumFileSnapshot(s.filePlatinumConfig)
	if _, err := check.applyFile(&snapshot, true); err != nil {
		s.decodeErr = err
	}
	return nil
}

// IsZero makes yaml omitempty drop the section from a rewritten config unless it is literal and valid.
func (s *platinumFileSection) IsZero() bool {
	return s == nil || s.decodeErr != nil || !s.literal
}

func (s platinumFileSection) MarshalYAML() (any, error) {
	return s.filePlatinumConfig, nil
}

// notePlatinumSectionOrigin marks the section literal when the document has a top-level platinum: key whose value
// is the mapping the decoder read (same position) and every alias in it points inside it. The decoder resolves
// merges and aliases before UnmarshalYAML runs, so only the document shows where the section came from.
func notePlatinumSectionOrigin(file *fileConfig, data []byte) {
	if file.Platinum == nil {
		return
	}
	file.Platinum.literal = false
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return
	}
	root := doc.Content[0]
	var section *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if key := root.Content[i]; key.Kind == yaml.ScalarNode && key.Tag != "!!merge" && key.Value == "platinum" {
			section = root.Content[i+1]
		}
	}
	if section == nil || section.Kind != yaml.MappingNode || section.Line != file.Platinum.line || section.Column != file.Platinum.column {
		return
	}
	inside := map[*yaml.Node]bool{}
	var mark func(*yaml.Node)
	mark = func(node *yaml.Node) {
		if inside[node] {
			return
		}
		inside[node] = true
		for _, child := range node.Content {
			mark(child)
		}
	}
	mark(section)
	for node := range inside {
		if node.Kind == yaml.AliasNode && !inside[node.Alias] {
			return
		}
	}
	file.Platinum.literal = true
}

// warnUnwrittenPlatinumSection tells the operator that a rewrite dropped the platinum: section.
func warnUnwrittenPlatinumSection(w io.Writer, file fileConfig) {
	if w == nil || file.Platinum == nil || !file.Platinum.IsZero() {
		return
	}
	if file.Platinum.decodeErr != nil {
		fmt.Fprintf(w, "warning: platinum: section was invalid (%v) and was not written; set it again\n", file.Platinum.decodeErr)
		return
	}
	fmt.Fprintln(w, "warning: platinum: section came through a YAML merge or alias rather than a literal platinum: mapping and was not written; set it again")
}

func platinumFileSnapshot(file filePlatinumConfig) filePlatinumConfig {
	if strings.TrimSpace(file.BaseURL) == "" {
		file.BaseURL = ""
	}
	return file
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
	snapshot := platinumFileSnapshot(file.filePlatinumConfig)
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

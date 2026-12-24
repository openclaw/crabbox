package cli

import (
	"fmt"
	"io"
	"reflect"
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
	if node.Decode(&s.filePlatinumConfig) != nil {
		s.decodeErr = platinumFileDecodeError(node)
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

// platinumFileDecodeError describes an undecodable platinum: section from the YAML structure alone: the setting
// name (only a known one), the expected type, the kind of node found and its line. It never includes a scalar or
// the decoder's message, which quote the offending value; that value can alias a credential elsewhere in the file.
func platinumFileDecodeError(node *yaml.Node) error {
	if target := yamlNodeTarget(node); target == nil || target.Kind != yaml.MappingNode {
		return Exit(2, "parse config: platinum: expected a mapping of Platinum settings, found %s (line %d); write it as a mapping, for example platinum: {template: pt-base}", yamlKindDescription(node), node.Line)
	}
	fields := platinumFieldTypes()
	content := yamlNodeTarget(node).Content
	for i := 0; i+1 < len(content); i += 2 {
		key, value := content[i], content[i+1]
		var probe filePlatinumConfig
		pair := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{key, value}}
		if pair.Decode(&probe) == nil {
			continue
		}
		if name := yamlNodeTarget(key); name != nil && name.Kind == yaml.ScalarNode {
			if expected, ok := fields[name.Value]; ok {
				return Exit(2, "parse config: platinum.%s: expected %s, found %s (line %d); set platinum.%s to %s", name.Value, expected, yamlKindDescription(value), value.Line, name.Value, expected)
			}
			if name.ShortTag() == "!!merge" {
				return Exit(2, "parse config: platinum: the merge at line %d does not resolve to Platinum settings; write the settings in the section instead", key.Line)
			}
		}
		return Exit(2, "parse config: platinum: the key at line %d is not a Platinum setting; remove it", key.Line)
	}
	return Exit(2, "parse config: platinum: the section at line %d cannot be read (for example, a repeated key); rewrite it", node.Line)
}

// platinumFieldTypes maps each platinum: setting name to the type it accepts, from PlatinumConfig's tags.
func platinumFieldTypes() map[string]string {
	fields := map[string]string{}
	typ := reflect.TypeFor[PlatinumConfig]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		name := field.Tag.Get("config")
		if name == "" {
			continue
		}
		switch {
		case field.Type.Kind() == reflect.Int && field.Tag.Get("nonnegative") == "true":
			fields[name] = "a non-negative integer"
		case field.Type.Kind() == reflect.Int:
			fields[name] = "an integer"
		default:
			fields[name] = "a string"
		}
	}
	return fields
}

func yamlNodeTarget(node *yaml.Node) *yaml.Node {
	for hops := 0; node != nil && node.Kind == yaml.AliasNode; hops++ {
		if hops > 64 {
			return nil
		}
		node = node.Alias
	}
	return node
}

// yamlKindDescription names a node's kind and resolved type, never its value.
func yamlKindDescription(node *yaml.Node) string {
	target := yamlNodeTarget(node)
	if target == nil {
		return "an unresolvable alias"
	}
	switch target.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a sequence"
	case yaml.ScalarNode:
		switch target.ShortTag() {
		case "!!str":
			return "a string"
		case "!!int":
			return "an integer"
		case "!!float":
			return "a number"
		case "!!bool":
			return "a boolean"
		case "!!null":
			return "null"
		case "!!timestamp":
			return "a timestamp"
		}
		return "a scalar"
	}
	return "a YAML node"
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

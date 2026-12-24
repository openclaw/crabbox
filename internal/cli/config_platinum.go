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
	// verified: notePlatinumSectionOrigin accepted the section's origin, so its values may be applied.
	verified bool
	// literal: verified and every alias in it points inside it, so a rewrite may write it back.
	literal bool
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

// notePlatinumSectionOrigin checks, while the file loads, that the platinum: settings were written in the file's
// literal top-level platinum: mapping. A section that came from elsewhere (a root merge, an aliased key, or a
// platinum: value that is itself an alias), or a setting whose key or value, or a merge, references a node outside
// the section, is rejected with a value-free diagnostic and none of its values are applied: a reference can resolve
// to another section's credential, which must never reach Platinum settings, their display, or the Platinum API.
// Aliases between nodes inside the section stay allowed. The decoder resolves merges and aliases before
// UnmarshalYAML runs, so only the document shows where the section came from.
func notePlatinumSectionOrigin(file *fileConfig, data []byte) {
	section := file.Platinum
	if section == nil {
		return
	}
	section.verified, section.literal = false, false
	reject := func(err error) {
		if section.decodeErr == nil {
			section.decodeErr = err
		}
	}
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		reject(Exit(2, "parse config: platinum: the section's origin cannot be verified; write the settings in a literal top-level platinum: mapping"))
		return
	}
	root := doc.Content[0]
	var node *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if key := root.Content[i]; key.Kind == yaml.ScalarNode && key.Tag != "!!merge" && key.Value == "platinum" {
			node = root.Content[i+1]
		}
	}
	if node == nil || node.Kind != yaml.MappingNode || node.Line != section.line || node.Column != section.column {
		reject(Exit(2, "parse config: platinum must be written as a literal mapping under the top-level platinum: key, not referenced from elsewhere in the config (line %d)", section.line))
		return
	}
	inside := map[*yaml.Node]bool{}
	var mark func(*yaml.Node)
	mark = func(n *yaml.Node) {
		if inside[n] {
			return
		}
		inside[n] = true
		for _, child := range n.Content {
			mark(child)
		}
	}
	mark(node)
	referencesOutside := func(n *yaml.Node) bool {
		seen := map[*yaml.Node]bool{}
		var walk func(*yaml.Node) bool
		walk = func(n *yaml.Node) bool {
			if n == nil || seen[n] {
				return false
			}
			seen[n] = true
			if n.Kind == yaml.AliasNode {
				return !inside[n.Alias] || walk(n.Alias)
			}
			for _, child := range n.Content {
				if walk(child) {
					return true
				}
			}
			return false
		}
		return walk(n)
	}
	fields := platinumFieldTypes()
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		name := yamlNodeTarget(key)
		if name != nil && name.Kind == yaml.ScalarNode && name.ShortTag() == "!!merge" {
			if referencesOutside(value) {
				reject(Exit(2, "parse config: platinum: the merge at line %d brings settings in from elsewhere in the config; write them in the platinum section", key.Line))
				return
			}
			continue
		}
		if name == nil || name.Kind != yaml.ScalarNode {
			continue
		}
		if _, known := fields[name.Value]; known && (referencesOutside(key) || referencesOutside(value)) {
			reject(Exit(2, "parse config: platinum.%s must be set in the platinum section, not referenced from elsewhere in the config (line %d)", name.Value, value.Line))
			return
		}
	}
	section.verified = true
	for n := range inside {
		if n.Kind == yaml.AliasNode && !inside[n.Alias] {
			return
		}
	}
	section.literal = true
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
	fmt.Fprintln(w, "warning: platinum: section has a key that references a node outside the section and was not written; set it again")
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
	if !file.verified {
		deferPlatinumInputError(cfg, Exit(2, "parse config: platinum: the section's origin was not verified; write the settings in a literal top-level platinum: mapping"))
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

package cli

import (
	"fmt"
	"io"
	"reflect"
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

	InputError error `sources:"runtime"`

	ProvisioningInputError error `sources:"runtime"`
}

type platinumScope int

const (
	platinumAccess platinumScope = iota

	platinumProvisioning
)

var platinumSettingScopes = map[string]platinumScope{
	"BaseURL":  platinumAccess,
	"Template": platinumProvisioning,
	"Region":   platinumProvisioning,
	"CPU":      platinumProvisioning,
	"RAMMB":    platinumProvisioning,
	"DiskGB":   platinumProvisioning,
	"Workdir":  platinumProvisioning,
}

func platinumConfigSettings() []reflect.StructField {
	var settings []reflect.StructField
	typ := reflect.TypeFor[PlatinumConfig]()
	for i := range typ.NumField() {
		if field := typ.Field(i); field.Tag.Get("sources") != "runtime" {
			settings = append(settings, field)
		}
	}
	return settings
}

func deferPlatinumSettingError(cfg *Config, field string, err error) {
	if scope, ok := platinumSettingScopes[field]; ok && scope == platinumProvisioning {
		deferPlatinumProvisioningError(cfg, err)
		return
	}
	deferPlatinumInputError(cfg, err)
}

func deferPlatinumProvisioningError(cfg *Config, err error) {
	if err != nil && cfg.Platinum.ProvisioningInputError == nil {
		cfg.Platinum.ProvisioningInputError = err
	}
}

type platinumFileSection struct {
	filePlatinumConfig
	line, column int

	decodeErr error

	provisioningErr error

	accessErrs map[string]error

	verified bool
}

func (s *platinumFileSection) UnmarshalYAML(node *yaml.Node) error {
	s.line, s.column = node.Line, node.Column
	return nil
}

func (s *platinumFileSection) IsZero() bool {
	return s == nil || s.decodeErr != nil || s.provisioningErr != nil || len(s.accessErrs) > 0 || !s.verified
}

func (s platinumFileSection) MarshalYAML() (any, error) {
	return s.filePlatinumConfig, nil
}

const platinumOutsideMarker = "\x00crabbox:outside-reference:"

func decodePlatinumSection(file *fileConfig, data []byte) {
	section := file.Platinum
	if section == nil {
		return
	}
	section.filePlatinumConfig = filePlatinumConfig{}
	section.verified = false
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
	keyIsAlias := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i]
		if yamlIsMergeKey(key) {
			continue
		}
		var name string
		if key.Decode(&name) == nil && name == "platinum" {
			node, keyIsAlias = root.Content[i+1], key.Kind == yaml.AliasNode
		}
	}
	if node == nil || keyIsAlias || node.Kind == yaml.AliasNode || node.Line != section.line || node.Column != section.column {
		reject(Exit(2, "parse config: platinum must be written as a literal mapping under the top-level platinum: key, not referenced from elsewhere in the config (line %d)", section.line))
		return
	}
	sanitized, outside := sanitizePlatinumSection(node)
	decoded, fieldErrs, repeatedErr, sectionErr := decodePlatinumFields(sanitized)
	if err := platinumOutsideReferenceError(decoded, outside); err != nil {
		reject(err)
		return
	}
	if sectionErr != nil {
		reject(sectionErr)
		return
	}
	section.provisioningErr = repeatedErr

	var valid filePlatinumConfig
	in, out := reflect.ValueOf(&decoded).Elem(), reflect.ValueOf(&valid).Elem()
	for i := range in.NumField() {
		name := in.Type().Field(i).Name
		err := fieldErrs[name]
		if err == nil {
			var one filePlatinumConfig
			reflect.ValueOf(&one).Elem().Field(i).Set(in.Field(i))
			snapshot := platinumFileSnapshot(one)
			var check PlatinumConfig
			_, err = check.applyFile(&snapshot, true)
		}
		if err == nil {
			out.Field(i).Set(in.Field(i))
			continue
		}
		if platinumSettingScopes[name] != platinumProvisioning {
			if section.accessErrs == nil {
				section.accessErrs = map[string]error{}
			}
			section.accessErrs[name] = err
			continue
		}
		if section.provisioningErr == nil {
			section.provisioningErr = err
		}
	}
	section.filePlatinumConfig = valid
	section.verified = section.decodeErr == nil
}

func decodePlatinumFields(section *yaml.Node) (decoded filePlatinumConfig, errs map[string]error, repeatedErr, sectionErr error) {
	errs = map[string]error{}
	if section.Kind != yaml.MappingNode {
		return decoded, nil, nil, platinumFileDecodeError(section)
	}
	fieldByKey := map[string]string{}
	typ := reflect.TypeFor[filePlatinumConfig]()
	for i := range typ.NumField() {
		key, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
		fieldByKey[key] = typ.Field(i).Name
	}
	lines := map[string][]int{}
	for i := 0; i+1 < len(section.Content); i += 2 {
		var key string
		if !yamlIsMergeKey(section.Content[i]) && section.Content[i].Decode(&key) == nil {
			lines[key] = append(lines[key], section.Content[i].Line)
		}
	}
	var direct, merges []*yaml.Node
	for i := 0; i+1 < len(section.Content); i += 2 {
		key, value := section.Content[i], section.Content[i+1]
		var name string
		switch {
		case yamlIsMergeKey(key):
			merges = append(merges, key, value)
			continue
		case key.Decode(&name) != nil || len(lines[name]) < 2:
			direct = append(direct, key, value)
			continue
		}
		field, known := fieldByKey[name]
		repeated := Exit(2, "parse config: platinum: the key at line %d is repeated (also line %d); keep one", lines[name][1], lines[name][0])
		if known {
			repeated = Exit(2, "parse config: platinum.%s is set more than once (line %d); keep one", name, lines[name][1])
		}
		switch {
		case known:
			errs[field] = repeated
		case repeatedErr == nil:
			repeatedErr = repeated
		}
	}
	directOnly := &yaml.Node{Kind: yaml.MappingNode, Tag: section.Tag, Line: section.Line, Column: section.Column, Content: direct}
	var empty struct{}
	if directOnly.Decode(&empty) != nil {
		return decoded, nil, nil, platinumFileDecodeError(directOnly)
	}
	for i := 0; i+1 < len(merges); i += 2 {
		for key, field := range fieldByKey {
			if platinumSettingScopes[field] != platinumProvisioning && errs[field] == nil && yamlMergeSupplies(merges[i+1], key, map[*yaml.Node]bool{}) {
				errs[field] = Exit(2, "parse config: platinum.%s must be written directly in the platinum section, not supplied by the merge at line %d", key, merges[i].Line)
			}
		}
	}
	source := &yaml.Node{Kind: yaml.MappingNode, Tag: section.Tag, Line: section.Line, Column: section.Column, Content: append(append([]*yaml.Node{}, direct...), merges...)}
	if len(merges) > 0 && source.Decode(&empty) != nil {
		if repeatedErr == nil {
			repeatedErr = Exit(2, "parse config: platinum: the merge at line %d cannot be read (for example, a repeated key or a value that is not a mapping); write the settings in the section", merges[0].Line)
		}
		source = directOnly
	}
	out := reflect.ValueOf(&decoded).Elem()
	for i := range out.NumField() {
		field := out.Type().Field(i)
		if errs[field.Name] != nil {
			continue
		}
		from := source
		if platinumSettingScopes[field.Name] != platinumProvisioning {
			from = directOnly
		}
		one := reflect.New(reflect.StructOf([]reflect.StructField{{Name: field.Name, Type: field.Type, Tag: field.Tag}}))
		if from.Decode(one.Interface()) != nil {
			name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
			errs[field.Name] = platinumFieldDecodeError(from, name)
			continue
		}
		out.Field(i).Set(one.Elem().Field(0))
	}
	return decoded, errs, repeatedErr, nil
}

func yamlMergeSupplies(value *yaml.Node, key string, seen map[*yaml.Node]bool) bool {
	value = yamlNodeTarget(value)
	if value == nil || seen[value] {
		return false
	}
	seen[value] = true
	switch value.Kind {
	case yaml.SequenceNode:
		for _, item := range value.Content {
			if yamlMergeSupplies(item, key, seen) {
				return true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(value.Content); i += 2 {
			if yamlIsMergeKey(value.Content[i]) {
				if yamlMergeSupplies(value.Content[i+1], key, seen) {
					return true
				}
				continue
			}
			var name string
			if value.Content[i].Decode(&name) == nil && name == key {
				return true
			}
		}
	}
	return false
}

func platinumFieldDecodeError(section *yaml.Node, name string) error {
	expected := platinumFieldTypes()[name]
	var found []*yaml.Node
	for i := 0; i+1 < len(section.Content); i += 2 {
		var key string
		if !yamlIsMergeKey(section.Content[i]) && section.Content[i].Decode(&key) == nil && key == name {
			found = append(found, section.Content[i+1])
		}
	}
	switch {
	case len(found) > 1:
		return Exit(2, "parse config: platinum.%s is set more than once (line %d); keep one", name, found[1].Line)
	case len(found) == 1:
		return Exit(2, "parse config: platinum.%s: expected %s, found %s (line %d); set platinum.%s to %s", name, expected, yamlKindDescription(found[0]), found[0].Line, name, expected)
	}
	return Exit(2, "parse config: platinum.%s: a merge in the section (line %d) sets it to something other than %s; set platinum.%s to %s", name, section.Line, expected, name, expected)
}

func yamlIsMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" && (key.Tag == "" || key.Tag == "!" || key.ShortTag() == "!!merge")
}

type platinumOutsideRef struct {
	line  int
	role  string
	field string
}

func sanitizePlatinumSection(section *yaml.Node) (*yaml.Node, []platinumOutsideRef) {
	copies := map[*yaml.Node]*yaml.Node{}
	var order []*yaml.Node
	roles := map[*yaml.Node]string{}
	keys := map[*yaml.Node]*yaml.Node{}
	var clone func(n *yaml.Node, role string) *yaml.Node
	clone = func(n *yaml.Node, role string) *yaml.Node {
		c := *n
		c.Content = nil
		copies[n], roles[n] = &c, role
		order = append(order, n)
		for i, child := range n.Content {
			childRole := "value"
			switch {
			case n.Kind == yaml.MappingNode && i%2 == 0:
				childRole = "key"
			case n.Kind == yaml.MappingNode && yamlIsMergeKey(n.Content[i-1]):
				childRole = "merge"
			case n.Kind == yaml.SequenceNode && role == "merge":
				childRole = "merge"
			case n == section:
				keys[child] = n.Content[i-1]
			}
			c.Content = append(c.Content, clone(child, childRole))
		}
		return &c
	}
	sanitized := clone(section, "value")
	fields := platinumFieldTypes()
	var outside []platinumOutsideRef

	for _, original := range order {
		if original.Kind != yaml.AliasNode {
			continue
		}
		c := copies[original]
		if target, inside := copies[original.Alias]; inside {
			c.Alias = target
			continue
		}
		ref := platinumOutsideRef{line: original.Line, role: roles[original]}
		var name string
		if key := keys[original]; key != nil && copies[key].Decode(&name) == nil {
			if _, known := fields[name]; known {
				ref.field = name
			}
		}
		*c = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprintf("%s%d", platinumOutsideMarker, len(outside)), Line: original.Line, Column: original.Column}
		outside = append(outside, ref)
	}
	return sanitized, outside
}

func platinumOutsideReferenceError(decoded filePlatinumConfig, outside []platinumOutsideRef) error {
	value := reflect.ValueOf(decoded)
	for i := range value.NumField() {
		field := value.Field(i)
		if field.Kind() == reflect.Pointer {
			if field.IsNil() {
				continue
			}
			field = field.Elem()
		}
		if field.Kind() != reflect.String {
			continue
		}
		rest, found := strings.CutPrefix(field.String(), platinumOutsideMarker)
		if !found {
			continue
		}
		name, _, _ := strings.Cut(value.Type().Field(i).Tag.Get("yaml"), ",")
		line := 0
		if index, err := strconv.Atoi(rest); err == nil && index >= 0 && index < len(outside) {
			line = outside[index].line
		}
		return Exit(2, "parse config: platinum.%s must be set in the platinum section, not referenced from elsewhere in the config (line %d)", name, line)
	}
	if len(outside) == 0 {
		return nil
	}
	switch ref := outside[0]; {
	case ref.field != "":
		return Exit(2, "parse config: platinum.%s must be set in the platinum section, not referenced from elsewhere in the config (line %d)", ref.field, ref.line)
	case ref.role == "merge":
		return Exit(2, "parse config: platinum: the merge at line %d brings settings in from elsewhere in the config; write them in the platinum section", ref.line)
	case ref.role == "key":
		return Exit(2, "parse config: platinum: the key at line %d references a node outside the platinum section; write the key in the section", ref.line)
	default:
		return Exit(2, "parse config: platinum: the value at line %d references a node outside the platinum section; write the value in the section", ref.line)
	}
}

func warnUnwrittenPlatinumSection(w io.Writer, file fileConfig) {
	if w == nil || file.Platinum == nil || !file.Platinum.IsZero() {
		return
	}
	errs := []error{file.Platinum.decodeErr, file.Platinum.provisioningErr}
	for _, field := range platinumConfigSettings() {
		errs = append(errs, file.Platinum.accessErrs[field.Name])
	}
	for _, err := range errs {
		if err != nil {
			fmt.Fprintf(w, "warning: platinum: section was invalid (%v) and was not written; set it again\n", err)
			return
		}
	}
	fmt.Fprintln(w, "warning: platinum: section was not decoded from a literal top-level platinum: mapping and was not written; set it again")
}

func platinumFileSnapshot(file filePlatinumConfig) filePlatinumConfig {
	if strings.TrimSpace(file.BaseURL) == "" {
		file.BaseURL = ""
	}
	return file
}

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
		if yamlIsMergeKey(key) {
			return Exit(2, "parse config: platinum: the merge at line %d does not resolve to Platinum settings; write the settings in the section instead", key.Line)
		}

		var name string
		if key.Decode(&name) == nil {
			if expected, ok := fields[name]; ok {
				return Exit(2, "parse config: platinum.%s: expected %s, found %s (line %d); set platinum.%s to %s", name, expected, yamlKindDescription(value), value.Line, name, expected)
			}
		}
		return Exit(2, "parse config: platinum: the key at line %d is not a Platinum setting; remove it", key.Line)
	}
	return Exit(2, "parse config: platinum: the section at line %d cannot be read (for example, a repeated key); rewrite it", node.Line)
}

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

	for _, field := range platinumConfigSettings() {
		if err := file.accessErrs[field.Name]; err != nil && platinumSettingGranted(field, trusted) {
			deferPlatinumInputError(cfg, err)
			return nil
		}
	}

	snapshot := platinumFileSnapshot(file.filePlatinumConfig)
	accepted := false
	in := reflect.ValueOf(&snapshot).Elem()
	for i := range in.NumField() {
		var one filePlatinumConfig
		reflect.ValueOf(&one).Elem().Field(i).Set(in.Field(i))
		applied, err := cfg.Platinum.applyFile(&one, trusted)
		accepted = accepted || applied.InputAccepted
		deferPlatinumSettingError(cfg, in.Type().Field(i).Name, err)
	}
	recordConfigInput(cfg, "platinum", source, accepted)
	deferPlatinumProvisioningError(cfg, file.provisioningErr)
	return nil
}

func platinumSettingGranted(field reflect.StructField, trusted bool) bool {
	return trusted || strings.Contains(field.Tag.Get("sources"), "repo")
}

func applyPlatinumEnvironmentConfig(cfg *Config) error {
	accepted := false
	for i, field := range platinumConfigSettings() {
		var applied PlatinumConfigApplied
		err := applyConfigEnvironment(&cfg.Platinum, &applied, i, i+1)
		accepted = accepted || applied.InputAccepted
		deferPlatinumSettingError(cfg, field.Name, err)
	}
	recordConfigInput(cfg, "platinum", configInputEnvironment, accepted)
	return nil
}

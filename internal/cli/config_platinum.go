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
	// InputError keeps the first invalid access input (see platinumSettingScopes): a platinum: section whose origin
	// or structure cannot be trusted, or an invalid endpoint. It fails every Platinum command and no other provider's.
	InputError error `sources:"runtime"`
	// ProvisioningInputError keeps the first invalid provisioning setting from the config files or the environment.
	// Only run and warmup fail on it; stop, cleanup, list, status and doctor do not use those settings.
	ProvisioningInputError error `sources:"runtime"`
}

// platinumScope says which Platinum commands use a setting.
type platinumScope int

const (
	// platinumAccess: every Platinum command, including those that reach an existing sandbox (stop, cleanup, list,
	// status, doctor). Besides these settings they need only the API key and the lease claim.
	platinumAccess platinumScope = iota
	// platinumProvisioning: only run and warmup, which create a sandbox or run commands in it.
	platinumProvisioning
)

// platinumSettingScopes classifies every Platinum setting (each PlatinumConfig field read from files, the environment
// or flags). Outside PlatinumConfig, the API key, the lease claim and the platinum: section's origin check are access
// inputs, and the core lifetime settings (ttl, maxTTL) and environment forwarding are provisioning inputs that only
// run and warmup check. TestEveryPlatinumSettingHasAScope keeps this table complete.
var platinumSettingScopes = map[string]platinumScope{
	"BaseURL":  platinumAccess,
	"Template": platinumProvisioning,
	"Region":   platinumProvisioning,
	"CPU":      platinumProvisioning,
	"RAMMB":    platinumProvisioning,
	"DiskGB":   platinumProvisioning,
	"Workdir":  platinumProvisioning,
}

// platinumConfigSettings lists PlatinumConfig's setting fields in declaration order (the generated code's positions).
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

// deferPlatinumSettingError records err for the setting's scope; an unclassified setting counts as access.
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

// platinumFileSection holds the platinum: section. Decoding the file only records where the section starts;
// decodePlatinumSection then decodes a sanitized copy of it (see there), so an invalid value or a reference to
// another node cannot stop the rest of the file from loading or bring outside data into Platinum settings. A
// rewritten user config keeps the section only when it was decoded and passed the value checks; it is then written
// from the decoded settings, never from the file's nodes.
type platinumFileSection struct {
	filePlatinumConfig
	line, column int
	// decodeErr is an access failure: none of the section's values are used.
	decodeErr error
	// provisioningErr is the first invalid provisioning setting; it is left out and the other settings apply.
	provisioningErr error
	// accessErrs holds an invalid access setting (the endpoint) by field. It counts only for a source the setting's
	// grant allows (the endpoint: trusted user config); from the repo config the setting is discarded anyway.
	accessErrs map[string]error
	// verified: decodePlatinumSection decoded the section from its sanitized copy and its origin checks passed.
	verified bool
}

// UnmarshalYAML records the node's position and decodes nothing: the decoder has already resolved aliases and
// merges here, so only the whole document (decodePlatinumSection) can tell which values came from the section.
func (s *platinumFileSection) UnmarshalYAML(node *yaml.Node) error {
	s.line, s.column = node.Line, node.Column
	return nil
}

// IsZero makes yaml omitempty drop the section from a rewritten config unless it was decoded and is valid.
func (s *platinumFileSection) IsZero() bool {
	return s == nil || s.decodeErr != nil || s.provisioningErr != nil || len(s.accessErrs) > 0 || !s.verified
}

func (s platinumFileSection) MarshalYAML() (any, error) {
	return s.filePlatinumConfig, nil
}

// platinumOutsideMarker starts the value that replaces a reference to a node outside the platinum: section. It holds
// no config data, fails to decode as an integer or a merge, and is rejected after decoding in a string setting.
const platinumOutsideMarker = "\x00crabbox:outside-reference:"

// decodePlatinumSection decodes the platinum: section once the file has loaded, without trusting key names:
//
//  1. The section must be the literal mapping under the top-level key that YAML decodes as platinum (keys are
//     decoded exactly as the decoder does, so tags and quoting cannot hide it). A key or a platinum: value that is
//     itself an alias, or a section that only a root merge provides, is rejected.
//  2. The section's node tree is deep-copied. Every alias in the copy (in any key or value, in sequences, and in
//     merges) whose target lies outside the original section is replaced with a value-free marker scalar, and its
//     line is recorded. Aliases between nodes inside the section stay aliases within the copy.
//  3. Only that copy is decoded. Any replaced reference fails the section with a diagnostic naming its line; a
//     marker that would have decoded into a string setting is also caught after decoding.
//
// No decode path can therefore apply a value from outside the section, whatever key spelling selects the field:
// such a value can be another section's credential, which must never reach Platinum settings, their display, or
// the Platinum API. Diagnostics name the setting, the expected type, the node kind and the line, never a value.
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
	// Each setting is decoded and value-checked on its own, so an invalid provisioning setting is left out and
	// reported for run and warmup without keeping the access settings from applying.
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

// decodePlatinumFields decodes the settings of a sanitized section, keeping every problem that concerns only
// provisioning settings out of the access scope:
//
//   - Access settings (the endpoint) count only as direct, literal keys of the section. A merge (<<) that supplies
//     one, at any depth, is that setting's error in errs: the endpoint would be ambiguous. applyPlatinumFileConfig
//     counts it only for a source allowed to set the endpoint.
//   - A key written more than once directly in the section is removed: for an unknown key it is repeatedErr (a
//     provisioning error), for a setting it is that setting's error in errs.
//   - Everything else a merge supplies is provisioning: when the merged content does not decode (a repeated key
//     inside it, a value that is not a mapping), the merges are left out and that is a provisioning error.
//   - Each provisioning setting is then decoded on its own (into a one-field struct, so YAML's merge and alias rules
//     apply), and a failure is that setting's provisioning error.
//
// Only a section that is not a mapping returns sectionErr.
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

// yamlMergeSupplies reports whether a merge value (a mapping, an alias to one, or a sequence of those) supplies key,
// directly or through a nested merge.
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

// platinumFieldDecodeError describes a setting that did not decode, from the YAML structure alone (never a value).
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

// yamlIsMergeKey matches the keys the YAML decoder treats as merges.
func yamlIsMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" && (key.Tag == "" || key.Tag == "!" || key.ShortTag() == "!!merge")
}

// platinumOutsideRef is a replaced reference: its line, its role in the section (a key, a value, or a merge), and
// for a value, the known setting its sanitized key names (for the diagnostic only).
type platinumOutsideRef struct {
	line  int
	role  string
	field string
}

// sanitizePlatinumSection deep-copies a section's node tree, replacing every alias whose target is outside the
// section with a marker scalar. It returns the copy and the replaced references, in document order.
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
	// Document order: a key is sanitized before its value, and an alias's target before the alias.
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

// platinumOutsideReferenceError reports a replaced outside reference: a marker that decoded into a string setting
// (named by the setting and the reference's line), or else the first replaced reference, by its role and line.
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

// warnUnwrittenPlatinumSection tells the operator that a rewrite dropped the platinum: section.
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

// platinumFileDecodeError describes an undecodable (sanitized) platinum: section from the YAML structure alone: the setting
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
		if yamlIsMergeKey(key) {
			return Exit(2, "parse config: platinum: the merge at line %d does not resolve to Platinum settings; write the settings in the section instead", key.Line)
		}
		// The key is decoded as the decoder does; only a known setting name is ever printed.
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
	// An invalid access setting counts only when this source may set it (the source grant): the endpoint from the
	// trusted user config fails every Platinum command, while the repo config's endpoint is discarded, literal or
	// merged, valid or not, exactly as applyFile discards it.
	for _, field := range platinumConfigSettings() {
		if err := file.accessErrs[field.Name]; err != nil && platinumSettingGranted(field, trusted) {
			deferPlatinumInputError(cfg, err)
			return nil
		}
	}
	// Settings apply one at a time, so a failure is recorded for its own scope and never blocks another setting.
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

// platinumSettingGranted reports whether a config file may set the setting: every file for a "repo" grant, only a
// trusted (user) file otherwise, as applyConfigFileOverlay decides.
func platinumSettingGranted(field reflect.StructField, trusted bool) bool {
	return trusted || strings.Contains(field.Tag.Get("sources"), "repo")
}

// applyPlatinumEnvironmentConfig applies each CRABBOX_PLATINUM_* setting on its own (the generated applyEnv stops
// at the first invalid one), recording a failure for its setting's scope.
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

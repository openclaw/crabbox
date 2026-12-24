package all

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

// platinumShapeMode says where the decoded platinum: value comes from and whether a rewrite may keep it.
type platinumShapeMode int

const (
	shapeValidLiteral platinumShapeMode = iota
	shapeInvalidLiteral
	shapeValidWithOutsideAlias
	shapeRootMerge
	shapeAliasedKey
	shapeWholeSectionAlias
	shapeSpelledFieldKey
	shapeAliasedFieldKey
	shapeOutsideMerge
	shapeNestedSequence
	shapeModes
)

func (m platinumShapeMode) String() string {
	return [...]string{"valid-literal", "invalid-literal", "valid-with-outside-alias", "root-merge", "aliased-key", "whole-section-alias",
		"spelled-field-key", "aliased-field-key", "outside-merge", "nested-sequence"}[m]
}

// platinumConfigShape builds a user config as a YAML node graph: anchors on random nodes (set before their
// children, so descendants may alias an ancestor), aliases to any anchor already started, nested sections outside
// platinum: whose scalars are unique zq-elsewhere-N values, and a broker with credentials a rewrite rotates.
type platinumConfigShape struct {
	rng     *rand.Rand
	anchors []*yaml.Node
	outside bool
	scalars int
	// token and admin are the broker credentials: uppercase consonants, so no 4-character window of them occurs in
	// Crabbox output by chance.
	token, admin string
}

func (g *platinumConfigShape) credential() string {
	const letters = "BCDFGHJKLMNPQRSTVWXZ"
	b := make([]byte, 16)
	for i := range b {
		b[i] = letters[g.rng.IntN(len(letters))]
	}
	return string(b)
}

// spelledKey writes a setting name the way YAML may spell it: tagged (including !!binary), quoted, or plain.
func (g *platinumConfigShape) spelledKey(name string) *yaml.Node {
	switch g.rng.IntN(5) {
	case 0:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!binary", Value: base64.StdEncoding.EncodeToString([]byte(name))}
	case 1:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name, Style: yaml.TaggedStyle}
	case 2:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: name, Style: yaml.DoubleQuotedStyle}
	case 3:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: name, Style: yaml.SingleQuotedStyle}
	}
	return scalarNode(name)
}

// credentialRef aliases a broker credential, sometimes wrapped in nested sequences.
func (g *platinumConfigShape) credentialRef(token, admin *yaml.Node) *yaml.Node {
	target := []*yaml.Node{token, admin}[g.rng.IntN(2)]
	if target.Anchor == "" {
		g.anchor(target)
	}
	node := g.aliasTo(target)
	for range g.rng.IntN(3) {
		node = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{node}}
	}
	return node
}

func (g *platinumConfigShape) anchor(node *yaml.Node) *yaml.Node {
	node.Anchor = fmt.Sprintf("a%d", len(g.anchors)+1)
	g.anchors = append(g.anchors, node)
	return node
}

func (g *platinumConfigShape) maybeAnchor(node *yaml.Node, odds int) *yaml.Node {
	if g.rng.IntN(odds) == 0 {
		return g.anchor(node)
	}
	return node
}

func (g *platinumConfigShape) aliasTo(target *yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.AliasNode, Value: target.Anchor, Alias: target}
}

// alias picks an anchor started at index from or later that passes filter.
func (g *platinumConfigShape) alias(from int, filter func(*yaml.Node) bool) *yaml.Node {
	var targets []*yaml.Node
	for _, node := range g.anchors[from:] {
		if filter == nil || filter(node) {
			targets = append(targets, node)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	return g.aliasTo(targets[g.rng.IntN(len(targets))])
}

func (g *platinumConfigShape) scalar(values ...string) *yaml.Node {
	if g.outside {
		g.scalars++
		return &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprintf("zq-elsewhere-%d", g.scalars)}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Value: values[g.rng.IntN(len(values))]}
}

func scalarNode(value string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: value} }

func mappingNode(pairs ...*yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: pairs}
}

// value builds a random subtree; aliases may target any anchor started at index from or later.
func (g *platinumConfigShape) value(depth, from int) *yaml.Node {
	if g.rng.IntN(4) == 0 {
		if alias := g.alias(from, nil); alias != nil {
			return alias
		}
	}
	switch kind := g.rng.IntN(3); {
	case depth <= 0 || kind == 0:
		return g.maybeAnchor(g.scalar("abc", "7", "-1", "true", "py313", "~", "45m"), 3)
	case kind == 1:
		node := g.maybeAnchor(&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}, 3)
		for range g.rng.IntN(4) {
			node.Content = append(node.Content, g.value(depth-1, from))
		}
		return node
	default:
		node := g.maybeAnchor(mappingNode(), 3)
		for i := range g.rng.IntN(4) {
			node.Content = append(node.Content, scalarNode(fmt.Sprintf("k%d", i)), g.value(depth-1, from))
		}
		return node
	}
}

func (g *platinumConfigShape) nested(depth int) *yaml.Node {
	if depth == 0 {
		return g.value(2, 0)
	}
	return g.maybeAnchor(mappingNode(scalarNode("down"), g.nested(depth-1)), 3)
}

// validSection is a literal platinum: mapping with valid fields; aliases in it target only its own anchors.
func (g *platinumConfigShape) validSection() *yaml.Node {
	from := len(g.anchors)
	section := g.maybeAnchor(mappingNode(), 3)
	field := func(key string, numeric bool, values ...string) {
		if g.rng.IntN(3) == 0 {
			return
		}
		var node *yaml.Node
		if g.rng.IntN(3) == 0 {
			node = g.alias(from, func(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && sameKind(n.Value, "1") == numeric })
		}
		if node == nil {
			node = g.maybeAnchor(scalarNode(values[g.rng.IntN(len(values))]), 2)
		}
		section.Content = append(section.Content, scalarNode(key), node)
	}
	field("template", false, "pt-base", "py313")
	field("region", false, "eu-west")
	field("cpu", true, "1", "2", "4", "8")
	field("ramMb", true, "512", "1024", "4096")
	field("diskGb", true, "4", "10", "40")
	for i := range g.rng.IntN(3) {
		section.Content = append(section.Content, scalarNode(fmt.Sprintf("extra%d", i)), g.value(1+g.rng.IntN(3), from))
	}
	return section
}

func sameKind(a, b string) bool {
	_, errA := fmt.Sscanf(a, "%d", new(int))
	_, errB := fmt.Sscanf(b, "%d", new(int))
	return (errA == nil) == (errB == nil)
}

// invalidSection is a platinum: mapping whose cpu never decodes as a non-negative int.
func (g *platinumConfigShape) invalidSection() *yaml.Node {
	section := mappingNode()
	if g.rng.IntN(2) == 0 {
		g.anchor(section)
	}
	notInt := func(n *yaml.Node) bool {
		return n.Kind != yaml.ScalarNode || !sameKind(n.Value, "1") || strings.HasPrefix(n.Value, "-")
	}
	var cpu *yaml.Node
	switch g.rng.IntN(3) {
	case 0:
		cpu = g.alias(0, notInt)
	case 1:
		if section.Anchor != "" {
			cpu = g.aliasTo(section)
		}
	}
	if cpu == nil {
		cpu = g.maybeAnchor(scalarNode([]string{"abc", "py313", "-3"}[g.rng.IntN(3)]), 2)
	}
	section.Content = append(section.Content, scalarNode("cpu"), cpu)
	for i := range g.rng.IntN(4) {
		section.Content = append(section.Content, scalarNode(fmt.Sprintf("extra%d", i)), g.value(1+g.rng.IntN(5), 0))
	}
	return section
}

func (g *platinumConfigShape) document(id int, mode platinumShapeMode) *yaml.Node {
	root := mappingNode()
	g.maybeAnchor(root, 4)
	add := func(key *yaml.Node, value *yaml.Node) { root.Content = append(root.Content, key, value) }
	add(scalarNode("ttl"), g.maybeAnchor(scalarNode("45m"), 2))
	g.token, g.admin = g.credential(), g.credential()
	token := g.maybeAnchor(scalarNode(g.token), 2)
	admin := g.maybeAnchor(scalarNode(g.admin), 2)
	add(scalarNode("broker"), g.maybeAnchor(mappingNode(
		scalarNode("url"), scalarNode("https://broker-old.example.test"),
		scalarNode("token"), token, scalarNode("adminToken"), admin), 2))
	g.outside = true
	for i := range g.rng.IntN(3) {
		if g.rng.IntN(4) == 0 {
			add(scalarNode(fmt.Sprintf("x-before-%d", i)), g.nested(10+g.rng.IntN(30)))
		} else {
			add(scalarNode(fmt.Sprintf("x-before-%d", i)), g.value(1+g.rng.IntN(6), 0))
		}
	}
	g.outside = false
	section := func() *yaml.Node {
		if g.rng.IntN(2) == 0 {
			return g.validSection()
		}
		return g.invalidSection()
	}
	switch mode {
	case shapeValidLiteral:
		add(scalarNode("platinum"), g.validSection())
	case shapeInvalidLiteral:
		add(scalarNode("platinum"), g.invalidSection())
	case shapeValidWithOutsideAlias:
		valid := g.validSection()
		outside := []*yaml.Node{token, admin}
		target := outside[g.rng.IntN(2)]
		if target.Anchor == "" {
			g.anchor(target)
		}
		valid.Content = append(valid.Content, scalarNode("template"), g.aliasTo(target))
		add(scalarNode("platinum"), valid)
	case shapeRootMerge:
		defaults := g.anchor(mappingNode(scalarNode("platinum"), section()))
		add(scalarNode("x-defaults"), defaults)
		add(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!merge", Value: "<<"}, g.aliasTo(defaults))
	case shapeAliasedKey:
		name := g.anchor(scalarNode("platinum"))
		add(scalarNode("x-name"), name)
		add(g.aliasTo(name), section())
	case shapeWholeSectionAlias:
		source := g.anchor(section())
		add(scalarNode("x-source"), source)
		add(g.spelledKey("platinum"), g.aliasTo(source))
	case shapeSpelledFieldKey:
		valid := g.validSection()
		name := []string{"template", "region", "workdir", "baseUrl", "cpu"}[g.rng.IntN(5)]
		valid.Content = append(valid.Content, g.spelledKey(name), g.credentialRef(token, admin))
		add(g.spelledKey("platinum"), valid)
	case shapeAliasedFieldKey:
		name := []string{"template", "region", "workdir", "baseUrl"}[g.rng.IntN(4)]
		valid := g.validSection()
		var key *yaml.Node
		if g.rng.IntN(2) == 0 {
			key = g.anchor(g.spelledKey(name))
			add(scalarNode("x-name"), key)
		} else {
			key = g.anchor(g.spelledKey(name))
			valid.Content = append(valid.Content, scalarNode("x-name"), key)
		}
		valid.Content = append(valid.Content, g.aliasTo(key), g.credentialRef(token, admin))
		add(scalarNode("platinum"), valid)
	case shapeOutsideMerge:
		source := g.anchor(mappingNode(g.spelledKey("template"), g.credentialRef(token, admin)))
		add(scalarNode("x-source"), source)
		merge := &yaml.Node{Kind: yaml.ScalarNode, Value: "<<"}
		if g.rng.IntN(2) == 0 {
			merge.Tag, merge.Style = "!!merge", yaml.TaggedStyle
		}
		valid := g.validSection()
		var from *yaml.Node
		switch g.rng.IntN(3) {
		case 0:
			from = g.aliasTo(source)
		case 1:
			inside := g.anchor(mappingNode(scalarNode("cpu"), scalarNode("2")))
			valid.Content = append(valid.Content, scalarNode("x-inside"), inside)
			from = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle, Content: []*yaml.Node{g.aliasTo(inside), g.aliasTo(source)}}
		default:
			from = mappingNode(scalarNode("region"), g.credentialRef(token, admin))
		}
		valid.Content = append(valid.Content, merge, from)
		add(scalarNode("platinum"), valid)
	case shapeNestedSequence:
		valid := g.validSection()
		name := []string{"template", "region", "x-list"}[g.rng.IntN(3)]
		ref := g.credentialRef(token, admin)
		valid.Content = append(valid.Content, scalarNode(name), &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{scalarNode("py313"), ref}})
		add(scalarNode("platinum"), valid)
	}
	g.outside = true
	for i := range g.rng.IntN(3) {
		add(scalarNode(fmt.Sprintf("x-after-%d", i)), g.value(1+g.rng.IntN(5), 0))
	}
	g.outside = false
	return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
}

func TestPlatinumConfigRewriteSurvivesAnyAliasShape(t *testing.T) {
	rng := rand.New(rand.NewPCG(3482, 13))
	cases := map[platinumShapeMode]int{}
	var requests atomic.Int32
	var bodies strings.Builder
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies.Write(body)
		mu.Unlock()
		http.Error(w, `{"error":"recorded","code":"recorded"}`, http.StatusBadRequest)
	}))
	defer api.Close()
	recorded := func() string {
		mu.Lock()
		defer mu.Unlock()
		body := bodies.String()
		bodies.Reset()
		return body
	}
	for i := range 400 {
		mode := platinumShapeMode(i % int(shapeModes))
		shape := &platinumConfigShape{rng: rng}
		source, err := yaml.Marshal(shape.document(i, mode))
		if err != nil {
			t.Fatalf("case %d: encode generated config: %v", i, err)
		}
		var probe struct{}
		if yaml.Unmarshal(source, &probe) != nil {
			continue
		}
		cases[mode]++
		t.Run(fmt.Sprintf("case-%03d-%s", i, mode), func(t *testing.T) {
			t.Setenv("CRABBOX_PLATINUM_BASE_URL", api.URL)
			t.Setenv("PLATINUM_API_KEY", "pt_test_dummy_key")
			before := requests.Load()
			checkPlatinumConfigRewrite(t, source, i, mode == shapeValidLiteral, shape.token, shape.admin, recorded)
			if mode != shapeValidLiteral && requests.Load() != before {
				t.Fatalf("a rejected section reached the Platinum API %d times", requests.Load()-before)
			}
		})
	}
	for mode := range shapeModes {
		if cases[mode] < 30 {
			t.Fatalf("only %d parseable %s configs of 40", cases[mode], mode)
		}
	}
}

// platinumLeak returns a 4-character window of a credential, or an outside zq-elsewhere-N scalar, found in text.
func platinumLeak(text string, secrets ...string) string {
	for _, secret := range secrets {
		for i := 0; i+4 <= len(secret); i++ {
			if strings.Contains(text, secret[i:i+4]) {
				return secret[i : i+4]
			}
		}
	}
	if strings.Contains(text, "zq-elsewhere-") {
		return "zq-elsewhere-"
	}
	return ""
}

func checkPlatinumConfigRewrite(t *testing.T, source []byte, id int, kept bool, token, admin string, recorded func() string) {
	t.Helper()
	testutil.IsolateUserDirs(t)
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	t.Chdir(repo)
	t.Setenv("CRABBOX_CONFIG", "")
	t.Setenv("CRABBOX_PROVIDER", "")
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "crabbox", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	app := core.App{Stdout: &out, Stderr: &out}
	fail := func(step string, err error) {
		t.Helper()
		current, _ := os.ReadFile(path)
		t.Fatalf("%s: %v\n%s\n--- generated config:\n%s\n--- current config:\n%s", step, err, out.String(), source, current)
	}
	otherProvider := func(step, broker string) {
		t.Helper()
		out.Reset()
		if err := app.Run(t.Context(), []string{"config", "show", "--provider", "local-container", "--json"}); err != nil {
			fail(step+": config show --provider local-container", err)
		}
		var shown struct {
			TTL         string `json:"ttl"`
			Coordinator string `json:"coordinator"`
		}
		if err := json.Unmarshal([]byte(out.String()), &shown); err != nil || shown.TTL != "45m0s" || shown.Coordinator != broker {
			fail(step+": other provider", fmt.Errorf("ttl=%q coordinator=%q err=%v", shown.TTL, shown.Coordinator, err))
		}
	}
	platinum := func() (string, error) {
		out.Reset()
		err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"})
		var shown struct {
			Platinum json.RawMessage `json:"platinum"`
		}
		if err == nil {
			_ = json.Unmarshal([]byte(out.String()), &shown)
		}
		return string(shown.Platinum), err
	}
	otherProvider("first load", "https://broker-old.example.test")
	// No credential, nor any other outside scalar, reaches config show (any provider, JSON or text), the command
	// output, or a request body sent to the (fake) Platinum API.
	for _, args := range [][]string{
		{"config", "show", "--provider", "local-container", "--json"},
		{"config", "show", "--provider", "local-container"},
		{"config", "show", "--provider", "platinum", "--json"},
		{"config", "show", "--provider", "platinum"},
		{"run", "--provider", "platinum", "--no-sync", "--", "true"},
	} {
		out.Reset()
		err := app.Run(t.Context(), args)
		text := out.String()
		if err != nil {
			text += "\n" + err.Error()
		}
		if found := platinumLeak(text+recorded(), token, admin); found != "" {
			fail(strings.Join(args, " "), fmt.Errorf("output or a Platinum request carried %q from outside the section", found))
		}
	}
	before, beforeErr := platinum()
	if kept && beforeErr != nil {
		fail("valid literal section", beforeErr)
	}
	// A rejected section fails every Platinum command, or (an invalid provisioning setting) is reported by config
	// show and fails only run and warmup.
	if !kept && beforeErr == nil && !strings.Contains(before, `"provisioningInputError":`) {
		fail("rejected section", fmt.Errorf("config show --provider platinum succeeded without an error: %s", before))
	}
	for _, step := range []struct{ flag, secret, old string }{
		{"--token-stdin", fmt.Sprintf("new-broker-token-%d", id), token},
		{"--admin-token-stdin", fmt.Sprintf("new-admin-token-%d", id), admin},
	} {
		out.Reset()
		if err := runWithStdin(t, step.secret, func() error {
			return app.Run(t.Context(), []string{"config", "set-broker", "--url", "https://broker-new.example.test", step.flag})
		}); err != nil {
			fail("config set-broker "+step.flag, err)
		}
		warned := strings.Contains(out.String(), "warning: platinum: section ") && strings.Contains(out.String(), "was not written; set it again")
		if warned == kept && step.flag == "--token-stdin" {
			fail("config set-broker "+step.flag+" warning", fmt.Errorf("warned=%t, want %t", warned, !kept))
		}
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), "zq-elsewhere-") || strings.Contains(string(data), step.old) || strings.Count(string(data), step.secret) != 1 {
			fail("config set-broker "+step.flag+" bytes", fmt.Errorf("outside data, a replaced credential, or a duplicated new one in the rewritten config"))
		}
		otherProvider("load after set-broker "+step.flag, "https://broker-new.example.test")
		after, afterErr := platinum()
		switch {
		case kept && (afterErr != nil || after != before):
			fail("valid literal section after set-broker "+step.flag, fmt.Errorf("platinum %s (err %v), was %s", after, afterErr, before))
		case !kept && (afterErr != nil || strings.Contains(string(data), "platinum")):
			fail("dropped section after set-broker "+step.flag, fmt.Errorf("err=%v", afterErr))
		}
	}
}

func runWithStdin(t *testing.T, input string, run func() error) error {
	t.Helper()
	file := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(file, []byte(input+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdin
	os.Stdin = stdin
	defer func() {
		os.Stdin = saved
		_ = stdin.Close()
	}()
	return run()
}

func TestPlatinumRewriteDropsReplacedBrokerTokens(t *testing.T) {
	for _, tc := range []struct{ name, source string }{
		{"alias to the document root", "&root\nttl: 45m\nbroker:\n  url: https://broker.example.test\n  token: old-broker-token-0001\n  adminToken: old-admin-token-0002\nplatinum: {cpu: abc, up: *root}\n"},
		{"root merge supplies an invalid platinum", "ttl: 45m\nshared: &s\n  broker: {url: https://broker.example.test, token: old-broker-token-0001, adminToken: old-admin-token-0002}\n  platinum: {cpu: abc}\n<<: *s\n"},
		{"aliased key over the broker mapping", "ttl: 45m\nbroker: &b {url: https://broker.example.test, token: old-broker-token-0001, adminToken: old-admin-token-0002, cpu: abc}\nx-name: &k platinum\n*k : *b\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateUserDirs(t)
			repo := t.TempDir()
			if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			t.Chdir(repo)
			t.Setenv("CRABBOX_CONFIG", "")
			t.Setenv("CRABBOX_PROVIDER", "")
			dir, err := os.UserConfigDir()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "crabbox", "config.yaml")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.source), 0o600); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			app := core.App{Stdout: &out, Stderr: &out}
			if err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"}); err == nil || !strings.Contains(err.Error(), "platinum") {
				t.Fatalf("Platinum before the rewrite: err=%v, want its diagnostic", err)
			}
			for _, step := range []struct{ flag, secret, old string }{
				{"--token-stdin", "new-broker-token-0003", "old-broker-token-0001"},
				{"--admin-token-stdin", "new-admin-token-0004", "old-admin-token-0002"},
			} {
				out.Reset()
				if err := runWithStdin(t, step.secret, func() error {
					return app.Run(t.Context(), []string{"config", "set-broker", "--url", "https://broker.example.test", step.flag})
				}); err != nil {
					t.Fatalf("config set-broker %s: %v\n%s", step.flag, err, out.String())
				}
				if step.flag == "--token-stdin" && !strings.Contains(out.String(), "warning: platinum: section ") {
					t.Fatalf("set-broker %s dropped the platinum section without a warning:\n%s", step.flag, out.String())
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), step.old) || strings.Count(string(data), step.secret) != 1 {
					t.Fatalf("set-broker %s: replaced credential present=%t, new credential stored %d times", step.flag, strings.Contains(string(data), step.old), strings.Count(string(data), step.secret))
				}
				out.Reset()
				if err := app.Run(t.Context(), []string{"config", "show", "--provider", "local-container", "--json"}); err != nil || !strings.Contains(out.String(), `"ttl":"45m0s"`) {
					t.Fatalf("reload after set-broker %s: %v", step.flag, err)
				}
			}
		})
	}
}

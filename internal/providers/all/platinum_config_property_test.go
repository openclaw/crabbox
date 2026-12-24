package all

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

// platinumConfigShape builds a user config as a YAML node graph: anchors on random nodes (set before their
// children, so descendants may alias an ancestor), aliases to any anchor already started, nested unknown sections
// before and after platinum:, and a platinum: section whose cpu is always invalid.
type platinumConfigShape struct {
	rng     *rand.Rand
	anchors []*yaml.Node
}

func (g *platinumConfigShape) maybeAnchor(node *yaml.Node, odds int) *yaml.Node {
	if g.rng.IntN(odds) == 0 {
		node.Anchor = fmt.Sprintf("a%d", len(g.anchors)+1)
		g.anchors = append(g.anchors, node)
	}
	return node
}

func (g *platinumConfigShape) alias(filter func(*yaml.Node) bool) *yaml.Node {
	var targets []*yaml.Node
	for _, node := range g.anchors {
		if filter == nil || filter(node) {
			targets = append(targets, node)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	target := targets[g.rng.IntN(len(targets))]
	return &yaml.Node{Kind: yaml.AliasNode, Value: target.Anchor, Alias: target}
}

func (g *platinumConfigShape) scalar(values ...string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Value: values[g.rng.IntN(len(values))]}
}

func (g *platinumConfigShape) mapping(entries func(add func(string, *yaml.Node))) *yaml.Node {
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	g.maybeAnchor(node, 3)
	entries(func(key string, value *yaml.Node) {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
	})
	return node
}

func (g *platinumConfigShape) value(depth int) *yaml.Node {
	if g.rng.IntN(4) == 0 {
		if alias := g.alias(nil); alias != nil {
			return alias
		}
	}
	switch kind := g.rng.IntN(3); {
	case depth <= 0 || kind == 0:
		return g.maybeAnchor(g.scalar("abc", "7", "-1", "true", "py313", "~", "45m"), 3)
	case kind == 1:
		node := g.maybeAnchor(&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}, 3)
		for range g.rng.IntN(4) {
			node.Content = append(node.Content, g.value(depth-1))
		}
		return node
	default:
		return g.mapping(func(add func(string, *yaml.Node)) {
			for i := range g.rng.IntN(4) {
				add(fmt.Sprintf("k%d", i), g.value(depth-1))
			}
		})
	}
}

func (g *platinumConfigShape) nested(depth int) *yaml.Node {
	if depth == 0 {
		return g.value(2)
	}
	return g.mapping(func(add func(string, *yaml.Node)) { add("down", g.nested(depth-1)) })
}

func (g *platinumConfigShape) document() *yaml.Node {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	g.maybeAnchor(root, 4)
	add := func(key string, value *yaml.Node) {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
	}
	add("ttl", g.maybeAnchor(g.scalar("45m"), 2))
	for i := range g.rng.IntN(3) {
		if g.rng.IntN(4) == 0 {
			add(fmt.Sprintf("x-before-%d", i), g.nested(10+g.rng.IntN(30)))
		} else {
			add(fmt.Sprintf("x-before-%d", i), g.value(1+g.rng.IntN(6)))
		}
	}
	platinum := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if g.rng.IntN(2) == 0 {
		platinum.Anchor = fmt.Sprintf("a%d", len(g.anchors)+1)
		g.anchors = append(g.anchors, platinum)
	}
	add("platinum", platinum)
	notInt := func(node *yaml.Node) bool {
		return node.Kind != yaml.ScalarNode || node.Value == "abc" || node.Value == "py313" || node.Value == "45m" || node.Value == "true"
	}
	var cpu *yaml.Node
	switch g.rng.IntN(4) {
	case 0:
		cpu = g.alias(notInt)
	case 1:
		if platinum.Anchor != "" {
			cpu = &yaml.Node{Kind: yaml.AliasNode, Value: platinum.Anchor, Alias: platinum}
		}
	case 2:
		cpu = g.value(1 + g.rng.IntN(4))
		if !notInt(yamlTarget(cpu)) {
			cpu = nil
		}
	}
	if cpu == nil {
		cpu = g.maybeAnchor(g.scalar("abc", "py313", "45m"), 2)
	}
	platinum.Content = append(platinum.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "cpu"}, cpu)
	for i := range g.rng.IntN(4) {
		platinum.Content = append(platinum.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprintf("extra%d", i)}, g.value(1+g.rng.IntN(5)))
	}
	for i := range g.rng.IntN(3) {
		add(fmt.Sprintf("x-after-%d", i), g.value(1+g.rng.IntN(5)))
	}
	return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
}

func yamlTarget(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node
}

func TestPlatinumConfigRewriteSurvivesAnyAliasShape(t *testing.T) {
	rng := rand.New(rand.NewPCG(3482, 9))
	cases := 0
	for i := range 200 {
		g := &platinumConfigShape{rng: rng}
		source, err := yaml.Marshal(g.document())
		if err != nil {
			t.Fatalf("case %d: encode generated config: %v", i, err)
		}
		var probe struct{}
		if yaml.Unmarshal(source, &probe) != nil {
			continue
		}
		cases++
		t.Run(fmt.Sprintf("case-%03d", i), func(t *testing.T) {
			checkPlatinumConfigRewrite(t, source)
		})
	}
	if cases < 150 {
		t.Fatalf("only %d of 200 generated configs parsed", cases)
	}
}

func checkPlatinumConfigRewrite(t *testing.T, source []byte) {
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
	check := func(step, broker string) {
		t.Helper()
		out.Reset()
		if err := app.Run(t.Context(), []string{"config", "show", "--provider", "local-container", "--json"}); err != nil {
			fail(step+": config show --provider local-container", err)
		}
		var shown struct {
			TTL string `json:"ttl"`
		}
		if err := json.Unmarshal([]byte(out.String()), &shown); err != nil || shown.TTL != "45m0s" {
			fail(step+": ttl", fmt.Errorf("ttl=%q err=%v", shown.TTL, err))
		}
		if broker != "" && !strings.Contains(out.String(), broker) {
			fail(step+": broker", fmt.Errorf("%s missing", broker))
		}
		out.Reset()
		err := app.Run(t.Context(), []string{"config", "show", "--provider", "platinum", "--json"})
		if err == nil || core.ExitCodeForError(err, 0) != 2 || !strings.Contains(err.Error(), "platinum.cpu:") {
			fail(step+": Platinum diagnostic", fmt.Errorf("err=%v", err))
		}
	}
	check("first load", "")
	for _, broker := range []string{"https://broker-1.example.test", "https://broker-2.example.test"} {
		out.Reset()
		if err := app.Run(t.Context(), []string{"config", "set-broker", "--url", broker}); err != nil {
			fail("config set-broker "+broker, err)
		}
		check("load after set-broker "+broker, broker)
	}
}

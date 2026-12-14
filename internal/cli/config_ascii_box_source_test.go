package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestAsciiBoxSourceConfig(t *testing.T) {
	clearConfigEnv(t)
	cfg := baseConfig()
	if cfg.AsciiBox.From != "" || cfg.AsciiBox.Environment != "" {
		t.Fatal("snapshot source must default to unset")
	}
	from, environment := "my-app-base", "ci"
	if err := applyFileConfig(&cfg, fileConfig{AsciiBox: &fileAsciiBoxConfig{From: &from, Environment: &environment}}); err != nil {
		t.Fatal(err)
	}
	view := configShowView(cfg)["asciiBox"].(map[string]any)
	if view["from"] != "my-app-base" || view["environment"] != "ci" {
		t.Fatalf("source config: %v", view)
	}
	var shown bytes.Buffer
	if err := writeConfigShowText(&shown, cfg); err != nil || !strings.Contains(shown.String(), "from=my-app-base environment=ci") {
		t.Fatalf("text config: %v", err)
	}
}

package cli

import (
	"flag"
	"gopkg.in/yaml.v3"
	"testing"
)

func TestSpritesKeepAwakeConfigOptIn(t *testing.T) {
	clearConfigEnv(t)
	cfg := baseConfig()
	if cfg.Sprites.KeepAwake {
		t.Fatal("keep-awake must default off")
	}
	var file fileSpritesConfig
	if err := yaml.Unmarshal([]byte("keepAwake: true\n"), &file); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Sprites.applyFile(&file); err != nil {
		t.Fatal(err)
	}
	if !cfg.Sprites.KeepAwake {
		t.Fatal("file opt-in ignored")
	}
	t.Setenv("CRABBOX_SPRITES_KEEP_AWAKE", "false")
	if _, err := cfg.Sprites.applyEnv(); err != nil {
		t.Fatal(err)
	}
	if cfg.Sprites.KeepAwake {
		t.Fatal("environment opt-out ignored")
	}
	fs := flag.NewFlagSet("sprites", flag.ContinueOnError)
	values := RegisterSpritesConfigFlags(fs, cfg.Sprites)
	if err := fs.Parse([]string{"--sprites-keep-awake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := values.Apply(&cfg.Sprites, fs); err != nil {
		t.Fatal(err)
	}
	if !cfg.Sprites.KeepAwake {
		t.Fatal("flag opt-in ignored")
	}
	fs = flag.NewFlagSet("sprites", flag.ContinueOnError)
	values = RegisterSpritesConfigFlags(fs, cfg.Sprites)
	if err := fs.Parse([]string{"--sprites-keep-awake=false"}); err != nil {
		t.Fatal(err)
	}
	if _, err := values.Apply(&cfg.Sprites, fs); err != nil {
		t.Fatal(err)
	}
	if cfg.Sprites.KeepAwake {
		t.Fatal("explicit flag opt-out ignored")
	}
}

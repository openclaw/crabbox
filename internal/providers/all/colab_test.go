package all

import (
	"flag"
	"io"
	"slices"
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

func TestColabRegistration(t *testing.T) {
	p := mustProvider(t, "colab")
	spec := p.Spec()
	if spec.Kind != core.ProviderKindDelegatedRun || spec.Coordinator != core.CoordinatorNever ||
		!slices.Equal(spec.Targets, []core.TargetSpec{{OS: core.TargetLinux}}) ||
		!spec.Features.Has(core.FeatureArchiveSync) || spec.Features.Has(core.FeatureSSH) ||
		spec.Features.Has(core.FeatureRunDownloads) || !spec.SyncGuardrailFullCandidate {
		t.Fatalf("unexpected Colab contract: %#v", spec)
	}
	if core.BaseConfig().Provider == spec.Name {
		t.Fatal("Colab must be opt-in")
	}
	for _, tc := range []struct {
		provider, arg string
		valid         bool
	}{
		{"colab", "", true},
		{"colab", "T4", true},
		{"colab", "L4", true},
		{"colab", "A100", true},
		{"colab", "H100", true},
		{"colab", "G4", true},
		{"colab", "unknown", false},
		{"modal", "L4", false},
	} {
		t.Run(tc.provider+"/"+tc.arg, func(t *testing.T) {
			cfg := core.BaseConfig()
			cfg.Provider = tc.provider
			fs := flag.NewFlagSet("run", flag.ContinueOnError)
			values := p.RegisterFlags(fs, cfg)
			if tc.arg != "" {
				if err := fs.Parse([]string{"--colab-gpu", tc.arg}); err != nil {
					t.Fatal(err)
				}
			}
			err := p.ApplyFlags(&cfg, fs, values)
			if tc.valid && cfg.Colab.GPU != tc.arg {
				t.Fatalf("GPU=%q want %q", cfg.Colab.GPU, tc.arg)
			}
			if (err == nil) != tc.valid || cfg.Provider != tc.provider {
				t.Fatalf("provider=%q err=%v", cfg.Provider, err)
			}
		})
	}
}

func TestColabRunAdmission(t *testing.T) {
	testutil.IsolateUserDirs(t)
	t.Chdir(t.TempDir())
	t.Setenv("CRABBOX_CONFIG", "")
	t.Setenv("CRABBOX_PROVIDER", "")
	t.Setenv("PATH", t.TempDir())
	app := core.App{Stdout: io.Discard, Stderr: io.Discard}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--colab-gpu", "L4"}, "no provider selected"},
		{[]string{"--provider", "colab", "--colab-gpu", "invalid"}, "--colab-gpu must be"},
	} {
		args := append([]string{"run", "--no-sync"}, tc.args...)
		err := app.Run(t.Context(), append(args, "--", "true"))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("run %v: got %v, want %q", tc.args, err, tc.want)
		}
	}
}

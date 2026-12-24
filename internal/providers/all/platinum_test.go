package all

import (
	"strings"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

func TestPlatinumEnvironmentErrorsFailOnlyPlatinum(t *testing.T) {
	testutil.IsolateUserDirs(t)
	t.Chdir(t.TempDir())
	t.Setenv("CRABBOX_CONFIG", "")
	t.Setenv("CRABBOX_PROVIDER", "")
	for _, tc := range []struct{ value, want string }{
		{"-1", "CRABBOX_PLATINUM_CPU must be non-negative"},
		{"abc", "CRABBOX_PLATINUM_CPU must be an integer"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("CRABBOX_PLATINUM_CPU", tc.value)
			var out strings.Builder
			app := core.App{Stdout: &out, Stderr: &out}
			for _, provider := range []string{"local-container", "hetzner"} {
				out.Reset()
				if err := app.Run(t.Context(), []string{"config", "show", "--provider", provider, "--json"}); err != nil {
					t.Errorf("config show --provider %s with CRABBOX_PLATINUM_CPU=%s: %v\n%s", provider, tc.value, err, out.String())
				}
			}
			for _, args := range [][]string{
				{"config", "show", "--provider", "platinum", "--json"},
				{"run", "--provider", "platinum", "--no-sync", "--", "true"},
			} {
				err := app.Run(t.Context(), args)
				if err == nil || !strings.Contains(err.Error(), tc.want) || core.ExitCodeForError(err, 0) != 2 {
					t.Errorf("%v with CRABBOX_PLATINUM_CPU=%s: err=%v, want exit 2 %q", args, tc.value, err, tc.want)
				}
			}
		})
	}
}

package external

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestExternalMacOSReadinessRejectsToolShims(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX guest readiness")
	}
	for _, broken := range []string{"", "python3", "git"} {
		t.Run("broken="+broken, func(t *testing.T) {
			tools := t.TempDir()
			for _, tool := range []string{"bash", "python3", "git", "rsync", "tar"} {
				code := 0
				if tool == broken {
					code = 1
				}
				if err := os.WriteFile(filepath.Join(tools, tool), []byte(fmt.Sprintf("#!/bin/sh\nexit %d\n", code)), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sh", "-c", externalDefaultReadyCheckForTarget(core.TargetMacOS, ""))
			cmd.Env = []string{"PATH=" + tools}
			out, err := cmd.CombinedOutput()
			if (err == nil) != (broken == "") {
				t.Fatalf("broken=%q: err=%v output=%s", broken, err, out)
			}
		})
	}
}

package platinum

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShellLauncherGivesCommandsEOFOnStdin(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	shOnly := t.TempDir()
	for _, tool := range []string{"sh", "cat"} {
		target, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not available", tool)
		}
		if err := os.Symlink(target, filepath.Join(shOnly, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, path string }{
		{"default PATH", os.Getenv("PATH")},
		{"sh fallback without bash", shOnly},
	} {
		for _, source := range []string{"cat; echo done", "exec cat", "read line || echo eof"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				argv := shellArgv(source)
				argv[0] = sh
				cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
				cmd.Env = []string{"PATH=" + tc.path}
				stdin, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer stdin.Close()
				out, err := cmd.CombinedOutput()
				if ctx.Err() != nil {
					t.Fatalf("command waited for stdin EOF: %q", out)
				}
				if err != nil {
					t.Fatalf("err=%v out=%q", err, out)
				}
				if source != "exec cat" && !strings.Contains(string(out), "done") && !strings.Contains(string(out), "eof") {
					t.Fatalf("out=%q", out)
				}
			})
		}
	}
}

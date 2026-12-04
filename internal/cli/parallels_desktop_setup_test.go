package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParallelsMacOSDesktopSetupVerifiesReadinessAfterActivationFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX guest script")
	}
	for _, accountCredentials := range []bool{false, true} {
		for _, test := range []struct {
			name       string
			failOption string
			listener   bool
			wantReady  bool
		}{
			{name: "healthy", listener: true, wantReady: true},
			{name: "activation warning", failOption: "-activate", listener: true, wantReady: true},
			{name: "activation warning without listener", failOption: "-activate"},
			{name: "no listener"},
			{name: "access policy failure", failOption: "-allowAccessFor", listener: true},
			{name: "user access failure", failOption: "-access", listener: true},
			{name: "restart failure", failOption: "-restart", listener: true},
		} {
			t.Run(fmt.Sprintf("account=%t/%s", accountCredentials, test.name), func(t *testing.T) {
				root := t.TempDir()
				tools := filepath.Join(root, "bin")
				if err := os.Mkdir(tools, 0o755); err != nil {
					t.Fatal(err)
				}
				writeExecutable(t, filepath.Join(tools, "kickstart"), `#!/bin/sh
for option do
  if [ "$option" = "$FAIL_OPTION" ]; then exit 1; fi
done
`)
				writeExecutable(t, filepath.Join(tools, "nc"), "#!/bin/sh\n[ \"$LISTENER\" = true ]\n")
				writeExecutable(t, filepath.Join(tools, "jot"), "#!/bin/sh\nprintf '1\\n2\\n'\n")
				writeExecutable(t, filepath.Join(tools, "sleep"), "#!/bin/sh\nexit 0\n")
				writeExecutable(t, filepath.Join(tools, "noop"), "#!/bin/sh\nexit 0\n")
				script := strings.NewReplacer(
					"/var/db/crabbox", filepath.Join(root, "state"),
					"/etc/sudoers.d", filepath.Join(root, "sudoers"),
					"/System/Library/CoreServices/RemoteManagement/ARDAgent.app/Contents/Resources/kickstart", filepath.Join(tools, "kickstart"),
					"/usr/bin/defaults", filepath.Join(tools, "noop"),
					"/bin/launchctl", filepath.Join(tools, "noop"),
					"/usr/sbin/visudo", filepath.Join(tools, "noop"),
				).Replace(parallelsMacOSDesktopSetupScript(accountCredentials))
				cmd := exec.Command("/bin/sh", "-s")
				cmd.Stdin = strings.NewReader("set -eu\nuser=runner\n" + script)
				cmd.Env = append(os.Environ(), "PATH="+tools+":/usr/bin:/bin", "FAIL_OPTION="+test.failOption, fmt.Sprintf("LISTENER=%t", test.listener))
				out, err := cmd.CombinedOutput()
				if (err == nil) != test.wantReady {
					t.Fatalf("ready=%t, want %t: %v\n%s", err == nil, test.wantReady, err, out)
				}
				_, markerErr := os.Stat(filepath.Join(root, "state", "vnc.console"))
				if test.wantReady && markerErr != nil || !test.wantReady && !os.IsNotExist(markerErr) {
					t.Fatalf("unexpected readiness marker: %v", markerErr)
				}
				if !test.listener && !strings.Contains(string(out), "no VNC listener") {
					t.Fatalf("missing listener diagnostic: %s", out)
				}
			})
		}
	}
}

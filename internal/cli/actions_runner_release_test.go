package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestActionsRunnerRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX gh fixture")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FIXTURE_DENIED", "private")
	script := `#!/bin/sh
set -eu
test -z "${FIXTURE_DENIED:-}"
test "$*" = "api --hostname github.com repos/actions/runner/releases/$EXPECTED"
printf '%s' "$METADATA"
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := `{"tag_name":"v2.337.0","assets":[`
	for _, platform := range []string{"linux", "win"} {
		for _, arch := range []string{"x64", "arm64"} {
			suffix := map[string]string{"linux": "tar.gz", "win": "zip"}[platform]
			metadata += fmt.Sprintf(`{"name":"actions-runner-%s-%s-2.337.0.%s","digest":"sha256:%s"},`, platform, arch, suffix, strings.Repeat("A", 64))
		}
	}
	t.Setenv("METADATA", metadata+`{"name":"other"}]}`)
	for _, tc := range []struct {
		machine, version, archive string
		windows                   bool
	}{
		{"x86_64", "latest", "actions-runner-linux-x64-2.337.0.tar.gz", false},
		{"aarch64", "2.337.0", "actions-runner-linux-arm64-2.337.0.tar.gz", false},
		{"AMD64", "", "actions-runner-win-x64-2.337.0.zip", true},
		{"ARM64", "2.337.0", "actions-runner-win-arm64-2.337.0.zip", true},
	} {
		target := SSHTarget{TargetOS: targetLinux, ChildEnvDenylist: []string{"FIXTURE_DENIED"}}
		if tc.windows {
			target.TargetOS = targetWindows
			target.WindowsMode = windowsModeNormal
		}
		t.Setenv("EXPECTED", "latest")
		if tc.version == "2.337.0" {
			t.Setenv("EXPECTED", "tags/v2.337.0")
		}
		got, err := resolveActionsRunnerRelease(t.Context(), target, tc.version, tc.machine)
		if err != nil || got.version != "2.337.0" || got.archive != tc.archive || got.digest != strings.Repeat("a", 64) || !strings.Contains(got.archive, "-"+got.arch+"-") {
			t.Fatalf("%v: got %+v, %v", tc, got, err)
		}
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	if _, err := resolveActionsRunnerRelease(ctx, SSHTarget{}, "latest", "AMD64"); err == nil || !strings.Contains(err.Error(), "metadata timed out") {
		t.Fatalf("expired lookup: %v", err)
	}
	for _, machine := range []string{"", "armv7"} {
		if _, err := resolveActionsRunnerRelease(t.Context(), SSHTarget{}, "latest", machine); err == nil || !strings.Contains(err.Error(), "architecture") {
			t.Fatalf("unsupported machine %q: %v", machine, err)
		}
	}
}

func TestActionsRunnerReleaseLookupErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX gh fixture")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
echo "gh: fixture-private $FIXTURE_REASON" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ version, reason, want string }{
		{"2.999.0", "(HTTP 404)", "Check the requested version"},
		{"latest", "HTTP 404", "Check published releases"},
		{"", "(HTTP 401)", "gh auth status"},
		{"2.337.0", "(HTTP 403)", "access and API rate limits"},
		{"latest", "(HTTP 429)", "rate limit resets"},
		{"latest", "(HTTP 503)", "GitHub service status"},
		{"latest", "connection refused", "connectivity"},
	} {
		t.Setenv("FIXTURE_REASON", tc.reason)
		_, err := resolveActionsRunnerRelease(t.Context(), SSHTarget{}, tc.version, "amd64")
		if err == nil || ExitCodeForError(err, 0) != 7 || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "fixture-private") {
			t.Errorf("lookup %q %q: %v", tc.version, tc.reason, err)
			continue
		}
		if status := strings.Trim(tc.reason, "()"); strings.HasPrefix(status, "HTTP ") && !strings.Contains(err.Error(), status) {
			t.Errorf("missing %q: %v", status, err)
		}
	}
}

func TestActionsRunnerReleaseRejectsInvalidMetadata(t *testing.T) {
	const name = "actions-runner-linux-x64-2.337.0.tar.gz"
	asset := fmt.Sprintf(`{"name":%q,"digest":"sha256:%s"}`, name, strings.Repeat("b", 64))
	wrap := func(assets string) string { return `{"tag_name":"v2.337.0","assets":[` + assets + `]}` }
	for label, data := range map[string]string{
		"invalid":   "private",
		"mismatch":  strings.Replace(wrap(asset), "v2.337.0", "v2.336.0", 1),
		"no match":  wrap(strings.Replace(asset, "linux", "win", 1)),
		"duplicate": wrap(asset + "," + asset),
		"algorithm": wrap(strings.Replace(asset, "sha256:", "sha512:", 1)),
		"short":     wrap(strings.Replace(asset, "sha256:b", "sha256:", 1)),
		"bad hex":   wrap(strings.Replace(asset, "sha256:b", "sha256:x", 1)),
	} {
		if _, err := selectActionsRunnerRelease(data, "2.337.0", "x64", false); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("%s: %v", label, err)
		}
	}
}

package colab

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Emulate the 0.8.1 interface, including account-wide unnamed assignments
// and "new" writing the endpoint only to the private session store.
func fakeCLI(t *testing.T) *transport {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake CLI")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CRABBOX_COLAB_IDENTITY", filepath.Join(dir, "testkey.pub"))
	fakeFile(t, "testkey.pub", "fixture")
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("PYTHONPATH", "untrusted")
	const script = `#!/bin/sh
set -eu
test -z "${PYTHONPATH-}" || exit 60
test "$1" = --config
cfg=$2
shift 2
echo "$*" >> "$HOME/log"
row() { echo "[$1] $2 | Hardware: CPU | Shape: Standard | Variant: DEFAULT"; }
case "$1" in
usage)
 if test -e "$HOME/failed"; then echo private-info >&2; exit 1; fi
 balance=1.25
 if test -e "$HOME/balance"; then read -r balance < "$HOME/balance"; fi
 echo "Current balance: $balance compute units"
 echo "Usage rate: 0.00/hr"
 if test -e "$HOME/nonempty"; then echo "Active assignments: 1"; else echo "Active assignments: 0"; fi;;
sessions)
 if test -f "$HOME/prune"; then : > "$cfg"; echo '[colab] Pruned 1 stale local session(s).'; echo '[colab] No active sessions found on server.'; exit 0; fi
 if test -f "$HOME/offline" && test -f "$HOME/stopped";then exit 1;fi
 if test -e "$HOME/list"; then while read -r line; do echo "$line"; done < "$HOME/list"; exit; fi
 if test -s "$cfg"; then row lease cpu-example
 elif test -e "$HOME/orphan"; then row '?' cpu-example
 else echo '[colab] No active sessions found on server.'; fi;;
new)
 test "$2 $3" = "-s lease"
 echo '{"lease":{"name":"lease","endpoint":"cpu-example","token":"private-info"}}' > "$cfg"
 echo '[colab] Session READY.';;
stop)
 test "$*" = "stop -s cpu-example"
 : > "$HOME/stopped"
 : > "$cfg";;
upload) test "$2 $3 $4" = "-s lease --" && test "$5" = "$HOME/file name" && test "$6" = archive;;
ssh)
 test "$2 $3 $4" = "-s lease --identity" && test "$5" = "$HOME/testkey.pub" && test "$6" = "--"
 test "$7" = printf && test "$8" = 'a b' && test "$9" = '--rm'
 echo out; echo err >&2; exit 19;;
*) exit 61;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "colab"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	tr, err := newTransport()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	return tr
}

func fakeFile(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), name), []byte(body+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTransportPreflight(t *testing.T) {
	tr := fakeCLI(t)
	ctx := t.Context()
	if err := tr.preflight(ctx); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"0.00", "-1.00", "NaN", "Inf", "bad"} {
		fakeFile(t, "balance", v)
		if tr.preflight(ctx) == nil {
			t.Errorf("accepted %q", v)
		}
	}
	fakeFile(t, "failed", "")
	if err := tr.preflight(ctx); err == nil || strings.Contains(err.Error(), "private-info") {
		t.Fatalf("auth failure: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(tr.preflight(canceled), context.Canceled) {
		t.Error("lost cancellation")
	}
}

func TestTransportLifecycle(t *testing.T) {
	tr := fakeCLI(t)
	ctx := t.Context()
	if err := tr.preflight(ctx); err != nil {
		t.Fatal(err)
	}
	ep, err := tr.create(ctx, "lease", "T4")
	if err != nil || ep != "cpu-example" {
		t.Fatalf("created %q: %v", ep, err)
	}
	if _, err := tr.create(ctx, "lease", ""); err == nil {
		t.Error("overwrote existing lease")
	}
	if err := tr.upload(ctx, "lease", ep, filepath.Join(os.Getenv("HOME"), "file name"), "archive"); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	rc, err := tr.exec(ctx, "lease", ep, []string{"printf", "a b", "--rm"}, &out, &errout)
	if err != nil || rc != 19 || out.String() != "out\n" || errout.String() != "err\n" {
		t.Fatalf("exec %d %v %q %q", rc, err, out.String(), errout.String())
	}
	if _, err := tr.exec(ctx, "lease", ep, nil, io.Discard, io.Discard); err == nil {
		t.Error("accepted empty command")
	}
	if err := tr.stop(ctx, "lease", ep); err != nil {
		t.Fatal(err)
	}
	if ok, err := tr.exists(ctx, "lease", ep); err != nil || ok {
		t.Fatalf("still active: %v %v", ok, err)
	}
	log, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "log"))
	if err != nil || strings.Count(string(log), "new ") != 1 || !strings.Contains(string(log), "new -s lease --gpu T4") || strings.Count(string(log), "ssh ") != 1 {
		t.Fatalf("unexpected commands: %s %v", log, err)
	}
}

func TestTransportRefusesAmbiguousState(t *testing.T) {
	tr := fakeCLI(t)
	ctx := t.Context()
	if _, err := tr.create(ctx, "../escape", ""); err == nil {
		t.Fatal("accepted path")
	}
	if _, err := tr.create(ctx, "lease", ""); err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{"unknown format", "[lease] wrong | Hardware: CPU | Shape: Standard | Variant: DEFAULT", "[?] cpu-example | Hardware: CPU | Shape: Standard | Variant: DEFAULT"} {
		fakeFile(t, "list", row)
		if tr.stop(ctx, "lease", "cpu-example") == nil || tr.upload(ctx, "lease", "cpu-example", "file", "dest") == nil {
			t.Fatalf("accepted %q", row)
		}
		if _, err := tr.exec(ctx, "lease", "cpu-example", []string{"true"}, nil, nil); err == nil {
			t.Fatal("executed without binding")
		}
	}
	log, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "log"))
	if err != nil || strings.Contains(string(log), "stop ") || strings.Contains(string(log), "ssh ") || strings.Contains(string(log), "upload ") {
		t.Fatalf("unexpected side effects: %s %v", log, err)
	}
}

func TestTransportRequiresStopConfirmation(t *testing.T) {
	tr := fakeCLI(t)
	ep, err := tr.create(t.Context(), "lease", "")
	if err != nil {
		t.Fatal(err)
	}
	fakeFile(t, "orphan", "")
	if err := tr.stop(t.Context(), "lease", ep); err == nil {
		t.Fatal("accepted orphaned endpoint")
	}
}

func TestTransportNoAdoption(t *testing.T) {
	tr := fakeCLI(t)
	fakeFile(t, "orphan", "")
	if ep, err := tr.create(t.Context(), "lease", ""); err == nil || ep != "" {
		t.Fatal("adopted existing account assignment")
	}
}

func TestTransportRejectsWorkspaceBinary(t *testing.T) {
	tr := fakeCLI(t)
	root := t.TempDir()
	t.Chdir(root)
	if err := os.WriteFile(filepath.Join(root, "colab"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	if _, err := newTransport(); err == nil {
		t.Fatal("accepted workspace executable")
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	if err := tr.preflight(t.Context()); err != nil {
		t.Fatalf("did not retain pinned binary: %v", err)
	}
}

func TestTransportInconsistentEmptyList(t *testing.T) {
	tr := fakeCLI(t)
	fakeFile(t, "nonempty", "")
	if err := tr.stop(t.Context(), "lease", "cpu-example"); err == nil {
		t.Fatal("confirmed stop on inconsistent inventory")
	}
}

func TestTransportRejectsSymlinkStore(t *testing.T) {
	tr := fakeCLI(t)
	if err := os.Symlink(tr.binary, tr.config("lease")); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.exists(t.Context(), "lease", "cpu-example"); err == nil {
		t.Fatal("followed symlink to unrelated session file")
	}
}

func TestMissingBeforeStopIsNotProof(t *testing.T) {
	tr := fakeCLI(t)
	ep, err := tr.create(t.Context(), "lease", "")
	if err != nil {
		t.Fatal(err)
	}
	fakeFile(t, "list", "[colab] No active sessions found on server.")
	if tr.stop(t.Context(), "lease", ep) == nil {
		t.Fatal("missing assignment incorrectly confirmed as released")
	}
	if _, err = os.Stat(tr.config("lease")); err != nil {
		t.Fatal(err)
	}
}

func TestNoIdentityBeforeAllocation(t *testing.T) {
	tr := fakeCLI(t)
	t.Setenv("CRABBOX_COLAB_IDENTITY", "")
	if err := tr.preflight(t.Context()); err == nil {
		t.Fatal("missing identity accepted")
	}
}

func TestInventoryPreservesBinding(t *testing.T) {
	tr := fakeCLI(t)
	ep, err := tr.create(t.Context(), "lease", "")
	if err != nil {
		t.Fatal(err)
	}
	fakeFile(t, "prune", "")
	if ok, err := tr.exists(t.Context(), "lease", ep); err != nil || ok {
		t.Fatalf("unexpected inventory: %v %v", ok, err)
	}
	if err := os.Remove(filepath.Join(os.Getenv("HOME"), "prune")); err != nil {
		t.Fatal(err)
	}
	if err := tr.stop(t.Context(), "lease", ep); err != nil {
		t.Fatal(err)
	}
}
func TestRetryAfterStopAcknowledged(t *testing.T) {
	tr := fakeCLI(t)
	ep, err := tr.create(t.Context(), "lease", "")
	if err != nil {
		t.Fatal(err)
	}
	fakeFile(t, "offline", "")
	if tr.stop(t.Context(), "lease", ep) == nil {
		t.Fatal("accepted unconfirmed stop")
	}
	if err := os.Remove(filepath.Join(os.Getenv("HOME"), "offline")); err != nil {
		t.Fatal(err)
	}
	if tr.stop(t.Context(), "lease", "cpu-other") == nil {
		t.Fatal("accepted unrelated receipt")
	}
	retry := *tr
	if err := retry.stop(t.Context(), "lease", ep); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "log"))
	if err != nil || strings.Count(string(log), "stop -s ") != 1 {
		t.Fatal("expected exactly one stop")
	}
}

func TestSupportedHosts(t *testing.T) {
	if !supportedHost("linux") || !supportedHost("darwin") || supportedHost("windows") {
		t.Fatal("unexpected Colab host support")
	}
	if !supportedHost(runtime.GOOS) {
		if _, err := newTransport(); err == nil || !strings.Contains(err.Error(), "Linux or macOS") {
			t.Fatalf("unexpected startup result: %v", err)
		}
	}
}

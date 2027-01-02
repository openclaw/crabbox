package cli

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPreparedMachineBootstrapOnlyChecksReadiness(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SSH fixture")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nfor remote; do :; done\nprintf '%s\\n' \"$remote\" >> \"$CRABBOX_TEST_BOOTSTRAP_CALLS\"\n[ \"$remote\" = prepared-tools-ready ]\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CRABBOX_TEST_BOOTSTRAP_CALLS", calls)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.TargetOS = targetMacOS
	target := SSHTarget{Host: host, Port: port, User: "fixture", TargetOS: targetMacOS, ReadyCheck: "prepared-tools-ready", SkipMachineBootstrap: true, DisableHostKeyChecking: true, NoControlMaster: true}
	if err := bootstrapPreparedManagedWindowsDesktop(context.Background(), cfg, &target, target, "", io.Discard); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(out)) != "prepared-tools-ready" {
		t.Fatalf("unexpected privileged or platform bootstrap: %s", out)
	}
}

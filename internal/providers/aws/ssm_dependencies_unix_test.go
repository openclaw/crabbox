//go:build darwin || linux

package aws

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestAWSSSMConnectionRequiresPrivateTokenHandoff(t *testing.T) {
	for _, test := range []struct {
		name, cliVersion, pluginVersion, want string
	}{
		{"supported", "2.27.0", "1.2.764.0", ""},
		{"newer", "2.33.5", "1.2.800.0", ""},
		{"old CLI", "2.17.0", "1.2.764.0", "AWS CLI v2"},
		{"CLI v1", "1.42.0", "1.2.764.0", "AWS CLI v2"},
		{"old plugin exposes token on argv", "2.27.0", "1.2.497.0", "Session Manager plugin"},
		{"malformed plugin", "2.27.0", "not-a-version", "Session Manager plugin"},
		{"plugin with extra stdout", "2.27.0", "1.2.764.0 unexpected", "Session Manager plugin"},
		{"missing plugin", "2.27.0", "", "Session Manager plugin"},
		{"missing CLI", "", "1.2.764.0", "AWS CLI v2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.cliVersion != "" {
				writeSSMVersionTool(t, dir, "aws", "aws-cli/"+test.cliVersion+" Python/3.13")
			}
			if test.pluginVersion != "" {
				writeSSMVersionTool(t, dir, "session-manager-plugin", test.pluginVersion)
			}
			t.Setenv("PATH", dir)
			target := awsSSHTarget(core.Config{AWSSSHTransport: core.AWSSSHTransportSSM}, core.Server{CloudID: "i-0123456789abcdef0"}, "")
			if target.PrepareConnection == nil {
				t.Fatal("SSM connection has no dependency gate before starting a session")
			}
			err := target.PrepareConnection(t.Context())
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("dependency check=%v, want %q", err, test.want)
			}
		})
	}
}

func TestAWSSSMDependencyFailurePrecedesProvisioning(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	called := false
	prior := newAWSClient
	newAWSClient = func(context.Context, core.Config) (awsClient, error) {
		called = true
		return nil, errors.New("must not reach AWS")
	}
	t.Cleanup(func() { newAWSClient = prior })
	backend := NewAWSLeaseBackend(core.ProviderSpec{}, core.Config{AWSSSHTransport: core.AWSSSHTransportSSM}, core.Runtime{Stderr: io.Discard}).(*awsLeaseBackend)
	_, err := backend.Acquire(t.Context(), core.AcquireRequest{})
	if err == nil || !strings.Contains(err.Error(), "AWS CLI v2") || called {
		t.Fatalf("dependency rejection=%v, AWS client created=%v", err, called)
	}
}

func TestAWSSSMDependencyCheckHonorsCancellation(t *testing.T) {
	dir := t.TempDir()
	writeSSMVersionTool(t, dir, "session-manager-plugin", "1.2.764.0")
	if err := os.WriteFile(filepath.Join(dir, "aws"), []byte("#!/bin/sh\nwhile :; do :; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	target := awsSSHTarget(core.Config{AWSSSHTransport: core.AWSSSHTransportSSM}, core.Server{CloudID: "i-0123456789abcdef0"}, "")
	if target.PrepareConnection == nil {
		t.Fatal("SSM connection has no dependency gate")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := target.PrepareConnection(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dependency cancellation=%v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("dependency cancellation took %s", elapsed)
	}
}

func writeSSMVersionTool(t *testing.T, dir, name, version string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nprintf '%s\\n' '"+version+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestAWSSSMPinnedPathsRejectLineBreaks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "unsafe\npath")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSSMVersionTool(t, dir, "aws", "aws-cli/2.27.0")
	writeSSMVersionTool(t, dir, "session-manager-plugin", "1.2.764.0")
	t.Setenv("PATH", dir)
	if _, err := resolveAWSSSMExecutables(); err == nil || !strings.Contains(err.Error(), "executable paths") {
		t.Fatalf("path check: %v", err)
	}
}

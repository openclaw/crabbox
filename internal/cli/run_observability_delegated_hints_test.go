package cli

import (
	"strings"
	"testing"
	"time"
)

// TestDelegatedRunFailureHintsUseProviderCommands: a delegated provider may supply its own rerun and stop commands
// for a sandbox kept by --keep-on-failure (Platinum names its endpoint); without them the generic commands print.
func TestDelegatedRunFailureHintsUseProviderCommands(t *testing.T) {
	req := RunRequest{KeepOnFailure: true}
	var generic, custom strings.Builder
	shouldStop := true
	HandleDelegatedRunFailure(&generic, req, "example", "ex_1", "quiet-river", time.Minute, time.Hour, true, &shouldStop)
	if shouldStop || !strings.Contains(generic.String(), "rerun: crabbox run --provider example --id quiet-river -- <command>\n") ||
		!strings.Contains(generic.String(), "stop: crabbox stop --provider example quiet-river\n") {
		t.Fatalf("generic hints (shouldStop=%t):\n%s", shouldStop, generic.String())
	}
	shouldStop = true
	hints := DelegatedRunHints{
		Rerun: "crabbox run --provider example --example-url 'https://e.test' --id 'quiet-river' -- <command>",
		Stop:  "crabbox stop --provider example --example-url 'https://e.test' --id 'quiet-river'",
	}
	HandleDelegatedRunFailureWithHints(&custom, req, "example", "ex_1", "quiet-river", time.Minute, time.Hour, true, &shouldStop, hints)
	if shouldStop || !strings.Contains(custom.String(), "rerun: "+hints.Rerun+"\n") || !strings.Contains(custom.String(), "stop: "+hints.Stop+"\n") ||
		strings.Count(custom.String(), "\n") != strings.Count(generic.String(), "\n") {
		t.Fatalf("provider hints (shouldStop=%t):\n%s", shouldStop, custom.String())
	}
}

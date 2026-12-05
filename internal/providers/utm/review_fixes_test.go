package utm

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func TestContinuingAccessSharesReadinessBudget(t *testing.T) {
	for _, mode := range []string{"resolve", "exec", "restore"} {
		t.Run(mode, func(t *testing.T) {
			b, _, lease, repo := checkpointSetup(t)
			var captured core.NativeCheckpointCreateResult
			var err error
			if mode == "restore" {
				captured, _, err = captureFixture(t, b, lease)
				if err != nil {
					t.Fatal(err)
				}
			} else if err = b.control(t.Context(), "start", lease.Server.CloudID); err != nil {
				t.Fatal(err)
			}
			b.cfg.UTM.StartupTimeout = 10 * time.Second
			probed := false
			waitForSSHReady = func(ctx context.Context, _ *core.SSHTarget, _ io.Writer, _ string, _ time.Duration) error {
				probed = true
				deadline, ok := ctx.Deadline()
				if !ok || deadline.After(time.Now().Add(b.cfg.UTM.StartupTimeout)) {
					t.Errorf("%s did not carry one startup deadline into SSH: %v, set=%t", mode, deadline, ok)
				}
				return nil
			}
			switch mode {
			case "resolve":
				_, err = b.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, Repo: repo})
			case "exec":
				claim, readErr := core.ReadLeaseClaim(lease.LeaseID)
				if readErr != nil {
					t.Fatal(readErr)
				}
				_, err = b.ResolveExecLeaseUnderClaim(t.Context(), core.ResolveRequest{ID: lease.LeaseID, Repo: repo}, claim)
			case "restore":
				_, err = b.restoreCheckpoint(t.Context(), restoreFixture(b, lease, repo, captured))
			}
			if err != nil || !probed {
				t.Fatalf("mode=%s probed=%t error=%v", mode, probed, err)
			}
		})
	}
}

func TestCheckpointRejectsPersistedAppleGuestMismatch(t *testing.T) {
	b, f, lease, _ := checkpointSetup(t)
	r, err := b.lookup(lease.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := findVM(f.control.vms, r.VMID)
	if !ok {
		t.Fatal("missing fixture VM")
	}
	v.Backend = "apple"
	v.Configuration.Networks = []network{{Mode: "shared", Address: r.MAC}}
	path := f.control.bundlePath(r.VMID)
	for _, guestOS := range []string{"macOS", "Linux"} {
		doc := map[string]any{
			"Backend": "Apple", "Information": bundleInformation{UUID: r.VMID, Name: v.Name, Notes: r.marker()},
			"System":  map[string]any{"Architecture": "aarch64", "Boot": map[string]any{"OperatingSystem": guestOS}},
			"Network": []bundleNetwork{{Mode: "Shared", MacAddress: r.MAC, PortForward: []map[string]any{}}},
		}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = b.checkpointConfig(t.Context(), r, v)
		if (err == nil) != (guestOS == "macOS") {
			t.Fatalf("guest=%s error=%v", guestOS, err)
		}
	}
}

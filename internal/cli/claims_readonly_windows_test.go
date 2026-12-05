//go:build windows

package cli

import (
	"encoding/json"
	"os"
	"testing"
)

func TestClaimsListWindowsFileSystems(t *testing.T) {
	fileSystems := []struct{ name, root string }{
		{"ntfs", os.Getenv("CRABBOX_TEST_CLAIMS_NTFS_ROOT")},
		{"refs", os.Getenv("CRABBOX_TEST_CLAIMS_REFS_ROOT")},
	}
	if fileSystems[0].root == "" && fileSystems[1].root == "" {
		fileSystems = []struct{ name, root string }{{name: "default"}}
	}
	for _, fileSystem := range fileSystems {
		if fileSystem.root == "" && fileSystem.name != "default" {
			continue
		}
		t.Run(fileSystem.name, func(t *testing.T) {
			state, err := os.MkdirTemp(fileSystem.root, "crabbox-claims-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(state); err != nil {
					t.Error(err)
				}
			})
			t.Setenv("XDG_STATE_HOME", state)
			const leaseID = "cbx_012345abcdef"
			writeClaimsListFixture(t, leaseID+".json", leaseClaim{LeaseID: leaseID, Provider: "hyperv"})
			stdout, stderr, err := runClaimsList(t, "--json")
			if err != nil {
				t.Fatalf("claims list: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
			}
			var output localClaimsListOutput
			if err := json.Unmarshal([]byte(stdout), &output); err != nil {
				t.Fatal(err)
			}
			if len(output.Claims) != 1 || output.Claims[0].LeaseID != leaseID || len(output.Problems) != 0 {
				t.Fatalf("unexpected inventory: %s", stdout)
			}
		})
	}
}

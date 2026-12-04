package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestFreshMacOSPlainManifestPruneNeedsNoPythonOrGit(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("native macOS stock-tool compatibility")
	}
	workdir := t.TempDir()
	token := "0123456789abcdef0123456789abcdef"
	mustWriteTestFile(t, filepath.Join(workdir, ".crabbox", "sync-manifest"), "keep.txt\x00stale.txt\x00")
	mustWriteTestFile(t, filepath.Join(workdir, ".crabbox", remoteSyncPendingManifestName(token)), "keep.txt\x00")
	mustWriteTestFile(t, filepath.Join(workdir, ".crabbox", remoteSyncPendingDeletedName(token)), "")
	mustWriteTestFile(t, filepath.Join(workdir, "keep.txt"), "keep")
	mustWriteTestFile(t, filepath.Join(workdir, "stale.txt"), "stale")
	mustWriteTestFile(t, filepath.Join(workdir, "unmanaged.txt"), "unmanaged")
	command := remotePruneSyncManifestForTargetMode(SSHTarget{TargetOS: targetMacOS}, workdir, token, true)
	cmd := exec.Command("/bin/sh", "-c", command)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stock macOS plain-manifest prune failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(workdir, "stale.txt")); !os.IsNotExist(err) {
		t.Fatal("managed stale file was not pruned")
	}
	for _, path := range []string{"keep.txt", "unmanaged.txt"} {
		if _, err := os.Stat(filepath.Join(workdir, path)); err != nil {
			t.Fatal("prune removed a preserved file")
		}
	}
}

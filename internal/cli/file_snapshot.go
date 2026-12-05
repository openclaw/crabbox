package cli

import (
	"os"
	"runtime"
)

type windowsFullFileID struct {
	Volume uint64
	ID     [16]byte
}

type windowsSnapshotInfo struct {
	os.FileInfo
	identity windowsFullFileID
}

func sameFileSnapshotIdentity(left, right os.FileInfo) bool {
	leftWindows, leftOK := left.(windowsSnapshotInfo)
	rightWindows, rightOK := right.(windowsSnapshotInfo)
	if leftOK || rightOK || runtime.GOOS == "windows" {
		// ReFS requires the full 128-bit FileIdInfo identity. Mixing Go directory
		// enumeration IDs with legacy handle IDs can reject the same file.
		return leftOK && rightOK && leftWindows.identity == rightWindows.identity
	}
	return os.SameFile(left, right)
}

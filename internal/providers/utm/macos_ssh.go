package utm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func macOSKeyDir(r record) (string, error) {
	if r.LeaseID == "" || strings.ContainsAny(r.LeaseID, "/\\.\x00") {
		return "", fmt.Errorf("invalid UTM lease key identity")
	}
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "keys-"+r.LeaseID), nil
}

// Reinstall only the already-recorded public host key in a provider-owned file.
// This callback also repairs a missing pin before subsequent workload connections.
func (b *backend) pinMacOSHostKey(r record) error {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(r.SSHHostKey))
	if err != nil || len(options) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return fmt.Errorf("UTM stored SSH host key is invalid")
	}
	dir, err := macOSKeyDir(r)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("UTM generated key directory is unavailable or unsafe")
	}
	f, err := os.CreateTemp(dir, ".known-hosts-")
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	_, writeErr := f.WriteString(knownhosts.Line([]string{"crabbox-utm-" + r.LeaseID}, key) + "\n")
	syncErr := f.Sync()
	closeErr := f.Close()
	for _, err := range []error{writeErr, syncErr, closeErr} {
		if err != nil {
			return err
		}
	}
	if err = os.Rename(path, filepath.Join(dir, "known_hosts")); err != nil {
		return err
	}
	return syncDir(dir)
}

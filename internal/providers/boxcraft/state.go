package boxcraft

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const (
	recordVersion = 1
	namePrefix    = "crabbox-boxcraft-"

	stateCloning  = "cloning"
	stateCreated  = "created"
	stateStarted  = "started"
	stateReady    = "ready"
	stateRecovery = "recovery"
	stateDeleting = "deleting"
)

type record struct {
	Version        int               `json:"version"`
	LeaseID        string            `json:"leaseId"`
	Slug           string            `json:"slug"`
	Library        string            `json:"library"`
	Template       string            `json:"template"`
	OwnedName      string            `json:"ownedName"`
	MachineID      string            `json:"machineId,omitempty"`
	KnownFolders   []string          `json:"knownFolders,omitempty"`
	Port           int               `json:"port"`
	User           string            `json:"user"`
	SSHKey         string            `json:"sshKey"`
	SSHHostKey     string            `json:"sshHostKey,omitempty"`
	GuestMachineID string            `json:"guestMachineId,omitempty"`
	WorkRoot       string            `json:"workRoot"`
	State          string            `json:"state"`
	Keep           bool              `json:"keep"`
	Created        time.Time         `json:"created"`
	Labels         map[string]string `json:"labels"`
}

func (r record) validate() error {
	token, named := strings.CutPrefix(r.OwnedName, namePrefix)
	valid := r.Version == recordVersion && core.IsCanonicalLeaseID(r.LeaseID) && named && len(token) == 32 &&
		filepath.IsAbs(r.Library) && filepath.IsAbs(r.SSHKey) && uuidPattern.MatchString(r.Template) && r.Port >= 1024 && r.Port <= 65535
	if !valid {
		return core.Exit(5, "invalid BoxCraft ownership record for lease %q", r.LeaseID)
	}
	if r.MachineID != "" && (!uuidPattern.MatchString(r.MachineID) || r.MachineID == r.Template) {
		return core.Exit(5, "BoxCraft ownership record for %s names an unsafe machine UUID", r.LeaseID)
	}
	if r.State == stateReady && (r.MachineID == "" || r.SSHHostKey == "") {
		return core.Exit(5, "BoxCraft ownership record for %s is ready without a machine and host key", r.LeaseID)
	}
	return nil
}

func recordDir() (string, error) {
	dir, err := core.CrabboxStateDir()
	return filepath.Join(dir, providerName), err
}

func saveRecord(r record) error {
	if err := r.validate(); err != nil {
		return err
	}
	dir, err := recordDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, r.LeaseID+".json")); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func removeRecord(leaseID string) error {
	dir, err := recordDir()
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, leaseID+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func (b *backend) records() ([]record, error) {
	dir, err := recordDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []record
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, core.Exit(5, "BoxCraft ownership record %s is not a regular file", entry.Name())
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var r record
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, core.Exit(5, "parse BoxCraft ownership record %s: %v", entry.Name(), err)
		}
		if err := r.validate(); err != nil {
			return nil, err
		}
		if entry.Name() != r.LeaseID+".json" {
			return nil, core.Exit(5, "BoxCraft ownership record %s names another lease", entry.Name())
		}
		if r.Library == b.cfg.BoxCraft.Library {
			records = append(records, r)
		}
	}
	return records, nil
}

func (b *backend) lookup(id string) (record, error) {
	records, err := b.records()
	if err != nil {
		return record{}, err
	}
	var matches []record
	for _, r := range records {
		if id != "" && (id == r.LeaseID || id == r.Slug || id == r.MachineID) {
			matches = append(matches, r)
		}
	}
	if len(matches) != 1 {
		return record{}, core.Exit(4, "BoxCraft lease %q not found in library %s (%d matches)", id, b.cfg.BoxCraft.Library, len(matches))
	}
	return matches[0], nil
}

func (b *backend) lockLease(ctx context.Context, id string) (record, func(), error) {
	found, err := b.lookup(id)
	if err != nil {
		return record{}, nil, err
	}
	unlock, err := shared.LockLeaseOperation(ctx, providerName, found.LeaseID)
	if err != nil {
		return record{}, nil, err
	}
	current, err := b.lookup(found.LeaseID)
	if err != nil {
		unlock()
		return record{}, nil, err
	}
	return current, unlock, nil
}

// BoxCraft rejects a library write that overlaps another one.
func lockLibrary(ctx context.Context) (func(), error) {
	return shared.LockOperation(ctx, providerName, "boxcraft-library.lock", "BoxCraft library")
}

func newOwnedName() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return namePrefix + hex.EncodeToString(token[:]), nil
}

func allocatePort(records []record, machines []machine) (int, error) {
	used := map[int]bool{}
	for _, r := range records {
		used[r.Port] = true
	}
	for _, m := range machines {
		for _, rule := range m.Forwards {
			used[rule.HostPort] = true
		}
	}
	for range 100 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if err := listener.Close(); err != nil {
			return 0, err
		}
		if port >= 1024 && !used[port] {
			return port, nil
		}
	}
	return 0, core.Exit(5, "could not allocate an unused loopback port for BoxCraft SSH")
}

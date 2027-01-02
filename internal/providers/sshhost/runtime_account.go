//go:build !windows

package sshhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func newRuntimeState(host string, l hostAssignment) (*runtimeState, error) {
	if len(l.LeaseID) != 16 || !strings.HasPrefix(l.LeaseID, "cbx_") {
		return nil, fmt.Errorf("invalid lease ID")
	}
	for _, r := range l.LeaseID[4:] {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return nil, fmt.Errorf("invalid lease ID")
		}
	}
	user := "cbh" + l.LeaseID[4:]
	return &runtimeState{User: user, Marker: fmt.Sprintf("crabbox-%s-%s-%d-%d", host, l.LeaseID, l.Generation, l.AccessGeneration), Home: filepath.Join(runtimeAccountRoot, user, "home")}, nil
}

func prepareAccountEndpoint(r *runtimeState, l hostAssignment, uid, gid int) error {
	control := filepath.Dir(r.Home)
	var err error
	if err = os.Chmod(r.Home, 0700); err != nil {
		return err
	}
	work := filepath.Join(r.Home, "work")
	if err = os.Mkdir(work, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if err = os.Chown(work, uid, gid); err != nil {
		return err
	}
	private, public, err := generateHostKey()
	if err != nil {
		return err
	}
	r.HostKey = strings.TrimSpace(public)
	r.Endpoint = filepath.Join(control, "endpoint.json")
	r.Port, err = freePort()
	if err != nil {
		return err
	}
	if err = writeJSON(r.Endpoint, endpointConfig{PublicKey: l.PublicKey, PrivateKey: private, WorkRoot: work, Deadline: l.Deadline, Port: r.Port}, 0600); err != nil {
		return err
	}
	if err = os.Chown(control, 0, gid); err != nil {
		return err
	}
	if err = os.Chmod(control, 0710); err != nil {
		return err
	}
	if err = os.Chown(r.Endpoint, 0, gid); err != nil {
		return err
	}
	return nil
}

func writeEndpoint(r *runtimeState, c endpointConfig) error {
	uid, err := strconv.Atoi(r.UID)
	if err != nil || uid <= 0 {
		return fmt.Errorf("invalid endpoint owner")
	}
	fields, err := account(context.Background(), r)
	if err != nil || fields == nil {
		return fmt.Errorf("endpoint account unavailable")
	}
	gid, err := strconv.Atoi(fields[3])
	if err != nil {
		return err
	}
	// Publish only after ownership and readability are installed: the endpoint
	// continuously reads this file and must never observe a root-only replacement.
	return writeJSONWithCreate(r.Endpoint, c, 0440, func(dir, pattern string) (*os.File, error) {
		f, err := os.CreateTemp(dir, pattern)
		if err != nil {
			return nil, err
		}
		if err = f.Chown(0, gid); err != nil {
			f.Close()
			os.Remove(f.Name())
			return nil, err
		}
		return f, nil
	})
}

//go:build !windows

package sshhost

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRuntimeStateBindsLease(t *testing.T) {
	r, err := newRuntimeState("host", hostAssignment{LeaseID: "cbx_000000000001", Generation: 2, AccessGeneration: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Home, "crabbox-host-accounts/cbh000000000001/home") || !strings.HasSuffix(r.Marker, "-2-3") {
		t.Fatalf("state=%+v", r)
	}
	if _, err := newRuntimeState("host", hostAssignment{LeaseID: "cbx_../../../../"}); err == nil {
		t.Fatal("accepted invalid lease")
	}
}

func TestPrepareAccountEndpoint(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root in disposable guest")
	}
	control := filepath.Join(t.TempDir(), "account")
	r := &runtimeState{Home: filepath.Join(control, "home")}
	if err := os.MkdirAll(r.Home, 0700); err != nil {
		t.Fatal(err)
	}
	l := hostAssignment{PublicKey: "borrower-key", Deadline: 12345}
	const uid, gid = 20000, 20001
	if err := prepareAccountEndpoint(r, l, uid, gid); err != nil {
		t.Fatal(err)
	}
	c, err := readEndpoint(r.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicKey != l.PublicKey || c.Deadline != l.Deadline || c.Port != r.Port || c.Port <= 0 || c.PrivateKey == "" || r.HostKey == "" || c.WorkRoot != filepath.Join(r.Home, "work") {
		t.Fatalf("endpoint does not match assignment")
	}
	for _, want := range []struct {
		path     string
		mode     os.FileMode
		uid, gid uint32
	}{
		{r.Home, 0700, 0, 0},
		{c.WorkRoot, 0700, uid, gid},
		{control, 0710, 0, gid},
		{r.Endpoint, 0600, 0, gid},
	} {
		info, err := os.Stat(want.path)
		if err != nil {
			t.Fatal(err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if info.Mode().Perm() != want.mode || st.Uid != want.uid || st.Gid != want.gid {
			t.Fatalf("incorrect endpoint permissions for %s: %v %d:%d", want.path, info.Mode(), st.Uid, st.Gid)
		}
	}
}

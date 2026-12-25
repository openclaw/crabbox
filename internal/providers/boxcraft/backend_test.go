package boxcraft

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/testutil"
)

func TestLeaseLifecycle(t *testing.T) {
	f := newFixture(t)
	first, second := f.acquire(t, "first", true), f.acquire(t, "second", true)
	if first.Server.CloudID == second.Server.CloudID || first.SSH.Port == second.SSH.Port || first.SSH.SSHHostKey == second.SSH.SSHHostKey {
		t.Fatalf("concurrent leases share an identity: %+v %+v", first, second)
	}
	views, err := f.List(t.Context(), core.ListRequest{})
	if err != nil || len(views) != 2 || views[0].Status != "ready" || views[1].Status != "ready" {
		t.Fatalf("views=%+v err=%v", views, err)
	}
	for _, id := range []string{first.LeaseID, "first", first.Server.CloudID} {
		lease, err := f.Resolve(t.Context(), core.ResolveRequest{ID: id, Repo: f.repo})
		if err != nil {
			t.Fatal(err)
		}
		if lease.LeaseID != first.LeaseID || lease.SSH.Port != first.SSH.Port || lease.SSH.SSHHostKey != first.SSH.SSHHostKey {
			t.Fatalf("resolve %q = %+v, want %+v", id, lease, first)
		}
		if _, err := f.Touch(t.Context(), core.TouchRequest{Lease: lease, State: "ready"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.stop(t, "first"); err != nil {
		t.Fatal(err)
	}
	if f.fake.find(first.Server.CloudID) != nil || f.fake.find(second.Server.CloudID) == nil {
		t.Fatal("stop did not remove exactly its own machine")
	}
	if _, exists, err := core.ReadLeaseClaimWithPresence(first.LeaseID); err != nil || exists {
		t.Fatalf("claim survived release: exists=%t err=%v", exists, err)
	}
	if r := f.onlyRecord(t); r.LeaseID != second.LeaseID {
		t.Fatalf("remaining record = %+v", r)
	}
	f.requireUntouched(t)
}

func TestAcquirePinsHostKeyInKnownHosts(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", false)
	known, err := os.ReadFile(lease.SSH.KnownHostsFile)
	if err != nil {
		t.Fatal(err)
	}
	if key := strings.Fields(lease.SSH.SSHHostKey)[1]; !strings.Contains(string(known), key) {
		t.Fatalf("known_hosts %q lacks the key read through the guest agent", known)
	}
}

func TestReadOnlyResolveReportsLiveStateWithPinnedTrust(t *testing.T) {
	f := newFixture(t)
	acquired := f.acquire(t, "", true)
	observe := func() core.LeaseTarget {
		t.Helper()
		lease, err := f.Resolve(t.Context(), core.ResolveRequest{ID: acquired.LeaseID, StatusOnly: true, NoLocalStateMutations: true})
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	lease := observe()
	if lease.Server.PublicNet.IPv4.IP != "127.0.0.1" {
		t.Fatalf("ready lease shows address %q", lease.Server.PublicNet.IPv4.IP)
	}
	if lease.SSH.KnownHostsFile != acquired.SSH.KnownHostsFile || lease.SSH.HostKeyAlias != acquired.SSH.HostKeyAlias || lease.SSH.HostKeyAlias == "" {
		t.Fatalf("read-only target %+v does not use the lease's trust %+v", lease.SSH, acquired.SSH)
	}
	pins := acquired.SSH.KnownHostsFile
	for _, broken := range []struct {
		name  string
		apply func() error
	}{
		{"another key", func() error {
			return os.WriteFile(pins, []byte(acquired.SSH.HostKeyAlias+" "+hostKey(t)+"\n"), 0o600)
		}},
		{"no file", func() error { return os.Remove(pins) }},
		{"a directory", func() error { return os.Mkdir(pins, 0o700) }},
		{"no lease directory", func() error { return os.RemoveAll(filepath.Dir(pins)) }},
	} {
		if err := broken.apply(); err != nil {
			t.Fatal(err)
		}
		if lease := observe(); lease.Server.Status != stateReady || lease.SSH.Host != "" || lease.Server.PublicNet.IPv4.IP != "" {
			t.Fatalf("%s in place of the pin: read-only target %+v has an address", broken.name, lease.SSH)
		}
	}
	if _, err := f.Resolve(t.Context(), core.ResolveRequest{ID: acquired.LeaseID, Repo: f.repo}); err != nil {
		t.Fatal(err)
	}
	if lease := observe(); lease.SSH.KnownHostsFile != pins {
		t.Fatalf("reuse did not restore the pin: %+v", lease.SSH)
	}
}

func TestLeaseWithoutItsRunningMachineIsNeitherReachableNorRenewed(t *testing.T) {
	for want, change := range map[string]func(*fixture, *fakeMachine){
		"conflict":       func(_ *fixture, m *fakeMachine) { m.Config.Name = "renamed" },
		"off":            func(_ *fixture, m *fakeMachine) { m.state = "off" },
		stateInterrupted: func(_ *fixture, m *fakeMachine) { m.state = stateInterrupted },
		"missing":        func(f *fixture, _ *fakeMachine) { f.fake.machines = f.fake.machines[:2] },
	} {
		t.Run(want, func(t *testing.T) {
			f := newFixture(t)
			lease := f.acquire(t, "", true)
			change(&f, f.fake.find(lease.Server.CloudID))
			before, _, err := core.ReadLeaseClaimWithPresence(lease.LeaseID)
			if err != nil {
				t.Fatal(err)
			}
			f.clock.now = f.clock.now.Add(time.Minute)
			for _, readOnly := range []bool{true, false} {
				seen, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, StatusOnly: true, NoLocalStateMutations: readOnly})
				if err != nil {
					t.Fatal(err)
				}
				if seen.Server.Status != want || seen.Server.Labels["state"] != want || seen.SSH.Host != "" || seen.SSH.Port != "" || seen.Server.PublicNet.IPv4.IP != "" {
					t.Fatalf("status readOnly=%t server=%+v ssh=%+v, want state %s and no address", readOnly, seen.Server, seen.SSH, want)
				}
				if _, err := f.Touch(t.Context(), core.TouchRequest{Lease: seen, State: "running"}); err == nil {
					t.Fatal("renewed a lease whose machine is not running under its identity")
				}
				if _, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, NoLocalStateMutations: readOnly}); err == nil {
					t.Fatalf("resolved a connection to a lease in state %s", want)
				}
			}
			after, _, err := core.ReadLeaseClaimWithPresence(lease.LeaseID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("claim changed from %+v to %+v (err=%v)", before, after, err)
			}
		})
	}
}

func TestAcquireWaitsForBootBeforeChangingIdentity(t *testing.T) {
	f := newFixture(t)
	f.fake.booting = 2
	f.acquire(t, "", false)
	if calls := f.fake.called("guest-exec"); calls != 4 {
		t.Fatalf("guest-exec calls=%d, want three boot polls and one identity change", calls)
	}
}

func TestAcquireRefusesBeforeCloning(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"no KVM":           func(f *fixture) { f.fake.kvm = "unavailable" },
		"QEMU without VNC": func(f *fixture) { f.fake.qemuErr = "-vnc: invalid option" },
		"running template": func(f *fixture) { f.fake.find(templateID).state = "running" },
		"absent template":  func(f *fixture) { f.cfg.BoxCraft.Template = "33333333-3333-4333-8333-333333333333" },
		"diskless template": func(f *fixture) {
			f.fake.find(templateID).Disk = nil
		},
		"template with a data disk": func(f *fixture) {
			f.fake.find(templateID).DataDisks = []machineDataDisk{{ID: otherID}}
		},
		"32-bit template":    func(f *fixture) { f.fake.find(templateID).Disk = &machineDisk{Architecture: "x86"} },
		"relative key":       func(f *fixture) { f.cfg.BoxCraft.SSHKey = "backend_test.go" },
		"encrypted template": func(f *fixture) { f.fake.find(templateID).encrypted = true },
		"missing CLI":        func(f *fixture) { f.cfg.BoxCraft.CLIPath = "missing-cli" },
		"missing key":        func(f *fixture) { f.cfg.BoxCraft.SSHKey = "/nonexistent" },
		"macOS host":         func(f *fixture) { f.hostOS = "darwin" },
		"arm64 host":         func(f *fixture) { f.hostArch = "arm64" },
		"template name":      func(f *fixture) { f.cfg.BoxCraft.Template = "template" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			change(&f)
			if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo}); err == nil {
				t.Fatal("acquisition succeeded")
			}
			if records, err := f.records(); err != nil || len(records) != 0 || f.fake.called("clone") != 0 {
				t.Fatalf("records=%v err=%v clones=%d", records, err, f.fake.called("clone"))
			}
		})
	}
}

func TestFailedAcquisitionStaysListedAndStoppable(t *testing.T) {
	boom := errors.New("injected failure")
	for name, inject := range map[string]func(*fixture){
		"edit":    func(f *fixture) { f.fake.before["edit"] = func() error { return boom } },
		"forward": func(f *fixture) { f.fake.before["forward"] = func() error { return boom } },
		"start":   func(f *fixture) { f.fake.before["start"] = func() error { return boom } },
		"guest never answers": func(f *fixture) {
			f.cfg.BoxCraft.StartupTimeout = 50 * time.Millisecond
			f.fake.before["guest-exec"] = func() error { return boom }
		},
		"guest powers off while booting": func(f *fixture) {
			f.fake.after["start"] = func() error {
				delete(f.fake.after, "start")
				f.fake.machines[2].state = stateInterrupted
				return nil
			}
			f.fake.before["guest-exec"] = func() error { return boom }
		},
		"ssh readiness": func(*fixture) {
			waitForSSHReady = func(context.Context, *core.SSHTarget, io.Writer, string, time.Duration) error { return boom }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			inject(&f)
			if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo}); err == nil {
				t.Fatal("acquisition succeeded")
			}
			r := f.onlyRecord(t)
			views, err := f.List(t.Context(), core.ListRequest{})
			if err != nil || len(views) != 1 || views[0].Status != stateRecovery || views[0].CloudID != r.MachineID || r.MachineID == "" {
				t.Fatalf("views=%+v err=%v record=%+v", views, err, r)
			}
			if _, err := f.Resolve(t.Context(), core.ResolveRequest{ID: r.LeaseID, Repo: f.repo}); err == nil {
				t.Fatal("an incomplete lease was offered for reuse")
			}
			if err := f.stop(t, r.LeaseID); err != nil {
				t.Fatal(err)
			}
			if records, _ := f.records(); len(records) != 0 || len(f.fake.machines) != 2 {
				t.Fatalf("stop left records=%v machines=%d", records, len(f.fake.machines))
			}
			f.requireUntouched(t)
		})
	}
}

func TestCloneThatRegistersNothingLeavesNoRecord(t *testing.T) {
	f := newFixture(t)
	f.fake.before["clone"] = func() error { return errors.New("disk full") }
	_, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err=%v", err)
	}
	if records, err := f.records(); err != nil || len(records) != 0 {
		t.Fatalf("records=%v err=%v", records, err)
	}
}

func TestCancellationDuringCloneKeepsOwnership(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.fake.after["clone"] = func() error { cancel(); return nil }
	if _, err := f.Acquire(ctx, core.AcquireRequest{Repo: f.repo}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if r := f.onlyRecord(t); f.fake.find(r.MachineID) == nil || f.fake.called("start") != 0 {
		t.Fatalf("cancelled clone is not tracked: %+v", r)
	}
}

func TestOnAcquiredFailureRollsBack(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("observer failed")
	_, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo, OnAcquired: func(lease core.LeaseTarget) error {
		if lease.Server.CloudID == "" || lease.SSH.Host != "" {
			t.Errorf("early lease = %+v, want a machine without an SSH address", lease)
		}
		return boom
	}})
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
	if records, _ := f.records(); len(records) != 0 || len(f.fake.machines) != 2 {
		t.Fatalf("rollback left records=%v machines=%d", records, len(f.fake.machines))
	}
}

func TestStopRefusesUncertainOwnership(t *testing.T) {
	for name, change := range map[string]func(*fixture, *fakeMachine){
		"renamed machine": func(_ *fixture, m *fakeMachine) { m.Config.Name = "renamed" },
		"same name, different UUID": func(_ *fixture, m *fakeMachine) {
			m.ID = "bbbbbbbb-bbbb-4bbb-8bbb-000000000001"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			lease := f.acquire(t, "", true)
			change(&f, f.fake.find(lease.Server.CloudID))
			if views, err := f.List(t.Context(), core.ListRequest{}); err != nil || views[0].Status != "conflict" || views[0].PublicNet.IPv4.IP != "" {
				t.Fatalf("views=%+v err=%v", views, err)
			}
			if err := f.stop(t, lease.LeaseID); err == nil {
				t.Fatal("stop deleted a machine it could not identify")
			}
			if f.fake.called("power") != 0 || f.fake.called("remove") != 0 || len(f.fake.machines) != 3 {
				t.Fatalf("refused stop still changed the library: %q", f.fake.calls)
			}
			f.onlyRecord(t)
		})
	}
}

func TestStopRequiresCurrentClaim(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.clock.now = f.clock.now.Add(time.Minute)
	stale, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, ReleaseOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Touch(t.Context(), core.TouchRequest{Lease: lease, State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := f.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: stale}); err == nil || f.fake.called("remove") != 0 {
		t.Fatalf("release with a superseded claim: err=%v calls=%q", err, f.fake.calls)
	}
	unresolved := core.LeaseTarget{LeaseID: lease.LeaseID, Server: core.Server{Provider: providerName, CloudID: lease.Server.CloudID}}
	if err := f.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: unresolved}); err == nil || f.fake.called("remove") != 0 {
		t.Fatalf("release without a claim snapshot: err=%v", err)
	}
}

func TestStopFinishesPartialRemoval(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.fake.keepDisk = true
	f.fake.before["kept-disks"] = func() error { return errors.New("library busy") }
	if err := f.stop(t, lease.LeaseID); err == nil {
		t.Fatal("stop reported success with the disk still present")
	}
	if r := f.onlyRecord(t); r.State != stateDeleting {
		t.Fatalf("record=%+v", r)
	}
	delete(f.fake.before, "kept-disks")
	if err := f.stop(t, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if records, _ := f.records(); len(records) != 0 || len(f.fake.kept) != 0 {
		t.Fatalf("records=%v kept=%v", records, f.fake.kept)
	}
}

func TestStopSettlesMachineRemovedElsewhere(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.fake.machines = f.fake.machines[:2]
	if err := f.stop(t, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if records, _ := f.records(); len(records) != 0 || f.fake.called("remove") != 0 {
		t.Fatalf("records=%v calls=%q", records, f.fake.calls)
	}
}

func TestStopRemovesMachineWhoseQEMUWasKilled(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.fake.find(lease.Server.CloudID).state = stateInterrupted
	if err := f.stop(t, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.machines) != 2 || f.fake.called("edit "+lease.Server.CloudID+" --network disconnected") != 1 {
		t.Fatalf("machines=%d calls=%q", len(f.fake.machines), f.fake.calls)
	}
}

func TestStopDiscardsSuspendedMachine(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.fake.find(lease.Server.CloudID).state = stateSuspended
	if err := f.stop(t, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if f.fake.called("suspend") != 1 || f.fake.called("power") != 0 {
		t.Fatalf("calls=%q", f.fake.calls)
	}
}

func interruptedClone(t *testing.T, f fixture) record {
	t.Helper()
	r, err := f.newRecord(t.Context(), core.NewLeaseID(), core.AcquireRequest{Repo: f.repo})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveRecord(r); err != nil {
		t.Fatal(err)
	}
	return r
}

func (f fixture) requireUnresolved(t *testing.T, r record, mention string) {
	t.Helper()
	machines, kept := len(f.fake.machines), len(f.fake.kept)
	if err := f.stop(t, r.LeaseID); err == nil || !strings.Contains(err.Error(), mention) {
		t.Fatalf("stop err=%v, want a refusal naming %s", err, mention)
	}
	for _, dryRun := range []bool{true, false} {
		if err := f.Cleanup(t.Context(), core.CleanupRequest{DryRun: dryRun}); err == nil || !strings.Contains(err.Error(), mention) {
			t.Fatalf("cleanup dryRun=%t err=%v, want a refusal naming %s", dryRun, err, mention)
		}
	}
	for _, verb := range []string{"edit", "suspend", "power", "remove", "kept-disks --delete"} {
		if f.fake.called(verb) != 0 {
			t.Fatalf("unproven clone was changed by %s: %q", verb, f.fake.calls)
		}
	}
	if len(f.fake.machines) != machines || len(f.fake.kept) != kept {
		t.Fatalf("machines=%d kept=%d, want %d and %d", len(f.fake.machines), len(f.fake.kept), machines, kept)
	}
	if left := f.onlyRecord(t); left.LeaseID != r.LeaseID || left.MachineID != "" {
		t.Fatalf("record=%+v, want an unresolved record of %s", left, r.LeaseID)
	}
}

func (f fixture) requireRetired(t *testing.T, r record) {
	t.Helper()
	if err := f.stop(t, r.LeaseID); err != nil {
		t.Fatal(err)
	}
	if records, err := f.records(); err != nil || len(records) != 0 {
		t.Fatalf("records=%v err=%v", records, err)
	}
	f.requireUntouched(t)
}

func TestUnconfirmedCloneIsNeverDeletedByName(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, *fixture) record{
		"Crabbox killed while cloning": func(t *testing.T, f *fixture) record {
			r := interruptedClone(t, *f)
			if _, err := f.fake.dispatch([]string{"clone", templateID, r.OwnedName}); err != nil {
				t.Fatal(err)
			}
			f.clock.now = f.clock.now.Add(cloneTimeout)
			return r
		},
		"clone fails after registering": func(t *testing.T, f *fixture) record {
			f.fake.after["clone"] = func() error { return errors.New("injected failure") }
			if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo}); err == nil {
				t.Fatal("acquisition succeeded")
			}
			return f.onlyRecord(t)
		},
		"another machine takes the name": func(t *testing.T, f *fixture) record {
			r := interruptedClone(t, *f)
			f.fake.find(otherID).Config.Name = r.OwnedName
			f.clock.now = f.clock.now.Add(cloneTimeout)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r := leave(t, &f)
			named, found := machineNamed(f.libraryMachines(t), r.OwnedName)
			if !found {
				t.Fatal("scenario left no machine with the reserved name")
			}
			f.requireUnresolved(t, r, named.ID)
			if named.ID == otherID {
				f.fake.find(otherID).Config.Name = "someone else's machine"
			} else {
				f.fake.machines = f.fake.machines[:2]
			}
			f.requireRetired(t, r)
		})
	}
}

func TestUnregisteredCloneDiskKeepsRecord(t *testing.T) {
	const cloneID, removedID, oldID = "cccccccc-cccc-4ccc-8ccc-000000000001", "cccccccc-cccc-4ccc-8ccc-000000000002", "cccccccc-cccc-4ccc-8ccc-000000000003"
	elsewhere := "removed by its owner"
	for name, leave := range map[string]func(*testing.T, *fixture) record{
		"inventory commit fails": func(t *testing.T, f *fixture) record {
			f.fake.before["clone"] = func() error {
				f.fake.kept = append(f.fake.kept, keptFolder{ID: cloneID})
				return errors.New("Disk files kept for " + cloneID)
			}
			if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo}); err == nil {
				t.Fatal("acquisition succeeded")
			}
			return f.onlyRecord(t)
		},
		"host stops before the inventory commit": func(t *testing.T, f *fixture) record {
			r := interruptedClone(t, *f)
			f.fake.kept = append(f.fake.kept, keptFolder{ID: cloneID})
			f.clock.now = f.clock.now.Add(cloneTimeout)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.fake.kept = []keptFolder{{ID: oldID}}
			r := leave(t, &f)
			f.fake.kept = append(f.fake.kept, keptFolder{ID: removedID, Name: &elsewhere})
			f.requireUnresolved(t, r, cloneID)
			f.fake.kept = slices.DeleteFunc(f.fake.kept, func(folder keptFolder) bool { return folder.ID == cloneID })
			f.requireRetired(t, r)
			if len(f.fake.kept) != 2 {
				t.Fatalf("kept=%v, want both unrelated folders", f.fake.kept)
			}
		})
	}
}

func TestInterruptedDiskCopyKeepsRecord(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, *fixture, func()) record{
		"BoxCraft killed while copying": func(t *testing.T, f *fixture, stage func()) record {
			f.fake.before["clone"] = func() error { stage(); return errors.New("signal: killed") }
			if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo}); err == nil {
				t.Fatal("acquisition succeeded")
			}
			return f.onlyRecord(t)
		},
		"host stops while copying": func(t *testing.T, f *fixture, stage func()) record {
			r := interruptedClone(t, *f)
			stage()
			f.clock.now = f.clock.now.Add(cloneTimeout)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			machines := f.fake.library + ".machines"
			older, copied := filepath.Join(machines, "allocating-older"), filepath.Join(machines, "allocating-lease")
			if err := os.MkdirAll(older, 0o700); err != nil {
				t.Fatal(err)
			}
			r := leave(t, &f, func() {
				if err := os.Mkdir(copied, 0o700); err != nil {
					t.Error(err)
				}
			})
			f.requireUnresolved(t, r, copied)
			if _, err := os.Stat(copied); err != nil {
				t.Fatalf("unproven copy was removed: %v", err)
			}
			if err := os.Remove(copied); err != nil {
				t.Fatal(err)
			}
			f.requireRetired(t, r)
			if _, err := os.Stat(older); err != nil {
				t.Fatalf("unrelated copy was removed: %v", err)
			}
		})
	}
}

func TestUnresolvedCloneSurvivesFailedInspection(t *testing.T) {
	for _, verb := range []string{"list", "kept-disks"} {
		t.Run(verb, func(t *testing.T) {
			f := newFixture(t)
			f.fake.before["clone"] = func() error {
				f.fake.before[verb] = func() error { return errors.New("library busy") }
				return errors.New("injected failure")
			}
			if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo}); err == nil {
				t.Fatal("acquisition succeeded")
			}
			r := f.onlyRecord(t)
			if err := f.stop(t, r.LeaseID); err == nil {
				t.Fatal("stop retired a record it could not check")
			}
			delete(f.fake.before, verb)
			f.requireRetired(t, r)
		})
	}
}

func TestInterruptedCloneWithoutMachineWaitsForCloneDeadline(t *testing.T) {
	f := newFixture(t)
	r := interruptedClone(t, f)
	if err := f.stop(t, r.LeaseID); err == nil {
		t.Fatal("record retired while the clone could still be running")
	}
	if err := f.Cleanup(t.Context(), core.CleanupRequest{}); err != nil {
		t.Fatalf("cleanup must skip a clone that could still be running: %v", err)
	}
	f.onlyRecord(t)
	f.clock.now = f.clock.now.Add(cloneTimeout)
	if err := f.stop(t, r.LeaseID); err != nil {
		t.Fatal(err)
	}
	if records, _ := f.records(); len(records) != 0 {
		t.Fatalf("records=%v", records)
	}
}

func TestCleanup(t *testing.T) {
	f := newFixture(t)
	var log bytes.Buffer
	f.rt.Stderr = &log
	expired := f.acquire(t, "expired", true)
	f.clock.now = f.clock.now.Add(365 * 24 * time.Hour)
	current := f.acquire(t, "current", false)
	f.fake.before["start"] = func() error { return errors.New("injected failure") }
	if _, err := f.Acquire(t.Context(), core.AcquireRequest{Repo: f.repo, RequestedSlug: "failed"}); err == nil {
		t.Fatal("acquisition succeeded")
	}
	if err := f.Cleanup(t.Context(), core.CleanupRequest{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.machines) != 5 || strings.Count(log.String(), "would remove") != 2 {
		t.Fatalf("dry run changed the library or missed a lease: %s", log.String())
	}
	if err := f.Cleanup(t.Context(), core.CleanupRequest{}); err != nil {
		t.Fatal(err)
	}
	if f.fake.find(expired.Server.CloudID) != nil || f.fake.find(current.Server.CloudID) == nil || len(f.fake.machines) != 3 {
		t.Fatalf("cleanup removed the wrong machines: %s", log.String())
	}
	f.requireUntouched(t)
}

func TestStopSkipsRemoteTeardownWhenPoweredOff(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.fake.find(lease.Server.CloudID).state = "off"
	resolved, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, ReleaseOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: resolved, GuardedRemoteCleanup: func(context.Context, core.LeaseTarget) {
		t.Error("teardown attempted on a powered-off machine")
	}}); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseRunsRemoteTeardownOnlyAfterOwnershipCheck(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	resolved, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, ReleaseOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	req := core.ReleaseLeaseRequest{Lease: resolved, GuardedRemoteCleanup: func(_ context.Context, target core.LeaseTarget) {
		calls++
		if target.SSH.SSHHostKey == "" || f.fake.called("power") != 0 {
			t.Errorf("teardown ran unpinned or after power off: %+v", target.SSH)
		}
	}}
	m := f.fake.find(lease.Server.CloudID)
	name := m.Config.Name
	m.Config.Name = "renamed"
	if err := f.ReleaseLease(t.Context(), req); err == nil || calls != 0 {
		t.Fatalf("err=%v teardown calls=%d", err, calls)
	}
	m.Config.Name = name
	if err := f.ReleaseLease(t.Context(), req); err != nil || calls != 1 {
		t.Fatalf("err=%v teardown calls=%d", err, calls)
	}
}

func TestLeasesOfAnotherLibraryAreInvisible(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.cfg.BoxCraft.Library = filepath.Join(t.TempDir(), "other.json")
	f.fake.library = f.cfg.BoxCraft.Library
	if _, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, ReleaseOnly: true}); err == nil {
		t.Fatal("resolved a lease of another library")
	}
}

func TestDoctor(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*fixture)
		failed string
	}{
		"healthy":          {change: func(*fixture) {}},
		"other host":       {change: func(f *fixture) { f.hostOS = "darwin" }, failed: "host"},
		"missing CLI":      {change: func(f *fixture) { f.cfg.BoxCraft.CLIPath = "missing-cli" }, failed: "cli"},
		"no KVM":           {change: func(f *fixture) { f.fake.kvm = "unavailable" }, failed: "kvm"},
		"QEMU without VNC": {change: func(f *fixture) { f.fake.qemuErr = "-vnc: invalid option" }, failed: "qemu"},
		"running template": {change: func(f *fixture) { f.fake.find(templateID).state = "running" }, failed: "template"},
		"data disk":        {change: func(f *fixture) { f.fake.find(templateID).DataDisks = []machineDataDisk{{ID: otherID}} }, failed: "template"},
		"32-bit disk":      {change: func(f *fixture) { f.fake.find(templateID).Disk = &machineDisk{Architecture: "x86"} }, failed: "template"},
		"relative key":     {change: func(f *fixture) { f.cfg.BoxCraft.SSHKey = "backend_test.go" }, failed: "ssh-key"},
		"encrypted disk":   {change: func(f *fixture) { f.fake.find(templateID).encrypted = true }, failed: "template"},
		"missing template": {change: func(f *fixture) { f.fake.machines = f.fake.machines[1:] }, failed: "template"},
		"missing library":  {change: func(f *fixture) { f.cfg.BoxCraft.Library += "x"; f.fake.library += "x" }, failed: "template"},
		"missing key":      {change: func(f *fixture) { f.cfg.BoxCraft.SSHKey = "" }, failed: "ssh-key"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			test.change(&f)
			result, err := f.Doctor(t.Context(), core.DoctorRequest{})
			if err != nil {
				t.Fatal(err)
			}
			var failed []string
			for _, check := range result.Checks {
				if check.Status == "failed" {
					failed = append(failed, check.Check)
				}
			}
			if strings.Join(failed, ",") != test.failed || (result.Status == "ok") != (test.failed == "") {
				t.Fatalf("result=%+v, want failed check %q", result, test.failed)
			}
			for _, call := range f.fake.calls {
				if verb := strings.Fields(call)[0]; !slices.Contains([]string{"host", "list", "status", "disk-encryption"}, verb) {
					t.Fatalf("doctor ran %q", call)
				}
			}
		})
	}
}

func TestParseGuestIdentityRejectsUnexpectedOutput(t *testing.T) {
	key, id := hostKey(t), strings.Repeat("a", 32)
	if parsed, machineID, err := parseGuestIdentity(key + " root@template\n" + id + "\n"); err != nil || parsed != key || machineID != id {
		t.Fatalf("parsed=%q id=%q err=%v", parsed, machineID, err)
	}
	for _, output := range []string{"", key, key + "\n" + id + "\nextra", "command=\"x\" " + key + "\n" + id, "ssh-ed25519 AAAA\n" + id, key + "\nshort"} {
		if _, _, err := parseGuestIdentity(output); err == nil {
			t.Errorf("accepted %q", output)
		}
	}
}

func TestConfigureRejectsUnsupportedInputs(t *testing.T) {
	for name, change := range map[string]func(*core.Config){
		"relative library":                func(c *core.Config) { c.BoxCraft.Library = "library.json" },
		"no library":                      func(c *core.Config) { c.BoxCraft.Library = "" },
		"windows":                         func(c *core.Config) { c.TargetOS = core.TargetWindows },
		"desktop":                         func(c *core.Config) { c.Desktop = true },
		"user":                            func(c *core.Config) { c.BoxCraft.User = "-oProxyCommand=x" },
		"root work root":                  func(c *core.Config) { c.BoxCraft.WorkRoot = "/tmp/.." },
		"tailscale":                       func(c *core.Config) { c.Tailscale.Enabled = true },
		"CLI in the working directory":    func(c *core.Config) { c.BoxCraft.CLIPath = "./boxcraft-cli" },
		"CLI below the working directory": func(c *core.Config) { c.BoxCraft.CLIPath = "bin/boxcraft-cli" },
		"empty CLI":                       func(c *core.Config) { c.BoxCraft.CLIPath = "" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := core.BaseConfig()
			cfg.TargetOS = core.TargetLinux
			cfg.BoxCraft.Library = "/srv/boxcraft/library.json"
			if _, err := (Provider{}).Configure(cfg, core.Runtime{}); err != nil {
				t.Fatalf("valid config refused: %v", err)
			}
			change(&cfg)
			if _, err := (Provider{}).Configure(cfg, core.Runtime{}); err == nil {
				t.Fatal("unsupported config accepted")
			}
		})
	}
}

func TestConfigureExpandsHomePaths(t *testing.T) {
	home := testutil.IsolateUserDirs(t).Home
	cfg := core.BaseConfig()
	cfg.BoxCraft.Library, cfg.BoxCraft.CLIPath, cfg.BoxCraft.SSHKey = "~/library.json", "~/bin/boxcraft-cli", "~/key"
	configured, err := (Provider{}).Configure(cfg, core.Runtime{})
	if err != nil {
		t.Fatal(err)
	}
	got := configured.(*backend).cfg.BoxCraft
	if got.Library != filepath.Join(home, "library.json") || got.CLIPath != filepath.Join(home, "bin/boxcraft-cli") || got.SSHKey != filepath.Join(home, "key") {
		t.Fatalf("paths=%+v", got)
	}
}

func TestDryRunReportsConflictingMachine(t *testing.T) {
	f := newFixture(t)
	var log bytes.Buffer
	f.rt.Stderr = &log
	lease := f.acquire(t, "", true)
	f.clock.now = f.clock.now.Add(365 * 24 * time.Hour)
	f.fake.find(lease.Server.CloudID).Config.Name = "renamed"
	for _, dryRun := range []bool{true, false} {
		if err := f.Cleanup(t.Context(), core.CleanupRequest{DryRun: dryRun}); err == nil || strings.Contains(log.String(), "would remove") {
			t.Fatalf("cleanup dryRun=%t err=%v log=%s", dryRun, err, log.String())
		}
	}
	if f.fake.called("power") != 0 || len(f.fake.machines) != 3 {
		t.Fatalf("calls=%q", f.fake.calls)
	}
}

func TestStopRemovesMachineWhenSSHPinCannotBeInstalled(t *testing.T) {
	f := newFixture(t)
	var log bytes.Buffer
	f.rt.Stderr = &log
	lease := f.acquire(t, "", true)
	if err := os.Remove(lease.SSH.KnownHostsFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lease.SSH.KnownHostsFile, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, ReleaseOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ReleaseLease(t.Context(), core.ReleaseLeaseRequest{Lease: resolved, GuardedRemoteCleanup: func(context.Context, core.LeaseTarget) {
		t.Error("teardown attempted without a pinned host key")
	}}); err != nil {
		t.Fatal(err)
	}
	if records, _ := f.records(); len(records) != 0 || len(f.fake.machines) != 2 || !strings.Contains(log.String(), "skipped guest cleanup") {
		t.Fatalf("records=%v machines=%d log=%s", records, len(f.fake.machines), log.String())
	}
	f.requireUntouched(t)
}

func TestTouchChecksBothTheObservedAndTheCurrentMachine(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	m := f.fake.find(lease.Server.CloudID)
	status := func() core.LeaseTarget {
		t.Helper()
		seen, err := f.Resolve(t.Context(), core.ResolveRequest{ID: lease.LeaseID, StatusOnly: true, NoLocalStateMutations: true})
		if err != nil {
			t.Fatal(err)
		}
		return seen
	}
	ready := status()
	name := m.Config.Name
	m.Config.Name = "renamed"
	if _, err := f.Touch(t.Context(), core.TouchRequest{Lease: ready, State: "ready"}); err == nil {
		t.Fatal("renewed a lease whose machine was renamed after it was observed")
	}
	conflict := status()
	m.Config.Name = name
	if _, err := f.Touch(t.Context(), core.TouchRequest{Lease: conflict, State: "conflict"}); err == nil {
		t.Fatal("renewed a lease from an observation that showed a conflict")
	}
	current := status()
	if current.Server.Labels["state"] != stateReady {
		t.Fatalf("restored machine reported as %+v", current.Server)
	}
	if _, err := f.Touch(t.Context(), core.TouchRequest{Lease: current, State: "ready"}); err != nil {
		t.Fatal(err)
	}
}

func TestKeptFolderWithoutProvenOwnershipIsRefused(t *testing.T) {
	renamed := "renamed"
	for name, saved := range map[string]*string{"another name": &renamed, "no name": nil} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var log bytes.Buffer
			f.rt.Stderr = &log
			lease := f.acquire(t, "", true)
			f.clock.now = f.clock.now.Add(365 * 24 * time.Hour)
			f.fake.machines = f.fake.machines[:2]
			f.fake.kept = []keptFolder{{ID: lease.Server.CloudID, Name: saved}}
			for _, dryRun := range []bool{true, false} {
				if err := f.Cleanup(t.Context(), core.CleanupRequest{DryRun: dryRun}); err == nil || !strings.Contains(err.Error(), "cannot confirm") || strings.Contains(log.String(), "would remove") {
					t.Fatalf("cleanup dryRun=%t err=%v log=%s", dryRun, err, log.String())
				}
			}
			if err := f.stop(t, lease.LeaseID); err == nil || len(f.fake.kept) != 1 {
				t.Fatalf("stop err=%v kept=%v", err, f.fake.kept)
			}
			f.onlyRecord(t)
			f.fake.kept = nil
			f.requireRetired(t, record{LeaseID: lease.LeaseID})
		})
	}
}

func TestStopFinishesRemovalThatLostTheSavedName(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	f.fake.keepDisk = true
	f.fake.before["kept-disks"] = func() error { return errors.New("library busy") }
	if err := f.stop(t, lease.LeaseID); err == nil {
		t.Fatal("stop reported success with the disk still present")
	}
	delete(f.fake.before, "kept-disks")
	f.fake.kept[0].Name = nil
	if err := f.stop(t, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if records, _ := f.records(); len(records) != 0 || len(f.fake.kept) != 0 {
		t.Fatalf("records=%v kept=%v", records, f.fake.kept)
	}
}

func TestStopResumesInterruptedDeletionOfKeptFolder(t *testing.T) {
	f := newFixture(t)
	lease := f.acquire(t, "", true)
	name := f.fake.find(lease.Server.CloudID).Config.Name
	f.fake.machines = f.fake.machines[:2]
	f.fake.kept = []keptFolder{{ID: lease.Server.CloudID, Name: &name}}
	f.fake.before["kept-disks"] = func() error {
		if !strings.Contains(f.fake.calls[len(f.fake.calls)-1], "--delete") {
			return nil
		}
		f.fake.kept[0].Name = nil
		return errors.New("Deleting stopped")
	}
	if err := f.stop(t, lease.LeaseID); err == nil {
		t.Fatal("stop reported success with part of the folder left")
	}
	f.onlyRecord(t)
	delete(f.fake.before, "kept-disks")
	if err := f.stop(t, lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if records, _ := f.records(); len(records) != 0 || len(f.fake.kept) != 0 {
		t.Fatalf("records=%v kept=%v", records, f.fake.kept)
	}
}

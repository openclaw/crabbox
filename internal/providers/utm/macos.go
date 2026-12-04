package utm

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

func validateMacOSVM(v vm, r record) error {
	if v.ID != r.VMID || v.Backend != "apple" || v.Configuration.Notes != r.marker() || len(v.Configuration.Networks) != 1 {
		return fmt.Errorf("UTM Apple VM ownership/configuration changed")
	}
	n := v.Configuration.Networks[0]
	if n.Mode != "shared" || !strings.EqualFold(n.Address, r.MAC) || len(n.Forwards) != 0 {
		return fmt.Errorf("UTM Apple VM shared NIC identity changed")
	}
	return nil
}
func (b *backend) validateMacOSBundle(ctx context.Context, path string, r record, v vm) error {
	if err := validateMacOSVM(v, r); err != nil {
		return err
	}
	var info bundleInformation
	var networks []bundleNetwork
	var backend, architecture, guestOS string
	for _, read := range []func() error{
		func() error { return b.plistExtract(ctx, path, "Information", "json", &info) },
		func() error { return b.plistExtract(ctx, path, "Backend", "raw", &backend) },
		func() error { return b.plistExtract(ctx, path, "System.Architecture", "raw", &architecture) },
		func() error { return b.plistExtract(ctx, path, "System.Boot.OperatingSystem", "raw", &guestOS) },
		func() error { return b.plistExtract(ctx, path, "Network", "json", &networks) },
	} {
		if err := read(); err != nil {
			return err
		}
	}
	if !strings.EqualFold(info.UUID, r.VMID) || info.Name != v.Name || info.Notes != r.marker() || backend != "Apple" || architecture != "aarch64" || guestOS != "macOS" || len(networks) != 1 || networks[0].Mode != "Shared" || !strings.EqualFold(networks[0].MacAddress, r.MAC) {
		return fmt.Errorf("UTM Apple bundle UUID/marker/OS/network does not match journal and live configuration")
	}
	return nil
}
func (b *backend) validateOwnedMacOS(ctx context.Context, r record, vms []vm, stopped bool) error {
	v, ok := findVM(vms, r.VMID)
	if !ok || stopped && v.Status != "stopped" {
		return fmt.Errorf("UTM owned Apple VM is absent or not stopped")
	}
	path, err := b.cloneBundle(ctx, r)
	if err != nil {
		return err
	}
	return b.validateMacOSBundle(ctx, path, r, v)
}
func macOSReadyCheck(r record) string {
	// The first NIC's address is only a host-side hint until this authenticated
	// check proves the guest's own platform and assigned NIC identity.
	return fmt.Sprintf(`test "$(uname -s)" = Darwin && test "$(uname -m)" = arm64 && (test "$(/usr/bin/sw_vers -productVersion)" = %s || test "$(/usr/bin/sw_vers -productVersion)" = %s) && test "$(/usr/bin/sw_vers -buildVersion)" = %s && command -v bash >/dev/null && command -v rsync >/dev/null && command -v tar >/dev/null && command -v perl >/dev/null && perl -e 'exit 0' && /sbin/ifconfig -a | /usr/bin/awk -v wanted=%s '$1 == "ether" && tolower($2) == wanted { found=1 } END { exit !found }'`, core.ShellQuote(r.ImageVersion), core.ShellQuote(strings.TrimSuffix(r.ImageVersion, ".0")), core.ShellQuote(r.ImageBuild), core.ShellQuote(strings.ToLower(r.MAC)))
}
func waitPoll(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func (b *backend) queryMacOSAddress(ctx context.Context, r record) (string, error) {
	script := "tell application " + scriptString(r.AppPath) + "\n set targetVM to first virtual machine whose id is " + scriptString(r.VMID) + "\n set addresses to query ip targetVM\n if (count of addresses) is 0 then return \"\"\n return item 1 of addresses\nend tell"
	out, err := b.command(ctx, "/usr/bin/osascript", []string{"-"}, strings.NewReader(script))
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(out.Stdout)
	if raw == "" {
		return "", nil
	}
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
		return "", fmt.Errorf("UTM returned an invalid guest IPv4 address")
	}
	return ip.String(), nil
}
func (b *backend) refreshMacOSAddress(ctx context.Context, r *record) error {
	ctx, cancel := context.WithTimeout(ctx, b.cfg.UTM.StartupTimeout)
	defer cancel()
	for {
		address, err := b.queryMacOSAddress(ctx, *r)
		if err != nil {
			return err
		}
		if address != "" {
			r.Address = address
			return saveRecord(*r)
		}
		if err = waitPoll(ctx, time.Second); err != nil {
			return fmt.Errorf("UTM guest IPv4 ARP discovery timed out: %w", err)
		}
	}
}

// Only derived per-lease files can be removed; journal-supplied arbitrary paths
// and an operator's template key or source IPSW are never deletion authority.
func (b *backend) removeGeneratedKey(r record) error {
	if !r.isMacOS() || !r.GeneratedKey {
		return nil
	}
	dir, err := macOSKeyDir(r)
	if err != nil {
		return err
	}
	if r.SSHKey != "" && r.SSHKey != filepath.Join(dir, "id_ed25519") {
		recordedDir := filepath.Dir(r.SSHKey)
		if !filepath.IsAbs(r.SSHKey) || filepath.Clean(r.SSHKey) != r.SSHKey || filepath.Base(r.SSHKey) != "id_ed25519" || filepath.Base(recordedDir) != filepath.Base(dir) {
			return fmt.Errorf("UTM generated key path does not match lease ownership")
		}
		// State-root aliases can spell the same owned directory differently.
		// Compare their provider-state parents without following the recorded
		// key leaf, which may already be absent after interrupted cleanup.
		recordedParent, recordedErr := os.Stat(filepath.Dir(recordedDir))
		currentParent, currentErr := os.Stat(filepath.Dir(dir))
		if recordedErr != nil || currentErr != nil || !recordedParent.IsDir() || !currentParent.IsDir() || !os.SameFile(recordedParent, currentParent) {
			return fmt.Errorf("UTM generated key path does not match lease ownership")
		}
		if info, e := os.Lstat(recordedDir); e != nil && !os.IsNotExist(e) {
			return e
		} else if e == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("UTM generated key directory identity changed")
		}
	}
	if info, e := os.Lstat(dir); os.IsNotExist(e) {
		return nil
	} else if e != nil {
		return e
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("UTM generated key directory identity changed")
	}
	for _, name := range []string{"id_ed25519", "id_ed25519.pub", "known_hosts"} {
		if err = os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err = os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Claim-fenced exec already holds the shared core claim fence. Resolve only
// observations here: taking the host lock, saving the journal, or rewriting the
// core claim would invert release's host-lock -> exclusive-claim-fence order.
func (b *backend) macOSExecLeaseTarget(ctx context.Context, r record, vms []vm) (core.LeaseTarget, error) {
	if !r.isMacOS() || r.State != "ready" || !r.SSHReady || !r.AccountComplete {
		return core.LeaseTarget{}, fmt.Errorf("UTM macOS exec requires a completed ready lease")
	}
	v, ok := findVM(vms, r.VMID)
	if !ok || v.Status != "started" {
		return core.LeaseTarget{}, fmt.Errorf("UTM macOS exec guest is absent or not running")
	}
	if err := b.validateOwnedMacOS(ctx, r, vms, false); err != nil {
		return core.LeaseTarget{}, err
	}
	address, err := b.queryMacOSAddress(ctx, r)
	if err != nil {
		return core.LeaseTarget{}, err
	}
	if address == "" {
		return core.LeaseTarget{}, fmt.Errorf("UTM macOS exec guest IPv4 ARP address is unavailable; retry after guest networking is ready")
	}
	r.Address = address
	return b.target(r, vms), nil
}

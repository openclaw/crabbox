//go:build darwin

package sshhost

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var macCommand = exec.CommandContext

func validateRuntime(_ string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("macOS managed guests require a root-owned agent")
	}
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "kern.hv_vmm_present").Output()
	if err := validateMacGuest(out, err); err != nil {
		return err
	}
	for _, bin := range []string{"/usr/bin/dscl", "/usr/bin/pgrep", "/usr/bin/pkill", "/usr/bin/git", "/usr/bin/rsync", "/usr/bin/sandbox-exec"} {
		if _, err := os.Stat(bin); err != nil {
			return fmt.Errorf("managed macOS guest requires %s", bin)
		}
	}
	return nil
}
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
	return &runtimeState{User: user, Marker: fmt.Sprintf("crabbox-%s-%s-%d-%d", host, l.LeaseID, l.Generation, l.AccessGeneration), Home: "/Library/crabbox-host-accounts/" + user + "/home"}, nil
}

// Directory inspection succeeds before absence is accepted. Command failure is not absence.
func macRecord(ctx context.Context, kind, user string) (bool, error) {
	out, err := macCommand(ctx, "/usr/bin/dscl", ".", "-list", kind).Output()
	if err != nil {
		return false, fmt.Errorf("cannot inspect managed directory records: %w", err)
	}
	for _, name := range strings.Fields(string(out)) {
		if name == user {
			return true, nil
		}
	}
	return false, nil
}
func macAttribute(ctx context.Context, record, attr string) (string, error) {
	out, err := macCommand(ctx, "/usr/bin/dscl", ".", "-read", record, attr).Output()
	if err != nil {
		return "", fmt.Errorf("cannot inspect managed %s: %w", attr, err)
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(string(out)), attr+":")
	if !ok {
		return "", fmt.Errorf("invalid directory attribute")
	}
	return strings.TrimSpace(value), nil
}
func account(ctx context.Context, r *runtimeState) ([]string, error) {
	exists, err := macRecord(ctx, "/Users", r.User)
	if err != nil || !exists {
		return nil, err
	}
	values := []string{r.User, "*"}
	for _, attr := range []string{"UniqueID", "PrimaryGroupID", "RealName", "NFSHomeDirectory", "UserShell"} {
		value, err := macAttribute(ctx, "/Users/"+r.User, attr)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	uid, err := strconv.Atoi(values[2])
	if err != nil || uid < 20000 || uid >= 30000 || values[4] != r.Marker || values[5] != r.Home || values[6] != "/bin/sh" || r.UID != values[2] || r.GID != values[3] {
		return nil, fmt.Errorf("managed account ownership mismatch")
	}
	return values, nil
}
func createMacAccount(ctx context.Context, r *runtimeState, save func() error) error {
	used := map[string]bool{}
	for _, query := range [][2]string{{"/Users", "UniqueID"}, {"/Groups", "PrimaryGroupID"}} {
		out, err := macCommand(ctx, "/usr/bin/dscl", ".", "-list", query[0], query[1]).Output()
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				used[fields[1]] = true
			}
		}
	}
	if exists, err := macRecord(ctx, "/Groups", r.User); err != nil || exists {
		return fmt.Errorf("managed group already exists or cannot be inspected")
	}
	for id := 20000; id < 30000; id++ {
		if !used[strconv.Itoa(id)] {
			r.UID = strconv.Itoa(id)
			r.GID = r.UID
			break
		}
	}
	if r.UID == "" {
		return fmt.Errorf("no free managed account ID")
	}
	// Persist planned identity before Directory Services can create any resource.
	if err := save(); err != nil {
		return err
	}
	for _, spec := range []struct{ record, attr, value string }{
		{"/Groups/" + r.User, "RealName", r.Marker}, {"/Groups/" + r.User, "PrimaryGroupID", r.GID},
		{"/Users/" + r.User, "RealName", r.Marker}, {"/Users/" + r.User, "UniqueID", r.UID},
		{"/Users/" + r.User, "PrimaryGroupID", r.GID}, {"/Users/" + r.User, "NFSHomeDirectory", r.Home},
		{"/Users/" + r.User, "UserShell", "/bin/sh"}, {"/Users/" + r.User, "IsHidden", "1"},
		{"/Users/" + r.User, "Password", "*"},
	} {
		if err := macCommand(ctx, "/usr/bin/dscl", ".", "-create", spec.record, spec.attr, spec.value).Run(); err != nil {
			return fmt.Errorf("managed account creation incomplete: %w", err)
		}
	}
	if err := os.Mkdir(r.Home, 0700); err != nil {
		return err
	}
	uid, _ := strconv.Atoi(r.UID)
	gid, _ := strconv.Atoi(r.GID)
	return os.Chown(r.Home, uid, gid)
}
func prepareMacAccountRoot(base string) error {
	if err := os.MkdirAll(base, 0711); err != nil {
		return err
	}
	info, err := os.Lstat(base)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return fmt.Errorf("unsafe managed account root")
	}
	if err := os.Chmod(base, 0711); err != nil {
		return err
	}
	return nil
}

func prepareRuntime(ctx context.Context, r *runtimeState, l hostAssignment, _ string, save func() error) error {
	if r.Home != "/Library/crabbox-host-accounts/"+r.User+"/home" {
		return fmt.Errorf("invalid managed home binding")
	}
	base := filepath.Dir(filepath.Dir(r.Home))
	if err := prepareMacAccountRoot(base); err != nil {
		return err
	}
	control := filepath.Dir(r.Home)
	if err := os.Mkdir(control, 0711); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(control)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return fmt.Errorf("unsafe managed account directory")
	}
	fields, err := account(ctx, r)
	if err != nil {
		return err
	}
	if fields == nil {
		if _, err = os.Lstat(r.Home); !os.IsNotExist(err) {
			return fmt.Errorf("managed home already exists or cannot be inspected")
		}
		if err = createMacAccount(ctx, r, save); err != nil {
			return fmt.Errorf("create managed account: %w", err)
		}
		fields, err = account(ctx, r)
		if err != nil || fields == nil {
			return fmt.Errorf("created account identity unavailable")
		}
	}
	r.UID = fields[2]
	r.GID = fields[3]
	if err = save(); err != nil {
		return err
	}
	uid, err := strconv.Atoi(r.UID)
	if err != nil || uid <= 0 {
		return fmt.Errorf("invalid managed UID")
	}
	gid, err := strconv.Atoi(fields[3])
	if err != nil {
		return err
	}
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
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	target := filepath.Join(control, "crabbox-endpoint")
	if err := copyMacRuntimeTool(executable, target); err != nil {
		return err
	}
	tools, err := prepareMacRuntimeTools(control)
	if err != nil {
		return err
	}
	if err = os.Chmod(r.Endpoint, 0440); err != nil {
		return err
	}
	if err = save(); err != nil {
		return err
	}
	uid32 := uint32(uid)
	profile, err := macSandboxProfile(r.Home)
	if err != nil {
		return err
	}
	temp := filepath.Join(r.Home, "tmp")
	if err := os.Mkdir(temp, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if err := os.Chown(temp, uid, gid); err != nil {
		return err
	}
	command := exec.Command("/usr/bin/sandbox-exec", "-p", profile, target, "host", "endpoint", "--endpoint-state", r.Endpoint)
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid32, Gid: uint32(gid), Groups: []uint32{uint32(gid)}}}

	command.Stderr = os.Stderr
	command.Env = []string{"PATH=" + tools + ":/usr/local/bin:/usr/bin:/bin", "HOME=" + r.Home, "USER=" + r.User, "LOGNAME=" + r.User, "TMPDIR=" + filepath.Join(r.Home, "tmp") + "/"}
	if err = command.Start(); err != nil {
		return err
	}
	go func() { _ = command.Wait() }()
	return nil
}
func cleanupRuntime(ctx context.Context, r *runtimeState, _ string) error {
	if r.Home != "/Library/crabbox-host-accounts/"+r.User+"/home" || !strings.HasPrefix(r.User, "cbh") || strings.ContainsAny(r.User, "/\\") {
		return fmt.Errorf("invalid managed home binding")
	}
	fields, err := account(ctx, r)
	if err != nil {
		return err
	}
	if fields == nil {
		if _, err = os.Lstat(r.Home); !os.IsNotExist(err) {
			return fmt.Errorf("managed account absent but home remains; operator recovery required")
		}
		if err := cleanupPrivateGroup(ctx, r); err != nil {
			return err
		}
		return os.RemoveAll(filepath.Dir(r.Home))
	}
	uid := fields[2]
	// The account is unique to this generation. No process-name or machine-wide
	// cleanup, shutdown, reboot, or provider deletion is permitted here.
	if err := stopMacProcesses(ctx, uid); err != nil {
		return err
	}
	if err := removeMacAccount(ctx, r, func() error {
		if err := os.RemoveAll(r.Home); err != nil {
			return err
		}
		if _, err := os.Lstat(r.Home); !os.IsNotExist(err) {
			return fmt.Errorf("managed home removal unconfirmed")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := cleanupPrivateGroup(ctx, r); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Dir(r.Home))
}

func removeMacAccount(ctx context.Context, r *runtimeState, removeHome func() error) error {
	fields, err := account(ctx, r)
	if err != nil {
		return err
	}
	if fields == nil {
		return fmt.Errorf("managed account binding unavailable")
	}
	if err := removeHome(); err != nil {
		return err
	}
	fields, err = account(ctx, r)
	if err != nil {
		return err
	}
	if fields == nil {
		return fmt.Errorf("managed account binding unavailable")
	}
	if err := macCommand(ctx, "/usr/bin/dscl", ".", "-delete", "/Users/"+r.User).Run(); err != nil {
		return fmt.Errorf("managed account removal pending")
	}
	fields, err = account(ctx, r)
	if err != nil || fields != nil {
		return fmt.Errorf("managed account removal unconfirmed")
	}
	return nil
}

func cleanupPrivateGroup(ctx context.Context, r *runtimeState) error {
	exists, err := macRecord(ctx, "/Groups", r.User)
	if err != nil || !exists {
		return err
	}
	for attr, expected := range map[string]string{"RealName": r.Marker, "PrimaryGroupID": r.GID} {
		value, err := macAttribute(ctx, "/Groups/"+r.User, attr)
		if err != nil || expected == "" || value != expected {
			return fmt.Errorf("managed group ownership mismatch")
		}
	}
	// A private group must have no explicit members. Missing optional attributes
	// are inspected through the complete record rather than treated as command success.
	out, err := macCommand(ctx, "/usr/bin/dscl", ".", "-read", "/Groups/"+r.User).Output()
	if err != nil {
		return err
	}
	if macGroupHasMembers(out) {
		return fmt.Errorf("managed group has foreign members")
	}
	out, err = macCommand(ctx, "/usr/bin/dscl", ".", "-list", "/Users", "PrimaryGroupID").Output()
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == r.GID {
			return fmt.Errorf("managed group has a primary member")
		}
	}

	if err := macCommand(ctx, "/usr/bin/dscl", ".", "-delete", "/Groups/"+r.User).Run(); err != nil {
		return err
	}
	exists, err = macRecord(ctx, "/Groups", r.User)
	if err != nil || exists {
		return fmt.Errorf("managed group removal unconfirmed")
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

func prepareMacRuntimeTools(control string) (string, error) {
	tools := filepath.Join(control, "tools")
	if err := os.Mkdir(tools, 0700); err != nil {
		return "", err
	}
	if err := os.Chmod(tools, 0755); err != nil {
		return "", err
	}
	if err := copyMacRuntimeTool("/bin/ps", filepath.Join(tools, "ps")); err != nil {
		return "", err
	}
	return tools, nil
}

func copyMacRuntimeTool(source, dest string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if copyErr == nil {
		copyErr = out.Chmod(0755)
	}
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func validateMacGuest(out []byte, err error) error {
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		return fmt.Errorf("macOS managed hosts require an isolated virtual machine; physical Macs are not eligible")
	}
	return nil
}
func macGroupHasMembers(out []byte) bool {
	active := false
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			key, value, ok := strings.Cut(line, ":")
			active = ok && (key == "GroupMembership" || key == "GroupMembers")
			if active && strings.TrimSpace(value) != "" {
				return true
			}
		} else if active {
			return true
		}
	}
	return false
}

// Deny by default, including Mach/XPC delegation to unsandboxed system services.
// Descendants inherit this profile; writable storage is only the private home.
func macSandboxProfile(home string) (string, error) {
	if !filepath.IsAbs(home) || strings.ContainsAny(home, "\\\"\n\r") {
		return "", fmt.Errorf("invalid sandbox home")
	}
	return `(version 1)
(deny default)
(allow process-exec process-fork)
(allow signal (target same-sandbox))
(allow file-read*)
(allow file-write* (subpath "` + home + `") (literal "/dev/null") (literal "/dev/tty") (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$"))
(allow file-ioctl (literal "/dev/tty") (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$"))
(allow sysctl-read)
(allow network*)`, nil
}

func stopMacProcesses(ctx context.Context, uid string) error {
	var err error
	for _, flag := range []string{"-u", "-U"} {
		_ = macCommand(ctx, "/usr/bin/pkill", "-KILL", flag, uid).Run()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		stopped := true
		for _, flag := range []string{"-u", "-U"} {
			err = macCommand(ctx, "/usr/bin/pgrep", flag, uid).Run()
			if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 1 {
				continue
			}
			if err != nil || time.Now().After(deadline) || ctx.Err() != nil {
				return fmt.Errorf("managed processes not confirmed stopped")
			}
			stopped = false
		}
		if stopped {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

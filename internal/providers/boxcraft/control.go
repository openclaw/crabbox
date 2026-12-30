package boxcraft

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"github.com/openclaw/crabbox/internal/providers/shared"
)

const (
	commandTimeout       = 2 * time.Minute
	cloneTimeout         = 10 * time.Minute
	powerOffTimeout      = 30 * time.Second
	qemuProbeTimeout     = 15 * time.Second
	maxOutputBytes       = 4 << 20
	networkNAT           = "nat"
	templateArchitecture = "x86_64"
	stateOff             = "off"
	stateInterrupted     = "interrupted"
	stateSuspended       = "suspended"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var qemuProbeArgs = []string{
	"-accel", "kvm", "-machine", "none", "-nodefaults", "-display", "none",
	"-vnc", "none,password=on", "-netdev", "user,id=probe", "-monitor", "stdio",
}

type machine struct {
	ID        string            `json:"id"`
	Config    machineConfig     `json:"config"`
	Disk      *machineDisk      `json:"disk"`
	DataDisks []machineDataDisk `json:"data_disks"`
	Forwards  []forward         `json:"forwards"`
}

type machineConfig struct {
	Name    string `json:"name"`
	Network string `json:"network"`
}

type machineDisk struct {
	Architecture string `json:"architecture"`
}

type machineDataDisk struct {
	ID string `json:"id"`
}

type forward struct {
	Protocol  string `json:"protocol"`
	HostPort  int    `json:"host_port"`
	GuestPort int    `json:"guest_port"`
}

type hostReport struct {
	Backend string `json:"backend"`
	Status  struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	} `json:"status"`
	QEMU *struct {
		Path    string `json:"path"`
		Version string `json:"version"`
	} `json:"qemu"`
}

type guestResult struct {
	ExitCode  *int   `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

type keptFolder struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

type boxCommand struct {
	args     []string
	timeout  time.Duration
	ownGroup bool
}

func (b *backend) requireHost() error {
	if b.hostOS != "linux" || b.hostArch != "amd64" {
		return core.Exit(2, "provider=boxcraft requires a local Linux x86-64 host with KVM; this host is %s/%s", b.hostOS, b.hostArch)
	}
	return nil
}

func (b *backend) execute(ctx context.Context, action string, req core.LocalCommandRequest, timeout time.Duration) (string, error) {
	if err := b.requireHost(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req.MaxCapturedOutputBytes = maxOutputBytes
	result, err := b.rt.Exec.Run(ctx, req)
	if err == nil && result.ExitCode != 0 {
		err = fmt.Errorf("exit status %d", result.ExitCode)
	}
	if err != nil {
		return "", errors.Join(shared.LocalCommandError(action, result, err), ctx.Err())
	}
	return result.Stdout, nil
}

func (b *backend) box(ctx context.Context, out any, command boxCommand) error {
	if command.timeout == 0 {
		command.timeout = commandTimeout
	}
	action := "boxcraft-cli " + command.args[0]
	stdout, err := b.execute(ctx, action, core.LocalCommandRequest{
		Name:                    b.cfg.BoxCraft.CLIPath,
		Args:                    append([]string{"--library", b.cfg.BoxCraft.Library}, command.args...),
		RequireProcessGroupJoin: command.ownGroup,
	}, command.timeout)
	if err != nil || out == nil {
		return err
	}
	if err := json.Unmarshal([]byte(stdout), out); err != nil {
		return core.Exit(5, "%s returned unexpected output: %v", action, err)
	}
	return nil
}

func (b *backend) machines(ctx context.Context) ([]machine, error) {
	var machines []machine
	if err := b.box(ctx, &machines, boxCommand{args: []string{"list"}}); err != nil {
		return nil, err
	}
	for _, m := range machines {
		if !uuidPattern.MatchString(m.ID) || m.Config.Name == "" {
			return nil, core.Exit(5, "boxcraft-cli list returned a machine without a valid UUID and name")
		}
	}
	return machines, nil
}

func findMachine(machines []machine, id string) (machine, bool) {
	for _, m := range machines {
		if m.ID == id {
			return m, true
		}
	}
	return machine{}, false
}

func (b *backend) machineState(ctx context.Context, id string) (string, error) {
	var status struct {
		State string `json:"state"`
	}
	if err := b.box(ctx, &status, boxCommand{args: []string{"status", id}}); err != nil {
		return "", err
	}
	if status.State == "" {
		return "", core.Exit(5, "boxcraft-cli status returned no state for %s", id)
	}
	return status.State, nil
}

func stopped(state string) bool { return state == stateOff || state == stateInterrupted }

func (b *backend) cloneTemplate(ctx context.Context, template, name string) (string, error) {
	var clone machine
	if err := b.box(ctx, &clone, boxCommand{args: []string{"clone", template, name}, timeout: cloneTimeout, ownGroup: true}); err != nil {
		return "", err
	}
	if !uuidPattern.MatchString(clone.ID) || clone.ID == template || clone.Config.Name != name {
		return "", core.Exit(5, "boxcraft-cli clone did not return the requested new machine")
	}
	return clone.ID, nil
}

func (b *backend) connectClone(ctx context.Context, id string, port int) error {
	var edited machine
	if err := b.box(ctx, &edited, boxCommand{args: []string{"edit", id, "--network", networkNAT}}); err != nil {
		return err
	}
	var rules struct {
		Forwards []forward `json:"forwards"`
	}
	if err := b.box(ctx, &rules, boxCommand{args: []string{"forward", id, "--rule", fmt.Sprintf("tcp:%d:22", port)}}); err != nil {
		return err
	}
	want := forward{Protocol: "tcp", HostPort: port, GuestPort: 22}
	if edited.Config.Network != networkNAT || len(rules.Forwards) != 1 || rules.Forwards[0] != want {
		return core.Exit(5, "BoxCraft did not save the NAT network and SSH forward for %s", id)
	}
	return nil
}

func (b *backend) guestExec(ctx context.Context, id string, command ...string) (string, error) {
	var result guestResult
	args := append([]string{"guest-exec", id, "--as-agent-user", "--"}, command...)
	if err := b.box(ctx, &result, boxCommand{args: args}); err != nil {
		return "", err
	}
	if result.ExitCode == nil || *result.ExitCode != 0 || result.Truncated {
		detail := strings.TrimSpace(result.Stderr)
		if len(detail) > 500 {
			detail = detail[:500]
		}
		return "", core.Exit(5, "BoxCraft guest command failed: %s", core.Blank(detail, "no successful exit code"))
	}
	return result.Stdout, nil
}

func (b *backend) powerOff(ctx context.Context, id string) error {
	state, err := b.machineState(ctx, id)
	if err != nil || state == stateOff {
		return err
	}
	if state == stateSuspended {
		if err := b.box(ctx, nil, boxCommand{args: []string{"suspend", id, "--discard"}}); err != nil {
			return err
		}
		state, err = b.machineState(ctx, id)
		if err != nil || state == stateOff {
			return err
		}
	}
	if state == stateInterrupted {
		if err := b.restartInterrupted(ctx, id); err != nil {
			return err
		}
	}
	powerErr := b.box(ctx, nil, boxCommand{args: []string{"power", id, "off", "--confirm"}})
	ctx, cancel := context.WithTimeout(ctx, powerOffTimeout)
	defer cancel()
	for {
		state, err = b.machineState(ctx, id)
		if err == nil && state == stateOff {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(powerErr, err, core.Exit(5, "BoxCraft machine %s did not power off (state=%s)", id, core.Blank(state, "unknown")))
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// QEMU leaves its pid file behind when it is killed or the host loses power, and
// boxcraft-cli remove refuses the machine until a later QEMU exits in order.
func (b *backend) restartInterrupted(ctx context.Context, id string) error {
	if err := b.box(ctx, nil, boxCommand{args: []string{"edit", id, "--network", "disconnected"}}); err != nil {
		return err
	}
	return b.box(ctx, nil, boxCommand{args: []string{"start", id}})
}

func (b *backend) diskEncrypted(ctx context.Context, id string) (bool, error) {
	var report struct {
		Encrypted *bool `json:"encrypted"`
	}
	if err := b.box(ctx, &report, boxCommand{args: []string{"disk-encryption", id}}); err != nil {
		return false, err
	}
	if report.Encrypted == nil {
		return false, core.Exit(5, "boxcraft-cli disk-encryption returned no answer for %s", id)
	}
	return *report.Encrypted, nil
}

func (b *backend) keptFolders(ctx context.Context) ([]keptFolder, error) {
	var report struct {
		KeptDisks []keptFolder `json:"kept_disks"`
	}
	if err := b.box(ctx, &report, boxCommand{args: []string{"kept-disks"}}); err != nil {
		return nil, err
	}
	if report.KeptDisks == nil {
		return nil, core.Exit(5, "boxcraft-cli kept-disks returned no list")
	}
	return report.KeptDisks, nil
}

// unfinishedCopies lists the folders in which BoxCraft builds a disk before it
// publishes it. A killed boxcraft-cli leaves its folder behind, and kept-disks
// omits it:
// https://github.com/storytold/boxcraft/blob/a296a6abb796e333ca1233fda41bb17fed84f96b/docs/STORAGE.md
func (b *backend) unfinishedCopies() ([]string, error) {
	root := b.cfg.BoxCraft.Library + ".machines"
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var copies []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "allocating-") {
			copies = append(copies, filepath.Join(root, entry.Name()))
		}
	}
	return copies, nil
}

func (b *backend) unregisteredFolders(ctx context.Context) ([]string, error) {
	kept, err := b.keptFolders(ctx)
	if err != nil {
		return nil, err
	}
	folders, err := b.unfinishedCopies()
	if err != nil {
		return nil, err
	}
	for _, folder := range kept {
		folders = append(folders, folder.ID)
	}
	return folders, nil
}

func (b *backend) keptFolder(ctx context.Context, id string) (keptFolder, bool, error) {
	folders, err := b.keptFolders(ctx)
	if err != nil {
		return keptFolder{}, false, err
	}
	for _, folder := range folders {
		if folder.ID == id {
			return folder, true, nil
		}
	}
	return keptFolder{}, false, nil
}

func (b *backend) hostReport(ctx context.Context) (hostReport, error) {
	var host hostReport
	err := b.box(ctx, &host, boxCommand{args: []string{"host"}})
	return host, err
}

func (host hostReport) requireKVM() error {
	if host.Backend != "KVM" || host.Status.State != "available" {
		return core.Exit(2, "BoxCraft reports no usable KVM (backend=%s state=%s): %s", core.Blank(host.Backend, "none"), core.Blank(host.Status.State, "unknown"), core.Blank(host.Status.Reason, "check access to /dev/kvm"))
	}
	return nil
}

// boxcraft-cli host reports a QEMU as usable even when it was built without the
// VNC password authentication and user networking that every machine needs.
func (b *backend) requireQEMU(ctx context.Context, host hostReport) error {
	if host.QEMU == nil || host.QEMU.Path == "" {
		return core.Exit(2, "BoxCraft found no qemu-system-x86_64")
	}
	_, err := b.execute(ctx, "QEMU probe", core.LocalCommandRequest{
		Name: host.QEMU.Path, Args: qemuProbeArgs, Stdin: strings.NewReader("quit\n"),
	}, qemuProbeTimeout)
	if err != nil {
		return fmt.Errorf("%s cannot start BoxCraft machines; it needs KVM, VNC with DES authentication and user networking: %w", host.QEMU.Path, err)
	}
	return nil
}

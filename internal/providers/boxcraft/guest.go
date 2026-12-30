package boxcraft

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
	"golang.org/x/crypto/ssh"
)

const guestPollInterval = 500 * time.Millisecond

const guestReadyCheck = `test "$(uname -sm)" = "Linux x86_64" && command -v bash >/dev/null && command -v git >/dev/null && command -v rsync >/dev/null && command -v tar >/dev/null`

// A clone starts with the template's SSH host keys and machine ID. Journald
// restarts because it stores logs under the machine ID it read at boot.
const rotateIdentityScript = `set -eu
rm -f /etc/ssh/ssh_host_*
ssh-keygen -A >/dev/null
id=$(tr -d - </proc/sys/kernel/random/uuid)
printf '%s\n' "$id" >/etc/machine-id
if [ -f /var/lib/dbus/machine-id ] && [ ! -L /var/lib/dbus/machine-id ]; then
  printf '%s\n' "$id" >/var/lib/dbus/machine-id
fi
systemctl try-restart systemd-journald
unit=ssh
systemctl cat "$unit" >/dev/null 2>&1 || unit=sshd
systemctl reset-failed "$unit" 2>/dev/null || true
systemctl restart "$unit"
cat /etc/ssh/ssh_host_ed25519_key.pub /etc/machine-id`

var guestMachineIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (b *backend) establishGuestIdentity(ctx context.Context, r *record) error {
	if err := b.waitForGuestBoot(ctx, r.MachineID); err != nil {
		return err
	}
	output, err := b.guestExec(ctx, r.MachineID, "/bin/sh", "-c", rotateIdentityScript)
	if err != nil {
		return err
	}
	r.SSHHostKey, r.GuestMachineID, err = parseGuestIdentity(output)
	return err
}

// While systemd is still starting units, sshd exits if its host keys are missing
// and cloud-init may replace them.
func (b *backend) waitForGuestBoot(ctx context.Context, id string) error {
	for {
		state, agentErr := b.guestExec(ctx, id, "/bin/sh", "-c", "systemctl is-system-running || true")
		if agentErr == nil {
			state = strings.TrimSpace(state)
			if state == "running" || state == "degraded" {
				return nil
			}
			agentErr = core.Exit(5, "systemd state is %q", state)
		}
		if state, err := b.machineState(ctx, id); err == nil && stopped(state) {
			return core.Exit(5, "BoxCraft machine %s stopped while booting (state=%s); see boxcraft-cli log %s", id, state, id)
		}
		select {
		case <-ctx.Done():
			return errors.Join(core.Exit(5, "BoxCraft guest did not finish booting; the template needs systemd and a running qemu-guest-agent"), agentErr, ctx.Err())
		case <-time.After(guestPollInterval):
		}
	}
}

func parseGuestIdentity(output string) (hostKey, machineID string, err error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 2 {
		return "", "", core.Exit(5, "BoxCraft guest returned an unexpected identity report")
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(lines[0]))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(rest) != 0 {
		return "", "", core.Exit(5, "BoxCraft guest returned an invalid ED25519 host key")
	}
	machineID = strings.TrimSpace(lines[1])
	if !guestMachineIDPattern.MatchString(machineID) {
		return "", "", core.Exit(5, "BoxCraft guest returned an invalid machine ID")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), machineID, nil
}

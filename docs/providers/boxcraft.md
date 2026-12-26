# BoxCraft

**Experimental.** Disposable Linux VMs on a local Linux x86-64 KVM host, cloned
from one prepared [BoxCraft](https://github.com/storytold/boxcraft) machine.

Read this when you:

- choose `provider: boxcraft`;
- prepare a BoxCraft template machine for Crabbox;
- change `internal/providers/boxcraft`.

Each lease is a full clone with its own kernel, disk, machine ID, SSH host keys
and loopback SSH port. Crabbox drives `boxcraft-cli`, then uses its normal SSH
sync, command, results and release paths. The coordinator is never involved.

BoxCraft is not a boundary for hostile code. Run only workloads you would trust
on the host.

**Target:** Linux x86-64. **Host:** Linux x86-64 with KVM.
**Capabilities:** SSH, Crabbox sync, cleanup. Windows and macOS guests or hosts,
desktop, browser, code, checkpoints and Tailscale are unsupported.

## Host requirements

- Read and write access to `/dev/kvm`.
- `boxcraft-cli`. BoxCraft's nightly archive contains only the desktop
  application, so build the CLI from source. This provider is tested with
  revision `a296a6abb796e333ca1233fda41bb17fed84f96b`; BoxCraft promises no
  stable CLI, so check a later revision with `crabbox doctor` and a test run:

  ```sh
  git clone https://github.com/storytold/boxcraft && cd boxcraft
  git checkout a296a6abb796e333ca1233fda41bb17fed84f96b
  cargo build --release -p boxcraft-cli
  ```
- `qemu-system-x86_64` and `qemu-img`. QEMU must be built with user networking
  (libslirp), VNC, and a crypto library that provides DES for VNC password
  authentication (nettle, libgcrypt or GnuTLS). BoxCraft's own `host` command
  reports a QEMU without these as available, and machines then fail to start
  with `-vnc: invalid option` or `Cipher backend does not support DES
  algorithm`. `crabbox doctor` and every acquisition start QEMU for a moment
  without a disk or guest to check them.
- An OpenSSH client and `rsync`.

Use a BoxCraft library file dedicated to Crabbox. BoxCraft rejects overlapping
writes to one library. Crabbox serializes its own clone, edit, forward, start and
remove commands, but it cannot serialize the BoxCraft application or another
tool that writes the same file.

## Prepare the template

The template is an ordinary BoxCraft machine that you install once, power off and
leave alone. Crabbox clones it and never edits, starts or deletes it. It must
be an x86-64 machine with exactly one disk, without encryption. BoxCraft also runs
32-bit x86 machines, but Crabbox leases promise x86-64, and BoxCraft does not clone
encrypted or data disks.

The guest needs:

- Linux x86-64 with systemd and `qemu-guest-agent` enabled. Crabbox reads the
  SSH host key through the agent before it opens the first SSH connection, and
  runs the identity script as the agent's user, which must be root.
- An OpenSSH server on port 22 that uses the default
  `/etc/ssh/ssh_host_*` keys.
- `bash`, `git`, `rsync`, `tar` and `ssh-keygen`.
- A user (default `crabbox`) that accepts your private key and can write the
  configured work root.
- DHCP on any Ethernet interface. A clone gets a new MAC address, so a network
  configuration that matches the template's MAC leaves the clone offline.
- A kernel with a driver for BoxCraft's emulated network card (e1000 or
  PCnet). Debian's `genericcloud` image ships a cloud kernel without it: install
  `linux-image-amd64` and remove the cloud kernel.

Power the machine off before use. `crabbox doctor` and every acquisition refuse a
template that is running, suspended, encrypted or not x86-64, or that has a data
disk.
List UUIDs with:

```sh
boxcraft-cli --library /srv/boxcraft/crabbox.json list
```

## Configuration

```yaml
provider: boxcraft
boxcraft:
  cliPath: /opt/boxcraft/boxcraft-cli
  library: /srv/boxcraft/crabbox.json
  template: 11111111-1111-4111-8111-111111111111
  user: crabbox
  sshKey: ~/.ssh/boxcraft-template
  workRoot: /tmp/crabbox
  startupTimeout: 5m
```

| Key | Flag | Environment | Default |
| --- | --- | --- | --- |
| `cliPath` | `--boxcraft-cli` | `CRABBOX_BOXCRAFT_CLI` | `boxcraft-cli` |
| `library` | `--boxcraft-library` | `CRABBOX_BOXCRAFT_LIBRARY` | required |
| `template` | `--boxcraft-template` | `CRABBOX_BOXCRAFT_TEMPLATE` | required |
| `user` | `--boxcraft-user` | `CRABBOX_BOXCRAFT_USER` | `crabbox` |
| `sshKey` | `--boxcraft-ssh-key` | `CRABBOX_BOXCRAFT_SSH_KEY` | shared `sshKey` |
| `workRoot` | `--boxcraft-work-root` | `CRABBOX_BOXCRAFT_WORK_ROOT` | `/tmp/crabbox` |
| `startupTimeout` | `--boxcraft-startup-timeout` | `CRABBOX_BOXCRAFT_STARTUP_TIMEOUT` | `5m` |

`template` is a UUID, not a display name.
Put `cliPath`, `library`, `template`, `user` and `sshKey` in your user
configuration, the environment or flags. Repository configuration may set only
`workRoot` and `startupTimeout`. If a repository sets the shared `ssh.key`,
Crabbox refuses to acquire a lease until you set `boxcraft.sshKey` yourself, so a
repository cannot choose which of your keys the guest is offered.

`cliPath` must be an absolute path or a command name on `PATH`. `library` and the
SSH key must be absolute paths. All three may start with `~/`. Crabbox refuses
other relative paths, because the current checkout could supply such a file.

A clone inherits the template's CPU count, memory and disk size. Change them on
the template with `boxcraft-cli edit`.

## Use

```sh
crabbox doctor --provider boxcraft
crabbox run --provider boxcraft -- go test ./...

crabbox warmup --provider boxcraft --slug vm-smoke
crabbox run --provider boxcraft --id vm-smoke -- uname -a
crabbox ssh --provider boxcraft --id vm-smoke
crabbox stop --provider boxcraft vm-smoke
```

`doctor` changes nothing. It checks the host platform, the CLI, KVM, QEMU, the private key file and
that the template exists, is powered off and can be cloned. It reports the guest as `unchecked`, because only a booted clone can prove the guest
agent, SSH user and tools.

## Acquisition and SSH trust

Under a host-wide library lock, Crabbox:

1. records the lease, a random machine name, a loopback port and the machine
   folders and unfinished disk copies that the library already has unregistered;
2. clones the template under that name and records the clone's UUID;
3. switches the clone to NAT, adds one `127.0.0.1:PORT -> guest:22` forward and
   starts it.

It then releases the lock, waits through the guest agent until systemd has finished
booting, and replaces the clone's SSH host keys and machine ID. The new ED25519 host key comes back through the guest
agent. Crabbox writes it to a known-hosts file for that lease and connects with
strict host-key checking, so a different key fails the first connection and every
new one after it. Crabbox never falls back to port 22, which on loopback would be the
host's own SSH server.

`startupTimeout` covers the boot, the identity change and SSH readiness. Cloning
has its own ten-minute limit. An interrupt during the clone takes effect once the
copy ends, so the new machine is always recorded.

## Ownership, stop and cleanup

`stop` and `cleanup` delete a machine only when its UUID and its random name both
match the lease's record, and the local claim is unchanged. The UUID comes only
from the reply to Crabbox's own clone command. If either differs,
`list` and `status` show `conflict` and deletion is refused. Renaming a leased
machine in BoxCraft has this effect; rename it back and retry.

The same check applies to a disk that BoxCraft kept after someone removed the
machine's definition. `stop` and `cleanup` delete it only if the name BoxCraft
saved with it matches too, or if Crabbox had already begun removing that machine.

Unless the machine is running under its recorded UUID and name, `status` reports
the state it found, such as `conflict`, `off` or `missing`, with no address and
`ready=false`. Nothing renews the lease in that state: `heartbeat` fails, and
`status --wait` warns and leaves the claim unchanged.

If acquisition fails after the clone exists, the lease stays in `crabbox list`
with the state `recovery` so you can inspect the machine. Remove it with
`crabbox stop --provider boxcraft LEASE_ID`. `crabbox cleanup` also removes it
unless you passed `--keep`, in which case it waits for the lease to expire.

If Crabbox is killed while cloning, or BoxCraft reports an error after copying the
disk, the record has no UUID. Crabbox then deletes nothing, because a matching
name does not prove that a machine belongs to the lease. For ten minutes after an
interrupted acquisition began, `stop` refuses and `cleanup` skips the lease, as the
copy may still be running. After that both check the library:

- If a machine has the recorded name, or `kept-disks` lists a folder that was not
  there before the clone and is not saved under another name, they fail, name it
  and keep the record.
- If `LIBRARY.machines` has an `allocating-*` folder that was not there before the
  clone, they do the same. BoxCraft builds a disk in such a folder, and one stays
  behind when BoxCraft is killed during the copy. `kept-disks` does not list it.
- Otherwise they retire the record.

To settle such a lease, inspect what the error names, remove it with BoxCraft, and
run `stop` again:

```sh
boxcraft-cli --library LIBRARY remove UUID --delete-files --confirm
boxcraft-cli --library LIBRARY kept-disks --delete UUID --confirm
```

Use the first command for a machine and the second for a folder that `kept-disks`
lists. `disk UUID --recover` turns such a folder back into a machine so you can
look inside it. Delete an `allocating-*` folder by hand once no BoxCraft process
uses it.

If QEMU was killed or the host lost power, `list` shows `interrupted` and the lease
cannot be reused. BoxCraft will not delete such a machine until QEMU has exited
cleanly, so `stop` and `cleanup` first start it without a network and power it off.

`stop` does not need SSH. If Crabbox cannot pin the guest's host key, it skips its
cleanup inside the guest with a warning and still deletes the machine.

Leases expire only when something runs `crabbox cleanup --provider boxcraft`;
BoxCraft enforces no deadline of its own. `cleanup --dry-run` changes nothing. It
checks only whether each lease is due for removal and whether Crabbox can prove it
owns the machine or kept disk, and fails where that proof is missing. The removal
itself can still fail, for example because BoxCraft refuses to delete a folder that
holds a file it did not put there.

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| `cannot start BoxCraft machines` | QEMU's message follows. Install a QEMU with the missing feature, or put one earlier on `PATH`. |
| `guest did not finish booting` | `qemu-guest-agent` is missing or disabled in the template, or a systemd unit never finishes starting. |
| `guest SSH readiness failed` | The user, key, DHCP configuration, network driver or a required tool is wrong in the template. |
| `stopped while booting` | Run `boxcraft-cli --library LIBRARY log UUID`. |
| `must be powered off` | Shut the template down in BoxCraft. |
| `has a data disk` or `has an encrypted disk` | Prepare a template with one unencrypted disk. |
| `cannot choose the BoxCraft SSH key` | The repository sets `ssh.key`. Set `boxcraft.sshKey` in your user configuration. |
| `never confirmed the clone` or `may hold its disk` | See [Ownership, stop and cleanup](#ownership-stop-and-cleanup). |

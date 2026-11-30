# Hyper-V

Provider id: `hyperv`
Kind: SSH lease
Targets: Windows (native)
Family: `local-vm`

## Overview

The Hyper-V provider creates and manages Windows virtual machines on a
local Windows host using Microsoft Hyper-V. VMs are provisioned as Generation 2
VMs from a Windows VHDX template, connected to a configurable virtual
switch (default: "Default Switch"), and accessed over SSH. Windows normal mode
is the default target when `--target` is omitted.

| Capability | Windows normal |
| --- | --- |
| SSH, Crabbox sync, cleanup | Yes |
| Pause and resume | Yes |
| Desktop and browser | Yes, through PowerShell Direct |
| Native checkpoint create, restore, fork, delete ([details](#checkpoints)) | Yes |
| `crabbox cp` of one regular file over SFTP ([details](../commands/cp.md#native-windows-regular-files)) | Yes |

Hyper-V must be enabled on the host (`Enable-WindowsOptionalFeature -Online
-FeatureName Microsoft-Hyper-V-All`). The provider is Windows-only and will
reject configuration on non-Windows hosts.

## Requirements

- Windows 10 Pro/Enterprise/Education or Windows Server with Hyper-V enabled
- PowerShell 5.1 or later (ships with Windows)
- A Generation 2 / UEFI VHDX template for the Windows guest
- A Windows VHDX with:
  - A local administrator account selected with `--hyperv-user`, with its
    password explicitly provided through `CRABBOX_HYPERV_GUEST_PASSWORD`
  - Network configured for DHCP on the Hyper-V virtual switch
  - Guest internet access to GitHub when OpenSSH or git must be installed on
    first use, and to nodejs.org when Node/npm must be installed
- The Hyper-V and Windows storage PowerShell modules

### Host permissions and doctor

Run Crabbox on the Hyper-V host from an account authorized to manage Hyper-V
VMs, switches, VHDXs, and storage. Membership in
the local `Hyper-V Administrators` group is sufficient and needs no elevation;
otherwise use an elevated shell.

Do not run the host-side Crabbox process as `LocalSystem`. Session 0 is only a
convenience for **unattended** hosts, where failed early PowerShell Direct
authentication can display credential UI that no one dismisses. It is unrelated
to the guest interactive desktop that `--desktop` and `desktop proof` establish
inside the VM. A `LocalSystem` host process resolves a different profile, so SSH
known-hosts, Crabbox config, and `PATH` differ from the invoking user, per-user
tools such as `ffmpeg` are missing, leftover state becomes `LocalSystem`-owned
and needs elevation to remove, and elevation wrappers can corrupt captured
command output.

`crabbox doctor --provider hyperv` is non-mutating. It checks that the host is
Windows, queries the Hyper-V optional feature, inventories VMs, and reports the
configured image path. It does not validate that the image exists or boots,
that Windows credentials work, or that optional browser requirements are satisfied. `--probe-ssh` reports that a running lease is
required rather than creating one. Its Hyper-V optional-feature query calls
`Get-WindowsOptionalFeature`, which requires elevation even when provisioning
does not, so an unelevated `Hyper-V Administrators` shell reports that one check
as failed while acquire, proof, and release still work.

OpenSSH, git, and Node/npm do **not** need to be pre-installed. On first acquire the
provider installs the pinned, SHA-256-verified Win32-OpenSSH MSI used by the
`Microsoft.OpenSSH.Preview` winget package and, if absent, portable MinGit
(also pinned and SHA-256-verified). The provider also runs the shared Windows
Node/npm baseline, downloading a pinned, SHA-256-verified Node archive if a
working Node/npm pair is absent. These installs are no-ops when already
present and working, so a prepared template skips the matching per-lease
download. OpenSSH bootstrap does not depend on
Windows Update, WSUS, or a matching Features on Demand source. This keeps the
template requirement to a plain Windows VHDX with a known admin password. ISO
images are not supported — provide a fully installed VHDX.

Windows acquisition allows up to 25 minutes overall, including a ten-minute
authenticated PowerShell Direct readiness budget after VM creation. An external
timeout shorter than that can terminate acquisition
before readiness finishes. Bootstrap progress on stderr distinguishes waiting for authentication
from completed credential escrow, SSH lockdown, and network connection. A booted
VM or a started network adapter alone does not prove guest authentication.

## Desktop and browser capabilities

`--desktop` installs the pinned, SHA-256-verified TightVNC server after the
OpenSSH and git bootstrap completes. TightVNC is configured without a firewall
exception and restricted to loopback; connect through Crabbox's SSH-backed VNC
or WebVNC commands. The guest account password is passed to PowerShell Direct
through the host process environment and a remoting argument, never on the
host command line. TightVNC receives a separate generated password stored at
`C:\ProgramData\crabbox\vnc.password`.

The desktop setup enables auto-logon and performs one expected Windows reboot.
Acquisition waits for bounded PowerShell Direct readiness, reruns the marked
idempotent setup after reboot, then waits for SSH, loopback VNC, and an active
interactive session for the configured `--hyperv-user` with a running Explorer
shell. TightVNC service readiness alone is not desktop readiness. If auto-logon
settings were applied to an already-marked template but no usable session
appears, acquisition performs at most two explicit bounded reboot retries,
reapplies the idempotent setup, waits again, and requires repeated stable SSH
probes.
`desktop=true` is recorded only after all checks succeed.

`--browser` is probe-only. After final SSH readiness, Crabbox accepts an
existing Microsoft Edge or Google Chrome installation. It does not install a
browser, and acquisition fails with a capability error when neither browser is
present. The `browser=true` label is recorded only after the probe succeeds.

For native Windows screenshot, video, and `desktop proof`, use a **fresh**
desktop lease acquired by the pinned Crabbox binary. Leases acquired without
`--desktop` are not upgraded in place. Git for Windows supplies
Mintty, and MP4 encoding requires local `ffmpeg` on the Hyper-V host:

```powershell
& $crabboxPath warmup --provider hyperv --target windows --desktop --keep `
  --hyperv-image 'E:\vhd\windows-template.vhdx' `
  --hyperv-user crabbox --hyperv-switch 'Default Switch'

ffmpeg -version
& $crabboxPath desktop proof --provider hyperv --id <lease> `
  --output 'C:\proof\<lease>' -- cmd.exe /d /c "echo desktop-proof"

& $crabboxPath stop --provider hyperv <lease>
```

Run this provider flow as the invoking interactive user, not as `LocalSystem`.
The interactive session the proof requires is the guest session belonging to the
SSH user, which the proof launcher targets; the host-side session is irrelevant.
Screenshot and video capture use short-lived interactive tasks in per-capture
directories protected for only the lease user, Builtin Administrators, and
LocalSystem. Normal completion and failure paths delete the tasks, scripts,
frames, archives, and protected directories; always stop the lease to remove the
VM and differencing disk.

Crabbox copies guest PowerShell scripts larger than 4 KB, such as screenshot
and video capture setup and Actions runner setup, to a protected guest directory and runs them with a
short argument-based command, because Windows OpenSSH intermittently
wedges its per-connection event loop while forwarding a large stdin payload;
when that happens the guest never finishes reading stdin and ssh aborts with
`Timeout, server <host> not responding` even though the guest is healthy.

Screenshot, video, and desktop input tasks run as the lease user through an
Interactive-logon scheduled task in that user's active session, so Crabbox does
not store the guest password in the guest for them. Desktop auto-logon needs the
password. Hyper-V desktop setup stores it only as the `DefaultPassword` LSA
secret that Winlogon reads, before the expected setup reboot, and never writes
it to the Winlogon `DefaultPassword` registry value, which any local account can
read; a registry value left by an older Crabbox is removed. If the LSA secret
cannot be stored, setup fails before the reboot.

Actions runner setup decodes
`windows.password` as strict UTF-8, preserves Unicode plus leading/trailing
whitespace exactly, and rejects only a zero-length file. The credential is never
trimmed, logged, or added to native process arguments.

### Preparing a Windows template

The only thing a base Windows VHDX needs is a reachable administrator account.
For example, from an elevated prompt inside the guest before capturing it:

```powershell
net user Administrator '<password>'   # or your admin account
net user Administrator /active:yes
```

Then point `--hyperv-image` at the VHDX and set `--hyperv-user Administrator`
and `CRABBOX_HYPERV_GUEST_PASSWORD=<password>`. The provider handles OpenSSH.

### Password-less templates (Windows dev-environment images)

Microsoft's downloadable Windows dev-environment VHDXs auto-log-on as `User`
with **no password**, and PowerShell Direct refuses empty credentials — so a
stock image fails the bootstrap as-is. Pass `--hyperv-init-password` to use one
unmodified:

```sh
set CRABBOX_HYPERV_GUEST_PASSWORD=<password>
crabbox warmup --provider hyperv --hyperv-image C:\Images\WinDev2407Eval.vhdx ^
  --hyperv-user User --hyperv-init-password
```

Before first boot the provider mounts the per-lease differencing disk, loads
its offline registry hive, and writes a `RunOnce` command that sets the guest
account's password to `CRABBOX_HYPERV_GUEST_PASSWORD` at the template's
auto-logon. Only the lease disk is modified; the template VHDX stays untouched.

Notes:

- Requires an explicit `CRABBOX_HYPERV_GUEST_PASSWORD` (the provider refuses
  to stamp its default password onto a guest).
- Neither the password nor the user name can contain `"` or `%` (both pass
  through `cmd.exe` at logon).
- This only works for templates that auto-log-on an administrator account
  (`RunOnce` fires at logon). Templates without auto-logon need a known
  password baked in, as above.
- The password is briefly visible inside the guest (the `RunOnce` registry
  value, then the `net.exe` command line at first logon). The guest belongs to
  the lease, and the differencing disk holding it is deleted on release.

## Configuration

`crabbox config show` displays loaded nonsecret Hyper-V settings in the `hyperv`
text line and JSON section, even when another provider is selected. It preserves
empty, zero and false values without resolving new defaults or invoking Hyper-V.
The guest password and credential-presence information are not displayed;
`initPassword` and `nestedVirtualization` report configured values, not live VM state.

### Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--hyperv-image` | (none) | Path to the guest VHDX template (required) |
| `--hyperv-user` | `crabbox` | Guest account for SSH; letters, digits, `.`, `_`, and `-` only |
| `--hyperv-work-root` | `C:\crabbox` | Guest work root |
| `--hyperv-cpu` | `4` | Number of virtual CPUs |
| `--hyperv-memory` | `8192` | Memory in MB |
| `--hyperv-switch` | `Default Switch` | Hyper-V virtual switch name |
| `--hyperv-storage` | (none) | Absolute host directory for new lease disks and VM configuration; see [Lease storage](#lease-storage) |
| `--hyperv-init-password` | `false` | Windows only: set the guest password at first boot via the lease disk |
| `--hyperv-nested-virtualization` | `false` | Expose virtualization extensions to newly created Hyper-V VMs |

Decoded negative CPU or memory values, including environment and explicit flag
values, are rejected when creating a VM, before native commands or local lease
state changes. Inherited sizing does not block stopping an existing lease or
cleaning up its resources; those operations retain their existing checks.
Zero retains the defaults
of 4 CPUs and 8192 MB. Positive memory values retain the existing binary
megabyte conversion, but values that overflow a signed 64-bit byte count are
rejected before native commands or local lease state changes. Other positive
sizing values are passed through unchanged. YAML CPU
and memory values still apply only when positive, so zero or negative YAML
values leave the previous setting unchanged.

### Config file

```yaml
hyperv:
  image: C:\Images\windows-crabbox.vhdx
  user: crabbox
  workRoot: C:\crabbox
  cpus: 4
  memory: 8192
  switch: Default Switch
  storage: D:\Hyper-V\crabbox
  initPassword: false
  nestedVirtualization: false
```

For Windows, keep `CRABBOX_HYPERV_GUEST_PASSWORD` in the environment or trusted
user config, not repository config. There is no default guest password.
`storage` is read only from user config, the environment, or the flag. Crabbox
creates and deletes lease files there, so, like Lume's `storage` and Windows
Sandbox's `tempRoot`, repository config cannot choose the host directory.

### Environment variables

| Variable | Description |
| --- | --- |
| `CRABBOX_HYPERV_IMAGE` | VHDX template path |
| `CRABBOX_HYPERV_USER` | SSH user inside the VM |
| `CRABBOX_HYPERV_WORK_ROOT` | Work root inside the VM |
| `CRABBOX_HYPERV_CPUS` | CPU count |
| `CRABBOX_HYPERV_MEMORY` | Memory in MB |
| `CRABBOX_HYPERV_SWITCH` | Virtual switch name |
| `CRABBOX_HYPERV_STORAGE` | Absolute host directory for new lease disks and VM configuration |
| `CRABBOX_HYPERV_GUEST_PASSWORD` | Windows guest password for PowerShell Direct bootstrap |
| `CRABBOX_HYPERV_INIT_PASSWORD` | Windows only: set the guest password at first boot (`true`/`false`) |
| `CRABBOX_HYPERV_NESTED_VIRTUALIZATION` | Expose virtualization extensions to newly created VMs (`true`/`false`) |

### Nested virtualization for WSL 2

WSL 2 inside a Hyper-V Windows guest requires [nested virtualization](https://learn.microsoft.com/en-us/windows/wsl/troubleshooting).
The host CPU, host Windows version and VM configuration version must meet
[Microsoft's Hyper-V nesting requirements](https://learn.microsoft.com/en-us/windows-server/virtualization/hyper-v/enable-nested-virtualization).
Use a Windows template with WSL 2 and the desired distro already set up; this
option exposes the CPU extensions but does not install or configure WSL.

From PowerShell on the Hyper-V host, with a template containing Ubuntu on WSL 2:

```powershell
crabbox run --provider hyperv --target windows --hyperv-nested-virtualization `
  --hyperv-image 'C:\Images\windows-crabbox.vhdx' --no-sync -- wsl.exe -d Ubuntu -- uname -a
```

Crabbox sets and reads back the VM processor setting before the first boot. If
either step fails, acquisition fails and Crabbox uses its normal failed-creation
cleanup. The option does not reconfigure existing leases or change `--windows-mode`.

### Lease storage

Each lease gets a differencing disk named after its VM, plus any automatic
checkpoint and checkpoint-fork disks, in a virtual hard disk directory, and its
VM configuration in `<VM directory>\<vm-name>\`. The template VHDX stays where
`--hyperv-image` points and is only read.

| `storage` | Virtual hard disk directory | VM directory |
| --- | --- | --- |
| unset | `%USERPROFILE%\Hyper-V\Virtual Hard Disks` | `%USERPROFILE%\Hyper-V\Virtual Machines` |
| `D:\Hyper-V\crabbox` | `D:\Hyper-V\crabbox\Virtual Hard Disks` | `D:\Hyper-V\crabbox\Virtual Machines` |

The value must be an absolute path; a relative or drive-relative value is
rejected before any host command or local lease state changes. Crabbox creates
the two subdirectories as needed.

Each lease records its directories in its local claim (`vhd_dir` and `vm_dir`
labels). Release, cleanup and checkpoint-fork rollback use those recorded
directories, not the current setting, so changing `storage` affects only new
leases and never strands an existing one. Leases created before these labels
existed use the `%USERPROFILE%\Hyper-V` directories. A claim whose recorded
directories are not clean absolute paths is refused rather than cleaned in a
guessed location. Ownership checks are unchanged in every location: only the
lease's deterministically named root and checkpoint disks, its fork-manifest
disks, and non-disk files under its own VM directory are removed.

Lease disks can hold the guest password, for example in the first-boot command
written by `--hyperv-init-password`, so the storage directory should be
owner-only. Your profile directory already is. A new directory elsewhere
inherits its parent's permissions; a folder at the root of a non-system drive
usually grants Authenticated Users modify access. Crabbox does not change these
permissions. To restrict an existing directory to you, SYSTEM (which Hyper-V
uses to write lease files), and Administrators:

```powershell
icacls D:\Hyper-V\crabbox /inheritance:r /grant:r "${env:USERDOMAIN}\${env:USERNAME}:(OI)(CI)F" "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F"
```

## Bootstrap contract

All targets start with a per-lease differencing root VHDX over the configured
template and a Generation 2 VM.

### Windows

During Windows `Acquire`, the provider:

1. Creates the per-lease differencing disk backed by the template.
2. With `--hyperv-init-password`, mounts the lease disk offline and writes a
   first-boot `RunOnce` that sets the guest password (password-less templates)
3. Creates and starts the VM with its network adapter disconnected
4. Waits for a trivial authenticated PowerShell Direct call to succeed. The
   readiness loop has an overall boot budget and bounds each attempt so a guest
   that is still booting cannot hang acquisition.
5. Escrows the exact guest password at
   `C:\ProgramData\crabbox\windows.password` for durable GitHub Actions runner
   startup. The password reaches the host PowerShell process only through
   `_CRABBOX_GP` and reaches the guest only through the remoting argument list.
   Crabbox writes UTF-8 without a BOM or newline to an empty temporary file
   after applying a fresh protected ACL containing only the selected local user,
   Builtin Administrators, and LocalSystem, then atomically replaces the target.
   The password is never added to lease claims, labels, or logs.
6. Uses PowerShell Direct to stop/disable sshd, add an inbound TCP/22 block
   rule, replace authorized keys, discard template `Match` authentication
   blocks, and restrict SSH to the selected user
7. Connects the network adapter, installs the pinned Win32-OpenSSH MSI from
   GitHub if `sshd` is absent, and keeps sshd stopped behind the quarantine rule
8. Reapplies the final key-only config, validates `sshd_config`, regenerates
   per-lease SSH host keys, starts sshd, and removes the quarantine rule last
9. Installs full, pinned Git for Windows (including Mintty) for `--desktop`;
   otherwise installs pinned MinGit when git is absent
10. With `--desktop`, installs/configures loopback-only TightVNC, handles its
    expected setup reboot through bounded PowerShell Direct retries, and reruns
    the marked setup idempotently
11. Ensures the shared Node/npm baseline
12. Waits for SSH readiness on the injected key and, for `--desktop`, loopback
    VNC plus an active Explorer-backed session for the configured guest user,
    followed by repeated stable SSH probes.
    When auto-logon settings have not taken effect, it performs at most two
    explicit reboot retries and repeats the bounded readiness checks
13. With `--browser`, probes for Edge or Chrome without installing either
14. Records successful desktop/browser lease labels only after all requested
    readiness checks pass

PowerShell Direct calls use the guest administrator password. Readiness and
later guest operations have bounded retries, preventing a stalled call from
hanging the lease.

Exhausting the PowerShell Direct boot-readiness budget reports a timeout while
preserving the last probe's diagnostic and public exit code. Caller cancellation
still takes precedence over that provider-owned budget.

## Checkpoints

`crabbox checkpoint` creates Hyper-V **production** checkpoints (native kind
`hyperv-vhdx`). Default `--mode auto` and `--strategy disk-snapshot` select it;
other strategies are refused. Crabbox sets the VM's checkpoint type to
`ProductionOnly`, so Hyper-V never falls back to a standard checkpoint. A
production checkpoint uses VSS inside the guest: it captures a consistent disk
state, not memory or running processes.

```powershell
crabbox checkpoint create --provider hyperv --id my-lease --name warm-deps
crabbox checkpoint restore chk_abc123 --provider hyperv --id my-lease
crabbox checkpoint fork chk_abc123 --provider hyperv --keep
crabbox checkpoint delete chk_abc123
```

**Create** requires an exact local claim on the source VM and holds the claim
fence for the whole operation. Before any VM change it durably records the
source VM ID, a unique snapshot name, and an owned export directory, then
prepares the running guest over PowerShell Direct, so create needs the guest
password (`CRABBOX_HYPERV_GUEST_PASSWORD` or `hyperv.guestPassword`):

- It sets the guest's boot status policy to `IgnoreAllFailures` and turns
  automatic recovery off, the settings Azure's
  [VHD preparation](https://learn.microsoft.com/azure/virtual-machines/windows/prepare-for-upload-vhd-image)
  uses for unattended VMs. A restored checkpoint boots as if Windows had shut
  down unexpectedly, and Windows starts its recovery environment after two such
  shutdowns within two minutes of boot completion. On the test host, a guest
  checkpointed twice within two minutes of booting from a restore stopped at
  the interactive Automatic Repair screen.
- It flushes the registry hives. A production checkpoint quiesces the guest's
  file system, but on the test host a SYSTEM-hive change made just before the
  checkpoint, such as a machine `PATH` update, could be missing after restore.

It then
creates the checkpoint on the source VM and exports it with
`Export-VMSnapshot` into `hyperv\` inside the checkpoint's local record
directory (see [checkpoint](../commands/checkpoint.md)). The export is a full
copy of the VM's disks, so the volume holding Crabbox state needs free space
for it. If a step fails after the VM changed, Crabbox removes the new
checkpoint and its partial export, but the command still fails and keeps the
record as pending. A pending record blocks new checkpoints of that source and
cannot be restored or forked; `crabbox checkpoint delete <id>` repeats the
cleanup idempotently and discards it, which also reconciles a create that was
interrupted.

**Restore** applies the checkpoint to the original source VM in place. It
requires the same lease, its exact local claim, and the same Hyper-V VM ID,
and refuses any other lease. `Restore-VMSnapshot` leaves the VM off, because
a production checkpoint holds no memory, so Crabbox then starts it, waits for
DHCP and SSH, and refreshes the claim's endpoint. Each Hyper-V command and each
bounded SSH readiness probe runs under the exact claim, so a reclaim or
revocation stops restore before its next step. The source keeps its hostname
and SSH identity. A restore that fails before reaching Hyper-V puts the
previous claim back.

**Fork** imports the export as a new lease with `Import-VM -Copy
-GenerateNewId` and a dynamic MAC address, keeping the network adapter
disconnected until the copy has a new identity. Over PowerShell Direct, Crabbox
renames the guest to `cbx-<lease-id suffix>` and restarts it. It then writes a
new `MachineGuid` and, if one exists, a new VNC password, flushing both to
disk, regenerates the SSH host keys, and installs the new lease key before
connecting the network. Those writes come after the restart because Hyper-V's
`Restart-VM` is a hard reset that would discard writes still in the guest's
cache.
The new lease's claim is recorded before the import, and each of these steps,
plus each PowerShell Direct and SSH readiness attempt, runs under it; the
backoff between attempts does not. A disconnected network does not isolate the
guest from PowerShell Direct, so the claim, not the network, gates every guest
logon. If the claim is reassigned, fork stops and leaves the imported VM to its
new owner; if the claim is revoked, fork stops and removes the import.
Fork records exactly which disks `Import-VM` copied, including the differencing
parents it copies with each attached disk, so release and rollback delete only
those, never the template a parent chain may lead to outside the fork's own
directory.

**Release and delete.** Releasing the source removes its VM and the Hyper-V
checkpoints stored with it, so restore is no longer possible; the export stays,
and fork still works. `checkpoint delete` removes the checkpoint from the
source VM if it still exists, then the export.

## Pause and resume

`crabbox pause --provider hyperv <lease>` uses Hyper-V saved state so the VM
releases host CPU and memory while preserving guest state. A running VM is
saved with `Save-VM`; a Hyper-V `Paused` VM is also converted to saved state
because Hyper-V pause alone retains the VM's assigned memory. Pausing an
already saved lease is a no-op.

`crabbox resume --provider hyperv <lease>` starts a saved VM with `Start-VM`.
For a VM left in Hyper-V's native `Paused` state, Crabbox uses `Resume-VM`.
After either transition, Crabbox waits for DHCP and SSH readiness, then
atomically refreshes the local lease claim with the current IP address. Pause
and resume require an exact local claim for the VM; stopped or missing VMs are
reported as errors.

Resuming an already running VM skips the state transition but still checks
readiness and refreshes the endpoint. `pause --json` and `resume --json` return
the standard status receipt, with `state` set to `paused` or `ready` after a
successful transition and readback. `labels.hyperv_state` retains Hyper-V's
native state (`saved`, `paused`, or `running`).

Lease VMs are created with `AutomaticStopAction TurnOff`. Under Hyper-V's
default, `Save`, each running VM keeps a runtime-state file on the VM drive as
large as its currently assigned memory (all of `--hyperv-memory` while the guest
boots) so that a host shutdown can save it; with `TurnOff` that file stays
empty. A host shutdown or reboot therefore powers running leases off instead of
saving their memory, and `crabbox resume` rejects a powered-off VM (exit 4);
release it with `crabbox stop`. Use `crabbox pause` before planned host
maintenance when guest memory must survive. Leases created by an older Crabbox
keep the stop action they were created with.

Set `CRABBOX_HYPERV_GUEST_PASSWORD` or `hyperv.guestPassword` in trusted user
config to match the administrator password in your VHDX template. The provider
requires an explicit value and disables SSH password authentication after key
installation.

## Lifecycle

1. **Acquire**: Creates a per-lease differencing root disk and Generation 2 VM,
   then follows the Windows PowerShell Direct bootstrap described above. Credential escrow
   failure aborts acquisition and follows the normal `keep=true` preserve or
   default VM/differencing-disk cleanup policy.
2. **Resolve**: Finds a VM by lease ID, slug, or instance name and reports live
   Hyper-V state. Reuse requires a live VM and an exact local claim; a recovered
   legacy VM must be adopted with explicit `--reclaim`.
   Status and controller observations never adopt legacy claims or rewrite
   local claim/key state; inactive or incomplete leases remain metadata-only.
   Plain status also remains metadata-only for legacy claims; endpoint access and
   heartbeat require an exactly bound claim or explicit reclaim through reuse.
   `status --wait` can separately renew an acquired lease through guarded
   heartbeat; plain status does not renew it.
3. **List**: Includes Hyper-V VMs referenced by local provider claims plus
   unclaimed `crabbox-` prefixed candidates. A name prefix is inventory evidence,
   not ownership proof.
4. **Release**: Requires an exact local claim, performs guarded remote cleanup,
   stops/removes the VM, and deletes VM-owned root and internal checkpoint
   storage. Exported checkpoint artifacts survive release.
5. **Cleanup**: Deletes only exact-claimed VMs whose state or expiry makes them
   eligible, preserves `keep=true` and restore-reserved VMs, and prunes missing
   local claims only after the provisioning grace period.

Heartbeats require an exact instance-scoped claim for a completed acquisition.
They atomically persist the touch timestamp and an explicit `--idle-timeout`
override; omitting the flag preserves the recorded timeout, even when current
configuration differs. Fresh status reads retain that policy and the original
lease TTL cap. A stale snapshot or incomplete acquisition is not renewed.
Ownership remains bound to the recorded VM name and instance scope. Existing checkpoint forks retain their checkpoint-specific identity and storage
safeguards.

The fixed operation budgets are:

| Operation | Budget |
| --- | --- |
| Acquisition, including bootstrap and SSH readiness | 25 minutes overall |
| Release or cleanup | 2 minutes overall |
| Ordinary host PowerShell command, including `Save-VM` and `Resume-VM` | 45 seconds |
| `Start-VM` | 5 minutes, then up to 45 seconds to reconcile a reported failure |
| Initial authenticated PowerShell Direct readiness | 10 minutes overall, 45 seconds per probe |
| Guest PowerShell Direct invocation | 10 minutes per attempt, at most 5 attempts within acquisition's overall budget |
| `--desktop` guest setup, including its expected reboot and at most two auto-logon reboot retries | Within acquisition's overall budget; each auto-logon session check waits 30 seconds, or 1 minute after a retry reboot |
| `--desktop` readiness after SSH | Loopback VNC 5 minutes, then an active Explorer session 5 minutes, then stable SSH 45 seconds |

After starting or resuming a guest, DHCP and SSH readiness use the shared
bootstrap wait budget: 20 minutes, or 45 minutes with desktop/browser enabled.
Each SSH probe is limited to 10 seconds or the remaining wait budget. Host
address queries retain their 45-second command limit; successful SSH readiness
is followed by a five-second address-stability check. Caller cancellation and
earlier enclosing deadlines still apply.

Cancellation before key creation does not manufacture a retained
lease. An ambiguous creation retains ownership and reports the blocked cleanup
instead of detaching a replacement VM's disk.

## Notes

- All VMs are named with a `crabbox-` prefix, but the prefix is not ownership
  proof. Cleanup and release require an exact local claim bound to the VM name;
  recovered VMs must first be adopted through an explicit `--reclaim` reuse.
- The selected SSH account must be a local account name containing only letters,
  digits, `.`, `_`, or `-`. Domain/UPN names and SSH pattern characters are
  rejected so `AllowUsers` cannot broaden access.
- Durable native-Windows GitHub Actions runner startup depends on the protected
  credential escrow created during a fresh acquisition. Retained Windows leases
  acquired by older Crabbox builds are not backfilled during resolve or
  hydration; release and recreate them before using `--github-runner`.
- Lease disks and VM configuration live in the lease's recorded storage; see
  [Lease storage](#lease-storage). Only deterministically named provider-owned
  root and checkpoint disks are cleaned up; unrelated attached disks are
  preserved.
- The Windows ready check verifies `git`, `tar`, Node/npm, and the work root.
- There is no `tart exec` or `prlctl exec` equivalent for Hyper-V; all guest
  interaction after bootstrap happens over SSH.

## Examples

```powershell
crabbox warmup --provider hyperv --target windows `
  --hyperv-image C:\Images\win-server.vhdx
crabbox run --provider hyperv --target windows -- powershell -Command "Get-Process"
```

```sh
crabbox ssh --provider hyperv
crabbox stop --provider hyperv --id blue-lobster
crabbox cleanup --provider hyperv
```

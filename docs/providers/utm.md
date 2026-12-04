# UTM

**Experimental.** Managed local guests on Apple Silicon, with lease-bound native
checkpoints. Validate the full guest lifecycle on your UTM installation before
relying on it; automated tests use fakes and do not boot UTM guests.

UTM runs a disposable clone of a prepared, stopped Linux ARM64 QEMU VM on the
local Mac. Fresh macOS acquisition is deferred. Crabbox owns the Linux clone
and reuses the normal SSH sync, command,
results, retention and release paths. The source template stays outside the
lease's destructive operations.

## Requirements

- A local Apple Silicon macOS host with UTM and its bundled `utmctl`. UTM's published scripting
  interface must be accessible from the process running Crabbox. macOS may ask
  for Automation permission to control UTM. Remote UTM hosts are unsupported.
- Configure `utm.storageRoot` to the existing local directory where UTM creates
  cloned `.utm` bundles. Crabbox locates only the exact recorded clone UUID there;
  it does not infer a bundle from its display name or edit UTM registry files.
- A stopped **QEMU Linux ARM64 (`aarch64`)** template registered in UTM. Select
  it by UUID from `utmctl list`, not its display name.
- Exactly one **emulated** network adapter with DHCP enabled in the guest. Extra
  QEMU arguments are rejected because they can override network isolation.
- A prepared guest SSH service listening on port 22, an authorized private key,
  and a user who can write the configured work root. The guest needs `bash`,
  `rsync`, `tar`, `uname` and Linux `/sys/class/net/*/address`.

Lifecycle uses UTM's published AppleScript commands from `osascript`. The bundled
CLI can have a separate macOS Automation authorization status; a working
`utmctl version` is not a lifecycle prerequisite.

A guest agent is not required. QEMU guest-agent IP addresses inside emulated
networking are not host-routable, so Crabbox allocates an explicit loopback port
forward. The prepared-template path supports QEMU Linux ARM64 only. Existing pinned-key macOS leases retain their shared networking. Bridged networking,
x86 guests, native Windows and desktop/browser/code capabilities are unsupported.
Native checkpoints use the stopped-state contract below.

## Configuration

```yaml
provider: utm
target: linux
architecture: arm64
utm:
  appPath: /Applications/UTM.app
  storageRoot: /path/to/utm-bundles
  template: 11111111-1111-4111-8111-111111111111
  user: crabbox
  sshKey: ~/.ssh/prepared-vm
  workRoot: /tmp/crabbox
  startupTimeout: 5m
```

The UUID above is a placeholder. Prepare and shut down your template before
selecting its actual UUID. `utm.sshKey` may fall back to the shared `sshKey`
configuration. The template acquisition path does not install keys, change user preferences,
install guest software, or mutate the template. Credentials are reused from the
prepared template, so restrict access to its private key and guest services.

`storageRoot` is required for acquisition and must point to UTM's actual clone
store, which can differ from the location of an imported template. Choose the
existing directory used by your UTM installation; do not create a separate empty
store. The provider needs local read/write access to owned clone bundles.

Put host and image settings (`appPath`, `storageRoot`, `template`,
`user`, and `sshKey`) in your trusted user configuration, environment, or explicit
flags. Repository configuration cannot replace them. Repository configuration
may select acquisition mode, work root, and timeouts.

All fields have corresponding `--utm-*` flags (`appPath` uses `--utm-app`) and
`CRABBOX_UTM_*` environment variables. Inspect the exact bindings with:

```bash
crabbox providers describe utm --json
crabbox config show --provider utm
crabbox doctor --provider utm
crabbox run --provider utm --keep -- sh -c 'git diff; mkdir -p artifacts; uname -a > artifacts/guest.txt'
crabbox exec --check --provider utm
crabbox exec --provider utm --id LEASE_ID -- uname -a </dev/null
crabbox ssh --provider utm LEASE_ID
crabbox stop --provider utm LEASE_ID
```

Normal `crabbox run` syncs the local checkout, including local edits, and uses the
configured results patterns to retrieve artifacts. `--keep` retains the clone
for subsequent commands using its lease ID or slug. `exec` requires the repository that owns the exact completed lease claim and
holds core's shared claim fence through private SSH execution and cleanup.
Release and checkpoint writers wait for that fence; incomplete, mismatched or
checkpoint-held leases fail before execution. Provider-owned idle activity uses
a separate local sidecar, so concurrent commands never need an exclusive claim
write and do not extend the original maximum lease lifetime. `ssh`, `connect`
and `run --shell` retain their existing SSH resolution/run paths.

Display-name changes in UTM
do not change the recorded UUID or SSH port.

## Identity and recovery

Before cloning, Crabbox durably records an allocation journal beneath its state
directory's `utm/` directory. The record binds a random owned name, source UUID,
pre-clone inventory, lease ID, unique locally administered MAC and loopback port.
The clone command does not return a new UUID. Crabbox therefore requires exactly
one newly created VM with the allocated name, records its UUID before boot, and
uses only that UUID for subsequent operations. An ambiguous or absent discovery
retains the journal and reports its lease ID.

UTM 5.0.8 rejects nested port-forward records through its configuration update
Apple event. Crabbox uses the documented external-bundle editing and `reload
configuration` contract for this step. It requires the exact clone to remain
stopped, locates one regular `.utm` bundle by its on-disk UUID, verifies its
name/backend/architecture against live inventory, and records the bundle path.
It edits a private temporary copy with macOS `plutil`, preserves unrelated plist
values, checks that the original and live configuration did not change, atomically
replaces `config.plist`, and reloads through UTM. Symlink bundles/configs, duplicate
UUIDs, stale identity or concurrent configuration changes are rejected. Neither
Python nor an additional plist library is required.

Crabbox replaces the clone's NIC MAC and all its port forwards with one
`127.0.0.1:PORT -> guest:22` TCP forward. It reads this configuration back before
boot. Cross-process lifecycle locking and the recorded ports/MACs prevent
Crabbox allocations from sharing identities. Another local program can still
claim a released port before UTM starts; authenticated readiness also checks the
new clone MAC over SSH, so a different guest fails acquisition. A running status
or reachable port alone is insufficient.

A failed or interrupted acquisition leaves its journal visible in `crabbox list
--provider utm`. Release the exact lease with `crabbox stop --provider utm
LEASE_ID`; `crabbox cleanup --provider utm` also retries incomplete allocations
that were not retained with `--keep`, and ordinary expired-lease cleanup.
Pending discovery is reconciled against the recorded inventory before any delete
is allowed. If that identity remains ambiguous, cleanup refuses and keeps the
journal; inspect UTM's inventory before retrying. Do not delete ownership state
manually while a clone might still exist.

Release validates the recorded UUID and configured ownership/network marker,
force-stops only the owned clone, requests deletion, and refreshes inventory to
confirm absence before removing local ownership. Failed stop, deletion or
readback remains visible and retryable. The source and unrelated VMs are never
selected for deletion by name. Local lifecycle expiry needs a running Crabbox
cleanup invocation; UTM does not enforce a remote destruction deadline.

Doctor checks the CLI executable with `--help`, application inventory and stopped-template
configuration, plus access to the configured clone storage directory. It creates
or starts no VM. Guest OS, architecture, authentication,
tools and intended clone identity are verified only after acquisition.


## Deferred macOS acquisition and existing leases

Fresh macOS acquisition is unsupported. `utm.acquisition: ipsw` is retained only
to select existing macOS leases; `run` without an existing lease and `doctor`
fail before VM, compiler, network, or credential operations. The former IPSW and
installation-timeout settings and flags have been removed.

The follow-up is [verified macOS acquisition](https://github.com/openclaw/crabbox/issues/2891).
It requires an operator-verified SSH host key or a trusted guest channel to
establish that key before authentication. A mismatched key must be rejected
before authentication, with a test proving an impersonating peer receives no
password. A local VM network and guest MAC checks do not establish that trust.
This provider contains no fresh-install or password-bootstrap path.

Existing version-2 macOS journals can still be listed and released. Completed
leases with their recorded host key and generated private key retain exec,
SSH, and stopped native checkpoint/restore support. Connections pin the recorded
host key, use key-only SSH, and fail if that key is absent or changes. No new key
is learned from the network and no account setup is replayed. Guest address
discovery remains bounded by the shared startup deadline. The provider also
checks the recorded VM UUID, ownership marker, bundle, NIC, and guest OS identity.

Incomplete journals remain available for exact-lease `stop` or cleanup; they
cannot be resumed into a fresh install. Confirmed release deletes only the owned
VM and its derived key files. Source images and unrelated VMs remain outside
cleanup authority. Do not fabricate journals to import a macOS VM.

## Native checkpoints

UTM 5.0.8 or later can save and restore native state of an owned retained lease.
Capture and restore require the exact VM to be **stopped**. Shut down the guest
gracefully through its SSH session or UTM's guest shutdown request, wait for UTM
to report stopped, then retry. Crabbox does not force-stop a running guest to
capture it. A disk-only snapshot is never loaded into a running QEMU VM.

Capture retains the exact repository claim admitted by the checkpoint request
and holds its claim fence through native snapshot submission and readback.
Reclaiming the lease or advancing that claim before capture causes the pending
request to fail before creating a snapshot; resolve ownership again before
retrying. Missing admitted claim authority also prevents capture.

```sh
crabbox checkpoint create --provider utm --id LEASE_ID --mode native --json
crabbox checkpoint inspect CHECKPOINT_ID --verify --json
crabbox checkpoint restore CHECKPOINT_ID --provider utm --id LEASE_ID
crabbox checkpoint delete CHECKPOINT_ID
```

Restore replaces the original lease's native state, then explicitly starts or
resumes that VM and reconnects through its verified SSH transport. It does not
clone the template, reinstall credentials, or sync the current source checkout.
The guest MAC and platform/tool readiness checks still apply. Save a guest marker
before capture and check it afterward when validating a workload rollback.

These snapshots are **lease-bound**: their data lives inside the owned `.utm`
bundle. Releasing or cleaning up the lease deletes its native snapshots too.
Keep the lease until its checkpoints are no longer needed. `--retire-source` is
refused because deletion would destroy the captured state. Checkpoint fork,
cross-host migration and portable backups are unsupported.

Snapshot names include the lease ID and a fresh random token. Capture refuses
a returned UUID that existed before the request. The provider records the exact
public snapshot UUID, VM UUID, backend, storage scope, capture state and whether
UTM included running state. A stopped suspended
VM may include running state; the provider records UTM's actual result rather
than assuming that every stopped snapshot is disk-only. QEMU stopped snapshots
require qcow2 images. Eligible writable internal disks and applicable firmware
files are included. External, read-only and non-disk drives are listed as
excluded in the receipt; host shares remain outside the snapshot. This is not
a backup of those resources. A VM with no eligible disk is refused.

Inspection with `--verify` requires the guest stopped to check every participating
image through UTM. Missing or incomplete data, changed disk membership, a changed
backend, an overwritten snapshot or changed ownership prevents restoration.
Only the recorded snapshot UUID can be deleted; failed deletion retains its
receipt for retry. Capture persists a pending receipt before submission and
keeps a returned snapshot UUID through cancellation or failed readback. A pending
receipt is not a verified checkpoint and cannot be restored. If no UUID was
returned or recovered, retain the receipt and inspect UTM before reconciling it;
Crabbox does not delete a snapshot by its display name.

Apple snapshot operations require macOS 27 or later and an underlying managed
Apple lease supported by the provider. Apple capture/restore remain stopped-only;
fresh Apple acquisition is deferred as described above. Disposable
execution and unavailable native image tooling are refused by UTM's snapshot
service before capture.


## UTM release limitations

The control path checks scripting errors and reads back the operation's state.
It does not treat `utmctl` exit status alone as success: the existing
[UTM CLI error-status report](https://github.com/utmapp/UTM/issues/7933) includes
5.0.8 evidence. CLI availability checks do not establish application control or
guest readiness.

Execution uses authenticated SSH. It does not depend on `utmctl attach`, whose
[interactive-help mismatch](https://github.com/utmapp/UTM/issues/7987) remains a
separate upstream console issue. Retained access and restore share one startup deadline across address discovery
and SSH readiness. Starts and stops have bounded deadlines; failed
readiness or unconfirmed shutdown retains recovery information and never permits
unconfirmed deletion. The supplied
[graphical QEMU starting-state incident](https://github.com/utmapp/UTM/issues/7988)
was not reproduced by this provider's acceptance tests. A successful non-graphics
baseline establishes neither its cause nor a graphical workaround. Crabbox does
not restart the shared UTM app to recover a lease.

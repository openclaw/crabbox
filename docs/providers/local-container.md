# Local Container Provider

Read this when you:

- choose `provider: local-container` (aliases `docker`, `container`, `local-docker`);
- run Crabbox against Docker Desktop, OrbStack, Colima, Lima, or another
  Docker-compatible local runtime;
- change `internal/providers/localcontainer`.

Local Container is an SSH-lease provider that runs leases as Linux containers on
the local machine. Crabbox starts a labeled container through the configured
Docker-compatible CLI, publishes the container's SSH port on loopback by default, syncs the
current checkout into the container over SSH, runs the command with the normal
SSH executor, and removes the container on `stop`. Everything stays on the
machine running the CLI — there is no coordinator involvement.

## When to use it

Reach for Local Container when you want:

- a zero-cloud Linux smoke path;
- to reuse an already-warm local Docker-compatible runtime;
- a local visible desktop, browser, screenshot, or input smoke before spending
  cloud capacity;
- the same Crabbox sync, logs, artifacts, scripts, and `ssh` workflow you use
  remotely, but locally.

Use a remote provider — [AWS](aws.md), [Azure](azure.md), [Google Cloud](gcp.md),
[Hetzner](hetzner.md), [Proxmox](proxmox.md), or [static SSH](ssh.md) — when you
need stronger host separation, larger capacity, cross-OS coverage,
coordinator-backed portal desktops, shared team infrastructure, or
provider-owned cleanup.

## Quick start

```sh
docker info
crabbox run --provider local-container -- pnpm test

crabbox warmup --provider docker --slug local-smoke
crabbox run --provider docker --id local-smoke -- pnpm test:changed
crabbox ssh --provider docker --id local-smoke
crabbox stop --provider docker local-smoke
```

Retained run-session handle:

```sh
crabbox run --provider local-container --keep --no-sync \
  --lease-output session.json -- true
jq . session.json
# Run the exact cleanupCommand from session.json when finished.
```

`--lease-output` also works with a reused `--id` lease when its final stop
policy cannot release the lease (the default or `--stop-after never`). Fresh
runs require `--keep`. Crabbox rejects conflicting stop policies before it
creates or resolves a container, records the handle after the exact local claim,
and leaves it in place if later sync or command execution fails.

Cache volume smoke:

```sh
crabbox run --provider local-container \
  --cache-volume pnpm-store=my-app-linux-pnpm:/var/cache/crabbox/pnpm \
  -- pnpm test
```

Desktop and browser smoke:

```sh
crabbox warmup --provider docker --desktop --browser --slug local-ui
crabbox desktop doctor --provider docker --id local-ui
crabbox screenshot --provider docker --id local-ui --output desktop.png
crabbox desktop click --provider docker --id local-ui --x 120 --y 120
crabbox webvnc --provider docker --id local-ui
```

The provider talks only to a Docker-compatible CLI and daemon; it does not use
Docker Desktop-specific APIs. Crabbox detects an installed `docker` or `podman`
CLI and uses that runtime. Set `localContainer.runtime` when you need a specific
CLI.

Runtime discovery rejects empty Docker context, endpoint, or daemon identities
and empty Podman identities, even when the runtime command exits successfully.
If the command supplies stderr, Crabbox includes its bounded diagnostic in the
error so daemon startup failures are not hidden behind an empty-identity message.
These failures stop acquisition before a lease or container is created.

### Initial image evidence

Docker and Podman runs record the configured creation reference separately from
the actual container's full runtime image ID. The optional `imageEvidence`
object appears in timing JSON and retained `inspect --json` output; the context
block, emitted Markdown proof, and opt-in local history expose the same snapshot.
Saved timing, proof, and local-history records remain readable after cleanup.
`machineType` and `serverType` keep their existing display-image meanings.

`configuredReference` is the creation reference, not a later invocation's image
override. `runtimeImageId` is the runtime-reported container image ID, or an empty
string when unavailable. `repositoryDigests` is a sorted, deduplicated array of
repository digest references reported by local image inspection using that ID.
It is never inferred from a tag, a bare digest, or a registry lookup. A pinned
input digest and the runtime image ID may identify different image objects.

`repositoryDigestStatus` is `available` for a nonempty reported list,
`unavailable` for a successful empty or null list, and `unknown` when observation
fails or the image ID is absent. Empty lists serialize as `[]`. An optional
metadata query is bounded to two seconds; failure warns without changing the
workload or cleanup result. Caller cancellation still cancels the operation.
Locally built or tagged images can have repository digests: only observed
metadata determines availability.

The first validated container inspection is captured into the existing pending
claim publication before SSH bootstrap completes. During the brief initial
pending phase before that durable observation, inspection omits `imageEvidence`
rather than returning a temporary live digest list. Once published, inspection
and the completed run retain that same snapshot throughout bootstrap, even if
the runtime's repository-digest list changes in the meantime.

Retained claims keep the snapshot bound to the container and image IDs. Reuse
preserves it; readiness and cleanup do not perform extra image queries. Older
claims can be observed when resolved for use. Other providers and old saved run
records without an observation omit the whole object. This is unsigned evidence
of the initial image, not an attestation of the container's writable filesystem;
signed receipts and checkpoint identities are unchanged. Image selection,
pull policy, architecture, and lifecycle behavior are unchanged.

### Fixed-ID replay

```sh
crabbox warmup --provider local-container \
  --lease-id cbx_abcdef123456 --slug my-app-operation
```

A fixed lease ID makes warmup replay-safe across process restarts. Crabbox
persists the runtime identity and normalized container-create intent before
starting the container, then reuses an existing container only when its lease,
slug, runtime scope, and intent fingerprint match. Changing the image or other
container-shaping configuration returns `lease_id_conflict` instead of silently
reusing the lease. An unresolved create attempt or a missing previously
acquired container also fails closed without starting a second container.
If the exact container exits, stops, or becomes dead before SSH is ready,
fixed-ID warmup fails promptly while retaining its original fixed claim and
recovery metadata when kept.

Stopping a fixed lease preserves a terminal local tombstone, so the same
operation ID cannot create another container after release. Use a new fixed
lease ID for each later operation.

## Configuration

```yaml
provider: local-container
localContainer:
  runtime: docker          # Docker-compatible CLI to invoke; detects docker/podman by default
  # image: debian:bookworm # optional trusted custom-image override
  user: crabbox            # SSH user created inside the container
  workRoot: /work/crabbox  # remote Crabbox work root
  cpus: 0                  # CPU limit; 0 leaves the runtime default
  memory: ""               # memory limit, e.g. 8g
  network: bridge          # container network
  sshTransport: published  # published port, or internal on a colocated Linux Docker host
  dockerSocket: false      # mount the host Docker-compatible socket into the lease
  noHostname: false        # omit the explicit container hostname when true
  ociRuntime: ""           # engine runtime for run --runtime, e.g. io.containerd.kata.v2
```

Defaults applied when unset: `runtime=docker`, a reviewed Ubuntu OCI index
selected by `--os` (default `ubuntu:26.04`), `user=crabbox`, `network=bridge`,
`workRoot=/work/crabbox`, SSH port `2222`. The image reference includes an
immutable SHA-256 digest; Docker/Podman select the native platform from that
fixed index and validate its content before starting bootstrap. An unavailable
or mismatched digest fails rather than falling back to a floating tag. The
exact reference appears in provisioning output and the lease's image label.

Explicit image overrides remain trusted operator configuration, including
floating tags. Updating the OS catalog affects new leases, not retained
containers; a fixed-ID operation may report an intent conflict after a default
rotation. See [default-image rotation](../operations.md#default-container-image-pins).
When `runtime` is unset or left at `docker`, Crabbox detects an installed
container CLI. If both `docker` and `podman` are available, `docker` is selected
unless `runtime` is set explicitly.

An explicit `--arch amd64|arm64` is a native-architecture assertion against the
selected Docker daemon or Podman service, including a named remote context or
connection. Crabbox normalizes `x86_64` to `amd64` and `aarch64` to `arm64`,
continues only when the daemon matches, and reports the normalized architecture
in `--preflight` output. A mismatch or unrecognized daemon response fails before
container creation. Crabbox never adds `--platform` or opts into emulation for
this assertion. When `--arch` is omitted, the runtime keeps its existing native
behavior without an added architecture guarantee or probe.
`config show` describes this omitted-architecture state as `arch=native`
(JSON: `"architecture":"native"`), rather than presenting the compiled AMD64
compatibility default as an effective runtime architecture. Explicit selections
remain `amd64` or `arm64`; `native` is output-only.

### Memory-failure evidence

For every user command, Local Container reads the container cgroup OOM-kill
counter immediately before execution. After a nonzero exit or SSH transport
failure, it reads the counter again. Only a positive increment for that command
is reported as `resource_exhaustion=memory`; an OOM from an earlier command on a
reused lease does not classify a later ordinary failure. Docker/Podman cgroup
paths and counter parsing remain inside this provider.

If the post-command counter cannot be read, a newly observed runtime
`OOMKilled` transition can also establish OOM; a prior `OOMKilled=true`, reset
counter, or exit 137 alone cannot. Evidence read failures are warnings and
preserve the original exit and ordinary failure classification.

After positive OOM evidence, the adapter optionally observes capacity through
the same captured runtime/context/connection, with a 500ms aggregate budget
(including bounded command-output draining), no retries, and bounded output.
Probe failure never discards positive OOM evidence. Actual inspected container
settings from **before the command** take precedence over invocation config;
reusing `--id` does not apply a new `--local-container-memory` value. Legacy
claims do not reconstruct the originally requested memory string.

The digest, timing JSON `failureEvidence`, and local failure bundle keep these
separate facts: container memory limit, combined memory-and-swap setting, and
runtime total RAM when the captured runtime identity can still be verified.
Limits are `finite`, `unlimited`, or `unknown`; a zero memory-and-swap setting is
`default`, not a claim about available swap. Missing, malformed, overflowing,
unverifiable, or timed-out observations remain unknown. There is no synthesized
effective limit: total RAM is neither free memory nor necessarily the complete
bound. Parent cgroups, rootless constraints, VM capacity, and swap availability
can matter; Crabbox does not walk host cgroup ancestors or add privileged probes.
The container's mounted Docker socket is not used to observe its runtime.

Below observed RAM, advice to recreate with a larger limit is conditional on
the limit being binding and actual headroom. At or above observed RAM, raising
the flag does not add RAM; inspect runtime/VM, parent, and swap constraints.
Unknown evidence advises reducing demand and checking active limits, not
blindly raising a flag. No automatic resizing, refusal, or retry is introduced.

`inspect` and non-wait `status --json` expose fresh facts in returned labels
under `diagnostic.memory.*`, with `settings_phase=current`. These are output
only, not stored claim/container labels or lifecycle authority. They do not
reconstruct an old OOM. Failure snapshots survive one-shot deletion; fresh
inspection requires a retained container. Ordinary resolution, heartbeat,
checkpoint, release, and `status --wait` do not request capacity diagnostics.

Provider flags:

```text
--local-container-runtime <path-or-name>
--local-container-image <image>
--local-container-user <user>
--local-container-work-root <path>
--local-container-cpus <n>
--local-container-memory <size>
--local-container-network <network>
--local-container-ssh-transport <published|internal>
--local-container-docker-socket
--local-container-oci-runtime <name>
--local-container-volume host:container[:ro]   (repeatable)
```

`--local-container-volume` bind-mounts a host directory into the container.
Repeatable for multiple mounts. Passes through to Docker `-v`. Read-only
mounts use the `:ro` suffix. Container targets must not overlap Crabbox-managed
work, SSH, cache, or desktop configuration paths because bootstrap changes
ownership under those paths. System paths such as `/etc`, `/usr`, `/var`,
`/home`, and `/tmp` are also rejected; use an application mount point such as
`/mnt/my-app` or `/cache`.

`--local-container-docker-socket` installs Docker's CLI when the image does not
already provide it. On Debian and Ubuntu, Crabbox accepts Docker's APT
repository only after its primary signing fingerprint matches the reviewed
pin; failed verification preserves existing trust files and falls back to the
distro `docker.io` package.

**Host access:** This flag is CLI-only. Crabbox does not load bind mounts from
repo-local `.crabbox.yaml`; operators must name each host path explicitly on
the command line.

Environment overrides:

```text
CRABBOX_LOCAL_CONTAINER_RUNTIME
CRABBOX_LOCAL_CONTAINER_IMAGE
CRABBOX_LOCAL_CONTAINER_USER
CRABBOX_LOCAL_CONTAINER_WORK_ROOT
CRABBOX_LOCAL_CONTAINER_CPUS
CRABBOX_LOCAL_CONTAINER_MEMORY
CRABBOX_LOCAL_CONTAINER_NETWORK
CRABBOX_LOCAL_CONTAINER_SSH_TRANSPORT
CRABBOX_LOCAL_CONTAINER_DOCKER_SOCKET
CRABBOX_LOCAL_CONTAINER_NO_HOSTNAME
CRABBOX_LOCAL_CONTAINER_OCI_RUNTIME
```

File strings only replace earlier values when nonempty, and file CPU values
apply only when positive. Environment CPU parsing preserves the earlier value
on malformed input; an explicit environment zero still applies. The two boolean
settings distinguish omission/null from explicit `false`, so false can override
an earlier true value. Source overlays keep string text unchanged; later
provider defaults and runtime normalization remain separate.

Explicit runtime, image and work-root input remains explicit even when it equals
the existing value. The raw initial work root is empty; the effective
`/work/crabbox` default is applied later. `noHostname` has no provider CLI flag,
and volumes and checkpoint metadata are not file/environment settings.

Set `localContainer.noHostname: true` or
`CRABBOX_LOCAL_CONTAINER_NO_HOSTNAME=1` when the runtime rejects an explicit
hostname, such as when it shares the host UTS namespace. By default Crabbox
passes `--hostname` with the container name; this opt-in only omits that argument.
It does not change the runtime's namespace, network, or capability settings.
The configured runtime must still support the selected SSH transport.
Changing this setting for a fixed lease ID returns `lease_id_conflict`; omitted
or `false` preserves the existing fixed-lease fingerprint.

### Internal-network SSH

On a colocated Linux Docker host, `sshTransport: internal` connects directly to
the container's IPv4 address and publishes no ports. This supports internal-only
bridges, where Docker does not establish a published-port mapping. The default
`published` transport and existing fixed-lease fingerprints remain unchanged.

Create an internal bridge and select an image that already contains the SSH
bootstrap dependencies; package downloads cannot use an external default route:

```sh
docker network create --internal private-runners
crabbox warmup --provider local-container \
  --local-container-image example.invalid/prepared-runner:stable \
  --local-container-network private-runners \
  --local-container-ssh-transport internal --keep
```

This opt-in requires Docker over a local Unix socket, one internal IPv4 bridge,
and its gateway interface in the controller's own network namespace. Remote
Docker daemons, Docker Desktop VM sockets, Podman and bridges with the `isolated`
gateway mode do not satisfy that contract. IPv6-only transport is not supported.
Use an image that is already present on the daemon or fetch it as the operator
before creating the lease.

The network's immutable ID is included in the fixed creation intent and stored
on the container. Creation uses that ID, not a mutable network name. Before an
SSH operation, Crabbox checks the current daemon, local bridge, sole network
attachment, exact container membership, endpoint ID and IPv4 address. Published
ports, an added network, or a replaced network are refused without falling back
to another transport. A refused connection does not prevent releasing the exact
owned lease through `stop`; the release path does not require working SSH.

An internal bridge controls routing, not all host access: containers can reach
services exposed on that bridge by its host and other members. Keep the Docker
socket and host credentials outside leases and admit the controller/VM boundary
separately, following the [security model](../security.md). The mode does not
turn a cooperative local container into a hostile-code security boundary.

### OCI runtime

Set `localContainer.ociRuntime`, `CRABBOX_LOCAL_CONTAINER_OCI_RUNTIME`, or
`--local-container-oci-runtime` to run leases under a different OCI runtime
than the engine default. Crabbox passes the value to the container engine as
`run --runtime=<value>` and records it in the lease's `oci_runtime` label and
`doctor` output; `config show` includes the value when set. Use a runtime name
registered in the Docker daemon's `runtimes`
configuration, such as `runsc` or `io.containerd.kata.v2`. Crabbox checks
`docker info --format '{{json .Runtimes}}'` on the selected daemon before
creation and during `doctor`; unknown names fail with registration guidance.
Even containerd shims discoverable on the daemon's `PATH` must be registered.
Names must match `[A-Za-z0-9][A-Za-z0-9_.-]*`: executable paths, whitespace,
shell fragments, and leading dashes are rejected before any engine call.
Empty keeps the engine default (normally `runc`), without a runtime argument,
runtime label, or additional availability probe. The setting currently
supports Docker only: Podman takes the runtime as its global
`podman --runtime=<value>` option rather than a `run` option, and Crabbox does
not pass that option yet, so it rejects this setting with Podman.

Use this for hardware-virtualized leases with
[Kata Containers](https://katacontainers.io/) or user-space kernel isolation
with [gVisor](https://gvisor.dev/). Crabbox does not install or configure the
runtime; the engine host must already support it. Kata needs a Linux host with
KVM, so it does not run under Docker Desktop on macOS or Windows. Kata cannot
pass a host Unix socket into its guest VM, so `dockerSocket` fails at container
creation under Kata. A stronger runtime narrows the shared-kernel exposure of a
lease; it does not change the [trust model](../security.md), and `dockerSocket`
still grants the lease control of the host engine where the runtime supports it.
Kata and gVisor improve isolation but are not substitutes for VM providers when
running hostile workloads or separating mutually untrusted tenants.

Changing `ociRuntime` for a fixed lease ID returns `lease_id_conflict`; empty
preserves the existing fixed-lease fingerprint.

Like other Local Container strings, precedence is flag, environment, repository
config, user config, then default. Empty file and environment values preserve
the previous value; an explicit `--local-container-oci-runtime=` clears it.

Host bind mounts must be passed explicitly with `--local-container-volume`.
Crabbox intentionally ignores `localContainer.volumes` from config files because
host paths are machine-specific and benefit from invocation-time review.

For runtimes that use Docker contexts or Docker-compatible API sockets, the
active socket is selected from `DOCKER_HOST` or the Docker context when socket
pass-through is enabled. Remote TCP contexts are not the intended path because
Crabbox connects to the published SSH port from the local machine. Architecture
assertions still describe the selected daemon, not the machine running the
Crabbox CLI.

### Socket pass-through

Set `localContainer.dockerSocket: true` or
`CRABBOX_LOCAL_CONTAINER_DOCKER_SOCKET=1` when commands inside the lease need to
run `docker`. Crabbox mounts the active local Unix Docker-compatible socket into
the container at `/var/run/docker.sock`, so in-lease `docker` commands run
against the host engine. This grants the lease the same effective authority as
the user controlling that engine; it is not a container isolation boundary.
Repository configuration is trusted project automation and can enable this
mode. For Podman, point `DOCKER_HOST` at the Podman socket,
for example `unix://$XDG_RUNTIME_DIR/podman/podman.sock`. Remote TCP hosts are
rejected in this mode. Basic Podman leases do not require socket pass-through.

When the socket is enabled and no work root is explicitly configured, Crabbox
uses a host-visible cache work root so nested Docker bind mounts can see the
synced checkout:

- On POSIX clients it mounts that root at the same absolute path inside the
  lease.
- On Windows npipe clients it mounts the host cache root at the Linux guest work
  root instead, because Windows paths are not valid Linux container work paths.

Socket mode syncs without preserving mtimes, so host-mounted local VM
filesystems (Docker Desktop, OrbStack, Colima, and similar) do not fail on
metadata updates.

## Lease behavior

Custom cache directories must be mounted into the Docker VM. If cache settings
change after creation, stop refuses to delete an existing bootstrap directory
outside the current trusted cache/temp roots and retains the claim and key.
Restore the original cache settings, or explicitly remove the verified residue,
then retry stop. Orphan cleanup also preserves claims with bootstrap residue.
Bootstrap paths from older releases under the current system temp root remain
supported.

If runtime removal fails after the container has disappeared, retry `stop` with
the original configuration. Crabbox can finish cleanup after an exact-ID absence
confirmation, including Podman's quoted-ID diagnostic. Connection, permission,
authentication, and ambiguous errors still retain the claim and local recovery
state; the original removal failure is not converted into success.

1. `warmup` or a fresh `run` creates a per-lease SSH key.
2. The provider writes its bootstrap script under the user's cache directory,
   normally shared with desktop Docker VMs, then runs
   `docker run -d` with Crabbox labels, loopback SSH port
   publishing, and the public-key auth environment the bootstrap script needs.
3. On Debian/Ubuntu-compatible images, the container installs
   `openssh-server`, `git`, `rsync`, `curl`, and `sudo` when they are missing,
   then restores the selected image's declared `PATH` before each managed SSH
   login profile. Profiles added after bootstrap can prepend to or intentionally
   replace that baseline; the profile selected during bootstrap keeps its final
   managed restore block.
4. With `--desktop`, the container installs and starts resize-capable TigerVNC, XFCE,
   xdotool, screenshot tools, ffmpeg, noVNC, and websockify — no systemd
   required.
5. With `--browser`, the container preserves a working Chrome, Chromium, Firefox
   ESR, or Firefox executable and writes `/var/lib/crabbox/browser.env`. When
   Ubuntu needs a browser, bootstrap installs native Firefox from Mozilla's
   signed APT repository, with a pinned signing-key fingerprint and a
   source-specific keyring; it excludes Ubuntu's Snap transition package.
   Other Debian-compatible images try their distro Chromium, Firefox ESR, and
   Firefox packages in order, advancing when the executable's version probe
   fails. If Mozilla trust or installation fails, select a prebuilt image with
   a working browser or a supported Debian image; bootstrap does not disable
   authentication or force a downgrade of an installed transition package.
6. As soon as the runtime returns an exact container ID, before the first
   inspect or readiness probe, Crabbox durably records a `state=provisioning`
   claim bound to that ID, the runtime context/endpoint/daemon identity, SSH
   key, bootstrap directory, and host-work-root ownership. Later inspect and
   endpoint discoveries are compare-and-swap claim transitions. The claim
   changes to `state=ready` only after the SSH readiness check succeeds.
7. When `--lease-output` is requested for a retained run, core writes the
   provider-neutral run-session handle after the exact claim is recorded and
   before sync. It includes the exact lease ID and cleanup command, but no SSH
   endpoint, key path, workdir, claim internals, or container metadata.
8. Crabbox syncs tracked and non-ignored files into
   `localContainer.workRoot`, then drives the command over the normal SSH
   executor.
9. `status`, `list`, and `stop` inspect or remove labeled containers.
10. `heartbeat` and `status --wait` hydrate the exact claim's recorded runtime
   route, verify its context, endpoint, daemon, and container ID, then
   compare-and-swap touched timestamps, expiry, and any explicit idle-timeout
   replacement into that same claim. Omitting `--idle-timeout` preserves the
   stored timeout even when current config differs.
11. `cleanup --provider docker` removes stopped containers and running
   non-`keep` containers whose local claim or lease labels are stale past the
   idle timeout plus a safety grace period.
12. If a local claim remains after its container was removed outside Crabbox,
   `crabbox stop --provider docker <lease-or-slug>` removes the stale claim and
   stored SSH key.

The cleanup sweep admits an old claim without a recorded scope only strictly
after its idle timeout plus twelve hours. It still verifies the captured runtime
identity and container absence, preserves claims from another scope, and retains
stored SSH keys when removing orphan claims. Legacy admission and ordinary
claimed-container cleanup share the same strict expiry rule.

Endpoint discovery has a 30-second budget covering runtime inspections and
100 ms waits between attempts. Earlier caller cancellation stops discovery;
terminal container observations still fail immediately. This budget is separate
from the subsequent SSH bootstrap readiness wait.

During SSH bootstrap readiness, each exact-container inspection has its own
30-second limit, including the initial check, periodic checks, and final check
after SSH succeeds or fails. Earlier caller cancellation still applies. These
inspection limits are separate from the SSH timeout, so initial and final
checks can add bounded time to the operation. A failed final diagnostic check
does not replace the original SSH error unless it observes a terminal or
replacement container.

When `warmup` or `run --keep` creates the container but SSH readiness is
canceled, fails, or times out, Crabbox keeps the exact pending claim, container,
key, and bootstrap directory. If that exact container exits, stops, or becomes
dead, acquisition and `status --wait` fail promptly instead of waiting out the
SSH timeout. `status` and inventory report the observed terminal runtime state
even when the retained ownership claim is still `provisioning` or previously
reached `ready`; checking terminal status never rewrites recovery metadata.

The failed command prints copyable, runtime-scoped `inspect` and `stop`
commands, plus `run --reclaim --sync-only` when recovery remains possible.
Terminal bootstrap failures also report the runtime state, the container process
exit code when available, and a best-effort excerpt of the last 100 bootstrap
log lines before cleanup. Log collection has its own two-second budget, even
after readiness times out or is canceled, and an 8 KiB limit per output stream;
unavailable or oversized logs do not prevent cleanup or replace the original
readiness failure. When the container is restartable
and its runtime route can be reproduced safely, Crabbox also prints an
exact-container `docker start` or `podman start` command; restart that container
before reclaiming it. A `dead` container cannot be restarted or reclaimed and
must be cleaned up. Running pending claims stay visible as `provisioning`, while
a disappeared container is reported as `missing` with its provisioning label
intact. `stop` accepts the exact pending claim without requiring a successful
intervening run and fences the container deletion against concurrent claim
changes. The provider cleanup sweep leaves a missing keep-enabled pending claim
for explicit recovery or `stop` instead of discarding its ownership evidence; a
missing non-keep pending claim is fenced and removed with its key and bootstrap
state. Fresh one-shot runs and `warmup --keep=false` still remove the container,
key, bootstrap directory, and active claim when readiness does not complete;
fixed IDs retain only their terminal single-use tombstone.
If an exact inspect returns a replacement container, Crabbox refuses all
destructive cleanup and retains the original ownership evidence.

Named Docker contexts and Podman connections are included in those recovery
commands. Custom runtime endpoints remain private in the local claim rather
than being printed; exact-ID commands hydrate that route from the claim before
their first runtime lookup and reject a changed endpoint or daemon identity.
Heartbeat uses the same fail-closed ownership boundary. A missing claim, stale
resolved snapshot, changed provider/runtime scope, replaced daemon, or different
container ID leaves both the container and claim untouched.

## Limits and caveats

- Linux target only; `--tailscale` and non-Linux targets are rejected.
- No coordinator support; lifecycle is local to the machine running the CLI.
- Desktop, browser, VNC, WebVNC, screenshot, video, and desktop input helpers
  are local-only. `webvnc` starts noVNC/websockify on the target and tunnels it
  over SSH; it does not use the authenticated Crabbox portal.
- No code-server and no Tailscale bootstrap.
- Native checkpoints use `docker commit` (opt in with `--mode native`):
  `crabbox checkpoint create` captures the container filesystem as a Docker image
  tagged `crabbox-checkpoint-<name>-<digest>`, `crabbox checkpoint inspect <id>
  --verify` (or `checkpoint list --verify`) confirms it, and `crabbox checkpoint
  delete <id>` removes its verified Crabbox-owned tag while preserving
  user-created tags and dependent containers. Committed images have Crabbox
  lease ownership labels cleared so derived containers are not inventoried as
  the source lease, and their mount-dependent bootstrap command is replaced with
  a persistent default command. `auto` mode keeps the workspace-archive default.
  Each checkpoint records its Docker context, context-store path, resolved
  daemon endpoint, and Docker system ID; verify and delete fail closed if that
  context or daemon is later replaced.
  This native path is currently Docker-only; Podman and nerdctl keep using
  workspace archives. Crabbox rejects native checkpoints when the workspace is
  stored in a mounted volume because `docker commit` omits mounted data.
  With an alternate OCI runtime, native checkpoints require that runtime to
  support Docker's commit operation. A commit failure reports the selected
  runtime and suggests `--mode archive`; no usable checkpoint is recorded.
  Commit captures container filesystem changes, not the running VM, kernel,
  or process state of Kata or gVisor. Use archive mode when commit is unsupported.

  An ordinary capture that fails before `docker commit` (for example, because a
  warmup-only lease has no synced workspace yet) removes its new checkpoint
  reservation, allowing normal lease cleanup. An attempted commit without a
  confirmed image identity still blocks cleanup; historical unresolved records
  remain held for reconciliation.
- `crabbox checkpoint fork <id>` launches a fresh lease from the committed
  image. Fork validates the checkpoint tag and Docker system ID, replays the
  recorded Docker runtime and daemon scope, replays the source lease's
  `ociRuntime` unless `--local-container-oci-runtime` overrides it, disables
  Docker socket passthrough, relocates the saved workspace into the new lease
  path, and persists the scope for later lease commands even when ambient Docker
  settings change. The source
  container user and work root are also replayed so relocation keeps ownership
  and path semantics intact. Fixed-ID ownership belongs to each new allocation:
  ordinary forks do not inherit the source's fixed intent, including when using
  an older checkpoint image, and can be stopped normally. When host volumes are
  attached to a fork, Crabbox resolves the restore workdir inside the container and rejects any overlap
  before clearing or extracting checkpoint data.
- `warmup --actions-runner` is not supported. Use plain `crabbox run` for local
  container smoke tests, or a remote SSH provider for GitHub runner registration.
- Socket pass-through is opt-in and grants the lease access to the host
  container engine. Do not treat the container as the same host-isolation
  boundary as a remote VM or microVM.
- The current checkout is synced into the container by default rather than
  bind-mounted; the engine socket is mounted only when explicitly enabled.
- Cache volumes persist as Docker-compatible named volumes after a container is
  stopped.
  Remove them with the Docker-compatible runtime when the cache key is obsolete.
- The pinned default Ubuntu image bootstraps packages on first start. Use a
  prebuilt image with SSH/Git/rsync/desktop/browser packages when startup time
  matters.

## Runtime expectations

The backend relies on standard Docker-compatible behavior:

- `docker`/`podman run`, `ps`, `inspect`, and `rm`;
- Docker-compatible named volumes;
- container labels;
- loopback port publishing.

That keeps it portable across Docker Desktop, OrbStack, Colima, Podman, and
other runtimes exposing the standard Docker-compatible CLI.

## Optional live smoke

Run the guarded local smoke when a Docker-compatible daemon is available:

```sh
CRABBOX_LIVE=1 CRABBOX_LIVE_PROVIDERS=local-container scripts/live-smoke.sh
```

The smoke creates one short-lived local container, waits for SSH readiness,
syncs the current checkout, runs the shared live-smoke command, prints recent
history/log evidence when available, then stops only the lease it created. It
uses `--ttl 15m --idle-timeout 5m` and the same cleanup path as normal
`crabbox stop --provider local-container`.

For lower-level Docker-backed E2E coverage, build the CLI first and point
`CRABBOX_BIN` at it with an absolute path. Its concurrency subtest drives that
exact binary, so it fails without one:

```sh
go build -trimpath -o "$PWD/bin/crabbox" ./cmd/crabbox
CRABBOX_BIN="$PWD/bin/crabbox" go test -tags localcontainer ./cmd/crabbox
```

Set `CRABBOX_LOCAL_CONTAINER_E2E_IMAGE` to use a prebuilt image for faster
startup. The test skips when the Docker CLI or daemon is unavailable.
The Local Container CI job runs this native test after the CLI smoke and rejects
a skipped result. It verifies warmup and SSH reuse, then independently checks
that the container, lease claim, SSH key, and bootstrap directory are absent
after stopping the lease.

## Related

- [Provider reference](README.md)
- [Static SSH](ssh.md)
- [Sync](../features/sync.md)
- [Provider backends](../provider-backends.md)

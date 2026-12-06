# Configuration

Read when:

- adding a new config key, env override, or flag;
- debugging "why is Crabbox using value X here?";
- onboarding a repo and deciding what belongs in repo config vs user config;
- reviewing the YAML schema that `crabbox config show` and `crabbox init` emit.

Crabbox configuration is layered. The CLI loads values from several sources and
merges them in a deterministic order. Every source is optional - the binary
boots with sane defaults for everything.

Repository configuration is executable project automation, comparable to a
Makefile, package script, or CI workflow. It may select providers, helper
commands, runtimes, images, and runtime arguments. Review unfamiliar repository
configuration before running Crabbox. User config and environment variables
remain the appropriate sources for operator credentials and machine-specific
policy.

When repository config supplies a credential destination such as a broker,
provider API, sandbox domain, or SSH gateway, Crabbox source-binds credentials
to that layer. A destination and credential intentionally defined by the same
repository remain valid. An inherited user-config or environment credential is
not sent to a repository-defined destination unless the operator explicitly
overrides that destination through its environment variable or CLI flag.

## Direct lease policy

`directLeases: allow|deny` defaults to `allow`. Set it in trusted user/system
configuration to require coordinator-managed remote allocation on this machine:

```yaml
directLeases: deny
directLeaseAllow: [hetzner]
```

`CRABBOX_DIRECT_LEASES` overrides the policy; `CRABBOX_DIRECT_LEASE_ALLOW`
overrides the allowlist with comma-separated provider names. Names and aliases
resolve to canonical provider names. Repository configuration may tighten the
policy to `deny`; it cannot override an inherited deny with `allow` or add
allowlist entries. Repository `directLeaseAllow` is ignored. Environment is a
trusted operator override and can explicitly restore `allow`.

When denied, creation fails before configuring or calling the direct provider:

```text
direct-provider leases are disabled (directLeases: deny); configure a coordinator or add <provider> to directLeaseAllow
```

This applies to warmup/prewarm, new runs, fixed lease IDs, checkpoint forks,
and shards. Stop, cleanup, status, list, and runs against existing leases remain
available. A stale reused lease cannot be replaced with a new direct allocation.
A coordinator URL exempts only providers actually allocating through the
coordinator; registered-direct mode and providers without coordinator support
still obey the policy.

Providers that provision nothing remote are always exempt: `ssh`,
`local-container`, `docker-sandbox` (local target only), `apple-container`, `apple-machine`,
`apple-vm`, `anthropic-sandbox-runtime`, `mxc`, `multipass`, `firecracker`,
`lume`, `tart`, `hyperv`, and `windows-sandbox`. Providers capable of selecting
remote hosts, such as Parallels and Incus, are not automatically exempt.

## Precedence

```text
flags > env > repo-local crabbox.yaml/.crabbox.yaml > user config > defaults
```

Lowest precedence is applied first: defaults, then user config, then repo
config, then env vars, then flags. Except for the tightening-only repository direct-lease policy above, each layer
only overrides fields that are explicitly set; unset fields fall through to the layer below.

Lease-creating commands validate OS selector compatibility after resolving the
provider, target, and Windows mode from all layers. For example,
`CRABBOX_OS=windows-server:2025 crabbox warmup --provider aws --target windows`
works without setting a Windows target in the configuration file. A final
Linux target still rejects a Windows Server selector.

Lifecycle commands apply explicit `--provider` and `--target` selections before
provider target validation. For example, `stop --provider tart --target macos
--id <lease>` overrides `provider: proxmox` and `target: linux` in configuration.
The selected target must still be supported by the provider, and ordinary lease
identity and ownership checks still apply.

Explicit selector flags are applied before inherited selectors are validated.
For example, `CRABBOX_TARGET=linux CRABBOX_WINDOWS_MODE=wsl2 crabbox status
--target windows --id <lease>` resolves a Windows target before validating the
Windows mode. Correcting a selector does not discard unrelated configuration,
such as the selected class. Flags that contradict a recorded lease's platform
still fail before guest access; the recorded identity is not a configurable
default. Commands without a selector flag continue to validate the inherited
value.

Provider and template defaults preserve explicit `--target` and
`--windows-mode` flags throughout resolution. When `--target` selects a
non-Windows platform, inherited template Windows modes are cleared unless the
command also explicitly sets `--windows-mode` (which must be compatible).

For the replacement lists `env.allow`, `results.junit`, and
`run.preflightTools`, omitting the key inherits the lower layer, `[]` clears
it, and a nonempty list replaces it. This applies to user config and each
repo-local file independently. Additive lists keep their own policy:
`sync.exclude` and profile allowlists append rather than clear inherited entries.

Two commands expose the resolved view:

- `crabbox config show` prints the merged configuration as the CLI sees it
  after every layer runs. `--json` is stable enough to diff in scripts, and
  neither form prints secret values (tokens render as a state such as
  `configured` or `missing`; Proxmox API URL userinfo renders as `<redacted>@`).
- `crabbox config path` prints the user config file path so other tools can
  edit it without parsing prose.

## File locations

```text
macOS user:    ~/Library/Application Support/crabbox/config.yaml
Linux user:    ~/.config/crabbox/config.yaml
XDG override:  $XDG_CONFIG_HOME/crabbox/config.yaml
repo:          ./crabbox.yaml or ./.crabbox.yaml at the repo root
explicit:      $CRABBOX_CONFIG (any path)
```

The user config path comes from the OS user-config directory (`os.UserConfigDir`).
If both `crabbox.yaml` and `.crabbox.yaml` exist at the repo root, both are
read (in that order).

If `CRABBOX_CONFIG` is set, it replaces the entire file search: only that file
is loaded, and neither the user config nor the repo-local files are read. The
override changes file selection, not its trust domain. A selected path inside
the active repository remains repository configuration, including a path that
enters the repository through a symlink; use the OS user config path or an
explicit file outside the repository for trusted operator settings. The trust
decision uses the discovered workspace root, not its remote, commit, or branch
metadata. The CLI writes new user config (for example via `crabbox login` or
`crabbox config set-broker`) with `0600` permissions and warns if an existing
file is group- or world-readable.

State that does not belong in either YAML file:

- live lease records (managed records are coordinator-owned; registered records
  are provider-owned and mirrored to the coordinator);
- per-lease SSH private keys (they live under the user config dir, but not in
  `config.yaml`);
- provider secrets (managed-provider secrets live in the broker environment;
  direct-provider secrets stay in your shell env or credential manager).

## YAML schema

The schema below merges what `crabbox init` emits with what advanced operators
set in user config. Most repos only need a small subset.

### Top-level

```yaml
broker:
  url: https://broker.example.com
  mode: managed             # managed | registered
  autoWebVNC: true          # registered kept desktop leases only
  provider: aws
  token: <signed-github-token-or-shared-token>
  adminToken: <broker-admin-token>     # operators only
  access:
    clientId: <cloudflare-access-service-token-id>
    clientSecret: <cloudflare-access-service-token-secret>

provider: aws            # default provider when --provider is unset
target: linux            # default target OS: linux | macos | windows
architecture: amd64      # amd64 | arm64; arm64 supports Linux on AWS/Azure/Apple Container and native Windows on Azure
os: ubuntu:26.04         # Linux OS image; AWS Windows also supports windows-server:2022|2025
windows:
  mode: normal           # normal | wsl2 when target=windows

profile: project-check
class: beast             # tiny | small | standard | fast | large | beast
serverType: c7a.48xlarge # explicit provider type; overrides class fallback
network: auto            # auto | tailscale | public
hostId: h-0123456789abcdef0 # brokered use requires admin authentication
workRoot: /srv/crabbox   # portable base root; not an exact command PWD

lease:
  idleTimeout: 30m
  ttl: 30m

warmup:
  keep: true
```

`broker.mode` defaults to `managed`. In `registered` mode, every direct SSH
lease keeps its existing provider lifecycle and is registered with the broker
for owner-scoped inventory, sharing, heartbeats, and portal bridges. Registration
is best effort: a broker outage does not fail local provisioning. Releasing the
local lease removes its registration, and coordinator release/expiry never
invokes provider deletion. `CRABBOX_COORDINATOR_MODE` and
`CRABBOX_COORDINATOR_AUTO_WEBVNC` provide environment overrides.

`maxTTL: 4h` (top-level) and `CRABBOX_MAX_TTL` set the direct-provider lifetime
ceiling; values must be positive and cannot exceed `24h`. Brokered requests retain
their configured durations and the coordinator clamps them. Its global/org/owner
settings, response notices, extension permissions, and live policy tightening are
documented in [ordinary lifetime policy](lifecycle-cleanup.md#ordinary-lifetime-policy).

`ttl`, `idleTimeout`, and `workRoot` are also accepted as top-level keys. The
default class is `beast`, the default TTL is `30m`, and the default idle
timeout is `30m`. Setting `serverType` (or `--type` on the command line) pins
that exact provider type and disables class fallback.

`warmup.keep` defaults to `true` and supplies the `warmup --keep` default.
An explicit `--keep=true` or `--keep=false` overrides `CRABBOX_WARMUP_KEEP`,
which overrides repository config, user config, and the built-in default.
It does not change `run --keep`. Managed coordinator expiry and new GCP guest
expiry guards honor recorded idle/TTL expiry even for kept leases. Manual
`crabbox cleanup` still skips kept machines. For a direct provider without an
automatic idle reaper, set `warmup.keep: false` and schedule cleanup, or stop
the lease explicitly. Provider-specific policies and running/provisioning grace
periods still apply; see [warmup lifetime](../commands/warmup.md#lifetime-ttl-and-idle-timeout).

### Work roots

Top-level `workRoot` is the provider-neutral base for remote workspaces.
`CRABBOX_WORK_ROOT` overrides that generic value for the current process, so a
portable one-run override is:

```sh
CRABBOX_WORK_ROOT=/srv/crabbox \
  crabbox run --provider "$PROVIDER" -- pnpm test
```

For a normal SSH-backed run, Crabbox appends the lease and repository names and
uses `<root>/<lease>/<repository>` for sync and command execution. The generic
value therefore does not request an exact remote `chdir`. Delegated adapters
may own an exact workdir instead, and a valid Actions hydration marker owns the
canonical workspace used by subsequent syncs and commands.

Root selection has two levels of precedence:

1. For one setting, the normal source order remains flags, environment,
   repo-local config, user config, then defaults.
2. After provider routing, an explicitly configured provider-specific work-root
   or workdir setting is more specific than top-level `workRoot` or
   `CRABBOX_WORK_ROOT`. If no provider-specific value is explicit, providers
   that support the generic root inherit it. Provider validation and path
   translation still apply.

For example, `localContainer.workRoot`,
`CRABBOX_LOCAL_CONTAINER_WORK_ROOT`, or `--local-container-work-root` wins over
the generic root. Within that provider-specific setting, the normal source
order above decides the value. Use `crabbox config show` to inspect the resolved
root before starting a lease.

### Profiles and presets

Profiles are repo-local contracts for real validation lanes. Keep project
knowledge in YAML, not in the Crabbox binary: runtime prerequisites,
environment defaults, artifact globs, command presets, and proof wording all
belong here.

```yaml
profile: live-qa
profiles:
  live-qa:
    env:
      CI: "1"
      NODE_OPTIONS: "--max-old-space-size=4096"
      allow:
        - QA_*
    envAllow:
      - QA_TEST_PROJECTS_PARALLEL
    artifactGlobs:
      - ".artifacts/qa-e2e/**"
    doctor:
      enabled: true
      tools: [node, corepack, pnpm]
      nodeMajor: 22
      minDiskGB: 40
      requireDocker: true
      requireCompose: true
    presets:
      qa-live:
        command: >
          pnpm qa live
          --scenario {{scenario}}
          --fail-fast
        env:
          VITEST_NO_OUTPUT_TIMEOUT_MS: "900000"
          QA_SERVICE_TIMEOUT_MS: "3000"
        preflight: true
        proofTemplate: real-behavior-pr
    proofTemplates:
      real-behavior-pr:
        behaviorAddressed: "Live QA scenario {{scenario}}"
        realEnvironmentTested: "AWS Crabbox {{leaseId}} ({{slug}}) with disposable service topology."
        exactSteps: "{{command}}"
        observedResult: "The named E2E scenario completed successfully."
        notTested: "No external public service; deterministic disposable services were used."
```

Run with:

```sh
crabbox run --provider aws --profile live-qa --preset qa-live --scenario login-regression --emit-proof /tmp/proof.md --stop-after success
```

Preset commands are expanded before the remote run and printed for
auditability. `{{scenario}}` comes from `--scenario`; additional placeholders
come from repeatable `--preset-var name=value`.

`profiles.<name>.env` sets literal environment defaults for that profile. The
nested `profiles.<name>.env.allow` shape is also accepted and is merged with
`profiles.<name>.envAllow`. Presets and proof templates may also be declared at
the top level (`presets:`, `proofTemplates:`) for use across profiles.

`--profile` is also a plain provider/coordinator label and does not require a
matching `profiles:` block. When a matching block exists, Crabbox applies the
profile metadata above; provider sizing, sync rules, and lease TTL stay at
their normal top-level or job locations.

### Jobs

Named jobs live in repo config and describe reusable Crabbox orchestration, not
project logic baked into the binary. Use them for common "warm a box, hydrate
it with GitHub Actions, run the repo command, clean up" flows. See
[Jobs](jobs.md) for lifecycle details and the field contract.

```yaml
jobs:
  windows-wsl2:
    provider: aws
    target: windows
    architecture: amd64
    windows:
      mode: wsl2
    class: beast
    market: on-demand
    idleTimeout: 240m
    hydrate:
      actions: true
      githubRunner: false
      waitTimeout: 45m
      keepAliveMinutes: 240
    actions:
      workflow: hydrate.yml
      job: hydrate
    shell: true
    command: >
      corepack enable &&
      pnpm install --frozen-lockfile &&
      CI=1 NODE_OPTIONS=--max-old-space-size=4096 pnpm test
    stop: always
```

Run with:

```sh
crabbox job run windows-wsl2
```

`crabbox job run --dry-run <name>` prints the underlying `warmup`,
`actions hydrate`, `run`, and `stop` commands.

Set `hydrate.githubRunner: true` only when the workflow needs GitHub-hosted
runner semantics such as secrets, OIDC, service containers, or unsupported
Actions features. When `hydrate.actions` is false or omitted, `job run` passes
`--no-hydrate` to the nested `run` even if the global profile configures
`actions.workflow`.

### Capacity

```yaml
capacity:
  market: spot           # spot | on-demand
  strategy: most-available
  fallback: on-demand-after-120s
  hints: true
  regions:
    - eu-west-1
    - us-east-1
  availabilityZones:
    - eu-west-1a
    - eu-west-1b
```

See [Capacity and fallback](capacity-fallback.md) for how regions, markets, and
the fallback policy are applied during provisioning.

### AWS

```yaml
aws:
  sshTransport: direct
  region: eu-west-1
  ami: ami-0123456789abcdef0
  securityGroupId: sg-0abcdef0123456789
  subnetId: subnet-0abcdef0123456789
  instanceProfile: crabbox-runner
  rootGB: 400
  sshCIDRs:
    - 203.0.113.0/24
  macHostId: h-0123456789abcdef0
hostId: h-0123456789abcdef0
```

The default region is `eu-west-1`. For AWS and GCP, an unset or zero root size
means automatic sizing: `tiny` 40 GB, `small` 80 GB, `standard`/`fast` 150 GB,
`large` 250 GB, `beast` 400 GB, raised to the source image/snapshot minimum.
The `rootGB: 400` examples explicitly retain the previous size. Positive user
sizes and coordinator `CRABBOX_AWS_ROOT_GB` / `CRABBOX_GCP_ROOT_GB` overrides
remain explicit, so undersized requests still fail. Config output keeps zero
for automatic sizing; it cannot know the image minimum offline. Older AWS
clients still sending 400 continue to request 400. See the
[AWS](../providers/aws.md) and [GCP](../providers/gcp.md) references for fixed-ID,
ready-pool, and machine-image restore behavior.
`aws.macHostId` is the AWS-specific allocated EC2 Mac Dedicated Host and
seeds the generic `hostId` when that is unset. Direct `target: macos` requires
one of `hostId`, `aws.macHostId`, `CRABBOX_HOST_ID`, or
`CRABBOX_AWS_MAC_HOST_ID`. Brokered mode can discover an available host;
explicit brokered host selection requires admin authentication.

### Azure

```yaml
provider: azure
azure:
  backend: vm           # vm | dynamic-sessions
  location: eastus
  resourceGroup: crabbox-leases
  osDisk: managed       # managed | ephemeral | auto
  vnet: crabbox-vnet
  subnet: crabbox-subnet
  nsg: crabbox-nsg
```

Azure uses managed `StandardSSD_LRS` OS disks by default so leases can support
native disk-snapshot checkpoints. `ephemeral` enables GA full caching for
stateless leases and disables native Azure checkpoint/fork support. It requires
at least eight vCPUs, a supported VM family, and sufficient local storage.
See [Azure disk requirements](azure.md#os-disk-mode). `ephemeral-preview` is
removed; replace it with `ephemeral`. `auto` resolves to `managed`.

### Azure Dynamic Sessions

```yaml
provider: azure-dynamic-sessions
target: linux
azureDynamicSessions:
  endpoint: https://<pool>.<environment-id>.eastus.azurecontainerapps.io
  workdir: /workspace/crabbox
```

Use a custom container session pool whose image exposes the Crabbox runner on
port `8787`. Auth uses `az account get-access-token --resource
https://dynamicsessions.io` unless `CRABBOX_AZURE_DYNAMIC_SESSIONS_TOKEN` is
set.

### Cloudflare Dynamic Workers

```yaml
provider: cloudflare-dynamic-workers
target: worker-runtime
cloudflareDynamicWorkers:
  compatibilityDate: "2026-06-12"
  compatibilityFlags:
    - nodejs_compat
  cacheMode: stable
  egress: blocked
  cpuMs: 50
  subrequests: 12
  timeoutSecs: 30
```

`cloudflare-dynamic-workers` is a delegated Worker-runtime provider. It runs
module source supplied through `crabbox run --script <file>` or
`--script-stdin`; it does not expose a Linux shell, SSH, rsync/archive sync, VNC,
ports, browser, code-server, or Actions hydration.

Use `CRABBOX_CLOUDFLARE_DYNAMIC_WORKERS_URL` (or the compatibility alias
`CRABBOX_CLOUDFLARE_DYNAMIC_WORKERS_LOADER_URL`) for the loader URL and
`CRABBOX_CLOUDFLARE_DYNAMIC_WORKERS_TOKEN` for bearer auth. Keep the token in
environment or private user config, not repo YAML and not argv. Repository
config cannot replace the loader URL or token, enable `intercept` egress, or
loosen trusted `cpuMs`, `subrequests`, or `timeoutSecs` limits. It may tighten
those limits.
Provider flags cover runtime settings such as
`--cloudflare-dynamic-workers-compatibility-date`,
`--cloudflare-dynamic-workers-compatibility-flags`,
`--cloudflare-dynamic-workers-cache`,
`--cloudflare-dynamic-workers-egress`,
`--cloudflare-dynamic-workers-cpu-ms`,
`--cloudflare-dynamic-workers-subrequests`, and
`--cloudflare-dynamic-workers-timeout-secs`. There is intentionally no token
flag.

### Anthropic Sandbox Runtime

```yaml
provider: anthropic-sandbox-runtime
anthropicSandboxRuntime:
  cliPath: srt
  settings: "" # empty means Anthropic Sandbox Runtime default ~/.srt-settings.json
  debug: false
```

`anthropic-sandbox-runtime` is a local one-shot delegated-run provider. It
shells out to Anthropic Sandbox Runtime with
`srt [--debug] [--settings <path>] -c <command>`. Use
`--anthropic-sandbox-runtime-cli`, `--anthropic-sandbox-runtime-settings`, and
`--anthropic-sandbox-runtime-debug` for command-line overrides, or
`CRABBOX_ANTHROPIC_SANDBOX_RUNTIME_CLI`,
`CRABBOX_ANTHROPIC_SANDBOX_RUNTIME_SETTINGS`, and
`CRABBOX_ANTHROPIC_SANDBOX_RUNTIME_DEBUG` for environment overrides. Crabbox
validates the provider config keys; Anthropic Sandbox Runtime validates its own
settings JSON and enforcement policy.

### Hetzner

Hetzner credentials and image come from broker-side config. Repos do not need a
`hetzner:` block unless they pin a location or image:

```yaml
provider: hetzner
hetzner:
  location: fsn1
  image: <hetzner-image>
```

### Hostinger

```yaml
provider: hostinger
target: linux
hostinger:
  apiUrl: https://developers.hostinger.com
  itemId: "<hostinger-priced-item-id>"
  paymentMethodId: "<hostinger-payment-method-id>"
  templateId: "<hostinger-template-id>"
  dataCenterId: "<hostinger-data-center-id>"
  hostnamePrefix: crabbox
  user: root
  workRoot: /work/crabbox
  allowPurchase: false
  releaseAction: stop
```

Keep `HOSTINGER_API_TOKEN` or `CRABBOX_HOSTINGER_API_TOKEN` in the shell or a
private user config, not in repo YAML or command lines. `itemId` is the
purchasable priced item id, for example `hostingercom-vps-kvm2-usd-1m`, not the
parent catalog family id. `allowPurchase` defaults to `false`; billable `warmup`
and `run` operations require
`--hostinger-allow-purchase`, `CRABBOX_HOSTINGER_ALLOW_PURCHASE=true`, or
`hostinger.allowPurchase: true` in the private user config selected by
`CRABBOX_CONFIG`. Repo-local config cannot authorize a purchase. Release action
is stop-only (`releaseAction: stop`), and Hostinger billing/subscription state
remains account-owned after Crabbox release. Repo-local config also cannot
set the API token, API URL, item, payment method, template, data center, or
purchase opt-in. Put those account and purchase selections in environment
variables, CLI flags, private user config, or an explicit `CRABBOX_CONFIG`
file outside the active repository. `paymentMethodId` may be omitted only when the account has exactly one
active default payment method; otherwise set it explicitly. Use
`crabbox doctor --provider hostinger --json` to discover available ids without
making a purchase.

### Google Cloud

```yaml
provider: gcp
gcp:
  project: example-project
  zone: europe-west2-a
  network: default
  rootGB: 400
```

### Proxmox

```yaml
provider: proxmox
proxmox:
  apiUrl: https://pve.example.test:8006
  tokenId: crabbox@pve!ci
  node: pve1
  templateId: 9000
  storage: local-lvm
  bridge: vmbr0
  user: crabbox
  workRoot: /work/crabbox
```

Put `tokenSecret` in a private config file or use
`CRABBOX_PROXMOX_TOKEN_SECRET`; do not pass it as a command-line flag.

### XCP-ng

```yaml
provider: xcp-ng
target: linux
xcpNg:
  apiUrl: https://xcp-pool.example.test
  username: crabbox@example.test
  password: <api-password>
  template: crabbox-ubuntu-2404
  templateUuid: ""
  sr: default-sr
  srUuid: ""
  network: pool-network
  networkUuid: ""
  host: ""
  user: crabbox
  workRoot: /work/crabbox
  insecureTLS: false
```

`apiUrl`, `username`, `password`, and either `sr` or `srUuid` are required for
XCP-ng doctor and lifecycle commands. `template` or `templateUuid` is required
before `warmup` or `run` can create a lease. The password must come from private
config or `CRABBOX_XCP_NG_PASSWORD`; there is intentionally no
XCP-ng password command-line flag. Prefer a pool-master `apiUrl`; if XAPI
returns `HOST_IS_SLAVE`, Crabbox retries login once against the reported master.
For credential safety, repository-local `crabbox.yaml` and `.crabbox.yaml`
files cannot override `apiUrl` or `insecureTLS`; set those in user config, an
explicit `CRABBOX_CONFIG` file outside the active repository, or environment variables.

`target: linux` describes the current Crabbox lease surface, not an XCP-ng
hypervisor limitation. XCP-ng itself can host Linux, Windows, and BSD guests on
dedicated 64-bit x86 server-class hardware, but Crabbox's normal `xcp-ng` flow
provisions Linux templates only. The separate XCP-ng ISO E2E harness also
covers Windows x86_64/x64 installer media. Use the Tart provider on Apple
hardware for macOS VM workflows.

`network`, `networkUuid`, and `host` are optional placement hints. When
`network` or `networkUuid` is set, Crabbox moves all VIFs on the copied VM to
that network. Prefer a single-NIC template for Crabbox-managed VMs, or leave
both unset when the template's existing network topology should be preserved.

The current SR-backed lifecycle uses `VM.copy`, then `VM.provision`, and then
attaches a FAT16 `CIDATA` config-drive image. Keep `apiUrl` on an
administrator-only management network or VPN, prefer trusted certificates, and
limit `insecureTLS` to private lab environments.

Environment overrides:

```text
CRABBOX_XCP_NG_API_URL
CRABBOX_XCP_NG_USERNAME
CRABBOX_XCP_NG_PASSWORD
CRABBOX_XCP_NG_TEMPLATE
CRABBOX_XCP_NG_TEMPLATE_UUID
CRABBOX_XCP_NG_SR
CRABBOX_XCP_NG_SR_UUID
CRABBOX_XCP_NG_NETWORK
CRABBOX_XCP_NG_NETWORK_UUID
CRABBOX_XCP_NG_GUEST_CIDR
CRABBOX_XCP_NG_HOST
CRABBOX_XCP_NG_USER
CRABBOX_XCP_NG_WORK_ROOT
CRABBOX_XCP_NG_INSECURE_TLS
```

Set `CRABBOX_XCP_NG_GUEST_CIDR` to an IPv4 `/24` or narrower range attached
to the local runner only when guest tools cannot report an address and active
MAC discovery is required. Crabbox never sweeps all local interfaces.

### Static SSH

```yaml
provider: ssh
target: macos
static:
  host: mac-studio.local
  user: alice
  port: "22"
  workRoot: /Users/alice/crabbox
```

`static`, `static-ssh`, and `ssh` all select the bring-your-own-host backend.

`static.noControlMaster` (default `false`) disables SSH multiplexing for static
targets, including workspace owner calls. Set it to `true` for servers that do
not reliably support multiplexed sessions. `CRABBOX_STATIC_NO_CONTROL_MASTER=1`
overrides config, and `--static-no-control-master` overrides both. An explicit
`--static-no-control-master=false` restores multiplexing even if config or the
environment sets it to true; generated recovery commands retain that override.
See [Static SSH](../providers/ssh.md#config-fields) for transport details.

### Local container

```yaml
provider: local-container
localContainer:
  runtime: docker
  image: debian:bookworm
  user: crabbox
  workRoot: /work/crabbox
  cpus: 0
  memory: ""
  network: bridge
  dockerSocket: false
```

`provider: docker`, `provider: container`, and `provider: local-docker` are
aliases for `local-container`. The backend uses Docker-compatible CLI commands,
so Docker Desktop, OrbStack, Colima, Podman, and similar local runtimes work.
Crabbox detects an installed `docker` or `podman` CLI and uses that runtime; if
both are present, `docker` is selected unless `localContainer.runtime` is set
explicitly. Set `dockerSocket: true` only when commands inside the lease must
use the host Docker-compatible API; Crabbox then mounts the active local Unix
socket from `DOCKER_HOST` or the Docker context and rejects remote TCP contexts.
With the socket enabled and no explicit work root, Crabbox chooses a host-visible
cache work root so nested bind mounts can see the synced checkout.

Use `--desktop --browser` to bootstrap TigerVNC, XFCE, noVNC/websockify,
desktop input tools, screenshot tools, ffmpeg, and a packaged browser inside
the container.

### Apple VZ

```yaml
provider: apple-vm
appleVM:
  # Optional for normal Homebrew/release installs.
  helperPath: /custom/path/crabbox-apple-vm-helper
  image: https://cloud-images.ubuntu.com/releases/resolute/release-20261129/ubuntu-26.04-server-cloudimg-arm64.img
  imageSHA256: acb311a9343b123eab094ffd2bc21ba29dea96a39d40f24f0aff3feef1492a89
  user: crabbox
  workRoot: /work/crabbox
  cpus: 4
  memoryMiB: 8192
  diskGiB: 30
```

`provider: applevm` is an alias for `apple-vm`. The backend drives a small
local helper that boots a headless Linux VM with Apple's
`Virtualization.framework`, then exposes guest SSH through a host-local proxy so
Crabbox can use the normal SSH sync and run path. The image default follows the
portable `osImage` selector unless `appleVM.image` is set explicitly. Default
remote images include pinned SHA-256 checksums; custom remote image URLs must
set `appleVM.imageSHA256`, while local image paths may omit it. Apple Silicon
Homebrew bottles and release archives install the helper beside `crabbox`;
`helperPath` is only needed for a custom or source-built helper. The effective
architecture defaults to `arm64`, and explicit `amd64` is rejected.

### Multipass

```yaml
provider: multipass
multipass:
  cliPath: multipass
  image: "26.04"
  user: crabbox
  workRoot: /work/crabbox
  cpus: 4
  memory: 8G
  disk: 30G
  launchTimeout: 20m
```

`provider: mp` and `provider: canonical-multipass` are aliases for `multipass`.
The backend drives Canonical's `multipass` CLI on the local workstation, launches
an Ubuntu VM with cloud-init, discovers the VM IP with `multipass info`, then
uses the normal Crabbox SSH sync/run path. The Multipass image follows the
portable `osImage` default unless `multipass.image` is set explicitly.

### Blacksmith Testbox

```yaml
provider: blacksmith-testbox
blacksmith:
  org: example-org
  workflow: .github/workflows/ci-check-testbox.yml
  job: test
  ref: main
  idleTimeout: 90m
  debug: false
```

### Namespace Devbox

```yaml
provider: namespace-devbox
namespace:
  image: builtin:base
  size: M
  repository: github.com/example-org/my-app
  site: ""
  volumeSizeGB: 100
  autoStopIdleTimeout: 30m
  workRoot: /workspaces/crabbox
  deleteOnRelease: false
```

### Namespace Compute Instance

```yaml
provider: namespace-instance
namespaceInstance:
  cli: nsc
  machineType: 4x8
  duration: 30m
  region: ""
  endpoint: ""
  keychain: ""
  volumes: []
  workRoot: /work/crabbox
  bare: true
```

The `namespace` section remains specific to `namespace-devbox`.
`namespaceInstance` configures the separate `nsc`-backed Compute provider.
For repository-local config, Crabbox ignores `cli`, `endpoint`, `region`,
`keychain`, and `volumes`; set those through trusted user config, environment
variables, or explicit flags.

### Phala Cloud (confidential TDX)

```yaml
provider: phala
phala:
  cli: phala
  instanceType: tdx.small
  workRoot: /var/volatile/crabbox
  nodeId: ""
  compose: ""
```

`phala` provisions confidential Intel TDX CVMs through the `phala` CLI, which
uses its own stored auth; Crabbox never holds a Phala API key. For
repository-local config, Crabbox ignores `cli`, `nodeId`, and `compose`; set
those through trusted user config, environment variables, or explicit flags.

### KubeVirt

```yaml
provider: kubevirt
kubevirt:
  kubectl: kubectl
  virtctl: virtctl
  kubeconfig: ""
  context: ""
  namespace: default
  template: ./kubevirt-vm.yaml
  sshUser: crabbox
  sshKey: ""
  sshPublicKey: ""
  sshPort: "22"
  workRoot: /home/crabbox/crabbox
  deleteOnRelease: true
```

The template must be one KubeVirt `VirtualMachine` using `runStrategy: Manual`.
Crabbox sets its name, namespace, and lease labels, replaces documented
placeholders, applies it with `kubectl`, and starts it with `virtctl`.
Repository-local config may set inline `sshPublicKey` text, but Crabbox ignores
`sshKey` and file-form `sshPublicKey` there. Put operator SSH key paths in
trusted user config, environment variables, or explicit flags.

### External provider

Protocol adapter:

```yaml
provider: external
external:
  command: node
  args:
    - /absolute/path/provider.mjs
  config:
    backend: vm
    namespace: team-devboxes
  connection:
    ssh:
      trustProviderOutput: true
  workRoot: /workspaces/crabbox
  routingFile: ""
```

If the protocol response contains SSH coordinates, keep
`trustProviderOutput: true` together with the exact command, arguments, and
`external.config` plus its connection inputs in trusted user config. Repository
config cannot inherit the approval after changing that adapter contract.

The executable receives one versioned JSON request on stdin per lifecycle
operation and returns one JSON response on stdout. This keeps internal control
plane logic outside Crabbox while preserving normal SSH sync, rsync, WebVNC,
and command execution. Crabbox writes private per-lease routing state for
generated stop commands; `routingFile` is normally set only by those commands.

Declarative CLI:

```yaml
provider: external
external:
  lifecycle:
    acquire:
      steps:
        - [devboxctl, new, "{{resourceName}}", --size, "{{config.size}}"]
        - [devboxctl, setup, "{{resourceName}}"]
      rollbackOnFailure: true
      env:
        DEVBOX_TOKEN: "{{env.DEVBOX_TOKEN}}"
    list:
      argv: [devboxctl, list, --format, json]
      output: json-name-array
      namePrefix: "cbx-"
    release:
      argv: [devboxctl, rm, --yes, "{{resourceName}}"]
  connection:
    resourceName: "{{leaseIdSlug}}"
    cloudId: devboxes/{{resourceName}}
    serverType: "{{config.size}}"
    ssh:
      user: "{{env.DEVBOX_USER}}"
      host: "{{resourceName}}"
      allowEnv: true
      trustProviderOutput: true
      sshConfigProxy: true
  config:
    size: cpu16
  workRoot: /home/developer/crabbox
```

Put this destination-bearing example in trusted user config. Repository config
may define the lifecycle, but its exact `resourceName`, SSH destination, and
environment opt-in must be repeated in trusted user config before Crabbox uses
operator-managed SSH credentials.

Declarative lifecycle entries use one `argv` array or an ordered `steps` list,
not shell commands. Acquire steps can opt into release cleanup with
`rollbackOnFailure: true`. Put credentials in an operation `env:` map, not in
`argv` or `steps`; environment-derived argv values require the explicit
`allowEnvArgv: true` compatibility opt-in, and environment-derived resource
names require `connection.allowEnvResourceName: true`. Repository lifecycle
commands cannot place inherited `external.config` values in argv without an
exact lifecycle and config-derived connection-template contract carrying
`allowConfigArgv: true` in trusted user config; repository-owned config values
are unchanged. See
[External Provider](../providers/external.md) for placeholders, output
semantics, inventory formats, routing behavior, controller-safe raw
`json-lease` identity attestation, and security guidance.

### Daytona

```yaml
provider: daytona
daytona:
  snapshot: my-app-base
  workRoot: /home/daytona/crabbox
```

Authenticate with `DAYTONA_API_KEY` / `DAYTONA_JWT_TOKEN` /
`DAYTONA_ORGANIZATION_ID` or an authenticated Daytona CLI profile. Keep API
keys in the shell or a credential manager, not in YAML.

### exe.dev

```yaml
provider: exe-dev
exeDev:
  controlHost: exe.dev
  image: ""
  cpus: 2
  memory: 4GB
  disk: 10GB
  command: ""
  user: ""
  workRoot: /tmp/crabbox
  noEmail: true
```

Authenticate with `ssh exe.dev`; repo config should select VM sizing and work
root only. VM creation requires an active exe.dev plan.

### E2B

```yaml
provider: e2b
e2b:
  template: base
  workdir: crabbox
  apiUrl: https://api.e2b.app
  domain: e2b.app
```

Keep `E2B_API_KEY` or `CRABBOX_E2B_API_KEY` in the shell or credential manager.
Repo config should select templates and workdirs, not hold API keys.

### Modal

```yaml
provider: modal
modal:
  app: crabbox
  image: python:3.13-slim
  workdir: /workspace/crabbox
  python: python3
```

Authenticate the local Modal Python client with `python3 -m modal setup` or
`MODAL_TOKEN_ID` / `MODAL_TOKEN_SECRET`. Repo config should select app/image and
workdir only; tokens do not belong in YAML or command-line flags.

### Cloudflare

```yaml
provider: cloudflare
cloudflare:
  apiUrl: https://crabbox-cloudflare-container-runner.example.workers.dev
  image: default
  workdir: /workspace/crabbox
```

Keep `CRABBOX_CLOUDFLARE_RUNNER_TOKEN` in the shell or credential manager.
`CRABBOX_CLOUDFLARE_RUNNER_URL` can supply the runner URL from the environment.
Repo config should select the runner URL and workdir, not hold bearer tokens.
`crabbox config show` reports the runner URL, image, workdir, and token state as
`cloudflare.auth` without printing the token. `--type` selects the Cloudflare
instance type for each lease (`standard-1` through `standard-4`; `basic` maps to
`standard-1` with a warning), and
`image` (`CRABBOX_CLOUDFLARE_IMAGE`, `--cloudflare-image`) selects a named image
from the runner's `containers[].images` map; update
`worker/wrangler.cloudflare.jsonc` and redeploy to add images.

Use `cloudflare-dynamic-workers` instead when the target is Worker-runtime module
source rather than Linux command execution.

### Semaphore

```yaml
provider: semaphore
semaphore:
  host: example-org.semaphoreci.com
  project: my-app
  machine: f1-standard-2
  osImage: ubuntu2204
  idleTimeout: 30m
```

Keep `CRABBOX_SEMAPHORE_TOKEN` or `SEMAPHORE_API_TOKEN` in the shell or
credential manager. User config may set host/project defaults; repo config
should only pin Semaphore when the repo intentionally depends on that CI
environment.

### Sprites

```yaml
provider: sprites
sprites:
  apiUrl: https://api.sprites.dev
  workRoot: /home/sprite/crabbox
```

Keep `CRABBOX_SPRITES_TOKEN`, `SPRITES_TOKEN`, `SPRITE_TOKEN`, or
`SETUP_SPRITE_TOKEN` in the shell or credential manager. Repo config should
select the work root only when the repo intentionally depends on a Sprites
layout. The authenticated `sprite` CLI must also be on `PATH`.

Other delegated and SSH-lease providers (RunPod, Tensorlake, Upstash, Islo,
W&B, Railway, Parallels) follow the same shape: a top-level section named after
the provider, with credentials sourced from provider-native env vars rather
than YAML. See [Provider Reference](../providers/README.md) for the per-provider reference.

### Sync

```yaml
sync:
  source: git # git (default) or explicit include-only directory
  delete: true
  checksum: false
  gitSeed: true
  gitOverlay: false
  fingerprint: true
  baseRef: main
  timeout: 15m # rsync I/O inactivity; manifest/archive wall-clock limit
  warnFiles: 50000
  warnBytes: 5368709120
  failFiles: 150000
  failBytes: 21474836480
  allowLarge: false
  exclude:
    - node_modules
    - .turbo
    - dist
```

`sync.source` selects `git` (default) or explicit `directory` mode;
`CRABBOX_SYNC_SOURCE` overrides it. Directory mode requires a nonempty effective
`sync.include`, uses the current directory as its root, and still requires Git
for isolated source-tree ignore matching. See
[directory source](sync.md#explicit-directory-source) for supported transports,
Git-only restrictions, and inactive `--no-sync` behavior.

A `.crabboxignore` file at the repo root appends to `sync.exclude`.
`sync.gitOverlay` is an opt-in, credential-free Git transfer optimization for
eligible Linux SSH workspaces; `CRABBOX_SYNC_GIT_OVERLAY` overrides it. See
[Sync](sync.md) for the matcher rules and overlay eligibility.

### Env forwarding

```yaml
env:
  allow:
    - CI
    - NODE_OPTIONS
    - PROJECT_*
```

`env.allow` is name-based and supports trailing wildcards. Crabbox forwards
matching local env vars to the remote command. The default allowlist is
`CI` and `NODE_OPTIONS`. Secrets do not belong in `env.allow`; pass them
through provider-side mechanisms. A selected profile may provide its own
additive allowlist; clearing top-level `env.allow` does not remove profile
additions. `CRABBOX_ENV_ALLOW` replaces the fully resolved config/profile
list, and explicit `--allow-env` flags append afterward. See
[Environment forwarding](env-forwarding.md).

### Run preflight

```yaml
run:
  preflightTools:
    - default
    - cmake
```

`run.preflightTools` configures which built-in probes `crabbox run --preflight`
executes before the remote command. The CLI flag
`--preflight-tools default,cmake` overrides this list for one run. Inspect the
same accepted names, aliases, defaults, and target support offline with
[`crabbox preflight-tools [--json]`](../commands/preflight-tools.md). The CMake probe invokes only
the literal `cmake --version` command and reports its first output line or
`cmake=missing`. Use `default` (alias `defaults`) to include Crabbox's default built-ins
and `none` alone to print only the workspace summary; mixed `none,git` still
selects `git`. An omitted `run.preflightTools` inherits
the lower layer (built-in probes by default); `preflightTools: []` clears the
list and prints only the workspace summary, without restoring default probes.
Preflight probes are diagnostic only: a missing tool does not block the
workload, and Crabbox does not install or upgrade toolchains.

Use `preflightTools: [default, bash]` to append the opt-in literal
`bash --version` probe without changing the defaults. The CLI equivalent is
`--preflight --preflight-tools default,bash`. Linux, macOS and WSL2 report a
bounded first output line or `bash=missing`; native Windows skips the probe.
A missing Bash diagnostic does not block an independent command. Linux SSH
execution without Bash needs the complete companion runtime pack; see
[run preflight](../commands/run.md#preflight) and the
[run command](../commands/run.md) for installation and shell requirements.

Add `python3-venv` to this list in repository or user configuration to opt into a
functional disposable-venv check on Linux, macOS or WSL2. For example,
`preflightTools: [default, python3-venv, python3-venv]` retains the ordered defaults
and runs the added probe once; unsupported native Windows targets filter it out.
The CLI equivalent is `--preflight-tools default,python3-venv`. It does not change
literal `python`/`python3` probes or make the functional probe default-on.

The probe creates a fresh environment, seeds pip only there, and checks its own
Python and pip without installing host or project packages or reusing a project
environment. Its diagnostic `ready` result requires confirmed cleanup, not just
successful creation. Caller cancellation prevents the later workload; unavailable
capability alone does not. A worker failure or probe timeout with confirmed
cleanup is also diagnostic only. An unresolved owned stage, reported as
`unavailable cleanup=unconfirmed`, fails the run before the workload. Cleanup status
is independent: a transport, setup or envelope error can still fail the run after
cleanup succeeds (`unavailable cleanup=confirmed`).
See [run preflight](../commands/run.md#preflight) for
the complete state/cleanup output and separate probe, cleanup and transport
budgets. `python3-venv` is not a profile-doctor version-only tool requirement.

### Actions

```yaml
actions:
  workflow: .github/workflows/crabbox.yml
  job: test
  ref: main
  fields:
    - crabbox_docker_cache=true
  runnerLabels:
    - crabbox
  ephemeral: true
  runnerVersion: latest
```

### Cache

```yaml
cache:
  pnpm: true
  npm: true
  docker: true
  git: true
  maxGB: 80
  purgeOnRelease: false
  volumes:
    - name: pnpm-store
      key: my-app-linux-amd64-node24-pnpm10-lockhash
      path: /var/cache/crabbox/pnpm
      sizeGB: 80
      required: false
```

See [Cache volumes](cache-volumes.md) for key design, provider support, and
existing-lease reuse rules.

### Results

```yaml
results:
  auto: false
  failOnFailures: false
  junit:
    - junit.xml
    - reports/junit.xml
```

### SSH

```yaml
ssh:
  key: ~/.ssh/id_ed25519
  user: crabbox
  port: "2222"
  fallbackPorts:
    - "22"
```

The default SSH user is `crabbox`, the default port is `2222`, and the default
fallback port is `22`.

Static SSH power hooks live under `static:`, separate from shared SSH credentials:

```yaml
static:
  host: 127.0.0.1
  user: root
  port: "2222"
  power:
    dedicated: true
    hostID: lab-container
  startCommand: ["/usr/local/bin/docker", "start", "lab-ssh"]
  stopCommand: ["/usr/local/bin/docker", "stop", "lab-ssh"]
```

`static.power.dedicated: true` is mandatory for hooks and declares exclusive
host power control by one controller/state directory. `static.power.hostID` is
optional. Use trusted user config, an IP literal, explicit user/port, and absolute
hook executable paths. Local durable host references gate first start and final
stop; a failed stop retains custody for retry. See [Power hooks](../providers/ssh.md#power-hooks)
for trust, concurrency, cancellation, rollback, and recovery semantics.

### Tailscale

```yaml
tailscale:
  enabled: false
  tags:
    - tag:crabbox
  hostnameTemplate: crabbox-{slug}
  authKeyEnv: CRABBOX_TAILSCALE_AUTH_KEY
  exitNode: ""
  exitNodeAllowLanAccess: false
```

See [Tailscale](tailscale.md) and [Network and reachability](network.md) for
the connectivity contract.

### Mediated egress

Mediated egress is a browser/app QA feature where a lease exits to the internet
through an operator machine over the coordinator mediator. It is opt-in
and profile-based.

```yaml
egress:
  enabled: false
  listen: 127.0.0.1:3128
  browserProxy: true
  profiles:
    discord:
      allow:
        - discord.com
        - "*.discord.com"
    slack:
      allow:
        - slack.com
        - "*.slack.com"
```

See [Mediated egress](egress.md) for the design, security model, and command
surface. The CLI ships built-in `discord` and `slack` profiles; the YAML shape
above is the intended surface for making those profiles user-configurable.

## Machine classes

A machine class is a provider-agnostic name for capacity. Each provider maps
the class to a list of concrete instance/server types and falls back through
the list when the first candidate cannot be provisioned.

| Class | Intent |
|:------|:-------|
| `tiny` | smoke checks and minimal repositories |
| `small` | small repositories and light CI lanes |
| `standard` | typical CI lane |
| `fast` | ~2x more cores than standard for parallel-friendly suites |
| `large` | memory-heavy or many-process workloads |
| `beast` | maximum capacity within the provider's burstable family |

Class-to-type mappings live in [Machine classes](providers.md#machine-classes). When you set
`serverType:` (or `--type`), that exact provider type wins and the class is
ignored. The `serverType:` and `--type` paths intentionally do not fall back;
they fail loud if the provider rejects the type.

Set `architecture: arm64` (or `--arch arm64`) for Linux ARM capacity on AWS or
Azure. Apple Container defaults to native ARM64 and also accepts explicit ARM64
or AMD64 guest selection. Local Container treats explicit `amd64` or `arm64` as
an assertion about the selected Docker/Podman daemon's native architecture,
including remote contexts; it does not add `--platform` or enable emulation.
Explicit ARM cloud provider types select matching ARM Linux images when no
provider-specific image override is set.

## Environment variables

Most YAML keys have a matching `CRABBOX_*` env override that takes precedence
over both config files. The full list is in
[CLI](../cli.md#environment-variables). Common ones:

```text
CRABBOX_CONFIG                  explicit config path (replaces file search)
CRABBOX_COORDINATOR             broker URL
CRABBOX_COORDINATOR_TOKEN       broker user token
CRABBOX_COORDINATOR_TOKEN_COMMAND
                               JSON argv array that prints a fresh broker bearer token
CRABBOX_COORDINATOR_ADMIN_TOKEN broker admin token (also CRABBOX_ADMIN_TOKEN)
CRABBOX_ACCESS_CLIENT_ID        Cloudflare Access service-token id
CRABBOX_ACCESS_CLIENT_SECRET    Cloudflare Access service-token secret
CRABBOX_PROVIDER                default provider
CRABBOX_TARGET                  default target OS
CRABBOX_ARCH                    default architecture: amd64 or arm64
CRABBOX_OS                      default OS image
CRABBOX_PROFILE                 default profile
CRABBOX_DEFAULT_CLASS           default machine class
CRABBOX_SERVER_TYPE             explicit provider type
CRABBOX_IDLE_TIMEOUT            idle timeout
CRABBOX_WARMUP_KEEP             warmup retention default (true | false)
CRABBOX_CLAIMS_AUTO_PRUNE        prune eligible old local claims after successful stop/release (true | false; default true)
CRABBOX_TTL                     lease TTL (default 30m)
CRABBOX_MAX_TTL                 direct-provider ceiling (default 4h; at most 24h)
CRABBOX_NETWORK                 network mode
CRABBOX_OWNER                   usage owner override
CRABBOX_ORG                     usage org override
```

`claims.autoPrune: false` disables automatic local-claim maintenance in YAML;
`CRABBOX_CLAIMS_AUTO_PRUNE` overrides it. Maintenance runs only after successful
explicit stop/release, with a five-second budget and a daily completion stamp.
See [`claims prune`](../commands/claims.md#prune) for eligibility and manual use.

Provider credentials live outside the Crabbox env namespace where the provider
SDK or CLI already defines them:

```text
HCLOUD_TOKEN / HETZNER_TOKEN
AWS_PROFILE / AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY / AWS_SESSION_TOKEN
AZURE_TENANT_ID / AZURE_CLIENT_ID / AZURE_CLIENT_SECRET / AZURE_SUBSCRIPTION_ID
GOOGLE_APPLICATION_CREDENTIALS / GOOGLE_CLOUD_PROJECT
CRABBOX_PROXMOX_TOKEN_ID / CRABBOX_PROXMOX_TOKEN_SECRET
CRABBOX_AZURE_DYNAMIC_SESSIONS_TOKEN
DAYTONA_API_KEY / DAYTONA_JWT_TOKEN / DAYTONA_ORGANIZATION_ID
SEMAPHORE_API_TOKEN / CRABBOX_SEMAPHORE_TOKEN
E2B_API_KEY / CRABBOX_E2B_API_KEY
MODAL_TOKEN_ID / MODAL_TOKEN_SECRET
```

## What belongs where

| Setting | User config | Repo config | Profile | Notes |
|:--------|:------------|:------------|:--------|:------|
| `broker.url` and `broker.token` | yes | yes | no | Prefer user config; repo endpoint/auth must come from the same source or be explicitly approved. |
| `provider`, `class`, `architecture`, `serverType` | optional default | yes | yes | Per-repo defaults; profiles for lanes. |
| `sync.exclude`, `sync.fingerprint`, `sync.baseRef` | no | yes | yes | Lives with the repo. |
| `env.allow` | no | yes | yes | Repo decides what is safe to forward. |
| Per-user SSH key path | yes | no | no | Personal preference. |
| `aws.region`, `aws.ami` | optional | yes | yes | Repos can pin region. |
| Tailscale tags and template | yes | yes | yes | Both layers can set this. |
| Profiles | yes | yes | n/a | Either layer can define profiles. |

Rule of thumb: anything other repos should inherit when they clone goes in repo
config; anything tied to one operator's machine goes in user config.

## Validation

The CLI validates config eagerly while loading it:

- `parseNetworkMode` rejects `--network` values outside `auto|tailscale|public`;
- `validateNetworkConfig` requires well-formed `tailscale.tags` when
  `tailscale.enabled` is true and rejects managed Tailscale provisioning on
  non-Linux targets, on Blacksmith, and on static providers;
- `validateTargetConfig` rejects unsupported `target`/`windows.mode`
  combinations and provider-specific target requirements;
- `validateRequestedCapabilities` rejects `--desktop`, `--browser`, or `--code`
  for providers whose `Spec.Features` does not list the matching feature flag;
- `crabbox doctor` runs a richer set of checks against config, network
  reachability, and SSH keys.

When validation fails, `crabbox` exits with code 2 and a message that names the
offending field.

Related docs:

- [CLI](../cli.md)
- [config command](../commands/config.md)
- [doctor command](../commands/doctor.md)
- [Sync](sync.md)
- [Provider Reference](../providers/README.md)
- [Capacity and fallback](capacity-fallback.md)
- [Network and reachability](network.md)

## Contributor wiring

Vercel Sandbox is the pilot for generated mechanical config wiring. Its concrete
Go config type is the single description for YAML, env, defaults, and flags;
provider validation and credential policy remain explicit. See
[Typed provider config](../refactor/typed-provider-config.md) for the design,
preserved presence/precedence behavior, regeneration checks, and field recipe.

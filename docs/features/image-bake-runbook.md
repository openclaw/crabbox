# Image Bake Runbook

Read this when you:

- bake a new AWS image (AMI) for Crabbox leases;
- promote or roll back the default AWS image;
- prepare a desktop or browser image for UI QA;
- decide whether some state belongs in the image or in a warm lease.

This runbook is for trusted operators. Image commands require coordinator admin
auth (`configuredAdminCoordinator`) and create provider-side artifacts that cost
money until you clean them up.

## How image selection works

Crabbox boots a lease from a provider image. For AWS, `crabbox image promote`
registers an AMI as the default for a given **target**, **architecture**, and
**region**, so ordinary brokered leases pick it up automatically. Promotions are
scoped: a macOS promotion is only selected by `target=macos` leases and never
replaces the Linux or Windows default.

When capacity fallback changes regions, the coordinator selects that region's
promotion or its stock image. A missing automatic promotion also falls back
once to stock. Stock runners use the normal bootstrap and may take longer to
prepare. Stock AWS Ubuntu 26.04 amd64 runners install Ubuntu's Bubblewrap and
check a read-only sandbox with an isolated network as the runner user before
marking the workspace ready. Image capability requirements still require a
matching promoted image.
Explicit AMIs and checkpoint snapshots retain their requested image source.

Two ways to point a lease at a specific image during testing:

- Set the provider override env var, for example `CRABBOX_AWS_AMI=ami-...`, to
  boot one candidate without touching the promoted default.
- Promote the AMI so every matching brokered lease uses it.

The lifecycle below moves stable setup *into* the image and keeps per-lease
bootstrap small, which is what produces fast boots.

## Qualify an image for shared promotion

The coordinator can require a protected builder's signed capture and candidate-test
statement before the first shared write. AWS and Azure have separate rollout controls.
Install the reader first. Enable a provider only after its private issuer can deliver
evidence for **every** production bake route and the retained images needed for rollback.

| Production route | Evidence available before first promotion | Private issuer handoff |
| --- | --- | --- |
| AWS Linux, ordinary or measured | Dedicated source capture and full explicit-candidate smoke. Measured mode also completes the candidate cohort. | Supply the capture and candidate evidence before CAS promotion. The promoted cohort and promotion receipt come later. |
| AWS Windows | Dedicated source checkpoint and fresh Windows candidate smoke | Verify the actual base for the selected Windows version and the checkpoint source lease. |
| AWS macOS | AMI from the prepared source and candidate smoke on the selected host type | Verify source ownership, approved base, distinct instance and lease, and exact host type. |
| Azure Linux or Windows | Native OS disk snapshot and an explicit fresh candidate fork on the matching VM size | The private builder must establish source and candidate evidence. Bind both the ARM path and the snapshot unique ID. |

The AWS wrappers accept an optional local executable in `CRABBOX_IMAGE_ADMISSION_HOOK`.
It runs after the successful candidate tests and before the first promotion. Arguments
are provider, target, region, image ID, source lease ID, and candidate lease ID. These
are lookup coordinates. The protected attester must independently verify its evidence.
The hook returns success after the record is available to the reader. A nonzero exit
uses the normal failed-bake cleanup. The stock hosted publisher does not provision an
issuer or hook. Keep AWS in the reader-only stage until the protected publisher or
an independent private attester can complete that handoff for all three targets.
For Azure, complete the handoff before invoking ordinary snapshot promotion.

### Build authority and evidence format

The deployment owner pins the raw 32-byte Ed25519 public key of an authority dedicated
to approving shared bakes for that provider. Keep its signing capability outside the
guest, tenant project, and coordinator API. The authority must authenticate the approved
builder workflow, revision and run, verify exclusive use of a newly allocated builder
from identified stock or an independently qualified immutable parent, follow the
capture from that exact builder to the provider object, and verify the full successful
smoke in a distinct newly allocated instance and lease booted from the exact candidate.
Do not issue a record solely from an owner label, checkpoint pin, smoke output, or
the inputs to the hook. The isolated retained qualification workflow can supply boot
evidence. It never supplies the original capture provenance. The isolated mint
workflow removes its own candidate on teardown.

A record contains `statement` (a UTF-8 JSON string) and `signature` (base64 of the
Ed25519 signature over the exact bytes of that string). The statement fields are:

- `schema` = `crabbox.dedicated-image-bake.v1`, `builderRun` identifies the protected
  run, `sourceUse` = `exclusive-new-builder`, `sourceBase` = `stock` or
  `qualified-parent`, and `candidateTest` = `fresh-explicit-full-smoke`.
- `sourceSha` (full Git SHA), `capsuleSha256`, `baseImageDigest`,
  `captureEvidenceDigest`, and `smokeEvidenceDigest` bind the reviewed inputs,
  immutable base, original capture evidence, and fresh-candidate evidence.
- `sourceLeaseDigest`, `sourceInstanceDigest`, `leaseDigest`, and `instanceDigest`
  are lowercase SHA-256 hex over the exact source and candidate identifiers respectively.
  `qualifiedAt` is the time of the successful candidate qualification.
- `provider`, `region`, `resourceID`, `immutableID`, `target`, `architecture`,
  and Linux `os` identify the object and selection scope. Include `serverType` for
  Azure and macOS. AWS requires `accountID` and every backing snapshot in
  `snapshots`. For Azure use the snapshot unique ID as `immutableID`.

Validate a signed record offline with Node from `.node-version`. The first file
contains the deployment-approved public key in standard base64. Keep the output private.

```sh
node scripts/shared-image-qualification.mjs approved-key.txt signed-bake.json > private-records.json
```

The output is Workers KV bulk-input format. The lookup key is the SHA-256 of the
UTF-8 JSON array `[provider,region,resourceID]` without whitespace (lowercase the
Azure ARM path). A protected writer owns the private namespace. The coordinator
only looks up individual records. Allow for Workers KV propagation before promoting.
For a small retained set or a Node deployment, put the envelope objects directly in
the policy's `records` object indexed by the same keys. Inline mode reads only that
object. Size it within the deployment binding limit.

### Roll out and roll back

1. Provision the private reader. For the managed Cloudflare deploy, the optional
   coordinator environment secret `CRABBOX_SHARED_IMAGE_NAMESPACE_ID` binds the
   existing namespace. Provisioning it alone preserves current producer behavior.
2. Verify the issuer and its protected inputs privately. Backfill only images with
   original authorized capture provenance and fresh candidate proof. Inventory existing
   defaults, aliases, variants and in-flight CAS receipts. Finish in-flight rollbacks
   before cutover. Existing catalog selections continue working. Explicitly retire
   unwanted shared roles.
3. Enable AWS or Azure using the corresponding coordinator secret
   `CRABBOX_AWS_SHARED_IMAGE_ADMISSION` or `CRABBOX_AZURE_SHARED_IMAGE_ADMISSION`,
   JSON with `issuerKey` and optional `records`. Node uses the same environment
   bindings with inline records. An enabled provider rejects missing, unreadable,
   mismatched, or unsigned evidence before publication or AWS FSR. The isolated
   qualification deployment needs neither production policy nor production records.
4. Keep the rollback images' evidence available. A captured receipt binds its original
   aliases. A legacy receipt without this binding needs explicit CAS promotion of the
   qualified previous image or a CAS clear to stock. Retirement and private checkpoint
   forks remain available. Qualification for an immutable object has no age cutoff.
   Withdraw a record to prevent new admissions or restores after propagation, or
   replace the pinned issuer to revoke its authority. Retire existing catalog roles
   separately when withdrawing an image from selection.

## What to bake (and what not to)

Bake **machine capabilities** that are stable across runs:

- current OS security updates;
- SSH, Git, rsync, curl, jq, and the readiness helpers;
- TigerVNC / slim XFCE for resize-capable desktop leases;
- Chrome or Chromium for browser leases;
- `ffmpeg`, `ffprobe`, `scrot`, `xdotool`, and other capture helpers;
- Node 24, npm, corepack, pnpm;
- Docker Engine plus the Compose and buildx plugins where the platform supports
  them;
- build-essential, Python, and common native-addon headers;
- empty cache directories such as `/var/cache/crabbox/pnpm`.

Never bake **scenario state**:

- secrets, tokens, or provider credentials;
- browser profiles, cookies, chat/OAuth sessions, or login state;
- source checkouts, `node_modules`, `dist`, PR artifacts, screenshots, or
  videos;
- operator notes or one-off debugging files.

Bake OS patches, developer tools, Docker, browser bits, cache directories,
service enablement, and first-run suppression. Leave repository checkouts,
lockfile-specific installs, login state, and secrets to the warm lease.

## Naming

Use names that make owner, purpose, target, architecture, and UTC bake time
human-auditable in the AWS console:

```text
crabbox-linux-desktop-browser-YYYYMMDD-HHMM
crabbox-linux-devtools-YYYYMMDD-HHMM
crabbox-windows-devtools-YYYYMMDD-HHMM
crabbox-macos-arm64-YYYYMMDD-HHMM
```

## Bake a Linux candidate AMI by hand

The steps below are the manual path. For generic developer images, prefer the
guarded wrapper in [Developer-image wrappers](#developer-image-wrappers).

### 1. Warm a source lease

```bash
crabbox warmup \
  --provider aws \
  --class standard \
  --desktop \
  --browser \
  --ttl 2h \
  --idle-timeout 30m
```

Capture the lease id from the output and use the canonical `cbx_...` id for
image commands, not only the friendly slug.

### 2. Verify the source lease

```bash
crabbox run \
  --provider aws \
  --id <cbx_id> \
  --no-sync \
  --shell -- \
  'set -euo pipefail
   command -v ssh
   command -v git
   command -v rsync
   command -v jq
   command -v node
   command -v pnpm
   command -v ffmpeg
   command -v scrot
   command -v Xtigervnc
   command -v tigervncpasswd
   command -v google-chrome || command -v chromium || command -v chromium-browser
   test -d /work/crabbox
   sudo mkdir -p /var/cache/crabbox/pnpm
   sudo chmod 1777 /var/cache/crabbox /var/cache/crabbox/pnpm'
```

### 3. Create the candidate image

```bash
crabbox image create \
  --id <cbx_id> \
  --name crabbox-linux-desktop-browser-YYYYMMDD-HHMM \
  --wait \
  --json
```

`--wait` polls until the provider image reports `available` (timeout
`--wait-timeout`, default 45m); `--no-reboot` is on by default to avoid
rebooting the source AWS instance during AMI capture. Keep the JSON output and
record at least the AMI id, name, source lease id, creation time, and operator.

## Smoke the candidate before promotion

Boot the candidate explicitly with the provider image override:

```bash
CRABBOX_AWS_AMI=ami-1234567890abcdef0 \
crabbox warmup \
  --provider aws \
  --class standard \
  --desktop \
  --browser \
  --ttl 30m \
  --idle-timeout 10m
```

Run a smoke on the candidate:

```bash
crabbox run \
  --provider aws \
  --id <candidate-cbx_id-or-slug> \
  --no-sync \
  --shell -- \
  'set -euo pipefail
   echo image-smoke-ok
   uname -srm
   command -v node
   command -v pnpm
   command -v ffmpeg
   command -v scrot
   command -v google-chrome || command -v chromium || command -v chromium-browser
   test -d /work/crabbox'
```

For desktop or browser images, also capture a real desktop proof:

```bash
crabbox screenshot --provider aws --id <candidate-cbx_id-or-slug> --output /tmp/crabbox-image-smoke.png
```

Do not promote if SSH readiness, browser startup, screenshot capture, or any
tool check fails.

## Promote

Promote only after a candidate smoke passes:

```bash
crabbox image promote ami-1234567890abcdef0 --json
```

Then confirm a normal brokered lease, with no override, uses the promoted image:

```bash
crabbox warmup \
  --provider aws \
  --class standard \
  --desktop \
  --browser \
  --ttl 30m \
  --idle-timeout 10m

crabbox run \
  --provider aws \
  --id <new-cbx_id-or-slug> \
  --no-sync \
  --shell -- \
  'echo promoted-image-smoke-ok && command -v ffmpeg && command -v node'
```

Keep the previous promoted AMI available until at least one normal brokered
lease and one relevant QA lane pass on the new image.

When promoting an AMI that was **not** created through `crabbox image create`,
pass the scope explicitly so it lands in the right slot — for example
`--target macos --region us-east-1`, plus `--architecture` and `--type` when the
provider cannot infer them. Use `--os` to scope a promoted Linux AMI to a
portable selector such as `ubuntu:26.04`.

## Roll back

For transactional publisher runs, restore the exact captured aliases from the
promotion receipt:

```bash
crabbox image promote ami-failed --restore-receipt promotion.json --json
```

Run the normal brokered smoke again. Do not delete the failed AMI immediately;
keep it long enough to inspect tags, logs, and source-lease details.

## Cleanup

Promotion does not delete old AMIs or EBS snapshots. Cleanup is a provider
operator task:

- keep the current promoted AMI;
- keep the previous known-good AMI until the new one has real QA proof;
- deregister stale failed or candidate AMIs after investigation, e.g.
  `crabbox image delete <ami-id> --provider aws --region <region>`;
- delete their orphaned EBS snapshots in the AWS account.

Do not treat Crabbox coordinator state as the source of truth for old image
storage costs. Check AWS directly.

## Fast Snapshot Restore (cold-start tuning)

An AMI alone is not always enough for low cold-start variance on AWS. EBS
snapshots hydrate lazily by default, so new regions or availability zones can
still pay first-read penalties. For hot lanes:

- keep launch capacity in the same region as the promoted AMI;
- track the wrapper timing logs (below);
- enable AWS Fast Snapshot Restore (FSR) on the backing snapshots only in the
  availability zones where the image must boot immediately.

Enable FSR at promotion time, or check status afterward:

```bash
crabbox image promote ami-1234567890abcdef0 \
  --fast-snapshot-restore \
  --fsr-az us-west-2a \
  --fsr-az us-west-2b \
  --json

crabbox image fsr-status ami-1234567890abcdef0 --region us-west-2 --json
```

FSR is AWS-only. Treat snapshot warmup as a separate provider-cost decision; do
not enable it casually for every candidate.

## GitHub Actions publication

Merging an installer or image-wrapper change updates the source recipe only. It
does not create or promote an AWS image. Actual publication is a successful
`Publish Developer Image` workflow run, which executes the same source smoke,
candidate smoke, promotion, and promoted-image smoke described below.

For Linux, the wrapper also runs `scripts/prepare-aws-linux-boot.sh` before
capturing the candidate. It configures cloud-init's temporary `dhcpcd` client
to send its first DHCP request without a randomized delay. A systemd image
preflight overlaps the builder capability probes with cloud-init so their cold
disk reads can finish earlier. Per-lease bootstrap still performs the complete
manifest and capability verification, including a pip-enabled virtual
environment; the preflight supplies no reusable readiness attestation. SSH
host-key generation, host trust, and the per-boot workspace marker keep their
existing ordering and checks. These changes require rebuilding the image and
any checkpoints that should inherit them; installing a newer CLI alone does
not update an existing image or checkpoint.

Configure the `image-publisher` GitHub environment with:

- the `CRABBOX_COORDINATOR` environment variable;
- the `CRABBOX_COORDINATOR_ADMIN_TOKEN` environment secret;
- `CRABBOX_ACCESS_CLIENT_ID` and `CRABBOX_ACCESS_CLIENT_SECRET` environment
  secrets when the coordinator is behind Cloudflare Access.

Add required reviewers to that environment so paid image creation and
fleet-wide promotion need explicit administrator approval.

Before publishing, dispatch `Verify Image Publisher Auth` from the protected
default branch to check the existing environment credential without creating
leases, building images, or changing the fleet:

```bash
gh workflow run image-publisher-auth-check.yml --ref main
```

The check retains the `image-publisher` approval rules, including independent
approval when self-review is disabled. It requires `CRABBOX_COORDINATOR` to be
exactly `https://crabbox.openclaw.ai`, makes one read-only `/v1/whoami` request,
and fails unless the response confirms administrator access. It never follows
redirects or retries; the request has a 10-second deadline and 64 KiB response
limit. Logs contain only a fixed result status, HTTP status, recognized auth
kind, and administrator boolean. Success verifies only the current credential,
not image readiness or permission to publish. A pending approval is not auth
proof; inspect the completed verification job before proceeding. HTTP, transport,
or response-validation failures do not by themselves prove that the credential
is invalid; resolve the reported failure before changing credentials.

Dispatch publication one platform at a time from the protected default branch:

```bash
gh workflow run devtools-image-publish.yml \
  --ref main \
  -f target=linux \
  -f linux_os=ubuntu:24.04 \
  -f region=eu-west-1

gh workflow run devtools-image-publish.yml \
  --ref main \
  -f target=windows \
  -f region=eu-west-1

gh workflow run devtools-image-publish.yml \
  --ref main \
  -f target=macos \
  -f region=eu-west-1 \
  -f macos_host=use-existing
```

Linux publication defaults to `linux_os=ubuntu:26.04`; the example explicitly
selects Ubuntu 24.04. The selector applies only to the Linux mint command and
scopes its source, candidate, and promoted proof leases, promotion, and receipt
rollback. Windows and macOS commands do not receive this Linux selector.
Existing explicit image overrides still take precedence; requesting an OS does
not prove the guest's actual OS or qualify the image.

Use `macos_host=allocate` only when no suitable EC2 Mac Dedicated Host is
available. Unmeasured publication uploads its complete mint logs and macOS
lifecycle evidence as a 30-day diagnostic Actions artifact. These diagnostics
are not sanitized public proof. Measured Linux publication initializes one
fixed-path `crabbox-devtools-image-proof/v2` outcome immediately after the
protected checkout, then atomically replaces it after wrapper rollback and
cleanup. The allowlisted outcome uploads on success or failure; private
evidence, receipts, and diagnostics are never copied into the artifact
directory. Candidate failure leaves the default unchanged. Publication is
serialized per target; promotion atomically captures the current scoped
default, and promoted-image smoke failure attempts a compare-and-swap restore.
If another operator promotes a newer image first, rollback fails visibly rather
than overwriting it. Publisher rollback explicitly authorizes retiring the
exact failed catalog revision so capability-aware leases cannot select it;
generic stale compare-and-swap requests leave the catalog unchanged.

### Bake a smaller Linux root disk from stock Ubuntu

A Linux rebuild sizes the source lease to the promoted AMI root minimum so
the replacement image preserves that minimum. Without a usable promotion,
the stock fallback uses normal class sizing. Even if
only 8 GB is used, a 400 GB snapshot cannot boot on a 40 GB disk. To lower that
minimum, start the source lease from owner-verified stock Ubuntu and install
the developer tools again:

```bash
scripts/mint-aws-devtools-image.sh --target linux --stock-source --root-gb 40
# Review the plan, then add --run to perform the paid bake and promotion.
```

For the protected publisher workflow, set the optional `linux_root_gb` input to
`40` (or another integer from 16 through 400). This passes `--stock-source
--root-gb 40` to the Linux wrapper. An empty input keeps the promoted-source
rebuild; Windows and macOS reject a nonempty value. Deploy the coordinator
version supporting Linux image refresh and stock requests before running the
publisher. Unsupported coordinators reject the Linux refresh request before
allocating its source lease.

`--stock-source` supports Linux and Windows. For Linux, `--root-gb` requires
`--stock-source`; Windows may set a source root size without that flag. Invalid
sizes fail before any paid work. Without `--root-gb`, a stock source uses normal
class sizing. Pick enough space for the installer and its temporary files;
16 GB is an accepted input, not a guarantee that the full developer recipe fits.
The source uses the selected `CRABBOX_OS` / `linux_os` Ubuntu version. Stock
selection requires the same coordinator admin authorization as an explicit AMI
and cannot be combined with an explicit AMI, snapshot, or image capability
requirements.

Only the source lease gets these overrides. Candidate and promoted proof
leases, plus all `--measured` baseline/candidate/promoted cohorts, use normal
root sizing. Baseline measurements retain normal image selection. The wrapper
clears ambient `CRABBOX_AWS_STOCK_IMAGE` / `CRABBOX_AWS_ROOT_GB` settings for
proofs, including file-config values via explicit false/zero inputs. A configured
coordinator root override still applies to normal sizing. Source settings and
lease ID are written to the source JSON receipt beside the diagnostic logs;
measured public proof includes the allowlisted requested source settings.
Promotion and rollback receipts still bind the original baseline default.

For a candidate-only qualification, pair `--region-bound` with an explicit
`--region` and `--no-promote`. The source and candidate each use a fixed AWS
lease ID bound to that region before allocation. Both the CLI and coordinator
must support this route. Older versions reject it before creating a lease.
The launcher records each request before warmup and cleans up an acknowledged
allocation even if warmup fails. Inspect any unacknowledged request before retrying.

### Bake Windows Server 2025 from stock

The protected workflow defaults to `windows_os=windows-server:2022`, preserving
the existing promoted-source rebuild. Select 2025 to start the source lease
from Amazon's stock Windows Server 2025 English Full Base AMI:

```bash
gh workflow run devtools-image-publish.yml \
  --ref main \
  -f target=windows \
  -f windows_os=windows-server:2025 \
  -f region=eu-west-1
```

The equivalent wrapper plan is:

```bash
CRABBOX_OS=windows-server:2025 scripts/mint-aws-devtools-image.sh \
  --target windows --stock-source --region eu-west-1 --windows-mode normal
# Review the plan, then add --run to perform the paid bake and promotion.
```

Windows `--stock-source` requires `CRABBOX_OS=windows-server:2022` or
`windows-server:2025`. Only the source receives that selector and
`CRABBOX_AWS_STOCK_IMAGE=1`. The candidate uses the captured AMI explicitly;
the promoted proof uses normal image selection without the source selector.
Do not configure a separate Windows OS selector or AMI override in the
publisher's file config: the final proof must select the promoted image.
All three smokes verify the requested guest build (20348 for 2022, 26100 for
2025), and prep/smoke select the matching `ltsc2022` or `ltsc2025` Server Core
container image. The region guard, exact failed-candidate checkpoint cleanup,
and transactional promotion rollback apply to Windows too.

Windows promotions are scoped by target, architecture, and region, without an
OS-version key. Explicit Windows OS selectors deliberately bypass those
unversioned promotions: `--os windows-server:2022` still selects stock 2022
after a 2025 image is promoted. The default workflow input is a legacy rebuild
mode, not a promise to downgrade a promoted 2025 image to 2022; use the stock
wrapper command with the 2022 selector for that. The stock fallback is Server
2025; unversioned promoted images still take precedence without an explicit
Windows selector. Roll out this fallback change only after live 2025 image
promotion, guest proof, and cleanup have succeeded.

## Developer-image wrappers

For generic AWS Linux and Windows developer AMIs, use the guarded wrapper
instead of hand-running the prep and image commands:

```bash
scripts/mint-aws-devtools-image.sh --target linux
scripts/mint-aws-devtools-image.sh --target windows
```

For an explicit Ubuntu 24.04 Linux plan, use:

```bash
CRABBOX_OS=ubuntu:24.04 scripts/mint-aws-devtools-image.sh --target linux
```

The standalone wrapper leaves existing CLI/config selection unchanged when
`CRABBOX_OS` is unset. When it is set for Linux, promotion and receipt rollback
receive the same explicit `--os`; final proof still uses normal image selection
without a candidate AMI override.

The default is a no-spend plan that prints what it would do and stops. Add
`--run` only when the selected AWS account, region, quotas, and image name are
correct:

```bash
scripts/mint-aws-devtools-image.sh \
  --target linux \
  --region us-west-2 \
  --class standard \
  --type m7i.large \
  --run

scripts/mint-aws-devtools-image.sh \
  --target windows \
  --region us-west-2 \
  --class standard \
  --type m7i.large \
  --windows-mode normal \
  --run
```

The wrapper captures its candidate through `crabbox checkpoint create`, so the
same source/candidate proof works with direct AWS credentials and with an
admin-authenticated broker. Promotion updates broker-managed image defaults;
use `--no-promote` when validating a direct-only AWS configuration.

An explicit region (including `CRABBOX_IMAGE_REGION` or `CRABBOX_AWS_REGION`)
sets `CRABBOX_CAPACITY_REGIONS` to that single region for all lifecycle and
measurement leases. The wrapper clears configured capacity AZ defaults unless
`CRABBOX_CAPACITY_AVAILABILITY_ZONES` is explicitly nonempty. These client hints
cannot disable the broker's additional fallback regions: the coordinator merges
its own region list. Region-checked minting therefore requires coordinator admin
auth to verify the exact lease's recorded region as well as the selected-image
line. Missing or mismatched evidence stops the lease immediately, even with
`--keep-lease`, before preparation, capture, or smoke. Retry when quota/capacity
is available in the requested region, or choose another region explicitly.
Measured runs apply the same check to each retained sample before acceptance.

The captured checkpoint's region must also match before a candidate boots.
On failure before promotion, EXIT cleanup deletes only the checkpoint created
by this invocation using `crabbox checkpoint delete <checkpoint-id> --admin`.
This deregisters its AMI and deletes its backing snapshots through the existing
ownership and use-claim checks; generic `image delete` refuses managed
checkpoint resources. The private `*-candidate-cleanup.json` receipt records
the exact checkpoint, AMI, region, status, and deletion exit code. Deletion
failures are printed prominently and mark measured `cleanupStatus` as failed
without replacing the original mint error. Retry the recorded checkpoint
deletion after resolving the failure. A successful `--no-promote` run retains
its candidate; a promoted image retains the existing receipt-based rollback
and investigation semantics and is never deleted by this cleanup.

Enable FSR for hot lanes that need lower first-boot variance, in the AZs you
actually launch from:

```bash
scripts/mint-aws-devtools-image.sh \
  --target windows \
  --region us-west-2 \
  --type m7i.large \
  --fast-snapshot-restore \
  --fsr-az us-west-2a \
  --fsr-az us-west-2b \
  --run
```

### What the prep scripts install

- **Linux** (`scripts/install-linux-developer-tools.sh`): common CLI/build
  tooling, GitHub CLI, Node 24.22.3, Go 1.27.4, Bun 1.4.5, Rust/Cargo 1.100.1,
  and uv/uvx 0.13.13 on x86_64,
  corepack/pnpm, TruffleHog 3.100.1, Chrome or
  Chromium for browser lanes, desktop/VNC helpers, Docker Engine, Compose,
  buildx, and a small default Docker image set. TruffleHog archives are pinned
  to reviewed SHA-256 digests for amd64 and arm64. NodeSource, Docker, and
  Chrome APT repositories use scoped keyrings whose primary fingerprints are
  checked before installation; primary-key rotations require a reviewed code
  update and a fresh image-bake smoke. Failed TruffleHog, NodeSource, or Docker
  verification stops image preparation; failed Google verification skips
  Chrome and tries the distro Chromium package. The installer explicitly
  installs every `linux-minimal` package (`ca-certificates`, `curl`, `git`,
  `jq`, `openssh-server`, `rsync`, `tmux`, and `util-linux`) plus the generic
  builder packages (`build-essential`, `git-lfs`, `pkg-config`, `python3`, and
  `python3-venv`). The standalone generated readiness producer verifies every
  functional probe, including creating and checking a disposable pip-enabled
  virtual environment, before atomically emitting the strongest supported profile.
- **Managed WSL2 distro bootstrap**: the Linux installer's `--node-only` entrypoint
  provides the same Node/npm baseline (checksum-pinned Node 24.22.3 on amd64).
  It skips image-only Docker, Go, Rust, uv, browser/desktop setup, pnpm activation, and the
  offline pnpm archives; see [AWS targets](../providers/aws.md#targets).
- **Windows** (`scripts/install-windows-developer-tools.ps1`): common CLI/build
  tooling, GitHub CLI, Node 24, corepack/pnpm, TruffleHog 3.100.1, and Windows
  Server container support with Docker Engine. It deliberately avoids Docker
  Desktop because headless image bakes should not depend on a user-session
  desktop app or Docker Desktop licensing. The Chocolatey package, Node MSI,
  TruffleHog archive, and Docker Engine archive are pinned to reviewed SHA-256
  digests and verified before privileged installation or extraction. TruffleHog
  is staged with an `.exe` suffix in the installation directory and moved into
  place only after its pinned version runs successfully. Failed validation logs
  the exit code, both output streams, and any launch error; the existing binary
  remains untouched and the rejected candidate is removed.
- **Windows WSL2**: the shared Windows bootstrap installs the checksum-pinned
  Linux TruffleHog 3.100.1 binary inside the managed WSL distro during environment
  setup.

Linux preparation retains `cloud-init clean --logs --seed` while preserving
the running source's completed initialization. Using the distro's isolated
`/usr/bin/python3`, it requires cloud-init to report `done` and its configured
runtime directory to be on `tmpfs`, outside the cleaned disk cache. Both
existing completion records are atomically copied there with their original
ownership and modes before cleaning. The source can then pass the subsequent
readiness and smoke commands; a new boot must produce its own completion facts.
Missing cloud-init is a no-op. Incomplete initialization, unsafe runtime storage,
or preservation/cleanup errors stop preparation before sync and version output.
Native checkpoint preparation and the wrapper's reboot-enabled capture remain
unchanged.

Windows developer bakes are headless by default for faster boot and fewer
desktop-bootstrap moving parts. Pass `--desktop` only when the image must back
interactive desktop leases. Windows container support can require one reboot
before Docker starts; the wrapper detects the prep script's reboot marker and
reboots the source through the validated command from `crabbox ssh`. This
maintenance connection does not acquire a workspace owner, so reboot cannot
interrupt `crabbox run`'s ownership release. A failed `shutdown` command stops
the bake. Fresh SSH probes must observe the source go down (within
`CRABBOX_IMAGE_REBOOT_DOWN_TIMEOUT`, default 2m) and return (within
`CRABBOX_IMAGE_REBOOT_WAIT_TIMEOUT`, default 25m). The wrapper then settles for
`CRABBOX_IMAGE_REBOOT_READY_SETTLE_SECONDS` (default 180), probes again, and
reruns prep to pull the configured Docker images before source smoke and AMI
capture. Missing either reboot transition fails the bake and triggers cleanup.

Windows prep retries downloads, Chocolatey package installation, pnpm preparation,
and each Docker image pull up to four times, with 30-, 60-, and 120-second waits.
Each successful pull must also pass `docker image inspect`; exhausted retries
stop the bake before source smoke or capture. Native command exit codes are
checked explicitly because Windows PowerShell does not throw on nonzero exits.
The prep script records its current step in
`C:\ProgramData\crabbox\image-prep.step` and uncaught exception details in
`image-prep.error`. On failure the mint reports these files, the child PowerShell
exit code, and the last 200 log lines. A process exit of `-1` (`0xFFFFFFFF`)
does not identify a Docker error or failing statement on its own.

The normal five-minute coordinator-backed stop budget also applies to mint
cleanup. If Windows failure cleanup reports that release was accepted but
observation timed out, the mint preserves the original failure and reports
cleanup as unconfirmed, retaining lease handles and local recovery state.
Use the printed `status --json` command to check progress, then repeat `stop`
to confirm cleanup and remove retained local artifacts. An accepted release
alone never proves termination, and pending cleanup cannot make a successful
mint pass.

### Linux public toolchain archives

The x86_64 recipe installs the checksum-pinned upstream Node 24.22.3 archive,
including its bundled Corepack 0.35.0, at
`/opt/hostedtoolcache/node/24.22.3/x64`. The sibling `x64.complete` marker is
written only after executable checks. This matches the GitHub tool-cache
`$RUNNER_TOOL_CACHE/node/<version>/<architecture>` layout; it does not bind a
runner to that root. Crabbox's GitHub runner defaults to
`$HOME/actions-runner/_work/_tool`, and local Actions uses a disposable
per-lease tools directory. Native GitHub runner registration can copy the
reviewed image slots into its owned default cache before starting the service,
as described below. Completion markers are availability hints, not authentication.

Before cache or network preparation, the pinned Node route checks all six
public aliases: `node`, `npm`, `npx`, `corepack`, `pnpm`, and `pnpx`. It repeats
the check before replacing the image toolcache slot. Each alias must be absent
or an absolute symlink to its same-named binary in
`/opt/hostedtoolcache/node/24.19.0/x64/bin` (the released predecessor) or
`/opt/hostedtoolcache/node/24.22.3/x64/bin` (the current slot), or the preceding
recipe's Node slot; dangling matching
links are allowed. Files, directories, and other link
targets stop the bake with a resolve-before-rebake diagnostic. Relative aliases,
including those from earlier unshipped builder revisions, require operator
resolution rather than automatic ownership inference.

Corepack enables its shims only inside the private staged Node tree. The
installer publishes each public alias using a private temporary symlink and
rename, then prepares the selected pnpm version without running public
`corepack enable`. Existing public `yarn` and `yarnpkg` entries remain untouched.
Each alias replacement is atomic; the six replacements are not one transaction.
Publication replaces accepted 24.19.0 aliases with 24.22.3 links; old managed
trees and cached archives remain intact.

Public archives are retained under `/opt/crabbox/toolchain-archives`:

| Filename | Purpose |
| --- | --- |
| `node-v24.22.3-linux-x64.tar.xz` | Node, npm, and bundled Corepack |
| `pnpm-11.29.0.tgz` | pnpm 11.29.0 |
| `pnpm-12.27.0.tgz` | pnpm 12.27.0 JavaScript wrapper |
| `exe.linux-x64-12.27.0.tgz` | pnpm 12.27.0 native executable for glibc Linux x64 |
| `go1.27.4.linux-amd64.tar.gz` | Complete Go 1.27.4 distribution |
| `bun-v1.4.5-linux-x64-baseline.zip` | Bun 1.4.5 baseline Linux glibc ZIP |
| `bun-v1.4.5-linux-x64.zip` | Bun 1.4.5 optimized Linux glibc ZIP |
| `rust-1.100.1-x86_64-unknown-linux-gnu.tar.xz` | Official standalone Rust/Cargo host distribution |
| `uv-0.13.13-x86_64-unknown-linux-gnu.tar.gz` | uv/uvx Linux glibc release archive |

The SHA-256 Node/Go/Bun/Rust/uv pins and SHA-512 pnpm pins live in the installer's
`toolchain_archive_spec`. Consumers must carry independently reviewed pins,
copy archives into private staging, validate those exact bytes, and extract
fresh trees. Do not authenticate a cached installation by running `--version`,
reading `.complete`, or trusting Corepack's mutable `.corepack` metadata.
No Corepack-packed bundle is provided: any future packed bundle needs its own
trusted digest before import.

For offline Corepack execution, the smoke extracts authenticated pnpm into a
fresh `$COREPACK_HOME/v1/pnpm/<version>` and then creates compatibility metadata.
pnpm 12 also needs the independently verified native archive's `package/pnpm`
installed as `pnpm-native` in that fresh pnpm directory. The consumer's exact
package-manager pin selects execution; these archives do not change the
installer's pnpm default of 11.29.0. Existing `CRABBOX_LINUX_PNPM_VERSION` and
`CRABBOX_LINUX_NODE_MAJOR` overrides remain supported. Other Node majors and
the existing ARM installer route retain the fingerprint-checked NodeSource
path; this recipe does not add an ARM image.

For a nondefault Node major, the installer selects an exact native-architecture
version from that major's fingerprint-checked NodeSource repository. An explicit
`CRABBOX_LINUX_NODE_MAJOR=22` permits replacing an installed Node 24 package with
Node 22; it does not authorize other downgrades or change the default Node 24
route. APT failure or a failed installed-package version, architecture, or
package-owned binary check leaves the owned links and caches intact.

Only after those checks does the installer recheck the aliases identified before
APT and remove only same-name absolute links into the Node 24.19.0 or 24.22.3
toolcache slot, including dangling ones. Operator files, nonmatching symlinks,
and cached archives and trees remain intact. It clears the shell command cache
and checks normal PATH selection before preparing Corepack.
A conflicting operator-provided Node stops the rebake with a PATH diagnostic
rather than being deleted. The alternate toolchain must provide npm and Corepack;
this does not add packaging for newer Node majors.

The mint wrapper applies this archive contract only when its selected prep
script is the bundled Linux builder. It forwards the existing
`CRABBOX_LINUX_NODE_MAJOR` and `CRABBOX_LINUX_PNPM_VERSION` overrides to that
builder and freezes the same Node-major declaration into each smoke. The smoke
checks the guest's Debian package architecture, not the mint host's architecture.
Only Node major 24 on guest `amd64` requires the Node/pnpm archives. Go and Bun
have independent Linux `amd64` contracts, including when the Node major is
overridden. Bun additionally requires glibc. ARM guests and custom prep scripts
retain the existing normal-tool smoke; their success does not qualify the
x86_64 archive recipe. Missing or corrupt archives cannot disable any required
probe for the supported builder. Rust and uv also require glibc Linux `amd64`
and are independent of Node selection.

Rust and uv install under `/opt/crabbox/toolchains/{rust,uv}/<version>/bin`,
with public `rustc`, `cargo`, `rustdoc`, `uv`, and `uvx` links under
`/usr/local/bin`. Existing files or links to other destinations stop preparation
before the tool's cache or installation changes. Rebakes rebuild only their
exact image-owned slots from authenticated bytes. User `.cargo`, `.rustup`,
shell profiles, and existing package-manager installations are not adopted or
rewritten. Rustup, additional Rust targets, and Python downloads are not included.

Rust uses the [official standalone distribution](https://forge.rust-lang.org/infra/other-installation-methods.html),
with only the compiler, Cargo, and host standard-library components installed;
its SHA-256 is pinned from the matching Rust distribution checksum. uv uses the
[official release archive](https://github.com/astral-sh/uv/releases/tag/0.12.19)
and its SHA-256 release-asset digest. The versioned uv cache filename preserves
the original upstream bytes. No mutable installer script runs from the network.

Source, candidate, and promoted smokes check both ordinary runtime PATH and a
fresh extraction of each authenticated archive as a nonroot user. Rust compiles,
tests, and runs a dependency-free Cargo crate offline, then runs a rustdoc test.
uv creates a virtual environment using the existing Python, installs and imports
a local wheel, and executes its console script through `uvx`. These probes use
fresh private homes/caches with package-network access and Python downloads
disabled, and remove their scratch on success or failure. Generic
`linux-minimal`/`linux-builder` readiness and node-only bootstrap are unchanged.

The Scripts CI job repeats this Rust/uv installation and offline smoke in
temporary nonroot-owned tool slots, without changing runner installations or
passing credentials to the tools. Its opt-in test downloads approximately
225 MB of pinned public archives and has a four-minute execution limit inside
a five-minute step. Ordinary local script tests use fixtures and skip this
download; the isolated tool proof does not replace a baked-image smoke.

Go 1.27.4 installs at `/opt/hostedtoolcache/go/1.27.4/x64`, with image-owned
`/usr/local/bin/go` and `gofmt` links. The installer authenticates a private
archive copy and freshly extracts the entire distribution; it never executes
an existing same-version tree to establish trust. The sibling `x64.complete`
marker is written last, after version/architecture, standard-library tests and
a CGO compile/link/run assertion pass. Source, candidate and promoted smokes
repeat those functional checks as nonroot from a new private extraction with
fresh writable build/module caches, `GOPROXY=off` and `GOTOOLCHAIN=local`.
Go 1.27.1 or another version does not satisfy the exact 1.27.4 cache slot.

Before cache or network preparation, and again before changing the Go slot or
marker, both public `go` and `gofmt` paths must be absent or exact same-name
absolute symlinks into the Go 1.27.4 x64 slot, the promoted image's Go 1.27.0
slot, or the preceding recipe's Go 1.27.3 slot. Matching dangling links are
allowed. Files, directories and other targets require operator resolution
before rebaking; a conflict preserves the existing tree, marker and aliases.
Publication uses the same private temporary-symlink replacement as Node,
without treating the pair as one atomic transaction.

Go, Node, Bun, Rust, and uv upgrades recognize only the exact predecessor
slots declared in the installer. Existing older migration slots remain allowed;
unrelated files and symlinks still stop the bake. Predecessor executables are
never run to establish trust, and their cached archives and trees remain intact.

The bundled builder retains both Bun 1.4.5 x64 ZIPs on glibc Linux `amd64`,
independently of the Node-major override. Their versioned cache filenames do
not change the upstream ZIP bytes. After Node and Go setup, the baseline
executable is installed at
`/opt/crabbox/toolchains/bun/1.4.0/linux-x64-baseline/bun`, with a private
`bunx -> bun` link beside it. `/usr/local/bin/bun` and
`/usr/local/bin/bunx` are absolute links to those same-name backing paths. The
baseline remains the generic image default even when the build guest supports
AVX2 because a subsequent guest may have a different CPU. The optimized
executable is run only when every visible CPU in that guest's `/proc/cpuinfo`
exposes both AVX and AVX2. Absent or incomplete CPU evidence keeps baseline
execution.

Bun installation downloads the pinned original archive only on a cache miss.
A present corrupt archive, symlink, malformed ZIP, or malformed cache root is a
hard error, not permission to download a replacement. Each extraction uses a
fresh private copy authenticated with its independently pinned SHA-256 first.
Before modifying archives, the backing slot, or public aliases, installation
accepts only absent public paths or exact current managed links, including
dangling links. Operator files, directories, and other link targets fail with
a conflict diagnostic and remain unchanged. The unpublished regular `bun` and
relative public `bunx` layout is not migrated.

Repeated installation rebuilds the exact image-owned slot from verified bytes,
including an incomplete slot with absent public aliases. Symlinked directories
in its path are rejected. New image directories and executables are mode 0755
so nonroot users can traverse and execute them; no ownership changes are made.
Neither the installed version nor a marker authenticates cached code. The
aarch64 digest is retained only for pinned fallback compatibility. This producer
does not install or qualify an ARM image, add musl/non-Linux routes, change
custom prep scripts, or integrate a consumer-owned Bun cache.

Each nonroot bundled-builder smoke checks normal-PATH `bun` and `bunx` after
Node and Go setup, then authenticates and freshly extracts both ZIPs. Baseline,
and optimized when the guest supports it, must execute local TypeScript, pass
`bun test`, bundle the TypeScript, and execute the bundle. The proof uses a
private home and dependency-free fixtures with auto-install disabled; `bunx`
executes a local binary with `--no-install`. A missing cache fails this offline
proof even though installation supports a pinned download fallback.

Native GitHub runner registration seeds only `node/24.22.3/x64` and
`go/1.27.4/x64` after configuration and before service start. It reads the
actual `.runner` work folder and `.env` values, including the precedence of
`RUNNER_TOOL_CACHE`, `RUNNER_TOOLSDIRECTORY`, `AGENT_TOOLSDIRECTORY` and
`agent.ToolsDirectory`. Literal `.env` values are not evaluated as shell code.
Only the quiescent, current-user-owned default `_work/_tool` is eligible.
Custom roots, symlinked or foreign/writable paths, existing slots, busy runners,
and externally configured service environments are preserved without seeding.
Unknown ownership or process/service state skips the optimization.

Each missing slot is copied privately and compared against an independently
pinned raw archive, including every file, mode and symlink. Only Node's four
private Corepack shim links (`pnpm`, `pnpx`, `yarn` and `yarnpkg`) are additional
expected entries, each with its exact same-name relative target. Completion alone
does not authenticate the image seed. The destination is an independent,
writable copy; image ownership is not changed and the Runner root is not
redirected. Logs report copied bytes, copy time and total authenticated seeding
time for startup-cost measurement.
Normal upstream cache misses remain writable. Local Actions keeps its private
tools root and existing Go-on-PATH validation; its shim is not an upstream
`setup-go` execution.

Qualification must exercise the real pinned `setup-go` action with exact
`go-version: 1.27.4`, `check-latest: false`, dependency `cache: false` and no
custom download URL, verifying an offline toolchain hit and the native Runner's
effective cache root. Fixture tests do not replace that Linux proof or imply
ARM support, another Ubuntu release's ABI, or successful image publication.

No repository checkout, project dependency tree, credential, or private
package is added to the public archive cache. Existing dependency-cache keys
and hydration behavior are unchanged.

### Tuning the prebake set

```bash
CRABBOX_LINUX_DOCKER_IMAGES='hello-world ubuntu:24.04 node:24.22.3-bookworm'
CRABBOX_WINDOWS_DOCKER_IMAGES='mcr.microsoft.com/windows/servercore:ltsc2022'
CRABBOX_WINDOWS_NODE_VERSION='<version>'
CRABBOX_WINDOWS_NODE_SHA256='<reviewed-64-hex-sha256>'
CRABBOX_WINDOWS_DOCKER_VERSION='<version>'
CRABBOX_WINDOWS_DOCKER_SHA256='<reviewed-64-hex-sha256>'
CRABBOX_LINUX_BROWSER=0
CRABBOX_LINUX_DESKTOP_TOOLS=0
CRABBOX_WINDOWS_INSTALL_DOCKER=0
```

The bundled Node and Docker versions use embedded reviewed digests. Override a
version only together with its matching SHA-256 value; unpaired or malformed
overrides fail before the artifact is downloaded.

### Wrapper behavior

The wrapper defaults to `--class standard` even when an explicit instance type
is given, so bakes do not consume the high-pressure beast class. It proves the
source lease, candidate AMI, and promoted AMI before declaring success unless
`--no-promote` is set, and writes warmup timing logs under
`.crabbox/image-mint-<image-name>-*.log.*` with a per-invocation suffix. Each
warmup prints its exact `log=` path. Candidate proof requires
`source=explicit`; final proof requires `source=promoted` with the exact AMI ID
created by the run. For Linux, the wrapper stages
`scripts/linux-readiness.generated.sh` before preparation, the installer invokes
that standalone producer after installing its packages, and the wrapper reruns
the producer before any image capture. This proves the canonical, root-owned
`/var/lib/crabbox-readiness/linux.json` manifest and emits the legacy
`/var/lib/crabbox/image-ready` marker only after all profile probes pass. A
missing builder capability downgrades the manifest to `linux-minimal`; a missing
minimal capability stops preparation before AMI capture. The authoritative
readiness directory is root-owned even when `/var/lib/crabbox` belongs to the
runtime user; the marker is only a backwards-compatibility hint, written through
a safe same-filesystem rename and verified before capture. Later managed Linux
boots independently rerun the declared probes under a sanitized system PATH
before skipping baseline APT. Use the timing logs to compare provider request,
network readiness, bootstrap, and end-to-end time before and after each bake.

If coordinator admission rejects an acquisition with HTTP 429,
`cost_limit_exceeded`, and a fleet, owner, or org **active lease count** message,
the wrapper retries the same request every two minutes. Each source, candidate,
promoted proof, and measured sample has its own `CRABBOX_IMAGE_CAPACITY_WAIT`
budget (default `45m`, measured from the first rejection). Use whole seconds,
minutes, or hours, such as `600`, `10m`, or `1h`; `0` disables waiting. The final
sleep is shortened to the remaining budget. An accepted attempt may take its
normal provisioning time. Each wait prints the phase, delay, remaining budget,
and diagnostic log path; exhausted capacity preserves the failing exit code and
normal cleanup/rollback. The surrounding workflow timeout still bounds the job.

Spending limits also use `cost_limit_exceeded` but are never retried. Other
errors, failed log writes, and any attempt with evidence of an allocated lease
fail immediately. Active-count admission rejects before publishing a lease or
starting provisioning, so these retries do not add live leases. Rejected logs
are retained as `.capacity-<attempt>` beside the final attempt log.

Linux developer-image acceptance runs the publisher checkout's generated script
with `--verify linux-builder` on source, candidate, and promoted leases. It
requires the canonical trusted manifest and working builder probes without
rewriting evidence. The runtime smoke compiles and executes C, runs npm/pnpm
offline, writes the baked caches, and exercises Docker run, buildx, and Compose
with local images and networking disabled. Docker must work as the runtime user
(or after refreshing its Docker group); root execution cannot satisfy acceptance.
All probe scratch is disposable and cleanup failures remain failures. This adds
no toolchain versions or new desktop/browser package requirements.

Linux source, candidate, and promoted smokes require a nonroot user. After
successful bundled Linux preparation, the wrapper activates the selected pnpm
release as the lease user: the privileged installer only seeds root's Corepack
cache. The existing `CRABBOX_LINUX_PNPM_VERSION` selector is passed unchanged to
Corepack, including tags, ranges, and integrity-qualified versions.

Before image capture, the wrapper records the resolved ordinary `pnpm --version`
outside the checkout, using the lease user's normal home/cache and disabling
Corepack network access for the probe. It also requires `corepack pnpm --version`
to agree, rejecting version disagreement from a shadowing command. Each later
smoke checks that same resolved default offline without reactivating it or
resolving the selector again.
Preparation, capture, or version mismatch failures stop publication and follow
the existing lease cleanup and promotion rollback paths.

This establishes the image user's initial default, not a permanent version lock.
Project `packageManager` pins and existing cached releases remain usable; no
shared Corepack home is introduced. Custom prep scripts and Windows retain their
existing behavior, and the standalone root installer does not configure arbitrary
users. These normal-command checks do not authenticate cached archives or skip
their verification.

For the bundled Node-24/amd64 builder, each smoke additionally revalidates public
archive bytes in private temporary directories. It executes fresh Node and both
pinned pnpm versions, with Corepack network access disabled, installs a local
dependency using `--offline --ignore-scripts`, and loads that dependency. A failed
probe stops the stage; `devtools-smoke-ok` is printed only after the required
checks finish. These offline probes do not replace image-selection,
credential-isolation, rollback, or cleanup qualification.

### Measured Linux publication

Opt in with `--measured --max-p95-runner-total-ms <positive-integer>`.
The workflow exposes the same opt-in as `measured=true` and
`max_p95_runner_total_ms`. It is off by default. Windows, macOS, and the ordinary
three-lease Linux lifecycle do not gain benchmark launches.

The measured plan schedules **12 leases**, not three: three baseline
measurements, three explicit-candidate measurements, three normal
promoted-selection measurements, and the source/candidate/promoted lifecycle
leases. The wrapper prints this plan, the threshold, and the per-lease TTL
before paid work. These are planned successful allocations, not a hard cap:
provider acquisition may retry and add launch attempts. The wrapper does not
enforce an attempt or dollar cap, or estimate prices. Review the extra
allocations and image storage costs before adding `--run`; do not reuse
the separate qualification workflow's three-launch budget.

Choose a positive absolute p95 runner-time cap before the campaign, based on
the operator's acceptance policy. There is no default performance target.
The baseline cohort is evidence-only and does not apply the cap. The explicit
candidate and normal-selection promoted cohorts must both pass it. All three
p95 values are recorded side by side as a descriptive comparison; passing
`bench check` does not establish a speedup or statistical significance.

Measured mode validates the bundled Linux recipe and its exact input hashes
before the first CLI operation. It requires clean source, an explicit region
and instance type, x86_64, desktop/browser capabilities, the bundled prep
script without Linux installer overrides, promotion, and cleanup. Custom prep,
`--keep-lease`, `--no-promote`, and FSR are rejected in this mode.
Set the existing `CRABBOX_OWNER` and `CRABBOX_ORG` selectors for a bounded
administrative lease listing. Before allocation, offline `config show` must
report a managed coordinator with configured user/admin auth, the requested
region, and an empty effective `aws.ami`. Clearing the environment override
does not clear an AMI inherited from config; remove that override first.
Offline config cannot inspect the coordinator's own environment. A
coordinator-side image override is rejected from the first recorded selection,
after stopping that allocation; this is not a no-spend server-side preflight.

Each measurement uses a fresh `run --timing-record`, the same `true` command,
source revision, machine request, region, capabilities, and
`--full-resync --no-hydrate` policy. `--keep --stop-after never --lease-output`
publishes a retained-lease handle before command execution. No `--id` or pool
is supplied. The handle must say `reused=false` and `kept=true`; its lease and
run IDs must match the timing record. The wrapper reads the exact lease from
the existing bounded administrative list, checks actual instance and image
regions, and rejects mixed baseline images or repeated provider instances.
Missing or ambiguous records fail closed; it never guesses a lease from a slug.

The wrapper confirms cleanup with exact-ID `stop` on success or failure before
starting another sample. A failed run keeps its original exit status even if
cleanup also fails. Interruptions recover an already-published retained handle
without waiting for a final timing record. The original runner timing excludes the subsequent evidence
read and cleanup wait, consistently across all cohorts. Warmup timings are not
benchmark samples, and a `--cold` label alone is not evidence of fresh acquisition.
Admission-capacity waits also stay outside runner totals: each retry starts a
fresh CLI invocation. Rejected attempts without a lease are moved out of the
cohort's timing store into `.capacity-<attempt>.timing.jsonl` diagnostics before
retrying, so they neither count as samples nor inflate the timing distribution.
Existing `bench report` owns all three timing distributions. `bench check`
enforces the predeclared p95 policy only for candidate and promoted cohorts.
Missing, mixed, reused, or insufficient observations block promotion; measured
`0ms` sync remains valid.

Candidate lifecycle cleanup and all candidate measurements finish before
transactional promotion. The original promotion receipt remains unchanged.
The baseline image is reconciled with the receipt's captured previous default
before the post-promotion smoke and again before final acceptance.
The normal-selection path clears the environment AMI override, and
all promoted measurements must prove the new image was selected normally.
Rollback remains armed through the final measurements and outcome projection.
Failure attempts the existing receipt-based restore and exact failed catalog
revision retirement, retaining the original failure status. A concurrent
newer promotion causes visible CAS rejection, never an overwrite.

The public `manifest.json` contains only fixed state labels, source,
recipe/policy and opaque promotion-binding digests, numeric counts and
measures, selection states, rollback/cleanup states, and the exit code.
`plannedLeaseCount` is the campaign plan, not an observed provider-attempt
count. The baseline records evidence with `policyApplied=false`; only candidate
and promoted cohorts can report a passed policy. Failed and incomplete
campaigns retain the last strictly validated partial cohorts without exposing
raw errors. Raw records, command text, paths, image/lease identities, provider
metadata, promotion receipts, handles, reasons, and diagnostic logs remain in
the private runner directory and are not uploaded. Full config and
administrative listings are never logged or persisted.

Run the first measured publication as a supervised pilot. The wrapper finalizer
can restore a captured promotion and publish the final outcome after ordinary
errors, `SIGINT`, or `SIGTERM`, but it cannot run after runner loss or
`SIGKILL`. In that case the initialized outcome remains conservative; inspect
the private operator evidence, verify the current promoted default, and use the
captured receipt for an explicit compare-and-swap rollback before retrying.

## macOS images

macOS images use the same `crabbox image create` command, but the source lease
must be an AWS EC2 Mac lease on an allocated Dedicated Host. The host lifecycle
adds extra IAM, quota, and scrubbing constraints, so prefer the guarded scripts.

### Inspect and allocate hosts

```bash
crabbox admin hosts offerings --provider aws --target macos --region eu-west-1 --type mac2.metal
crabbox admin hosts quota --provider aws --target macos --region eu-west-1 --type mac2.metal
crabbox admin hosts list --provider aws --target macos --region eu-west-1
```

If no suitable host is available, dry-run an allocation first:

```bash
crabbox admin hosts allocate \
  --provider aws \
  --target macos \
  --region eu-west-1 \
  --type mac2.metal \
  --dry-run
```

### Resolve IAM before paid allocation

If dry-run reports `UnauthorizedOperation`, update the coordinator AWS identity
with the EC2 Mac host lifecycle policy (see [admin hosts](../commands/admin.md#hosts))
before the real allocation. Confirm the caller identity and print the combined
policy:

```bash
crabbox admin providers identity --provider aws --region eu-west-1 --json > /tmp/crabbox-provider-identity.json
crabbox admin providers policy --provider aws --target macos > /tmp/crabbox-macos-image-policy.json
crabbox admin hosts policy --provider aws --target macos

scripts/apply-macos-image-iam-policy.sh \
  --identity /tmp/crabbox-provider-identity.json \
  --policy /tmp/crabbox-macos-image-policy.json \
  --profile auto
```

The apply helper dry-runs first. With `--profile auto` it scans local AWS
profiles and selects the one whose account matches the coordinator account. Once
the dry-run targets the right account and target, attach the combined policy and
rerun the preflight:

```bash
scripts/apply-macos-image-iam-policy.sh \
  --identity /tmp/crabbox-provider-identity.json \
  --policy /tmp/crabbox-macos-image-policy.json \
  --profile <aws-profile> \
  --apply
```

For assumed-role identities, attach the policy to the underlying role name from
the ARN, not the session name. `admin providers identity --provider aws --json`
includes `policyTarget.type` and `policyTarget.name` when Crabbox can derive the
IAM attachment target from the ARN.

The host policy only unblocks Dedicated Host allocation and release. The full
paid lifecycle also needs the baseline AWS provider permissions in
[Infrastructure](../infrastructure.md#aws-ec2) for key pairs, security groups,
macOS `RunInstances`, AMI creation, candidate boot, promotion, snapshot cleanup,
and lease termination. Print the baseline policy with
`crabbox admin providers policy --provider aws`, or the combined provider plus
Dedicated Host policy with `crabbox admin providers policy --provider aws --target macos`.

### No-spend audit bundle

For a single artifact bundle covering identity, IAM policy, quota, allocation
dry-run, profile matching, and quota-request dry-run evidence:

```bash
scripts/macos-coordinator-remediation-audit.sh --region eu-west-1 --type mac2.metal --profile auto
```

The audit writes `summary.json` with `blocked` or `ready-for-paid-smoke`,
artifact-relative evidence paths, blocker names, and exact remediation commands.
After IAM clears, the next useful no-spend blocker is host quota — confirm it
with `crabbox admin hosts quota ...` before any real allocation.

### End-to-end lifecycle smoke

```bash
scripts/macos-image-lifecycle-smoke.sh
```

By default it runs host offering/list/dry-run checks and stops before paid
allocation or lease creation. It continues only when the dry-run JSON reports at
least one availability zone with `ok: true`. Opt in to the paid lifecycle
explicitly:

```bash
CRABBOX_MACOS_ALLOCATE=1 \
CRABBOX_MACOS_PROMOTE=1 \
scripts/macos-image-lifecycle-smoke.sh
```

When allowed to run paid work, the script warms a macOS desktop lease, verifies
SSH/sync/VNC prerequisites and a developer toolchain (Apple developer tools
directory, a macOS SDK via `xcrun`, Swift, Homebrew, Node/npm/corepack/pnpm,
Python 3), starts WebVNC, waits for the portal bridge to report
`connected=true`, collects desktop artifacts, creates a candidate AMI with a
rebooting capture, boots and smokes the candidate, then promotes and smokes the
promoted image when `CRABBOX_MACOS_PROMOTE=1`.

Toolchain gating defaults to Command Line Tools-compatible checks; set
`CRABBOX_MACOS_REQUIRE_XCODE=1` for SwiftPM, app, or SDK lanes that need
Xcode.app. For `mac2*` families the defaults are macOS 14+ and Swift tools 6.0+;
for newer `mac-m*` families the defaults are macOS 15+ and Swift tools 6.2+.
Tune with `CRABBOX_MACOS_REQUIRED_MAJOR` and `CRABBOX_MACOS_REQUIRED_SWIFT_TOOLS`.
Tune the WebVNC bridge wait with `CRABBOX_MACOS_WEBVNC_WAIT_TIMEOUT`,
`CRABBOX_MACOS_WEBVNC_WAIT_INTERVAL`, and the post-start grace period with
`CRABBOX_MACOS_WEBVNC_START_GRACE`.

EC2 Mac Dedicated Hosts have provider-side billing and release constraints. The
script stops each lease's local WebVNC daemon before cleanup, waits for the host
to return to `available` between macOS boots, and releases the host only when
`CRABBOX_MACOS_RELEASE_HOST=1`. Host release is honored for source-only,
candidate-only, and promoted-image runs, but it refuses to release a
pre-existing host unless `CRABBOX_MACOS_RELEASE_EXISTING_HOST=1` is also set.

Every run writes `.crabbox/macos-image-smoke/<image-name>/summary.json` with the
current phase, host id, lease ids, AMI id when available, blocker remediation
commands, and artifact paths, and preserves baseline policy, host
offering/list/dry-run, allocation, image create/promote, host wait, warmup, and
WebVNC evidence under the run's `evidence/` directory. Override the location with
`CRABBOX_MACOS_ARTIFACT_DIR`.

### Operator-specific source prep

If the source lease needs setup before smoking, pass a local prep script:

```bash
CRABBOX_MACOS_SOURCE_PREP_SCRIPT=scripts/install-macos-developer-tools.sh \
CRABBOX_MACOS_ALLOCATE=1 \
scripts/macos-image-lifecycle-smoke.sh
```

The bundled prep script (`scripts/install-macos-developer-tools.sh`) keeps the
image generic: it verifies Command Line Tools by default, or selects an
installed `/Applications/Xcode*.app` developer directory when
`CRABBOX_MACOS_REQUIRE_XCODE=1`. It installs Homebrew when missing, installs
common developer packages (Git, GitHub CLI, jq/yq, ripgrep, fd, ShellCheck,
shfmt, Python, Node 24, pnpm via corepack), installs TruffleHog 3.100.1 from a
reviewed SHA-256-pinned archive, and creates `/usr/local/bin` shims so non-login
SSH commands find those tools after the AMI boots. It does not download Xcode —
install Xcode in a private prep hook first if the base image lacks it. Do not
put Apple credentials, download tokens, or private package mirrors in this
repository or in baked images.

### Generic developer-tools wrapper

```bash
scripts/mint-macos-devtools-image.sh
```

The default is no-spend: it runs coordinator, IAM, offering, quota, host list,
and allocation dry-run checks, writes the lifecycle summary, and stops before
lease creation. The wrapper is stricter than the generic lifecycle: it defaults
to `mac-m4.metal`, macOS 15+, Swift tools 6.2+, and full Xcode.app via
`CRABBOX_MACOS_REQUIRE_XCODE=1`. For an older CLT-only image set
`CRABBOX_MACOS_TYPE=mac2.metal`, `CRABBOX_MACOS_REQUIRED_MAJOR=14`,
`CRABBOX_MACOS_REQUIRED_SWIFT_TOOLS=6.0`, and `CRABBOX_MACOS_REQUIRE_XCODE=0`.

Mint from an already available host, or allow paid allocation when none exists:

```bash
scripts/mint-macos-devtools-image.sh \
  --region us-west-2 \
  --type mac-m4.metal \
  --use-existing

scripts/mint-macos-devtools-image.sh \
  --region us-west-2 \
  --type mac-m4.metal \
  --allocate
```

The wrapper sets `CRABBOX_MACOS_SOURCE_PREP_SCRIPT` to
`scripts/install-macos-developer-tools.sh`, names images with the
`crabbox-macos-devtools-<timestamp>` prefix, promotes the AMI after candidate
proof, and keeps checkpoint fork proof on by default. Use `--no-promote` for a
candidate-only run, `--no-checkpoint` to skip checkpoint fork proof, and
`--release-host` only when the AWS Dedicated Host can be released safely. Even
with an available host, the script stops after preflight unless
`CRABBOX_MACOS_RUN=1` or `CRABBOX_MACOS_ALLOCATE=1` is set.

Stopping or terminating an EC2 Mac instance starts the AWS host scrubbing
workflow. The script waits up to `CRABBOX_MACOS_HOST_WAIT_TIMEOUT` (default `5h`,
because Apple silicon scrubbing can take up to 4.5 hours) before each next macOS
boot; override `CRABBOX_MACOS_HOST_WAIT_INTERVAL` to change the poll interval.

### Manual macOS bake (advanced)

To force allocation and warm a Mac lease directly:

```bash
crabbox admin hosts allocate \
  --provider aws \
  --target macos \
  --region eu-west-1 \
  --type mac2.metal \
  --force

crabbox warmup \
  --provider aws \
  --target macos \
  --type mac2.metal \
  --market on-demand \
  --desktop \
  --ttl 2h \
  --idle-timeout 30m
```

Verify the source lease before creating the AMI:

```bash
crabbox run \
  --provider aws \
  --target macos \
  --id <cbx_id> \
  --no-sync \
  --shell -- \
  'set -euo pipefail
   sw_vers
   command -v ssh
   command -v git
   command -v rsync
   command -v curl
   test -d "$HOME/crabbox"
   test -w "$HOME/crabbox"
   nc -z 127.0.0.1 5900'
```

Then create and promote the candidate:

```bash
crabbox image create \
  --id <cbx_id> \
  --name crabbox-macos-arm64-YYYYMMDD-HHMM \
  --wait \
  --json

crabbox image promote ami-1234567890abcdef0 --target macos --region us-east-1 --json
```

## Pre-merge Linux AWS qualification

The reviewer-gated `Image qualification` workflow qualifies an exact open,
same-repository pull request against the credential-isolated authority described
in [AWS image qualification](../behavior/aws-image-qualification.md). It is
stacked on that authority and is not a general pull-request CI job.

The workflow has separate trust zones:

- `authorize` binds one first attempt to the protected default-branch workflow,
  open same-repository pull request, and exact candidate SHA. The pull request
  base must equal the protected workflow SHA, so a stale candidate must be
  rebased before qualification.
- `build-candidate` is a credentialless job in that protected workflow. It uses
  the protected revision's Go version, Worker lockfile, Wrangler binary, config,
  and other non-source build inputs. Candidate Go modules and non-source Worker
  inputs must be byte-identical to that revision. The job copies only a bounded
  regular-file candidate `worker/src` tree into the protected build root, never
  runs candidate package tooling or hooks, and records the source and protected
  input digests before publishing the one-day manifest-covered artifact. Later
  jobs accept only that artifact ID and digest from the current first-attempt
  protected workflow run.
- `admit` runs without cloud credentials before environment approval. Trusted
  tooling verifies the exact artifact manifest and rejects publishers that do
  not implement injectable CLI delegation, pre-promotion candidate teardown,
  transactional promotion receipts, compare-and-swap rollback, and failed
  revision retirement in the required order.
- `deploy-enroll` is environment-protected. It checks out only protected
  tooling, downloads the exact artifact ID into runner temporary storage,
  revalidates every manifest entry and the admission contract, treats the
  candidate bundle as data, deploys through the Cloudflare API, reads the
  resulting Worker version and settings back, rechecks the pull request and
  build identity, and claims the singleton authority registry.
- `arm` is the last protected job before candidate execution. It rechecks the
  open pull request and artifact, exact final Worker version and binding
  settings, registry claim, and authority attestation. Its execution-manifest
  digest binds the deployed version to the candidate, deployment, authority,
  policy, and enrollment timestamps.
- `execute` receives only the relay URL and its distinct ephemeral executor
  token. Candidate admin/shared tokens stay in the relay. The job receives no
  AWS, Cloudflare, authority-controller, or production credentials.
- `finalize` always runs behind the protected environment. It first persists the
  authority and registry finalization fence, then disables and deletes the
  public relay and verifies its absence before continuing AWS cleanup. It
  deletes the candidate Fleet Durable Object and Worker, verifies absence,
  repeats finalization idempotently, retires the registry record, and deletes
  the transient controller.

The exact live proof seeds the fixed base AMI as the prior default, verifies
that a shared-token request to `promote-cas` returns 403 without changing the
base-image readback, and records a Fast Snapshot Restore rejection before
signer dispatch. The candidate publisher then boots source, candidate-image,
and promoted-image leases sequentially. A trusted `CRABBOX_BIN` adapter
delegates every command to the exact candidate CLI and captures the structured
promotion and rollback receipts. Candidate API readbacks must prove the exact
seeded base image and revision were restored and the failed image revision lost
its catalog role. A `200` readback for that AMI is accepted only as a matching
provider-only record with no revision, promotion timestamp, or catalog-only
marker; `404` is also valid. A stale request naming the failed revision must
then return 409 with the seeded revision as current,
while complete candidate API readbacks remain unchanged, including catalog,
default, and FSR state. Candidate logs are supplemental only. The adapter
returns exit 86 only after the promoted smoke succeeds. A credentialless child
is then killed while authority-owned image state remains for protected cleanup.

The authority and candidate configuration fix the run to Linux, one
`t3.small`/`t3a.small` on-demand instance at a time, exactly three launches,
one active image/checkpoint set, encrypted bounded root storage, no instance
profile, no Fast Snapshot Restore, a $10 usage ceiling, one attempt, and an
absolute 120-minute expiry. Execution stops after 80 minutes so protected
cleanup retains at least 20 minutes.

The independent `Image qualification reaper` runs after workflow completion
and hourly. It discovers the active run from the durable registry rather than
workflow artifacts. If the controller Worker disappeared, it recovers the
deployment hash from the isolated candidate's service-binding settings,
recreates only the protected controller, and performs the same idempotent
finalization and zero-residue checks.

After clean teardown, both the controller and candidate are absent. The reaper
then creates a transient controller solely to ask the authority registry whether
it is empty. Only an authenticated `{ "run": null }` response establishes idle;
an active run, malformed response, or failed request remains a failure. The
probe cannot finalize or retire a run.

The reaper checks controller absence before recovery and never replaces an
existing controller because authentication or discovery failed. Each idle
probe or candidate-recovery controller carries a unique ownership tag;
cleanup rechecks its version, tag, and bindings before deletion and verifies
absence before reporting idle. Partial
deployment failures still attempt owned cleanup. Changed or unverifiable
ownership preserves the Worker and reports failure for operator investigation,
including both discovery and cleanup errors when applicable. Inspect the
reaper's `finalization.json` before retrying; do not delete an unfamiliar
controller to force recovery. A stale candidate hash can be skipped only after
its owned recovery controller has been deleted and absence verified.

Before enabling the workflow, maintainers must create the protected
`image-qualification` GitHub environment and configure:

- secret `CLOUDFLARE_API_TOKEN`, limited to deploying, inspecting, and deleting
  the qualification candidate/controller Workers and their Durable Objects;
- secret `CRABBOX_IMAGE_QUALIFICATION_CONTROLLER_TOKEN`;
- variable `CLOUDFLARE_ACCOUNT_ID`;
- variables `CRABBOX_IMAGE_QUALIFICATION_AUTHORITY_SHA`,
  `CRABBOX_IMAGE_QUALIFICATION_AUTHORITY_VERSION`,
  `CRABBOX_IMAGE_QUALIFICATION_POLICY_HASH`,
  `CRABBOX_IMAGE_QUALIFICATION_AWS_REGION`,
  `CRABBOX_IMAGE_QUALIFICATION_SUBNET_ID`,
  `CRABBOX_IMAGE_QUALIFICATION_SECURITY_GROUP_ID`,
  `CRABBOX_IMAGE_QUALIFICATION_BASE_AMI_ID`, and
  `CRABBOX_IMAGE_QUALIFICATION_ROOT_GB`.

The non-public authority Worker and its dedicated sandbox-account IAM deny
contract must already be deployed. This repository change creates no
environment, secret, Worker, Durable Object, AWS resource, or spend by itself.

## Hetzner status

Hetzner image bytes belong in the Hetzner project. Crabbox can boot a configured
image through `image` or `CRABBOX_HETZNER_IMAGE`. Direct native checkpoints can
create, verify, delete, and fork Hetzner project snapshots, while brokered
Hetzner checkpoints remain workspace archives. Hetzner `image create` and
`image promote` remain unsupported coordinator operations. Direct `image
delete --provider hetzner` only accepts a snapshot backed by exactly one local
`hetzner-snapshot` checkpoint record and applies the checkpoint ownership checks
before deletion.

## Related docs

- [Prebaked runner images](prebaked-images.md)
- [image command](../commands/image.md)
- [Runner bootstrap](runner-bootstrap.md)
- [Interactive desktop and VNC](interactive-desktop-vnc.md)

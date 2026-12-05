# OVHcloud Provider

Read this when you are:

- choosing `provider: ovh`;
- validating a direct OVHcloud Public Cloud lease;
- changing `internal/providers/ovh` or the guarded live smoke.

OVHcloud is a Linux-only **SSH lease** provider. Crabbox creates a Public Cloud
instance, creates a per-lease OVH SSH key, records Crabbox ownership metadata in
a local lease claim, waits for a public IPv4 address and SSH bootstrap
readiness, and then uses the normal Crabbox SSH sync/run/stop/cleanup path.

The CLI uses OVHcloud directly, so it needs local OVH credentials and direct
cleanup remains the operator's responsibility. Operators can also opt in to
[coordinator provisioning](#coordinator-provisioning) for coordinator API clients;
this does not change CLI routing.

## When To Use It

Use OVHcloud for simple Linux lease work when an OVH Public Cloud instance is
the desired execution surface and direct local credentials are acceptable.
Prefer AWS, Azure, GCP, or Hetzner when you need a brokered team path,
coordinator-side credentials, or Crabbox cost accounting.

## Commands

```sh
crabbox doctor --provider ovh
crabbox warmup --provider ovh --class standard
crabbox run --provider ovh --type b3-8 -- pnpm test
crabbox ssh --provider ovh --id my-app
crabbox stop --provider ovh my-app
crabbox cleanup --provider ovh --dry-run
```

`--id` accepts the canonical lease id (`cbx_...`), the friendly slug, or the OVH
instance id. `--type` is the exact OVH flavor name or id; there is no separate
OVH flavor flag for the generic lease commands.

## Configuration

```yaml
provider: ovh
target: linux
ovh:
  endpoint: https://api.us.ovhcloud.com/1.0
  projectId: "<public-cloud-project-id>"
  region: BHS5
  image: "Ubuntu 24.04"
  flavor: b3-8
```

Config keys under `ovh:`:

| Key | Maps to | Default | Notes |
| --- | --- | --- | --- |
| `endpoint` | `cfg.OVH.Endpoint` | `https://api.us.ovhcloud.com/1.0` | Must be an HTTPS OVH or OVHcloud API host. Endpoint aliases `ovh-us`, `ovh-ca`, and `ovh-eu` are accepted by the client. Repo config may not redirect an inherited endpoint. |
| `projectId` | `cfg.OVH.ProjectID` | empty | Required for doctor, list, warmup, status, stop, and cleanup. |
| `region` | `cfg.OVH.Region` | empty | Required when acquiring a new instance. Doctor verifies it is returned by the project when set. |
| `image` | `cfg.OVH.Image` | `Ubuntu 24.04` | Public active Debian or Ubuntu image name or exact id. Names must be unique; non-public images require an exact id. Other Linux distributions are rejected because the managed bootstrap currently uses Debian-family package and service conventions. Explicit values bypass the portable `--os` mapping guard. |
| `flavor` | `cfg.OVH.Flavor` | `b3-8` | Available Linux flavor name or exact id with remaining project quota. Names must be unique. `--type` overrides this value for new leases. |

Provider-specific flags:

```text
--ovh-endpoint <url-or-alias>
--ovh-project-id <project-id>
--ovh-region <region>
--ovh-image <image-name-or-id>
--ovh-flavor <flavor-name-or-id>
```

Environment overrides:

```text
OVH_ENDPOINT                  Override the OVH API endpoint
OVH_APPLICATION_KEY           OVH application key
OVH_APPLICATION_SECRET        OVH application credential secret
OVH_CONSUMER_KEY              OVH consumer key
CRABBOX_OVH_PROJECT_ID        Override the Public Cloud project id
CRABBOX_OVH_REGION            Override the region
CRABBOX_OVH_IMAGE             Override the image name or id
CRABBOX_OVH_FLAVOR            Override the flavor name or id
```

Do not pass OVH credentials as command-line arguments. Keep them in the
environment or in a local secret manager. Crabbox config stores only non-secret
OVH settings.

These five non-secret settings use the shared typed configuration bindings.
Empty YAML or environment strings preserve the previous value; nonempty strings
retain whitespace, and explicitly empty flags still assign. Image explicitness
records accepted input even when it equals the default. Regional endpoint aliases,
machine-class mapping, and native credential handling remain provider-owned.

## Credential Scope

The provider signs requests with OVH application credentials and operates only
inside the configured Public Cloud project. It calls the Public Cloud project
APIs for regions, flavors, images, SSH keys, and instances, and calls
`/auth/time` for request signing.

The credentials must be able to:

```text
GET    /auth/time
GET    /cloud/project
GET    /cloud/project/{projectId}/region
GET    /cloud/project/{projectId}/flavor
GET    /cloud/project/{projectId}/flavor/{flavorId}
GET    /cloud/project/{projectId}/image
GET    /cloud/project/{projectId}/image/{imageId}
GET    /cloud/project/{projectId}/sshkey
GET    /cloud/project/{projectId}/sshkey/{keyId}
POST   /cloud/project/{projectId}/sshkey
DELETE /cloud/project/{projectId}/sshkey/{keyId}
GET    /cloud/project/{projectId}/instance
GET    /cloud/project/{projectId}/instance/{instanceId}
POST   /cloud/project/{projectId}/instance
DELETE /cloud/project/{projectId}/instance/{instanceId}
```

Native checkpoints additionally need:

```text
POST   /cloud/project/{projectId}/instance/{instanceId}/snapshot
GET    /cloud/project/{projectId}/snapshot
GET    /cloud/project/{projectId}/snapshot/{snapshotId}
DELETE /cloud/project/{projectId}/snapshot/{snapshotId}
```

If a live smoke fails with a permission error, keep the error output
secret-safe and adjust the OVH credential grants before retrying. Do not broaden
permissions inside scripts.

## Lifecycle

1. Validate required project and region configuration.
2. Resolve exact ids before names, reject ambiguous image or flavor names, and
   verify Debian/Ubuntu image status plus flavor availability and project quota
   before creating credentials.
3. Generate a per-lease SSH key under the Crabbox testbox key directory.
4. Create a matching OVH project SSH key.
5. Create an instance with region, flavor, image, SSH key, and cloud-init
   `userData`.
6. Wait for a public IPv4 address and Crabbox SSH bootstrap readiness.
7. Record a local claim for the lease and run normal Crabbox sync/run/ssh
   workflows over SSH.
8. Delete the instance and managed OVH SSH key on `stop`; `cleanup` deletes only
   resources with complete Crabbox OVH ownership metadata and a matching local
   claim.

Public-IP readiness uses a five-minute elapsed-time context budget for API
lookups and retry sleeps, independently of the clock used for lease timestamps.
Caller cancellation retains its cause. A completed ready result or permanent
API error keeps precedence; a client timeout while the wait context is active
remains a client error. When the readiness budget expires, the timeout diagnostic
includes the latest completed transient error unless a later successful lookup
without an address cleared it.

If instance creation returns an indeterminate error after a key or instance may
exist, Crabbox records a recovery claim so `crabbox stop --provider ovh
<lease-or-slug>` can retry cleanup instead of leaving a billed resource without
its SSH key.

## Ownership And Cleanup

Heartbeat policy is stored in the local lease claim, not reconstructed from OVH
instance labels or the current configuration. Ordinary touches preserve the
recorded idle timeout; `heartbeat --idle-timeout` explicitly replaces it while
the original creation-based TTL still caps expiry. Activity timestamps and
timeout changes are committed together, so a fresh process observes the same
policy after reuse.

Older versions persisted successful heartbeat overrides only in timeout labels,
which can disagree with the claim's structured timeout field. Those recorded
label values remain authoritative on upgrade: reads preserve them without a
write, and the next authorized heartbeat or repository reuse atomically aligns
both representations. A new explicit timeout override still takes precedence.

Plain status and list reads do not renew the claim. A ready probe also resolves
without modifying local state, although `status --wait` can subsequently touch
the lease while waiting. If another operation changes the claim during a touch,
retry the command to resolve its current revision; the stale update is refused.
Plain status includes the available public SSH address, configured user/port,
and stored lease key for core's readiness probe. Without a public address it
remains a metadata-only observation. Status resolution never admits a repository
or renews its claim, even when a repository root is supplied.

Crabbox-owned OVH leases use a local claim with ownership metadata such as:

```text
crabbox=true
created_by=crabbox
provider=ovh
lease=cbx_abcdef123456
slug=my-app
target=linux
state=ready
ovh_project=<public-cloud-project-id>
ovh_region=BHS5
ovh_ssh_key_id=<ovh-ssh-key-id>
ovh_ssh_key_owned=true
expires_at=<unix-seconds>
```

Release and cleanup require a complete ownership predicate: Crabbox marker,
provider marker, lease id, slug, project identity, and a matching local claim.
Instances with partial, foreign, or malformed Crabbox-like metadata are skipped
or refused.

Direct mode has no coordinator alarm. Use:

```sh
crabbox list --provider ovh --json
crabbox cleanup --provider ovh --dry-run
crabbox cleanup --provider ovh
```

## Native Checkpoints And Prebaked Images

Direct Linux leases can capture an OVH Public Cloud **instance snapshot** as an
`ovh-snapshot` checkpoint, so later leases boot from it instead of a stock
Ubuntu or Debian image plus the full managed bootstrap:

```sh
crabbox warmup --provider ovh --slug my-app
crabbox checkpoint create --provider ovh --id my-app --mode native
crabbox checkpoint list --verify
crabbox checkpoint fork <checkpoint-id>
crabbox image delete <snapshot-id> --provider ovh --region BHS5
```

A lease that joined, or was asked to join, a tailnet (`--tailscale`) cannot be captured: guest preparation does not reset Tailscale state, so the snapshot would carry the source's tailnet identity and a fork would contend for it. Crabbox refuses before touching the guest or OVH; create the checkpoint from a lease without `--tailscale`.

`--strategy image` is rejected: the OVH primitive is an instance snapshot, so
use `--strategy disk-snapshot`. Retiring the source with `--retire-source` is
unsupported; keep the source lease and stop it normally.

Create re-reads the instance, requires the complete ownership predicate and the
exact local lease claim, holds that claim fence while it runs
`cloud-init clean --logs; sync` on the guest, and asks OVH to snapshot it. The
snapshot is named `crabbox-<checkpoint-id>` (for example
`crabbox-chk_0123abcd`); Crabbox refuses to start if that name already exists.
OVH's snapshot request returns the new snapshot id; Crabbox checks that the
snapshot carries the requested name (falling back to a unique-name lookup in the
lease region if no id comes back) and journals its id in the local record before
polling for `active`. `--wait=false` records the pending snapshot.

**OVH snapshots carry no labels or tags.** Unlike Hetzner, ownership therefore
rests on the local checkpoint record (checkpoint id, lease, source instance,
project, and region) plus the exact snapshot name. Verify, fork, and delete
re-read the snapshot and refuse any whose id, name, or region disagrees with the
record, or when the configured `ovh.projectId` differs from the project that
captured it. If the local record is lost, Crabbox will **not** delete the
snapshot: it cannot prove ownership. List snapshots with the OVHcloud console or
`GET /cloud/project/{projectId}/snapshot?region=<region>` and remove the
`crabbox-chk_...` entry yourself.

`checkpoint fork` pins the recorded region and boots through the normal OVH
create path with the snapshot id as `ovh.image`. A Crabbox checkpoint snapshot
is accepted as an image by exact id only when it is `active`, in the lease
region, and named `crabbox-chk_...`; arbitrary private images still need to be
Debian or Ubuntu public images. The flavor must have a disk at least as large
as the source's; pass `--type` to choose another flavor. Because the snapshot
already holds the installed baseline, the managed bootstrap verifies the baked
readiness manifest and skips the baseline package transaction, as described in
[Prebaked images](../features/prebaked-images.md).

While a checkpoint of a lease is unresolved (for example OVH accepted the snapshot but the response was lost before its id was recorded), `stop` and `cleanup` refuse to delete that lease's instance, as for Hetzner and the other native checkpoints: core holds such a record as an unresolved capture and does not unlock it automatically. A definitive OVH rejection (an HTTP 4xx other than a throttle or timeout) proves nothing was submitted and drops the reservation instead; the delete also runs under the same claim fence as snapshot creation, so a release cannot remove the source mid-capture.

`crabbox image delete <snapshot-id> --provider ovh` runs directly (no
coordinator admin auth), rejects `--project`, and works only when exactly one
local `ovh-snapshot` record claims that id. `checkpoint delete` removes the
provider snapshot before the local record; `--local-only` keeps the snapshot.

**Qualification and the reaper do not apply.** The image qualification workflow
and its reaper mint and retire coordinator-managed AMIs through the Cloudflare
broker. OVH has no coordinator image catalog, so it has no
`image create`, `image promote`, or qualification path; the checkpoint lifecycle
above is its whole image story, as for direct Hetzner.

**What it saves.** A forked lease skips the stock-image bootstrap work that the
baked snapshot already contains (OS package baseline, language toolchains,
optional desktop and browser packages). It still pays instance creation, the
snapshot restore, SSH readiness, and per-lease configuration. This is not
measured here; compare `warmup` timing from a stock image and from a fork on
your own project before relying on it. Snapshots are billed by OVH while they
exist, so delete ones you no longer need.

## Coordinator Provisioning

A coordinator can provision OVHcloud Public Cloud instances in one configured
project, so its spend limits, idle and TTL reaping, usage, and run history apply to
them. The CLI does not select this path yet: `provider: ovh` still runs direct.

```text
OVH_APPLICATION_KEY
OVH_APPLICATION_SECRET
OVH_CONSUMER_KEY
CRABBOX_OVH_PROJECT_ID              # the project is server configuration, never client input
CRABBOX_OVH_REGION                  # default region; a lease may request another in the project
```

Optional coordinator settings:

```text
OVH_ENDPOINT                        # URL or alias ovh-us, ovh-ca, ovh-eu; default ovh-us
CRABBOX_OVH_IMAGE                   # default Ubuntu 24.04; Debian or Ubuntu name or exact id
CRABBOX_OVH_FLAVOR                  # default b3-8
```

The credentials need the routes listed in [Credential Scope](#credential-scope).
When any monthly spend limit is enabled, also configure `CRABBOX_COST_RATES_JSON`
with a total hourly USD rate for each `ovh:<flavor-name>` you permit. Include compute,
storage, and public IPv4 charges: OVH's compute catalog alone does not cover the
[separately billed resources](https://blog.ovhcloud.com/en/posts/public-cloud-pricing-update-october-2026/).
Missing rates fail closed before provisioning. Without a monthly limit, an omitted
rate uses the ordinary advisory estimate and records a pricing warning.

OVH instances carry no provider labels. Before dispatching a create, the coordinator
records a random per-allocation instance name, then records the exact instance id.
Deletion requires that id, that name, the region, and the project to all match, and
recovery after a lost response finds only that exact name, so a same-named instance
from elsewhere is never adopted. Any mismatch leaves cleanup unresolved for an
operator. A not-found answer is trusted only while the project is still visible to
the configured credentials. Direct-mode instances sharing the project are not
touched, and coordinator orphan sweeps do not cover OVH.

Flavors are selected by name so explicit rate overrides cannot be bypassed with a flavor id.

Each lease creates a project SSH key only to satisfy the create call, and removes
it once the create outcome is known; cloud-init authorizes the lease's public key.
Release removes any key left behind. A create that fails around a coordinator
restart or an OVH API outage can leave an inert `crabbox-cbx-*` public key record.
It grants no access and costs nothing, and can be deleted by hand.

Coordinator-provisioned OVH leases do not support coordinator workspaces, native
image lifecycle (the checkpoints above are direct-mode only), or desktop, browser,
and code leases, and offer no native expiry: the coordinator alarm is the only reaper.

## Guarded Live Smoke

The repeatable live check is opt-in:

```sh
CRABBOX_LIVE=1 CRABBOX_LIVE_PROVIDERS=ovh scripts/live-smoke.sh
CRABBOX_LIVE=1 CRABBOX_LIVE_PROVIDERS=ovh scripts/live-ovh-smoke.sh
```

The top-level script dispatches to the provider-specific script. The
provider-specific script builds `bin/crabbox` unless `CRABBOX_BIN` is set, reads
OVH credentials and project settings from the environment, requires an empty
Crabbox-owned OVH inventory, creates a small `b3-8` instance by default, waits
for ready status, runs `echo ok`, verifies `list --json`, stops the lease, runs
dry-run cleanup, and verifies the Crabbox-owned inventory is empty afterward.

Optional smoke overrides:

```text
CRABBOX_LIVE_OVH_ENDPOINT
CRABBOX_LIVE_OVH_PROJECT_ID
CRABBOX_LIVE_OVH_REGION
CRABBOX_LIVE_OVH_IMAGE
CRABBOX_LIVE_OVH_FLAVOR
```

Final classifications include:

```text
classification=live_ovh_smoke_passed
classification=environment_blocked
classification=quota_blocked
classification=validation_failed
```

If cleanup fails, use the reported slug and local claim metadata to inspect the
instance in `crabbox list --provider ovh --json` or the OVHcloud console.

## Capabilities

- **SSH** and **Crabbox sync**: yes.
- **Tailscale**: yes through the standard Linux cloud-init path when a direct
  Tailscale auth key is configured.
- **Desktop / browser / code**: not advertised in Phase 1.
- **Checkpoint / fork / snapshot**: yes for direct Linux leases, as
  `ovh-snapshot` (see above).
- **Cleanup**: yes, claim-backed only.
- **Coordinator**: never; direct CLI only.

## Gotchas

- `ovh` has no aliases; use the canonical provider name.
- `ovh` is direct-only. Worker broker secrets and cost accounting do not cover
  these instances.
- `--type` must be a valid OVH flavor name or id such as `b3-8`.
- Portable `--os` currently maps only the default `ubuntu:24.04` flow unless
  `ovh.image`, `CRABBOX_OVH_IMAGE`, or `--ovh-image` sets an explicit image.
- OVH endpoint URLs are restricted to OVH or OVHcloud API hosts.
- Restrict SSH exposure through project/network policy where needed, and prefer
  short TTLs for live validation.

## Related Docs

- [Provider reference](README.md)
- [Provider backends](../provider-backends.md)
- [Operations](../operations.md)

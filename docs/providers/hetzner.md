# Hetzner Provider

Read this when you are:

- choosing `provider: hetzner`;
- debugging Hetzner capacity, quotas, images, locations, or SSH readiness;
- changing `internal/providers/hetzner` or brokered Hetzner provisioning in the
  coordinator (`worker/src/hetzner.ts`).

Hetzner is the Linux-only managed provider and the simplest managed path for
Crabbox. It is an **SSH lease** backend: Hetzner Cloud provisions the server,
and Crabbox then owns SSH readiness, sync, command execution, VNC tunnels, test
results, and cleanup.

## When to use it

Reach for Hetzner for fast, low-overhead Linux work — CI-style runs, desktop and
browser leases, code-server leases, and direct project-snapshot checkpoints —
when you do not need managed Windows or macOS targets or cloud-specific capacity
controls.

Hetzner is one of the five brokerable providers: it runs **direct from the CLI**
by default and goes **through the coordinator** only when a coordinator URL and
token are configured. See [Provider backends](../provider-backends.md) for the
brokered-vs-direct model.

## Commands

```sh
crabbox warmup --provider hetzner --class beast
crabbox run --provider hetzner --class standard -- pnpm test
crabbox warmup --provider hetzner --desktop --browser
crabbox ssh --provider hetzner --id swift-crab
crabbox checkpoint create --provider hetzner --id swift-crab --mode native
crabbox stop --provider hetzner swift-crab
```

`--id` accepts either the canonical lease id (`cbx_…`) or the friendly slug.

## Configuration

```yaml
provider: hetzner
target: linux
class: beast
hetzner:
  image: ubuntu-24.04
  location: fsn1
  sshKey: ""
```

Config keys (under `hetzner:`):

| Key        | Maps to        | Default                       | Notes |
|------------|----------------|-------------------------------|-------|
| `location` | `cfg.Location` | `fsn1`                        | Hetzner datacenter location. |
| `image`    | `cfg.Image`    | resolved from `--os` selector | Hetzner image slug. |
| `sshKey`   | provider key   | per-lease key                 | Optional named Hetzner SSH key; otherwise Crabbox manages one. |

### Direct-mode environment

Direct mode authenticates from the environment:

```text
HCLOUD_TOKEN            Hetzner Cloud API token (preferred)
HETZNER_TOKEN           Alternate name; used if HCLOUD_TOKEN is unset
CRABBOX_HETZNER_IMAGE   Override the image slug
CRABBOX_HETZNER_LOCATION Override the location
CRABBOX_HETZNER_SSH_KEY  Use a named Hetzner SSH key
```

One of `HCLOUD_TOKEN` or `HETZNER_TOKEN` is required for direct mode; without it
provisioning fails fast. In brokered mode the API token lives in the Worker, not
on the client.

## OS selector

Crabbox accepts the portable Linux selector `--os`: the default `ubuntu:26.04`
resolves to Hetzner's `ubuntu-26.04`, and `ubuntu:24.04` resolves to
`ubuntu-24.04`. Explicit provider image overrides still win over the selector.

Hetzner [announced Ubuntu 26.04 on May 18, 2026](https://docs.hetzner.cloud/changelog#2026-05-18-fedora-44-and-ubuntu-2604-now-available),
with the `ubuntu-26.04` slug for both x86 and Arm. The generated Go and Worker
catalogs use that published slug directly. Bootstrap still checks required tools
and installs missing packages; image availability alone does not prove that a
particular image includes `jq`.

## Lifecycle

1. Generate or reuse the per-lease SSH key; register it with Hetzner.
2. Pick the configured location, image, and the class's server-type candidates.
3. Create the server with Crabbox labels (with region/capacity fallback).
4. Wait for an IP, then for SSH and the `crabbox-ready` bootstrap marker.
5. Mark the server `state=ready` and hand off to core sync/run over SSH.
6. Delete the server (and managed SSH key) on release, `cleanup`, or — in
   brokered mode — coordinator expiry.

## Native checkpoints

Direct Linux leases with a real numeric Hetzner server ID can create
`hetzner-snapshot` checkpoints with `--mode native` or an explicit
`--strategy disk-snapshot`. The default `--mode auto --strategy auto` retains
the direct-provider archive fallback. `--strategy image` is rejected because
Hetzner's native primitive is a project snapshot.

Before creation Crabbox re-reads the server, verifies canonical remote labels
and the exact local lease claim, holds that claim fence while it runs
`cloud-init clean --logs; sync`, and starts snapshot creation. The local record
stores the numeric snapshot ID, actual source location and architecture, state,
and source server/lease/checkpoint binding metadata. `--wait=false` records the
creating state; wait failures retain a partial record once Hetzner has returned
the snapshot ID.

Verify and delete re-read the image and require `type=snapshot` plus every
recorded ownership and binding label before deletion. `checkpoint delete`
deletes the provider snapshot before local metadata; `--local-only` preserves
the project snapshot. `checkpoint fork` boots through the normal Hetzner create
path with the numeric snapshot ID, recorded location, and compatible
architecture. Explicit `--class` and `--type` fork overrides still apply.

On a native fork, Crabbox clears the copied Tailscale state on the new server's
first boot, even when the fork omits `--tailscale`. With `--tailscale`, the
fork joins with its own auth key and hostname and keeps that identity across
reboots. The fork uses the managed Tailscale state directory and ignores
inherited daemon `FLAGS` from `/etc/default/tailscaled`, which could point at a
copied state file elsewhere. The source server and snapshot keep their existing
state.

Direct leases provisioned with the Tailscale startup guard carry it into their
snapshots. The guard checks Hetzner's current server ID before `tailscaled`
starts and blocks a copied identity until the fork clears it. Snapshots without
the guard rely on Ubuntu's normal systemd ordering to run cloud-init's early
reset before `tailscaled` starts. If cloud-init is disabled, fails before the
reset, or the image starts `tailscaled` before cloud-init's network stage
finishes, an unguarded daemon can still connect with the source identity.
For a startup guarantee, capture from a lease provisioned with the guard.
Taking a new checkpoint of an older lease does not add it.

Brokered Hetzner leases continue to use workspace archives. The coordinator
does not implement Hetzner snapshot creation or promotion. A direct
`crabbox image delete <snapshot-id> --provider hetzner` is available only when
exactly one local `hetzner-snapshot` record claims that ID; it reuses the same
remote verification and removes that record only after successful deletion.

Direct destructive operations require both canonical remote ownership labels
and the exact local claim bound to the Hetzner server ID. A weakly labeled,
unclaimed, or stale-claim server remains visible only through Hetzner's own
tools; Crabbox will not adopt it during cleanup. To recover intentionally lost
local state, first inspect the canonical server and explicitly reclaim it
through a normal reuse command before stopping it. Failed server or SSH-key
cleanup retains the claim for an exact retry.

## Classes and server types

Classes expand to an ordered list of Hetzner server types; provisioning tries
each in turn until one has capacity:

```text
tiny      ccx13, cpx22, cx23
small     ccx23, cpx32, cx33
standard  ccx33, cpx62, cx53
fast      ccx43, cpx62, cx53
large     ccx53, ccx43, cpx62, cx53
beast     ccx63, ccx53, ccx43, cpx62, cx53
```

The default class is `beast`. An explicit `--type` pins one exact server type
with no fallback; class-based provisioning falls back across the candidate list
when Hetzner reports a capacity or quota error.

## Capabilities

- **SSH** and **Crabbox sync**: yes.
- **Desktop / browser / code**: yes, Linux-only (`--desktop`, `--browser`,
  `--code`). See [Linux VNC](../features/vnc-linux.md).
- **Tailscale**: yes on managed Linux leases. Direct `--tailscale` requires a
  Tailscale auth key in the configured `authKeyEnv`; brokered mode uses
  coordinator-side OAuth secrets.
- **Actions hydration**: yes (Linux SSH leases).
- **Cleanup**: yes.
- **Native checkpoint / fork**: yes for direct Linux leases; brokered leases use
  workspace archives.
- **Coordinator**: supported.

## Gotchas

Hetzner limits user-data to 32 KiB. Crabbox sends larger cloud-init configurations
(including desktop/browser setup) as a base64-encoded gzip MIME message that
cloud-init decodes before processing. The decoded configuration and bootstrap
ordering are unchanged. Configurations that still exceed the limit after
compression fail before the server create request.

On Ubuntu 26.04, bootstrap package hooks report pending service restarts without
performing them. Restarting `cloud-init-main.service` between stages leaves
cloud-final waiting indefinitely, so desktop and browser leases never publish
readiness. See [runner bootstrap](../features/runner-bootstrap.md).

Brokered release acknowledgement queues cleanup. A durable journal records
validated delete-action success plus exact server absence before owned key
cleanup, or a distinct already-absent observation before any known dispatch.
Inspect it with `crabbox inspect --json`; `cleanupStatus` remains the overall
completion signal. Pending actions and lost acknowledgements cannot be resolved
by GET 404 alone. Definitive key-only creation failures can retry the retained
owned key ID without a server receipt. See [cleanup confirmation](../features/lifecycle-cleanup.md#brokered-hetzner-cleanup-confirmation).

- No managed Windows or macOS targets — Hetzner is Linux-only in Crabbox.
- Dedicated-core types (`ccx*`) can hit account quota. Prefer class fallback over
  pinning an exact `--type`.
- Direct mode has no coordinator alarm to reap expired boxes; run
  `crabbox cleanup --provider hetzner` (or `crabbox stop`) to release servers.

## Related docs

- [Provider backends](../provider-backends.md)
- [Linux VNC](../features/vnc-linux.md)
- [AWS](aws.md), [GCP](gcp.md), [Azure](azure.md)

## Coordinator preparation reuse

Fresh canonical per-lease SSH keys still receive a name lookup and ownership
check. The coordinator then attempts registration directly, reading the full
SSH-key inventory only after a uniqueness conflict. Shared or custom keys keep
their existing eager identity lookup. Conflict recovery still verifies exact
key identity and lease ownership before reusing a canonical key; differently
named shared keys remain retained during cleanup. Inventory failures fail closed.

The coordinator caches successful hourly pricing estimates in memory for five
minutes by provider, server type, and location (including the EUR/USD conversion
setting for Hetzner). AWS Spot estimates use the same bounded cache, with region
and market kept separate; on-demand estimates retain their existing fallback.
Each coordinator environment keeps at most 256 cached quotes. Failed or missing
quotes are not cached and use the existing fallback estimate. Cold lookups keep
the existing five-second deadline, so unavailable pricing cannot reject admission
or leave it waiting indefinitely. These estimates are not billing guarantees.

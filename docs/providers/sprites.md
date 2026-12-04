# Sprites Provider

Read this when you:

- pick `provider: sprites`;
- configure a Sprites token, API URL, or work root;
- change `internal/providers/sprites`.

Sprites is an SSH-lease provider for short-lived Linux microVMs. Crabbox creates
a sprite through the Sprites API, bootstraps OpenSSH inside it, and then reaches
it over SSH using `sprite proxy` as the `ProxyCommand`. From there everything is
the standard Crabbox SSH flow: Crabbox owns slugs, per-repo claims, per-lease SSH
keys, rsync sync, command execution, and `list`/`status` rendering.

## When to use

Reach for Sprites when you want a quick, disposable Linux microVM with normal
Crabbox sync-and-run behavior and no infrastructure of your own. Choose AWS,
Azure, GCP, or Hetzner instead when you need brokered fleet accounting, a desktop
or VNC, code-server, provider firewall control, or cloud images — Sprites
supports none of those.

## Capabilities

| Capability | Supported |
| --- | --- |
| OS targets | Linux only |
| SSH | Yes (via `sprite proxy`) |
| Crabbox sync (rsync) | Yes |
| Actions hydration | Yes (Linux SSH target) |
| Desktop / browser / code | No |
| Tailscale | No (SSH is exposed through `sprite proxy`) |
| Coordinator (broker) | No (always direct from the CLI) |
| Fixed lease IDs | Yes (`warmup --lease-id`) |

`--class`, `--type`, and `--tailscale` are rejected: Sprites owns VM sizing and
exposes SSH only through its proxy. Only `target=linux` is accepted.

## Auth

Crabbox needs a Sprites API token. Keep it in the environment;
never pass it as a command-line argument.

```sh
export SPRITES_TOKEN=...
```

Token lookup, in priority order:

1. `CRABBOX_SPRITES_TOKEN`
2. `SPRITES_TOKEN`
3. `SPRITE_TOKEN`
4. `SETUP_SPRITE_TOKEN`

`SPRITE_TOKEN` and `SETUP_SPRITE_TOKEN` exist for compatibility with the Sprites
installer. A missing token fails the lease before any API call.

The `sprite` CLI must also be on `PATH`: Crabbox runs `sprite --version` before
creating a lease, and uses `sprite proxy` for SSH and `sprite exec` for SSH
bootstrap. Crabbox passes its resolved token and API URL to both child
processes, overriding the CLI's saved context and ambient `SPRITE_URL`.
No separate CLI login is required for Crabbox-managed commands. Tokens are
not placed in command-line arguments, generated SSH configuration, or lease claims.

Use `crabbox connect --provider sprites --id <slug>` for an interactive session
with those same credentials. `crabbox ssh` prints a standalone OpenSSH command;
before running that command yourself, configure the Sprite CLI with the same
`SPRITE_TOKEN` and `SPRITES_API_URL` (and unset any conflicting `SPRITE_URL`).

## Configuration

```yaml
provider: sprites
target: linux
sprites:
  apiUrl: https://api.sprites.dev
  workRoot: /home/sprite/crabbox
  keepAwake: false # opt in to keep heartbeated leases running (billable compute)
```

Defaults: API URL `https://api.sprites.dev`, work root `/home/sprite/crabbox`.

Flags:

- `--sprites-api-url` — Sprites API URL.
- `--sprites-work-root` — remote work root.
- `--sprites-keep-awake` — opt in to keep-awake tasks; default off.

Environment variables:

```text
CRABBOX_SPRITES_TOKEN
SPRITES_TOKEN
SPRITE_TOKEN
SETUP_SPRITE_TOKEN
CRABBOX_SPRITES_API_URL
SPRITES_API_URL
CRABBOX_SPRITES_WORK_ROOT
CRABBOX_SPRITES_KEEP_AWAKE
```

`CRABBOX_SPRITES_API_URL` wins over `SPRITES_API_URL`. Custom API URLs must use
HTTPS, except literal loopback hosts may use HTTP. Userinfo, queries, and
fragments are rejected, and authenticated requests never follow redirects to a
different scheme, host, or port. The work root must be a
dedicated absolute path; broad roots such as `/`, `/home`, `/home/sprite`,
`/tmp`, `/etc`, `/usr`, `/var`, and similar system directories are rejected
before sync.

## Commands

```sh
crabbox warmup --provider sprites
crabbox run --provider sprites -- pnpm test
crabbox ssh --provider sprites --id swift-crab
crabbox status --provider sprites --id swift-crab
crabbox stop --provider sprites swift-crab
crabbox list --provider sprites
```

## Lifecycle

1. Verify the `sprite` CLI is present (`sprite --version`).
2. Create a sprite named `crabbox-<slug>`, labeled `crabbox`, `provider-sprites`,
   `lease-<lease-id>`, and `slug-<slug>`.
3. Generate a per-lease Crabbox SSH key.
4. Bootstrap inside the sprite: install OpenSSH server, Git, rsync, tar, and
   python3 if missing, add the public key for user `sprite`, and start `sshd`.
5. Return an SSH target with `ProxyCommand=sprite proxy -s %h -W 22` and wait
   until SSH is ready.
6. Crabbox syncs the checkout and runs commands over SSH.
7. On release, require the exact local lease claim, API endpoint, sprite name,
   and live lease ownership labels before deleting the sprite. Successful
   deletion removes the fenced claim and local key; failed deletion preserves
   the claim for a safe retry.

Reuse validates the saved API endpoint, immutable Sprite ID, organization,
and lease ownership before installing keys or running bootstrap. A replacement
Sprite with the same name is not silently adopted, even with `--reclaim`.

Plain `status` and `inspect` remain API-only: they do not wake the Sprite,
generate keys, install packages, or start services. They report the provider
state with `ready=false`. `status --wait` opts into probing SSH with the existing
key and can wake the Sprite, but never bootstraps it. Use normal reuse such as
`run --id <slug>` when SSH bootstrap needs to be retried.

Status and list project native identity and state without inventing creation
or expiry timestamps. When an associated local claim exists, they show its
recorded idle timeout, TTL, retention, and last use; otherwise those values
remain unknown. Reader configuration does not replace saved policy, and a read
does not count as lease activity. Recorded TTL is local policy, not a native
Sprites deletion deadline.

If a Sprite has already been deleted, `stop` confirms the token's organization
against the saved claim and rechecks absence before removing the local claim
and key. Claims without the original organization and immutable ID are preserved,
as are claims when the account differs or verification fails.

### Staying awake

Keep-awake is off by default. Set `sprites.keepAwake: true`,
`--sprites-keep-awake`, or `CRABBOX_SPRITES_KEEP_AWAKE=true` to opt in.
This keeps background processes and outbound connections running and can
increase billable compute compared with Sprites' normal automatic sleep.

When enabled, preparation and heartbeats upsert a `crabbox-lease` task through
the in-Sprite Tasks API. Its expiry follows the idle window, clamped to the
API's one-minute minimum and one-hour maximum. Without further heartbeats,
the task expires; for idle windows shorter than a minute it may outlive that
window. Task updates time out after 15 seconds. Disabling the option stops
refreshing an existing task; that task remains until its previous expiry.

Raw names and provider labels only discover sprites; they never authorize
deletion. Explicit `--reclaim` can adopt a verified sprite through a normal
reuse command before it can be stopped. `stop --force` is unavailable because
Sprites cannot independently prove ownership of an arbitrary lost-claim sprite.

Normal reuse without a local ownership claim requires `--reclaim` even when all
Crabbox labels match. Adoption requires an immutable provider resource ID;
read-only status and inspection do not create a claim or bootstrap the Sprite.

## Fixed lease IDs

```sh
crabbox warmup --provider sprites --lease-id cbx_123456789abc
crabbox warmup --provider sprites --lease-id cbx_123456789abc
crabbox stop --provider sprites cbx_123456789abc
```

Sprites has no idempotency key, but Sprite names are unique per organization
and a duplicate create is rejected with HTTP 409. A fixed lease therefore uses a
deterministic name derived from the canonical lease ID and slug, and the shared
fixed-lease engine durably records the intent, API endpoint, token
organization, and a random per-attempt nonce before sending the create. The
create request carries the usual lease labels plus `attempt-<nonce>`; Sprites
stores labels atomically with the Sprite.

Crabbox never treats the create reply as identity evidence. After every create,
and on every replay, it reads the Sprite by name and adopts it only when its
name, organization, lease and slug labels, and attempt nonce all match the
recorded intent. It then binds the immutable Sprite `id`; later reads must
match it exactly. A Sprite with the same name but any other labels, nonce,
organization, or `id` produces `lease_id_conflict` and is never deleted.

| Interrupted step | Replay outcome |
| --- | --- |
| Create reply lost, Sprite exists | Adopted after attestation; no second create |
| Create outcome unknown and name absent | Refused; claim retained, no second create |
| Sprite bound, then deleted out of band | `lease_id_conflict`; `stop` records absence |

A 404 only proves absence after the token's organization is confirmed to match
the claim, since a token for another organization sees every foreign Sprite as
missing. Failed or ambiguous observations retain the claim; a confirmed
absence can settle even an interrupted create without recreating it.

The API currently exposes only deletion by mutable name, with no immutable-ID
or conditional DELETE. Crabbox therefore refuses to delete a live fixed Sprite,
even after verifying its recorded ID, and retains its claim. The error identifies
the name, recorded ID, and organization for manual cleanup. Inspect that resource
in the recorded organization and remove it through the provider's own controls;
then run `crabbox stop --provider sprites <lease-id>` again. Crabbox confirms
absence in the same organization before recording a `released` tombstone.
Never delete a same-name replacement whose immutable ID differs.

Raw names and `spr_`-prefixed names enforce the same fixed-lease nonce and
identity checks. After confirmed absence, the retained tombstone prevents lease
ID reuse; `status` reports `released` and repeated `stop` is a no-op.

If a create was submitted but the Sprite is absent before its immutable ID is
recorded, Crabbox cannot distinguish failed creation from external deletion.
Replay refuses instead of recreating it. Verify manual cleanup and stop the
old lease before using a new lease ID. A matching live Sprite can still be
recovered after a lost reply by validating its organization, labels, and nonce.

## Live smoke

Run a live smoke when you change Sprites lifecycle, SSH bootstrap, the proxy
command, or cleanup behavior.

```sh
export SPRITES_TOKEN=...
go build -trimpath -o bin/crabbox ./cmd/crabbox
CRABBOX_LIVE=1 \
CRABBOX_LIVE_PROVIDERS=sprites \
CRABBOX_LIVE_REPO=/path/to/my-app \
scripts/live-smoke.sh
```

The shared harness exits before any Sprites `warmup`, `status`, `ssh`, `run`,
`list`, or `stop` command when the `sprite` CLI is missing. With
the CLI and token configured, it creates one short-lived sprite, waits for SSH,
verifies `ssh`, runs one command, lists normalized Sprites inventory, and stops
the lease.

For manual debugging, run the same lifecycle directly:

```sh
export SPRITES_TOKEN=...
go build -trimpath -o bin/crabbox ./cmd/crabbox

bin/crabbox warmup --provider sprites --timing-json
lease=<slug-or-cbx_id-from-warmup-output>

bin/crabbox status --provider sprites --id "$lease" --wait
bin/crabbox ssh --provider sprites --id "$lease"
bin/crabbox run --provider sprites --id "$lease" --shell 'echo crabbox-sprites-ok'
bin/crabbox list --provider sprites
bin/crabbox stop --provider sprites "$lease"
```

Expected results:

- `warmup` creates a `crabbox-<slug>` sprite and prints `provider=sprites`, a
  Crabbox lease ID, a slug, and the sprite name.
- `status --wait` confirms SSH readiness for the Linux lease.
- `ssh` prints a command that includes `ProxyCommand=sprite proxy -s %h -W 22`.
- `run` prints `crabbox-sprites-ok`.
- `list` shows Crabbox-owned sprites (those whose name starts with `crabbox-` or
  that carry the `crabbox` / `lease-cbx-*` labels).
- `stop` deletes the sprite and removes the local claim and key.

## Gotchas

- An `--id` can be a Crabbox lease ID, a local slug, a `spr_<sprite-name>` ID, or
  a raw sprite name.
- A raw sprite that Crabbox did not create can only be adopted with `--reclaim`.
- If `sprite proxy` cannot connect, SSH readiness and execution fail even when
  the Sprites API can see the sprite. Plain `status` of a sprite that is not
  running still uses only the API.

## Related docs

- [Feature: Sprites](../features/sprites.md)
- [Provider backends](../provider-backends.md)

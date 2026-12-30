# Architecture

Crabbox is a generic remote execution layer for software testing. A local CLI
leases a short-lived machine, syncs the current checkout, runs commands, and
returns logs, timing, results, and artifacts — without baking project-specific
setup into the base image. The boundary is deliberate: Crabbox owns leasing,
connectivity, sync, run recording, and cleanup; the repository under test owns
language runtimes, dependencies, services, and secrets through its own setup,
[Actions hydration](features/actions-hydration.md), devcontainer, Nix/mise/asdf
config, or shell scripts.

The architecture separates the _control plane_ from _command execution_. The
broker serializes lease and provider state, while the CLI keeps SSH keys local
and streams command I/O directly between the developer machine and the leased
box. That keeps provider credentials out of the box, keeps user secrets out of
broker state, and leaves room for both plain-SSH providers and delegated runner
systems.

## System Overview

Crabbox has three parts:

- **CLI** — a local Go binary (`cmd/crabbox`, `internal/cli`) used by
  developers, CI operators, and agents.
- **Coordinator** — shared `FleetCoordinator` behavior with either a Cloudflare
  Worker/Durable Object runtime or a Node.js/PostgreSQL runtime (`worker/src`,
  `worker/node`).
- **Runners** — managed cloud machines, self-hosted VMs, BYO SSH hosts, or
  delegated sandboxes that actually run commands. See the
  [provider reference](providers/README.md).

For normal CLI leases, the coordinator manages leases and the CLI executes
work. Runners do not call back to the coordinator for ordinary command
execution; lease bridges (WebVNC, code-server, egress) are the only on-demand
paths that route runner traffic through it. The dedicated
[private AWS workspace service](features/aws-private-workspaces.md) is a
separate route-scoped API deployment that bootstraps an SSM-only workspace from
the coordinator and exposes no SSH path.

```text
developer machine
  crabbox CLI ----------- SSH + rsync (data plane) ----------> leased box
    |                                                              ^
    | HTTPS JSON, Bearer auth (control plane)                      |
    v                                                  provider cloud API
coordinator ----------------------------------------------->  (provision)
  Cloudflare Worker + Durable Object
  or Node.js + PostgreSQL/pg-boss
  (lease / run / usage state, cleanup scheduling, live bridges)
```

## Execution Modes

Provider backends (`internal/cli/provider_backend.go`) support these execution
and control modes:

- **Brokered (coordinator) mode** — chosen when the provider declares
  `Coordinator: supported` _and_ a broker URL is configured
  (`CRABBOX_COORDINATOR` or `config set-broker`). The provider's SSH backend is
  wrapped in a `coordinatorLeaseBackend`: lease lifecycle goes through the
  coordinator over HTTPS, but the CLI still drives SSH, rsync, and command execution
  **directly** to the runner. The brokered set is the five managed cloud
  providers (`aws`, `azure`, `daytona`, `gcp`, `hetzner`) plus owner-donated
  container capacity (`serve`). Serve requires the coordinator.
- **Direct SSH mode** — the provider returns an SSH lease backend but no broker
  is configured. The CLI provisions and connects against the cloud or host API
  itself; no coordinator is involved. The five brokerable providers fall back to this
  when no broker URL is set, and every other SSH-lease provider (`ssh`,
  `parallels`, `proxmox`, `runpod`, and so on) always runs here.
- **Registered direct mode** — `broker.mode: registered` keeps the same direct
  SSH provider lifecycle but registers lease metadata and heartbeats with the
  coordinator. It can list and share portal bridges, but cannot directly call
  the provider, charge the resource to managed usage, or place it in a ready
  pool. By default release removes only metadata; an explicitly bound outbound
  runtime adapter can perform a user-confirmed workspace delete.
- **Delegated mode** — the provider implements a delegated-run backend (e.g.
  `e2b`, `modal`, `cloudflare`, `azure-dynamic-sessions`). The provider owns
  sync and execution end to end; the CLI calls `Warmup`/`Run` and never performs
  its own rsync. Delegated providers reject local-sync flags.
- **Service control** — providers such as Railway, FastAPI Cloud, and Unikraft
  Cloud expose their declared service lifecycle or inspection operations. They
  do not supply arbitrary Crabbox shell execution or checkout sync.

Provider kinds, coordinator modes, and feature sets are declared in each
adapter's `Spec()`; the type definitions live in
`internal/cli/provider_backend.go`.

## Lease Flow (brokered SSH provider)

1. The CLI loads config and authenticates with a signed GitHub login token or a
   shared/admin operator token.
2. The CLI generates a per-lease SSH key under
   `<user-config>/crabbox/testboxes/<lease-id>/id_ed25519` (RSA for AWS/Azure
   Windows).
3. The CLI sends `POST /v1/leases` with the lease ID (`cbx_<12 hex>`), slug,
   provider, target, machine class, TTL, idle timeout, the SSH public key, and
   provider-specific fields.
4. The coordinator validates identity and policy, checks provider readiness,
   and enforces cost/spend caps.
5. `FleetCoordinator` provisions the machine through the provider adapter (with
   region/market fallback) and persists the lease record through its runtime.
6. On publication of an active lease, the coordinator starts its idle clock and
   computes expiry from that idle deadline and the hard TTL measured from admission.
   Provisioning records use only the TTL deadline. The broker returns the lease ID,
   slug, host, SSH user/port, work root, and expiry.
7. The CLI waits for the `crabbox-ready` bootstrap marker.
8. The CLI seeds the remote Git tree when possible, compares sync fingerprints,
   and rsyncs changed files (see [Sync](#sync-and-hydration)).
9. The CLI hydrates the worktree against the base ref, optionally via
   [Actions hydration](features/actions-hydration.md).
10. The CLI runs the command over SSH, streaming stdout/stderr (or capturing to
    a local file with `--capture-stdout`).
11. The CLI heartbeats while work runs: each `POST .../heartbeat` touches
    `lastTouchedAt`, recomputes idle expiry up to the TTL cap, and attaches a
    best-effort Linux or macOS telemetry snapshot when SSH is reachable.
12. The CLI releases the lease unless `--keep` is set.
13. A Durable Object alarm or pg-boss maintenance job reaps expired leases and
    orphaned cloud resources.

## Coordinator Entry And Auth

`worker/src/coordinator-entry.ts` contains shared routing and auth. Cloudflare's
`worker/src/index.ts` forwards fleet requests to one Durable Object instance
(`FLEET.idFromName("default")`); `worker/node/server.ts` forwards them to the
Node runtime:

Serve relay admission uses the normal authenticated Fleet routes. After a
single-use admission, the Worker upgrades the connection in a dedicated
`ServeRelayDurableObject` addressed by session ID. Node uses the same session
engine outside its lifecycle queue. Neither implementation sends SSH data
frames through Fleet or stores them in the coordinator database.

- `GET /v1/health` returns liveness; `GET /` redirects to `/portal`.
- `/v1/auth/*`, `/portal/login`, and WebSocket upgrades for the live bridges go
  to `FleetCoordinator` without the normal portal-session authentication;
  `/portal/logout` remains authenticated and same-origin gated.
- `/v1/internal/*` is 404 externally; runtime schedulers invoke maintenance
  internally.
- Everything else passes through `authenticateRequest` and is forwarded with
  auth context injected via `requestWithAuthContext`.

Auth (`worker/src/auth.ts`) requires a Bearer token, matched in order:
`CRABBOX_ADMIN_TOKEN` (admin), `CRABBOX_SHARED_TOKEN` (non-admin shared), then a
signed user token (prefix `cbxu_`, HMAC-SHA256, 180-day default expiry) minted
after GitHub OAuth login verifies allowed org membership. The signed token keeps
the OAuth credential encrypted under the session secret so request authentication
can periodically revalidate the immutable GitHub account ID and current org/team
membership. An optional Cloudflare
Access JWT (`cf-access-jwt-assertion`) can supply the owner identity. The
coordinator injects `x-crabbox-auth`, `-admin`, `-owner`, `-org`, and `-github-login`
headers. The portal converts one unique `__Host-crabbox_session` host-only
cookie into a Bearer token and rejects duplicate session cookies.

## Fleet Coordinator And Runtime Adapters

One logical `FleetCoordinator` (`worker/src/fleet.ts`) owns:

- **Lease state** — `lease:*` records (`LeaseRecord` in `worker/src/types.ts`):
  provider, target, class/server type, cloud ID, host, SSH user/port, owner/org,
  sharing, TTL/idle timeout, cost estimates, state
  (`active|released|expired|failed`), telemetry history, cleanup metadata, and
  optional Tailscale/pond/exposed-port fields.
- **Brokered native checkpoints** — provider-neutral
  `worker/src/checkpoints.ts` owns versioned `checkpoint:*` records, sorted
  `checkpoint-due:*` deadlines, exact `checkpoint-resource:*` reverse claims,
  hashed use claims, promotion pins, and ordered audit events. Storage
  transactions fence create/use/delete generations; provider-specific AWS,
  Azure, and GCP identity verification and deletion remain adapter-owned.
  Manual retention is the default and local checkpoint records are caches,
  never ownership authority.
- **Cost and spend caps** (`worker/src/usage.ts`) — `enforceCostLimitUsage` checks
  active-lease counts and monthly reserved-USD budgets (global / per-owner /
  per-org) from `CRABBOX_MAX_*` env. Over-limit requests get HTTP 429
  `cost_limit_exceeded`. Cost = hourly rate × TTL, where the rate comes from a
  `CRABBOX_COST_RATES_JSON` override, then a provider live price, then built-in
  defaults.
  Shared predicates in `worker/src/lease-state.ts` keep accounting, host
  reservations, and lifecycle handling aligned: active/provisioning rows remain
  live until a terminal transition, even after a heartbeat deadline, and
  registered inventory stays outside managed usage.
- **Usage accounting** — `usageSummary` aggregates leases per
  owner/org/provider/server type for the month; served at `GET /v1/usage`.
- **Cleanup and expiry** — runtime alarms/jobs and reconciliation run maintenance:
  `expireLeases` deletes the cloud server for active leases past `expiresAt`
  (retrying after a 5-minute backoff on failure), then optional AWS and Azure
  orphan sweeps, then `scheduleAlarm` arms the next alarm at the soonest pending
  expiry.
- **Runs, run events, run logs, and telemetry** — see
  [What Flows on a Run](#what-flows-on-a-run).
- **Live bridges** — WebSocket relays for WebVNC (agent ↔ viewer), the
  code-server proxy, and egress (host ↔ client), plus a `/v1/control` socket for
  run-event subscriptions and lease heartbeats. Cloudflare can hibernate
  sockets; Node keeps them in process and clients reconnect after restarts.
  WebVNC retains unpaired opening frames in the agent socket attachment and
  delivers them once when a viewer connects after reconstruction. Existing socket
  attachments remain valid without this optional state; an idle bridge whose
  greeting was lost before the upgrade needs a bridge reconnect or reset.
- **Provider operations** — per-provider adapters (`aws.ts`, `azure.ts`,
  `daytona.ts`, `gcp.ts`, `hetzner.ts`, `ovh.ts`) handle provision/release and their
  supported image, identity, and capacity hooks. The core stays provider-neutral
  through hooks such as `prepareLeaseCreate`,
  `createServerWithFallback`, `finalizeLeaseCreate`, and `hourlyPriceUSD`.

Azure and GCP share an instance-scoped expiring-token cache. Concurrent requests
on one client join the same refresh; failures clear the pending refresh so a
later request can retry. Token acquisition, refresh margins, expiry calculation,
and metadata-server trust/retry rules remain adapter-owned. Caches are neither
global nor persisted, and do not fall back to expired credentials.

Binary hex/base64 encoding and SHA-256 formatting live in `worker/src/encoding.ts`,
independent of authentication. Text digests use UTF-8; binary digests preserve
the supplied view and byte offsets. Token formats, validation, signing, and
encryption key derivation remain with the protocols that own them.

Runtime-specific persistence and scheduling stay behind `CoordinatorRuntime`:

Fleet, host-reservation, and checkpoint scans share the ordered, bounded
`coordinatorStorageEntries` iterator in `worker/src/storage-scan.ts`. It fetches
the next page only after the current page is consumed. Callers retain their
page sizes, cache policy, transaction scope, and early-exit conditions;
checkpoint claim expiry still applies each transition sequentially. Destructive
first-page draining and maintenance with persisted cursors remain separate.

| Runtime    | Durable state               | Scheduling                                     | WebSockets                               |
| ---------- | --------------------------- | ---------------------------------------------- | ---------------------------------------- |
| Cloudflare | Durable Object storage      | DO alarms plus scheduled Worker reconciliation | Hibernating WebSockets                   |
| Node.js    | PostgreSQL `crabbox` schema | pg-boss `crabbox_jobs` schema                  | In-process `ws`; reconnect after restart |

The Node runtime currently requires one service replica because lifecycle
serialization and live bridge ownership are process-local. PostgreSQL and
pg-boss are durable, but horizontal replicas need distributed locking and
bridge routing first.

Maintenance selects bridge cleanup from live bridge owners and existing persisted
egress records, so ended leases with no bridge state require no repeated deletes,
including after coordinator restarts. Failed deletes retain their cleanup evidence.
Ready-pool maintenance reads only the leases referenced by its entries, and
interrupted-provisioning checks read journals only for recovery candidates.
Each maintenance pass collects candidate lease IDs once, then rereads their
current records at the owning phase. Final alarm selection still scans current
state so work admitted during provider I/O keeps its wakeup.

Alarm selection follows the maintenance owner's eligibility: elapsed prewarm
failure history does not remain a retry deadline, and durable provisioning owns
the wake for its leases. At the end of maintenance only, the same earliest overdue
source and record on consecutive passes receives a one-second backoff, doubling
to a 60-second cap. Deadlines within 10 milliseconds count as due. Classification
uses the underlying deadline even when a minimum delay clamps the scheduled wake
forward; pending run pruning is due work. All overdue
candidates share that backoff floor, capped by the earliest genuinely future
deadline so backoff never postpones another candidate's future wake. The streak
clears when no overdue candidates remain; a different earliest overdue record
starts a new streak. Run and checkpoint audit pruning
include their advancing cursors in the identity. While the earliest item remains
overdue, arms admitted during a pass bypass its backoff but preserve the existing
streak without escalating or resetting it. This in-memory guard resets on
eviction. Request-path
alarms and the independently merged provisioning due index remain immediate.

## Coordinator HTTP API

Lease lifecycle:

```text
GET  /v1/leases
GET  /v1/leases/{id-or-slug}
POST /v1/leases
POST /v1/leases/resource-constrained
PUT  /v1/leases/{canonical-id}/resource-constrained
POST /v1/leases/from-checkpoint
PUT  /v1/leases/{canonical-id}/from-checkpoint
POST /v1/leases/{requested-id}/cancel-create
POST /v1/leases/{id-or-slug}/heartbeat
POST /v1/leases/{id-or-slug}/release
POST /v1/leases/{id-or-slug}/tailscale
GET|PUT|DELETE /v1/leases/{id-or-slug}/share
```

Owner-scoped brokered native checkpoints:

```text
POST   /v1/checkpoints
GET    /v1/checkpoints
GET    /v1/checkpoints/{id}
GET    /v1/checkpoints/{id}/events
PATCH  /v1/checkpoints/{id}/retention
POST   /v1/checkpoints/{id}/use
DELETE /v1/checkpoints/{id}
```

Runs and observability:

```text
GET  /v1/runs
POST /v1/runs
PUT  /v1/runs/{run-id}
GET  /v1/runs/{run-id}
GET  /v1/runs/{run-id}/logs
PUT  /v1/runs/{run-id}/lease
POST /v1/runs/{run-id}/events
PUT  /v1/runs/{run-id}/events
POST /v1/runs/{run-id}/telemetry
POST /v1/runs/{run-id}/finish
```

Live bridges and tickets:

```text
.../webvnc/ticket | status | reset | agent
.../code/ticket | agent
.../egress/ticket | host | client | status
```

Service and admin:

```text
GET  /v1/health
GET  /v1/whoami
GET  /v1/usage
GET  /v1/pool
GET  /v1/providers/{provider}/readiness
GET  /v1/runners
POST /v1/runners/sync
POST /v1/images
POST /v1/images/{id}/promote
GET  /v1/images/{id}/fast-snapshot-restore
POST /v1/artifacts/uploads
GET  /v1/admin/leases
GET  /v1/admin/leases/{id}/retire-create
POST /v1/admin/leases/{id}/retire-create
GET  /v1/admin/lease-audit
POST /v1/admin/leases/{id-or-slug}/release | delete
GET  /v1/admin/hosts
GET  /v1/admin/aws-orphan-sweep
POST /v1/admin/aws-orphan-sweep
GET  /v1/admin/azure-orphan-sweep
POST /v1/admin/azure-orphan-sweep
```

`GET /v1/pool` and `/v1/admin/*` require admin authorization, from the admin token
or an existing immutable-owner GitHub admin grant. Non-admin user tokens scope
list, lookup, heartbeat, release, run mutation, and usage to the token's
owner/org. Run reads also permit every recorded backing lease owner so
shared-lease and replacement activity remains auditable without granting those
owners event, telemetry, or finish writes. The CLI client wraps these in
`internal/cli/coordinator.go`;
when a user request 404s or 401s, an admin-token fallback re-resolves and
retries as admin.

Lease list clients can negotiate `pagination=keyset-v1&projection=summary` on
`GET /v1/leases` or `GET /v1/admin/leases`. Each response scans at most `limit`
stored rows (default and maximum 100), applies visibility and filters, and returns
`pagination: "keyset-v1"` plus an optional opaque `nextCursor`. Pass that value as
`cursor` with the same filters until it is absent, even when `leases` is empty.
Pages use storage-key order, not creation-time order, and do not represent a
snapshot. Summaries omit creation events, telemetry history, and provisioning
attempts before redaction/serialization; detail endpoints retain those fields.

The cursor encrypts the last scanned key because that row may be invisible to the
caller. It grants no access: every page reapplies authorization. It uses the
existing session secret, otherwise the admin/shared/proxy secret; rotating that
secret invalidates outstanding cursors and callers must restart their listing.
No schema migration or new credential is required. A runtime without any of
these configured secrets returns the legacy response without the pagination
marker. Without negotiation, `/v1` preserves its full newest-first records,
default 100 and maximum 500 results. Summary projection is independently opt-in.

List and identity reads bypass the lifecycle queue. Slug resolution streams
history and retains at most two matches to detect ambiguity. Durable admission
streams cost accounting inside its storage transaction, retaining only live/access
records instead of the full lease history. These scans still do work proportional
to retained history; paging bounds each list request rather than introducing a
new persisted index or deleting diagnostic evidence.

Durable creation uses the existing maintenance inventory for provisional slug
selection instead of calculating monthly usage twice. This preparation uses
read-only provider-access records and ungated inventory reads; its result grants
no admission authority. The final storage transaction still validates the slug
and computes complete monthly accounting, including settled leases.

Maintenance discovers workspace, bridge, and lease candidates without holding
the lifecycle mutex. These paged discovery reads also opt out of Cloudflare's
storage input gate, allowing incoming lease reads and mutations to proceed
while a history page is pending. Discovery grants no authority: workspace
quarantine rereads each candidate under the mutex, and lease recovery and cleanup
retain their existing state and ownership fences. Full alarm reconciliation
remains serialized with deadline changes so a concurrent heartbeat or release
cannot lose its wakeup.

Existing-image promotion and deletion retain the lifecycle queue across provider
validation and catalog publication, with a shared 120-second provider deadline.
AWS and Azure requests default to 60 seconds, including response bodies; AWS
credential resolution, signing, retries, and backoff share that request budget.
Provider timeouts return HTTP 503 with `retry-after` and
`error: "provider_request_timeout"`; a mutation may have reached the provider, so
callers must retry against the retained ownership and publication state.

Mac host deletion reads its ownership claim under the mutex, verifies provider
identity and host tags outside it, then rereads the claim before the bounded,
serialized release. A changed claim returns 409. Tailscale preflight reads only
environment configuration and bypasses the lifecycle queue; its OAuth and auth-key
requests each have a 15-second deadline and retain the existing preflight statuses.

## What Flows on a Run

`crabbox run` (`internal/cli/run.go`). In brokered mode a run recorder mirrors
progress to the broker so the portal and `history`/`logs`/`events`/`results`
commands can read it back:

- `PUT /v1/runs/{id}` atomically admits a caller-known run and its first event,
  or returns the retained record for the same caller and original request.
  Legacy `POST /v1/runs` creates a coordinator-issued `RunRecord` in state `running`.
- New clients request `leaseBinding: true` at admission. When the run echoes it,
  `PUT /v1/runs/{id}/lease?previousLeaseID=...&leaseID=...` binds a newly acquired
  or replacement lease before execution. The first bind uses an empty previous ID.
  Fleet reads the lease and retains its owner for audit, without changing the run
  owner, writing an event, or relying on event delivery. An already-bound lease
  needs no second bind; replay cannot move a run back after replacement.
  `lease.created` remains best-effort history, not permission to execute.
  Upgrade the coordinator first: older clients and coordinators retain the event-based
  binding protocol. Once negotiated, a bind refusal never falls back to an event.
- Before dispatch, the CLI reads `GET /v1/leases/{id}?projection=summary` to
  check the same lease's identity, state and current expiry. The coordinator
  returns stored state without refreshing provider access or inspecting the
  machine. Ordinary lease inspection is unchanged. The command carries that
  expiry through SSH connection and remote setup, then checks it before user
  code starts. A final read accepts an earlier, still-valid embedded expiry
  after renewal; an undispatched staged command is rebuilt only when that
  expiry has passed or the current grant shortened below it.
- `PUT /v1/runs/{id}/events` (legacy clients use `POST`) streams phase-tagged events: `run.started`,
  `leasing.started`, `bootstrap.waiting`, `sync.started`/`finished`,
  `actions.hydrate.*`, `command.started`, stdout/stderr chunks,
  `command.finished`, `lease.released`.
- `POST /v1/runs/{id}/telemetry` posts periodic host samples.
- `POST /v1/runs/{id}/finish` reports exit code, sync/command durations, the log
  (chunked at 64 KiB, capped at 8 MiB), and parsed [results](features/test-results.md).
  The coordinator computes `durationMs`, sets state `succeeded`/`failed`, and records
  classification (`blockedStage`, `retryLikely`).

The Cloudflare runtime consumes one lifecycle upload at a time and retains that
body only through its serialized state transition. Waiting uploads remain streams;
a stalled lifecycle operation cannot accumulate whole run logs from every caller.
Bodyless reads and direct lease create, heartbeat, and release routes bypass this
upload queue, and reading an upload never holds the lifecycle mutex.

History GETs also bypass the lifecycle mutex: retained-history scans must not stall
run admission or terminal recording. Legacy attribution repair still commits in a
storage transaction. Run API responses include `Server-Timing`: `coordinator` is
outer request wall time (including authentication and dispatch), `fleet` includes
the Cloudflare upload/lifecycle queues, and `handler` is the route handler. These
nested durations overlap; subtract them to attribute queue/dispatch versus handler
waits, and compare `coordinator` with client wall time to estimate external transit.
Node responses include `coordinator` and `handler`; transport response streaming
after headers is outside these durations. Existing response bodies are unchanged.

Event polling and control subscriptions seek directly to the requested sequence
and read at most the requested page without filling the storage cache. Legacy
lease attribution scans events in bounded pages, retaining lease identities only.
Neither path loads an entire run's event payload into memory. An event append whose
upload or Durable Object dispatch throws returns HTTP 503
`run_event_append_unavailable`; the Worker does not replay it because a reset can
follow a committed event. Existing application error responses are preserved.

Other Durable Object dispatch failures return JSON with `Cache-Control: no-store`:
overload returns HTTP 503 `coordinator_overloaded` with `retryable: true` and
`Retry-After: 5`; runtime resets and known availability failures return HTTP 503
`coordinator_unavailable` with `retryable: true` and `Retry-After: 2`. Unknown or
application exceptions return HTTP 500 `coordinator_internal_error` without a
retry hint. The same classification applies to errors caught inside Fleet when
an actual Cloudflare storage operation failed. Application and provider callback
errors, and Node storage errors, keep their existing behavior. The storage adapter
preserves error identity and does not replay operations, including a write whose
commit acknowledgement was lost. Responses never expose the underlying exception
text for classified transient failures.

CLI reads retry interrupted connections (including EOF, socket resets/aborts,
closed sockets/pipes, and native HTTP idle-connection closes), timeouts,
HTTP 429/502/503/504 and raw Cloudflare HTTP 500 bodies
`error code: 1101`/`error code: 1102`, keeping their five-attempt, one-minute budget.
Idempotent run admission retries transient failures up to four attempts within
30 seconds, with a 10-second limit per attempt and the same body and captured
authentication. Both use exponential backoff with jitter and honor `Retry-After`
up to eight seconds; admission stops if the next delay would exceed its remaining
budget. Lease-create recovery and run-event replay contracts remain unchanged.

Deadline-bound checkpoint/image availability, `status --wait`, lease activation,
protected-egress recovery, and release observation opt their coordinator GETs into the wait owner's full
remaining budget. Each attempt is bounded to 30 seconds. Exponential backoff
with jitter is capped at eight seconds, while a longer `Retry-After` remains a
minimum wait. These waits do not inherit the ordinary five-attempt/one-minute
cutoff. The context changes only reads; mutations keep their replay contracts.

Provider adapters can implement `needsCleanupVerification(lease)` to require
fresh companion-resource proof on an explicit blocking deletion even when a
prior coordinator recorded cleanup complete. Core retains cleanup claims and
fences; the adapter owns which resources require verification and their exact
ownership checks. AWS uses this for recorded original root disks.

Coordinator API requests negotiate HTTP/2 over TLS when the server supports it,
so independent requests can share a connection. HTTP/1 coordinators and the
HTTP/1 WebSocket upgrade remain supported; both use the coordinator's same-origin
redirect guard. An ended control owner closes and
joins its local connection without waiting for a peer close handshake.

The command itself, file sync, and I/O streaming all happen **directly
CLI → runner over SSH** and never traverse the broker.

## Sync and Hydration

Sync runs only for SSH backends; delegated providers reject local-sync flags.
The high-level flow in `run.go`:

1. **Manifest** — `syncManifest` builds a NUL-delimited list of changed and
   deleted files from the local Git repo, size-checked by `checkSyncPreflight`.
   `crabbox sync-plan` previews this manifest without touching a box.
2. **Fingerprint short-circuit** — when enabled, a local fingerprint is compared
   to the remote one; identical fingerprints skip the sync entirely.
3. **Optional reset** — `--full-resync` / `--fresh-sync` resets the remote
   workdir first.
4. **Git seed** — the remote clones/fetches the base tree so rsync only ships
   the diff.
5. **rsync** — files transfer with `--files-from` against the manifest (Windows
   uses a native path); deleted paths are pruned.
6. **Finalize** — the remote Git-hydrates the worktree against the base
   ref/SHA, applies a mass-deletion guard, and records the new fingerprint.

Alternative seeding paths: `--fresh-pr` does a remote fresh checkout of a GitHub
PR (optionally applying the local patch), and
[Actions hydration](features/actions-hydration.md) reconstructs a workspace from
a GitHub Actions run.

## Machine Bootstrap

Bootstrap produces a minimal, neutral box: a `crabbox` user, SSH key-only auth,
Git, rsync, curl, jq, and a writable work root (default `/work/crabbox` on
Linux, `C:\crabbox` on Windows, `/Users/<user>/crabbox` on macOS). Readiness is
signaled by the `crabbox-ready` marker.

Language runtimes, Docker, services, dependencies, and secrets are _project_
setup, not base bootstrap. Use [Actions hydration](features/actions-hydration.md),
devcontainers, Nix, mise/asdf, or repository scripts for that layer. Prefer
provider snapshots/images once bootstrap is proven; cloud-init is fine for a
first pass.

## Config Sources

Precedence, highest first:

```text
flags > env > repo-local crabbox.yaml/.crabbox.yaml > user config > defaults
```

User config (YAML) can define the broker URL and token, profiles, machine
classes, provider defaults, sync excludes and behavior (checksum mode, Git
seeding, fingerprint skipping), env allowlists, capacity market/region strategy,
Actions hints, and trusted projects. See the [configuration reference](features/configuration.md).

Config must **not** store live leases, SSH private keys, or provider secrets.
Per-lease SSH private keys live under the user-config directory, outside repo
config. Provider secrets live in the coordinator runtime's secret environment
for brokered providers; for direct providers they come from the local SDK
credential chain.

## Defaults

| Setting           | Default                         |
| ----------------- | ------------------------------- |
| Lease ID format   | `cbx_<12 hex>`                  |
| User token prefix | `cbxu_`                         |
| TTL               | 5400 s (capped at 86400 s)      |
| Idle timeout      | 1800 s                          |
| SSH port          | 2222, fallback 22               |
| Machine class     | `beast`                         |
| Work root         | `/work/crabbox` (Linux)         |
| Run log           | 64 KiB chunks, 8 MiB stored cap |
| Cleanup retry     | 5 min                           |
| Bridge ticket TTL | 120 s                           |

## Failure Model

Assume the CLI can crash, SSH can disconnect, machines can fail to boot,
provider API calls can race or partially complete, and coordinator requests can
retry. Therefore:

- Lease creation is idempotent where practical.
- TTL/idle cleanup in coordinator state is authoritative.
- Provider resources carry labels so orphan sweeps can find them.
- Release is safe to call repeatedly.
- Machine delete tolerates already-deleted resources.

## Source of Truth

| Concern                    | Files                                                                                                   |
| -------------------------- | ------------------------------------------------------------------------------------------------------- |
| CLI command tree and flags | `internal/cli/cli_kong.go`, `internal/cli/app.go`                                                       |
| Backend selection / modes  | `internal/cli/provider_backend.go`                                                                      |
| Broker client              | `internal/cli/coordinator.go`, `provider_coordinator.go`                                                |
| Run / sync / lease         | `internal/cli/run.go`, `lease.go`                                                                       |
| Coordinator entry / auth   | `worker/src/coordinator-entry.ts`, `worker/src/index.ts`, `worker/node/server.ts`, `worker/src/auth.ts` |
| Fleet state / endpoints    | `worker/src/fleet.ts`, `types.ts`, `config.ts`, `usage.ts`                                              |
| Runtime adapters           | `worker/src/coordinator-runtime.ts`, `worker/node/node-runtime.ts`, `worker/node/postgres-storage.ts`   |

## Donated container capacity

The `serve` SSH-lease provider uses owner-scoped machines registered by the
outbound `crabbox serve` agent. `worker/src/serve.ts` runs in both coordinator
runtimes and owns placement, per-machine reservations, agent reports, and lost
machine detection. Normal lease records retain the existing provisioning,
active, released, expired, and failed states. Release is pending until an agent
heartbeat confirms container absence; capacity stays reserved until then.

The agent shares container creation and SSH bootstrap with local-container,
but uses explicit address binding, CPU shares, resource limits, named cache
volumes, an in-container deadline watchdog, and automatic container removal.
Serve can reuse prepared bootstrap images; every lease gets fresh SSH host keys.
Heartbeats are spaced from the previous response.
Clients transfer files and execute commands directly over SSH. See
[Serve](providers/serve.md) for the trust boundary and network requirements.

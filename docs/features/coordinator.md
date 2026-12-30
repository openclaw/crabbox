# Coordinator

Read this when you are:

- changing brokered lease behavior;
- debugging coordinator auth, health, pool, lease, run, or usage routes;
- deciding whether a behavior belongs in the CLI or in the Worker.

## What the coordinator is

The coordinator is an authenticated control plane that owns provider
credentials, lease state, run records, usage accounting, and live access
bridges. `FleetCoordinator` (`worker/src/fleet.ts`) contains the shared behavior
and runs through either:

- the Cloudflare Worker and one Fleet Durable Object (`worker/src/index.ts`);
- the Node.js service with PostgreSQL and pg-boss (`worker/node`).

The default `broker.mode: managed` lets brokerable providers (`aws`, `azure`,
`daytona`, `gcp`, and `hetzner`) transfer lifecycle operations to the coordinator.
Every other adapter runs direct from the CLI. A brokerable provider also runs
direct unless a broker URL is configured (`CRABBOX_COORDINATOR`, or
`config set-broker --url`).

Coordinator-backed adapters bind every exact lease response to the provider
selected by the CLI. Legacy responses may omit provider metadata and inherit
that selection, but a response naming an unknown or different provider is
rejected before the CLI converts or acts on the lease.

Mutating CLI requests for release, heartbeat (including idle-timeout and
telemetry updates), and Tailscale metadata carry the canonical selected
provider as `expectedProvider`. The coordinator compares it with the stored
record inside the same state transaction and returns a stable `409` identity
error before any mutation when they differ. Omitting `expectedProvider` remains
supported for older clients and provider-neutral portal flows; when supplied,
it must be a nonempty normalized provider name.

`broker.mode: registered` is provider-neutral. Provisioning, SSH, touch, and
cleanup remain in the direct adapter, while the CLI idempotently registers an
owner-scoped lease record with the coordinator. This enables portal inventory,
sharing, and outbound WebVNC for external, KubeVirt, static SSH, local, and other
direct SSH providers without giving the coordinator provider credentials.
Registered inventory metadata never grants authority to select or invoke a
different provider adapter.
By default coordinator release and expiry remove only the registration. A
registered lease can instead bind an outbound runtime adapter and workspace ID;
the portal then confirms provider deletion through that adapter before removing
the registration. Registered records remain excluded from provider access
reconciliation, ready pools, image operations, orphan sweeps, and cost totals.

For normal CLI leases, the coordinator brokers the **control plane**, not the
data plane. Lease lifecycle, run recording, usage, and bridges flow through the
coordinator over HTTP. SSH readiness, rsync, command execution, and output
streaming happen directly from the CLI to the runner host and never traverse
the coordinator. The dedicated
[private AWS workspace service](aws-private-workspaces.md) is a separate
SSM-only workspace API path. See [Architecture](../architecture.md) for the full
topology.

Legacy create failures use an optional synchronous `provisioningFailureEvidence`
provider capability. AWS and Hetzner report facts from their own failure markers,
resource identities, and owned key evidence against the current read-only lease
snapshot. The coordinator calls it only after the lease reread, generation check,
and existing cleanup-custody and unresolved-resource guards. This hook is pure:
it performs no I/O, state writes, or recovery scheduling. Core retains generic
typed cleanup claims and uncertain outcomes, and owns all state transitions,
retention decisions, cleanup custody, completion, and retry scheduling.
Provider-private errors do not acquire another adapter's cleanup authority.

Cancellation after provisioning starts remains uncertain until resource evidence
resolves it; a missing cloud ID alone never proves that allocation did not happen.
Core can schedule immediate cleanup for an owned pending key when there is no
remaining allocation uncertainty or recorded resource. Otherwise cleanup keeps
the normal five-minute retry delay and the unresolved allocation evidence.

Alarm reconciliation, maintenance discovery, provider-access collection, live
slug lookup, and registration conflicts use a durable maintenance-candidate
index after bounded backfill. Membership is updated beside every lease write;
terminal history without pending work is excluded. A daily bounded audit repairs
missing entries, and version changes restore the full-history fallback until
backfill finishes. History, accounting, and resource-ownership scans continue to
read all leases. See the [overload audit](../diagnostics/coordinator-overload.md)
for coverage, completion logs, and remaining work.

## Durable Azure provisioning

`CRABBOX_DURABLE_PROVISIONING_ADMISSION=true` opts new eligible creates into the
versioned durable provisioning controller. It defaults to off. Eligibility is
evaluated after provider defaults and promoted images resolve: initially only
ordinary and fixed-ID Azure native Windows `normal`, amd64, managed OS disks
created from VM images qualify. Snapshot/copy-disk, ephemeral, WSL2, workspace,
registered and other-provider requests keep their existing provisioning paths.
An unsupported effective default is not advertised as resumable by readiness.

The existing server-only `CRABBOX_SESSION_SECRET` must be stable, distinct from
the shared token, and at least 32 characters. Missing or unsuitable material
configuration returns `424 continuation_unavailable` before durable admission;
the coordinator does not create a key or fall back to a provider/shared token.
Provider readiness includes `resumableProvisioning` with scope support,
admission availability, and missing material configuration.

Clients opt into an asynchronous create response with `Prefer: respond-async`.
An admitted supported job returns `202 {lease}` with `lease.state=provisioning`,
`Location`, `Retry-After`, and `Preference-Applied: respond-async`. The envelope
does not change. A create-attempt token alone is not async negotiation. Initial
requests without the preference retain a synchronous facade; ordinary token
replay and fixed PUT keep their existing status/intent contracts. Older brokers
may ignore the preference. Clients must confirm the canonical create intent,
then observe readiness within their original acquisition budget.
Durable fixed-ID admission also retains a private request fingerprint, allowing
the same request to rebind after deployment defaults change without serializing
the lease configuration or accepting a changed caller intent.

Admission commits the canonical attempt, lease, private operation, sealed
material and due entry atomically. Restarted controllers use the frozen
provider plan and original deadline. Disabling new admissions does not disable
existing journals. Publication is a separate durable phase; cancellation and
expiry remain authoritative over late provider results. Fixed-ID caller
disconnection does not cancel the retained operation; explicit release does.

Operation plans, attempt journals, claims and sealed bootstrap/admin-password
material live outside lease records and are never returned by lease GET/list or
portal serialization. Material is purged at terminal publication or when durable
cancellation, retention or expiry irrevocably disables forward work. Settlement
and exact owned cleanup use the nonsecret journals and provider authentication,
so retiring the VM password/bootstrap or losing the session key does not prevent
cleanup. Key loss or tampering still blocks forward replay. Unsupported or
quarantined records retain their material until their authority is understood;
resource and deletion evidence are preserved independently.

## CLI request budgets

Read-only lease lookups (including authoritative provider metadata), lease
lists and audits, pool inventory, run history/events/logs, health, identity, and
provider readiness use a 60-second total read budget. Each attempt allows
30 seconds, including authentication and response-body reads.
HTTP and HTTPS targets retain the native transport, proxy configuration and
verifier on every attempt; the CLI never switches automatically to external curl.
An earlier caller deadline always wins, and cancellation interrupts both requests
and backoff waits.

These GETs retry timeouts, connection resets or interrupted responses, HTTP
502–504, and HTTP 429, up to five attempts. Backoff grows from one to two, four,
and eight seconds with jitter, capped at eight seconds. `Retry-After` seconds
or HTTP dates are honored up to that cap. The CLI prints one concise
`coordinator read retry 1/4 reason=...` line on stderr when retries begin.
HTTP 400/401/403/404/409 and other terminal errors return immediately.

The per-attempt deadline stays at 30 seconds to leave room for a fresh request
within the total budget. Mutations never gain retries through this policy;
their existing token-bound replay contracts are unchanged. Terminal receipt
verification also keeps its single-request behavior: the run finalization owner
controls retries and shares its original 60-second deadline with the finish POST
and receipt GET, without adding the read policy's 30-second attempt cap.
HTTP heartbeats retain the 30-minute mutation budget because a changed source policy can require
a provider access refresh. Automatic heartbeats and best-effort foreground
lease touches retain their shorter 20-second caller budgets. Provisioning and
image operations retain the 30-minute HTTP budget.

Before releasing a lease, `stop` allows ten seconds for its preliminary lookup.
If that lookup fails, ordinary stop can use the existing provider-scoped release
request; provider identity errors still fail closed, and `stop --force` still
requires successful inspection. Caller cancellation stops the command rather
than starting this fallback. Release attempts and cleanup observation retain
their existing separate budgets. An uncertain cleanup result preserves the
local claim and SSH artifacts; a request timeout is not proof of remote failure
or successful deletion and does not add mutation retries.

## Responsibilities

The fleet coordinator owns:

- authentication of every broker request;
- lease lifecycle: create, look up, heartbeat, release, expire, share;
- provider credentials and provider operations (provision, release, images,
  identity, Mac hosts, capacity fallback, orphan sweep);
- owner/org-scoped brokered native checkpoint records, opt-in unused expiry,
  bounded checkpoint/fork-claim admission, generation-fenced fork claims,
  recent checkpoint audit events, promotion pins, and exact provider cleanup;
- cost and active-lease guardrails enforced at create time;
- usage aggregation by owner, org, provider, and instance type;
- run records, run events, run logs, and per-run telemetry;
- live bridges (WebVNC, code-server, mediated egress) and the run-event control
  socket;
- artifact-upload credentials and scoped upload URLs;
- expiry and cleanup, driven by Durable Object alarms or durable pg-boss jobs
  plus periodic reconciliation.

The PostgreSQL runtime retries serialization/deadlock contention with bounded
jittered backoff so parallel checkpoint shard claims do not lose authoritative
use counts or replay provider mutations inside retried storage transactions.

## Authentication

Every request below the public health route requires an authenticated identity,
resolved in this order (`worker/src/auth.ts`):

1. **Admin token** — matches `CRABBOX_ADMIN_TOKEN`. Grants admin scope.
2. **Shared operator token** — matches `CRABBOX_SHARED_TOKEN`. Non-admin scope,
   owner from `CRABBOX_SHARED_OWNER`.
3. **Signed user token** — prefix `cbxu_`, an HMAC-SHA256 signature over a
   base64url payload, keyed only by `CRABBOX_SESSION_SECRET`. The session secret
   must be configured and distinct from `CRABBOX_SHARED_TOKEN`. Issued by GitHub
   OAuth login; default 180-day expiry. Carries `owner`, `org`, GitHub `login`,
   and an encrypted OAuth credential used to revalidate allowed org/team
   membership on requests.
4. **Trusted reverse-proxy identity** — opt-in through
   `CRABBOX_TRUSTED_USER_HEADER` on the Node runtime, accepted only from peers in
   `CRABBOX_TRUSTED_PROXY_CIDRS`; the authenticated ingress must also strip
   caller-supplied copies of that header.

An optional Cloudflare Access JWT (`cf-access-jwt-assertion`, verified against
`CRABBOX_ACCESS_TEAM_DOMAIN` and `CRABBOX_ACCESS_AUD`) supplies the verified
owner email for admin and shared-token requests.

After auth, the coordinator strips inbound Access headers and injects a trusted
context for the fleet implementation: `x-crabbox-auth`, `x-crabbox-admin`,
`x-crabbox-owner`, `x-crabbox-org`, and `x-crabbox-github-login`. The portal
stores a distinct `cbwp_` browser-session credential in the unique
`__Host-crabbox_session` host-only cookie. The coordinator accepts that audience
only from the cookie-authenticated portal path and marks it as a trusted portal
session; normal API Bearer authentication rejects it. Legacy `cbxu_` portal
cookies remain usable for ordinary portal pages but cannot initiate pairing.
Duplicate session cookies fail closed.

GitHub user tokens are scoped to their owner/org for lease, run, log, and usage
routes. Admin scope (admin token, or shared token where allowed) is required for
`GET /v1/pool`, all `/v1/admin/*` routes, `POST /v1/images`, and the image
sub-routes.

The [read-only device pairing](device-pairing.md) surface uses a separate
`crabbox-device` principal. It can only list and inspect credential-free lease
status, never inherits owner or admin authority, and revalidates the paired
GitHub owner on every request.

## API surface

The shared entry router answers `GET /v1/health` and redirects `/` to `/portal`
directly, routes auth, portal-login, and bridge websocket upgrades to the fleet
unauthenticated, rejects `/v1/internal/*` externally, and otherwise
authenticates and forwards to the fleet. Cloudflare cron or pg-boss
reconciliation runs maintenance.

Health is public and uncached. On Cloudflare it includes `version.id` and
`version.tag` from the existing version metadata binding, so deployment checks
can match the serving version to the uploaded commit. Other runtimes omit
`version` when that binding is unavailable. Health does not access fleet storage.

Public and user-scoped routes:

```text
GET    /v1/health
GET    /v1/whoami
GET    /v1/providers/{provider}/readiness
GET    /v1/control                       (websocket: run events + heartbeats)
POST   /v1/leases
POST   /v1/leases/from-checkpoint
PUT    /v1/leases/{canonical-id}/from-checkpoint
PUT    /v1/leases/{canonical-id}       (fixed-ID idempotent create)
PUT    /v1/leases/{id}/registration
GET    /v1/leases
GET    /v1/leases/{id-or-slug}
POST   /v1/leases/{id-or-slug}/heartbeat
POST   /v1/leases/{id-or-slug}/release
POST   /v1/leases/{requested-id}/cancel-create
POST   /v1/leases/{id-or-slug}/tailscale
GET    /v1/leases/{id-or-slug}/share
PUT    /v1/leases/{id-or-slug}/share
DELETE /v1/leases/{id-or-slug}/share
POST   /v1/checkpoints
GET    /v1/checkpoints
GET    /v1/checkpoints/{id}
GET    /v1/checkpoints/{id}/events
PATCH  /v1/checkpoints/{id}/retention
POST   /v1/checkpoints/{id}/use
DELETE /v1/checkpoints/{id}
POST   /v1/runs
PUT    /v1/runs/{run-id}
GET    /v1/runs
GET    /v1/runs/{run-id}
GET    /v1/runs/{run-id}/logs
GET    /v1/runs/{run-id}/events
POST   /v1/runs/{run-id}/events
POST   /v1/runs/{run-id}/telemetry
POST   /v1/runs/{run-id}/finish
POST   /v1/artifacts/uploads
GET    /v1/runners
POST   /v1/runners/sync
GET    /v1/usage
POST   /v1/adapters/{adapter-id}/ticket
GET    /v1/adapters/{adapter-id}
GET    /v1/adapters/{adapter-id}/agent    (websocket; one-time ticket auth)
*      /v1/adapters/{adapter-id}/proxy/v1/workspaces/...
```

Current CLIs bind each ordinary `POST` create to a fresh opaque attempt token
and repeat only that same token after an ambiguous response. `cancel-create`
persists a permanent token-bound cancellation tombstone, including when it
arrives before the create request, and releases only the matching canonical
generation if one was already accepted. Concurrent same-token POSTs replay that
canonical provisioning or active lease instead of competing for its ID.
An unbound canceled tombstone rejects only that exact owner/org/token operation;
it does not reserve the provisional ID against a fresh token or a fixed,
registered, or workspace lifecycle. Pending and canonical-bound attempts remain
global ID reservations.
An exact `502 tailscale_unavailable` response stops create replay because the
coordinator rejected Tailscale preparation before provider allocation. The CLI
still cancels its ordinary create attempt and reports the original error; fixed
ID operations retain their existing caller-owned recovery. Other server errors
and transport failures continue to use the same-token recovery path.
Tokenless POSTs from older CLIs remain supported with their previous behavior,
but they do not gain this cancellation guarantee. Roll out the coordinator
before distributing a CLI that sends create attempts; once token-bound creates
begin, do not roll the coordinator back to a version that ignores their
tombstones. A newer CLI against an older coordinator fails cancellation closed
rather than falling back to an unsafe ID-only release.

Checkpoint creation derives owner, canonical organization, provider, and exact
provider scope from the authoritative source lease. Global/owner/org admission
and the durable `creating` reservation share one serializable transaction
before provider mutation; only an exactly owned AWS, Azure, or GCP resource
can publish the checkpoint. Forks use transactionally bounded, renewable,
generation-bound claims and the narrowly validated
`/v1/leases/from-checkpoint` route instead of relaxing ordinary lease image
overrides. Manual retention is the default; explicit unused expiry, use claims,
deletion retries, and audit tombstones share the coordinator's sorted
checkpoint due index and scheduler. `/v1/checkpoints/{id}/events` exposes only
the retained recent audit suffix: at most 256 ordered events per checkpoint,
not complete lifetime history.
Receipt-bearing run finishes use the same fail-closed rollout rule. After every
successful finish response, the CLI retrieves the stored receipt and requires
an exact signed match before marking the run recorded. A coordinator that
predates receipt persistence may accept the unknown finish field, but its
missing receipt endpoint makes the new CLI fail visibly. Legacy CLIs may still
finish without receipts. For the v2 to v3 transition, stage the CLI and
drain signed v2 writers before activating their upgraded coordinator. See the
[cohort rollout procedure](history-logs.md#command-binding-and-upgrades).

Run-history finish retries transient HTTP 5xx, HTTP 429, and transport failures
up to three times within one 60-second budget. Between attempts the CLI waits
250 ms or, if longer, the cooldown requested by the finish or receipt response
in `Retry-After` (capped at eight seconds).
Each attempt sends the same terminal payload; the coordinator fingerprints it,
returns the existing result on an identical replay, and rejects conflicting
finishes with HTTP 409. The terminal record, receipt, log reference, and final
event commit together. If the commit acknowledgement fails, an uncached
transactional reread can confirm that exact finish without adding another event.
Referenced logs are preserved; an unreadable result retains staged logs and
returns the original error for client recovery. Exhausting the retry budget
still reports terminal recording failure with the run ID and receipt recovery
command. A successful lease release alone does not confirm run-history finish.

Legacy create admission commits the bound attempt, canonical provisioning lease,
and recovery wake together. Publication likewise commits the active lease,
attempt's cloud identity, access bookkeeping, and wake in one storage transaction.
Provider calls remain outside those transactions. Only explicitly retryable
storage failures receive up to three transaction attempts with jitter, with no
new attempt started after the 500 ms retry budget. An ambiguous commit triggers
an uncached, transactional reread of the exact lease, attempt, and wake. Missing,
changed, or unreadable evidence retains uncertainty; it never authorizes another
provider allocation. The existing token/owner/org/generation and cancellation
fences still apply.

Lease create admission has a 30-second deadline, including time waiting for the
coordinator lifecycle mutex and durable provider preparation. If admission has
not begun committing by then, the coordinator returns HTTP 503
`lease_admission_timeout` with `retryable: true` and `Retry-After: 2`. Expired
admission work cannot later write a lease; clients can retry the same lease ID
and create-attempt token. Once the admission commit begins, it finishes normally,
and this deadline does not limit subsequent provider provisioning. For
`POST /v1/leases/from-checkpoint`, binding the checkpoint use claim is the
commit point: a bound claim cannot be reopened for a same-token retry, so the
deadline no longer applies after it.

The Cloudflare Worker retries an ordinary token-bound `POST /v1/leases` or
`POST /v1/leases/resource-constrained` once against a fresh Durable Object stub
after a thrown runtime-reset error. Unbound
POSTs, other mutations, and returned HTTP 5xx responses do not receive this
boundary replay. Request/response fields and status contracts are unchanged.
This does not enable durable provisioning admission or repair absent ownership
records. Same-runtime unsettled creates retain the existing protection against
age-only cleanup; reconstruction uses a fresh runtime generation.

Pending legacy creates retain a maintenance wake at most one minute away. On the
first tick that observes lost runtime ownership, a hostless interrupted create
becomes `failed` with `provisioningFailureRetryable=true` and
`provisioningResourceMayExist=true`. Polling clients stop waiting immediately;
same-attempt replay returns the terminal lease and its interruption cause.
Retryable recovery is not permission to allocate again: AWS legacy attempts do
not retain frozen launch inputs, so recovery never reissues `RunInstances`.
The five-minute settle and thirty-minute absence-confirmation windows apply only
to resource recovery and cleanup. A late resource is recovered for cleanup,
and an empty inventory read does not immediately establish absence.

Lease views expose the nonsecret `provisioningPhase`: `preparing`,
`provider-request` (the provider call has started; submission is not confirmed),
`awaiting-instance` (a cloud identity is recorded), or `interrupted-recovering`.
CLI status/inspect output and create progress include the latest observed phase.
Before the first create response, progress reports `awaiting-response`.

The fixed-ID `PUT` route is fail-closed and does not replace legacy `POST`.
It atomically reserves a versioned normalized immutable request hash before
provider work. An identical owner-scoped replay returns an active lease or the
same provisioning record; the same request against its terminal record returns
`fixed_lease_terminal` (or the definite failure described below), while request drift and terminal-ID reuse by a different
request return `lease_id_conflict`. Neither terminal response invokes the
provider. CLIs using `--lease-id` poll a provisioning replay until it becomes
active or terminal. Coordinators that predate this route return not found before
any create side effect.
When the coordinator records a create as failed with no possible provider
resource, creation returns HTTP 422 `provisioning_failed` with a diagnostic
`message`, regardless of provider. A token-bound POST replay or matching fixed-ID
PUT returns the same failure without provisioning again. The CLI stops immediately
and skips create cancellation, including when that reply resolves an earlier lost
response. Unknown allocation outcomes remain server errors and retain recovery and
cleanup custody; a timeout, failed persistence, or missing instance ID is not
rejection evidence. Provider-owned key cleanup can continue after a definite
machine rejection.
If the PUT response is ambiguous, the CLI repeats the full identical PUT until
the coordinator atomically confirms the same stored intent or returns a
conflict/definite error. Public GET is used only after that PUT confirmation,
never to adopt an unverified fixed-ID record.

Fixed checkpoint forks use `PUT /v1/leases/{canonical-id}/from-checkpoint` with
the existing checkpoint ID and use claim fields. Admission records a cancellable
fixed intent before remote source validation or preparation, without consuming
the claim. Allocation atomically binds the winning claim, the lease, and the
checkpoint's provisioning fence to that same private attempt. Its immutable
intent also binds the checkpoint incarnation and provider artifact. Replays preserve that original binding and consume only
an unused caller claim; they do not advance `lastUsedAt` again. An in-request
retry may adopt its child after source deletion, but a fresh CLI invocation still
requires a valid new checkpoint use claim. Older coordinators reject this route
without ordinary-create fallback.

Registration accepts generic provider and SSH metadata. Repeating the same
owner/org/id/provider tuple refreshes it and reactivates an expired record.
Changing provider, claiming another owner's ID, or replacing a managed record
returns `409`. The CLI treats registration as best effort, but an authenticated
WebVNC/share operation still requires the record to exist.

Runtime adapters connect outbound to `/agent`, so their local lifecycle service
does not need an inbound public route. The coordinator issues a short-lived,
single-use ticket after normal owner authentication. The first ticket for a new
adapter ID creates a ten-minute provisional owner/org claim. Agent connection or
successful registered lease binding confirms it as durable. An expired
provisional claim can be recovered by another normally authenticated owner only
when no connected agent, pending relay request, unexpired ticket, live registered
lease, or pending workspace deletion still uses it. Existing and confirmed
claims remain durable. Lease registration rejects unclaimed IDs and claims owned
by another identity. The relay permits
only the versioned workspace create, inspect, delete, and desktop-connection
methods. Public proxy `DELETE` requests are rejected; destructive dispatch must
go through a registered lease release so the coordinator can fence its immutable
registration generation. Relay bodies are valid UTF-8 and bounded to 64 KiB. Lifecycle responses
have a nine-second local deadline plus five seconds for relay delivery; desktop
setup has a 150-second window. The absolute deadline travels with every frame,
so work delayed in WebSocket buffers is rejected before local dispatch. Only
workspace creation accepts a non-empty request body. Per-adapter, per-owner,
and global in-flight limits isolate relay capacity. A lease reaching its TTL
loses coordinator-mediated access immediately, including closure of existing
WebVNC, code, and egress bridge sockets, while any pending external delete
continues retrying as cleanup.
The adapter/workspace binding remains reserved until that cleanup finishes.
Generic and administrative lease release cannot clear a pending adapter delete;
only an owner-scoped confirmed-absence completion for the exact adapter,
workspace, and immutable registration generation can finalize it. The generation
is refreshed whenever a terminal registration is reactivated, so a delayed
completion from the previous workspace lifecycle cannot release the new one.
Client claims retain an acknowledged generation and any pending replacement
separately until registration succeeds, making both registration and later
confirmed-absence cleanup recoverable across request loss or process failure.
If that local generation state is missing, the CLI permits legacy release only
through an atomic owner-scoped completion that requires the exact adapter and
workspace binding to have no registration generation.
Once a delete reaches the adapter, authentication failures and other generic
upstream rejections remain retryable; only an explicit confirmed-absence result
for the matching generation ends cleanup. Adapter `404` and terminal-looking
relay responses alone never release the coordinator binding.
Already-dispatched work remains charged to relay quotas if its caller
disconnects. A durable dispatch fence also keeps that generation reserved until
each selected delete succeeds or its absolute relay deadline expires; connector
timeouts and transport failures cannot clear it early. Only the
idempotency key and response content type cross the relay. Provider credentials
and arbitrary callback URLs are never stored in lease records.

The agent upgrade carries its single-use ticket only as an
`Authorization: Bearer ...` header. Adapter-agent routes bypass end-user
authentication at the coordinator, and tickets are not accepted in URLs or
proxy-specific headers.

Bridge ticket and websocket routes (WebVNC, code-server, egress) live under
`/v1/leases/{id-or-slug}/{webvnc|code|egress}/...`; see
[Mediated egress](egress.md) and [Browser portal](portal.md).

Admin-scoped routes:

```text
GET    /v1/pool
GET    /v1/admin/leases
GET    /v1/admin/leases/{id}/retire-create
POST   /v1/admin/leases/{id}/retire-create
GET    /v1/admin/lease-audit
GET    /v1/admin/aws-identity
GET    /v1/admin/providers/identity
GET    /v1/admin/hosts/...
GET    /v1/admin/mac-hosts/...
GET    /v1/admin/aws-orphan-sweep
POST   /v1/admin/aws-orphan-sweep
GET    /v1/admin/azure-orphan-sweep
POST   /v1/admin/azure-orphan-sweep
POST   /v1/admin/leases/{id-or-slug}/release
POST   /v1/admin/leases/{id-or-slug}/delete
POST   /v1/images
POST   /v1/images/{id}/promote
GET    /v1/images/{id}/fast-snapshot-restore
```

## Browser portal surface

The portal is the authenticated browser UI served by the same coordinator
(`worker/src/portal.ts`). Login is unauthenticated; everything else uses the
host-only `__Host-crabbox_session` cookie. Logout confirmation is read-only,
while logout itself requires a same-origin `POST` and closes WebVNC, Code, and
mediated-egress bridges bound to that portal session.

```text
GET    /portal
GET    /portal/login
GET    /portal/logout
POST   /portal/logout
GET    /portal/leases/{id-or-slug}
GET    /portal/leases/{id-or-slug}/share
POST   /portal/leases/{id-or-slug}/share
POST   /portal/leases/{id-or-slug}/release
GET    /portal/leases/{id-or-slug}/vnc
GET    /portal/runs/{run-id}
GET    /portal/runners/{provider}/{runner-id}
```

`/portal` renders a searchable, sortable, paginated lease grid with
provider/target badges, access-capability icons, and active/ended/provider/
target filters. Owner/org sessions see their own leases; admin sessions also see
non-owned runner leases, with `mine` and `system` filters so coordinator-managed
runner leases stay visible without leaking to normal users. External runner rows
(synced via `POST /v1/runners/sync`) render as muted rows with inferred GitHub
Actions links and stale markers; clicking one opens its visibility-only detail
page at `/portal/runners/{provider}/{runner-id}`.

Portal home includes at most 200 visible, non-stale external runners. Both the
portal and `GET /v1/runners` deduplicate visible rows by provider, runner ID, and
organization, keeping the newest `lastSeenAt` before filtering. Non-admin callers
still see only their own owner/org rows. A row whose `lastSeenAt` is more than two
hours old (`EXTERNAL_RUNNER_FRESHNESS`) is treated as stale for display and API
filters, without changing storage. Exactly two hours old remains fresh.
`GET /v1/runners` applies its provider, status, and stale filters before selecting
results by newest `updatedAt`, with non-stale runners first;
it defaults to 100 results and caps `limit` at 200. The response keeps its
`runners` array and includes `truncated: true` when more matching rows exist.
Runner detail lookup is independent of this cap. Reads and deduplication use
bounded batches and uncached storage pages of at most 128 records. Maintenance
deletes runners whose `lastSeenAt` is more than seven days old, regardless of the
stored stale flag, and stale runners whose `updatedAt` is more than seven days
old. It scans at most 128 records per alarm with a durable cursor and hourly
repeat scans, transactionally rechecking each deletion against concurrent sync.

`POST /v1/runners/sync` accepts optional `inventoryScope: "org"` for a complete
provider/org inventory. Missing runners are then marked stale across all owners
in that provider/org. Without the field, sync retains the legacy caller-owner/org
scope; any other field value is rejected. The CLI sets this field for its
`blacksmith testbox list --all` inventory only when `blacksmith.org` is configured
explicitly; otherwise the listing may reflect the login's default org, and the
sync stays caller-scoped. Incoming rows remain owned by
the caller, and other providers and organizations are untouched. Non-admin sync
responses include only the caller's rows, even when staling other owners' copies.

Runner synchronization scans historical records in uncached pages and settles bounded
write batches before returning. It preserves the complete visible `runners` and
newly `stale` response arrays, including their order and legacy record identities.
Working memory no longer grows with unrelated or already-stale history; response
memory still grows with the number and size of newly stale records returned.
The scan still visits historical runner keys to preserve legacy key compatibility.
After that read pass, org-wide sync marks other owners' copies stale in bounded
transactions at their existing keys, rechecking for newer observations before
writing. Only caller-visible rows are retained for the response.

The CLI's best-effort external-runner sync has a single five-second budget
covering inventory, optional Actions enrichment, credential resolution, and the
HTTP request/response. Earlier caller deadlines still apply. Once canceled, the
CLI does not publish partial inventory or start further lookups. A warning does
not change a successful allocation or retained lease; Blacksmith warmup emits
final completion/timing after the sync attempt. An upload whose response is lost
may already have been accepted, so it is not retried.

`/portal/leases/{id-or-slug}` shows lease state, bridge status, the latest Linux
telemetry, copy-ready `ssh`/`run`/WebVNC/code commands, a recent-runs grid, and a
stop action. `/portal/runs/{run-id}` shows the command, owner, lease, exit
status, JUnit summary, an event table, and a log tail. The portal run pages mirror
the `/v1/runs/...` resources but authenticate via the session cookie, so logs and
events are inspectable without pasting a bearer token into the browser.

## Lease listing paths

`GET /v1/leases` and `GET /v1/admin/leases` share the same selection rules.
`state=active` or `state=provisioning` reads `lease-maintenance:` once that index
is ready. Otherwise `view=current` reads `lease-current:` once ready. Other
queries, and queries whose selected index has not completed backfill, scan
`lease:` history. Provider, owner, org and visibility filters still apply to the
freshly loaded lease; index membership never grants access. Legacy requests keep
their newest-first ordering and existing result limit.

`pagination=keyset-v1&limit=100&projection=summary` reads at most one storage
page per request, omits large histories, and returns an opaque `nextCursor` even
when a page contains no visible matches. Continue until the cursor is absent.
The sealed cursor binds the storage source: raw cursors continue scanning history
even if an index becomes ready. An index cursor used with filters selecting a
different source returns `400 invalid_lease_cursor`; an index cursor whose index
is no longer ready returns `409 lease_cursor_expired`, requiring a fresh listing.
These are keyset walks, not snapshots of concurrent lease updates.

The CLI uses current summary pages for `crabbox list` and active admin summary
pages for the orphan lookup in `crabbox list --all`. Older coordinators retain
the legacy listing fallback. If the active lookup reaches its legacy 500-row limit, the
CLI warns that orphan status may be incomplete; lookup failures keep the
existing unavailable-status warning.

Both indexes are maintained with lease writes and deletes. Each has independent
bounded backfill (32 pages of 128 records per maintenance pass), a daily repair
audit, and an immediate audit on runtime-generation changes. The current index
uses the existing definition: live leases, or retained leases (`keep=true` or
`releaseDeletesServer=false`) without confirmed provider cleanup. Legacy kept
leases can therefore remain current until cleanup or a retention policy resolves
them. The maintenance index's state key and version remain unchanged.

## Lease lifecycle through the broker

**Create.** The CLI generates the lease ID (`cbx_<12 hex>`), a fresh opaque
create-attempt token, a slug, and a per-lease SSH key, then `POST /v1/leases`
with the full request.
`createLease` (`worker/src/fleet.ts`) coerces the request into a `LeaseConfig`
(`worker/src/config.ts`) with defaults: provider `hetzner`, TTL `5400`s (capped
at `86400`), idle timeout `1800`s, SSH port `2222` (fallback `22`), class
`beast`. It checks provider readiness (HTTP 424 if the provider is not
configured), admin-gates native snapshot/image sources, enforces cost limits
(HTTP 429 `cost_limit_exceeded` when over an active-lease count or monthly
reserved-USD budget), provisions through the provider adapter with region/market
fallback, persists the record, and returns 201 `{lease}`. The CLI then starts a
heartbeat goroutine and a lease watch.

**Heartbeat.** `POST /v1/leases/{id}/heartbeat` bumps `lastTouchedAt`,
recomputes `expiresAt`, clears cleanup metadata, and arms the alarm no later
than the lease's next deadline, preserving an already-earlier wakeup. It
updates the idle timeout **only** when the request explicitly sends a positive
`idleTimeoutSeconds` (clamped to `86400`); telemetry samples may ride along in
the same body. HTTP and control-websocket heartbeats use the same alarm arming;
an explicitly shortened idle timeout advances the wakeup when necessary.

**Cancel create.** If the caller cancels an ordinary create, the CLI sends
`POST /v1/leases/{requested-id}/cancel-create` with the exact create-attempt
token on a cancellation-independent bounded context. The coordinator persists
the canceled tombstone even when cancellation arrives first. When a matching
canonical lease exists, its released state and durable cleanup claim are written
under the same state lock before provider deletion, so ordinary maintenance can
resume cleanup after a restart. It releases a reserved, provisioning, or
retained canonical lease only when its private token, owner/org, and retained
generation match; otherwise it fails closed.

Fixed-ID `PUT` creates record an owner/org/provider-bound intent before
asynchronous preparation or capacity checks. They remain replay-owned, without
a caller-supplied cancellation token. `POST /v1/leases/{id}/release` also
cancels an admitted fixed intent that has not allocated a machine, including
one rejected by a quota check. The cancellation survives coordinator restart
and prevents a delayed or repeated create from allocating. Admission alone
does not create a lease row or reserve usage. Unknown IDs still return 404;
missing records from older coordinators do not prove cancellation or cleanup.
Fixed admissions use version-2 attempt records: an older coordinator refuses
to reuse these IDs, but only the upgraded coordinator can confirm cancellation
before a lease row exists.

**Release.** `POST /v1/leases/{id}/release` (body `{delete?}`, defaulting to
`!keep`) deletes the cloud server when the lease is still active and sets state
`released`. For a registered lease bound to a runtime-adapter workspace,
explicit `{"delete":true}` instead initiates the same owner/org-scoped,
immutable-registration-generation-fenced delete used by the portal and returns
`202` while confirmed-absence cleanup is pending. Omitting `delete` preserves
metadata-only registered release. The CLI client retries as admin when a user
request 404s or 401s. A successful managed release normally returns queued
cleanup state; the CLI does not repeat the mutation. Explicit stop polls the
lease read-only with the same authenticated client until provider deletion is
final or a bounded wait, cleanup failure, or cancellation preserves the local
claim and credentials for retry. Acquisition rollback queues release without
waiting, as does automatic post-run release, so asynchronous provider cleanup
does not delay an otherwise completed run. Isolated local lease credentials are
removed only after final deletion is observed; retained releases preserve them.

Ordinary heartbeat and release acknowledgements arm alarms under the lifecycle
mutex without scanning global workspace or lease collections for scheduling.
Release retains durable cleanup intent and requests immediate maintenance;
retries preserve that wakeup, including after coordinator reconstruction.
An already-due stored alarm time is rearmed at the earlier of that time and the
requested deadline: a consumed runtime job can leave its timestamp behind.
An earlier future alarm is preserved without another scheduling write.
AWS heartbeats with complete, unchanged SSH source policy record ingress
reconciliation and arm its existing one-second wakeup before acknowledging the
renewal. They do not wait behind other AWS ingress work. The AWS provider compares
the current policy using the same pinned-range and address-family rules as an
access refresh. Changed sources or incomplete source metadata still finish the
normal refresh attempt before the response. Earlier alarms remain scheduled.
Alarm storage errors still fail the request and do not certify cleanup success.
The existing full scheduler shares the lifecycle mutex with this arming, so a
scan cannot race an acknowledgement's earlier wakeup. Full maintenance scans,
slug resolution, access refreshes that change sources, and provider ingress locking
retain their existing behavior. An acknowledgement confirms the renewal and its
scheduled maintenance, not successful installation of security-group rules.

**Expiry and cleanup.** A DO alarm and the cron both run maintenance:
`expireLeases` deletes cloud servers for active leases past `expiresAt`
(state `expired`), retrying after ~5 minutes on failure, and the AWS and Azure
orphan sweeps report untracked provider resources and delete or release only
resources with exact retained coordinator bindings. Each sweep is gated by its
provider-specific settings. See [Lifecycle and cleanup](lifecycle-cleanup.md)
for the detailed cleanup rules. The next alarm is scheduled for the soonest
upcoming expiry or sweep time.

Lease responses carry the canonical `cbx_...` ID, the friendly slug when present,
provider metadata, owner/org, `createdAt`, `lastTouchedAt`, `idleTimeoutSeconds`,
`ttlSeconds`, and the computed `expiresAt`.

## What flows on a run

In brokered mode, `crabbox run` mirrors progress to the coordinator while executing
directly against the runner over SSH:

- `PUT /v1/runs/{id}` atomically admits a caller-known run and its first event,
  or returns the retained record for the same caller and original request.
  Legacy `POST /v1/runs` creates a coordinator-issued `RunRecord` (state `running`).
- `POST /v1/runs/{id}/events` streams phase-tagged events (leasing, bootstrap,
  sync, command start/finish, stdout/stderr chunks, lease release).
- `POST /v1/runs/{id}/telemetry` posts periodic host samples.
- `POST /v1/runs/{id}/finish` posts the exit code, sync/command timings, chunked
  log (64 KiB chunks, 8 MiB stored cap), JUnit summary, and telemetry; the
  coordinator computes `durationMs` and sets state `succeeded` or `failed`.

Read back with `GET /v1/runs`, `/v1/runs/{id}`, `/logs`, and `/events`. The
`/v1/control` websocket lets clients subscribe to live run events and send lease
heartbeats. Control socket admission does not wait for unrelated lifecycle work;
authentication, restored bridge checks, and per-message lifecycle fences still
apply. A run keeps its initiating actor in `owner`/`org` plus every backing
lease identity used by replacement flows. Each backing lease owner can read and
subscribe for audit purposes, while only the actor or an admin can append
events or telemetry and finish the run.

Terminal finish atomically persists the run, signed receipt when supplied, log
pointer, and terminal event before notifying control subscribers. Attachment
read or serialization failures retire the affected socket and allow delivery
to other authorized subscribers without failing the durable acknowledgement.
Late close, error, and queued message callbacks for a retired notification
socket are ignored without rereading its attachment; a replacement socket with
the same client ID is unaffected.
Subscription relevance is checked before asynchronous grant revalidation;
both run access and a current grant are still required before sending. Non-admin
controls bind to the opening shared-token hash or encrypted GitHub user grant,
including Portal logout when applicable. Rotated, revoked, expired, or
unverifiable grants close the control socket; restored legacy controls must
reconnect. Queued heartbeats recheck authorization before mutating leases.
GitHub membership changes follow the configured positive-cache window. Receipt
validation, storage, and grant-validation errors remain errors. Identical finish
replays are idempotent; conflicting terminal evidence still returns `409`.

## CLI responsibilities

The CLI owns everything the broker does not: local config, per-lease SSH keys,
SSH readiness, the git-manifest sync, command execution, output streaming, and
local fallback handling. Provider operations that are coordinator-only (image
bake/promote, Mac-host management, identity) are invoked through admin routes.

## Related docs

- [Architecture](../architecture.md)
- [Orchestrator](../orchestrator.md)
- [Portable coordinator deployment](portable-coordinator.md)
- [Bring your own infrastructure](bring-your-own-infrastructure.md)
- [Portable coordinator design history](../plan/portable-coordinator.md)
- [CLI](../cli.md)
- [Browser portal](portal.md)
- [usage command](../commands/usage.md)

## Isolate reset recovery and memory

Legacy lease admission records the owning runtime before provider preparation.
If that runtime disappears, the next maintenance tick publishes an inspectable
failure, including when a resource ID arrived before readiness. Captured
resources keep provider-owned cleanup; requests whose allocation outcome is
unknown keep settlement and absence-confirmation checks. Replaying the same
create attempt cannot allocate a replacement for that failed lease.

Usage and lease-history consumers scan bounded uncached storage pages. Log
downloads stream stored chunks and stop reading on cancellation; active readers
defer retention pruning until they close. Portal run
previews retain only their displayed tail. See the
[fleet memory audit](../diagnostics/coordinator-memory.md) for measured scan
bounds, remaining memory risks, and production telemetry needed for attribution.

Pool entries and fill claims, image catalogs, checkpoint ownership and use claims,
and dynamic runner indexes use uncached pages of at most 128 records. Transactional
scans retain their existing transaction boundaries. Paging bounds storage reads;
operations returning complete lists still retain their matching results. Catalog
retirement and dynamic runner expiry keep their existing retention rules.

Alarm reconciliation reads per-lease ownership and workspace state only for
leases that can contribute a wake; the
[overload audit](../diagnostics/coordinator-overload.md) covers request
queueing, Cloudflare error 1101, and the remaining history-proportional walks.

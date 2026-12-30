# History And Logs

Read when:

- changing how `crabbox run` records progress;
- debugging a failed remote command after the fact;
- deciding what belongs in coordinator-stored run history.

Shared history and logs are a **brokered-mode** feature. When `crabbox run` executes
against a brokered provider (`aws`, `azure`, `daytona`, `gcp`, `hetzner` with a
coordinator configured), the CLI mirrors the run into coordinator storage as a
durable, queryable record. Direct-provider runs and delegated runs do not produce
central history — there you have only the live terminal output and any local
captures you ask for, unless you explicitly enable private local history.

## Private local history

`crabbox run --record-local -- <command>` retains a bounded local record keyed
by the same printed `run_...` ID. The record survives normal lease removal and
does not require or upload to a coordinator. The default is off. Enable it for
future runs in trusted user configuration with `history.local.enabled: true`;
repository configuration cannot enable or disable that policy. An explicit
`--record-local=false` overrides the user policy.

```sh
crabbox run --provider local-container --record-local -- printf 'example\n'
crabbox history --source local
crabbox logs run_<id> --source local
crabbox results run_<id> --source local --json
crabbox history prune --source local
crabbox history delete run_<id> --source local
```

Local history lives under the existing state directory's `history` directory,
separate from lease claims. Files and directories are private to their owner.
An explicit `XDG_STATE_HOME` places it at `$XDG_STATE_HOME/crabbox/history`, beside
the separate claim and generated lease-key namespaces; the unset default remains
unchanged. Root switching does not migrate records or credentials.
The local store has a 256 MiB budget and a 100-inactive-record limit. New logs and results expire after 30 days. Operational metadata expires after 12 months and may be evicted earlier under pressure. Existing v1 records remain available as limited metadata and can be removed by exact ID. Active writers hold a lock and reserve bounded
space. Admission fails before acquisition if private storage cannot be reserved.
An unavailable final write warns without changing the command's existing exit,
timing, or receipt. An interrupted or uncommitted record is marked incomplete,
not successful; its output may be unavailable.

New summaries record the workload category, command digest, outcome and timing.
Older records expose only known operational fields. Their unverified logs and
results are unavailable.

The log uses the same 8 MiB UTF-8 tail and capture-omission policy described
below. Metadata is capped at 256 KiB and serialized parsed results at 1 MiB.
Result totals remain intact when detailed entries are omitted or clipped; local
readback exposes those limits. Raw JUnit XML and arbitrary remote files are not
retained. Retained output and result fields are scrubbed for configured credentials, selected environment values and recognizable credential syntax. An unrecognized secret in arbitrary output can still require manual review.

Workload writers are observed separately from Crabbox's own diagnostic output.
Direct SSH transports and some delegated native CLIs mix command and provider
messages; those retained streams are labelled `provider-run`, not a pure workload
transcript. The history view marks streams unavailable when a provider omits them or routes
them exclusively to a capture. Unsupported delegated JUnit collection is
not fabricated into a passing result.

`history`, `logs`, and `results` accept `--source local|coordinator|all`.
With a coordinator configured, reads default to the broker. Without one,
existing local history remains readable, including after retention is disabled. Explicit local reads stay offline. Source-qualified
output distinguishes local-only data, acknowledged coordinator records, and
both; correlation includes a noncredential endpoint reference, not just an ID.
A local self-record is never coordinator-attested evidence. `events`, `attach`,
and `receipt` retain their coordinator-only contract.

## What a recorded run contains

The CLI creates a run handle (`run_<hex>`) before remote command execution,
after lease resolution when the coordinator requires a lease ID, then appends
ordered events as it advances:

- `run.started`
- `leasing.started`, `lease.created`, `lease.replace.started|finished|failed`
- `bootstrap.waiting`
- `sync.started`, `sync.finished`
- `actions.hydrate.started|finished|failed` (when hydrating from a GitHub
  Actions workflow)
- `script.uploaded` (when running a `--script` file)
- `command.started`, streamed `stdout`/`stderr` events, `command.finished`
- `lease.released`
- `run.failed` (if the run errors before the command finishes)

Current clients admit runs through `PUT /v1/runs/<run-id>`, using a cryptographically
random ID known before the request. The coordinator commits the record and its
first event atomically. Matching admission replay returns the retained record;
changed request content conflicts, and another actor cannot adopt the record.
The original request binding remains unchanged when later events attach or
replace a lease. Legacy clients can still use `POST /v1/runs` for coordinator-issued
IDs, but that route cannot recover a lost create response. Upgrade an older
coordinator before using the current client's admission route.

Admission recovery is limited to the original live CLI invocation before command
execution. A terminal or already-progressed record is a historical result, not
permission to execute again. Use a fresh ID for each invocation.

The coordinator records allowlisted event metadata. Current clients scrub workload streams before retaining or forwarding output. Live output that cannot be safely redacted at a record boundary is withheld. Interactive stdout and stderr can still carry original bytes.

Phase and stream diagnostics publish through one bounded queue while the workload
continues. Run creation binds an existing lease. When client and coordinator
negotiate lease binding, newly acquired and replacement leases use a separate
acknowledged request; a failed event append warns without blocking the command.
Older coordinators still use an acknowledged event to bind a changed lease.
Both protocols require the exact lease, slug, and provider for the signed receipt.
Sync-only runs keep their optional-history behavior and warn when binding is
unavailable. Current coordinators advertise idempotent event appends. The CLI
sends each event with a random, stable ID through `PUT /v1/runs/<run-id>/events`
and retries transport failures, HTTP 429, and HTTP 5xx up to three times within
30 seconds, with ten seconds per attempt and 250/500 ms backoff. Retries retain
the same event payload and stay ahead of later events in the bounded FIFO.
The coordinator atomically commits the event, its sequence counter, and a small
ID-to-sequence record. Matching retries return the original event; changed
content conflicts. These IDs expire with the workload events.

Before terminal recording, the CLI drains diagnostics for up to 30 seconds on
these coordinators, then cancels remaining publication and joins the publisher.
Older coordinators retain single-attempt `POST` publication and a two-second
drain; the CLI never retries an append unless idempotency was advertised. The
separate `PUT` method prevents accidental duplicate appends if a coordinator is
rolled back during a run. Queue overflow or exhausted retries/drain expiry
produce a warning. Failed events are not replayed by finish: retained logs and
verified terminal receipts remain the completion record.

Each event carries a sequence number, type, phase, and stream. Streamed output
events are capped at **64 KiB total per run**; once the cap is hit the CLI emits
a single `output.truncated` marker pointing you at `crabbox logs` for the full
retained output. When age or storage pressure evicts the run log, ordinary
readers see `[output expired]` in place of console text in the event history,
portal, and live or replayed subscriptions. Event sequence, timestamp, type,
phase, and stream remain visible. Authorized admins can still inspect original
event text on runs they may read. Signed terminal receipts remain available.
If a console event commits but the coordinator cannot verify log retention for its
acknowledgement or live notification, the event shows `[output unavailable]`.
Readers can request the event again by sequence.

When the command exits, the CLI finishes the run with:

- exit code;
- sync duration, command duration, and total duration;
- initiating actor owner and org;
- backing lease IDs and owner/org identities for lease-backed runs;
- provider, target and recognized capacity class;
- the retained command log (capped — see below);
- a parsed test-result summary when JUnit results are available;
- a failure classification (`blockedStage`, `retryLikely`) on non-zero exits;
- optional Linux telemetry: a start sample, bounded mid-run samples (every 15s,
  up to 60 retained), and an end sample covering load, memory, disk, and uptime.
- a signed schema v3 terminal receipt from current clients, atomically committed
  with the terminal run record. Current clients verify the exact stored receipt
  before reporting the finish as recorded; legacy clients may finish without
  one.

## Reading history

```sh
crabbox history                      # recent runs
crabbox history --lease cbx_abcdef01 # runs for one lease
crabbox history --state failed       # filter by state
crabbox logs run_a1b2c3d4            # full retained command log
crabbox logs run_a1b2c3d4 --tail 80  # last 80 lines only
crabbox events run_a1b2c3d4          # ordered run events
crabbox events run_a1b2c3d4 --type stderr  # filter events by type
crabbox attach run_a1b2c3d4          # follow an in-progress run live
crabbox receipt run_a1b2c3d4         # retrieve and verify terminal evidence
```

`crabbox attach` follows a still-running run, preferring the broker's live
control WebSocket and falling back to polling. Use `attach` for active runs and
`logs` for the retained output of a finished run. All four commands accept
`--json`.

The run record is created in coordinator storage before remote command
execution. If the finish response or local receipt write is lost, use its run ID
with `crabbox receipt`. The CLI prints that ID. Automation that must recover it
after losing client output should also use `run --lease-output <file>` on a
supported retained run; the handle is written before SSH wait, sync, or command
execution and includes `runID`. A missing receipt is not reconstructed from logs
or events. A receipt-bearing CLI fails closed against a coordinator that accepts
the finish but cannot return the exact stored receipt.

If terminal recording fails, the CLI reports the attempted finish submission
and receipt-verification errors, the attempt count, and the recovery command.
These diagnostics remain available when the shared 60-second recording deadline
expires. That failure does not establish the remote command's exit status; use
the committed receipt to resolve an ambiguous result.

Run records keep the initiating actor in `owner`/`org` and retain every backing
lease identity used by a replacement flow. The initiating actor can write the run and grant workload access. Backing lease owners need an explicit run grant to read workload evidence. Same-organization admins can read operational metadata and request audited diagnostics during their retention window.

Once a finish is committed, later events remain in the ordered audit trail but
do not change the run's terminal state, phase, end time, or backing lease
metadata. This includes delayed output, duplicate failure notifications, and
post-finish lease cleanup events; the committed logs and receipt remain authoritative.

## Storage limits

History records, run events, and run logs all live in coordinator storage:
Durable Object storage on Cloudflare or PostgreSQL on Node. Log text is stored
separately from run metadata and is intentionally bounded so noisy commands
cannot exhaust storage:

- The CLI keeps a **UTF-8 text tail of at most 8 MiB**. It replaces each
  malformed output byte with U+FFFD and truncates only at codepoint boundaries,
  so a retained tail can be a few bytes smaller than the cap.
- `logTruncated` (the receipt's `log_truncated`) means the retained text is not
  byte-complete: output was redacted, exceeded the cap, had malformed UTF-8, or
  output went exclusively to local captures. An exact-cap valid UTF-8 stream
  with no omitted output is not truncated.
- The broker stores the same **8 MiB** cap, chunked at **64 KiB** per storage
  value and reassembled by `crabbox logs`.

These caps are independent of the per-run **64 KiB** streamed-event budget
described above; events are for live tailing, `logs` is for the full retained
output.

### Incident holds on retained console logs

With existing coordinator admin authorization, send `PUT /v1/admin/runs/<run-id>/log-hold`
to preserve a terminal run's retained console log. Use the exact run ID.
The request has no body. A successful response contains only `runID`,
`held: true`, and `status: "retained"`. Repeating the request returns the
same result. Use `GET` on the same path to check the recorded status.
The coordinator reports retention from stored byte accounting and eviction metadata.
Neither request reads chunks or verifies their integrity against a receipt.

A hold is durable and has no automatic expiry. Age cleanup and storage-pressure
eviction skip held logs. Their bytes continue to count toward the coordinator's
budget, so new runs can lose log retention when held logs occupy the available
space. The hold covers the already-retained tail only. Receipt verification and
log read permissions continue to apply.

A placement request returns HTTP 409 with `held: false` for a running run,
an empty log, or an evicted log. The corresponding status is `running`, `empty`,
`retention`, or `storage_pressure`. An unknown or restricted ID returns HTTP 404.
With requester restrictions active, legacy runs missing lease attribution also
return HTTP 404 because their authorization would require reading historical events.
On a newly configured requester restriction, status checks return HTTP 503 until
the coordinator initializes the binding through its normal startup or request path.

## Local debug artifacts

For uncapped, local-only output, mirror the streams to files:

```sh
crabbox run --capture-stdout out.log --capture-stderr err.log -- ./test.sh
```

Explicit local captures keep the original stream bytes and bypass coordinator log storage. The signed full-stream hash also remains
raw; only the retained-text hash uses the normalized representation. Nonempty
captured streams therefore make the retained log byte-incomplete even when its
text is below the cap. Use distinct paths for stdout, stderr, and any
`--download remote=local` artifacts — Crabbox rejects path collisions before the
command runs.

For runs with history, the automatic local failure bundle contains a
`crabbox-artifacts/history.json` reference. Open the run in the indicated
source to retrieve its evidence. Explicit capture files and downloads belong
to their recipient. Runs without history use the usual
[local capture storage](../observability.md#capturing-run-output-locally).

## Phase timings

A command can annotate its own timeline by printing `CRABBOX_PHASE:<name>` on
stdout or stderr. Phase markers surface in `crabbox run --timing-json` under
`commandPhases`, and the failure digest reports the observed and final phases.
The marker line stays in the normal output stream, so scripts and humans see the
same text.

## Portal view

In the authenticated browser portal, `/portal/runs/<run-id>` renders the same
operational summary as the API. Workload readers can also inspect results,
recent events and the retained log tail. The portal log and event links check
the current grant on each request. Administrators obtain resource telemetry
through the audited diagnostic route below.

## Command binding and upgrades

Install the coordinator before activating the new CLI. The new CLI submits a
workload category and the SHA-256 digest of the exact argv. It checks the
returned digest before dispatch. Receipt v3 signs that digest and category.

A legacy client can still submit argv. Its authenticated admission response
echoes the arguments from that request, including an identical retry or an
admission failure. The coordinator binds the echo to the initiating identity
and admission fingerprint, sends it with `Cache-Control: private, no-store`,
and stores the category and digest. A pre-upgrade admission without a recorded
authentication binding receives the safe projection on replay.

For v2 finishes the coordinator verifies the original signature, argv digest
and original retained log. Older clients cannot identify caller-only secrets
to the coordinator. It withholds their free-form output and test details,
retains outcome, timings and test counts, and records a digest of the verified
signature. Replaying the identical finish returns the committed outcome.
Clients such as v0.84.0 require a second read of the complete v2 receipt.
They can report terminal confirmation failure even when the finish committed.
Roll out by coordinator and client cohort.

1. Inventory client versions and outstanding signed jobs. Stage the new CLI alongside the active binary. Keep old signed clients on their existing coordinator until they have drained. If clients share one coordinator, schedule a coordinated cutover after the last legacy signed finish has been confirmed.
2. Exercise admission, terminal POST and receipt GET with a synthetic v3 run on an isolated upgraded coordinator. Then switch the drained cohort's coordinator and activate its staged CLI together. Resume signed jobs only after a successful v3 confirmation.
3. Repeat for the remaining cohorts. A reader upgrade can be staged ahead of cutover. Do not direct old signed writers at a coordinator enforcing zero v2 retention. Unsigned legacy finishes can still commit. If an old signed job crosses the cutover, preserve its original pending finish and both pins. Use the upgraded `crabbox receipt --recover` to confirm it without rerunning the job. Standalone caller-held receipts can be checked with `crabbox verify`.

### Run evidence access

The initiating owner and an administrator in the same organization can read the
operational summary and version 3 receipt for up to 12 calendar months.
Shared readers see only the
workload view while their grant and the workload retention window are active.
To grant workload access, the initiating owner can send
`PUT /v1/runs/<id>/readers` with a JSON body such as
`{"readers":["alice@example.com"]}`. The list replaces the current grants.
Readers must authenticate in the same organization. Removing a reader takes
effect on subsequent requests. A lease grant alone does not grant run access.

Scrubbed logs and results are readable for up to 30 days after completion. A shorter `CRABBOX_RUN_RETENTION_DAYS` applies to both reads and expiry. For an
active run, the window starts at admission. Live events omit incomplete output
that cannot be safely interpreted on its own. Historical logs without evidence
of scrubbing are unavailable. An organization administrator can request a
diagnostic view with `POST /v1/runs/<id>/diagnostics` and a JSON `reason` of
`support`, `failure-analysis`, or `incident-response`. The coordinator commits
the access record before returning telemetry and caller-reported source. When available,
`source.repository` identifies the GitHub repository (the target for a fresh PR)
and `source.head` identifies the local checkout commit, which may have uncommitted
changes. Runs with `--no-sync` omit source. These diagnostics expire after
24 hours on success and seven days on failure.

## Rehearsing retention

New admissions carry a policy version. Scheduled expiry processes only that version. Pre-policy rows remain physically intact until reviewed, even if reads have expired. Protected log bytes still count against the storage budget. Rehearse against synthetic data or an isolated restored store first.

With the fleet administrator bearer credential, request `GET /v1/admin/legacy-evidence`. It scans at most 16 run records and returns terminal legacy IDs, the evidence classes due for expiry, and a review digest. Follow a non-null `next` with `?after=<next>`, including after an empty result page. Inventory does not modify the store. Check diagnostics, workload, and operational metadata separately. Operational metadata expires at the 12-month UTC anniversary.

After reviewing one row, send its exact `{"id":"run_…","review":"…"}` to `POST /v1/admin/legacy-evidence`. This applies only the listed classes to that run, in one bounded transaction. A changed row or deadline returns 409. On 409 or `complete: false`, inventory again before submitting another page. There is no bulk apply or automatic adoption of legacy rows. Verify the other run IDs and accounting on the rehearsal copy before scheduling any production operation.

### Publishing collected evidence

Collecting with `artifacts collect --run` requires the run's bound lease and a
current workload read grant. For that bundle, `artifacts publish --storage broker`
checks the collected digests against fresh coordinator exports and emits a private
local manifest containing authenticated export links. The links use the run's
existing storage, share list, and expiry. No artifact-store upload or presigned
read URL is required. The other collected files stay local. A reader can pull
the manifest with their own login to the same coordinator. A recipient who
already downloaded a file owns that local copy.

## Related docs

- [history command](../commands/history.md)
- [logs command](../commands/logs.md)
- [events command](../commands/events.md)
- [attach command](../commands/attach.md)
- [results command](../commands/results.md)
- [receipt command](../commands/receipt.md)
- [Observability](../observability.md)

# Telemetry

Read when:

- changing how Crabbox samples runner load, memory, disk, or uptime;
- adding metrics to lease records or run history;
- debugging missing portal sparklines or stale telemetry pills;
- deciding where telemetry stops and full observability begins.

Crabbox captures lightweight runner telemetry so a lease detail page or run
record can answer "is this box healthy right now?" and "did this command spike
memory?" without standing up Prometheus or shipping a logging agent. Telemetry
is best-effort and capped. It covers Linux and macOS SSH leases, including
direct SSH hosts registered with a coordinator.

## What gets captured

The CLI runs a small read-only script over SSH during a run. It measures the
whole host, including other workloads on a shared machine. Load averages are
not CPU percentages. On Linux (`ssh-linux`), the script reads:

- `cpuCount` from the number of online logical processors;
- `load1`, `load5`, `load15` from `/proc/loadavg`;
- `memoryTotalBytes`, `memoryUsedBytes`, `memoryPercent` derived from
  `MemTotal` and `MemAvailable` in `/proc/meminfo`;
- `diskTotalBytes`, `diskUsedBytes`, `diskPercent` from `df -PB1 /`;
- `uptimeSeconds` from `/proc/uptime`.

On macOS (`ssh-macos`), the same fields come from built-in tools:

- `sysctl` reports logical CPU count, load averages, physical memory and boot
  time. Uptime uses the Mac's own clock.
- Available memory is estimated from free, inactive and speculative pages
  in `vm_stat`, using its reported page size. Used memory is physical memory
  minus this estimate. Incomplete page statistics omit the memory reading.
- `df -kP` checks `/System/Volumes/Data`, falling back to `/`. Used space is
  capacity minus available space, including space taken by other volumes
  sharing the APFS container.

For static SSH hosts, use [registered mode](coordinator.md) with
`--provider ssh --target macos` to send samples with lease heartbeats.
Registration alone does not poll idle hosts. The [serve provider](../providers/serve.md)
separately measures host availability for Linux container placement.

Each sample is parsed into a `LeaseTelemetry` record:

```json
{
  "capturedAt": "2026-05-07T07:42:18Z",
  "source": "ssh-linux",
  "cpuCount": 16,
  "load1": 0.42,
  "load5": 0.3,
  "load15": 0.18,
  "memoryUsedBytes": 5368709120,
  "memoryTotalBytes": 16777216000,
  "memoryPercent": 32.0,
  "diskUsedBytes": 21474836480,
  "diskTotalBytes": 107374182400,
  "diskPercent": 20.0,
  "uptimeSeconds": 38400
}
```

The collector skips Windows targets and hosts with no SSH address.
Delegated-run providers (sandbox/proof runners with no
SSH lease) also produce none. Their lease records have no `telemetry` field,
and parsing is strict: a sample with no usable numeric metric is dropped
rather than stored as an empty record.

## Where it lives

Telemetry is stored in two places on the coordinator:

- **Lease record.** `FleetCoordinator` keeps the most recent sanitized
  snapshot on the lease (`telemetry`) plus a bounded ring of the latest
  samples (`telemetryHistory`, capped at 60). Older samples drop off as new
  ones arrive.
- **Run record.** While a run is active, the CLI POSTs samples to
  `POST /v1/runs/{run-id}/telemetry`. The run keeps a `RunTelemetrySummary`
  with a `start` snapshot, an `end` snapshot, and a `samples[]` series (also
  capped at 60) so longer commands show a load/memory/disk trend rather than
  just two endpoints.

The coordinator sanitizer only accepts the numeric fields above plus
`source` (truncated to 32 characters). Raw `/proc` content, hostnames, kernel
versions, mount points, and process tables never reach storage.

## How samples get sent

The CLI samples through `collectLeaseTelemetryBestEffort`, which wraps each
collection in a 5-second timeout. A failed collection is never an error — it
just means the box was busy or briefly unreachable, and the caller proceeds
without a sample. Sampling happens in two contexts, both during a run:

1. **Heartbeat.** While a run is active, the heartbeat goroutine collects a
   fresh sample, attaches it to the heartbeat body, and lets the coordinator
   update the lease record's `telemetry` snapshot and append to the
   `telemetryHistory` ring.
2. **Run telemetry.** The recorder captures a `start` snapshot before work.
   Its sampler publishes that snapshot without blocking command admission,
   then samples and posts on a 15-second ticker through
   `POST /v1/runs/{run-id}/telemetry`. These small requests (up to 4 KiB)
   do not wait in the coordinator’s log-upload or lease-lifecycle queues.
   Finish, failure, and lease replacement cancel and join the sampler, including
   an in-flight upload. The summary is
   finalized on `POST /v1/runs/{run-id}/finish`, which retains the captured
   baseline even if its upload was cancelled and also records the `end` snapshot.

`crabbox status` does not collect a fresh sample itself — it displays the
`telemetry` snapshot already stored on the lease record (most recently written
by a run's heartbeat), so the trailing `telemetry=<age>` reflects how long ago
that sample was captured. A heartbeat that arrives late can add a historical
sample, but does not replace a newer reading.

For a quiet command, check run state and the latest sample’s `capturedAt`, not
`lastEventAt`: samples are not output events. Low load can mean a running
command is waiting on I/O. A stale or missing sample is not evidence of idle
compute, and a terminal summary can include samples uploaded only at finish.

## What shows up where

- **`crabbox status --id ...`** appends, when a sample is available,
  `load=0.42 mem=5.0GiB/16.0GiB disk=20.0GiB/100.0GiB uptime=10h40m
  telemetry=2s`. The trailing `telemetry=<age>` shows how fresh the sample is.
- **`crabbox history`** appends `resources=load=0.42 mem=32% disk=20%
  mem_delta=+512.0MiB` for runs that carry telemetry. `mem_delta` is the
  difference between the `start` and `end` memory snapshots.
- **`/portal/leases/{id-or-slug}`** renders CPU capacity alongside the latest
  load, memory, disk, uptime, and sample age; it also draws load, memory, and
  disk sparklines once at least two samples exist
  (until then each line reads "waiting for samples"). A sample older than
  10 minutes shows a `stale <age>` pill; otherwise a `live` pill. Memory or
  disk at or above 85% adds a `memory N%` / `disk N%` pill; `load1` at or
  above 16 adds a `load N.N` pill. With no captured sample the strip shows a
  single `no signal` pill.
- **`/portal/runs/{run-id}`** renders a compact load/memory/disk panel from the
  current snapshot, memory and disk deltas, and the sample count.

## Compare AWS Linux lease sizes

From a source checkout, pipe a bounded admin listing into the offline report.
Keep the raw listing private. The script reads stdin and emits JSON totals by
EC2 instance type. It never contacts AWS or changes leases.

```sh
crabbox admin leases --json --limit 500 | node scripts/aws-lease-sizing.mjs
```

Add `--by-outcome` to the Node command to split each instance type by terminal
`state` and the `keep` value in the supplied JSON. Compare released and expired
leases separately before prioritizing smaller machines.

The report groups missing or non-boolean input values under `keep: null` only
when the supplied JSON preserves them. The CLI pipeline above decodes `keep`
as a Go boolean. It exports missing and null values as `false` and rejects
strings. A `false` group therefore includes any missing or null values from
the coordinator. Warmup defaults to keeping a lease, and release can update
the flag. The final value cannot identify who requested retention or prove
abandonment. An expired lease can still have cleanup pending.

`inputLeases` counts every supplied row. Groups count released or expired
AWS Linux leases with a creation timestamp, a recognized instance size and
an EC2 instance ID in `cloudID`. The report accepts managed leases, including
older records without a lifecycle field. Registered machines and requests
canceled before allocation stay outside the groups. An allocated lease with
no telemetry still counts toward its group's `leases`. These are lease counts,
so one instance can appear in multiple leases. A limited listing can miss
earlier leases and their samples.

- Compare `measuredLeases` with `leases` first. The script counts distinct
  complete Linux samples and needs three per lease with a consistent CPU count.
  It reports the nearest-rank 90th percentile of each lease's highest sampled
  one-minute load and memory percentage. Load includes tasks waiting on I/O.
- `sampleSpanVCPUHours` sums each measured lease's first-to-last sample
  interval times its logical CPU count. The ring can omit early work and
  include idle gaps. Use this to prioritize benchmarks. Billing and CPU
  utilization require separate measurements.
- `halfSizeBenchmarkLeases` counts measured leases worth testing at half the
  CPU and memory. Both peaks must stay at or below 37.5% of the original
  capacity (load divided by logical CPUs, and memory percentage). This leaves
  a nominal 25% margin at half size. The screen requires at least two CPUs,
  two minutes of samples, no gaps over 90 seconds, and samples within three
  minutes of both creation and recorded cleanup. Invalid samples and conflicting
  snapshots at the same timestamp disqualify the lease.
- Sort by `halfSizeBenchmarkSpanVCPUHours` to prioritize instance types.
  This is the original sample span for those candidates. It cannot predict
  savings, shorter runtimes or the availability of an equivalent smaller type.
  Benchmark the same work on both sizes before changing a default.

The report does not infer repeat requests or safe reuse. The admin listing
can give different organizations the same display label, and `createdAt`
records lease admission before EC2 allocation.

## Limits and thresholds

- Sampler timeout: 5 seconds per collection.
- Run telemetry interval: 15 seconds while a command runs.
- Lease telemetry history ring: 60 samples.
- Run telemetry samples ring: 60 samples.
- Portal stale threshold: 10 minutes since `capturedAt`.
- Portal pill thresholds: memory or disk percent ≥ 85, `load1` ≥ 16.

These thresholds are display hints, not alerts. Crabbox does not page or take
automatic action on telemetry; use real observability tooling for that.

## When to use full observability instead

Telemetry is intentionally narrow: a "is the box healthy?" pulse, not a
metrics pipeline. For per-process traces, per-command flame graphs, or
historical correlation across many runs, scrape the runner with a real agent
or ship logs to a real backend. Crabbox does not try to replace that layer;
see [Observability](../observability.md) for what it surfaces upstream.

## Extending the captured fields

Telemetry has no user-facing toggle; there is no env flag to silence sampling.
To add a captured field, change all four layers:

- the parser in `internal/cli/telemetry.go`;
- the schema in `worker/src/types.ts`;
- the sanitizer and storage in `worker/src/fleet.ts`;
- the lease and run renderers in `worker/src/portal.ts`.

Keep new fields numeric, sanitized, and bounded. Free-form strings, hostnames,
and process names do not belong on the telemetry record.

Related docs:

- [Coordinator](coordinator.md)
- [Orchestrator](../orchestrator.md)
- [History and logs](history-logs.md)
- [Observability](../observability.md)
- [Source map](../source-map.md)

## Coordinator capacity

Set `CRABBOX_OWNER_METRICS=true` to enable `GET /v1/metrics` for a signed
GitHub requester. The response contains Prometheus gauges for that owner's
active leases, effective lease limit, admission decision and observation time.
The limit is a quota. Zero follows the capacity API's unlimited convention.
Queries cannot select another owner or scope. A failed capacity read returns
an error instead of a partial count. No provider calls run during a scrape.

### One scoped adapter pool

Use a dedicated Cloudflare Access application for exactly `GET /v1/metrics/pools`.
Allow a single service identity. Keep its secret on the scraper. Send the
service token headers without browser cookies. The coordinator verifies
the signed Access assertion and accepts a single `CF_Authorization` cookie
only when it exactly matches that header.

Configure the coordinator deployment secret `CRABBOX_POOL_METRICS_ACCESS_JSON` with a separate
audience from interactive sign-in. To pin the full identity, supply all six
fields below. Deployment checks the adapter ID, owner and organization
against the registered connector.

```json
{"teamDomain":"demo.cloudflareaccess.com","audience":"example-app","clientID":"example.access","adapterID":"example","owner":"service","org":"example"}
```

To follow the registered owner and organization for a fixed adapter ID,
use this form in the managed deployment workflow.

```json
{"teamDomain":"demo.cloudflareaccess.com","audience":"example-app","clientID":"example.access","adapterID":"example","bindToConnector":true}
```

The workflow requires the same adapter ID on every deployment. A missing
connector or a different ID stops deployment. If the connector changes
owner or organization under the same ID, the next deployment grants the
reader access to that new identity. Use the six-field form to prevent this.
For direct Worker configuration, always provide the six-field form.

Set `CRABBOX_ADAPTER_METRICS_FILE` on the connecting adapter only. Have a local
observer atomically replace this regular file (0600 or 0400, at most 16 KiB)
every 30 seconds after a complete observation. Use Unix seconds and integer counts.

```json
{"observedAt":1800000000,"capacity":{"workers":8,"fresh":7,"paused":1,"slots":16,"assigned":4,"cores":128,"memoryBytes":274877906944}}
```

The relay sends a version 1 `telemetry.snapshot` with a per-connection sequence
via a separate HTTPS POST to `/v1/adapters/{id}/snapshot`. A random generation
sent at WebSocket upgrade binds each upload to the current scoped connector.
The generation is an identifier. Each POST also requires connector authentication
and an enabled pool grant. A three-second timeout drops the current upload.
The next tick reads the latest file. No sample uses the workspace socket.

Check `crabbox_adapter_connected` and `crabbox_pool_snapshot_fresh` before
using capacity. Missing, disconnected or expired samples omit capacity gauges.
The latest observation expires after 90 seconds. Reconnection or coordinator
eviction requires a fresh report. Slots describe configuration. Assigned VMs
do not establish scheduler availability.

To revoke access, disable the Access grant, deploy with the pool secret set
to the literal `disabled` and remove the adapter file setting on the next
connector rollout. Set the independent owner metrics variable to `false`
to revoke that route. The managed coordinator workflow sends explicit off values when these
inputs are absent. For manual deployments, revoke both bindings explicitly.

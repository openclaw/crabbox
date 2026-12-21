# logs

`crabbox logs` prints the retained command output for a recorded run.

For opted-in local runs, use `--source local` (or read an existing local record
without a coordinator). `--source coordinator|all` selects other recorded data.
Configured-coordinator defaults are unchanged. Local readback exposes retained
stream scope, omission, and truncation separately from log text, and works after
the lease is removed. See [private local history](../features/history-logs.md#private-local-history).

```sh
crabbox logs run_abcdef123456
crabbox logs --id run_abcdef123456
crabbox logs run_abcdef123456 --tail 80
crabbox logs run_abcdef123456 --json
```

Run IDs have the form `run_<hex>`. Get them from [`history`](history.md), or
from the `run.started` event in [`events`](events.md).

## What gets stored

When `crabbox run` executes against a coordinator, it streams the remote
process stdout and stderr to your terminal. The CLI scrubs selected environment
values and recognizable credentials before writing a bounded copy to the
coordinator. The retained log is the combined command output, capped at 8 MiB
per run; the coordinator stores it in 64 KiB chunks so a noisy parallel run
stays within per-value storage limits. Aggregate storage is separately bounded
by `CRABBOX_RUN_LOG_BUDGET_BYTES` (512 MiB by default). The configured
`CRABBOX_RUN_RETENTION_DAYS` (30 by default) is a maximum: older terminal logs
can be evicted sooner under storage pressure. Running logs and run records are
preserved. Evicted reads return `log evicted under storage pressure` in the
CLI, portal, and API, with `run.logEvicted: "storage_pressure"` in JSON.
Age-expired logs return `log expired under retention policy` and
`run.logEvicted: "retention"`.

The signed v2 receipt continues to bind the full original stream. When scrubbing
changes bytes, its retained hash covers the scrubbed output and its truncation
flag marks the difference. Unrecognized secrets in arbitrary output can still
require manual review.

When output exceeds the cap, Crabbox keeps the most recent 8 MiB, starting
at a whole UTF-8 character, and marks the run as truncated. The oldest
output drops out first.

Runs started with `run --capture-stdout <path>` intentionally omit stdout from
the retained log and from output events; stderr is still streamed and retained.
Use that mode for binary stdout, Sixel frames, archives, or anything that
should not be stored as text on the coordinator. Files pulled with `run
--download remote=local` are local artifacts and never appear in coordinator
logs.

## Output

The default form writes the log text to stdout, unmodified. Add `--tail N` to
print only the last N lines of the retained log.

Logs are stored as combined output; stdout and stderr are not separately
indexed in the retained log, so per-stream filtering belongs on
[`events`](events.md) instead.

`--json` prints the full run record alongside the log:

```json
{
  "run": {
    "id": "run_abcdef123456",
    "leaseID": "cbx_abcdef123456",
    "state": "succeeded",
    "exitCode": 0,
    "logBytes": 4096,
    "logTruncated": false
  },
  "log": "..."
}
```

The `run` object carries the same fields you get from [`history`](history.md)
(provider, target, timings, `exitCode`, `logBytes`, `logTruncated`, parsed
`results`, and more); the `log` field holds the retained text after any
`--tail` trim. Scripts that want exit code plus log text in one payload should
read `run.exitCode` and `log`.

## Flags

```text
--id <run-id>   run id (also accepted as a positional argument)
--tail <n>      print only the last N log lines (must be >= 0)
--json          print JSON: the run record plus the log text
```

## When to use logs vs events vs attach

- [`logs`](logs.md) returns the retained command output. Use it when you want
  the full bounded transcript after a run finished.
- [`events`](events.md) returns ordered run events (lease, sync, command,
  output chunks, finish). Use it when you need to know *what happened* and
  *when*.
- [`attach`](attach.md) follows live events. Use it while a run is still active
  and you want to watch it without re-running the original CLI.

Logs and events are independent surfaces: logs stay focused on command output,
events stay focused on lifecycle.

## Direct mode

Direct-provider runs (no coordinator configured) are not recorded centrally, so
`crabbox logs` has nothing to fetch and reports that no coordinator is
configured. Use the local terminal output instead.

Related docs:

- [history](history.md)
- [events](events.md)
- [attach](attach.md)
- [results](results.md)
- [History and logs](../features/history-logs.md)

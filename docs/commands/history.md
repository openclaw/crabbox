# history

`crabbox history` lists recorded remote command runs from the broker. Each run is
created by [`crabbox run`](run.md) (and run-backed flows such as
[`crabbox job run`](job.md) or `capsule replay`) and persists its state, phase,
exit code, duration and workload category on the coordinator. This command requires a
configured broker by default. Existing opt-in local records are also readable
without a broker; use `--source local` to select local data explicitly.

```sh
crabbox history
crabbox history --lease cbx_0a1b2c3d4e5f
crabbox history --owner alice@example.com
crabbox history --org example-org --json
crabbox history --state failed --limit 100
```

## Flags

```text
--lease <lease-id>   Filter to runs on a single lease.
--owner <email>      Filter to runs owned by an email.
--org <name>         Filter to runs scoped to an org.
--state <state>      Filter by state: running, succeeded, or failed.
--limit <n>          Maximum runs to return (default 50, broker-capped at 500).
--json               Print authorized run summaries as JSON.
--source <source>     local, coordinator, or all; configured-broker default is unchanged.
```

## Output

The default output prints one line per run with the run ID, lease ID, lease slug,
state, phase, exit code, duration, start time, and the workload category:

```text
run_a1b2c3d4 cbx_0a1b2c3d4e5f swift-crab succeeded phase=command.finished exit=0 duration=42.1s started=2026-05-29T10:15:04Z command=test
```

Missing values render as `-` (for example a still-running run has no exit code).
Local rows show `status` and `error` separately from the recording lifecycle
`state`. An acquisition failure before a run result exists has `status=failed`
and `exit=-`; JSON omits the unavailable `exitCode` rather than reporting zero.
Owners and organization administrators can see operational fields including
run ownership, workload category, timing, and command digest. Shared readers
see workload summaries. Repository and checkout details require audited
administrator access. The run owner can explicitly grant access
to scrubbed logs and JUnit results. An organization administrator can request
resource samples through the reason-audited per-run diagnostic route.

Use a run ID from this list with [`logs`](logs.md), [`events`](events.md), or
[`attach`](attach.md) to inspect a specific run.

## Related docs

Local records are created by `run --record-local`, not by reading history.
`history prune --source local` applies the bounded retention policy, and
`history delete <run-id> --source local` removes one inactive local record.
Neither operation stops a lease or changes coordinator records. Active writers
are not pruned. Local source output includes provenance and incomplete status;
see [private local history](../features/history-logs.md#private-local-history).

- [logs](logs.md) — print captured run logs.
- [events](events.md) — print phase and stream events.
- [attach](attach.md) — follow a live run's events.
- [results](results.md) — parsed test-result summaries.
- [History and logs](../features/history-logs.md) — concept overview.

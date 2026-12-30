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

## Count log retention for known runs

Sign in with `crabbox login`, then supply up to 16 exact coordinator run IDs and
a UTC completion cutoff. The command returns aggregate counts for runs attributed
to your GitHub account and organization. GitHub admins see the same personal
scope.

```sh
crabbox history run-log-inventory --before 2026-06-01T00:00:00Z run_a1b2c3d4e5f6
crabbox history run-log-inventory --local --before 2026-06-01T00:00:00Z --json
```

`--local` selects all distinct runs from confirmed
local recording metadata for the configured coordinator. It reads private
`record.json` manifests and sends only the selected coordinator IDs and cutoff.
The local scan accepts up to 128 entries. If the history directory is larger,
supply exact IDs. The coordinator checks up to 16 IDs per snapshot. Different
batches may reflect changes during the command. Every batch and retry uses
the same signed-in credential. The CLI prints the combined
counts only after all batches succeed. Local recording is opt-in, so this selection can be empty.

Each run contributes to one [age group and log disposition](admin.md#run-log-inventory).
`githubVerifiedAtAdmission` counts runs the coordinator recorded as newly created
by a verified GitHub session. `attributionOnly` counts matching records without
that admission fact, including older runs. Neither category identifies who later
uploaded or finished the run.

Counts cover supplied or locally recorded IDs only. Missing runs, other owners
or organizations, shared-only access, and requester-restricted leases contribute
nothing. On restricted fleets, records also require complete native lease binding
metadata and identifiable backing leases. Runs referencing more than eight leases
are omitted. A zero count can therefore include IDs whose status could not be
established. These metadata counts do not establish deletion eligibility.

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

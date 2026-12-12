# Cost And Usage

Read this when you are:

- changing budget guardrails;
- adjusting how provider prices are looked up;
- interpreting `crabbox usage` output.

The coordinator tracks lease counts, active leases,
elapsed runtime, estimated elapsed cost, reserved worst-case cost, and committed budget cost. This is an
operational guardrail, not invoice reconciliation. Provider extras such as static IP
charges, egress, snapshots, taxes, credits, and discounts are not modeled.

Cost tracking only applies to brokered providers (`aws`, `azure`, `daytona`,
`gcp`, `hetzner`, `serve`). Serve leases report usage at zero cost. Direct-from-CLI leases never reach the broker and are not
accounted for.

## Reading `crabbox usage`

For an active-lease admission snapshot across all months, use
[`crabbox capacity`](../commands/capacity.md). It reports fleet, authenticated org,
and owner counts and limits, observation time, and whether one additional lease
fits those caps. Owner counts span organizations. Fleet or org exhaustion caused
by other owners is reported as an aggregate count only, without their identities
or lease IDs. The snapshot does not expose capacity-admin membership and is not
a reservation or approval to allocate: counts can change, and budget or provider
gates may still reject. Monthly usage below keeps its existing scope.

`crabbox usage` requires a configured coordinator and prints the current month by default.

```bash
crabbox usage --scope all
crabbox usage --scope org --org example-org --month 2026-05
crabbox usage --scope user --user alice@example.com --json
```

Flags:

| Flag      | Default            | Description                                  |
| --------- | ------------------ | -------------------------------------------- |
| `--scope` | `user`             | One of `user`, `org`, `all`.                 |
| `--user`  | (caller identity)  | Owner email to filter by.                    |
| `--org`   | (caller identity)  | Org name to filter by.                       |
| `--month` | current `YYYY-MM`  | Reporting month, UTC.                         |
| `--json`  | `false`            | Emit the raw summary plus limits as JSON.     |

The text output prints a totals line, then breakdowns by owner, org, provider, and
server type (sorted by reserved cost), followed by the active limits:

```text
usage month=2026-05 scope=all
total leases=12 active=2 runtime=18h32m estimated=$24.18 reserved=$61.40 committed=$32.18
providers:
  aws                      leases=4   active=1   runtime=6h2m     estimated=$12.40   reserved=$36.00 committed=$18.40
  hetzner                  leases=8   active=1   runtime=12h30m    estimated=$11.78   reserved=$25.40 committed=$13.78
limits:
  active leases: fleet=10 user=off org=off
  monthly usd:   fleet=$500.00 user=off org=off
```

Limits print `off` when the corresponding budget is unset.

Serve leases add a `by machine` section (`byMachine` in JSON), keyed by stable
machine ID with an optional display `label`. Counts and runtime follow the same
scope and creation-month filters. `cpuSeconds` sums runtime times assigned CPUs;
text output converts this to CPU-hours. Missing assignments use the `cloudID`
machine prefix or `unknown`, and contribute zero CPU-seconds when CPUs are unknown.
The owner-only `crabbox serve machines` output and portal Machines section show
totals for the current UTC month using current allocations plus durable completion
rollups. Each completion is counted once after agent-confirmed cleanup, in the
lease's creation month. These rollups start at deployment without a historical
backfill; `/v1/usage` and `crabbox usage` retain full recorded history. Machine
listings use point reads of rollups and current allocations instead of scanning
the lease history.

Only admin-token callers can widen the report: non-admin requests are forced to `scope=user`
scoped to the caller's own identity, and the `--scope`, `--user`, and `--org` filters are
ignored. Admin callers may use any scope and filter by an arbitrary owner or org.

## Cost model

Three cost figures are reported per lease:

- **`estimatedUSD`** — elapsed cost: `runtime_hours x estimatedHourlyUSD`. For active
  leases, runtime is measured to "now"; otherwise to the persisted end/release time
  or last observation for legacy terminal rows. Late release and cleanup preserve
  that boundary. Confirmed never-allocated leases have zero compute runtime.
- **`reservedUSD`** — worst-case cost reserved up front: `ttl_hours x hourlyUSD`, captured
  before provisioning and rounded up to the next cent. Any positive cost reserves at least
  $0.01, including short leases. Extensions use the same rounding. Capped Spot
  bids also reserve time for a cleanup retry. This figure stays unchanged after
  the lease finishes.
- **`committedUSD`** — the amount used by monthly budget enforcement: the full
  reservation while a lease is active, provisioning, or retained with compute still
  running; once finished, elapsed billable runtime multiplied by its recorded
  `estimatedHourlyUSD`, capped at `reservedUSD`. A finished lease that never
  provisioned a resource contributes zero. Recorded compute intervals account for
  retained machines that stop and resume; otherwise runtime uses the existing
  creation and end/release timestamps. A capped fallback keeps its reservation
  until the cost is resolved, as described below.

Elapsed cost and displayed amounts retain nearest-cent rounding. Existing stored
reservations remain unchanged; the upward rounding applies to new reservations
and extensions.

The read-only lease audit cannot reconstruct an earlier deletion time that was not
persisted. Confirmed stop/resume intervals remain authoritative.

Settlement is computed from existing lease records on read, including older finished
leases; no backfill is required. Release, expiry, deletion, reclamation, and provisioning
failure all follow the same rule. A missed heartbeat alone does not settle a live lease. Retained resources without
a lifetime policy also keep their reservation until a recorded stop or provider cleanup
confirms that compute has ended. Failed or canceled provisioning with an unresolved
provider resource likewise keeps its reservation until cleanup confirms completion.
The additive `committedUSD` field appears in JSON totals and every breakdown. Current
CLIs append `committed=$...` in text output; older CLIs ignore the new field, and newer
CLIs still accept coordinators that omit it.

Pricing precedence (highest first):

```text
1. CRABBOX_COST_RATES_JSON explicit override, keyed "<provider>:<serverType>".
2. Provider pricing (successful quotes cached for up to five minutes):
   - AWS EC2 spot price history.
   - Hetzner Cloud server-type hourly prices.
3. Built-in static fallback rate for the "<provider>:<serverType>" pair.
4. Final fallback: $3.00/hour for AWS, $0.50/hour for any other provider.
```

`CRABBOX_COST_RATES_JSON` is a JSON object mapping `"<provider>:<serverType>"` to an
hourly USD number; non-positive or non-numeric entries are ignored. Hetzner live prices
are quoted in EUR and converted to USD by multiplying with `CRABBOX_EUR_TO_USD`
(default `1.08`). OVHcloud requires an explicit total hourly rate when any monthly
limit is enabled. Configure `CRABBOX_COST_RATES_JSON` with `ovh:<flavor-name>` keys,
including compute, attached storage, and public IPv4 charges. OVH's compute-only
catalog price omits separately billed resources and is not used for admission.
Without a monthly limit or explicit rate, the ordinary advisory fallback estimate
applies and carries a `pricingFallback` warning.

Successful quotes are cached in coordinator memory by provider, server type, region
or location, and market; Hetzner also includes the EUR/USD setting. Each coordinator
environment retains at most 256 quotes. Missing, failed, invalid, or expired quotes
use the normal lookup/fallback path; on-demand AWS estimates never use Spot quotes.

Each optional AWS or Hetzner quote has a five-second waiting budget, including
credentials, identity checks, qualification RPCs, and response-body reads. Timeout
uses the existing fallback rates; admission, activation, and recovery retain their
own lifecycle rules. The quote aborts its HTTP requests; already-running credential
resolution or authority RPCs remain with their existing owners.

AWS Spot pricing requires `ec2:DescribeSpotPriceHistory` in the coordinator's IAM
policy. Reprint `crabbox admin providers policy --provider aws` to update an older
policy. If a quote fails, the coordinator logs `pricing_fallback` with a safe
reason (`permission_denied`, `timeout`, `quote_unavailable`, or `quote_error`)
and the fallback hourly rate. The lease includes `pricingFallback`, and
`crabbox usage` prints a warning for affected leases. Its JSON output includes
`usage.pricingFallbacks`, grouped by provider, server type, and reason. Raw
provider error bodies are not exposed. Successful explicit rate overrides take
precedence and do not carry a fallback warning.

For budgeted requests, activation and workspace recovery keep the authorized
price for the same machine. A later quote failure cannot replace that price
with an unverified estimate.

With no monthly spend limit, a failed quote leaves the configured launch
options intact, including any On-Demand fallback.

With a fleet, owner or organization monthly limit, the coordinator can use the
fallback rate for a failed Linux Spot quote as an
[EC2 maximum hourly price](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_SpotMarketOptions.html)
(AWS, checked 2026-12-11). Before launch, the coordinator reserves that rate
for the full lease term plus seven minutes for cleanup. It allows one minute
for each of two attempts and five minutes between them. An extension uses
the new total term and includes the cleanup allowance only once.
The request is limited to the selected instance type, region
and Spot market. EC2 can interrupt the instance if the price rises above the bid.

The lease records the enforced rate in `pricingFallback.maxHourlyUSD`. Other
requests can use the remaining budget. For example, at a $3 hourly bid, a
one-hour lease reserves $3.35 and leaves $0.65 under a $4 limit. Extending
to two hours reserves $6.35 in total. The extra time does not extend the lease.
A request to retain a capped machine after release returns HTTP 409 and
leaves the lease scheduled to expire. Delete the machine or let the lease expire.

The reservation stays in place until the provider confirms cleanup. An admin
cannot settle the cost while deletion is pending. If cleanup takes longer than
the reserved interval, accounting continues to count elapsed time at the bid.
Each attempt can make several requests. Slow or repeated cleanup attempts
can therefore exceed the reservation.

When the coordinator confirms cleanup of a Linux AWS Spot lease with a failed
quote, it tries to verify the final compute cost while AWS can still identify
the terminated instance. It checks the account, lease tag, instance type,
platform and zone. It requires complete price history covering creation or
launch, whichever came first, through cleanup. It uses the highest rate over
that interval, limited to the enforced hourly bid when present. It applies
the minimum billing time and rounds seconds and cents up.

The coordinator records this upper bound as a `provider-bound` resolution in
the same audit history as admin corrections. The amount can exceed the original
reservation. An admin can supersede it with a verified cost.

Burstable T-series instances require admin review because
[surplus CPU credits](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/burstable-performance-instances-unlimited-mode.html)
can cost extra beyond the Spot rate (AWS, checked 2026-12-11). Missing instance
details, incomplete or paginated history, provider errors, and other providers
or markets also leave the charge unresolved.

A capped Spot lease keeps its full reservation if verification fails. Creating
or extending a lease never retries historical pricing. An admin can resolve
the charge using the commands below.

Without an enforceable maximum, a failed quote still blocks the request under
a monthly limit. This includes burstable instances. An older uncapped fallback
blocks requests in the affected budget while it holds a reservation or has
a positive unresolved charge. A completed lease whose committed cost rounds
to $0.00 still reports the failed quote without blocking other requests.

AWS references (checked 2026-12-11): [instance visibility](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeInstances.html),
[Spot history](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeSpotPriceHistory.html),
[billing by state](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-instance-lifecycle.html).

Intentional static estimates for providers or markets without
a live quote retain their existing behavior. Historical leases created before
fallback diagnostics were recorded are not relabeled or repriced automatically.

## Resolving recorded pricing fallbacks

A coordinator admin can resolve a lease's recorded uncertainty without changing
its original rates, reservation, fallback diagnostics, or lifecycle timestamps:

```sh
crabbox usage resolve cbx_0123456789ab --cost 12.34 --reason "Verified provider invoice line"
crabbox usage resolve cbx_0123456789ab --accept-estimate --reason "Reviewed and accepted the recorded estimate"
```

Use exactly one of `--cost` (a finite, non-negative USD amount, including zero) or
`--accept-estimate`, and a non-empty reason of at most 2000 characters. The command
uses the existing coordinator admin authorization; ordinary user and shared-token
credentials cannot resolve accounting. It only accepts leases with a recorded
`pricingFallback`.

Resolutions require final cost: the lease and any provider-access reservation must
have ended and no longer own compute. A running lease returns `409 lease_still_live`;
stop it or wait for it to end, then resolve its final cost. `--cost` records the
verified total budget amount. `--accept-estimate` explicitly accepts the final
committed estimate, including any held reservation for a capped fallback. Stored
resolutions do not override reservations while a lease still owns compute.

The latest resolution replaces that lease's `committedUSD` in usage summaries and
fleet, owner, and org budget checks. Estimated and reserved columns retain their
original meaning. Resolved leases no longer produce an unresolved-fallback warning
or block new admissions on pricing uncertainty. Dollar limits and unresolved
fallbacks on other leases remain enforced. A request without an enforceable
maximum needs restored pricing or an explicit rate before admission.

Each resolution appends its kind, amount, reason, admin or coordinator actor, and server
timestamp to the lease's `accountingResolutions` audit history. A later correction
supersedes the earlier amount while preserving all prior entries. `--json` returns
the complete history; admins can also read it without changing accounting via
`GET /v1/admin/leases/<lease-id>/usage-resolution`. Records without this additive
field retain their existing accounting behavior; no migration or backfill is needed.
The POST endpoint at the same path accepts `kind` (`verified-cost` or
`accept-estimate`), `reason`, and `amountUSD` only for `verified-cost`; actor and
timestamp always come from the coordinator.

Budget uncertainty errors identify up to five blocking lease IDs in the affected
scope, report how many remain, and show the exact resolution command. Resolve those
leases and retry to discover any remaining blockers.

## Budget guardrails

Budgets are enforced on lease creation. Exceeding any active-lease limit or monthly
committed-USD budget rejects the request with HTTP 429 (`cost_limit_exceeded`). All
budgets default to `off` when their environment variable is unset or non-positive.
Active limits keep counting a live managed lease after its heartbeat deadline until
cleanup commits a terminal state, because its provider resource may still exist. The
usage summary's active count uses the same definition.

The deployed and preview coordinator configuration sets the fleet-wide, per-org,
and capacity-admin active-lease caps to 50. The ordinary per-owner cap is 10.
Monthly committed-USD budgets are $100,000 fleet-wide, $50,000 per owner, and
$100,000 per org.

Individual owners can have an exact concurrent-lease cap in the runtime-owned
`CRABBOX_LEASE_POLICY_OVERRIDES` document:

```json
{"owners":{"github:1000000001":{"maxActiveLeases":20}}}
```

Use the authenticated immutable owner ID, not a GitHub login. `maxActiveLeases`
must be an integer from 1 to 2147483647 and is supported only under `owners`.
It replaces that owner's ordinary or capacity-admin cap, including when lower.
It does not grant capacity-admin membership, bypass fleet/org caps, or change
monthly budgets. Omitting the field restores the owner's normal tier. Existing
lifetime fields in the same document remain unchanged. Keep individual policy
exceptions out of source control and use the reviewed policy-replacement workflow
in [Operations](../operations.md#deployment), preserving all unrelated fields.
Deploy support for this field before adding it to live policy; older validators
reject it, so remove it with the guarded workflow before rolling back to one.

Active-lease checks run in fleet → owner → org order, before monthly budgets.
The capacity response's `admissible` and `blockedBy` use that same order, with
`blockedBy: null` when all three caps have headroom. New fleet/org limit fields
use `null` for unlimited; the existing owner `effectiveLimit` retains numeric `0`.
An allocation refused by the fleet cap says `fleet active lease limit exceeded`;
owner and org refusals say `active lease limit for owner exceeded` and
`active lease limit for org exceeded`. Allocation errors include the candidate
lease in their count; capacity reports existing leases only.

```text
CRABBOX_MAX_ACTIVE_LEASES            fleet-wide active lease cap
CRABBOX_MAX_ACTIVE_LEASES_PER_OWNER  per-owner active lease cap
CRABBOX_MAX_ACTIVE_LEASES_PER_ORG    per-org active lease cap
CRABBOX_CAPACITY_ADMIN_OWNERS        comma-separated owners with an elevated active lease cap;
                                      use github:<numeric-id> for GitHub users
CRABBOX_DEPLOYMENT_CAPACITY_ADMIN_OWNERS
                                      additional capacity admins managed in deployment config
CRABBOX_SHARED_CAPACITY_OVERRIDE_OWNERS
                                      capacity admins exempt from fleet and org active caps
CRABBOX_MAX_ACTIVE_LEASES_PER_CAPACITY_ADMIN
                                      per-owner active lease cap for capacity admins
CRABBOX_MAX_MONTHLY_USD              fleet-wide monthly committed-USD budget
CRABBOX_MAX_MONTHLY_USD_PER_OWNER    per-owner monthly committed-USD budget
CRABBOX_MAX_MONTHLY_USD_PER_ORG      per-org monthly committed-USD budget
CRABBOX_DEFAULT_ORG                  org assigned when no org header is present
```

Capacity membership combines both owner lists case-insensitively. Deployment
configuration can add members without replacing a secret-backed owner list.
Capacity membership does not grant administrative API access.

A member of `CRABBOX_SHARED_CAPACITY_OVERRIDE_OWNERS` bypasses fleet and org
active-lease caps only when that owner also belongs to the combined capacity-admin
list and the admin owner limit is positive. Membership uses the same case-insensitive
normalization. This explicit override leaves the owner cap, all monthly budgets,
authentication, and usage accounting unchanged. Other capacity admins still share
the fleet and org caps. Production enables this override for its configured deployment
admin; preview does not enable it. Capacity reports the caller's effective shared
limits as `null` while retaining the real aggregate counts.

Monthly budget checks add the candidate lease's `reservedUSD` to the month's existing
`committedUSD` for the relevant fleet, owner, or org scope. Live managed leases keep
reserving budget after a UTC month rollover until they finish. Finished leases are
attributed to their creation month, as before. Usage reports retain their selected-month
filter, so live leases created in an earlier month additionally count toward admission
but do not appear in the current month's report. A lease that would push the scope over
budget is refused before it provisions. Active-lease checks still run first; monthly
checks still run in fleet → owner → org order.

## Identity for usage accounting

Leases are attributed to an owner and an org. The broker resolves them by token kind:

- **Signed GitHub login token** — carries an immutable `github:<numeric-id>` owner plus
  verified org and display login identity from the payload.
- **Admin token** (`CRABBOX_ADMIN_TOKEN`) — owner is a verified Access JWT email if present,
  else the `X-Crabbox-Owner` header, else `unknown`; org is the `X-Crabbox-Org` header,
  else `CRABBOX_DEFAULT_ORG`, else `unknown`. The CLI sets `X-Crabbox-Owner` from
  `CRABBOX_OWNER`, then `GIT_AUTHOR_EMAIL` / `GIT_COMMITTER_EMAIL`, then
  `git config user.email`, and `X-Crabbox-Org` from `CRABBOX_ORG`.
- **Shared token** (`CRABBOX_SHARED_TOKEN`) — owner is a verified Access JWT email if present,
  else `CRABBOX_SHARED_OWNER`, else `unknown`; org is `CRABBOX_DEFAULT_ORG`, else `unknown`.
  The `X-Crabbox-Owner` / `X-Crabbox-Org` headers are not honored for shared-token requests.
- A missing org displays as `unknown` but uses a distinct accounting identity from an org
  explicitly configured with the label `unknown`.
- Raw Cloudflare Access identity headers are ignored; only a verified Access JWT email
  (validated against `CRABBOX_ACCESS_TEAM_DOMAIN` / `CRABBOX_ACCESS_AUD`) can become the
  bearer-token owner.

## Related docs

- [usage command](../commands/usage.md)
- [Orchestrator](../orchestrator.md)
- [Provider Reference](../providers/README.md)

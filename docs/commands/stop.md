# stop

`crabbox stop` ends a single lease. For coordinator-backed and direct cloud
providers it releases or deletes the backing machine; for delegated runners it
tears down the underlying sandbox; for static `provider=ssh` hosts it attempts
connection cleanup and removes the local claim without stopping or deleting
the machine unless [power hooks](../providers/ssh.md#power-hooks) are configured.

```sh
crabbox stop swift-crab
crabbox stop --id cbx_0a1b2c3d4e5f
crabbox stop --provider namespace-devbox swift-crab
crabbox stop --provider daytona swift-crab
crabbox stop --provider e2b swift-crab
crabbox stop --provider ssh --static-host mac-studio.local mac-studio.local
```

`crabbox release` is a compatibility alias for `crabbox stop`.

Before release, Crabbox may use SSH to write the GitHub Actions stop marker
and stop the egress client. If both fail with the same SSH exit 255 diagnostic,
Crabbox prints one warning and continues with release. The warning gives a
short reason when recognized and omits raw SSH output. A guest cleanup warning
alone cannot tell you whether the provider deleted the machine.

Coordinator-backed stops wait for confirmed provider cleanup by default. To
return once the coordinator has durably accepted deletion, use:

```sh
crabbox stop --provider aws --id cbx_0a1b2c3d4e5f --wait=false
```

The coordinator continues cleanup and capacity accounting. Pending cleanup
retains the local claim and SSH recovery files; acceptance does not mean the
machine is already gone. Run `stop --wait` again to confirm completion and
remove those local files. Direct providers do not support `--wait=false`.
Guest shutdown hooks still run before the release request.

## Repeating a stop

For coordinator cleanup marked `blocked`, automatic retries have stopped after
a two-hour window of verified provider refusals. Inspect the named resource and
its ownership and identity, delete it manually or restore the expected state,
then run the same `crabbox stop` again. Stop requests one more attempt without
resetting the refusal window; a continued refusal immediately blocks again.
Verified absence completes cleanup and allows removal of local recovery files.
A deferred candidate cleanup may also be blocked on an otherwise healthy lease;
stop re-arms that candidate's cleanup alongside the normal lease release.
Timeouts, HTTP 503 responses, authentication or inventory unavailability, and
unknown errors remain retryable without this bound.

An exact failed Azure lease can instead be retained with [hold](hold.md).
Held claims refuse ordinary and forced stop, reuse, and automatic cleanup;
the retained disk and companions require a separate salvage decision. After
separately authorized salvage and external disposal, use
`hold --provider azure --id <canonical-cbx-id> --finalize` to verify every
resource slot absent and retain a terminal hold receipt. Neither ordinary nor
forced `stop` bypasses a hold; finalization never authorizes cloud deletion or
reuse of the same ID.

A repeated stop can exit 0 when the provider validates a retained terminal
receipt for the exact canonical lease ID, as Incus does. Keep that receipt and
the original provider configuration; a slug may now identify another live lease.

Providers such as Boxd remove the local claim after verifying that the resource
is absent. When the strict claim resolver identifies a missing canonical claim,
ordinary CLI stop exits 1 with `lease <id> has no local claim`, rather than an
identity-mismatch error. If the earlier stop reported verified absence, nothing remains to do.
Without a claim or receipt, however, Crabbox cannot distinguish that replay from
an unknown ID or lost local state and does not infer successful cleanup. Check
the ID, selected provider, and provider inventory before attempting recovery.
This missing-claim result performs no provider deletion. An existing claim with
a conflicting ID, provider, or scope still fails as an identity mismatch.
Other resolver callers retain their existing strict-mismatch error contract.

## Repository-scoped cleanup

Ordinary `stop` is an administrative lease operation: changing the current
directory does not restrict it to that repository's claims. Integrations that
must not clean up a lease after another checkout reclaims it use:

```sh
crabbox stop --current-repo --id cbx_0a1b2c3d4e5f
```

This mode requires a canonical fixed-ID lease and a supported provider. The
release owner validates the current repository under the same exclusive claim
fence used for deletion, before provider or connection cleanup. A transfer that
finishes first makes the previous repository's cleanup fail. A running
[`exec`](exec.md) keeps this release waiting until its transport has finished.
Validated terminal tombstones are safe, side-effect-free successes even when a
compact tombstone no longer retains a repository path.

Direct Daytona and Boat (`ascii-box`) fixed-ID leases support this mode. Other providers,
ordinary non-fixed claims, coordinator routes, and recovery/controller identity
flag combinations are rejected. Query `crabbox exec --check` before allocation
and require `currentRepoStop: true` when integrating fixed-ID lifecycle cleanup.
Ordinary administrative `stop` remains unchanged.

For coordinator-backed leases, the preliminary lookup has a ten-second budget.
If it stalls, ordinary stop warns and proceeds through the existing
provider-scoped release request. Provider identity mismatches still block
release; `--force` still requires successful inspection. Canceling the command
does not start a release fallback. Cleanup must still be confirmed before local
claim and SSH artifacts are removed.

Coordinator guest cleanup uses the same stored lease SSH key and authoritative
host-key pin as `ssh`, `connect`, and `run`. If the lease key is absent locally,
cleanup attempts the configured identity with the pinned host key. SSH
preparation or connection failures warn and do not block provider release.

If a fixed-ID create was admitted by the coordinator but never allocated a
machine, `stop` cancels that intent and confirms the cancellation even when
the preliminary lease lookup returns 404. This includes a create rejected by
a quota check. The owner, organization, and selected provider must match.
Delayed creates cannot allocate after this confirmation; a genuinely unknown
ID still fails, and an allocation already in progress must finish cleanup
before Stop reports success.

## Identifying the lease

Pass the lease as a positional argument or with `--id`; both accept the
canonical `cbx_...` ID or an active friendly slug (see
[Identifiers](../features/identifiers.md)). Supplying both `--id` and a
positional argument, or more than one positional argument, is an error.

Several providers also accept their own native identifiers in addition to the
Crabbox lease ID and local slug:

- `aws` — direct fixed-ID canonical stops can replay a retained terminal
  receipt after successful instance/key cleanup, with fresh account, configured
  region, identity, and inventory checks. Older compact tombstones lack the
  required binding and still fail closed after upgrading; missing inventory
  alone never acknowledges cleanup. This does not extend to slug, raw instance,
  or ordinary non-fixed lookups. See [AWS fixed-ID replay](../providers/aws.md#fixed-id-replay).
- `blacksmith-testbox` — accepts a Testbox ID or slug only with an exact local
  organization/API-scoped claim and matching native workflow identity. It stops
  the Testbox through the native CLI and removes the claim/key only after fresh
  native status confirms the exact ID in state `completed` and an optional
  `gh` read confirms its exact associated GitHub run is terminal. A missing run
  association or unavailable GitHub read returns nonzero and retains recovery
  ownership; retry the same stop after association or access becomes available.
  Native completion alone never proves GitHub cancellation. If native stop leaves
  that exact associated run active, the claim-fenced stop requests its cancellation
  through existing `gh` access, then waits within the same cleanup budget for
  terminal confirmation. Cancellation requires GitHub Actions write permission;
  missing access or unconfirmed completion retains recovery state. A rejected
  cancellation can reconcile if the exact run subsequently confirms completion.
  Status remains read-only, and acquisition rollback without a persisted
  ownership claim does not cancel GitHub runs.
  Failed native stops can reconcile through the same confirmation; ambiguous,
  failed or cancelled queries retain the original stop error and local state.
  Verification and local artifact cleanup failures remain visible alongside the
  native error and exit code. Failed artifact removal retains the exact claim;
  an already absent lease key directory is safe to finalize.
  Legacy or lost claims require independently verified native Blacksmith cleanup;
  raw IDs alone never authorize stop. See
  [Blacksmith Testbox](../features/blacksmith-testbox.md).

- `blaxel` — accepts a Crabbox lease ID (`blx_<sandbox-id>`) or local slug and
  deletes the Blaxel sandbox only when the local claim and remote ownership
  labels match. Missing sandboxes keep the local claim unless
  `--blaxel-forget-missing` is set.
- `namespace-devbox` — shuts down the Namespace Devbox by default and retains
  its exact local claim and SSH files for reuse. Set
  `namespace.deleteOnRelease` (or pass `--namespace-delete-on-release`) to
  delete the Devbox and local SSH files instead. Both operations reject
  missing or mismatched claims; `--force` is unsupported because Devbox
  inventory cannot independently prove lost-claim ownership.
- `namespace-instance` — accepts a lease ID, local slug, or Namespace instance
  ID and destroys the Compute instance only with an exact scoped local claim.
  `--force --id <exact-instance-id>` can recover a lost claim after verifying
  the instance's live Crabbox ownership labels and Namespace tenant.
- `morph` — requires an exact API-scoped local ownership claim and fresh
  matching instance metadata before pausing or deleting an instance. It pauses
  by default and retains the claim and SSH key for reuse; set
  `morph.deleteOnRelease` (or pass `--morph-delete-on-release`) to delete the
  instance and key instead. Failed provider operations preserve the claim.
- `exe-dev` — accepts a Crabbox lease ID, local slug, or exe.dev VM name only
  when an unchanged local claim binds the exact deterministic VM name,
  complete remote ownership tags, and current control route. Claimless or
  legacy unscoped tagged VMs require explicit `--reclaim` through a normal
  reuse command before stop; untagged VMs remain read-only inventory. Failed
  deletion keeps the claim.
- `semaphore` — requires an exact organization-host/project-scoped local claim
  and fresh live job ownership before stopping the Semaphore CI job. Failed
  stops preserve the claim and SSH key; verified legacy claims are safely
  upgraded before the fenced stop.
- `sprites` — requires an exact API-scoped local claim plus fresh matching
  provider ownership labels before deleting the sprite. Failed deletion keeps
  the claim; claimless sprites require explicit `--reclaim` reuse.
- `tenki` — requires an exact endpoint/workspace/project-scoped local claim plus
  fresh matching session ownership metadata before terminating the sandbox.
  Failed termination keeps the claim; claimless sessions require explicit
  `--reclaim` reuse.
- `daytona` — deletes the Daytona sandbox and waits for confirmed deletion under
  the caller's cancellation and deadline. The CLI remains signal-cancelable;
  the automatic-cleanup timeout does not shorten that lifetime. Non-cancelable
  callers, including detached job cleanup, retain the 30-second fallback.
- `coder` — stops the Coder workspace by default and removes the local claim.
  Set `coder.deleteOnRelease` or pass `--coder-delete-on-release` to delete the
  workspace instead.
- `islo` — accepts an exactly claimed `isb_...` ID, Crabbox-created sandbox
  name, or local slug and deletes the Islo sandbox. Claimless canonical names
  must first be adopted through an explicit supported `--reclaim` reuse.
- `freestyle` — accepts an exactly claimed `fsb_...` ID, Crabbox-created VM
  name, or local slug and deletes the Freestyle VM. Claimless canonical names
  remain visible to status/list but cannot be deleted until explicit
  `--reclaim` reuse persists a claim.
- `runpod` — accepts a lease ID, pod ID, pod name, or local slug only when an
  exact local claim binds that RunPod id and provider-returned name. Unclaimed
  and legacy pods remain visible to status/list but require explicit
  `--reclaim` reuse before deletion.
- `e2b` — accepts a Crabbox lease ID, local slug, or E2B sandbox ID only when
  an exact local claim binds the sandbox and configured API endpoint. Claimless
  raw or `e2b_<sandboxID>` identifiers require explicit `--reclaim`; Crabbox
  re-reads canonical remote ownership metadata and persists the exact claim
  before deletion. Failed deletion retains the claim for an exact retry.
- `railway` — refuses unclaimed service IDs. Use `--reclaim` only after
  inspecting the configured API endpoint, project, environment, service, and
  current deployment; Crabbox persists that exact one-deployment binding before
  stopping it. Failed stops retain the claim for an exact retry, while successful
  stops remove it.
- `hetzner` — requires canonical remote ownership labels and an exact local
  claim bound to the server ID and lease ID. Unclaimed resources must first be
  explicitly reclaimed through a normal reuse command; failed deletion keeps
  the claim for an exact retry.
- `vercel-sandbox` — accepts a Crabbox-created local slug or `vsbx_...` lease
  ID, verifies ownership metadata, deletes the Vercel Sandbox, and removes the
  local claim. Missing remote sandboxes preserve the claim unless
  `--vercel-sandbox-forget-missing` is explicit.
- `cloudflare-dynamic-workers` — accepts a local claim, lifecycle run ID, or
  slug, deletes loader metadata for that run, and removes the local claim.
  Stable and explicit Worker cache IDs are not lifecycle IDs. If the loader
  already reports `not found`, Crabbox removes the stale local claim.
- `cloudflare-sandbox` — accepts a Crabbox-created local slug or `cfsbx_...`
  lease ID, verifies ownership metadata, deletes the Cloudflare Sandbox through
  the configured bridge, and removes the local claim. Missing remote sandboxes
  preserve the claim unless `--cloudflare-sandbox-forget-missing` is explicit.
- `docker-sandbox` — accepts only a Crabbox lease ID or local slug backed by a
  `provider=docker-sandbox` local claim, then removes the sandbox with
  `sbx rm --force`. This is destructive cleanup, not Docker Sandbox pause, and
  it remains the manual cleanup path for clone-mode Docker Sandbox runs that
  Crabbox keeps after a successful one-shot command.
- `tart` — requires the current local claim and its recorded storage directory
  and VM ownership marker before stopping or deleting. Changed claims, replaced
  VMs, and legacy claims without ownership evidence are retained with an error.
  Missing VMs require fresh inventory and storage absence before claim removal;
  local SSH keys are retained. See [Tart ownership](../providers/tart.md#release-and-cleanup-ownership).
- `hostinger` — stops the VPS and retains its local claim and SSH key for later
  reuse. Hostinger still owns the subscription and may continue billing it.
- `ssh` (static hosts) — attempts shared connection cleanup, then removes the
  local claim without stopping or deleting the host. See
  [Static SSH connection cleanup](../providers/ssh.md#connection-cleanup).
- `xcp-ng` — requires an exact pool/account-scoped local claim for the same
  Crabbox lease, slug, and VM UUID, then verifies fresh live ownership metadata
  before deleting the VM. Missing or mismatched claims never authorize
  deletion, and provider failures preserve the claim for a safe retry.

## Behavior by provider mode

The action `stop` takes depends on how the lease was created:

- **Coordinator-backed** (`aws`, `azure`, `daytona`, `gcp`, `hetzner` brokered
  through a configured broker) — releases the lease through the broker and prints
  `released lease=<id> server=<id>`. If the lease cannot be inspected first,
  `stop` warns and still attempts the release by ID.
- **Direct cloud and local providers** — usually delete the backing server and
  print `deleted lease=<id> server=<id> name=<name>`, but retain-capable
  providers such as `namespace-devbox`, `morph`, `kubevirt`, and `incus` stop
  or pause instead
  when their `*.deleteOnRelease` setting is `false` (some providers print a
  provider-specific release message instead, for example
  `stopped lease=<id> instance=<name> retained=true` for retained Incus
  instances). Hostinger is stop-only and prints `billing=still-owned`; it does
  not delete or cancel the subscription.
- **DigitalOcean, Linode, Vultr, and Scaleway** — require canonical live
  ownership tags plus an exact local claim for the same provider account or
  project and resource before reuse or deletion. Claimless resources remain
  visible in read-only inventory and require explicit supported `--reclaim`
  reuse before `stop` may delete them.
- **Delegated runners** — call the provider's own teardown for the resolved
  sandbox.

For `provider=docker-sandbox`, `crabbox stop` intentionally keeps Crabbox's
cross-provider cleanup meaning. Use [`ports`](ports.md) and [`cp`](cp.md) for
non-destructive post-create workflows on a running sandbox. The separate
[`pause`](pause.md) and [`resume`](resume.md) commands are provider-dependent
and are not supported by Docker Sandbox.

Coordinator-backed stops refresh guest connection state inside the release owner.
A confirmed deletion skips guest SSH cleanup and repeats only local connection
cleanup, without another provider release request. Retained machines and pending
or failed provider cleanup do not count as confirmed deletion. Confirmation
requires the coordinator's `cleanupCompletedAt` fact and a hostless public record;
`released` state or an accepted provider DELETE alone is insufficient.

An explicit stop of a historical managed lease that still has provider identity
but lacks `cleanupCompletedAt` asks the coordinator to re-observe and clean that
exact owned resource. Local claims and SSH artifacts remain until the retry
publishes completion. During rollout, deploy the coordinator Worker before using
a CLI version that requires this completion fact.

For SSH leases, shared connection cleanup makes best-effort attempts to signal
[Actions hydration](../features/actions-hydration.md) shutdown, stop local
mediated-egress daemon state and supported remote egress clients, and log out
remote Tailscale when stored lease metadata marks it enabled. Providers can
gate remote cleanup behind their ownership checks. Guest cleanup
uses the adapter's live endpoint and stored lease SSH key. Direct release-only
resolution still skips local key preparation; stop prepares guest access
separately so a missing or invalid local key cannot block provider deletion.
Preparation failures warn and skip guest cleanup. Claim-only recovery for an
absent resource does not contact a stored, potentially stale endpoint.
The ordered remote cleanup
chain has a 35-second budget, including coordinator guest network selection and
reserving five-second windows for later egress
and Tailscale cleanup. Responsive hydrated jobs keep their normal 20-second
stop-marker grace; cancellation or the phase deadline ends that wait early.
The local egress daemon stays alive through guest cleanup. Coordinator-backed
explicit stops share one five-minute cancellation budget from the first lease
inspection through claim acquisition, guest cleanup, release requests, and cleanup
observation; an earlier caller deadline wins. Phase limits cannot restart this
budget. Pending or failed provider cleanup still returns an error and preserves
the local claim and SSH artifacts for a later retry.
The error includes an exact `status --json` command to check cleanup progress.
When the coordinator reports `cleanupRetryAt`, it also confirms that cleanup
will retry automatically. Repeat `stop` after `cleanupStatus` becomes `complete`
to remove the retained local artifacts.

If automatic expiry already owns cleanup, explicit stop observes that operation
even while the lease remains `active`. A current retry claim takes precedence over
diagnostics from the previous failed attempt; a new failure that clears the claim
still returns an error. Stop preserves the local claim and SSH
artifacts until the same resource has confirmed cleanup. When expiry finishes as
`expired` with `cleanupCompletedAt` and retired access, stop uses the coordinator's
idempotent release endpoint to finalize the release without another provider
deletion, then cleans up local artifacts. A changed resource or cleanup claim,
missing completion evidence, cancellation, or the existing observation deadline
retains local recovery material. After a pending stop, check `status --json` and
retry once cleanup advances; expiry completion may appear before `cleanupStatus`
becomes `complete`.

After confirmed coordinator-backed deletion, SSH masters created with canonical
lease credentials are explicitly closed and observed to exit before local
artifacts are removed. If that step fails, Stop reports that remote deletion is
confirmed but local cleanup remains pending;
the retained claim permits a local-only retry.

Local daemon lock waits also honor the operation context. Once provider deletion
is confirmed, a canceled local daemon cleanup warns without undoing that result.
Already-started local process teardown remains joined. Synchronous filesystem
operations and existing process-inspection and termination helpers are not
interrupted by this context, so this is not a strict wall-clock limit.
Direct and delegated providers retain their existing caller lifetime. Static SSH attempts cleanup
before local unclaiming, even without hydration state; remote failures warn
but do not block unclaiming. See the [static provider details](../providers/ssh.md#connection-cleanup)
for marker paths, Linux egress process-matching scope, and Tailscale limits.

## Flags

`stop` accepts the shared provider-selection and target flags. The most common:

```text
--provider <name>          provider to act against (see crabbox providers)
--id <lease-or-slug>        lease ID or slug (equivalent to the positional arg)
--wait                      wait for coordinator cleanup (default true)
--current-repo              restrict fixed-ID cleanup to its current repository owner
--reclaim                   explicitly adopt a provider resource when that provider supports safe stop adoption
--force                     recover one exact resource through verified provider adoption or an inspected coordinator lease
--target linux|macos|windows
--windows-mode normal|wsl2
--static-host <host>        static SSH host (provider=ssh)
--static-user <user>        static SSH user (provider=ssh)
--static-port <port>        static SSH port (provider=ssh)
--static-work-root <path>   static target work root (provider=ssh)
--static-stop-command <json-argv>  local argv run after the last local lease on the host (provider=ssh)
```

`--force` is a targeted recovery operation, not an ownership bypass. It always
requires both an explicit `--provider` and an exact `--id`; positional IDs,
coordinator slugs, `--reclaim`, and internal controller release-identity flags
cannot be combined with it. Providers with a
verified stop-adoption contract inspect the exact remote resource, validate its
provider scope and ownership metadata, persist a conflict-safe local claim,
and then perform their ordinary claim-fenced stop. Brokered providers inspect
the exact coordinator lease and verify its provider before release; inspection
failures never fall back to releasing an unverified ID. Providers without a
verified recovery contract reject `--force` and direct the operator to their
native provider CLI. `cleanup` does not support `--force`.

For direct Azure fixed-ID VMs, use `stop --force --provider azure --id
<canonical-cbx-id>` when a restart or redeployment has lost the local claim.
Recovery validates the VM's lease, provider key, create-intent fingerprint,
attempt nonce, deterministic name, immutable VM ID, and account scope before
durably restoring the claim and entering normal guarded deletion. Incomplete
or conflicting identity is rejected; ordinary `stop` does not adopt an unclaimed
fixed-ID VM. If cleanup is interrupted after the VM is deleted, retry the same
command: the retained claim supplies the companion-resource identities. A
completed recovery retains the single-use terminal receipt, and retries are
idempotent.

If the fixed Azure claim still exists but the VM and its original cleanup
binding are missing, the same command can finish the claim after external
cleanup. It verifies that the VM, NIC, public IP, managed OS disk, and quarantine
security group are all absent in the configured account. Any remaining resource
found by a check (including an untagged disk), failed read, or VM observed to
reappear blocks recovery and retains the claim. Inspect and clean up remaining
resources in Azure before retrying. This recovery only reads Azure; it never
deletes orphan companions. It uses the existing claim format and terminal
receipt, so interrupted attempts can be retried without a claim migration.
Automatic cleanup does not initiate this recovery.

These are point-in-time checks, not a lock on other Azure writers. A resource
recreated after its absence check may still exist when the local claim becomes
terminal; terminal retries do not inspect Azure again. Inspect and clean up any
recreated resources directly in Azure.

For direct Daytona and ASCII Box/Boat claims, `stop --force --provider <provider>
--id <canonical-cbx-id>` can also forget a resource that the provider has already
removed. Core requires an exact native not-found and complete, unfiltered
inventory absence in the claim's original provider scope, then removes only the
unchanged local claim under its lock. It reports `forgotten locally (resource
absent)`, sends no deletion or guest cleanup, and leaves keys and registrations
alone. Failed or partial inventory, authentication failures, identity mismatch,
and cancellation retain the claim. Fixed-ID replay records, checkpoint-held
claims, and coordinator/runtime-adapter registrations cannot use this path.

ASCII Box opts into the same recovery for ordinary `stop`, preserving its
existing behavior. Ordinary Daytona `stop` still fails closed on initial
absence; forced recovery requires a claim created with account binding. See
[Daytona recovery](../providers/daytona.md#recovering-pre-binding-claims) and the
[ASCII Box account limitation](../providers/ascii-box.md#absence-recovery-scope).

For Boxd claims left by an ambiguous create with no immutable machine ID,
`stop --force --provider boxd --id <canonical-cbx-id>` forgets only the local
claim after authenticating its original account and verifying the requested
name is absent from complete org-scoped inventory across a 30-second grace
period. A matching name or any uncertain read retains the claim; recovery never
adopts or deletes a machine by name. See [Boxd recovery](../providers/boxd.md#lifecycle-and-recovery).

For Proxmox prepared fixed-ID claims without a bound VM generation,
`stop --force --provider proxmox --id <canonical-cbx-id>` settles the claim only
after verifying the original cluster/node scope, no active clone tasks, and
complete cluster absence of the exact VMID, requested name, and lease identity.
Inventory errors or a matching VM retain the claim. Recovery leaves a terminal
receipt and never deletes a VM. See [Proxmox troubleshooting](../providers/proxmox.md#troubleshooting).

`--reclaim` remains the existing provider-specific adoption interface where
supported. `--force` is the consistent cross-provider recovery interface for
one exact resource: it reuses verified adoption for supported direct providers
and adds fresh, exact-lease inspection for coordinator-backed providers. Neither
flag bypasses provider ownership, scope, or claim-fencing requirements.

Each provider also registers its own flags; the ones relevant to `stop` include:

```text
--namespace-delete-on-release            delete the Namespace Devbox instead of shutting it down
--coder-delete-on-release                delete the Coder workspace instead of stopping it
--exe-dev-control-host <host>            exe.dev SSH API host
--sprites-api-url <url>                  Sprites API URL
--e2b-api-url <url>                      E2B API URL
--e2b-domain <domain>                    E2B sandbox domain
--hostinger-url <url>                    Hostinger API URL
--hostinger-release-action stop          Hostinger release action; only stop is supported
--azure-dynamic-sessions-endpoint <url>  Azure Container Apps Dynamic Sessions endpoint
--blaxel-forget-missing                  remove a Blaxel claim after confirming the sandbox is already gone
--cloudflare-dynamic-workers-url <url>   Cloudflare Dynamic Workers loader URL
--cloudflare-sandbox-url <url>           Cloudflare Sandbox bridge URL
--cloudflare-sandbox-forget-missing      forget a local claim when the bridge reports the sandbox missing
```

Run `crabbox stop --help` for the full, provider-aware flag list, and
`crabbox providers` for the providers available in your build.

Generated stop commands use each provider's routing hook, preserving its
endpoint, scope, and explicit release policy, including `false` overrides.
Aliases are printed as canonical provider names. Configured Azure
subscription/resource group/location, GCP project/zone, AWS region, and inherited
Kubernetes kubeconfig lists are carried as environment assignments where
appropriate; keep those assignments when copying the command. API credentials
are not included. External adapters continue to use private, digest-bound
routing files instead of printing arbitrary adapter config or arguments.

For legacy claim scopes that include sensitive URL bytes, a generated command
leaves the endpoint in your private configuration instead of printing it or
overriding it with a differently scoped URL. Keep that original configuration
available when replaying the command. This applies to Railway query/fragment
identities, opaque E2B/CubeSandbox, Proxmox, and Namespace Instance identities,
and Morph URL userinfo; existing claim keys are not rewritten.

## See also

- [`cleanup`](cleanup.md) — sweep expired direct-provider machines and stale
  local state.
- [`ports`](ports.md) / [`cp`](cp.md) — non-destructive Docker Sandbox follow-up
  operations.
- [`pond release`](pond.md) — stop every lease in a named pond at once.
- [`admin`](admin.md) — coordinator-side `release` and `delete` for operators.
- [Lifecycle & cleanup](../features/lifecycle-cleanup.md) — how leases expire
  and get reclaimed.

## Static host power recovery

With a trusted dedicated-host power contract, stop releases one durable host
reference and runs the stop hook only for the last reference. Failed or canceled
hooks keep pending-stop custody; retry ordinary stop after fixing the dependency.
`--force --static-power-acknowledge-stop` explicitly acknowledges retrying the
host hook for an exact retained `--id`; it never drops custody without successful
cleanup. Use the original config. See [Power hooks](../providers/ssh.md#power-hooks).

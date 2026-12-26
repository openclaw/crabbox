# Platinum Provider

Read this when:
- choosing `provider: platinum`;
- configuring the Platinum API endpoint, template, region, sandbox size, or
  workdir;
- changing `internal/providers/platinum`.

[Platinum](https://www.platinum.dev/docs/sandboxes) provides hosted Linux
sandboxes through a REST API. Each sandbox is a Cloud Hypervisor microVM on KVM
([comparison](https://www.platinum.dev/docs/compare/agent-sandboxes)). It is a
**delegated-run** provider: Crabbox calls the Platinum API for sandbox
lifecycle, uploads a portable archive through the file API, and runs the command
as a Platinum managed process whose output streams back over Server-Sent Events.
There is no Crabbox SSH target and no local rsync.

Crabbox owns local config, repo claims, slug allocation, archive sync
guardrails, ownership metadata, run timing summaries, and normalized
`list`/`status` output. Platinum owns sandbox state, file upload, process
execution, output buffering, and sandbox deletion.

## When To Use

Use Platinum when commands should run in a hosted Linux microVM and you do not
need a full Crabbox SSH lease. It fits isolated test runs, remote proofs, and
agent-style command execution where archive sync plus delegated execution is
enough. Commands run as managed processes, so they are not bound by the
roughly 85-second limit of Platinum's one-shot `exec` call.

Use an SSH-lease provider such as AWS, Hetzner, Azure, Google Cloud, Static SSH,
or Local Container when you need `crabbox ssh`, VNC, code-server, Actions
hydration, direct rsync behavior, or desktop/browser/code capability flags.
Platinum can install SSH keys, but only templates that run `openssh-server`
behind a public raw TCP port accept SSH; the default `pt-base` template ships
no SSH server, so Crabbox does not advertise SSH for Platinum.

Platinum is Linux-only. Desktop, browser, code, VNC, SSH, Tailscale, and
Actions runner hydration are not available.

## Auth

Create an API key in the **API Keys** tab of the Platinum dashboard
([API keys](https://www.platinum.dev/docs/api-keys)), then export it through the
environment. A key scoped to `sandboxes:write` is enough. Crabbox never accepts
the key as a command-line flag and does not persist it in `crabbox.yaml`,
`.crabbox.yaml`, trusted user config, or lease claims.

```sh
export PLATINUM_API_KEY=pt_live_...
# or
export CRABBOX_PLATINUM_API_KEY=pt_live_...
```

`CRABBOX_PLATINUM_API_KEY` takes precedence when both variables are present.
The key is sent only in the `Authorization: Bearer` header to the configured
Platinum API. Requests refuse cross-origin redirects. Crabbox strips both
variables from forwarded command environments.

Rotate the key if it was ever pasted into a chat, shell history, issue, PR,
log, or persistent artifact.

## Commands

```sh
crabbox doctor --provider platinum
crabbox warmup --provider platinum --platinum-template pt-base
crabbox run --provider platinum -- pnpm test
crabbox run --provider platinum --id quiet-river --no-sync -- echo reused
crabbox run --provider platinum --id quiet-river --sync-only
crabbox status --provider platinum --id quiet-river --wait
crabbox list --provider platinum --json
crabbox stop --provider platinum --id quiet-river
crabbox cleanup --provider platinum --dry-run
```

A lease claim is bound to the endpoint that created it. For a sandbox created
on another endpoint, pass the same endpoint to `stop`, for example
`crabbox stop --provider platinum --platinum-base-url https://platinum.example.test --id quiet-river`.
Every command Crabbox prints for a Platinum lease (the lease output's
`cleanupCommand`, the recovery in run errors, the `rerun:` and `stop:` hints
after a failed run kept by `--keep-on-failure`, and the live smoke's retry)
always includes
`--platinum-base-url` with the resolved endpoint, the default included, because
the environment or the user config can select another endpoint when the command
runs. It never includes a credential.

`warmup` keeps the sandbox until an explicit `stop` or the end of its lifetime.
A `run` without `--id` creates a sandbox and deletes it after the command unless
`--keep` or `--keep-on-failure` asks Crabbox to retain it.

## Config

```yaml
provider: platinum
target: linux
platinum:
  template: pt-base
  region: eu-west      # empty: the template's region, else the API's
  cpu: 2               # 0: the template's size
  ramMb: 2048
  diskGb: 10
  workdir: /workspace/crabbox
```

Trusted user config may also set `platinum.baseUrl`. Repository config cannot
set the base URL, because redirecting API-key traffic from a checked-in file is
not trusted.

Write the settings in a literal top-level `platinum:` mapping. YAML anchors and
aliases between nodes inside the section work. A section that comes from
elsewhere (a root `<<:` merge, an aliased `platinum` key, or
`platinum: *other`) is rejected. Otherwise Crabbox decodes only a copy of the
section in which every alias to a node outside it (in any key or value, in a
sequence, or in a `<<:` merge) is replaced with a placeholder that no setting
accepts. A key's spelling therefore makes no difference: tagged (`!!str`,
`!!binary`), quoted, escaped or aliased keys cannot bring in an outside value.
Any such reference rejects the section with a diagnostic that gives its line and
never shows the referenced value, and none of the section's values are used.
This keeps values such as a broker token out of Platinum settings, their display
and the Platinum API. An invalid section fails only Platinum commands;
other providers keep working, and `config show` reports it as `inputError`
without the value. A command that rewrites the user config, such as
`config set-broker`, does not write an invalid or referenced section back, and
says so on stderr.

Provider flags, each overriding the matching config key:

```text
--platinum-base-url
--platinum-template
--platinum-region
--platinum-cpu
--platinum-ram-mb
--platinum-disk-gb
--platinum-workdir
```

Environment overrides:

```text
CRABBOX_PLATINUM_API_KEY
PLATINUM_API_KEY
CRABBOX_PLATINUM_BASE_URL
PLATINUM_BASE_URL
CRABBOX_PLATINUM_TEMPLATE
CRABBOX_PLATINUM_REGION
CRABBOX_PLATINUM_CPU
CRABBOX_PLATINUM_RAM_MB
CRABBOX_PLATINUM_DISK_GB
CRABBOX_PLATINUM_WORKDIR
```

Defaults: API URL `https://api.platinum.dev`, template `pt-base`, the
template's own size and region, and workdir `/workspace/crabbox`. The base URL
must be absolute, must not include userinfo, query parameters, or a fragment,
and must use HTTPS except for loopback development endpoints.

Every Platinum setting is either an access setting or a provisioning setting:

| Scope | Settings | Checked by |
| --- | --- | --- |
| Access | endpoint (`baseUrl`), API key, lease claim, the `platinum:` section's origin | every Platinum command |
| Provisioning | `template`, `region`, `cpu`, `ramMb`, `diskGb`, `workdir`, lifetime (`ttl`, `maxTTL`), environment forwarding | `run` and `warmup` only |

`stop`, `cleanup`, `list`, `status` and `doctor` check only the access
settings. A `prewarm --probe-command` probe is a run, so its projected
configuration gets the run's validation before warmup allocates, including
with `--dry-run`. A creation flag such as `--platinum-region` therefore cannot
hide an invalid saved region that the probe would reload. An invalid provisioning setting, from a flag, the environment
(`CRABBOX_PLATINUM_CPU=oops`), the user config or the repo config, fails only
`run` and `warmup`, and `config show` reports it as `provisioningInputError`.
Those commands therefore still reach a retained sandbox, for example one
created while a flag overrode an invalid repo-config workdir.

The endpoint counts only as a direct key of the `platinum:` section: in the
user config, a `<<:` merge that supplies `baseUrl`, at any depth, is an access
error. The repo config may not set the endpoint at all, so any endpoint it
supplies, literal or merged, valid or not, is discarded without an error. Anything else
a merge supplies is a provisioning setting, so a repeated key or an invalid
value inside merged content fails only `run` and `warmup`.

`--class` and `--type` are rejected; size a sandbox with `--platinum-cpu`,
`--platinum-ram-mb`, and `--platinum-disk-gb`, or pick a template with
`--platinum-template`. Platinum enforces its own per-sandbox and per-tier
limits and reports them as `spec_over_tier_cap` or `spec_below_minimum`
([limits](https://www.platinum.dev/docs/sandboxes#limits)).

## Lifecycle

1. `warmup` or `run` without `--id` reads the key's organization from
   `GET /v1/auth/me`, then creates one sandbox from the configured template with
   `ttl_seconds` set from Crabbox's TTL. Platinum deletes the sandbox at the end
   of that hard lifetime, whatever its state
   ([auto-stop and cleanup](https://www.platinum.dev/docs/sandboxes-auto-stop)).
   `ttl_seconds` is the lease lifetime after the `maxTTL` clamp, rounded down to
   whole seconds, so it never exceeds that ceiling. Platinum accepts 60 seconds
   to 24 hours; a lifetime outside that range (for example with
   `CRABBOX_MAX_TTL=30s`) is refused before anything is allocated.
2. The create request carries Crabbox ownership metadata: provider, API
   endpoint scope, a random ownership token, repo marker, and pond. Platinum
   cannot change metadata after create, so the lease ID derives from the sandbox
   ID (`pt_sbx_...`) and the local claim records the endpoint, organization, and
   ownership token.
3. Crabbox prints the new sandbox ID, waits until the sandbox is `running`,
   verifies the metadata against the claim, and allocates the slug. Once
   Crabbox has the sandbox ID, any failure before the claim is written deletes
   the new sandbox; if that delete fails too, the error names the sandbox to
   delete in the Platinum dashboard. An interrupt does not abandon the create
   request: Crabbox waits for the sandbox ID, then deletes the sandbox instead
   of leaving an unclaimed one behind. If the create response itself is lost
   (a transport failure or timeout, a 5xx, or an unreadable body), Crabbox has
   no ID to delete. The error keeps the original failure and adds that Platinum
   may have created the sandbox, with its generated name
   (`crabbox-<repository>-<suffix>`), to find in the Platinum dashboard or with
   `GET /v1/sandboxes`. An explicit 4xx answer means nothing was created.
4. Unless `--no-sync` is set, Crabbox builds a portable archive, uploads it with
   `PUT /v1/sandboxes/{id}/files`, and extracts it with a managed process. With
   `sync.delete: true`, Crabbox extracts into a staging directory and replaces
   the workdir.
5. The command runs as a [managed process](https://www.platinum.dev/docs/processes)
   in the workdir, with `bash -c` when the template has bash and `sh -c`
   otherwise. Once Platinum returns the process handle, Crabbox prints
   `platinum workload started handle=<id>` on stderr. Its stdin is `/dev/null`, so commands that read until end of
   input, such as `cat`, finish. Its stdout and stderr stream back separately
   and keep their exit code. When the stream connection ends early, Crabbox reconnects at the last
   byte offset, so output is neither repeated nor skipped. If Platinum's
   256 KiB output buffer overflowed before Crabbox read it, Crabbox prints how
   many bytes were dropped. Cancelling the run stops the remote process. One case
   is an exception: when a process-start request itself times out or fails in
   transport (or gets a 5xx), Platinum may have started the process without
   returning its handle, so Crabbox cannot stop it. This applies to the command
   and to the processes that prepare and extract the synced workspace. A one-shot sandbox is deleted as usual. For a
   retained sandbox, the error says the start outcome is unknown, names the
   lease, slug and sandbox, and gives the recovery: the printed
   `crabbox stop --provider platinum --platinum-base-url <endpoint> --id <slug>`,
   or list the sandbox's processes with
   `GET /v1/sandboxes/<id>/processes` and stop the running one with
   `DELETE /v1/sandboxes/<id>/processes/<handle>`. Stopping can also fail:
   when Platinum refuses the stop request (for example with a 503) or does not
   answer it, the process may still be running. A one-shot sandbox is deleted
   as usual. The stop's own answer is printed on a separate
   `warning: platinum could not stop process ...: stop failed: HTTP <NNN>, code <code>: ...`
   line, so the run error keeps only the primary failure's status and code. For
   a retained sandbox, the run error names the process, lease, slug and sandbox,
   says the process may still be running, and gives the recovery: the printed
   `crabbox stop` command, or retry
   `DELETE /v1/sandboxes/<id>/processes/<handle>`.
6. One-shot sandboxes are deleted after `run` unless `--keep` is set. Retained
   sandboxes can be reused with `--id` and later removed with `stop`. Process
   and file calls pass `resume=true`, so a sandbox that was stopped in the
   dashboard starts again for the next run.

`stop` prints `released` only once both the sandbox and its local lease claim
are gone. If the claim cannot be removed (for example, the claims directory is
not writable), `stop`, and a one-shot `run`'s cleanup, fail and name the claim
file, which keeps reserving the lease. Running the printed `stop` again, once
the directory is writable, finishes the release.

`stop` and `cleanup` treat a `sandbox_not_found` response as absence only when
the current key belongs to the organization recorded in the claim; a key from
another organization fails closed instead of forgetting the claim. A bare 404
from a wrong base URL path never counts as absence. `cleanup` deletes claimed
sandboxes whose idle timeout has passed, removes claims for sandboxes that are
already gone, skips claims from other organizations, and honors `--dry-run`.

`list` reads the organization's sandbox inventory page by page and shows only
sandboxes with matching Crabbox metadata and a local claim.

## Capabilities

- SSH: no.
- Crabbox sync: yes, delegated archive upload and remote extraction.
- Provider sync: no separate provider-native sync step.
- Desktop / browser / code / VNC: no.
- Actions hydration: no.
- Preview URLs: not exposed through Crabbox; use the Platinum API or dashboard.
- Coordinator broker: no, Platinum always runs direct from the CLI.
- Pause/resume, checkpoints, and forks: not advertised.
- Claim expiry bound: 24 hours, Platinum's maximum `ttl_seconds`.

## Live Smoke

Run the guarded hosted lifecycle smoke only when you intend to create a real
short-lived Platinum sandbox:

```sh
CRABBOX_LIVE=1 \
CRABBOX_LIVE_PROVIDERS=platinum \
PLATINUM_API_KEY=pt_live_... \
scripts/live-smoke.sh
```

The top-level smoke dispatches to the provider-specific script, which can also
run directly:

```sh
CRABBOX_LIVE=1 \
CRABBOX_LIVE_PROVIDERS=platinum \
PLATINUM_API_KEY=pt_live_... \
scripts/live-platinum-smoke.sh
```

Set `CRABBOX_PLATINUM_BASE_URL` to target another Platinum API, and
`CRABBOX_PLATINUM_SMOKE_TEMPLATE` to use a template other than `pt-base`.

The smoke builds `bin/crabbox` unless `CRABBOX_BIN` points at an existing
binary and creates one uniquely named Crabbox-owned sandbox. It then proves:

- initial archive sync and environment forwarding;
- separate stdout and stderr. The CLI's two streams are captured separately,
  never merged, and each marker must appear on its own stream and be absent from
  the other. Markers are printed as whole lines built from two words, so command
  text the CLI might echo can never satisfy them;
- the CLI's own `--timing-json` record: the sync ran and the command exited 0;
- `doctor`; `status --wait` reporting the sandbox `running` and ready; `list`;
  and `cleanup --dry-run`;
- a real reuse: the same lease and a second sync that ran, adding, updating and
  deleting files;
- exit-code propagation: exit 23 counts only with the workload's stdout marker
  and the CLI's record of a command exit 23 in the same lease.

It then stops the sandbox. Teardown counts as confirmed only when the local
lease claim for the slug is gone, no matching Crabbox-owned inventory remains,
and the Platinum API reports every sandbox the run created as absent. While the
claim remains, for example after the sandbox expired or after the remote delete
succeeded but the claim could not be removed, the smoke retries the targeted
`stop`. If the claim is still there after three attempts, teardown is
unconfirmed and the smoke keeps its state for the printed retry. To check
absence, the smoke asks the Platinum API directly for each sandbox.
It passes only when each one answers `404 sandbox_not_found` as JSON; a 401,
403, bare 404 or 5xx is not absence. Without a sandbox id, it searches the
inventory by the run's sandbox name instead of assuming absence, unless the
create was never sent or Platinum refused it. The key reaches `curl` through
standard input, never its arguments. Each completed stage prints
`step=<name> status=pass`.

The script exits with `classification=environment_blocked` when live mode,
provider selection, or an API key is missing. The CLI ends every Platinum API
error with a fixed trailer, `(platinum status=<NNN> code=<code>)`. A run error
carries only its primary failure's trailer; a failed cleanup step, such as a
process stop, is reported on its own warning line without one. Every failure is
classified by its phase first and by that trailer second, and the smoke prints
`failure_phase=<phase> provider_answer=<status:code>` before the classification:

| Phase | When | Trailer 429, 402, 503 `capacity` | Trailer 401, 403 | Other trailer | No trailer |
| --- | --- | --- | --- | --- | --- |
| preflight | nothing allocated: `doctor`, or an initial run that ends before `provisioning` | `quota_blocked` | `environment_blocked` | `diagnostic_only` | by phrase: authentication, DNS, TLS and connectivity are `environment_blocked` |
| allocation | an initial run from `provisioning`, or a reuse run, before the workload handle | `quota_blocked` | `environment_blocked` | `diagnostic_only` | `diagnostic_only` |
| workload | after `platinum workload started handle=...` | `diagnostic_only` | `diagnostic_only` | `diagnostic_only` | `diagnostic_only` |
| teardown | stop, inventory and absence checks | `diagnostic_only` | `diagnostic_only` | `diagnostic_only` | `diagnostic_only` |

`diagnostic_only` always exits nonzero. The smoke is the guarded-live tier of
the provider lifecycle contract: opt-in evidence that a real sandbox is
acquired, used and released with zero residue, next to the credential-free
hermetic tests. A blocked classification is therefore allowed only before the
workload handle is reported, when no evidence has started. After it, every
failure, a 429 or a 403 included, fails the smoke, and teardown is still
checked. Phrases are read only in preflight, so once anything may be allocated,
a failure without an API answer (connection refused, EOF, TLS) fails the smoke. A workload that ran and failed (`errorKind`
`command-exit`, or `timeout` after the handle was reported) is
`<step>_workload_failed`, `diagnostic_only`, whatever the command printed. The smoke sets `CRABBOX_SYNC_DELETE=true` for its own
runs, because its reuse check needs the second sync to remove a stale file. A
successful live proof prints `classification=live_platinum_smoke_passed`.

If the create request was sent but the CLI never received a sandbox ID (for
example, a lost or timed-out response), the run is classified
`create_outcome_unknown` rather than environment blocked. The smoke then lists
the API for live sandboxes named `crabbox-<slug>-*` (its repository directory is
named after the slug) and reports teardown as failed or unconfirmed, naming
each sandbox it finds and how to delete it.

If the smoke is interrupted, remove the sandbox with
`crabbox stop --provider platinum --platinum-base-url <endpoint> --id <slug>`;
a failed teardown prints that command. The smoke creates its sandbox with an
explicit `--ttl 30m`, whatever `CRABBOX_TTL` the caller has set (a lower
`maxTTL` still clamps it), so Platinum deletes it within 30 minutes even if
teardown fails.

## Limitations

- One file upload is limited by Platinum's per-upload cap, reported as
  `413 payload_too_large`; normal Crabbox large-sync guardrails still apply.
- `--checksum` and SSH/rsync-specific sync options are not supported.
- Delegated run options that require an SSH target or local proof surface are
  rejected, including script injection, fresh PR hydration, full rsync, env
  helpers, output capture artifacts, downloads, artifact globs, emitted proof
  bundles, and `--stop-after`.
- Sandbox lifetimes outside Platinum's 60-second to 24-hour range are refused
  before allocation; adjust `--ttl` or `maxTTL`.
- IDs must be a Crabbox slug, a `pt_sbx_...` lease ID, or a raw Platinum
  sandbox ID that has a matching local claim.

## Related Docs

- [Provider backends](../provider-backends.md)
- [Provider live smoke](../features/provider-live-smoke.md)
- [Provider Reference](README.md)

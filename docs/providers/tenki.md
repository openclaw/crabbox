# Luxor Provider (formerly Tenki)

Read when:

- choosing `provider: luxor` (preferred) or the legacy `provider: tenki`;
- running Crabbox on Luxor sandbox VMs;
- changing `internal/providers/tenki`.

> **Rename note:** Tenki is now Luxor Agent Cloud (Luxor Sandbox). Use
> `provider: luxor`. The old `tenki` provider name still works.
>
> The canonical provider id stays `tenki`, so existing leases and claims keep
> resolving. That id still appears in command output, `--tenki-*` flags, the
> `tenki:` config section, and `CRABBOX_TENKI_*` variables.

Crabbox runs the `luxor` CLI, and falls back to `tenki` when `luxor` is not on
`PATH`. From CLI 2.10, both commands share one login. An older `tenki` has its own
login and does not accept `lx_` keys or `LUXOR_*` settings. If you have both and
still need leases from that older login, set `tenki.cliPath: tenki` until you
stop them. Fixed leases stay valid when both commands use the same workspace.

Luxor is an SSH-lease provider. Crabbox asks the Luxor CLI to create and delete
sandbox sessions, then runs normal Crabbox sync/commands over SSH through
Luxor's sandbox SSH WebSocket proxy using the Luxor-managed SSH key and
per-session cert.

Crabbox verifies gateway host certificates against Luxor's certificate authority.
If the Luxor CLI reports a `known_hosts_file`, that file is authoritative. When
the CLI omits it, Crabbox uses the same workspace key and API endpoint as the CLI
to retrieve the CA and discover the session's gateway identity. It writes a
separate authority file alongside the native session certificate, without
changing Luxor's private keys or certificates. Authority discovery and client
certificate refresh require a workspace
API key (`lx_` or legacy `tk_`) from `luxor onboard` or `LUXOR_API_KEY`.

Gateway certificates signed by the trusted CA can rotate without enrolling
individual leaf keys. Failed discovery, unknown authorities, or missing trust
files fail closed; Crabbox does not enroll leaf keys or consult other host-trust
sources. Each new SSH connection rereads the authority file instead of reusing
a multiplexed connection. Existing connections are not retroactively revoked.

## When To Use

Use Luxor when the remote Linux machine should be a Luxor sandbox session but
Crabbox should still own repo sync, command execution, `ssh`, and artifact
collection.

Luxor is Linux-only. Desktop, browser, code, and Tailscale features are not
enabled by this provider.

## Commands

```sh
crabbox warmup --provider luxor
crabbox run --provider luxor -- pnpm test
crabbox run --provider luxor --id swift-crab -- pnpm test
crabbox ssh --provider luxor --id swift-crab
crabbox stop --provider luxor swift-crab
crabbox list --provider luxor --json
```

## Fixed Lease IDs For Orchestration

Use `warmup --lease-id` when a controller must retry allocation after an
interrupted dispatch. Choose one canonical ID (`cbx_` plus 12 lowercase hex
characters) per operation, and keep that ID and the same allocation settings
for every retry:

```sh
lease="cbx_$(openssl rand -hex 6)"
crabbox warmup --provider luxor --network public --tailscale=false \
  --lease-id "$lease" --slug worker-job --keep=true \
  --ttl 1h --idle-timeout 10m

# Repeat the same warmup command after an interrupted dispatch.
crabbox inspect --provider luxor --network public --id "$lease" --json
crabbox run --provider luxor --network public --tailscale=false \
  --id "$lease" --keep=true --no-sync --script-stdin <<'SH'
printf 'worker-ready\n'
SH
crabbox heartbeat --provider luxor --id "$lease" --idle-timeout 10m --json
crabbox stop --provider luxor --id "$lease"
```

Crabbox saves a durable create attempt before it calls Luxor. A retry verifies
that attempt against the exact session and reuses the session; it does not
allocate another sandbox when a create reply or readiness check is lost.
Changed allocation settings, conflicting ownership, and multiple matching
sessions fail closed. An empty inventory after an attempted create is not
proof that creation failed: retain the claim and retry inspection or stop when
the provider can confirm the session.

Keep the controller's Crabbox state directory on persistent storage. Do not
delete claims to force a retry, move the operation to another state directory,
or switch the authenticated Luxor workspace during an operation. A successful
stop keeps a terminal receipt for a fixed ID. Repeated stop is safe, but that
ID cannot allocate another session; use a new ID for the next operation.

For Linux worker clients, omit `class` and use Luxor-specific sizing in Crabbox
config. Disable native warm-image/checkpoint reuse (for clients with a
`warmImage` setting, use `false`). Desktop, browser, and native checkpoint
features are not part of this integration. `inspect --json` checks SSH
readiness without resuming a paused sandbox.

`--keep=true` selects a sticky Luxor session with no maximum duration, so the
controller must call `stop` when it is done. Heartbeat refreshes the local
Crabbox lease record; it does not add a provider-side expiry to the session.

## Auth

Install the Luxor CLI (`curl -fsSL https://luxor.ai/install.sh | sh` or
`npm i -g @luxorai/cli`) and authenticate with its browser flow:

```sh
luxor login
```

Crabbox reuses the Luxor CLI's normal config and auth state. For host-authority
discovery, it reads `config.yaml` (or the basename selected by
`LUXOR_CONFIG_FILE`) from `~/.config/luxor`, or from `~/.config/tenki` until
the CLI has migrated that directory. It applies the CLI's environment overrides
in the CLI's order: `LUXOR_AUTH_TOKEN`, `LUXOR_API_KEY`, `TENKI_AUTH_TOKEN`,
then `TENKI_API_KEY` for the key, and `LUXOR_API_ENDPOINT` before
`TENKI_API_ENDPOINT` for the endpoint, which defaults to
`https://api.luxor.ai`. Blank values are ignored, as is a `LUXOR_API_KEY`
without an `lx_` or `tk_` prefix. The API endpoint must use HTTPS; Crabbox never
follows authority requests to another origin. `LUXOR_API_URL`, `TENKI_API_URL`,
and `XDG_CONFIG_HOME` do not change the native CLI's credential context.

These rules follow the version that the CLI reports for `--version`, not its
name. Crabbox stops if it needs credentials and cannot recognize the version. For CLIs
before 2.10, Crabbox reads only `~/.config/tenki` and `TENKI_*`, with
`https://api.tenki.cloud` as the default endpoint. CLIs 2.10 through 2.12 read
`LUXORAI_*` in place of `LUXOR_*`.

`TENKI_*` variables, `tk_` keys, and `api.tenki.cloud` stop working after
December 31, 2026. Move to `LUXOR_*`, `lx_` keys, and `api.luxor.ai`,
including any `api_endpoint` the CLI persisted in its config. Leases created with
`tenki.endpoint` set to either production URL stay valid when you change it to
the other.

The current Luxor CLI selects the workspace from the authenticated
API key; it does not accept separate sandbox `--workspace` or `--project`
selectors. Run `luxor login` again when you need a different workspace. Do not
pass Luxor auth tokens as command-line arguments.

## Config

```yaml
provider: luxor
target: linux
tenki:
  cliPath: luxor
  endpoint: https://api.example.test
  gateway: wss://sandbox-gateway.example.test
  image: ubuntu:tenki
  workRoot: /home/tenki/crabbox
  cpus: 4
  memoryMB: 8192
  diskGB: 40
```

Provider flags:

```text
--tenki-cli
--tenki-endpoint
--tenki-gateway
--tenki-workspace
--tenki-project
--tenki-image
--tenki-snapshot
--tenki-work-root
--tenki-cpus
--tenki-memory-mb
--tenki-disk-gb
```

Environment overrides:

```text
CRABBOX_TENKI_CLI / TENKI_CLI
CRABBOX_TENKI_ENDPOINT / TENKI_ENDPOINT
CRABBOX_TENKI_GATEWAY / TENKI_GATEWAY
CRABBOX_TENKI_WORKSPACE
CRABBOX_TENKI_PROJECT
CRABBOX_TENKI_IMAGE
CRABBOX_TENKI_SNAPSHOT
CRABBOX_TENKI_WORK_ROOT
CRABBOX_TENKI_CPUS
CRABBOX_TENKI_MEMORY_MB
CRABBOX_TENKI_DISK_GB
```

`crabbox config show --provider luxor` reports the configured CLI and endpoint.

`tenki.image` and `tenki.snapshot` are mutually exclusive.

Workspace and project settings are retained only to match claims created by
older Crabbox versions. Current Luxor authentication selects the workspace from
the API key, and Crabbox rejects these settings for new leases. Keep them only
while stopping an older scoped lease, then remove them and run `luxor login` for
the intended workspace.

## Sizing

Set sandbox size per run with Luxor-specific flags:

```sh
crabbox run \
  --provider luxor \
  --tenki-cpus 4 \
  --tenki-memory-mb 8192 \
  --tenki-disk-gb 40 \
  -- pnpm test
```

For reusable leases, pass the same flags to `warmup`:

```sh
crabbox warmup \
  --provider luxor \
  --slug big-tenki-box \
  --tenki-cpus 8 \
  --tenki-memory-mb 16384 \
  --tenki-disk-gb 80
```

These map to Luxor create flags as `--cpu`, `--memory-mb`, and
`--disk-size-gb`.

## Lifecycle

1. Run `luxor sandbox create` with Crabbox metadata and tags.
2. Run `luxor sandbox ssh-command --output json --session <session-id>` to let
   the Luxor CLI resolve `~/.config/tenki/ssh/id_ed25519` and mint the session
   cert under `~/.config/tenki/ssh-certs/<session-id>/`.
3. Return an SSH target using the CLI-reported `ProxyCommand <cli> sandbox
   ssh-proxy --session <session-id>` plus OpenSSH `CertificateFile=<cert-path>`.
4. Let core Crabbox perform rsync, command execution, `ssh`, and artifacts.
5. On release, verify the exact local claim, session ID, and fresh
   provider-side lease metadata, then run `luxor sandbox terminate <session-id>`
   under the claim lock. Only after the same session reports `TERMINATING` or
   `TERMINATED` does Crabbox remove an ordinary claim or replace a fixed-ID
   claim with a terminal receipt. A mismatched or missing session ID,
   lookup error, or cancellation preserves the claim for a safe retry; generic
   "not found" diagnostics are not proof of session deletion.

Session IDs and inventory metadata only discover sandboxes; they never
authorize termination. Explicit `--reclaim` can adopt a session through a normal
reuse command before stop. `stop --force` is unsupported because arbitrary
Luxor sessions cannot independently prove lost-claim ownership.

The provider does not expose Luxor's internal node-agent, mesh IPs, or guest IPs.
All SSH traffic goes through Luxor's supported cert-backed `ssh-proxy` path.
Server authentication uses the gateway certificate authority described above;
the SSH client certificate authenticates the client. All connections retain
host-key verification and use the Luxor-managed key and session certificate.

The cert-backed gateway selects the sandbox from the signed SSH certificate.
Changing the proxy's session URL alone does not grant access to another sandbox:
a certificate for session A still selects A. Crabbox obtains the certificate and
proxy command together for the requested session.
It checks the certificate's `tenki-session-id@tenki.cloud` extension against
the session UUID. The SSH parser already decodes the extension's string value;
no additional SSH decoding is needed. Refreshed certificates must also match
the native certificate's public key and pass signature and validity checks.

An issued SSH certificate is an access credential until it expires. Expired
certificates are rejected on new connections, but Crabbox does not guarantee
that revoking an API key immediately invalidates a cached SSH certificate or
closes an existing SSH connection. Do not treat an API-key authentication error
as proof that earlier SSH access has ended.

Native CLI certificates have been observed with signed validity windows of
10 minutes 30 seconds, including clock tolerance. API refresh can return a
different lifetime; a live refresh returned 12 hours 30 seconds. These are
server-controlled certificate lifetimes, not a maximum command duration.
Crabbox checks the signed expiry before each new SSH transport, including
workspace-owner renewal, collection, cleanup, and fixed-lease retries. Within
30 seconds of expiry it requests a new certificate for the same session and
native public key. Refresh is bounded to 30 seconds, serialized across local
processes, and cached per session beside the native certificate as
`<certificate_file>.crabbox.pub`. Atomic replacement leaves established SSH
connections and the Luxor-managed files untouched. The workspace API key must
remain available for refresh even when the CLI supplies its own host trust file.

If an expired credential cannot be refreshed, the error names Luxor SSH
credential expiry and the observed signed validity window. Workspace ownership
still fails closed when renewed access cannot be established. Crabbox does not
extend the gateway's certificate policy or restart the running command.

## Capabilities

- SSH: yes, through Luxor `ssh-proxy`.
- Crabbox sync: yes, normal SSH/rsync sync.
- Fixed lease IDs: yes, with durable local attempt recovery and single-use IDs.
- Desktop / browser / code: no.
- Native checkpoints / warm images: no.
- Actions hydration: yes, as a normal Linux SSH lease.
- Cleanup: no. Explicit `stop` terminates known Crabbox leases; paused sessions
  still require cleanup according to Luxor's retention policy.
- Coordinator (broker): no — always direct from the CLI.

## Lifetime

Current Luxor sandboxes do not auto-pause or stop on inactivity. Crabbox retains
idle-timeout and timing metadata for claim compatibility, but these values are
bookkeeping and do not enforce native idle expiry. A touch does not extend
Luxor's maximum duration.

Kept leases use Luxor's `--sticky` mode and have no maximum duration. In
particular, `warmup` defaults to `--keep=true`, so its TTL does not bound a sticky
sandbox. Use `--keep=false --ttl 15m` for a bounded test. For non-kept leases,
Crabbox passes TTL as `--max-duration`; reaching that limit pauses the sandbox,
not destroys it. Always finish with `crabbox stop --provider luxor <lease>`.

## Live Smoke

```sh
luxor login
go build -trimpath -o bin/crabbox ./cmd/crabbox

bin/crabbox warmup --provider luxor --keep=false --ttl 15m --timing-json
lease=<slug-or-cbx_id-from-warmup-output>

bin/crabbox status --provider luxor --id "$lease" --wait
bin/crabbox run --provider luxor --id "$lease" --no-sync -- echo crabbox-tenki-ok
bin/crabbox stop --provider luxor "$lease"
bin/crabbox list --provider luxor --json
```

The repository live-smoke harness also checks full inventory, claim cleanup,
and that a paused session stays paused while `status --wait` times out:

```sh
CRABBOX_LIVE=1 \
CRABBOX_LIVE_COORDINATOR=0 \
CRABBOX_LIVE_PROVIDERS=tenki \
scripts/live-smoke.sh
```

The smoke exits before any Crabbox `doctor`, `warmup`, `status`, `run`, `list`,
or `stop` call when `luxor status --json` does not report a logged-in CLI. With
an authenticated CLI, it creates one sandbox session, waits for status, runs one
no-sync command, pauses the Luxor session directly, verifies a Crabbox
`status --wait` timeout does not resume it, then stops the lease.

Expected results:

- `warmup` prints `provider=tenki`, the Crabbox lease ID, slug, and Luxor session
  ID.
- `status --wait` reports the session as ready.
- `run --no-sync` prints `crabbox-tenki-ok`.

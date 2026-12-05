# egress

`crabbox egress` gives a lease mediated outbound network: a lease-local browser
or app proxies its traffic out through the machine running the egress host
agent, rather than reaching the internet directly from the box.

```sh
crabbox egress run --id blue-lobster --allow api.ipify.org --no-sync --no-hydrate -- \
  curl --fail --proxy http://127.0.0.1:3128 https://api.ipify.org
crabbox egress start --id blue-lobster --profile slack
crabbox egress start --id blue-lobster --profile slack --daemon
crabbox desktop launch --id blue-lobster --browser --url https://slack.com/signin --egress slack
crabbox egress status --id blue-lobster
crabbox egress stop --id blue-lobster
```

## How it works

`egress run` and `egress start` set up the same transport:

1. Installs a short-lived egress client helper on the lease.
2. Starts a loopback HTTP proxy on the box (default `127.0.0.1:3128`).
3. Runs a local host bridge on the operator machine.

`run` then executes a command through [`crabbox run`](run.md) and cleans up the
bridge and remote helper on completion or cancellation. The app must opt into
the lease proxy, as `curl --proxy` does above. `start` keeps the bridge running
for manually managed sessions.

Both sides connect outbound to the coordinator using one-use tickets. The
coordinator pairs the two WebSockets and forwards multiplexed proxy frames; it
never opens internet connections itself. Only the host agent dials real
outbound TCP connections. Applications can open multiple proxy connections
concurrently, for example for parallel package downloads.

Automatic setup sends the client ticket through SSH stdin, keeping it
out of SSH, remote shell, and helper process arguments. A foreground helper
validates and closes the bounded SSH input, then hands it through a private
pipe to the detached client before returning. Invalid input fails without
starting a client or falling back to coordinator login. Manual
`host`/`client --ticket` behavior is unchanged.

The data path is:

```text
browser/app in lease
  -> lease 127.0.0.1:3128 (egress client)
  -> coordinator Durable Object (pairs the two sockets)
  -> local crabbox egress host process
  -> internet from the operator machine
```

`desktop launch --egress <profile>` wires the lease-local proxy into the
browser by appending:

```text
--proxy-server=http://127.0.0.1:3128
```

Override the proxy address with `--egress-proxy` if you changed `--listen`.

The [portal](../features/portal.md) lease detail page shows the active egress
session, host/client connection state, and copyable `egress status` /
`egress stop` commands. It does not expose tickets or raw proxy URLs.

## Subcommands

```text
run      Run a command with egress and clean up its session afterward
start    Install the lease client, then run the local host bridge
host     Run only the local egress host bridge
client   Run only the lease-side proxy bridge
status   Show coordinator bridge status
stop     Stop the local host daemon and the remote lease client
```

Use `run` for one job on an existing, exclusively owned Linux SSH lease, and
`start` for a long-lived browser or app session. Use `host` and `client` directly
for manual helper setup or debugging: run `host` on the operator machine and
`client` inside the lease.

```sh
crabbox egress host --id blue-lobster --profile slack
crabbox egress client --id blue-lobster --listen 127.0.0.1:3128
```

For daemonized sessions, ordinary [`stop`](stop.md) also makes a best-effort
cleanup pass before releasing an SSH lease. It stops local egress host daemon
pid state and SSH-kills the lease-side egress client when the target is still
reachable.

Each lease has one active egress session and client. `run` refuses an existing
connected bridge; `start` replaces it. Controllers need exclusive lease ownership.
`run` handles its own scoped cleanup. After a host or guest transport reset, the
host has up to 30 seconds from when it notices the loss to reconnect. The guest
waits without serving traffic until recovery or cleanup. Scoped Stop remains terminal.
The bridge does not replay in-flight requests or restart the command. For the guest
trust boundary, see [session lifecycle and cleanup](../features/egress.md#session-lifecycle-and-cleanup).

For manual cleanup, use the ID from the
early `egress session: lease=… session=…` output:

```sh
crabbox egress stop --id blue-lobster --session <session-id>
```

Scoped cleanup requires the current Linux helper and pidfd support. It leaves
host processes untouched and prevents late automatic startup of that session.
Without `--session`, stopping is lease-wide. See [session lifecycle and
cleanup](../features/egress.md#session-lifecycle-and-cleanup) for controller
responsibilities and failure handling.

## Profiles and allowlist

Every session needs a built-in profile, an explicit allowlist, or the explicit
`--allow-public-destinations` opt-in. Without one, `run`, `start`, and `host`
exit with `refusing to start an open proxy`.

```sh
crabbox egress start --id blue-lobster --profile slack
crabbox egress start --id blue-lobster --allow example.com,*.example.com
```

`--profile` and `--allow` combine; entries are lowercased and de-duplicated.
Built-in profiles:

- `slack`: `slack.com`, `*.slack.com`, `slack-edge.com`, `*.slack-edge.com`
- `discord`: `discord.com`, `*.discord.com`, `discordcdn.com`,
  `*.discordcdn.com`, `hcaptcha.com`, `*.hcaptcha.com`

`--allow-public-destinations` permits any hostname or public IP destination.
It bypasses only hostname selection: private, loopback, link-local, metadata,
and other reserved addresses remain blocked, including through an upstream
proxy. `egress status` reports `public-destinations=true` and `allow=*`.
`--allow '*'` remains rejected as an empty allowlist. Use this broader mode
only for a trusted setup command on a lease you own exclusively.

```sh
crabbox egress run --id blue-lobster --allow-public-destinations \
  --upstream-proxy-env CRABBOX_EGRESS_UPSTREAM_PROXY \
  --no-sync --no-hydrate --script-stdin -- setup < ./scripts/setup.sh
```

The script must set its application proxy to `http://127.0.0.1:3128`; upstream
credentials remain on the host.

A wildcard entry like `*.example.com` matches `example.com` and any of its
subdomains. A bare entry like `example.com` matches only that exact host.

## Flags

Common to all subcommands:

```text
--id <lease-id-or-slug>          target lease (required explicitly for run)
--provider hetzner|aws           coordinator-backed provider (default from config)
```

`start`, `host`, `client`, and `status` also accept `--coordinator <url>`.
`run` uses the configured coordinator so its bridge and workload target the
same lease. Other subcommands also accept the lease as their first positional
argument.

`run` and `start`:

```text
--profile <name>                 built-in allowlist profile
--allow <host,patterns>          comma-separated allowed host patterns
--allow-public-destinations     permit any public destination (explicit opt-in)
--upstream-proxy-env <ENV_NAME>  local env containing an HTTP/HTTPS upstream proxy URL
--listen 127.0.0.1:<port>        lease-local proxy listen address (default 127.0.0.1:3128)
--target linux                   lease target (linux only; see Limitations)
--network auto|tailscale|public  how the CLI reaches the lease over SSH
```

`run` adds these flags:

```text
--claim-env NAME=HTTPS_URL      claim a bearer into the workload environment through the job bridge
--script-stdin                  upload and run a script from stdin; pass script arguments after --
--no-sync                       skip local file transfer
--no-hydrate                    skip configured Actions hydration
```

Pass a command after `--`, or use `--script-stdin`. Scripts are read completely
before changing transport state. Sync and configured hydration retain normal
[`run`](run.md) defaults unless skipped explicitly. `run` stays in the foreground
and does not accept `--daemon`; `start --daemon` backgrounds the host bridge.

`host` and `client` also accept `--ticket <ticket>` and `--session <id>` for
driving a pre-created bridge by hand; `host` takes `--profile`/`--allow`/`--allow-public-destinations`, and
`client` takes `--listen`. `host` also accepts `--upstream-proxy-env`.

`stop` accepts `--session <id>` to stop only the matching lease-side client,
without stopping a local host daemon.

The listen address must be loopback-only (`127.0.0.1`, `::1`, or `localhost`);
any other host is rejected.

## Claim a workload credential

On an exclusively owned Linux lease, pass a **nonsecret** HTTPS locator and the
name of the environment variable the workload reads. The locator is visible in
command arguments and run history: do not put a credential in it.

```sh
crabbox egress run --id blue-lobster --allow api.example.com \
  --claim-env JOB_TOKEN=https://api.example.com/jobs/42/claim -- ./test-client
```

The verified guest helper sends one empty HTTPS POST through the configured
loopback `--listen` proxy. It verifies TLS using the system roots or the CA
bundle selected by `SSL_CERT_FILE`. It does not use ambient proxy settings,
send HTTP credentials, retry directly, or follow redirects. The endpoint must
return HTTP 200 and a raw RFC 6750 bearer token (no newline, at most 8 KiB)
within 15 seconds. HTTP/1 responses need a Content-Length or complete chunked
framing; a connection close alone cannot prove the token is complete.
Only then does the helper replace itself with the requested program, setting
the variable in that process's environment. The controller does not forward
its own value of that variable, including through SSH's environment forwarding.
Reserved run metadata names cannot be claim targets. No guest HTTP client such
as `curl` is required. The workload and its descendants must protect the value.

Use `--claim-env … --script-stdin -- ./test-client` when a trusted script
needs to stage a public CA or set application proxy variables first. End the
setup with `"$@"` (or `exec "$@"`): the script receives the installed helper
and workload as its positional arguments, **not** the bearer. With or without
a script, pass a program and literal arguments; use `sh -c` explicitly for a
shell pipeline. For claims, `localhost` denotes IPv4 loopback; use `[::1]` for
IPv6. A missing or incompatible helper, invalid CA, or failed claim does not
launch the workload. Use a controller and matching runtime pack that both
support this feature. The host and issuer still own destination policy,
claimant authorization, single-use enforcement, expiry, and revocation.

## Upstream proxy

To chain destination traffic through an HTTP or HTTPS CONNECT proxy, have
your proxy or credential manager populate a local environment variable:

```sh
crabbox egress run --id blue-lobster --allow api.example.com \
  --upstream-proxy-env CRABBOX_EGRESS_UPSTREAM_PROXY --no-sync --no-hydrate -- \
  curl --fail --proxy http://127.0.0.1:3128 https://api.example.com/health
```

Only the variable name enters arguments; upstream credentials stay on the
host. Selection is explicit and failures never fall back to direct egress.
An empty name, empty variable, or invalid URL is an error; omit the option for
direct egress. The destination allowlist and public-address preflight still
apply. See [upstream proxy setup](../features/egress.md#upstream-proxies) for
authentication, TLS trust, DNS ownership, and grant lifetimes.

## Helper provisioning

Automatic setup uses the matching release's `crabbox-runtime` pack, discovered
beside the real installed CLI executable (including Homebrew symlinks). It
verifies the pack's SHA-256 binding to the exact running CLI, selects the Linux
`amd64` or `arm64` helper using the lease's architecture, verifies its digest and
executable metadata, and verifies the uploaded bytes and egress handshake before
starting it. No caller repository, local Go toolchain, or runtime download is
required. Missing, mismatched, or incomplete packs fail with a reinstall step;
they never fall back to compiling the caller's project.

A CLI-only `go install` or development build must use a controller-bound local
pack prepared with `--egress` and selected by `CRABBOX_RUNTIME_ARTIFACTS`. See
[development helper packs](../features/egress.md#development-helper-packs).
Rebuild the manifest after changing or signing either executable.

## Requirements and limitations

- A configured coordinator login is required. Run
  [`crabbox login --url <broker-url>`](login.md) first.
- `egress run` and `egress start` support coordinator-backed Linux SSH leases
  only; they refuse non-Linux targets because no remote helper install/start
  commands exist for them yet.
- The shipped path is per-app/per-process egress (the browser/app proxy), not
  full VM routing.
- Automatic setup does not install Cloudflare Access service-token credentials
  on the remote lease. Configure a public coordinator route for `run`, use
  `start --coordinator` with that route, or set up the low-level client manually
  with an explicit credential plan.
- Bridge frames are JSON with base64-encoded payloads (max 2 MiB per message).
  That is fine for browser QA; throughput-sensitive workloads are not the
  target use case.

## Troubleshooting

`egress start requires --profile, --allow, or --allow-public-destinations; refusing to start an open proxy`

Pick a profile or pass an explicit `--allow` allowlist. For a trusted setup
command that needs arbitrary public endpoints, opt into
`--allow-public-destinations`.

`remote egress client did not listen on 127.0.0.1:3128`

The remote helper failed to come up. Inspect its log on the box:

```sh
crabbox connect --id blue-lobster
cat /tmp/crabbox-egress-client.log
```

`desktop launch --egress currently requires --browser`

The automatic `--proxy-server` flag is only wired for browser launches. For a
custom app, pass the app's own proxy flag pointing at the lease-local proxy
address printed by `egress start`.

`egress run` sends transport setup messages to stderr and preserves workload
output and exit status. Bridge or remote helper cleanup failures also fail the command.
Cancellation allows up to 60 seconds for remote helper cleanup; wrappers should
allow at least 75 seconds after SIGTERM before forcing termination. See
[job lifecycle](../features/egress.md#session-lifecycle-and-cleanup).

For upstream connection, authentication, TLS, or scoped cleanup errors, see
[egress troubleshooting](../features/egress.md#troubleshooting).

Per-command forwarded environment files (`.crabbox/env-<nonce>/values.sh` on
POSIX, `values.ps1` on native Windows) are removed on completion, failure, and
cancellation. Cleanup has a cancellation-independent 15-second budget. If it
fails or times out, one verification probe gets its own 10-second budget.
Confirmed absence of the file and directory is silent success; a remaining
directory alone produces a warning naming it and preserves a successful exit.
Only a file that is still present or whose removal cannot be confirmed turns
an otherwise successful run into exit 7. The diagnostic distinguishes those
states and identifies the file to remove before host reuse. A workload failure
keeps its own status, error kind, and exit code as primary. Cleanup diagnostics
never include remote output or environment values. Lost workspace ownership
blocks cleanup and verification; clean up with verified ownership before reuse,
or release the lease.

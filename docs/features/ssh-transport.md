# SSH lease transport

Read this when you are:

- copying files to or from an SSH-backed lease;
- forwarding a remote loopback service to the operator machine;
- reviewing how resolved SSH credentials stay inside Crabbox.

Crabbox providers return a provider-neutral `SSHTarget`. Network resolution then
selects the public, tailnet, or provider ProxyCommand route. File copy and local
forwarding consume that resolved target instead of rebuilding provider-specific
SSH rules.

## File copy

Workspace rsync uses the [sync compression policy](sync.md#rsync-compression).
Explicit file-copy transfers keep their existing compression defaults.
Empty POSIX workspaces can use a streamed tar channel under the same workspace
owner. The SSH child and archive producer finish before temporary transport
configuration is removed; cancellation joins both. See [sync](sync.md#sync-flow)
for eligibility and the receiver's emptiness recheck.

`crabbox cp` preserves provider-native copy when available. If the backend has
no native copy capability but does expose a managed SSH lease, Crabbox maps the
single `SANDBOX:PATH` operand to the remote side and transfers over the resolved
transport. Both upload and download preserve the existing cp syntax. `-L`
follows host-side symlinks during upload.

Ordinary managed POSIX leases let the private copy session reuse the lease's
workload SSH master. Its socket is scoped to the lease, endpoint, credentials,
and host trust, and local lease cleanup closes it. Provider-configured routes,
secret-based authentication, native Windows/WSL2, authoritative known-host files,
and exported forwards retain their existing connection policy.

Crabbox prefers local rsync 3.4.3 or newer and rejects older clients for data
transfer because known sender and receiver vulnerabilities cross the lease
trust boundary. From POSIX operator hosts to native Linux or macOS leases, when local
rsync is missing or older—including stock macOS OpenRsync—Crabbox creates or validates a checksummed tar+gzip stream in Go and
carries it over the same private SSH session. The remote uses standard POSIX
archive and filesystem tools only as the archive endpoint; Crabbox does not
fall back to rsync, scp, or another copy protocol.

Archive entries are confined to one root with bounded entry and byte counts.
Downloads reject links, special files, duplicate paths, and invalid checksums
before replacing the destination. Archive uploads reject symlinks unless `-L`
follows them. Archive transfers stage the complete
operand and replace its selected destination only after validation. An
interruption before publication keeps the prior contents at the target or in a
durable backup that the next copy restores. After publication, the new target
remains and the next copy finishes backup cleanup. Target-named sidecars recover either state
after a process or host crash. Unlike rsync's incremental merge,
a successful archive transfer replaces that selected subtree and does not
preserve unrelated entries already inside it.

Downloads accept regular files and directories, not lease-provided symlinks or
special files. Ownership and group metadata are discarded, and newly created
host files and directories use normalized `0644`/`0755` modes subject to the
host umask rather than lease-provided permission bits.

POSIX and WSL2 SSH targets use this path. Native Windows sync is archive-based,
not rsync-based, so native Windows currently needs a provider-native copy
backend. WSL2 copies probe the remote rsync for secluded-argument support and
use that protocol mode so paths never cross the Windows login shell parser.

## Local forwarding

`crabbox tunnel --id <lease> [--local-port <port>] <remote-port>` creates:

```text
127.0.0.1:<local-port> -> lease 127.0.0.1:<remote-port>
```

Both endpoints are intentionally loopback-only. Automatic local ports are
reserved against concurrent Crabbox selection before SSH starts. Readiness
requires listener ownership by the tracked SSH process tree plus a successful
TCP connection; only then does stdout receive the local HTTP URL.

The forward remains attached to the command. Context or terminal cancellation
hard-stops and reaps the isolated process group on Unix or Job Object on
Windows, including provider proxy descendants.

## Credential boundary

For file copy and `crabbox tunnel`, Crabbox writes a private temporary OpenSSH config
containing the resolved user, host, port, key/certificate paths, host-key
policy, and ProxyCommand. The Crabbox-launched subprocess receives only `-F
<private-path>` and a fixed non-secret alias. Token usernames therefore do not
enter that argv or environment. For targets whose routing lives in the user's
OpenSSH config, Crabbox preserves its resolved identity and certificate files
and identity agent along with `HostName`, `ProxyJump`, and `ProxyCommand`. Interactive directives
such as extra forwards, TTY requests, and remote commands are not inherited.
OpenSSH executes the provider-resolved ProxyCommand under the provider's
existing transport contract. The config directory is mode `0700`, the file is
mode `0600`, and cleanup runs after the child exits. Windows applies a protected
current-user DACL instead of relying on POSIX mode bits. When a Windows client
uses WSL rsync, Crabbox stages the private config and identity in a
mode-restricted WSL directory and removes that directory after the copy.
Config-backed Windows aliases instead use native rsync and OpenSSH so
`%USERPROFILE%\.ssh\config` routing can be resolved safely.

VNC/WebVNC tunnel children and pond member forwards use this private session
when the resolved target marks its SSH username as secret (`AuthSecret`).
Ordinary, non-secret tunnel invocations retain their established arguments.
Printed VNC/WebVNC tunnel commands redact secret usernames and provider proxy
commands; those placeholders are not runnable credentials. Managed secret
targets reject proxy commands containing or expanding the secret username and
disable ambient identities, certificates, and agents unless the target
explicitly supplies identity/certificate files. Config-backed routes preserve
the operator's explicit authentication and routing contract. Their
`ProxyCommand`, `Match exec`, or `ProxyJump` directives may independently expand
tokens into descendant arguments; private root arguments do not guarantee
secrecy inside those external helpers.

Attached VNC/WebVNC and pond sessions retain the private config until SSH is
reaped and owned process-tree teardown completes. Pond forwards keep one
connection per member and preserve the ten-second connect timeout and three
connection attempts. Its Unix anchor receives the same filtered and overridden
child environment as SSH.

Detached native VNC and secret-backed `pond connect --export` instead retain
all private configs, including generated jump configs, until every requested
IPv4 `127.0.0.1` listener belongs to its exact tracked SSH root PID. Roots use
`ControlMaster=no`, `ControlPath=none`, `ControlPersist=no`, and
`ForkAfterAuthentication=no`. OpenSSH establishes these listeners after
authentication, so this barrier permits deleting the configs before returning
success while forwarding continues over the established connections. A
descendant's listener, a reachable port, or an elapsed grace period is not
sufficient. Startup remains bounded and cancellable; failures stop and reap
started children. Cleanup failures are reported rather than successful
detachment, and failed tree teardown retains configs. Pond publishes its
existing daemon state only after this barrier and config cleanup, with a safe
`-F` path and alias in the recorded command. Windows pond export remains
unsupported; platforms without listener ownership checks fail closed.

An abrupt parent death before the barrier can leave a temporary config
directory; there is no new crash-recovery daemon. This protection covers the
tunnel spawn owners, not all SSH-based CLI commands: command-based readiness,
password retrieval, remote setup/cleanup, and sync need their own transport
boundary. Native VNC handoff stdout still intentionally contains the viewer
credentials documented by that command.

## Managed command startup

Coordinator-backed runs carry the confirmed lease expiry in the ordinary
command payload. The remote handoff checks it after workdir, environment and
login-shell setup, immediately before invoking user code, so slow SSH sign-in
or staged setup cannot use an already-ended grant. POSIX
targets conservatively use whole seconds; a command may be refused during the
last fractional second. Native Windows uses UTC milliseconds. This assumes
the coordinator and guest clocks agree. The check does not limit the lifetime
of a command that has already started.

## Linux command lifetime

With a complete release installation, ordinary Linux foreground commands use
the verified native runtime shipped beside the CLI. Keep the `crabbox-runtime`
directory with its matching controller; a CLI-only installation does not provide
this native command path. Command input remains finite, while a separate watched
connection lifetime prevents an already-disconnected invocation from starting
its workload. Output and command exit status keep their existing meanings.

Cancellation preserves the normal TERM grace, then joins owned process-group
cleanup. Crabbox requires a completion record for that exact invocation and
explicit retirement before reporting cleanup confirmed. Local SSH exit or an
absent remote stage is not sufficient: a delayed accepted wrapper can still be
pending. Unconfirmed retirement is reported with its retained stage locator; the
runtime is preserved and the dispatched command is not automatically replayed.
Once a provider confirms destructive lease release, retained stages on that guest
no longer fail a successful run. Pending teardown and independent release or local
cleanup failures still report errors.
Owner metadata and intentionally detached helpers retain their existing owners.

Linux keeps one cached supervisor artifact per remote user in a private
`$HOME/.crabbox-runtime-cache` directory on persistent storage. Later invocations pin the cached
inode, check its ownership and SHA-256 against the local manifest, and complete
the identity handshake before executing workloads. Cache hits skip compression,
upload, and full readback. Missing, partial, or mismatched artifacts are reinstalled;
an unsafe cache directory fails closed. Each invocation has its own private
hard-link pin, so replacing the cached version cannot change an active run's
cleanup executable. Successful finalization removes that pin, while the single
cache slot remains until replacement or host/lease teardown. Retained and shared
hosts therefore keep at most one cached artifact, plus pins for active or
unconfirmed invocations. Hosts without a SHA-256 utility retain verified upload
and readback on each invocation.

Managed Linux boot scripts start bounded read-ahead of an existing cached helper
in a transient service under its owning UID and GID. It reads at most 64 MiB for
20 seconds, runs alongside boot, and never executes the artifact. Missing, unsafe,
or root-owned cache entries are skipped. Admission still checks the digest and
identity; read-ahead grants no execution authority. Existing images need the new
boot script before they gain this optimization.

Reusable Linux runs keep one framed helper conversation open after readiness.
A matching cached helper is pinned and digest-verified before that channel starts
its identity handshake. Owner acquisition and the Actions marker, watched commands,
nonce-bound settlement and terminal telemetry, and acknowledged owner release with
pin removal use the same conversation. The helper frames stdout and stderr separately
from control results, so workload bytes cannot forge acknowledgements. A cache miss
uses verified installation before opening the conversation.

Owner renewals retain an independent transport. Controller cancellation or exit
closes the conversation writer and reaches the watched supervisor through a surviving
SSH master. Failed requests are never replayed; nonce-bound recovery and fenced owner
cleanup can use independent SSH after stream loss. Unconfirmed retirement or release
retains the executable and stage locator. Coordinator admission and signed terminal
history confirmation remain acknowledged before exit. Existing WSL2 and CLI-only
installations retain their transport behavior.

Successful readiness checks are reused within one invocation for the same lease
and transport identity. Readiness is checked
again when the workspace owner changes; a new route or lease requires its own
preparation. Metadata and workloads can use normal SSH multiplexing. Only the controller
holds that channel's pipe writer, so its exit still delivers EOF through a
surviving SSH master. On cancellation, the controller closes the writer before
waiting for SSH to exit, so the remote supervisor can observe EOF without
waiting for the master to notice the mux client is gone. An unresponsive SSH
client is still killed after the existing wait bound. Completion observation
and retirement share one metadata round trip; both must succeed before cleanup
is reported as confirmed. WSL2 retains its existing transport behavior.

For a local Darwin arm64 controller with both Linux supervisor companions, run
these commands from the source checkout. They do not contact a lease:

```sh
out="$PWD/bin/local-darwin-arm64"
mkdir -p "$out/crabbox-runtime"
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o "$out/crabbox" ./cmd/crabbox
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$out/crabbox-runtime/linux-$arch" ./cmd/crabbox-runtime
done
go run ./scripts/runtime-artifacts prepare --directory "$out/crabbox-runtime" --controller "$out/crabbox" > "$out/crabbox-runtime/manifest.json"
go run ./scripts/runtime-artifacts verify --directory "$out/crabbox-runtime" --controller "$out/crabbox"
```

Run `"$out/crabbox"` and keep its companion directory beside it. Regenerate the
manifest after rebuilding either the controller or a companion. This minimal
pack supplies the Linux supervisor; optional filesystem and egress capability
packs have additional requirements in
[`scripts/runtime-artifacts/README.md`](../../scripts/runtime-artifacts/README.md).

## Native Windows command input

Native Windows SSH carries workspace-owner requests, witness scripts, and
command input as exact byte frames. The receiver uses asynchronous I/O on the
inherited Win32-OpenSSH pipe, so pending writes can complete before SSH closes
stdin. It consumes only the declared frame and rejects premature EOF; it does
not wait for EOF to finish a complete frame or close the borrowed stdin handle.

All native Windows runs, including fresh exclusive one-shot leases, use the
workspace witness to stage command input. User commands that receive it through
PowerShell's `Start-Process -RedirectStandardInput` retain their separate
redirected-file stream behavior. No SSH service setting or client timeout change is required.

## Workspace-owner setup failures

On ordinary managed POSIX leases, workspace-owner acquire, inspect, renew, and
release requests share a lease-owned control-only SSH connection across CLI
invocations. This connection stays independent of workload and file-transfer
connections, expires after ten idle minutes, and closes during local lease
cleanup. Endpoint, credential, or host-trust changes select a different socket.

Direct routes without canonical per-lease credentials retain a private
foreground connection for that owner. It uses `ControlPersist=no`; acquisition
failure and owner release terminate and join the owned process tree before
removing its temporary configuration and socket. Cancellation still allows
ownership cleanup before that connection closes.
If an SSH wrapper exits before keeping the master alive, startup joins and cleans
it before falling back to direct owner-control connections with multiplexing
disabled. Cancellation and cleanup failures still stop acquisition.
Owner scripts travel as complete, length-checked stdin frames so long scripts
do not exceed the macOS OpenSSH multiplexing message limit. Windows/WSL2,
proxy/config-backed routes, provider-owned authoritative known-host files, and
explicitly disabled multiplexing retain separate connections.

### Supervised parents

A parent that waits for every descendant of a Crabbox invocation, for example
through a Linux child subreaper, would otherwise inherit the lease-owned
workload and owner-control masters that OpenSSH places in the background. Such a
parent can start `crabbox __ssh-transport-owner` outside the process tree it
waits for, before the supervised CLI:

- Start the owner as the same user, in the same working directory and with
  the same environment as the CLI, and not beneath any subreaper whose
  descendants are waited for. Its masters reparent to the nearest subreaper
  above it.
- Keep the owner's stdin open as a pipe. The owner prints one line on stdout,
  the absolute path of its private socket, once it accepts requests. It exits
  after stdin reaches end-of-file or on interruption, removing that socket.
- Run the supervised CLI with `CRABBOX_SSH_TRANSPORT_OWNER` set to that path.
- Older releases reject the command before printing a path.

With the variable set, the CLI never starts a persistent master itself. Before
each new lease connection it asks the owner to create or recreate the master
on the usual socket, then joins it. For leases, the owner accepts only the
lease's own key and trust files inside that lease directory. For a static host,
it applies the CLI's configuration and static-host admission once at startup,
including any provider and static flags passed to the owner command itself,
and accepts only that host with the same credentials. The owner logs refusals on its stderr. Masters it starts
keep their usual idle expiry and cleanup after it exits. If the owner cannot
create a master, that command uses its own connection; if the owner socket is
unreachable, the command fails.

Linux, macOS, and native Windows readiness checks execute the ready command
without a separate successful-login probe. A failed direct readiness check
still probes transport to distinguish authentication from toolchain startup.
Proxy routes try the ready command on each candidate port and select a port
only after it succeeds.

On reused POSIX and WSL2 leases, SSH readiness commands also run under the
remote workspace owner. A successful SSH login or bootstrap readiness command
does not prove that the host permits child observation and witness registration.
If that setup fails, Crabbox stops with `remote workspace owner setup failed`
and the setup stage, rather than retrying it as `ssh-auth` or a TCP-port failure.
Check the remote process-observation permissions, lock tools, and owner state;
do not disable ownership checks or relax host-key verification.

Setup diagnostics contain a bounded stage identifier, without owner tokens,
paths, or process command lines. A per-command marker separates them from
workload stderr, and classification ends before workload execution. A workload
that returns exit code 74 therefore remains a workload failure.

For WSL2, the marker travels inside the verified private staged envelope and
is filtered only when its command executes. Upload, route probes, and cleanup
do not classify witness diagnostics. Readiness still checks the WSL runtime
and SFTP first; when a workspace owner is active, its readiness command then
passes the same staged witness setup. A setup failure stops readiness without
port fallback or replay. Workload output after handoff, including marker-like
stderr, retains its ordinary meaning.

## Related

- [`cp`](../commands/cp.md)
- [`tunnel`](../commands/tunnel.md)
- [Sync](sync.md)
- [Network and reachability](network.md)
- [SSH keys](ssh-keys.md)

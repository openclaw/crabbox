# ssh

`crabbox ssh` resolves a lease and prints a ready-to-run `ssh` command for it.
It does not open an interactive session; resolution can make bounded SSH
readiness probes. It prints the command so you can copy it, pipe it, or wrap it
in your own tooling.

Use [`crabbox connect`](connect.md) when you want Crabbox to open the
interactive SSH session directly.

```sh
crabbox ssh --id swift-crab
crabbox ssh --id swift-crab --network tailscale
crabbox ssh --provider ssh --target macos --static-host mac-studio.local
```

The first positional argument is treated as the lease id or slug, so
`crabbox ssh swift-crab` is equivalent to `crabbox ssh --id swift-crab`.

## What it prints

The printed command includes the per-lease private key (`-i <key>`) when Crabbox
generated one, the resolved host, user, and port, and the connection options
Crabbox uses internally (`BatchMode`, `StrictHostKeyChecking=accept-new`, a
per-lease `known_hosts` file, and connection keepalives). For most providers
that is a plain `ssh -i … user@host -p <port>` line you can run as-is.

`crabbox ssh` validates the local repo claim, then attempts a best-effort lease
refresh to signal intended manual use. The refresh has a 20-second budget;
failure warns and printing continues without guaranteeing renewed expiry.
Cancellation by the caller stops the command without printing a successful
result. Pass `--reclaim` when you are intentionally taking over a lease that is
claimed by another repo checkout.

For Islo leases, this refresh preserves the acquisition-time sandbox binding and
creator attribution. Printing an SSH command during a non-kept run does not
transfer cleanup ownership; the run still releases its own sandbox. Later stop
operations still compare creator attribution with the original claim.

For coordinator-managed leases, the local claim records the idle timeout
reported by the coordinator. Printing an SSH command preserves that policy;
it does not replace it with the local configuration's default.

Before rebinding resolved access to a stored lease, Crabbox rejects conflicting
known provider identities, including immutable generation IDs and numeric resource
IDs. Missing identity fields remain unknown for compatibility with older claims;
they do not establish ownership. When discarding a resolver-created alias,
Crabbox removes its stored key only after validating and removing its unchanged
claim. A key directory without an accompanying claim is retained.

## SSH key-exchange policy

`--ssh-kex-policy` is an explicit login policy. Omitting it or selecting
`provider-default` preserves the provider's existing negotiation and host-trust
behavior. `hybrid-required` permits only `mlkem768x25519-sha256`;
`classical-only` permits only `curve25519-sha256`. Neither choice changes the
selected resource provider or authentication key.

Explicit policies currently support direct static `provider=ssh` Linux targets
in normal mode, without power hooks, SSH config routing, proxy commands, or
jump hosts. The existing selected `known_hosts` file must be a regular local
file not writable by group or others. Crabbox uses strict host-key checking and
will not add, replace, or discover a trusted host key. Verify the host through
your existing trusted process before using the policy.

Crabbox checks the selected OpenSSH executable's local KEX capabilities, binds
that executable to the request, disables ambient SSH routing and connection
multiplexing, and verifies the selected endpoint before returning. The printed
command includes the exact executable and KEX option. An unsupported client,
provider, peer, authentication identity, or host key fails the invocation.
There is no automatic hybrid-to-classical retry. After investigating a failure,
you can deliberately start a new `classical-only` invocation against the same
lease and trust store. This option addresses key exchange; it does not migrate
SSH authentication or host-signing keys.

```sh
crabbox ssh --provider ssh --target linux --static-host builder.example.com --ssh-kex-policy hybrid-required
```

## Network selection

The `--network` flag controls which path to the box the command targets:

- `auto` (default) prefers the tailnet host when the lease carries Tailscale
  metadata and this client can reach it, otherwise falls back to the public
  provider host.
- `tailscale` requires the tailnet path and fails if it is unavailable.
- `public` always uses the provider's public host.

## Provider-specific behavior

`crabbox ssh` works for any provider that exposes an SSH-reachable box. A few
providers resolve access lazily or wrap the connection:

- **`provider=ssh`** (aliases `static`, `static-ssh`) resolves the configured
  static target from `--static-host`/`--static-user`/`--static-port` (or the
  matching config keys / `CRABBOX_STATIC_HOST`) instead of a leased machine.
- **Token-based providers** (for example `daytona`) authenticate with a
  short-lived SSH token embedded in the command. Crabbox redacts that secret by
  default and prints a warning; pass `--show-secret` only when you need a
  pasteable command in a trusted terminal.
- **Proxy-based providers** (for example `sprites`) print an `ssh` command with
  a provider `ProxyCommand` rather than a direct host connection.
- **`provider=xcp-ng`** resolves the VM IPv4 address from XCP-ng guest metrics
  during provisioning, then prints the normal per-lease SSH command for the
  cloud-init user.
- **`provider=coder`** prints a proxy-backed SSH command that uses
  `coder ssh --stdio --wait <mode> <workspace>`. Coder owns authentication and
  tunneling; Crabbox does not print or pass Coder tokens on argv.
- **Provider-routed direct providers** accept the same provider-specific routing
  flags here as `status` and `stop`; for example `--kubevirt-context` or
  `--external-routing-file` can select the exact lease backend when config
  defaults are not enough.

## Flags

```text
--id <lease-id-or-slug>     Lease to resolve (also accepted as the first argument).
--provider <name>           Provider to resolve against (default from config).
--target linux|macos|windows
--windows-mode normal|wsl2
--static-host <host>        Static target host (provider=ssh).
--static-user <user>        Static target user (provider=ssh).
--static-port <port>        Static target SSH port (provider=ssh).
--static-work-root <path>   Static target work root (provider=ssh).
--local-container-runtime <path-or-name>
                              Local container CLI override (provider=local-container).
--network auto|tailscale|public
--ssh-kex-policy provider-default|hybrid-required|classical-only
--reclaim                   Claim this lease for the current repo before touching it.
--show-secret               Print secret auth material for token-based SSH providers.
```

`--provider` accepts any provider that supports SSH access; run
[`crabbox providers`](providers.md) to see the available set and their
capabilities.

## See also

- [`crabbox warmup`](warmup.md) — lease a box and wait until it is ready.
- [`crabbox connect`](connect.md) — open an interactive SSH session directly.
- [`crabbox status`](status.md) / [`crabbox inspect`](inspect.md) — check lease
  state and connection details.
- [`crabbox vnc`](vnc.md) / [`crabbox code`](code.md) — other access bridges for
  desktop and editor leases.
- [`crabbox stop`](stop.md) — end the lease when you are done.

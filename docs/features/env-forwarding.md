# Environment Forwarding

Read this when you are:

- adding a new environment variable that a remote command needs to see;
- debugging "why is `$CI` empty inside `crabbox run`?";
- loading tunable values from a local profile file instead of flags;
- reviewing a change that loosens or tightens the env allowlist.

`crabbox run` does **not** forward your whole local environment to the remote
command. Forwarding is opt-in and name-based: an allowlist of variable names
decides what may cross over, and Crabbox forwards only the allowlisted names
that are actually present locally (or supplied by a profile file).

## Why an allowlist

Agent and CI environments are full of tokens, credentials, terminal paths, and
vendor-specific debug flags. Forwarding everything would leak secrets to remote
runners, introduce drift between local and CI runs, and make it impossible to
reason about what actually affects a remote command. The allowlist makes the
contract explicit: the repo decides what counts as input to a remote command,
and the value is auditable in config.

## The allowlist

The allowlist is a list of variable **names** (not values). It is assembled
from these sources, highest precedence last:

1. Built-in default: `CI` and `NODE_OPTIONS` are always on the list.
2. The repo allowlist in config under `env.allow` (replaces the default).
3. The `CRABBOX_ENV_ALLOW` environment variable (replaces the list).
4. `--allow-env` flags on `crabbox run` (appends to the list).

### Config

```yaml
env:
  allow:
    - CI
    - NODE_OPTIONS
    - PROJECT_*
```

Setting top-level `env.allow` replaces the inherited list, including the built-in
default. Omitting it inherits the lower layer; `env: {allow: []}` clears all
inherited names, including `CI` and `NODE_OPTIONS`. A higher nonempty list
replaces that selection, and `--allow-env` can append names after a clear.

Profile-scoped allowlists (`profiles.<name>.env.allow` and `envAllow`) are
additive, including across files: an empty profile list adds nothing and does
not clear earlier profile entries. Selecting a profile can therefore add names
after a top-level clear. Clearing `env.allow` only controls allowlisted
forwarding, not profile/preset literal values, reserved execution metadata, or
capability-injected variables.

### `CRABBOX_ENV_ALLOW`

A comma-separated override that **replaces** the configured list for that run:

```sh
CRABBOX_ENV_ALLOW='CI,NODE_OPTIONS,PROJECT_*' crabbox run -- pnpm test
```

Use it for one-off experiments; persistent allowances belong in `env.allow`.

### `--allow-env`

Repeatable (or comma-separated) flag that **appends** names to the resolved
allowlist for a single run:

```sh
crabbox run --allow-env PYTEST_ADDOPTS --allow-env 'VITEST_*' -- pytest
```

### Matching rules

- Entries are names, not values.
- A trailing `*` is a prefix wildcard (`PROJECT_*` matches `PROJECT_FOO` and
  `PROJECT_BAR`); inline wildcards such as `PROJECT_*_DEBUG` are not supported,
  and a bare `*` is ignored.
- Otherwise the match is exact and case-sensitive.
- Empty entries are ignored.
- Names must be valid shell identifiers (`[A-Za-z_][A-Za-z0-9_]*`); anything
  else is dropped during forwarding.

## What gets forwarded

For each allowlisted name, Crabbox checks whether the variable is set locally.
If it is, the variable is forwarded to the remote command with the same name
and value. If it is not set, nothing is forwarded — Crabbox does not invent
values. Variables that match the allowlist but are unset locally simply do not
appear in the forwarded set.

SSH-backed providers upload allowlisted values over SSH stdin into a private
per-command file under `.crabbox/env-<random>/` in the workspace. The remote
session loads that file; neither the SSH command nor the workspace-owner
launcher contains the values, even encoded. POSIX targets (including WSL2) use
a mode `0600` shell file inside a mode `0700` directory. Native Windows uses a
PowerShell file in a directory restricted to the SSH account. Quoting, Unicode,
empty strings, and multiline values are preserved. The file and its directory
are removed after the command, including failure and cancellation. Cleanup has
a cancellation-independent 15-second budget. If it fails or times out, one
verification probe has its own 10-second budget to check the file and directory.
Confirmed absence of both is silent success. If only the directory remains,
cleanup emits a warning naming that directory and preserves a successful exit.
If the forwarded file is still present or its removal cannot be confirmed, an
otherwise successful run exits 7 and identifies the file to remove before
reusing the host. The diagnostic distinguishes a present file from unconfirmed
removal and never includes remote output or environment values. A workload
failure keeps its own status, error kind, and exit code as primary. If workspace
ownership is lost, cleanup and verification are refused; clean up with verified
ownership before reuse, or release the lease. Preflight and `cache warm` use the
same transport.

Values containing a NUL byte are rejected before temporary command-env upload,
because native process environments cannot represent them. The error names the
variable without printing its value. Other values still obey the target OS's
environment-size limits.

These temporary values remain separate from reusable `--env-helper` profiles
and are never retained by helper mode. Forwarding summaries report names and
presence, with lengths for secret-shaped names. Crabbox does not add the
transport contents to timing JSON, proof files, or failure-bundle metadata.
Workloads can still expose their own environment through output or artifacts;
inspect those before sharing.

Delegated-run providers may use a provider-specific transport instead; for
example, Docker Sandbox writes the selected values to a temporary local env file
and passes only that file path to `sbx exec --env-file` so the values do not
appear in local process arguments.

## Profiles: `--env-from-profile`

`--env-from-profile <file>` loads variable **values** from a local `.env`-style
file. Only names that also match the allowlist are kept, so the profile is a
value source, not a second allowlist. The flag is repeatable; when files set the
same key, later files win.

```sh
crabbox run \
  --allow-env 'PROJECT_*' \
  --env-from-profile .env.local \
  -- pnpm test
```

The profile parser is intentionally conservative:

- `KEY=value` lines, with an optional leading `export `;
- `#` comments (at line start or after whitespace) and blank lines are ignored;
- single- and double-quoted values are unquoted (`\"` and `\\` honored inside
  double quotes);
- bare values must be a single token (no unquoted spaces);
- values containing command substitution (`$(...)` or backticks) are skipped;
- entries with invalid variable names are skipped.

Profile values are not inlined into the SSH command. Instead they are written to
a per-run file at `.crabbox/env/<run-or-lease-id>.env` inside the workdir
(`chmod 600`), which the remote command sources before it runs. The file is
removed after the run, and a one-line probe reports which names landed:

```text
env profile remote=.crabbox/env/run_ab12cd34ef56.env vars=PROJECT_FOO=set,PROJECT_BAR=set
```

## Reserved execution metadata

Every remote command receives three Crabbox-owned environment variables:

```text
CRABBOX_LEASE_ID  Stable ID for the lease or workspace used by the command.
CRABBOX_RUN_ID    Unique ID for this crabbox run invocation.
CRABBOX_SLUG      Friendly lease slug when available; empty otherwise.
```

`CRABBOX_LEASE_ID` and `CRABBOX_SLUG` can be empty when a delegated provider
creates a fresh sandbox during the run itself, because the session does not
exist yet when the command environment is assembled. Scripts that namespace
external resources should fall back to `CRABBOX_RUN_ID`, which is always set.

`CRABBOX_RUN_ID` uses the durable coordinator-issued run ID when the run is
coordinator-backed. Without a coordinator, the CLI generates the same
`run_<12 lowercase hex characters>` shape before dispatch. The value stays
fixed across argv, shell, uploaded-script, job, and delegated execution within
that invocation; a later `crabbox run` gets a new ID.

These names are reserved and do not need to appear in `env.allow`. Crabbox
applies them after ambient allowlist values, profile files, and profile or
preset environment expansion, so user-supplied values cannot override the
execution metadata. Matching names are removed from uploaded profile env before
the remote file is sourced, then the Crabbox-owned values are injected inline.

## Reusable helpers: `--env-helper`

`--env-helper <name>` persists the selected profile env as a reusable remote
helper instead of deleting it after the run. It requires profile values
(`--env-from-profile` selected by the allowlist) and cannot be combined with
`--sync-only`. The name must be a simple identifier — no path separators.

It writes two files under `.crabbox/env/` in the workdir: the profile
`<name>.env` (`chmod 600`) and an executable wrapper `<name>` (`chmod 700`) that
sources the profile and `exec`s whatever command you pass it:

```sh
crabbox run --allow-env 'PROJECT_*' --env-from-profile .env.local \
  --env-helper ci -- true
# later, on the box:
./.crabbox/env/ci pnpm test
```

`--env-helper` is not supported on native Windows targets yet.

## Capability-injected env

A small set of variables is injected by Crabbox when the matching
[capability](capabilities.md) is requested. These are not part of the
allowlist — Crabbox owns them — and they **take precedence over** allowlisted
values when names overlap:

```text
CRABBOX_DESKTOP=1         when --desktop
DISPLAY=:99               when --desktop (X11; omitted on Wayland)
CRABBOX_BROWSER=1         when --browser
BROWSER=<path>            when --browser, after probing the box
CHROME_BIN=<path>         when --browser, after probing the box
```

On Wayland/GNOME desktops the probe contributes `WAYLAND_DISPLAY` (and friends)
instead of `DISPLAY`. Because capability env wins on overlap, allowlisting
`BROWSER` will not override a `--browser` probe result for that run; drop the
capability flag if you need to supply your own value.

## Secrets

Do not put secrets in the allowlist even when forwarding seems convenient.
Crabbox forwards whatever it finds locally, so a secret in the allowlist leaks
on every run of every contributor who has it set. Secrets belong in:

- coordinator secret injection for brokered provider credentials;
- the operator's credential store for short-lived tokens;
- a per-runner image bake when the secret should be on every lease;
- post-bootstrap secret injection in repo-owned setup (devcontainer, `bin/setup`).

As a guardrail, Crabbox treats names containing `KEY`, `TOKEN`, `SECRET`,
`PASSWORD`, `PASS`, `CREDENTIAL`, or `AUTH` as secret-shaped: in summaries and
probes their values are replaced with `secret=true` plus a length, never the
value itself. This redacts diagnostics; it does not stop forwarding, so keep
secrets out of the allowlist in the first place.

## Inspecting forwarding

Crabbox prints a one-line forwarding summary when `CRABBOX_ENV_ALLOW` lists
a name or pattern, or when you use `--allow-env` or `--env-from-profile`.

```text
env forwarding provider=hetzner behavior=forwarded vars=CI=set,PROJECT_FOO=set,PROJECT_BAR=set
```

If nothing matched, the line reads `matched=none allow=<list>`. Secret-shaped
names render as `NAME=set len=<n> secret=true`. This line is the source of truth
for "what did the remote command actually see" — variables on the allowlist but
unset locally never appear.

If you clear the allowlist with `CRABBOX_ENV_ALLOW=,` and use neither flag,
SSH-backed providers still print the summary. Providers such as Orgo,
Cloudflare Dynamic Workers, and Blacksmith Testbox omit it.

## Examples

A repo allowlist tuning common test knobs:

```yaml
env:
  allow:
    - CI                    # mark a remote command as CI-driven
    - NODE_OPTIONS          # adjust Node memory in test suites
    - PYTEST_ADDOPTS        # tune pytest flags from the local env
    - PROJECT_*             # repo's own debug knobs
    - VITEST_*              # let agents override vitest config
    - DEBUG                 # `debug` package selector
```

Things you usually do **not** allowlist:

```text
HOME, USER, PATH, SHELL    the runner already has its own
SSH_*                       leaks SSH agent state
GITHUB_TOKEN                use Actions hydration or runner setup
AWS_*                       use IAM roles or an instance profile
*_API_KEY, *_TOKEN          use a secret manager
```

## Related docs

- [Sync](sync.md)
- [Configuration](configuration.md)
- [run command](../commands/run.md)
- [Capabilities](capabilities.md)
- [Security](../security.md)

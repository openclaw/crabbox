# Google Colab provider

Use `--provider colab` to run a single command in a fresh Linux runtime.
Crabbox uses the local Colab CLI directly, without a coordinator or a Crabbox
SSH lease.

## Prerequisites

On a Linux or macOS host, install `google-colab-cli` (0.8.1 or compatible) outside the repository and
put `colab` on your PATH. Sign in through the Colab CLI and check `colab usage`.
The CLI uses local OpenSSH for remote commands. Provide a matching local
SSH identity: the default public keys are `~/.ssh/id_ed25519.pub` and
`~/.ssh/id_ecdsa.pub`, in that order. For another key set
`CRABBOX_COLAB_IDENTITY` to its absolute `.pub` path in your local environment.
Only the public key goes to Colab. The corresponding private key must be
usable by OpenSSH. The preflight checks for the public file, not whether
authentication will succeed.

Crabbox requires a positive compute-unit balance even for CPU runs.
Runs can consume compute units. GPU availability depends on your account and
current capacity. Do not put Google credentials in Crabbox configuration.

## Run a command

```sh
crabbox run --provider colab -- python3 -m unittest
crabbox run --provider colab --colab-gpu L4 --no-sync -- nvidia-smi
```

The default is CPU. To request a GPU, pass `--colab-gpu` with `T4`, `L4`,
`A100`, `H100`, or `G4`. This flag does not select the provider.
Use it instead of `--class` or `--type`.

Crabbox uploads a workspace archive to the remote runtime and runs the
command in `/content/crabbox`. Review what you sync before sending code to
Google. Use `--no-sync` to skip the upload. The provider does not support
warmup, keeping or reusing runtimes, SSH login, environment forwarding,
checksum sync, or file downloads.

## Inspect and stop

Crabbox attempts to stop the runtime when the command finishes. If cleanup
is unconfirmed, check the runtime before retrying. Use the lease ID printed
by Crabbox for locally claimed runtimes:

```sh
crabbox list --provider colab
crabbox status --provider colab --id LEASE_ID
crabbox stop --provider colab --id LEASE_ID
```

The list is not an inventory of your Google account. If allocation failed
before a claim was recorded, check `colab sessions` for a remaining runtime.

Keep the same Google account selected until release. An assignment missing
before stop is not proof of termination. Crabbox retains the claim for manual
reconciliation; inspect the original account even if the current list is empty.
If Colab acknowledged the exact stop but confirmation failed, retry
`crabbox stop` with the same lease ID. The provider rechecks inventory
without issuing a second stop. Inventory checks use a temporary private
copy of the CLI session file, so a different account cannot prune the
original binding during status or list.

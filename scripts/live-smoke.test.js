import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawn, spawnSync } from "node:child_process";
import test from "node:test";
import { writeExecutable } from "./test-support/smoke-fixtures.mjs";

const repoRoot = path.resolve(import.meta.dirname, "..");

test("operations docs cover local runtime live-smoke dispatches", () => {
  const docs = fs.readFileSync(path.join(repoRoot, "docs", "operations.md"), "utf8");
  for (const provider of ["apple-container", "local-container", "multipass", "tart", "apple-vm"]) {
    assert.match(docs, new RegExp(`CRABBOX_LIVE_PROVIDERS=${provider}\\b`));
  }
  for (const heading of ["Apple Container", "Local Container", "Multipass", "Tart", "Apple VZ"]) {
    assert.match(docs, new RegExp(`\\*\\*${heading}\\*\\*`));
  }
});

test("OpenSandbox live smoke dispatches to the provider-specific script", () => {
  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "opensandbox",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /environment_blocked missing CRABBOX_OPENSANDBOX_API_KEY or OPEN_SANDBOX_API_KEY/);
  assert.match(result.stderr, /admin active-lease check skipped/);
});

test("GitHub Codespaces live smoke dispatches to the provider-specific script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-ghcs-shared-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_GITHUB_CODESPACES_REPO: "",
      CRABBOX_GITHUB_CODESPACES_SMOKE_REPO: "",
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "gh-codespaces",
      CRABBOX_LIVE_REPO: repoRoot,
      GH_TOKEN: "",
      GITHUB_TOKEN: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=environment_blocked reason=CRABBOX_GITHUB_CODESPACES_SMOKE_REPO_missing/);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^doctor --provider github-codespaces/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^run /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Proxmox live smoke dispatches to the provider-specific proof script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-proxmox-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const proof = path.join(dir, "proof");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(proof, { mode: 0o700 });
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$1" in
  config)
    printf '{}\\n'
    ;;
  doctor)
    printf '{"ok":true,"provider":"proxmox","checks":[]}\\n'
    ;;
  list)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "proxmox",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_PROXMOX_LIVE_SMOKE_DIR: proof,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=external_user_owned/);
  assert.match(result.stdout, /proof_dir=<proof-dir>/);
  assert.match(result.stderr, /admin active-lease check skipped/);

  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^doctor --provider proxmox --json$/m);
  assert.match(calls, /^list --provider proxmox --json$/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("XCP-ng live smoke dispatches to the provider-specific read-only proof script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-xcpng-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const evidence = path.join(dir, "evidence");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  "config show --json")
    printf '{}\\n'
    ;;
  "doctor --provider xcp-ng --json")
    printf '{"ok":true,"provider":"xcp-ng","checks":[]}\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "xcp-ng",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_XCP_NG_SMOKE_DIR: evidence,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=read_only_doctor_passed/);
  assert.match(result.stdout, /mutation=false/);
  assert.match(result.stderr, /admin active-lease check skipped/);

  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^doctor --provider xcp-ng --json$/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Phala live smoke dispatches to the provider-specific confidential VM script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-phala-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$1" in
  doctor)
    printf 'phala status failed: not logged in; run phala login\\n' >&2
    exit 1
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "phala",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /^environment_blocked .*not logged in/m);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^doctor --provider phala$/m);
  assert.doesNotMatch(calls, /^list --provider phala/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^run /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Agent Sandbox live smoke dispatches to the provider-specific Kubernetes script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-agent-sandbox-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const home = path.join(dir, "home");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(home);
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "agent-sandbox",
      CRABBOX_LIVE_REPO: repoRoot,
      HOME: home,
      KUBECONFIG: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /^environment_blocked reason=missing_kubeconfig/m);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^doctor --provider agent-sandbox/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^run /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Nomad live smoke dispatches to the provider-specific script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-nomad-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "nomad",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_CONFIG: path.join(dir, "missing.yaml"),
      NOMAD_ADDR: "",
      NOMAD_TOKEN: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=environment_blocked reason=missing_NOMAD_ADDR_or_trusted_nomad.address/);
  assert.match(result.stderr, /admin active-lease check skipped/);
  assert.equal(fs.existsSync(log), false);
});

test("Scaleway live smoke dispatches to the provider-specific script", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-scaleway-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "scaleway",
      CRABBOX_LIVE_REPO: repoRoot,
      SCW_ACCESS_KEY: "",
      SCW_SECRET_KEY: "",
      SCW_DEFAULT_ORGANIZATION_ID: "",
      SCW_DEFAULT_PROJECT_ID: "",
      SCW_DEFAULT_REGION: "",
      SCW_DEFAULT_ZONE: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /^classification=environment_blocked reason=SCW_ACCESS_KEY_missing/m);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^doctor --provider scaleway/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^run /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("KubeVirt live smoke requires an explicit VM template before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-kubevirt-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "kubectl"), "#!/usr/bin/env bash\nexit 99\n");
  writeExecutable(path.join(bin, "virtctl"), "#!/usr/bin/env bash\nexit 99\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  "config show --json")
    printf '{}\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "kubevirt",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_LIVE_KUBEVIRT_TEMPLATE: "",
      CRABBOX_KUBEVIRT_TEMPLATE: "",
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /kubevirt smoke requires CRABBOX_LIVE_KUBEVIRT_TEMPLATE, CRABBOX_KUBEVIRT_TEMPLATE, or kubevirt\.template/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^doctor --provider kubevirt/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^run /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Daytona live smoke requires an explicit snapshot before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-daytona-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_DAYTONA_SNAPSHOT: "",
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "daytona",
      CRABBOX_LIVE_REPO: repoRoot,
      DAYTONA_SNAPSHOT: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /daytona smoke requires CRABBOX_DAYTONA_SNAPSHOT, DAYTONA_SNAPSHOT, or daytona\.snapshot/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^run --provider daytona/m);
  assert.doesNotMatch(calls, /^list --provider daytona/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Coder live smoke proves stop and delete release actions", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-coder-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
has_arg() {
  local needle="$1"
  shift
  for arg in "$@"; do
    [[ "$arg" == "$needle" ]] && return 0
  done
  return 1
}
case "$1" in
  config)
    exit 0
    ;;
  doctor)
    printf 'ok provider=coder mutation=false\\n'
    ;;
  cleanup)
    printf 'coder cleanup dry_run=true\\n'
    ;;
  warmup)
    if [[ "\${2:-}" != "--provider" || "\${3:-}" != "coder" ]]; then
      printf 'warmup missing coder provider: %s\\n' "$*" >&2
      exit 97
    fi
    if ! has_arg "--coder-template" "$@"; then
      printf 'warmup missing coder template: %s\\n' "$*" >&2
      exit 96
    fi
    if has_arg "--coder-delete-on-release" "$@"; then
      printf 'provisioning provider=coder lease=cbx_abcdef123456 slug=coder-smoke-test-delete workspace=crabbox-coder-smoke-test-delete-def456\\n'
      printf 'provisioned lease=cbx_abcdef123456 slug=coder-smoke-test-delete state=ready workspace=crabbox-coder-smoke-test-delete-def456\\n'
    else
      printf 'provisioning provider=coder lease=cbx_123456789abc slug=coder-smoke-test-stop workspace=crabbox-coder-smoke-test-stop-abc123\\n'
      printf 'provisioned lease=cbx_123456789abc slug=coder-smoke-test-stop state=ready workspace=crabbox-coder-smoke-test-stop-abc123\\n'
    fi
    ;;
  status)
    if has_arg "--json" "$@"; then
      printf '{"id":"cbx_123456789abc","slug":"coder-smoke-test-stop","provider":"coder","state":"stopped","ready":false,"labels":{"coder_workspace":"crabbox-coder-smoke-test-stop-abc123"}}\\n'
    else
      printf 'lease=cbx_123456789abc slug=coder-smoke-test-stop provider=coder state=ready ready=true\\n'
    fi
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"coder-smoke-test-stop","provider":"coder","state":"ready","serverType":"coder","host":"coder-proxy","ready":true,"lastTouchedAt":"2026-06-24T00:00:00Z","expiresAt":"2026-06-24T00:15:00Z","labels":{"coder_workspace":"crabbox-coder-smoke-test-stop-abc123"}}\\n'
    ;;
  ssh)
    exit 0
    ;;
  run)
    printf 'crabbox-live-ok\\nrun_deadbeef1234\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  logs)
    printf 'log ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  list)
    printf '[{"id":"cbx_123456789abc","slug":"coder-smoke-test-stop","provider":"coder","state":"stopped","host":"coder-proxy","labels":{"coder_workspace":"crabbox-coder-smoke-test-stop-abc123"}}]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_CODER_SLUG_PREFIX: "coder-smoke-test",
      CRABBOX_LIVE_CODER_TEMPLATE: "go-dev",
      CRABBOX_LIVE_PROVIDERS: "coder",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^doctor --provider coder$/m);
  assert.equal((calls.match(/^cleanup --provider coder --dry-run$/gm) ?? []).length, 2);
  assert.match(
    calls,
    /^warmup --provider coder --coder-template go-dev --ttl 15m --idle-timeout 5m --slug coder-smoke-test-stop --timing-json$/m,
  );
  assert.match(calls, /^stop --provider coder coder-smoke-test-stop$/m);
  assert.match(
    calls,
    /^warmup --provider coder --coder-template go-dev --ttl 15m --idle-timeout 5m --coder-delete-on-release --slug coder-smoke-test-delete --timing-json$/m,
  );
  assert.match(calls, /^stop --provider coder --coder-delete-on-release coder-smoke-test-delete$/m);
  for (const command of ["status", "inspect", "ssh", "run", "history", "logs", "list"]) {
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  }
});

test("Sealos DevBox live smoke classifies missing context before mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-sealos-missing-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const home = path.join(dir, "home");
  const homeBin = path.join(home, "bin");
  const fakeKubectl = path.join(homeBin, "kubectl");
  const kubeDir = path.join(home, ".kube");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(kubeDir, { recursive: true });
  fs.mkdirSync(homeBin, { recursive: true });
  fs.writeFileSync(path.join(kubeDir, "config"), "apiVersion: v1\n", "utf8");
  writeExecutable(fakeKubectl, "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "sealos-devbox",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_SEALOS_DEVBOX_CONTEXT: "",
      CRABBOX_SEALOS_DEVBOX_IMAGE: "ubuntu:24.04",
      CRABBOX_SEALOS_DEVBOX_KUBECTL: fakeKubectl,
      CRABBOX_SEALOS_DEVBOX_SSH_GATEWAY_HOST: "ssh.sealos.example.test",
      HOME: home,
      KUBECONFIG: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /^classification=environment_blocked reason=missing_context provider=sealos-devbox/m);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^doctor --provider sealos-devbox/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^run /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Sealos DevBox live smoke runs the guarded SSH lease lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-sealos-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const home = path.join(dir, "home");
  const homeBin = path.join(home, "bin");
  const fakeKubectl = path.join(homeBin, "kubectl");
  const kubeDir = path.join(home, ".kube");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(homeBin, { recursive: true });
  fs.mkdirSync(kubeDir, { recursive: true });
  fs.writeFileSync(path.join(kubeDir, "config"), "apiVersion: v1\n", "utf8");
  writeExecutable(fakeKubectl, "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$1" in
  config)
    exit 0
    ;;
  doctor)
    printf '{"provider":"sealos-devbox","status":"ready","checks":[{"check":"rbac.create.devboxes","status":"ok"},{"check":"rbac.update.devboxes","status":"ok"},{"check":"rbac.delete.devboxes","status":"ok"}]}\\n'
    ;;
  cleanup)
    printf 'sealos-devbox cleanup dry_run=true\\n'
    ;;
  list)
    printf '[]\\n'
    ;;
  warmup)
    printf 'provisioning provider=sealos-devbox lease=cbx_123456789abc slug=sealos-devbox-smoke-test devbox=crabbox-sealos-devbox-smoke-test namespace=team-a keep=true\\n'
    printf 'provisioned lease=cbx_123456789abc slug=sealos-devbox-smoke-test state=ready\\n'
    ;;
  status)
    printf '{"id":"cbx_123456789abc","slug":"sealos-devbox-smoke-test","provider":"sealos-devbox","state":"Running","serverType":"sealos-devbox","host":"ssh.sealos.example.test","ready":true,"lastTouchedAt":"2026-06-24T00:00:00Z","expiresAt":"2026-06-24T00:15:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  run)
    printf 'crabbox-live-ok\\nrun_deadbeef1234\\n'
    ;;
  logs)
    printf 'log ok\\n'
    ;;
  stop)
    printf 'deleted %s\\n' "\${*: -1}"
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "sealos-devbox",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_LIVE_SEALOS_DEVBOX_SLUG: "sealos-devbox-smoke-test",
      CRABBOX_SEALOS_DEVBOX_CONTEXT: "sealos-test",
      CRABBOX_SEALOS_DEVBOX_IMAGE: "ubuntu:24.04",
      CRABBOX_SEALOS_DEVBOX_KUBECONFIG: "~/.kube/config",
      CRABBOX_SEALOS_DEVBOX_KUBECTL: "~/bin/kubectl",
      CRABBOX_SEALOS_DEVBOX_NAMESPACE: "team-a",
      CRABBOX_SEALOS_DEVBOX_SSH_GATEWAY_HOST: "ssh.sealos.example.test",
      HOME: home,
      KUBECONFIG: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  assert.match(result.stderr, /admin active-lease check skipped/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^doctor --provider sealos-devbox /m);
  assert.match(calls, /--sealos-devbox-delete-on-release=true/);
  assert.match(calls, new RegExp(`--sealos-devbox-kubectl ${fakeKubectl.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}`));
  assert.match(calls, /--sealos-devbox-kubeconfig ~\/\.kube\/config/);
  assert.doesNotMatch(calls, /--sealos-devbox-delete-on-release=false/);
  assert.equal((calls.match(/^cleanup --provider sealos-devbox /gm) ?? []).length, 2);
  assert.match(
    calls,
    /^warmup --provider sealos-devbox .* --keep --slug sealos-devbox-smoke-test --ttl 15m --idle-timeout 5m --timing-json$/m,
  );
  assert.match(calls, /^status --provider sealos-devbox .* --id sealos-devbox-smoke-test --wait --wait-timeout 5m --json$/m);
  assert.match(calls, /^ssh --provider sealos-devbox .* --id sealos-devbox-smoke-test$/m);
  assert.match(calls, /^run --provider sealos-devbox .* --id sealos-devbox-smoke-test --shell -- /m);
  assert.match(calls, /^stop --provider sealos-devbox .* sealos-devbox-smoke-test$/m);
  assert.match(calls, /^list --provider sealos-devbox .* --json$/m);
});

test("Namespace Devbox live smoke requires the devbox CLI before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-namespace-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(
    path.join(bin, "dirname"),
    `#!/bin/bash
case "$1" in
  */*) printf '%s\\n' "\${1%/*}" ;;
  *) printf '.\\n' ;;
esac
`,
  );
  writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/bin/bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("/bin/bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "namespace-devbox",
      CRABBOX_LIVE_REPO: repoRoot,
      PATH: bin,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /namespace-devbox smoke requires the Namespace devbox CLI on PATH/);
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^run --provider namespace-devbox/m);
  assert.doesNotMatch(calls, /^list --provider namespace-devbox/m);
  assert.doesNotMatch(calls, /^warmup /m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Namespace Compute live smoke uses the generic SSH lease lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-namespace-compute-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  warmup|status|inspect|ssh|cache|run|history|stop)
    if [[ "\${CRABBOX_PROVIDER:-}" != "namespace-instance" ]]; then
      printf 'missing namespace-instance provider environment for: %s\\n' "$*" >&2
      exit 97
    fi
    ;;
esac
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  doctor)
    printf 'ok provider=namespace-instance\\n'
    ;;
  list)
    printf '[{"CloudID":"nsc-existing","Provider":"namespace-instance","State":"ready"}]\\n'
    ;;
  warmup)
    printf 'provisioning provider=namespace-instance lease=cbx_123456789abc slug=namespace-compute-smoke-test\\n'
    printf 'provisioned lease=cbx_123456789abc slug=namespace-compute-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=namespace-compute-smoke-test provider=namespace-instance state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"namespace-compute-smoke-test","provider":"namespace-instance","state":"ready","serverType":"4x8","host":"127.0.0.1","ready":true,"lastTouchedAt":"2026-06-11T00:00:00Z","expiresAt":"2026-06-11T00:10:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "namespace-instance",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const calls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(calls, /^doctor --provider namespace-instance$/m);
  assert.equal((calls.match(/^list --provider namespace-instance --json$/gm) ?? []).length, 2);
  assert.match(calls, /^warmup --provider namespace-instance --class standard --ttl 10m --idle-timeout 5m$/m);
  for (const command of ["status", "inspect", "ssh", "cache", "run", "stop"]) {
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  }
  assert.doesNotMatch(calls, /^history(?: |$)/m);
});

test("Semaphore live smoke requires host before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-semaphore-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "semaphore",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_SEMAPHORE_HOST: "",
      CRABBOX_SEMAPHORE_PROJECT: "",
      CRABBOX_SEMAPHORE_TOKEN: "",
      SEMAPHORE_API_TOKEN: "",
      SEMAPHORE_HOST: "",
      SEMAPHORE_PROJECT: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /semaphore smoke requires CRABBOX_SEMAPHORE_HOST, SEMAPHORE_HOST, or semaphore\.host/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^warmup --provider semaphore/m);
  assert.doesNotMatch(calls, /^run --provider semaphore/m);
  assert.doesNotMatch(calls, /^list --provider semaphore/m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Sprites live smoke requires the sprite CLI before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-sprites-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(path.join(bin, "rg"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "sprites",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_SPRITES_TOKEN: "",
      PATH: `${bin}${path.delimiter}/usr/bin${path.delimiter}/bin`,
      SETUP_SPRITE_TOKEN: "",
      SPRITE_TOKEN: "",
      SPRITES_TOKEN: "",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /sprites smoke requires the authenticated Sprites sprite CLI on PATH/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^warmup --provider sprites/m);
  assert.doesNotMatch(calls, /^status --provider sprites/m);
  assert.doesNotMatch(calls, /^ssh --provider sprites/m);
  assert.doesNotMatch(calls, /^run --provider sprites/m);
  assert.doesNotMatch(calls, /^list --provider sprites/m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("W&B live smoke requires an API key before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-wandb-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(
    path.join(bin, "dirname"),
    `#!/bin/bash
case "$1" in
  */*) printf '%s\\n' "\${1%/*}" ;;
  *) printf '.\\n' ;;
esac
`,
  );
  writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/bin/bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "wandb",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_WANDB_API_KEY: "",
      WANDB_API_KEY: "",
      WANDB_ENTITY_NAME: "example-org",
      PATH: `${bin}${path.delimiter}/usr/bin${path.delimiter}/bin`,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /wandb smoke requires CRABBOX_WANDB_API_KEY or WANDB_API_KEY/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^doctor --provider wandb/m);
  assert.doesNotMatch(calls, /^run --provider wandb/m);
  assert.doesNotMatch(calls, /^list --provider wandb/m);
});

test("Incus live smoke requires rg before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-incus-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("/bin/bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "incus",
      CRABBOX_LIVE_REPO: repoRoot,
      HOME: dir,
      PATH: bin,
      TMPDIR: dir,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /missing required tool: rg/);
  const calls = fs.existsSync(log) ? fs.readFileSync(log, "utf8") : "";
  assert.doesNotMatch(calls, /^doctor --provider incus/m);
  assert.doesNotMatch(calls, /^warmup --provider incus/m);
  assert.doesNotMatch(calls, /^status --provider incus/m);
  assert.doesNotMatch(calls, /^run --provider incus/m);
  assert.doesNotMatch(calls, /^list --provider incus/m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("E2B live smoke requires an API key before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-e2b-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(path.join(bin, "rg"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_E2B_API_KEY: "",
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "e2b",
      CRABBOX_LIVE_REPO: repoRoot,
      E2B_API_KEY: "",
      PATH: `${bin}${path.delimiter}/usr/bin${path.delimiter}/bin`,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /e2b smoke requires CRABBOX_E2B_API_KEY or E2B_API_KEY/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^warmup --provider e2b/m);
  assert.doesNotMatch(calls, /^status --provider e2b/m);
  assert.doesNotMatch(calls, /^run --provider e2b/m);
  assert.doesNotMatch(calls, /^list --provider e2b/m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Modal live smoke requires the Python client before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-modal-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const log = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(path.join(bin, "rg"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    path.join(bin, "python3"),
    `#!/usr/bin/env bash
printf 'missing modal client\\n' >&2
exit 1
`,
  );
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "modal",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_MODAL_PYTHON: "",
      PATH: `${bin}${path.delimiter}/usr/bin${path.delimiter}/bin`,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /modal smoke requires the Modal Python client for python3/,
  );
  const calls = fs.readFileSync(log, "utf8");
  assert.match(calls, /^config path$/m);
  assert.doesNotMatch(calls, /^warmup --provider modal/m);
  assert.doesNotMatch(calls, /^status --provider modal/m);
  assert.doesNotMatch(calls, /^run --provider modal/m);
  assert.doesNotMatch(calls, /^list --provider modal/m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("Tenki live smoke requires authenticated CLI before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-tenki-auth-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const fakeTenki = path.join(bin, "tenki");
  const crabboxLog = path.join(dir, "crabbox.log");
  const tenkiLog = path.join(dir, "tenki.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "rg"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    path.join(bin, "jq"),
    `#!/usr/bin/env bash
set -euo pipefail
input="$(cat)"
case "$*" in
  *'startswith("Logged in")'*)
    case "$input" in
      *'"status":"Logged in'*) exit 0 ;;
      *) exit 1 ;;
    esac
    ;;
  *)
    exit 0
    ;;
esac
`,
  );
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${crabboxLog}"
case "$*" in
  "config path")
    exit 0
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );
  writeExecutable(
    fakeTenki,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${tenkiLog}"
case "$1" in
  status)
    printf '{"status":"Logged out"}\\n'
    ;;
  *)
    printf 'unexpected tenki args: %s\\n' "$*" >&2
    exit 97
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}/usr/bin${path.delimiter}/bin`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "tenki",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_TENKI_ENDPOINT: "https://sandbox.tenki.test",
      TENKI_CLI: fakeTenki,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    new RegExp(`tenki smoke requires an authenticated CLI; run ${fakeTenki} login`),
  );
  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /^config path$/m);
  assert.doesNotMatch(crabboxCalls, /^doctor --provider tenki/m);
  assert.doesNotMatch(crabboxCalls, /^warmup --provider tenki/m);
  assert.doesNotMatch(crabboxCalls, /^status --provider tenki/m);
  assert.doesNotMatch(crabboxCalls, /^run --provider tenki/m);
  assert.doesNotMatch(crabboxCalls, /^list --provider tenki/m);
  assert.doesNotMatch(crabboxCalls, /^stop /m);

  const tenkiCalls = fs.readFileSync(tenkiLog, "utf8");
  assert.match(tenkiCalls, /^status --json$/m);
  assert.doesNotMatch(tenkiCalls, /^--version$/m);
  assert.doesNotMatch(tenkiCalls, /^sandbox /m);
});

function rubyFreeTools(dir) {
  const tools = path.join(dir, "tools");
  fs.mkdirSync(tools);
  for (const tool of ["bash", "cat", "dirname", "env", "mktemp", "rm"]) {
    fs.symlinkSync(["/usr/bin", "/bin"].map((root) => path.join(root, tool)).find(fs.existsSync), path.join(tools, tool));
  }
  return tools;
}

test("Tenki live smoke selects the same CLI as the adapter", () => {
  for (const tc of [
    { installed: ["luxor", "tenki"], ran: "tenki" },
    { installed: ["luxor"], ran: "luxor" },
    { installed: ["luxor"], relative: ["tenki"], ran: "luxor" },
    { installed: ["luxor", "tenki"], env: { CRABBOX_TENKI_CLI: "luxor" }, ran: "luxor" },
    { installed: ["luxor", "tenki"], env: { TENKI_CLI: "luxor" }, ran: "luxor" },
    { installed: ["luxor", "tenki"], config: "luxor", ran: "luxor" },
    { installed: ["luxor", "tenki"], config: '" tenki "', ran: "tenki" },
    { installed: ["luxor"], config: '" tenki "', ran: "luxor" },
    { installed: ["luxor", "tenki"], env: { TENKI_CLI: "  " }, ran: "tenki" },
    { installed: ["luxor", "tenki"], env: { TENKI_CLI: " luxor " }, ran: "luxor" },
    { installed: ["luxor", "tenki"], env: { TENKI_CLI: "\n\tluxor\n" }, ran: "luxor" },
    { installed: [], relative: ["custom"], env: { TENKI_CLI: "relbin/custom" }, ran: "custom" },
    { installed: ["luxor", "tenki"], config: "luxor", noRuby: true, missing: "ruby" },
    { installed: ["luxor", "tenki"], config: "tenki", env: { TENKI_CLI: "luxor" }, noRuby: true, ran: "luxor" },
    { installed: [], missing: "luxor" },
    { installed: [], relative: ["tenki", "luxor"], missing: "luxor" },
    { installed: ["tenki"], env: { TENKI_CLI: "luxor" }, missing: "luxor" },
    { installed: ["tenki"], env: { CRABBOX_TENKI_CLI: "/opt/luxor/bin/luxor" }, missing: "/opt/luxor/bin/luxor" },
  ]) {
    const name = JSON.stringify(tc);
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-tenki-cli-"));
    const bin = path.join(dir, "bin");
    const fakeCrabbox = path.join(bin, "crabbox");
    const cliLog = path.join(dir, "cli.log");
    const config = path.join(dir, "crabbox.yaml");
    const repo = path.join(dir, "repo");
    fs.mkdirSync(bin);
    fs.mkdirSync(path.join(repo, "relbin"), { recursive: true });
    fs.writeFileSync(cliLog, "");
    fs.writeFileSync(config, tc.config ? `tenki:\n  cliPath: ${tc.config}\n` : "{}\n");
    writeExecutable(path.join(bin, "rg"), "#!/usr/bin/env bash\nexit 0\n");
    writeExecutable(path.join(bin, "jq"), "#!/usr/bin/env bash\ncat >/dev/null\nexit 1\n");
    writeExecutable(
      fakeCrabbox,
      `#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == "config path" ]] && exit 0
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
    );
    for (const file of [
      ...tc.installed.map((cli) => path.join(bin, cli)),
      ...(tc.relative ?? []).map((cli) => path.join(repo, "relbin", cli)),
    ]) {
      const cli = path.basename(file);
      writeExecutable(
        file,
        `#!/usr/bin/env bash
printf '%s %s\\n' "${cli}" "$*" >>"${cliLog}"
printf '{"status":"Logged out"}\\n'
`,
      );
    }

    const env = {
      ...process.env,
      PATH: ["relbin", bin, ...(tc.noRuby ? [rubyFreeTools(dir)] : ["/usr/bin", "/bin"])].join(path.delimiter),
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: config,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "tenki",
      CRABBOX_LIVE_REPO: repo,
    };
    delete env.TENKI_CLI;
    delete env.CRABBOX_TENKI_CLI;
    Object.assign(env, tc.env);
    const result = spawnSync("bash", ["scripts/live-smoke.sh"], { cwd: repoRoot, env, encoding: "utf8" });

    assert.equal(result.status, 2, name + result.stdout + result.stderr);
    if (tc.missing) {
      assert.match(result.stderr, new RegExp(`missing required tool: ${tc.missing}$`, "m"), name);
      assert.equal(fs.readFileSync(cliLog, "utf8"), "", name);
    } else {
      assert.equal(fs.readFileSync(cliLog, "utf8"), `${tc.ran} status --json\n`, name);
      assert.match(result.stderr, new RegExp(`run \\S*/${tc.ran} login$`, "m"), name);
    }
  }
});

test("Tenki live smoke proves paused status waits do not resume the session", async (t) => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-tenki-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const fakeTenki = path.join(bin, "tenki");
  const crabboxLog = path.join(dir, "crabbox.log");
  const tenkiLog = path.join(dir, "tenki.log");
  const stateFile = path.join(dir, "tenki-state");
  fs.mkdirSync(bin);
  fs.writeFileSync(stateFile, "RUNNING\n", "utf8");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  config)
    exit 0
    ;;
  doctor)
    printf 'ok provider=tenki\\n'
    ;;
  warmup)
    printf 'provisioning provider=tenki lease=cbx_123456789abc slug=tenki-smoke-test session=crabbox-tenki-smoke-test keep=true\\n'
    printf 'provisioned lease=cbx_123456789abc tenki_session=00000000-0000-0000-0000-000000000001 state=ready\\n'
    ;;
  status)
    if [[ "$*" == *"--wait-timeout 2s"* ]]; then
      printf 'timed out waiting for lease tenki-smoke-test to become ready\\n' >&2
      exit 5
    fi
    printf 'lease=cbx_123456789abc slug=tenki-smoke-test provider=tenki state=ready ready=true\\n'
    ;;
  run)
    printf 'crabbox-tenki-ok\\n'
    ;;
  list)
    printf 'crabbox list warning\\n' >&2
    printf '[{"id":"cbx_123456789abc","serverId":"00000000-0000-0000-0000-000000000001","slug":"tenki-smoke-test","provider":"tenki","state":"ready","labels":{"crabbox":"true"}}]\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  claims)
    printf '%s\\n' "\${CRABBOX_FAKE_CLAIMS:?}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  writeExecutable(
    fakeTenki,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${TENKI_FAKE_LOG:?}"
case "$1" in
  --version)
    printf 'tenki version v0.test\\n'
    ;;
  status)
    printf 'tenki status warning\\n' >&2
    printf '{"status":"Logged in (API key)","api_endpoint":"https://api.tenki.test","workspace_id":"ws_test","project_id":"proj_test"}\\n'
    ;;
  sandbox)
    case "$2" in
      pause)
        printf 'PAUSED\\n' >"\${TENKI_FAKE_STATE:?}"
        printf '{"state":"PAUSED"}\\n'
        ;;
      get)
        printf '{"id":"00000000-0000-0000-0000-000000000001","state":"%s"}\\n' "$(tr -d '\\n' <"\${TENKI_FAKE_STATE:?}")"
        ;;
      *)
        printf 'unexpected tenki sandbox args: %s\\n' "$*" >&2
        exit 98
        ;;
    esac
    ;;
  *)
    printf 'unexpected tenki args: %s\\n' "$*" >&2
    exit 97
    ;;
esac
`,
  );

  const runSmoke = (claims) => spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_FAKE_CLAIMS: claims,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "tenki",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_TENKI_ENDPOINT: "https://sandbox.tenki.test",
      TENKI_CLI: fakeTenki,
      TENKI_FAKE_LOG: tenkiLog,
      TENKI_FAKE_STATE: stateFile,
    },
    encoding: "utf8",
  });

  const result = runSmoke('{"claims":[],"problems":[]}');
  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-tenki-ok/);
  assert.match(result.stdout, /paused-session readiness check preserved state=paused/);
  assert.match(result.stdout, /"smoke_matches": 1/);
  assert.match(result.stdout, /"unmanaged": 0/);
  assert.match(result.stderr, /tenki status warning/);
  assert.match(result.stderr, /crabbox list warning/);

  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /doctor --provider tenki/);
  assert.match(crabboxCalls, /warmup --provider tenki --keep=false --slug tenki-smoke-/);
  assert.match(crabboxCalls, /status --provider tenki --id tenki-smoke-test --wait --wait-timeout 120s/);
  assert.match(crabboxCalls, /run --provider tenki --id tenki-smoke-test --no-sync -- echo crabbox-tenki-ok/);
  assert.match(crabboxCalls, /^list --provider tenki --json$/m);
  assert.match(crabboxCalls, /^list --provider tenki --all --json$/m);
  assert.match(crabboxCalls, /status --provider tenki --id tenki-smoke-test --wait --wait-timeout 2s/);
  assert.match(crabboxCalls, /stop --provider tenki tenki-smoke-test/);
  assert.match(crabboxCalls, /^claims list --json$/m);

  const tenkiCalls = fs.readFileSync(tenkiLog, "utf8");
  assert.match(
    tenkiCalls,
    /sandbox pause --endpoint https:\/\/sandbox\.tenki\.test --session 00000000-0000-0000-0000-000000000001/,
  );
  assert.match(
    tenkiCalls,
    /sandbox get --endpoint https:\/\/sandbox\.tenki\.test --output json 00000000-0000-0000-0000-000000000001/,
  );
  assert.doesNotMatch(tenkiCalls, /sandbox resume/);
  assert.equal(fs.readFileSync(stateFile, "utf8").trim(), "PAUSED");

  for (const [name, claims] of [
    ["malformed output", "not JSON"],
    ["missing claims", '{"problems":[]}'],
    ["unreadable claims", '{"claims":[],"problems":[{"error":"unreadable claim"}]}'],
    ["retained claim", '{"claims":[{"leaseId":"cbx_123456789abc"}],"problems":[]}'],
  ]) {
    await t.test(`rejects ${name} as cleanup proof`, () => {
      const failed = runSmoke(claims);
      assert.notEqual(failed.status, 0, failed.stdout + failed.stderr);
      assert.match(failed.stderr, /tenki stop did not confirm local claim removal/);
    });
  }
});

test("Machine0 live smoke proves guarded lifecycle, IP refresh, checkpoint, and cleanup", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-machine0-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const fakeMachine0 = path.join(bin, "machine0");
  const calls = path.join(dir, "calls.log");
  const state = path.join(dir, "state");
  const imageState = path.join(dir, "image-state");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeMachine0,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'machine0 %s\n' "$*" >>"${calls}"
case "$*" in
  "whoami --json") printf '{"authenticated":true}\n' ;;
  "--version") printf 'machine0 1.0.155\n' ;;
  "sizes --all --json") printf '[{"size":"medium","regions":["eu"]}]\n' ;;
  "keys get ci-key --json") printf '{"name":"ci-key"}\n' ;;
  "images ls --json")
    if [[ -f "${imageState}" ]]; then printf '[{"id":"img-1","name":"m0-checkpoint","status":"READY"}]\n'; else printf '[]\n'; fi
    ;;
  "ls --json")
    case "$(cat "${state}" 2>/dev/null || true)" in
      running) printf '[{"id":"vm-123","name":"crabbox-m0-smoke-deadbeef","status":"RUNNING","ip":"203.0.113.10"}]\n' ;;
      paused) printf '[{"id":"vm-123","name":"crabbox-m0-smoke-deadbeef","status":"SUSPENDED","ip":""}]\n' ;;
      resumed) printf '[{"id":"vm-123","name":"crabbox-m0-smoke-deadbeef","status":"RUNNING","ip":"203.0.113.11"}]\n' ;;
      *) printf '[]\n' ;;
    esac
    ;;
  "get "*)
    case "$(cat "${state}" 2>/dev/null || true)" in
      paused) printf '{"id":"vm-123","name":"crabbox-m0-smoke-deadbeef","status":"SUSPENDED","ip":""}\n' ;;
      *) printf '{"id":"vm-123","name":"crabbox-m0-smoke-deadbeef","status":"RUNNING","ip":"203.0.113.11"}\n' ;;
    esac
    ;;
  "rm "*" --yes") printf 'removed\n'; rm -f "${state}" ;;
  *) printf 'unexpected machine0 args: %s\n' "$*" >&2; exit 99 ;;
esac
`,
  );

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'crabbox %s\n' "$*" >>"${calls}"
case "$1" in
  config) exit 0 ;;
  doctor) printf 'ok provider=machine0 mutation=false\n' ;;
  warmup)
    printf 'running' >"${state}"
    printf 'provisioning provider=machine0 lease=cbx_123456789abc slug=m0-smoke name=crabbox-m0-smoke-deadbeef\n'
    printf 'provisioned lease=cbx_123456789abc slug=m0-smoke state=ready\n'
    if [[ "\${MACHINE0_FAIL_WARMUP:-}" == "1" ]]; then exit 42; fi
    ;;
  status) printf 'lease=cbx_123456789abc slug=m0-smoke provider=machine0 state=ready ready=true\n' ;;
  run) printf 'crabbox-machine0-ok\ncrabbox-machine0-resumed\n' ;;
  inspect)
    if [[ "$(cat "${state}")" == "resumed" ]]; then ip=203.0.113.11; else ip=203.0.113.10; fi
    printf '{"id":"cbx_123456789abc","slug":"m0-smoke","provider":"machine0","state":"ready","serverId":"vm-123","host":"%s","sshHost":"%s","labels":{"machine0_name":"crabbox-m0-smoke-deadbeef"}}\n' "$ip" "$ip"
    ;;
  pause) printf 'paused' >"${state}" ;;
  resume) printf 'resumed' >"${state}" ;;
  checkpoint)
    case "\${2:-}" in
      create) touch "${imageState}"; printf 'checkpoint created id=chk_abcdef1234567890 kind=machine0-image state=DRAFT\n' ;;
      inspect) printf '{"providerState":"DRAFT","nextAction":"fork_or_delete"}\n' ;;
      delete) rm -f "${imageState}"; printf 'deleted checkpoint=chk_abcdef1234567890\n' ;;
      list) printf 'null\n' ;;
      *) exit 98 ;;
    esac
    ;;
  stop) rm -f "${state}"; printf 'released lease=cbx_123456789abc machine=crabbox-m0-smoke-deadbeef action=destroy\n' ;;
  list) printf '[]\n' ;;
  claims) printf '{"version":1,"source":"local-claims","claims":[],"problems":[]}\n' ;;
  *) printf 'unexpected crabbox args: %s\n' "$*" >&2; exit 99 ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_MACHINE0_CHECKPOINT_NAME: "m0-checkpoint",
      CRABBOX_LIVE_MACHINE0_KEY: "ci-key",
      CRABBOX_LIVE_MACHINE0_SLUG: "m0-smoke",
      CRABBOX_LIVE_PROVIDERS: "machine0",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-machine0-ok/);
  assert.match(result.stdout, /crabbox-machine0-resumed/);
  assert.doesNotMatch(result.stderr, /Cannot iterate over null/);
  assert.equal(fs.existsSync(state), false);
  assert.equal(fs.existsSync(imageState), false);
  const log = fs.readFileSync(calls, "utf8");
  assert.match(log, /^machine0 whoami --json$/m);
  assert.match(log, /^machine0 sizes --all --json$/m);
  assert.match(log, /^machine0 keys get ci-key --json$/m);
  assert.match(log, /^crabbox warmup --provider machine0 .*--machine0-size medium .*--machine0-image ubuntu-24-04 .*--machine0-region eu .*--machine0-key ci-key .*--machine0-release-policy destroy/m);
  assert.match(log, /^crabbox run --provider machine0 --id m0-smoke --no-sync /m);
  assert.match(log, /^crabbox pause --provider machine0 m0-smoke$/m);
  assert.match(log, /^crabbox resume --provider machine0 m0-smoke$/m);
  assert.match(log, /^crabbox checkpoint create --provider machine0 --id m0-smoke --name m0-checkpoint --mode native --strategy image --wait /m);
  assert.match(log, /^crabbox checkpoint inspect chk_abcdef1234567890 --verify --json$/m);
  assert.match(log, /^crabbox checkpoint delete chk_abcdef1234567890$/m);
  assert.match(log, /^crabbox stop --provider machine0 --machine0-release-policy destroy m0-smoke$/m);
  assert.match(log, /^crabbox claims list --json$/m);
  assert.doesNotMatch(log, /\b(vnc|webvnc|--desktop)\b/);

  const failed = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_MACHINE0_CHECKPOINT: "0",
      CRABBOX_LIVE_MACHINE0_KEY: "ci-key",
      CRABBOX_LIVE_MACHINE0_SLUG: "m0-smoke",
      CRABBOX_LIVE_PROVIDERS: "machine0",
      CRABBOX_LIVE_REPO: repoRoot,
      MACHINE0_FAIL_WARMUP: "1",
    },
    encoding: "utf8",
  });
  assert.equal(failed.status, 42, failed.stdout + failed.stderr);
  assert.equal(fs.existsSync(state), false, "EXIT trap must destroy a partially reported warmup lease");
  const failedLog = fs.readFileSync(calls, "utf8");
  assert.equal(
    (failedLog.match(/^crabbox stop --provider machine0.*m0-smoke$/gm) ?? []).length,
    2,
    failedLog,
  );
});

test("blacksmith live smoke requires an explicit organization", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-blacksmith-missing-org-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const config = path.join(dir, "crabbox.yaml");
  fs.mkdirSync(bin);
  fs.writeFileSync(
    config,
    `blacksmith:
  workflow: .github/workflows/blacksmith-testbox.yml
  job: go
`,
    "utf8",
  );
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_BLACKSMITH_ORG: "",
      CRABBOX_CONFIG: config,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "blacksmith-testbox",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /requires CRABBOX_BLACKSMITH_ORG, blacksmith\.org, or actions\.repo/);
});

test("blacksmith live smoke requires a Testbox workflow before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-blacksmith-workflow-"));
  const repo = path.join(dir, "repo");
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const config = path.join(dir, "crabbox.yaml");
  const workflow = path.join(repo, ".github", "workflows", "ci.yml");
  const log = path.join(dir, "crabbox.log");
  fs.mkdirSync(path.dirname(workflow), { recursive: true });
  fs.mkdirSync(bin);
  fs.writeFileSync(
    workflow,
    `name: CI
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo no-testbox
`,
    "utf8",
  );
  fs.writeFileSync(
    config,
    `blacksmith:
  org: example-org
  workflow: .github/workflows/ci.yml
  job: test
`,
    "utf8",
  );
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${log}"
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: config,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "blacksmith-testbox",
      CRABBOX_LIVE_REPO: repo,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(
    result.stderr,
    /blacksmith-testbox smoke requires \.github\/workflows\/ci\.yml to contain a useblacksmith\/testbox/,
  );
  const calls = fs.existsSync(log) ? fs.readFileSync(log, "utf8") : "";
  assert.doesNotMatch(calls, /^list --provider blacksmith-testbox/m);
  assert.doesNotMatch(calls, /^run --provider blacksmith-testbox/m);
  assert.doesNotMatch(calls, /^stop /m);
});

test("blacksmith live smoke derives organization from actions repo", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-blacksmith-actions-org-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  const config = path.join(dir, "crabbox.yaml");
  fs.mkdirSync(bin);
  fs.writeFileSync(
    config,
    `blacksmith:
  workflow: .github/workflows/blacksmith-testbox.yml
  job: go
actions:
  repo: example-org/my-app
`,
    "utf8",
  );
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  list)
    printf '[]\\n'
    ;;
  run)
    printf 'blacksmith-crabbox-ok\\n'
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_BLACKSMITH_ORG: "",
      CRABBOX_CONFIG: config,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "blacksmith-testbox",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /blacksmith-crabbox-ok/);
  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /run --provider blacksmith-testbox --blacksmith-org example-org/);
});

test("external live smoke accepts declarative lifecycle configuration", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-external-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  const config = path.join(dir, "crabbox.yaml");
  fs.mkdirSync(bin);
  fs.writeFileSync(
    config,
    `provider: external
external:
  lifecycle:
    acquire:
      argv: [devboxctl, new, "{{name}}"]
    list:
      argv: [devboxctl, list]
      output: json-name-array
    release:
      argv: [devboxctl, rm, "{{name}}"]
  connection:
    ssh:
      user: developer
      host: "{{name}}"
`,
    "utf8",
  );

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'external_command=%s args=%s\\n' "\${CRABBOX_EXTERNAL_COMMAND:-}" "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  doctor)
    printf 'ok provider=external\\n'
    ;;
  warmup)
    printf 'provisioning provider=external lease=cbx_123456789abc slug=external-smoke-test\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=external-smoke-test provider=external state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"external-smoke-test","provider":"external","state":"ready"}\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  list)
    printf '[{"id":"cbx_123456789abc","slug":"external-smoke-test","provider":"external","state":"ready"}]\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: config,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "external",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /args=doctor --provider external/);
  assert.match(crabboxCalls, /args=warmup --provider external/);
  assert.match(crabboxCalls, /args=stop --provider external external-smoke-test/);
  assert.doesNotMatch(crabboxCalls, /external_command=[^ \n]+/);
});

test("external live smoke requires configuration before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-external-noconfig-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  const config = path.join(dir, "crabbox.yaml");
  fs.mkdirSync(bin);
  fs.writeFileSync(config, "provider: external\n", "utf8");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
exit 99
`,
  );

  const env = { ...process.env };
  delete env.CRABBOX_EXTERNAL_COMMAND;
  delete env.CRABBOX_LIVE_EXTERNAL_COMMAND;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: config,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "external",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.notEqual(result.status, 0, "expected non-zero exit when external config is missing");
  assert.match(result.stderr, /external command or external\.lifecycle\.acquire configuration/);
  const calls = fs.existsSync(crabboxLog) ? fs.readFileSync(crabboxLog, "utf8") : "";
  assert.equal(calls, "", "no crabbox provider call may be issued when external config is missing");
});

test("default live smoke keeps Morph opt-in", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-default-providers-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  warmup)
    printf 'provisioning provider=test lease=cbx_123456789abc slug=default-smoke-test\\n'
    printf 'provisioned lease=cbx_123456789abc slug=default-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=default-smoke-test provider=test state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"default-smoke-test","provider":"test","state":"ready","serverType":"type","host":"example.test","ready":true,"lastTouchedAt":"2026-06-10T00:00:00Z","expiresAt":"2026-06-10T00:15:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    if [[ "\${CRABBOX_FAKE_ADMIN_FAIL:-0}" == "1" ]]; then
      printf 'admin endpoint unavailable\\n' >&2
      exit 42
    fi
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const env = { ...process.env };
  delete env.CRABBOX_LIVE_PROVIDERS;
  delete env.CRABBOX_MORPH_API_KEY;
  delete env.MORPH_API_KEY;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /warmup --provider aws/);
  assert.match(crabboxCalls, /warmup --provider hetzner/);
  assert.doesNotMatch(crabboxCalls, /--provider morph/);
  assert.doesNotMatch(result.stderr, /CRABBOX_MORPH_API_KEY|MORPH_API_KEY|morph\.apiKey/);

  const azureResult = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "azure",
      CRABBOX_LIVE_AZURE_TYPE: "Standard_D4ads_v6",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });
  assert.equal(azureResult.status, 0, azureResult.stdout + azureResult.stderr);
  const azureCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(azureCalls, /warmup --provider azure --type Standard_D4ads_v6 --ttl 20m --idle-timeout 5m/);

  const failedAudit = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_ADMIN_FAIL: "1",
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_ADMIN_AUDIT: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });
  assert.equal(failedAudit.status, 42, failedAudit.stdout + failedAudit.stderr);
  assert.match(failedAudit.stderr, /error: admin active-lease check failed: admin endpoint unavailable/);
  assert.doesNotMatch(failedAudit.stderr, /unbound variable/);
});

test("apple-vm live smoke rejects an invalid explicit helper binary", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-apple-vm-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const missingHelper = path.join(dir, "missing-helper");
  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "apple-vm",
      CRABBOX_LIVE_APPLE_VM_HELPER: missingHelper,
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /CRABBOX_LIVE_APPLE_VM_HELPER must point to an executable helper/);
  assert.match(result.stderr, new RegExp(missingHelper.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
});

test("apple-container live smoke uses the generic SSH lease lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-apple-container-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  warmup|status|inspect|ssh|cache|run|history|stop)
    if [[ "\${CRABBOX_PROVIDER:-}" != "apple-container" ]]; then
      printf 'missing apple-container provider environment for: %s\\n' "$*" >&2
      exit 97
    fi
    ;;
esac
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  warmup)
    printf 'provisioning provider=apple-container lease=cbx_123456789abc slug=apple-container-smoke-test\\n'
    printf 'provisioned lease=cbx_123456789abc slug=apple-container-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=apple-container-smoke-test provider=apple-container state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"apple-container-smoke-test","provider":"apple-container","state":"ready","serverType":"apple-container","host":"127.0.0.1","ready":true,"lastTouchedAt":"2026-06-11T00:00:00Z","expiresAt":"2026-06-11T00:15:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '%s\\n' "\${CRABBOX_FAKE_CACHE_STATS:-[]}"
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const smoke = (cacheStats) => {
    fs.writeFileSync(crabboxLog, "", "utf8");
    const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
      cwd: repoRoot,
      env: {
        ...process.env,
        PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
        CRABBOX_BIN: fakeCrabbox,
        CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
        CRABBOX_FAKE_CACHE_STATS: cacheStats,
        CRABBOX_FAKE_LOG: crabboxLog,
        CRABBOX_LIVE: "1",
        CRABBOX_LIVE_COORDINATOR: "0",
        CRABBOX_LIVE_PROVIDERS: "apple-container",
        CRABBOX_LIVE_REPO: repoRoot,
      },
      encoding: "utf8",
    });
    return { result, calls: fs.readFileSync(crabboxLog, "utf8") };
  };

  for (const [cacheStats, expected] of [
    ["null", /"items": 0,[\s\S]*"kinds": \[\]/],
    [JSON.stringify([{ kind: "bun" }]), /"items": 1,[\s\S]*"kinds": \[\s*"bun"\s*\]/],
    [JSON.stringify({ entries: 0 }), /"keys": \[\s*"entries"\s*\]/],
  ]) {
    const { result, calls } = smoke(cacheStats);
    assert.equal(result.status, 0, result.stdout + result.stderr);
    assert.match(result.stdout, expected);
    assert.match(result.stdout, /crabbox-live-ok/);
    assert.match(calls, /^run --provider apple-container --id apple-container-smoke-test /m);
    assert.equal((calls.match(/^stop --provider apple-container apple-container-smoke-test$/gm) ?? []).length, 1);
    assert.doesNotMatch(calls, /^history(?: |$)/m);
  }

  for (const cacheStats of [JSON.stringify("not-a-cache-report"), JSON.stringify(42), JSON.stringify(true)]) {
    const { result: malformed, calls } = smoke(cacheStats);
    assert.notEqual(malformed.status, 0, malformed.stdout + malformed.stderr);
    assert.match(malformed.stderr, /cache stats must be null, an array, or an object/);
    assert.match(calls, /^warmup --provider apple-container --ttl 15m --idle-timeout 5m$/m);
    assert.match(calls, /^cache stats --id apple-container-smoke-test --json$/m);
    assert.doesNotMatch(calls, /^run --provider apple-container /m);
    assert.equal((calls.match(/^stop --provider apple-container apple-container-smoke-test$/gm) ?? []).length, 1);
    assert.doesNotMatch(calls, /^history(?: |$)/m);
  }
});

test("local-container live smoke uses the generic SSH lease lifecycle", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-local-container-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  const progressAck = path.join(dir, "progress-ack");
  fs.mkdirSync(bin);
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  warmup|status|inspect|ssh|cache|run|history|stop)
    if [[ "\${CRABBOX_PROVIDER:-}" != "local-container" ]]; then
      printf 'missing local-container provider environment for: %s\\n' "$*" >&2
      exit 97
    fi
    ;;
esac
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  warmup)
    printf 'provisioning provider=local-container lease=cbx_123456789abc slug=local-container-smoke-test\\n'
    for i in {1..200}; do
      [[ -f "\${CRABBOX_PROGRESS_ACK:?}" ]] && break
      sleep 0.05
    done
    [[ -f "\${CRABBOX_PROGRESS_ACK:?}" ]] || exit 92
    printf 'provisioned lease=cbx_123456789abc slug=local-container-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=local-container-smoke-test provider=local-container state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"local-container-smoke-test","provider":"local-container","state":"ready","serverType":"local-container","host":"127.0.0.1","ready":true,"lastTouchedAt":"2026-06-11T00:00:00Z","expiresAt":"2026-06-11T00:15:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = await new Promise((resolve, reject) => {
    const child = spawn("bash", ["scripts/live-smoke.sh"], {
      cwd: repoRoot,
      env: {
        ...process.env,
        PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
        CRABBOX_BIN: fakeCrabbox,
        CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
        CRABBOX_FAKE_LOG: crabboxLog,
        CRABBOX_PROGRESS_ACK: progressAck,
        CRABBOX_LIVE: "1",
        CRABBOX_LIVE_COORDINATOR: "0",
        CRABBOX_LIVE_PROVIDERS: "local-container",
        CRABBOX_LIVE_REPO: repoRoot,
      },
      timeout: 15000,
    });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => {
      stdout += chunk;
      if (stdout.includes("provisioning provider=local-container") && !fs.existsSync(progressAck)) {
        fs.writeFileSync(progressAck, "progress observed before warmup completed");
      }
    });
    child.stderr.on("data", (chunk) => {
      stderr += chunk;
    });
    child.on("error", reject);
    child.on("close", (status) => resolve({ status, stdout, stderr }));
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  assert.equal((result.stdout.match(/provisioning provider=local-container/g) ?? []).length, 1);
  const calls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(calls, /^warmup --provider local-container --ttl 15m --idle-timeout 5m$/m);
  for (const command of ["status", "inspect", "ssh", "cache", "run", "stop"]) {
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  }
  assert.doesNotMatch(calls, /^history(?: |$)/m);
});

for (const failStep of ["warmup", "inspect", "run"]) {
  test(`generic coordinatorless smoke preserves ${failStep} failure and cleanup`, () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-cleanup-failure-"));
    const fakeCrabbox = path.join(dir, "crabbox");
    const crabboxLog = path.join(dir, "crabbox.log");
    writeExecutable(
      fakeCrabbox,
      `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
if [[ "$1" == "\${CRABBOX_FAIL_STEP:?}" ]]; then
  printf 'forced %s failure\\n' "$1" >&2
  exit 42
fi
case "$1" in
  warmup)
    printf 'provisioned lease=cbx_123456789abc slug=cleanup-failure state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=cleanup-failure state=ready\\n'
    ;;
  inspect)
    printf '{}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    exit 98
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
    );

    const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
      cwd: repoRoot,
      env: {
        ...process.env,
        CRABBOX_BIN: fakeCrabbox,
        CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
        CRABBOX_FAKE_LOG: crabboxLog,
        CRABBOX_FAIL_STEP: failStep,
        CRABBOX_LIVE: "1",
        CRABBOX_LIVE_COORDINATOR: "0",
        CRABBOX_LIVE_PROVIDERS: "local-container",
        CRABBOX_LIVE_REPO: repoRoot,
      },
      encoding: "utf8",
    });

    assert.equal(result.status, 42, result.stdout + result.stderr);
    const calls = fs.readFileSync(crabboxLog, "utf8");
    assert.match(result.stdout + result.stderr, new RegExp(`forced ${failStep} failure`));
    if (failStep === "warmup") {
      assert.doesNotMatch(calls, /^(?:status|inspect|run|stop) /m);
    } else {
      assert.match(calls, /^inspect --provider local-container /m);
      assert.match(calls, /^stop --provider local-container cleanup-failure$/m);
    }
  });
}

test("docker-sandbox live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-docker-sandbox-dispatch-"));
  const bin = path.join(dir, "bin");
  const tempRepo = path.join(dir, "repo");
  const crabboxLog = path.join(dir, "crabbox.log");
  const slugFile = path.join(dir, "slug.txt");
  fs.mkdirSync(bin);
  fs.mkdirSync(tempRepo);

  writeExecutable(
    path.join(bin, "go"),
    `#!/usr/bin/env bash
set -euo pipefail
out=""
while [[ "$#" -gt 0 ]]; do
  if [[ "$1" == "-o" ]]; then
    out="$2"
    shift 2
    continue
  fi
  shift
done
mkdir -p "$(dirname "$out")"
cat >"$out" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${crabboxLog}"
case "$1" in
  doctor)
    printf 'ok      sbx_version provider=docker-sandbox version=sbx client fake\n'
    ;;
  warmup)
    printf '%s\n' "$5" >"${slugFile}"
    ;;
  run)
    printf 'crabbox-docker-sandbox-ok\n'
    ;;
  list)
    slug="$(cat "${slugFile}")"
    printf '[{"name":"sandbox","labels":{"slug":"%s"}}]\n' "$slug"
    ;;
  stop)
    printf 'stopped %s\n' "\${*: -1}"
    ;;
  *)
    printf 'unexpected crabbox args: %s\n' "$*" >&2
    exit 99
    ;;
esac
SCRIPT
chmod +x "$out"
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: tempRepo,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "docker-sandbox",
      CRABBOX_LIVE_REPO: tempRepo,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_sbx_smoke_passed/);
  assert.match(result.stdout, /cleanup=complete/);
  const calls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(calls, /^doctor --provider docker-sandbox$/m);
  assert.match(calls, /^warmup --provider docker-sandbox --slug docker-sandbox-smoke-\d{14}-\d+ --keep$/m);
  assert.match(calls, /^run --provider docker-sandbox --id docker-sandbox-smoke-\d{14}-\d+ -- echo ok$/m);
  assert.match(calls, /^run --provider docker-sandbox --id docker-sandbox-smoke-\d{14}-\d+ -- pwd$/m);
  assert.match(calls, /^list --provider docker-sandbox --json$/m);
  assert.match(calls, /^stop --provider docker-sandbox docker-sandbox-smoke-\d{14}-\d+$/m);
});

test("smolvm live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-smolvm-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  const state = path.join(dir, "lease.state");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
case "$1" in
  run)
    if [[ "$*" == *"SMOLVM_SMOKE_V1_OK"* ]]; then
      requested_slug=""
      while [[ "$#" -gt 0 ]]; do
        case "$1" in
          --slug)
            requested_slug="\${2:-}"
            shift 2
            ;;
          *)
            shift
            ;;
        esac
      done
      printf '%s\\n' "$requested_slug" >"${state}"
      printf 'SMOLVM_SMOKE_V1_OK\\n'
      printf '{"provider":"smolvm","leaseId":"cbx_test"}\\n' >&2
    elif [[ "$*" == *"SMOLVM_SMOKE_V2_OK"* ]]; then
      test -f "${state}"
      printf 'SMOLVM_SMOKE_V2_OK\\n'
      printf '{"provider":"smolvm","leaseId":"cbx_test"}\\n' >&2
    elif [[ "$*" == *"SMOLVM_SMOKE_EXIT_23"* ]]; then
      test -f "${state}"
      printf 'SMOLVM_SMOKE_EXIT_23\\n'
      exit 23
    else
      printf 'unexpected run command\\n' >&2
      exit 64
    fi
    ;;
  status)
    test -f "${state}"
    printf '{"id":"cbx_test","slug":"%s","provider":"smolvm","state":"running"}\\n' "$(cat "${state}")"
    ;;
  list)
    if [[ -f "${state}" ]]; then
      printf '[{"Provider":"smolvm","slug":"%s","state":"running"}]\\n' "$(cat "${state}")"
    else
      printf '[]\\n'
    fi
    ;;
  doctor)
    printf '{"ok":true,"provider":"smolvm"}\\n'
    ;;
  stop)
    rm -f "${state}"
    ;;
  *)
    printf 'unexpected command %s\\n' "$1" >&2
    exit 64
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "smolvm",
      CRABBOX_SMOLVM_API_KEY: "smk_test",
      CRABBOX_SMOLVM_CLEANUP_RETRY_DELAY_SECONDS: "0",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_smolvm_smoke_passed/);
  assert.equal(fs.existsSync(state), false);
  const seen = fs.readFileSync(calls, "utf8");
  assert.match(seen, /^run --provider smolvm --keep --slug smolvm-live-smoke-/m);
  assert.match(seen, /^status --provider smolvm --id smolvm-live-smoke-.* --wait --json$/m);
  assert.match(seen, /^doctor --provider smolvm --json$/m);
  assert.match(seen, /^run --provider smolvm --id smolvm-live-smoke-.* --no-sync -- /m);
  assert.match(seen, /^stop --provider smolvm smolvm-live-smoke-/m);
});

test("superserve live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-superserve-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  const state = path.join(dir, "lease.state");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
case "$1" in
  doctor)
    printf '{"ok":true,"provider":"superserve"}\\n'
    ;;
  run)
    if [[ "$*" == *"SUPERSERVE_SMOKE_V1_OK"* ]]; then
      requested_slug=""
      while [[ "$#" -gt 0 ]]; do
        case "$1" in
          --slug)
            requested_slug="\${2:-}"
            shift 2
            ;;
          *)
            shift
            ;;
        esac
      done
      printf '%s\\n' "$requested_slug" >"${state}"
      printf 'SUPERSERVE_SMOKE_STDOUT\\n'
      printf 'SUPERSERVE_SMOKE_STDERR\\n' >&2
      printf 'SUPERSERVE_SMOKE_V1_OK\\n'
      printf '{"provider":"superserve","leaseId":"ssbx_test"}\\n' >&2
    elif [[ "$*" == *"SUPERSERVE_SMOKE_V2_OK"* ]]; then
      test -f "${state}"
      printf 'SUPERSERVE_SMOKE_V2_OK\\n'
      printf '{"provider":"superserve","leaseId":"ssbx_test"}\\n' >&2
    elif [[ "$*" == *"SUPERSERVE_SMOKE_EXIT_23"* ]]; then
      test -f "${state}"
      printf 'SUPERSERVE_SMOKE_EXIT_23\\n'
      exit 23
    else
      printf 'unexpected run command\\n' >&2
      exit 64
    fi
    ;;
  status)
    test -f "${state}"
    printf '{"id":"ssbx_test","slug":"%s","provider":"superserve","state":"running"}\\n' "$(cat "${state}")"
    ;;
  list)
    if [[ -f "${state}" ]]; then
      printf '[{"provider":"superserve","slug":"%s","state":"running"}]\\n' "$(cat "${state}")"
    else
      printf '[]\\n'
    fi
    ;;
  stop)
    rm -f "${state}"
    ;;
  *)
    printf 'unexpected command %s\\n' "$1" >&2
    exit 64
    ;;
esac
`,
  );

  const apiKey = "ss_live_fake_value";
  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "superserve",
      CRABBOX_SUPERSERVE_API_KEY: apiKey,
      CRABBOX_SUPERSERVE_CLEANUP_RETRY_DELAY_SECONDS: "0",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_superserve_smoke_passed/);
  assert.match(result.stdout, /cleanup=confirmed provider=superserve slug=ss-live-/);
  assert.doesNotMatch(result.stdout + result.stderr, new RegExp(apiKey));
  assert.equal(fs.existsSync(state), false);
  const seen = fs.readFileSync(calls, "utf8");
  assert.match(seen, /^doctor --provider superserve --json$/m);
  assert.match(seen, /^run --provider superserve --keep --slug ss-live-/m);
  assert.match(seen, /^status --provider superserve --id ss-live-.* --wait --json$/m);
  assert.match(seen, /^run --provider superserve --id ss-live-.* --no-sync -- /m);
  assert.match(seen, /^stop --provider superserve ss-live-/m);
});

test("vercel-sandbox live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-vercel-sandbox-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const fakeSandbox = path.join(dir, "sandbox");
  const calls = path.join(dir, "calls.log");
  const state = path.join(dir, "lease.state");
  const remoteStopped = path.join(dir, "remote-stopped.state");

  writeExecutable(
    fakeSandbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'sandbox %s\\n' "$*" >>"${calls}"
case "\${1:-}" in
  --help)
    printf 'sandbox help\\n'
    ;;
  list)
    if [[ -f "${remoteStopped}" && "\${FAKE_SANDBOX_STALE_LIST:-0}" == "1" ]]; then
      printf 'NAME STATUS\\n'
      printf 'test stopped\\n'
    else
      printf 'No sandboxes found\\n'
    fi
    ;;
  stop)
    : >"${remoteStopped}"
    printf 'Stopped %s\\n' "\${*: -1}"
    ;;
  rm)
    rm -f "${remoteStopped}"
    printf 'Removed %s\\n' "\${*: -1}"
    ;;
  *)
    printf 'unexpected sandbox command %s\\n' "\${1:-}" >&2
    exit 64
    ;;
esac
`,
  );

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'crabbox %s\\n' "$*" >>"${calls}"
case "$1" in
  doctor)
    printf '{"ok":true,"provider":"vercel-sandbox"}\\n'
    ;;
  run)
    if [[ "$*" == *"VERCEL_SANDBOX_SMOKE_V1_OK"* ]]; then
      requested_slug=""
      while [[ "$#" -gt 0 ]]; do
        case "$1" in
          --slug)
            requested_slug="\${2:-}"
            shift 2
            ;;
          *)
            shift
            ;;
        esac
      done
      printf '%s\\n' "$requested_slug" >"${state}"
      printf 'VERCEL_SANDBOX_SMOKE_STDOUT\\n'
      printf 'VERCEL_SANDBOX_SMOKE_STDERR\\n' >&2
      printf 'VERCEL_SANDBOX_SMOKE_V1_OK\\n'
      printf '{"provider":"vercel-sandbox","leaseId":"vsbx_test"}\\n' >&2
    elif [[ "$*" == *"VERCEL_SANDBOX_SMOKE_V2_OK"* ]]; then
      test -f "${state}"
      printf 'VERCEL_SANDBOX_SMOKE_V2_OK\\n'
      printf '{"provider":"vercel-sandbox","leaseId":"vsbx_test"}\\n' >&2
    elif [[ "$*" == *"VERCEL_SANDBOX_STREAM_START"* ]]; then
      test -f "${state}"
      printf 'VERCEL_SANDBOX_STREAM_START\\n'
      sleep 0.3
      printf 'VERCEL_SANDBOX_STREAM_END\\n'
    elif [[ "$*" == *"VERCEL_SANDBOX_SMOKE_EXIT_23"* ]]; then
      test -f "${state}"
      printf 'VERCEL_SANDBOX_SMOKE_EXIT_23\\n'
      exit 23
    else
      printf 'unexpected run command\\n' >&2
      exit 64
    fi
    ;;
  status)
    test -f "${state}"
    printf '{"id":"vsbx_test","slug":"%s","provider":"vercel-sandbox","state":"running"}\\n' "$(cat "${state}")"
    ;;
  list)
    if [[ -f "${state}" ]]; then
      printf '[{"provider":"vercel-sandbox","slug":"%s","state":"running"}]\\n' "$(cat "${state}")"
    else
      printf '[]\\n'
    fi
    ;;
  stop)
    rm -f "${state}"
    ;;
  *)
    printf 'unexpected command %s\\n' "$1" >&2
    exit 64
    ;;
esac
`,
  );

  const authValue = "vercel_fake_redaction_value";
  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${dir}${path.delimiter}${process.env.PATH}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "vercel-sandbox",
      CRABBOX_VERCEL_SANDBOX_AUTH_TOKEN: authValue,
      CRABBOX_VERCEL_SANDBOX_CLEANUP_RETRY_DELAY_SECONDS: "0",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_vercel_sandbox_smoke_passed/);
  assert.match(result.stdout, /session_stop=confirmed provider=vercel-sandbox sandbox=test/);
  assert.match(result.stdout, /streaming=confirmed provider=vercel-sandbox sandbox=test/);
  assert.match(result.stdout, /cleanup=confirmed provider=vercel-sandbox slug=vs-live-.* sandbox=test/);
  assert.doesNotMatch(result.stdout + result.stderr, new RegExp(authValue));
  assert.equal(fs.existsSync(state), false);
  const seen = fs.readFileSync(calls, "utf8");
  assert.match(seen, /^sandbox --help$/m);
  assert.match(seen, /^sandbox list --all --limit 1$/m);
  assert.match(seen, /^crabbox doctor --provider vercel-sandbox --json$/m);
  assert.match(seen, /^crabbox run --provider vercel-sandbox --keep --slug vs-live-/m);
  assert.match(seen, /^crabbox status --provider vercel-sandbox --id vs-live-.* --wait --json$/m);
  assert.match(seen, /^sandbox stop test$/m);
  assert.match(seen, /^crabbox run --provider vercel-sandbox --id vs-live-.*VERCEL_SANDBOX_SMOKE_V2_OK/m);
  assert.match(seen, /^crabbox run --provider vercel-sandbox --id vs-live-.*VERCEL_SANDBOX_STREAM_START/m);
  assert.match(seen, /^crabbox run --provider vercel-sandbox --id vs-live-.* --no-sync -- /m);
  assert.match(seen, /^crabbox stop --provider vercel-sandbox vs-live-/m);
  assert.match(seen, /^sandbox list --all --name-prefix test --sort-by name --limit 50$/m);
});

test("linode live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-linode-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  const slugFile = path.join(dir, "slug.txt");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
if [[ "\${LINODE_TOKEN:-}" != "linode_fake_value" ]]; then
  printf 'missing Linode auth\\n' >&2
  exit 91
fi
case "$1" in
  doctor)
    printf 'auth=ready control_plane=ready inventory=ready api=list mutation=false leases=0 runtime=unchecked default_type=g6-standard-1 region=us-ord image=linode/ubuntu24.04\\n'
    ;;
  list)
    slug="$(cat "${slugFile}" 2>/dev/null || true)"
    if [[ -z "$slug" || -f "${slugFile}.stopped" ]]; then
      printf '[]\\n'
    else
      printf '[{"labels":{"slug":"%s"}}]\\n' "$slug"
    fi
    ;;
  warmup)
    requested_slug=""
    while [[ "$#" -gt 0 ]]; do
      case "$1" in
        --slug)
          requested_slug="\${2:-}"
          shift 2
          ;;
        *)
          shift
          ;;
      esac
    done
    printf '%s\\n' "$requested_slug" >"${slugFile}"
    ;;
  status)
    printf 'status=ready\\n'
    ;;
  run)
    printf 'ok\\n'
    ;;
  stop)
    printf stopped >"${slugFile}.stopped"
    ;;
  cleanup)
    printf 'skip server id=none name=none reason=missing labels\\n'
    ;;
  *)
    printf 'unexpected args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "linode",
      LINODE_TOKEN: "linode_fake_value",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_linode_smoke_passed slug=linode-smoke-/);
  assert.doesNotMatch(result.stdout + result.stderr, /linode_fake_value/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen[0], "doctor --provider linode");
  assert.equal(seen[1], "list --provider linode --json");
  assert.match(seen[2], /^warmup --provider linode --slug linode-smoke-\d{14}-\d+ --keep --type g6-standard-1 --ttl 20m --idle-timeout 5m$/);
  assert.match(seen[3], /^status --provider linode --id linode-smoke-\d{14}-\d+ --wait --wait-timeout 300s$/);
  assert.match(seen[4], /^run --provider linode --id linode-smoke-\d{14}-\d+ --no-sync -- echo ok$/);
  assert.equal(seen[5], "list --provider linode --json");
  assert.match(seen[6], /^stop --provider linode linode-smoke-\d{14}-\d+$/);
  assert.equal(seen[7], "cleanup --provider linode --dry-run");
  assert.equal(seen[8], "list --provider linode --json");
});

test("RunPod live smoke dispatches to the provider-specific script", () => {
  const script = fs.readFileSync(path.join(repoRoot, "scripts", "live-smoke.sh"), "utf8");
  assert.match(
    script,
    /if has_provider runpod \|\| has_provider run-pod \|\| has_provider runpodio; then\n  "\$root\/scripts\/live-runpod-smoke\.sh"\nfi/,
  );
});

test("boxd live smoke requires a bxd_ API key without legacy-token fallback", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-boxd-no-key-"));
  const marker = path.join(dir, "vendor-cli-ran");
  writeExecutable(path.join(dir, "boxd"), `#!/bin/sh\ntouch ${marker}\nexit 99\n`);
  const result = spawnSync("bash", [path.join(repoRoot, "scripts/live-smoke.sh")], {
    cwd: repoRoot,
    env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, CRABBOX_CONFIG: path.join(dir, "missing.yaml"),
      CRABBOX_BOXD_API_KEY: "", BOXD_API_KEY: "", CRABBOX_BOXD_TOKEN: "fixture-legacy-session", CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0", CRABBOX_LIVE_PROVIDERS: "boxd", CRABBOX_LIVE_REPO: dir },
    encoding: "utf8",
  });
  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /set BOXD_API_KEY or CRABBOX_BOXD_API_KEY/);
  assert.equal(fs.existsSync(marker), false);
});

for (const failure of [false, true]) {
  test(`boxd live smoke verifies independent inventory on ${failure ? "failure" : "success"}`, () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-boxd-api-"));
    const calls = path.join(dir, "calls.log");
    writeExecutable(path.join(dir, "python3"), `#!/usr/bin/env bash
printf 'inventory:%s\\n' "$2" >> '${calls}'
[[ "$2" == snapshot ]] && printf '{"machines":[]}\\n'
exit 0
`);
    writeExecutable(path.join(dir, "crabbox"), `#!/usr/bin/env bash
printf 'crabbox:%s api=%s org=%s\\n' "$*" "$CRABBOX_BOXD_API_URL" "$CRABBOX_BOXD_ORG" >> '${calls}'
case "$1" in
warmup) printf 'lease=cbx_123456789abc slug=boxd-smoke\\n' ;;
inspect) printf '{}\\n' ;;
run) [[ "$*" == *'exit 37'* ]] && exit 37; ${failure ? "exit 19" : "exit 0"} ;;
esac
exit 0
`);
    const result = spawnSync("bash", [path.join(repoRoot, "scripts/live-smoke.sh")], {
      cwd: repoRoot,
      env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, CRABBOX_BIN: path.join(dir, "crabbox"),
        CRABBOX_CONFIG: path.join(dir, "missing.yaml"), CRABBOX_BOXD_API_KEY: "bxd_fixtureSecretfixtureSecretfixtureSecretf0", BOXD_API_KEY: "",
        CRABBOX_BOXD_API_URL: "", CRABBOX_BOXD_ORG: "", CRABBOX_LIVE: "1", CRABBOX_LIVE_COORDINATOR: "0",
        CRABBOX_LIVE_PROVIDERS: "boxd", CRABBOX_LIVE_REPO: dir },
      encoding: "utf8",
    });
    assert.equal(result.status, failure ? 19 : 0, result.stdout + result.stderr);
    const seen = fs.readFileSync(calls, "utf8");
    assert.match(seen, /inventory:snapshot/);
    assert.match(seen, /inventory:verify/);
    assert.match(seen, /crabbox:stop cbx_123456789abc /);
    assert.doesNotMatch(seen, /crabbox:stop boxd-smoke/);
    assert.match(seen, /api=https:\/\/app\.boxd\.sh org=/);
    assert.doesNotMatch(seen + result.stdout + result.stderr, /fixtureSecret/);
    if (!failure) assert.match(seen, /exit 37/);
  });
}

test("boxd live smoke does not delete a preexisting slug after failed acquisition", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-boxd-collision-"));
  const calls = path.join(dir, "calls.log");
  writeExecutable(path.join(dir, "python3"), `#!/usr/bin/env bash
printf 'inventory:%s\\n' "$2" >> '${calls}'
[[ "$2" == snapshot ]] && printf '{"machines":[{"id":"existing","name":"preexisting"}]}\\n'
exit 0
`);
  writeExecutable(path.join(dir, "crabbox"), `#!/usr/bin/env bash
printf 'crabbox:%s\\n' "$*" >> '${calls}'
if [[ "$1" == warmup ]]; then
  printf 'slug is already claimed\\n' >&2
  exit 4
fi
exit 0
`);
  const result = spawnSync("bash", [path.join(repoRoot, "scripts/live-smoke.sh")], {
    cwd: repoRoot,
    env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, CRABBOX_BIN: path.join(dir, "crabbox"),
      CRABBOX_CONFIG: path.join(dir, "missing.yaml"), CRABBOX_BOXD_API_KEY: "bxd_fixtureSecretfixtureSecretfixtureSecretf0", BOXD_API_KEY: "",
      CRABBOX_BOXD_API_URL: "", CRABBOX_BOXD_ORG: "", CRABBOX_LIVE: "1", CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "boxd", CRABBOX_LIVE_REPO: dir, CRABBOX_LIVE_BOXD_SLUG: "preexisting" },
    encoding: "utf8",
  });
  assert.equal(result.status, 1, result.stdout + result.stderr);
  const seen = fs.readFileSync(calls, "utf8");
  assert.match(seen, /warmup --keep=false --slug preexisting/);
  assert.match(seen, /inventory:verify/);
  assert.doesNotMatch(seen, /crabbox:stop/);
});

test("vultr live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-vultr-dispatch-"));
  const bin = path.join(dir, "bin");
  const calls = path.join(dir, "calls.log");
  const slugFile = path.join(dir, "slug.txt");
  const realPython = spawnSync("sh", ["-c", "command -v python3"], { encoding: "utf8" }).stdout.trim();
  assert.ok(realPython, "python3 is required for Vultr dispatch smoke");
  fs.mkdirSync(bin);

  writeExecutable(
    path.join(bin, "python3"),
    `#!/usr/bin/env bash
if [[ "$*" == *"urllib.request"* ]]; then
  exit 1
fi
exec ${JSON.stringify(realPython)} "$@"
`,
  );

  writeExecutable(
    path.join(bin, "go"),
    `#!/usr/bin/env bash
set -euo pipefail
out=""
while [[ "$#" -gt 0 ]]; do
  if [[ "$1" == "-o" ]]; then
    out="$2"
    shift 2
    continue
  fi
  shift
done
mkdir -p "$(dirname "$out")"
cat >"$out" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
if [[ "\${VULTR_API_KEY:-}" != "vultr_fake_value" ]]; then
  printf 'missing Vultr auth\\n' >&2
  exit 91
fi
case "$1" in
  doctor)
    printf 'auth=ready control_plane=ready inventory=ready api=list mutation=false leases=0 runtime=unchecked default_type=vc2-1c-1gb region=ewr user_scheme=root\\n'
    ;;
  list)
    slug="$(cat "${slugFile}" 2>/dev/null || true)"
    if [[ -z "$slug" || -f "${slugFile}.stopped" ]]; then
      printf '[]\\n'
    else
      printf '[{"labels":{"slug":"%s"}}]\\n' "$slug"
    fi
    ;;
  warmup)
    requested_slug=""
    while [[ "$#" -gt 0 ]]; do
      case "$1" in
        --slug)
          requested_slug="\${2:-}"
          shift 2
          ;;
        *)
          shift
          ;;
      esac
    done
    printf '%s\\n' "$requested_slug" >"${slugFile}"
    ;;
  status)
    printf 'status=ready\\n'
    ;;
  run)
    printf 'ok\\n'
    ;;
  stop)
    printf stopped >"${slugFile}.stopped"
    ;;
  cleanup)
    printf 'skip server id=none name=none reason=missing labels\\n'
    ;;
  *)
    printf 'unexpected args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
SCRIPT
chmod +x "$out"
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: dir,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "vultr",
      VULTR_API_KEY: "vultr_fake_value",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_vultr_smoke_passed slug=vultr-smoke-/);
  assert.doesNotMatch(result.stdout + result.stderr, /vultr_fake_value/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen[0], "doctor --provider vultr");
  assert.equal(seen[1], "list --provider vultr --json");
  assert.match(seen[2], /^warmup --provider vultr --slug vultr-smoke-\d{14}-\d+ --keep --type vc2-1c-1gb --ttl 20m --idle-timeout 5m$/);
  assert.match(seen[3], /^status --provider vultr --id vultr-smoke-\d{14}-\d+ --wait --wait-timeout 300s$/);
  assert.match(seen[4], /^run --provider vultr --id vultr-smoke-\d{14}-\d+ --no-sync -- echo ok$/);
  assert.equal(seen[5], "list --provider vultr --json");
  assert.match(seen[6], /^stop --provider vultr vultr-smoke-\d{14}-\d+$/);
  assert.equal(seen[7], "cleanup --provider vultr --dry-run");
  assert.equal(seen[8], "list --provider vultr --json");
});

test("digitalocean live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-digitalocean-dispatch-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const fakePython = path.join(bin, "python3");
  const calls = path.join(dir, "calls.log");
  const slugFile = path.join(dir, "slug.txt");
  const realPython = spawnSync("sh", ["-c", "command -v python3"], { encoding: "utf8" }).stdout.trim();
  assert.ok(realPython, "python3 is required for DigitalOcean dispatch smoke");
  fs.mkdirSync(bin);

  writeExecutable(
    fakePython,
    `#!/usr/bin/env bash
if [[ "$*" == *"/account/keys"* ]]; then
  printf '[]\\n'
  exit 0
fi
if [[ "$*" == *"urllib.request"* ]]; then
  exit 1
fi
exec ${JSON.stringify(realPython)} "$@"
`,
  );

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
if [[ "\${DIGITALOCEAN_TOKEN:-}" != "digitalocean_fake_value" ]]; then
  printf 'missing DigitalOcean auth\\n' >&2
  exit 91
fi
case "$1" in
  doctor)
    printf 'auth=ready control_plane=ready inventory=ready api=list mutation=false leases=0 runtime=unchecked default_type=s-1vcpu-1gb region=nyc3 image=ubuntu-24-04-x64\\n'
    ;;
  list)
    slug="$(cat "${slugFile}" 2>/dev/null || true)"
    if [[ -z "$slug" || -f "${slugFile}.stopped" ]]; then
      printf '[]\\n'
    else
      printf '[{"labels":{"slug":"%s"}}]\\n' "$slug"
    fi
    ;;
  warmup)
    requested_slug=""
    while [[ "$#" -gt 0 ]]; do
      case "$1" in
        --slug)
          requested_slug="\${2:-}"
          shift 2
          ;;
        *)
          shift
          ;;
      esac
    done
    printf '%s\\n' "$requested_slug" >"${slugFile}"
    ;;
  status)
    printf 'status=ready\\n'
    ;;
  run)
    printf 'ok\\n'
    ;;
  stop)
    printf stopped >"${slugFile}.stopped"
    ;;
  cleanup)
    printf 'skip server id=none name=none reason=missing labels\\n'
    ;;
  *)
    printf 'unexpected args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "digitalocean",
      DIGITALOCEAN_TOKEN: "digitalocean_fake_value",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_digitalocean_smoke_passed slug=digitalocean-smoke-/);
  assert.doesNotMatch(result.stdout + result.stderr, /digitalocean_fake_value/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen[0], "doctor --provider digitalocean");
  assert.equal(seen[1], "list --provider digitalocean --json");
  assert.match(seen[2], /^warmup --provider digitalocean --slug digitalocean-smoke-\d{14}-\d+ --keep --type s-1vcpu-1gb --ttl 20m --idle-timeout 5m$/);
  assert.match(seen[3], /^status --provider digitalocean --id digitalocean-smoke-\d{14}-\d+ --wait --wait-timeout 300s$/);
  assert.match(seen[4], /^run --provider digitalocean --id digitalocean-smoke-\d{14}-\d+ --no-sync -- echo ok$/);
  assert.equal(seen[5], "list --provider digitalocean --json");
  assert.match(seen[6], /^stop --provider digitalocean digitalocean-smoke-\d{14}-\d+$/);
  assert.equal(seen[7], "cleanup --provider digitalocean --dry-run");
  assert.equal(seen[8], "list --provider digitalocean --json");
});

test("nebius live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-nebius-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  const slugFile = path.join(dir, "slug.txt");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
case "$1" in
  doctor)
    printf 'auth=ready control_plane=ready inventory=ready leases=0 runtime=unchecked\\n'
    ;;
  list)
    slug="$(cat "${slugFile}" 2>/dev/null || true)"
    if [[ -z "$slug" || -f "${slugFile}.stopped" ]]; then
      printf '[]\\n'
    else
      printf '[{"labels":{"crabbox_slug":"%s"},"provider":"nebius"}]\\n' "$slug"
    fi
    ;;
  warmup)
    requested_slug=""
    while [[ "$#" -gt 0 ]]; do
      case "$1" in
        --slug)
          requested_slug="\${2:-}"
          shift 2
          ;;
        *)
          shift
          ;;
      esac
    done
    printf '%s\\n' "$requested_slug" >"${slugFile}"
    ;;
  status)
    printf 'status=ready\\n'
    ;;
  run)
    printf 'ok\\n'
    ;;
  stop)
    printf stopped >"${slugFile}.stopped"
    ;;
  cleanup)
    printf 'skip nebius instance id=none name=none reason=missing labels\\n'
    ;;
  *)
    printf 'unexpected args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "nebius",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_nebius_smoke_passed slug=nebius-smoke-/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen[0], "doctor --provider nebius");
  assert.equal(seen[1], "list --provider nebius --json");
  assert.match(seen[2], /^warmup --provider nebius --slug nebius-smoke-\d+-\d+-[0-9a-f]{8} --keep --ttl 20m --idle-timeout 5m$/);
  assert.match(seen[3], /^status --provider nebius --id nebius-smoke-\d+-\d+-[0-9a-f]{8} --wait --wait-timeout 300s$/);
  assert.match(seen[4], /^run --provider nebius --id nebius-smoke-\d+-\d+-[0-9a-f]{8} --no-sync -- echo ok$/);
  assert.equal(seen[5], "list --provider nebius --json");
  assert.match(seen[6], /^stop --provider nebius nebius-smoke-\d+-\d+-[0-9a-f]{8}$/);
  assert.equal(seen[7], "cleanup --provider nebius --dry-run");
  assert.equal(seen[8], "list --provider nebius --json");
});

test("ovh live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-ovh-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  const slugFile = path.join(dir, "slug.txt");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
if [[ "\${OVH_APPLICATION_KEY:-}" != "ovh_app_fake" || "\${OVH_APPLICATION_SECRET:-}" != "ovh_secret_fake" || "\${OVH_CONSUMER_KEY:-}" != "ovh_consumer_fake" ]]; then
  printf 'missing OVH auth\\n' >&2
  exit 91
fi
case "$1" in
  doctor)
    printf 'auth=ready control_plane=ready inventory=ready mutation=false leases=0 endpoint=https://api.us.ovhcloud.com/1.0 region=BHS5 image=Ubuntu 24.04 flavor=b3-8\\n'
    ;;
  list)
    slug="$(cat "${slugFile}" 2>/dev/null || true)"
    if [[ -z "$slug" || -f "${slugFile}.stopped" ]]; then
      printf '[]\\n'
    else
      printf '[{"labels":{"slug":"%s"},"provider":"ovh"}]\\n' "$slug"
    fi
    ;;
  warmup)
    requested_slug=""
    while [[ "$#" -gt 0 ]]; do
      case "$1" in
        --slug)
          requested_slug="\${2:-}"
          shift 2
          ;;
        *)
          shift
          ;;
      esac
    done
    printf '%s\\n' "$requested_slug" >"${slugFile}"
    ;;
  status)
    printf 'status=ready\\n'
    ;;
  run)
    printf 'ok\\n'
    ;;
  stop)
    printf stopped >"${slugFile}.stopped"
    ;;
  cleanup)
    printf 'skip server id=none name=none reason=missing labels\\n'
    ;;
  *)
    printf 'unexpected args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "ovh",
      OVH_APPLICATION_KEY: "ovh_app_fake",
      OVH_APPLICATION_SECRET: "ovh_secret_fake",
      OVH_CONSUMER_KEY: "ovh_consumer_fake",
      CRABBOX_OVH_PROJECT_ID: "project-test",
      CRABBOX_OVH_REGION: "BHS5",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_ovh_smoke_passed slug=ovh-smoke-/);
  assert.doesNotMatch(result.stdout + result.stderr, /ovh_secret_fake|ovh_consumer_fake/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen[0], "doctor --provider ovh");
  assert.equal(seen[1], "list --provider ovh --json");
  assert.match(seen[2], /^warmup --provider ovh --slug ovh-smoke-\d{14}-\d+ --keep --type b3-8 --ttl 20m --idle-timeout 5m$/);
  assert.match(seen[3], /^status --provider ovh --id ovh-smoke-\d{14}-\d+ --wait --wait-timeout 300s$/);
  assert.match(seen[4], /^run --provider ovh --id ovh-smoke-\d{14}-\d+ --no-sync -- echo ok$/);
  assert.equal(seen[5], "list --provider ovh --json");
  assert.match(seen[6], /^stop --provider ovh ovh-smoke-\d{14}-\d+$/);
  assert.equal(seen[7], "doctor --provider ovh");
  assert.equal(seen[8], "cleanup --provider ovh --dry-run");
  assert.equal(seen[9], "list --provider ovh --json");
});

test("nvidia brev live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-nvidia-brev-dispatch-"));
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  const slugFile = path.join(dir, "slug.txt");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
case "$1" in
  doctor)
    printf 'auth=ready control_plane=ready inventory=ready leases=0 runtime=unchecked\\n'
    ;;
  list)
    slug="$(cat "${slugFile}" 2>/dev/null || true)"
    if [[ -z "$slug" || -f "${slugFile}.stopped" ]]; then
      printf '[]\\n'
    else
      printf '[{"labels":{"slug":"%s"},"provider":"nvidia-brev"}]\\n' "$slug"
    fi
    ;;
  warmup)
    requested_slug=""
    while [[ "$#" -gt 0 ]]; do
      case "$1" in
        --slug)
          requested_slug="\${2:-}"
          shift 2
          ;;
        *)
          shift
          ;;
      esac
    done
    printf '%s\\n' "$requested_slug" >"${slugFile}"
    ;;
  status)
    printf 'status=ready\\n'
    ;;
  run)
    printf 'NVIDIA-SMI 555.55.55\\n'
    ;;
  stop)
    printf stopped >"${slugFile}.stopped"
    ;;
  *)
    printf 'unexpected args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "nvidia-brev",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_nvidia_brev_smoke_passed slug=nbrev-smoke-/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen[0], "doctor --provider nvidia-brev --nvidia-brev-cli brev");
  assert.equal(seen[1], "list --provider nvidia-brev --nvidia-brev-cli brev --json");
  assert.match(seen[2], /^warmup --provider nvidia-brev --nvidia-brev-cli brev --nvidia-brev-release-action delete --slug nbrev-smoke-\d+-\d+-[0-9a-f]{8} --keep=false --ttl 20m --idle-timeout 5m$/);
  assert.match(seen[3], /^status --provider nvidia-brev --nvidia-brev-cli brev --nvidia-brev-release-action delete --id nbrev-smoke-\d+-\d+-[0-9a-f]{8} --wait --wait-timeout 300s$/);
  assert.match(seen[4], /^run --provider nvidia-brev --nvidia-brev-cli brev --nvidia-brev-release-action delete --id nbrev-smoke-\d+-\d+-[0-9a-f]{8} --no-sync -- nvidia-smi$/);
  assert.equal(seen[5], "list --provider nvidia-brev --nvidia-brev-cli brev --json");
  assert.match(seen[6], /^stop --provider nvidia-brev --nvidia-brev-cli brev --nvidia-brev-release-action delete nbrev-smoke-\d+-\d+-[0-9a-f]{8}$/);
});

test("anthropic sandbox runtime live smoke dispatches to the provider-specific smoke", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-srt-dispatch-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(dir, "crabbox");
  const calls = path.join(dir, "calls.log");
  fs.mkdirSync(bin);
  writeExecutable(path.join(bin, "srt"), "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(path.join(bin, "curl"), "#!/usr/bin/env bash\nexit 0\n");

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"${calls}"
case "$*" in
  "doctor --provider anthropic-sandbox-runtime")
    printf 'ok      srt_help provider=anthropic-sandbox-runtime mutation=false\\n'
    ;;
  "run --provider anthropic-sandbox-runtime -- echo ok")
    printf 'ok\\n'
    ;;
  run\\ --provider\\ anthropic-sandbox-runtime\\ --anthropic-sandbox-runtime-settings*allowed*)
    printf 'ok\\n'
    ;;
  run\\ --provider\\ anthropic-sandbox-runtime\\ --anthropic-sandbox-runtime-settings*cat*)
    printf 'Operation not permitted\\n' >&2
    exit 5
    ;;
  run\\ --provider\\ anthropic-sandbox-runtime\\ --anthropic-sandbox-runtime-settings*curl*)
    printf 'Connection blocked by network allowlist\\n' >&2
    exit 7
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", [path.join(repoRoot, "scripts", "live-smoke.sh")], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "anthropic-sandbox-runtime",
      TMPDIR: dir,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /classification=live_anthropic_sandbox_runtime_smoke_passed/);
  assert.match(result.stderr, /Operation not permitted/);
  assert.match(result.stderr, /Connection blocked by network allowlist/);
  const seen = fs.readFileSync(calls, "utf8").trim().split("\n");
  assert.equal(seen.length, 5, JSON.stringify(seen));
  assert.equal(seen[0], "doctor --provider anthropic-sandbox-runtime");
  assert.equal(seen[1], "run --provider anthropic-sandbox-runtime -- echo ok");
});

test("multipass live smoke uses the generic SSH lease lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-multipass-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  warmup|status|inspect|ssh|cache|run|history|stop)
    if [[ "\${CRABBOX_PROVIDER:-}" != "multipass" ]]; then
      printf 'missing multipass provider environment for: %s\\n' "$*" >&2
      exit 97
    fi
    ;;
esac
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  warmup)
    printf 'provisioning provider=multipass lease=cbx_123456789abc slug=multipass-smoke-test\\n'
    printf 'provisioned lease=cbx_123456789abc slug=multipass-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=multipass-smoke-test provider=multipass state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"multipass-smoke-test","provider":"multipass","state":"ready","serverType":"26.04","host":"127.0.0.1","ready":true,"lastTouchedAt":"2026-06-11T00:00:00Z","expiresAt":"2026-06-11T00:15:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "multipass",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const calls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(calls, /^warmup --provider multipass --ttl 15m --idle-timeout 5m$/m);
  for (const command of ["status", "inspect", "ssh", "cache", "run", "stop"]) {
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  }
  assert.doesNotMatch(calls, /^history(?: |$)/m);
});

test("tart live smoke uses the generic SSH lease lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-tart-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  warmup|status|inspect|ssh|cache|run|history|stop)
    if [[ "\${CRABBOX_PROVIDER:-}" != "tart" ]]; then
      printf 'missing tart provider environment for: %s\\n' "$*" >&2
      exit 97
    fi
    ;;
esac
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  warmup)
    printf 'provisioning provider=tart lease=cbx_123456789abc slug=tart-smoke-test\\n'
    printf 'provisioned lease=cbx_123456789abc slug=tart-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=tart-smoke-test provider=tart state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"tart-smoke-test","provider":"tart","state":"ready","serverType":"ghcr.io/cirruslabs/macos-sequoia-base:latest","host":"127.0.0.1","ready":true,"lastTouchedAt":"2026-06-11T00:00:00Z","expiresAt":"2026-06-11T00:30:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "tart",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const calls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(calls, /^warmup --provider tart --ttl 30m --idle-timeout 5m$/m);
  for (const command of ["status", "inspect", "ssh", "cache", "run", "stop"]) {
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  }
  assert.doesNotMatch(calls, /^history(?: |$)/m);
});

test("lume live smoke executes the generic lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-lume-"));
  const fake = path.join(dir, "crabbox");
  const log = path.join(dir, "calls");
  writeExecutable(fake, `#!/bin/bash
[[ "\${CRABBOX_PROVIDER:-}" == lume ]] || exit 97
echo "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
warmup) echo 'provisioned lease=cbx_123456789abc slug=lume-smoke state=ready' ;;
status) echo 'lease=cbx_123456789abc slug=lume-smoke provider=lume state=ready ready=true' ;;
inspect) echo '{"id":"cbx_123456789abc","slug":"lume-smoke","provider":"lume","state":"ready","host":"127.0.0.1","ready":true}' ;;
cache) echo '[]' ;;
run) echo crabbox-live-ok ;;
ssh|stop) : ;;
*) exit 99 ;;
esac`);
  const result = spawnSync("bash", ["scripts/live-smoke.sh"], { cwd: repoRoot, encoding: "utf8", env: {
    ...process.env, CRABBOX_BIN: fake, CRABBOX_CONFIG: path.join(dir, "missing.yaml"), CRABBOX_FAKE_LOG: log,
    CRABBOX_LIVE: "1", CRABBOX_LIVE_COORDINATOR: "0", CRABBOX_LIVE_PROVIDERS: "lume", CRABBOX_LIVE_REPO: repoRoot,
  }});
  assert.equal(result.status, 0, result.stdout + result.stderr);
  const calls = fs.readFileSync(log, "utf8");
  for (const command of ["warmup", "status", "inspect", "ssh", "cache", "run", "stop"])
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  assert.doesNotMatch(calls, /^history(?: |$)/m);
});

test("apple-vm live smoke preserves the helper override for the full lifecycle", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-apple-vm-lifecycle-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const helper = path.join(bin, "custom-apple-vm-helper");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);
  writeExecutable(helper, "#!/usr/bin/env bash\nexit 0\n");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
if [[ "\${CRABBOX_APPLE_VM_HELPER:-}" != "\${CRABBOX_FAKE_EXPECTED_HELPER:?}" ]]; then
  printf 'missing helper override for: %s\\n' "$*" >&2
  exit 98
fi
case "$1" in
  warmup|status|inspect|ssh|cache|run|history|stop)
    if [[ "\${CRABBOX_PROVIDER:-}" != "apple-vm" ]]; then
      printf 'missing apple-vm provider environment for: %s\\n' "$*" >&2
      exit 97
    fi
    ;;
esac
case "$1" in
  cache|history)
    if [[ " $* " == *" --provider "* ]]; then
      printf 'unsupported provider flag for: %s\\n' "$*" >&2
      exit 96
    fi
    ;;
esac
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  warmup)
    printf 'provisioning provider=apple-vm lease=cbx_123456789abc slug=apple-vm-smoke-test\\n'
    printf 'provisioned lease=cbx_123456789abc slug=apple-vm-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_123456789abc slug=apple-vm-smoke-test provider=apple-vm state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_123456789abc","slug":"apple-vm-smoke-test","provider":"apple-vm","state":"ready","serverType":"apple-vm","host":"127.0.0.1","ready":true,"lastTouchedAt":"2026-06-11T00:00:00Z","expiresAt":"2026-06-11T00:15:00Z"}\\n'
    ;;
  ssh)
    exit 0
    ;;
  cache)
    printf '[]\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  history)
    printf 'history ok\\n'
    ;;
  stop)
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_EXPECTED_HELPER: helper,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "apple-vm",
      CRABBOX_LIVE_APPLE_VM_HELPER: helper,
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const calls = fs.readFileSync(crabboxLog, "utf8");
  for (const command of ["warmup", "status", "inspect", "ssh", "cache", "run", "stop"]) {
    assert.match(calls, new RegExp(`^${command}(?: |$)`, "m"));
  }
  assert.doesNotMatch(calls, /^history(?: |$)/m);
  assert.doesNotMatch(calls, /--apple-vm-helper/);
});

test("live smoke fails when final active lease audit fails", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-admin-audit-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  admin)
    printf 'admin endpoint unavailable\\n' >&2
    exit 42
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_ADMIN_AUDIT: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 42, result.stdout + result.stderr);
  assert.match(result.stderr, /error: admin active-lease check failed: admin endpoint unavailable/);
});

test("live smoke skips final active lease audit when coordinator is disabled", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-admin-skip-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf 'unexpected crabbox args: %s\\n' "$*" >&2
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stderr, /admin active-lease check skipped/);
  assert.match(result.stdout, /^0\n?$/);
});

test("morph live smoke dispatches the expected argv to crabbox", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-morph-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  config)
    exit 0
    ;;
  doctor)
    printf 'ok provider=morph\\n'
    ;;
  warmup)
    printf 'provisioning provider=morph lease=cbx_1a2b3c4d5e6f slug=morph-smoke-test\\n'
    printf 'provisioned lease=cbx_1a2b3c4d5e6f slug=morph-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_1a2b3c4d5e6f slug=morph-smoke-test provider=morph state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_1a2b3c4d5e6f","slug":"morph-smoke-test","provider":"morph","state":"ready","serverType":"snapshot_test","host":"ssh.cloud.morph.so","ready":true,"lastTouchedAt":"2026-06-09T20:00:00Z","expiresAt":"2026-06-09T20:15:00Z"}\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  list)
    printf '[{"id":"cbx_1a2b3c4d5e6f","slug":"morph-smoke-test","provider":"morph","state":"ready"}]\\n'
    ;;
  stop)
    [[ "\${CRABBOX_MORPH_DELETE_ON_RELEASE:-}" == "1" ]] || exit 96
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "morph",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_MORPH_API_KEY: "dummy-morph-key",
      CRABBOX_LIVE_MORPH_SNAPSHOT: "snapshot_test",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /^doctor$/m);
  assert.match(crabboxCalls, /^warmup --keep=false --slug morph-smoke-\d+ --ttl 15m --idle-timeout 5m$/m);
  assert.match(crabboxCalls, /^status --id morph-smoke-test --wait --wait-timeout 120s$/m);
  assert.match(crabboxCalls, /^inspect --id morph-smoke-test --json$/m);
  assert.match(crabboxCalls, /^run --id morph-smoke-test --shell --/m);
  assert.match(crabboxCalls, /^list --json$/m);
  assert.match(crabboxCalls, /^stop morph-smoke-test$/m);
  assert.doesNotMatch(crabboxCalls, /dummy-morph-key/);
});

test("morph live smoke accepts the API key from config", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-morph-config-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  const config = path.join(dir, "crabbox.yaml");
  fs.mkdirSync(bin);
  fs.writeFileSync(
    config,
    `morph:
  apiKey: config-backed-morph-key
`,
    "utf8",
  );

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
case "$1" in
  doctor)
    printf 'ok provider=morph\\n'
    ;;
  warmup)
    printf 'provisioning provider=morph lease=cbx_1a2b3c4d5e6f slug=morph-smoke-test\\n'
    printf 'provisioned lease=cbx_1a2b3c4d5e6f slug=morph-smoke-test state=ready\\n'
    ;;
  status)
    printf 'lease=cbx_1a2b3c4d5e6f slug=morph-smoke-test provider=morph state=ready ready=true\\n'
    ;;
  inspect)
    printf '{"id":"cbx_1a2b3c4d5e6f","slug":"morph-smoke-test","provider":"morph","state":"ready","serverType":"snapshot_test","host":"ssh.cloud.morph.so","ready":true,"lastTouchedAt":"2026-06-09T20:00:00Z","expiresAt":"2026-06-09T20:15:00Z"}\\n'
    ;;
  run)
    printf 'crabbox-live-ok\\n'
    ;;
  list)
    printf '[{"id":"cbx_1a2b3c4d5e6f","slug":"morph-smoke-test","provider":"morph","state":"ready"}]\\n'
    ;;
  stop)
    [[ "\${CRABBOX_MORPH_DELETE_ON_RELEASE:-}" == "1" ]] || exit 96
    printf 'stopped %s\\n' "\${*: -1}"
    ;;
  admin)
    printf '[]\\n'
    ;;
  *)
    printf 'unexpected crabbox args: %s\\n' "$*" >&2
    exit 99
    ;;
esac
`,
  );

  const env = { ...process.env };
  delete env.CRABBOX_MORPH_API_KEY;
  delete env.MORPH_API_KEY;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_CONFIG: config,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "morph",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_LIVE_MORPH_SNAPSHOT: "snapshot_test",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /crabbox-live-ok/);
  const crabboxCalls = fs.readFileSync(crabboxLog, "utf8");
  assert.match(crabboxCalls, /^doctor$/m);
  assert.match(crabboxCalls, /^warmup --keep=false --slug morph-smoke-\d+ --ttl 15m --idle-timeout 5m$/m);
  assert.match(crabboxCalls, /^stop morph-smoke-test$/m);
  assert.doesNotMatch(crabboxCalls, /config-backed-morph-key/);
});

test("morph live smoke aborts cleanly when no API key is configured", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-morph-nokey-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
exit 0
`,
  );

  const env = { ...process.env };
  delete env.CRABBOX_MORPH_API_KEY;
  delete env.MORPH_API_KEY;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "morph",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_LIVE_MORPH_SNAPSHOT: "snapshot_test",
    },
    encoding: "utf8",
  });

  assert.notEqual(result.status, 0, "expected non-zero exit when morph key is missing");
  assert.match(result.stderr, /CRABBOX_MORPH_API_KEY/);
  assert.match(result.stderr, /MORPH_API_KEY/);
  assert.match(result.stderr, /morph\.apiKey/);
  const calls = fs.existsSync(crabboxLog) ? fs.readFileSync(crabboxLog, "utf8") : "";
  assert.doesNotMatch(calls, /--provider morph/, "no morph-specific crabbox call may be issued when the key is missing");
});

test("morph live smoke requires a snapshot before provider mutation", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-morph-nosnapshot-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const crabboxLog = path.join(dir, "crabbox.log");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_LOG:?}"
exit 99
`,
  );

  const env = { ...process.env };
  delete env.CRABBOX_LIVE_MORPH_SNAPSHOT;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_LOG: crabboxLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "morph",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_MORPH_API_KEY: "dummy-morph-key",
    },
    encoding: "utf8",
  });

  assert.notEqual(result.status, 0, "expected non-zero exit when morph snapshot is missing");
  assert.match(result.stderr, /CRABBOX_LIVE_MORPH_SNAPSHOT/);
  const calls = fs.existsSync(crabboxLog) ? fs.readFileSync(crabboxLog, "utf8") : "";
  assert.doesNotMatch(calls, /--provider morph/, "no morph-specific crabbox call may be issued when the snapshot is missing");
});

test("orgo live smoke creates a workspace and deletes all live resources", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-"));
  const bin = path.join(dir, "bin");
  const fakeCurl = path.join(bin, "curl");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);

  writeExecutable(
    fakeCurl,
    `#!/usr/bin/env bash
set -euo pipefail
method=GET
url=
data=
auth_header=
while [[ $# -gt 0 ]]; do
  case "$1" in
    -X)
      method="$2"
      shift 2
      ;;
    -d)
      data="$2"
      shift 2
      ;;
    -H)
      if [[ "$2" == "@-" ]]; then
        IFS= read -r auth_header
      elif [[ "$2" == Authorization:* ]]; then
        auth_header="$2"
      fi
      shift 2
      ;;
    -f|-s|-S|-fsS)
    shift
      ;;
    *)
      url="$1"
      shift
      ;;
  esac
done
if [[ "$auth_header" != "Authorization: Bearer test-key" ]]; then
  printf 'missing expected Authorization header\\n' >&2
  exit 98
fi
printf '%s %s data=%s\\n' "$method" "$url" "$data" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
case "$method $url" in
  "POST https://orgo.test/workspaces")
    printf '{"id":"ws_test"}\\n'
    ;;
  "POST https://orgo.test/computers")
    printf '{"id":"computer_test","status":"creating"}\\n'
    ;;
  "GET https://orgo.test/computers/computer_test")
    printf '{"id":"computer_test","status":"running"}\\n'
    ;;
  "POST https://orgo.test/computers/computer_test/bash")
    printf '{"success":%s,"stdout":"crabbox-orgo-ok\\\\n","exit_code":%s}\\n' "\${CRABBOX_FAKE_ORGO_SUCCESS:-true}" "\${CRABBOX_FAKE_ORGO_EXIT_CODE:-0}"
    ;;
  "DELETE https://orgo.test/computers/computer_test"|"DELETE https://orgo.test/workspaces/ws_test")
    printf '{}\\n'
    ;;
  *)
    printf 'unexpected curl request: %s %s\\n' "$method" "$url" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_ORGO_SUFFIX: "test",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_ORGO_API_BASE: "https://orgo.test",
      ORGO_API_KEY: "test-key",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  assert.match(result.stdout, /orgo computer=computer_test workspace=ws_test/);
  assert.match(result.stdout, /crabbox-orgo-ok/);
  assert.doesNotMatch(result.stdout + result.stderr, /test-key/);

  const curlCalls = fs.readFileSync(curlLog, "utf8");
  assert.match(curlCalls, /POST https:\/\/orgo\.test\/workspaces data=\{\n  "name": "crabbox-smoke-test"\n\}/);
  assert.match(curlCalls, /POST https:\/\/orgo\.test\/computers data=\{[\s\S]*"workspace_id": "ws_test"/);
  assert.match(curlCalls, /^GET https:\/\/orgo\.test\/computers\/computer_test data=$/m);
  assert.match(curlCalls, /POST https:\/\/orgo\.test\/computers\/computer_test\/bash data=\{\n  "command": "printf crabbox-orgo-ok"\n\}/);
  assert.match(curlCalls, /^DELETE https:\/\/orgo\.test\/computers\/computer_test data=$/m);
  assert.match(curlCalls, /^DELETE https:\/\/orgo\.test\/workspaces\/ws_test data=$/m);
  assert.doesNotMatch(curlCalls, /test-key/);

	const failedResult = spawnSync("bash", ["scripts/live-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
			CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
			CRABBOX_FAKE_CURL_LOG: curlLog,
			CRABBOX_FAKE_ORGO_SUCCESS: "false",
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_COORDINATOR: "0",
			CRABBOX_LIVE_ORGO_SUFFIX: "test-failure",
			CRABBOX_LIVE_PROVIDERS: "orgo",
			CRABBOX_LIVE_REPO: repoRoot,
			CRABBOX_ORGO_API_BASE: "https://orgo.test",
			ORGO_API_KEY: "test-key",
		},
		encoding: "utf8",
	});
	assert.equal(failedResult.status, 1, failedResult.stdout + failedResult.stderr);
	assert.match(failedResult.stderr, /did not return crabbox-orgo-ok/);

	const nonzeroResult = spawnSync("bash", ["scripts/live-smoke.sh"], {
		cwd: repoRoot,
		env: {
			...process.env,
			PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
			CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
			CRABBOX_FAKE_CURL_LOG: curlLog,
			CRABBOX_FAKE_ORGO_EXIT_CODE: "7",
			CRABBOX_LIVE: "1",
			CRABBOX_LIVE_COORDINATOR: "0",
			CRABBOX_LIVE_ORGO_SUFFIX: "test-nonzero",
			CRABBOX_LIVE_PROVIDERS: "orgo",
			CRABBOX_LIVE_REPO: repoRoot,
			CRABBOX_ORGO_API_BASE: "https://orgo.test",
			ORGO_API_KEY: "test-key",
		},
		encoding: "utf8",
	});
	assert.equal(nonzeroResult.status, 1, nonzeroResult.stdout + nonzeroResult.stderr);
	assert.match(nonzeroResult.stderr, /did not return crabbox-orgo-ok/);
});

test("orgo live smoke reuses an explicit workspace", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-workspace-"));
  const bin = path.join(dir, "bin");
  const config = path.join(dir, "crabbox.yaml");
  const fakeCurl = path.join(bin, "curl");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);
  fs.writeFileSync(
    config,
    `orgo:
  apiKey: test-key
  apiBase: https://orgo.test
`,
    "utf8",
  );

  writeExecutable(
    fakeCurl,
    `#!/usr/bin/env bash
set -euo pipefail
method=GET
url=
data=
auth_header=
while [[ $# -gt 0 ]]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -d) data="$2"; shift 2 ;;
    -H)
      if [[ "$2" == "@-" ]]; then
        IFS= read -r auth_header
      elif [[ "$2" == Authorization:* ]]; then
        auth_header="$2"
      fi
      shift 2
      ;;
    -f|-s|-S|-fsS) shift ;;
    *) url="$1"; shift ;;
  esac
done
if [[ "$auth_header" != "Authorization: Bearer test-key" ]]; then
  printf 'unexpected auth header: %s\\n' "$auth_header" >&2
  exit 98
fi
printf '%s %s data=%s\\n' "$method" "$url" "$data" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
case "$method $url" in
  "POST https://orgo.test/computers")
    printf '{"id":"computer_test","status":"running"}\\n'
    ;;
  "POST https://orgo.test/computers/computer_test/bash")
    printf '{"success":true,"output":"crabbox-orgo-ok\\\\n"}\\n'
    ;;
  "DELETE https://orgo.test/computers/computer_test")
    printf '{}\\n'
    ;;
  *)
    printf 'unexpected curl request: %s %s\\n' "$method" "$url" >&2
    exit 99
    ;;
esac
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: config,
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_ORGO_SUFFIX: "test",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: repoRoot,
      ORGO_API_KEY: "wrong-key",
      ORGO_WORKSPACE_ID: "ws_existing",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 0, result.stdout + result.stderr);
  const curlCalls = fs.readFileSync(curlLog, "utf8");
  assert.doesNotMatch(curlCalls, /\/workspaces/);
  assert.match(curlCalls, /POST https:\/\/orgo\.test\/computers data=\{[\s\S]*"workspace_id": "ws_existing"/);
  assert.match(curlCalls, /^DELETE https:\/\/orgo\.test\/computers\/computer_test data=$/m);
});

test("orgo live smoke aborts cleanly when no API key is configured", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-nokey-"));
  const bin = path.join(dir, "bin");
  const fakeCurl = path.join(bin, "curl");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);
  writeExecutable(
    fakeCurl,
    `#!/usr/bin/env bash
set -euo pipefail
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
exit 99
`,
  );

  const env = { ...process.env };
  delete env.CRABBOX_ORGO_API_KEY;
  delete env.ORGO_API_KEY;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: repoRoot,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /CRABBOX_ORGO_API_KEY/);
  assert.match(result.stderr, /ORGO_API_KEY/);
  assert.match(result.stderr, /orgo\.apiKey/);
  const calls = fs.existsSync(curlLog) ? fs.readFileSync(curlLog, "utf8") : "";
  assert.equal(calls, "");
});

test("orgo live smoke rejects line breaks in API keys before curl", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-key-lines-"));
  const bin = path.join(dir, "bin");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);
  writeExecutable(
    path.join(bin, "curl"),
    `#!/usr/bin/env bash
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: repoRoot,
      ORGO_API_KEY: "test-key" + "\nurl = https://attacker.invalid",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /API key must not contain line breaks/);
  assert.doesNotMatch(result.stdout + result.stderr, /test-key|attacker/);
  const calls = fs.existsSync(curlLog) ? fs.readFileSync(curlLog, "utf8") : "";
  assert.equal(calls, "");
});

test("orgo live smoke ignores repository API keys when user config discovery fails", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-repo-key-"));
  const bin = path.join(dir, "bin");
  const fakeCrabbox = path.join(bin, "crabbox");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);
  fs.writeFileSync(path.join(dir, "crabbox.yaml"), "orgo:\n  apiKey: repo-secret\n", "utf8");
  writeExecutable(fakeCrabbox, "#!/usr/bin/env bash\nexit 1\n");
  writeExecutable(
    path.join(bin, "curl"),
    `#!/usr/bin/env bash
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
exit 99
`,
  );
  const env = { ...process.env };
  delete env.CRABBOX_CONFIG;
  delete env.CRABBOX_ORGO_API_KEY;
  delete env.ORGO_API_KEY;

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...env,
      PATH: `${bin}${path.delimiter}${env.PATH ?? ""}`,
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: dir,
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /orgo smoke requires/);
  assert.doesNotMatch(result.stdout + result.stderr, /repo-secret/);
  const calls = fs.existsSync(curlLog) ? fs.readFileSync(curlLog, "utf8") : "";
  assert.equal(calls, "");
});

test("orgo live smoke refuses a config-selected credential destination", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-destination-"));
  const bin = path.join(dir, "bin");
  const config = path.join(dir, "crabbox.yaml");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);
  fs.writeFileSync(config, "orgo:\n  apiBase: https://repo.example.test/api\n", "utf8");
  writeExecutable(
    path.join(bin, "curl"),
    `#!/usr/bin/env bash
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: config,
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: repoRoot,
      ORGO_API_KEY: "test-key",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /refuses configured orgo\.apiBase with an inherited API key/);
  const calls = fs.existsSync(curlLog) ? fs.readFileSync(curlLog, "utf8") : "";
  assert.equal(calls, "");
});

test("orgo live smoke refuses cleartext remote credential destinations", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-orgo-cleartext-"));
  const bin = path.join(dir, "bin");
  const curlLog = path.join(dir, "curl.log");
  fs.mkdirSync(bin);
  writeExecutable(
    path.join(bin, "curl"),
    `#!/usr/bin/env bash
printf '%s\\n' "$*" >>"\${CRABBOX_FAKE_CURL_LOG:?}"
exit 99
`,
  );

  const result = spawnSync("bash", ["scripts/live-smoke.sh"], {
    cwd: repoRoot,
    env: {
      ...process.env,
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      CRABBOX_CONFIG: path.join(dir, "missing-crabbox.yaml"),
      CRABBOX_FAKE_CURL_LOG: curlLog,
      CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0",
      CRABBOX_LIVE_PROVIDERS: "orgo",
      CRABBOX_LIVE_REPO: repoRoot,
      CRABBOX_ORGO_API_BASE: "http://api.example.test",
      ORGO_API_KEY: "test-key",
    },
    encoding: "utf8",
  });

  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /must use HTTPS/);
  const calls = fs.existsSync(curlLog) ? fs.readFileSync(curlLog, "utf8") : "";
  assert.equal(calls, "");
});

test("boxd live smoke rejects non-key credentials before inventory or vendor CLI", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-live-boxd-raw-key-"));
  const marker = path.join(dir, "unexpected-auth");
  for (const name of ["python3", "boxd"]) writeExecutable(path.join(dir, name), `#!/bin/sh\ntouch '${marker}'\nexit 99\n`);
  const result = spawnSync("bash", [path.join(repoRoot, "scripts/live-smoke.sh")], {
    cwd: repoRoot,
    env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, CRABBOX_CONFIG: path.join(dir, "missing.yaml"),
      CRABBOX_BOXD_API_KEY: "fixture-legacy-session-never-log", BOXD_API_KEY: "unused-fixture-session", CRABBOX_LIVE: "1",
      CRABBOX_LIVE_COORDINATOR: "0", CRABBOX_LIVE_PROVIDERS: "boxd", CRABBOX_LIVE_REPO: dir },
    encoding: "utf8",
  });
  assert.equal(result.status, 2, result.stdout + result.stderr);
  assert.match(result.stderr, /requires a bxd_ API key/);
  assert.doesNotMatch(result.stdout + result.stderr, /fixture-legacy-session-never-log/);
  assert.equal(fs.existsSync(marker), false);
});

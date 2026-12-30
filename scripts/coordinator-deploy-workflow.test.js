import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

const repoRoot = path.resolve(import.meta.dirname, "..");
const workflow = fs.readFileSync(
  path.join(repoRoot, ".github", "workflows", "coordinator-deploy.yml"),
  "utf8",
);

const artifactPair = {
  CRABBOX_ARTIFACTS_ACCESS_KEY_ID: "synthetic-artifact-access-id",
  CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY: "synthetic-artifact-secret-key",
};
const connectorConfig = {
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: "ab".repeat(32),
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "synthetic-adapter",
  CRABBOX_RUNTIME_ADAPTER_OWNER: "synthetic-owner@example.com",
  CRABBOX_RUNTIME_ADAPTER_ORG: "synthetic-org",
};
const lifecycleConfig = {
  ...connectorConfig,
  CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: "cd".repeat(32),
};
const snapshot = 'synthetic-snapshot-"quoted"\nvalue';
const sha = "a".repeat(40);
const invalidBundleMessage =
  "::error::CRABBOX_ARTIFACTS_CREDENTIALS_JSON must be a JSON object containing exactly CRABBOX_ARTIFACTS_ACCESS_KEY_ID and CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY as nonempty strings.\n";
const snapshotConflictMessage =
  "::error::Remove CRABBOX_DAYTONA_SNAPSHOT from the coordinator GitHub environment before clearing the Worker binding.\n";
const invalidAdapterMessage =
  "::error::CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON requires the connector token, adapter ID, runtime owner and runtime organization, with only an optional distinct lifecycle token, in their supported formats.\n";

function fixture(t, overrides = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "coordinator-deploy-test-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const bin = path.join(dir, "bin");
  const runnerTemp = path.join(dir, "runner-temp");
  fs.mkdirSync(bin);
  fs.mkdirSync(runnerTemp);
  fs.symlinkSync(process.execPath, path.join(bin, "node"));
  return {
    dir,
    bin,
    runnerTemp,
    env: {
      // Do not inherit credentials, Node hooks, or private config from the host.
      PATH: `${bin}:/usr/bin:/bin`,
      HOME: dir,
      TMPDIR: runnerTemp,
      RUNNER_TEMP: runnerTemp,
      CRABBOX_ARTIFACTS_CREDENTIALS_JSON: "",
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: "",
      CRABBOX_DAYTONA_SNAPSHOT: "",
      CLEAR_DAYTONA_SNAPSHOT: "",
      DISABLE_SCOPED_RUNTIME_ADAPTER: "",
      GITHUB_SHA: sha,
      CRABBOX_ARTIFACTS_ACCESS_KEY_ID: "synthetic-ignored-direct-access-id",
      CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY: "synthetic-ignored-direct-secret-key",
      CRABBOX_ARTIFACTS_SESSION_TOKEN: "synthetic-ignored-session-token",
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: "synthetic-ignored-connector-token",
      CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: "synthetic-ignored-lifecycle-token",
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "synthetic-ignored-adapter-id",
      CRABBOX_RUNTIME_ADAPTER_OWNER: "synthetic-ignored-owner",
      CRABBOX_RUNTIME_ADAPTER_ORG: "synthetic-ignored-org",
      ...overrides,
    },
  };
}

function runDeploy(t, overrides = {}) {
  const f = fixture(t, overrides);
  const log = path.join(f.dir, "commands.jsonl");
  fs.unlinkSync(path.join(f.bin, "node"));
  fs.writeFileSync(
    path.join(f.bin, "node"),
    `#!${process.execPath}
const { spawnSync } = require("node:child_process");
const fs = require("node:fs");
const args = process.argv.slice(2);
if (args[0]?.endsWith("/verify-coordinator-lease-policy.mjs")) {
  fs.appendFileSync(process.env.COMMAND_LOG, JSON.stringify({ command: "node", args }) + "\\n");
  process.exit(Number(process.env.SNAPSHOT_EXIT_CODE || 0));
}
if (args[0]?.endsWith("/deploy-coordinator.mjs")) {
  const event = { command: "node", args };
  const index = args.indexOf("--secrets-file");
  if (index !== -1) {
    event.file = args[index + 1];
    event.secrets = JSON.parse(fs.readFileSync(event.file, "utf8"));
    event.mode = fs.statSync(event.file).mode & 0o777;
  }
  fs.appendFileSync(process.env.COMMAND_LOG, JSON.stringify(event) + "\\n");
  process.exit(Number(process.env.DEPLOY_EXIT_CODE || 0));
}
const child = spawnSync(${JSON.stringify(process.execPath)}, args, { stdio: "inherit" });
process.exit(child.status ?? 1);
`,
    { mode: 0o755 },
  );
  for (const command of ["npx"]) {
    fs.writeFileSync(
      path.join(f.bin, command),
      `#!/usr/bin/env node
const fs = require("node:fs");
const args = process.argv.slice(2);
const event = { command: ${JSON.stringify(command)}, args };
if (event.command === "npm") {
  const index = args.indexOf("--secrets-file");
  if (index !== -1) {
    event.file = args[index + 1];
    event.secrets = JSON.parse(fs.readFileSync(event.file, "utf8"));
    event.mode = fs.statSync(event.file).mode & 0o777;
  }
} else {
  event.secrets = JSON.parse(fs.readFileSync(0, "utf8"));
}
fs.appendFileSync(process.env.COMMAND_LOG, JSON.stringify(event) + "\\n");
process.exit(Number(process.env.BULK_EXIT_CODE || 0));
`,
      { mode: 0o755 },
    );
  }
  const deployStep = workflow.match(
    /      - name: Deploy\n[^]*?        run: \|\n([^]*?)        working-directory: worker/,
  );
  assert.ok(deployStep, "expected the actual Deploy shell block");
  const script = deployStep[1].replace(/^          /gm, "");
  const result = spawnSync("/bin/bash", ["--noprofile", "--norc", "-c", script], {
    cwd: path.join(repoRoot, "worker"),
    env: { ...f.env, COMMAND_LOG: log },
    encoding: "utf8",
  });
  assert.ifError(result.error);
  const events = fs.existsSync(log)
    ? fs
        .readFileSync(log, "utf8")
        .trim()
        .split("\n")
        .map((line) => JSON.parse(line))
    : [];
  assert.deepEqual(fs.readdirSync(f.runnerTemp), [], "temporary secret files must be removed");
  for (const event of events) {
    if (event.file) {
      assert.equal(event.mode, 0o600);
      assert.equal(fs.existsSync(event.file), false);
    }
  }
  assert.doesNotMatch(result.stdout + result.stderr, /synthetic-/);
  assert.doesNotMatch(JSON.stringify(events.map((event) => event.args)), /synthetic-/);
  for (const token of [connectorConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN, lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN]) {
    assert.ok(!(result.stdout + result.stderr).includes(token));
    assert.ok(!JSON.stringify(events.map((event) => event.args)).includes(token));
  }
  return { ...result, events };
}

function runPrepare(t, overrides = {}) {
  const f = fixture(t, overrides);
  const file = path.join(f.runnerTemp, "secrets.json");
  fs.writeFileSync(file, "");
  // Verify the helper enforces private permissions before writing any values.
  fs.chmodSync(file, 0o644);
  const result = spawnSync(
    process.execPath,
    [path.join(repoRoot, "scripts", "prepare-coordinator-deploy-secrets.mjs")],
    {
      env: { ...f.env, SECRETS_FILE: file },
      encoding: "utf8",
    },
  );
  assert.ifError(result.error);
  assert.equal(result.stdout, "");
  assert.doesNotMatch(result.stderr, /synthetic-/);
  assert.ok(!result.stderr.includes(connectorConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN));
  assert.ok(!result.stderr.includes(lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN));
  return {
    ...result,
    contents: fs.readFileSync(file, "utf8"),
    mode: fs.statSync(file).mode & 0o777,
  };
}

function assertDeploy(event, secrets) {
  assert.equal(event.command, "node");
  assert.deepEqual(
    event.args,
    secrets
      ? ["../scripts/deploy-coordinator.mjs", "--secrets-file", event.file]
      : ["../scripts/deploy-coordinator.mjs"],
  );
  assert.deepEqual(event.secrets, secrets);
}

test("main deployment excludes coordinator tests while retaining deployment inputs", () => {
  const paths = workflow.match(/    paths:\n((?:      - .*\n)+)/);
  assert.ok(paths, "expected the actual push path filters");
  assert.deepEqual(
    paths[1]
      .trim()
      .split("\n")
      .map((line) => line.trim()),
    [
      '- "worker/**"',
      '- "!worker/test/**"',
      '- ".github/workflows/coordinator-deploy.yml"',
      '- "scripts/prepare-coordinator-deploy-secrets.mjs"',
      '- "scripts/verify-coordinator-deployment.mjs"',
      '- "scripts/verify-coordinator-lease-policy.mjs"',
      '- "scripts/deploy-coordinator.mjs"',
    ],
  );
  assert.doesNotMatch(workflow, /paths-ignore:/);
  assert.match(workflow, /^  workflow_dispatch:$/m);
});

test("artifact-only deploy delivers the bundled pair with the Worker version", (t) => {
  const result = runDeploy(t, {
    CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
  });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.events.length, 1);
  assertDeploy(result.events[0], artifactPair);
});

test("missing deployment credentials fail instead of skipping successfully", (t) => {
  const f = fixture(t);
  const gate = workflow.match(
    /      - name: Check for deploy token\n[^]*?        run: \|\n([^]*?)\n      - name: Check out/,
  );
  assert.ok(gate, "expected the actual token gate shell block");
  for (const token of ["", "synthetic-api-token"]) {
    const result = spawnSync(
      "/bin/bash",
      ["--noprofile", "--norc", "-c", gate[1].replace(/^          /gm, "")],
      { env: { ...f.env, CLOUDFLARE_API_TOKEN: token }, encoding: "utf8" },
    );
    assert.ifError(result.error);
    assert.equal(result.status, token ? 0 : 1);
    assert.doesNotMatch(result.stdout + result.stderr, /synthetic-api-token/);
    if (!token) assert.match(result.stdout, /::error::CLOUDFLARE_API_TOKEN is not set/);
  }
  assert.doesNotMatch(workflow, /steps\.token\.outputs\.ready|ready=false|skipping deploy/);
});

test("main deployment verifies final serving identity after optional secret changes", () => {
  assert.match(workflow, /push:\n    branches:\n      - main\n    paths:/);
  assert.match(workflow, /      - "scripts\/verify-coordinator-deployment\.mjs"/);
  assert.match(
    workflow,
    /npx wrangler secret bulk[^]*?- name: Verify deployed coordinator\n        run: node scripts\/verify-coordinator-deployment\.mjs/,
  );
  assert.match(
    workflow,
    /- name: Verify deployed coordinator[^]*?CLOUDFLARE_API_TOKEN: \$\{\{ secrets\.CLOUDFLARE_API_TOKEN \}\}/,
  );
});

test("deployment uses the guarded transient-config owner and verifies its policy digest afterward", () => {
  assert.match(workflow, /node \.\.\/scripts\/deploy-coordinator\.mjs --secrets-file/);
  assert.match(workflow, /id: deploy/);
  assert.match(
    workflow,
    /CRABBOX_EXPECTED_LEASE_POLICY_SHA256: \$\{\{ steps\.deploy\.outputs\.lease_policy_sha256 \}\}/,
  );
  assert.match(workflow, /      - "scripts\/deploy-coordinator\.mjs"/);
  assert.doesNotMatch(workflow, /github:/);
});

test("replacement policy stays out of Actions step metadata and is read from the event file", () => {
  for (const name of [
    "lease_policy_replacement",
    "lease_policy_expected_sha256",
    "replace_live_lease_policy",
  ]) {
    assert.match(workflow, new RegExp(`^      ${name}:$`, "m"));
  }
  const step = workflow.match(/- name: Deploy\n([^]*?)- name: Verify deployed coordinator/)[1];
  // The runner prints run text and declared env before invoking any masking code.
  assert.doesNotMatch(
    step,
    /CRABBOX_LEASE_POLICY_REPLACEMENT|CRABBOX_ACKNOWLEDGE_LEASE_POLICY_REPLACEMENT|CRABBOX_EXPECTED_LIVE_LEASE_POLICY_SHA256/,
  );
  assert.doesNotMatch(
    step,
    /\$\{\{[^}]*inputs\.(?:lease_policy|replace_live_lease_policy)|toJSON\(inputs\)/,
  );
  assert.match(step, /GITHUB_EVENT_PATH/);
  assert.doesNotMatch(workflow, /keep-vars|keep_vars/);
});

test("coordinator deploy keeps optional credentials with the serialized environment owner", () => {
  assert.match(workflow, /environment: coordinator/);
  assert.match(workflow, /group: coordinator-deploy\n  cancel-in-progress: false/);
  assert.match(workflow, /CRABBOX_DAYTONA_SNAPSHOT: \$\{\{ secrets\.CRABBOX_DAYTONA_SNAPSHOT \}\}/);
  assert.match(
    workflow,
    /CRABBOX_ARTIFACTS_CREDENTIALS_JSON: \$\{\{ secrets\.CRABBOX_ARTIFACTS_CREDENTIALS_JSON \}\}/,
  );
  assert.match(
    workflow,
    /CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: \$\{\{ secrets\.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON \}\}/,
  );
  assert.doesNotMatch(
    workflow,
    /secrets\.CRABBOX_RUNTIME_ADAPTER_(?:CONNECTOR_TOKEN|LIFECYCLE_TOKEN|CONNECTOR_ID|OWNER|ORG)/,
  );
  assert.doesNotMatch(workflow, /(?:vars|inputs)\.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON/);
  assert.match(
    workflow,
    /paths:\n(?:      - .*\n)*      - "scripts\/prepare-coordinator-deploy-secrets\.mjs"/,
  );
  assert.doesNotMatch(workflow, /secrets\.CRABBOX_ARTIFACTS_(ACCESS_KEY_ID|SECRET_ACCESS_KEY)/);
  assert.doesNotMatch(workflow, /wrangler secret put/);
  assert.match(workflow, /^      clearDaytonaSnapshot:$/m);
  assert.match(workflow, /type: boolean/);
  assert.match(workflow, /CLEAR_DAYTONA_SNAPSHOT: \$\{\{ inputs\.clearDaytonaSnapshot \}\}/);
});

for (const [label, env, expected] of [
  ["no inputs", {}, undefined],
  ["snapshot only", { CRABBOX_DAYTONA_SNAPSHOT: snapshot }, { CRABBOX_DAYTONA_SNAPSHOT: snapshot }],
  [
    "artifact only",
    { CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair) },
    artifactPair,
  ],
  [
    "combined",
    {
      CRABBOX_DAYTONA_SNAPSHOT: snapshot,
      CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
    },
    { ...artifactPair, CRABBOX_DAYTONA_SNAPSHOT: snapshot },
  ],
  [
    "connector only",
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(connectorConfig) },
    connectorConfig,
  ],
  [
    "connector and lifecycle",
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(lifecycleConfig) },
    lifecycleConfig,
  ],
  [
    "all optional inputs",
    {
      CRABBOX_DAYTONA_SNAPSHOT: snapshot,
      CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(connectorConfig),
    },
    { ...artifactPair, ...connectorConfig, CRABBOX_DAYTONA_SNAPSHOT: snapshot },
  ],
  [
    "all optional inputs with lifecycle",
    {
      CRABBOX_DAYTONA_SNAPSHOT: snapshot,
      CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(lifecycleConfig),
    },
    { ...artifactPair, ...lifecycleConfig, CRABBOX_DAYTONA_SNAPSHOT: snapshot },
  ],
]) {
  test(`secrets preparation and deploy preserve exact bindings: ${label}`, (t) => {
    const prepared = runPrepare(t, env);
    assert.equal(prepared.status, 0, prepared.stderr);
    assert.equal(prepared.stderr, "");
    assert.equal(prepared.mode, expected ? 0o600 : 0o644);
    assert.deepEqual(prepared.contents ? JSON.parse(prepared.contents) : undefined, expected);
    const deployed = runDeploy(t, env);
    assert.equal(deployed.status, 0, deployed.stderr);
    assert.equal(deployed.stdout + deployed.stderr, "");
    assert.equal(deployed.events.length, 1);
    assertDeploy(deployed.events[0], expected);
  });
}

const invalidBundles = [
  ["invalid JSON", '{"synthetic-invalid-json'],
  ["whitespace JSON", " "],
  ["null", "null"],
  ["array", "[]"],
  ["string", '"synthetic-nonobject"'],
  ["number", "42"],
  ["boolean", "true"],
  ["empty object", "{}"],
  ["extra snapshot", JSON.stringify({ ...artifactPair, CRABBOX_DAYTONA_SNAPSHOT: snapshot })],
  [
    "extra session token",
    JSON.stringify({ ...artifactPair, CRABBOX_ARTIFACTS_SESSION_TOKEN: "synthetic-extra" }),
  ],
  ["extra prototype key", JSON.stringify({ ...artifactPair, ["__proto__"]: "synthetic-extra" })],
];
for (const key of Object.keys(artifactPair)) {
  const partial = { ...artifactPair };
  delete partial[key];
  invalidBundles.push([`missing ${key}`, JSON.stringify(partial)]);
  for (const value of [null, 1, false, [], {}, "", " ", "\t\r\n"]) {
    invalidBundles.push([
      `${key} is ${JSON.stringify(value)}`,
      JSON.stringify({ ...artifactPair, [key]: value }),
    ]);
  }
}
for (const [label, bundle] of invalidBundles) {
  test(`invalid bundle stops preparation and deployment without disclosure: ${label}`, (t) => {
    const env = {
      CRABBOX_ARTIFACTS_CREDENTIALS_JSON: bundle,
      CRABBOX_DAYTONA_SNAPSHOT: snapshot,
    };
    const prepared = runPrepare(t, env);
    assert.equal(prepared.status, 1);
    assert.equal(prepared.stderr, invalidBundleMessage);
    assert.equal(prepared.contents, "");
    assert.equal(prepared.mode, 0o644, "validation must precede file mutation");
    const deployed = runDeploy(t, env);
    assert.equal(deployed.status, 1);
    assert.equal(deployed.stdout, "");
    assert.equal(deployed.stderr, invalidBundleMessage);
    assert.deepEqual(deployed.events, []);
  });
}

const invalidAdapterBundles = [
  ["invalid JSON", '{"synthetic-invalid-json'],
  ["whitespace JSON", " "],
  ["null", "null"],
  ["array", "[]"],
  ["string", '"synthetic-nonobject"'],
  ["number", "42"],
  ["boolean", "true"],
  ["empty object", "{}"],
  ["extra key", JSON.stringify({ ...connectorConfig, CRABBOX_ADMIN_TOKEN: "synthetic-extra" })],
  ["prototype key", JSON.stringify({ ...connectorConfig, ["__proto__"]: "synthetic-extra" })],
  ["lifecycle without required fields", JSON.stringify({ CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN })],
  ["extra lifecycle ID", JSON.stringify({ ...lifecycleConfig, CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_ID: "synthetic-extra" })],
];
for (const value of [null, 1, false, [], {}, "", " ", "a".repeat(63), "a".repeat(65), "A".repeat(64), "g".repeat(64), ` ${lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN}`, connectorConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN]) {
  invalidAdapterBundles.push([
    `optional lifecycle token ${JSON.stringify(value)}`,
    JSON.stringify({ ...connectorConfig, CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: value }),
  ]);
}
for (const key of Object.keys(connectorConfig)) {
  const partial = { ...connectorConfig };
  delete partial[key];
  invalidAdapterBundles.push([`missing ${key}`, JSON.stringify(partial)]);
  for (const value of [null, 1, false, [], {}, "", " ", "\t\r\n"]) {
    invalidAdapterBundles.push([
      `${key} is ${JSON.stringify(value)}`,
      JSON.stringify({ ...connectorConfig, [key]: value }),
    ]);
  }
}
for (const [key, values] of [
  [
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
    ["a".repeat(63), "a".repeat(65), "A".repeat(64), "g".repeat(64), ` ${connectorConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN}`],
  ],
  [
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID",
    ["Uppercase", "-leading", "trailing-", "x".repeat(64), "example.org", "id/path", "id?query", "é"],
  ],
  [
    "CRABBOX_RUNTIME_ADAPTER_OWNER",
    [" leading", "trailing ", "x".repeat(255), "owner\nvalue", "owner\u007f", "é"],
  ],
  [
    "CRABBOX_RUNTIME_ADAPTER_ORG",
    [" leading", "trailing ", "x".repeat(64), "org\nvalue", "org\u007f", "é"],
  ],
]) {
  for (const value of values) {
    invalidAdapterBundles.push([
      `${key} domain ${JSON.stringify(value)}`,
      JSON.stringify({ ...connectorConfig, [key]: value }),
    ]);
  }
}
for (const [label, bundle] of invalidAdapterBundles) {
  test(`invalid adapter bundle stops before file writes and deployment: ${label}`, (t) => {
    const env = {
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: bundle,
      CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
      CRABBOX_DAYTONA_SNAPSHOT: snapshot,
    };
    const prepared = runPrepare(t, env);
    assert.equal(prepared.status, 1);
    assert.equal(prepared.stderr, invalidAdapterMessage);
    assert.equal(prepared.contents, "");
    assert.equal(prepared.mode, 0o644);
    const deployed = runDeploy(t, env);
    assert.equal(deployed.status, 1);
    assert.equal(deployed.stderr, invalidAdapterMessage);
    assert.equal(deployed.stdout, "");
    assert.deepEqual(deployed.events, []);
  });
}

test("connector identity boundary values are preserved exactly", (t) => {
  const expected = {
    ...connectorConfig,
    CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "a".repeat(63),
    CRABBOX_RUNTIME_ADAPTER_OWNER: "x".repeat(254),
    CRABBOX_RUNTIME_ADAPTER_ORG: "x".repeat(63),
  };
  const prepared = runPrepare(t, {
    CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(expected),
  });
  assert.equal(prepared.status, 0, prepared.stderr);
  assert.deepEqual(JSON.parse(prepared.contents), expected);
});

for (const [label, config] of [["connector", connectorConfig], ["connector and lifecycle", lifecycleConfig]]) {
  test(`${label} deployment failure retains status and removes the private file`, (t) => {
    const result = runDeploy(t, {
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(config),
      DEPLOY_EXIT_CODE: "17",
    });
    assert.equal(result.status, 17);
    assert.equal(result.events.length, 1);
    assertDeploy(result.events[0], config);
  });
}

for (const withArtifacts of [false, true]) {
  const label = withArtifacts ? "with artifact pair" : "without artifact pair";
  const env = {
    CLEAR_DAYTONA_SNAPSHOT: "true",
    CRABBOX_ARTIFACTS_CREDENTIALS_JSON: withArtifacts ? JSON.stringify(artifactPair) : "",
  };
  test(`explicit clear follows successful deployment only: ${label}`, (t) => {
    const prepared = runPrepare(t, env);
    assert.equal(prepared.status, 0, prepared.stderr);
    assert.equal(prepared.stderr, "");
    assert.deepEqual(
      prepared.contents ? JSON.parse(prepared.contents) : undefined,
      withArtifacts ? artifactPair : undefined,
    );
    const deployed = runDeploy(t, env);
    assert.equal(deployed.status, 0, deployed.stderr);
    assert.equal(deployed.stdout + deployed.stderr, "");
    assert.equal(deployed.events.length, 2);
    assertDeploy(deployed.events[0], withArtifacts ? artifactPair : undefined);
    assert.deepEqual(deployed.events[1], {
      command: "npx",
      args: ["wrangler", "secret", "bulk"],
      secrets: { CRABBOX_DAYTONA_SNAPSHOT: null },
    });
  });
  test(`snapshot and clear conflict stops before writing or deploying: ${label}`, (t) => {
    const conflicting = { ...env, CRABBOX_DAYTONA_SNAPSHOT: snapshot };
    const prepared = runPrepare(t, conflicting);
    assert.equal(prepared.status, 1);
    assert.equal(prepared.stderr, snapshotConflictMessage);
    assert.equal(prepared.contents, "");
    assert.equal(prepared.mode, 0o644);
    const deployed = runDeploy(t, conflicting);
    assert.equal(deployed.status, 1);
    assert.equal(deployed.stdout, "");
    assert.equal(deployed.stderr, snapshotConflictMessage);
    assert.deepEqual(deployed.events, []);
  });
  test(`deploy failure prevents clear and cleans temporary files: ${label}`, (t) => {
    const result = runDeploy(t, { ...env, DEPLOY_EXIT_CODE: "17" });
    assert.equal(result.status, 17);
    assert.equal(result.stdout + result.stderr, "");
    assert.equal(result.events.length, 1);
    assertDeploy(result.events[0], withArtifacts ? artifactPair : undefined);
  });
}

test("adapter revocation removes only the scoped ID before the tagged deploy", (t) => {
  const result = runDeploy(t, {
    DISABLE_SCOPED_RUNTIME_ADAPTER: "true",
    CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
  });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.events.length, 3);
  assert.deepEqual(result.events[0], {
    command: "node",
    args: ["../scripts/verify-coordinator-lease-policy.mjs", "--require-valid-snapshot"],
  });
  assert.deepEqual(result.events[1], {
    command: "npx",
    args: ["wrangler", "secret", "bulk", "--name", "crabbox-coordinator"],
    secrets: { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: null },
  });
  assertDeploy(result.events[2], artifactPair);
});

test("adapter revocation rejects any populated source bundle without mutation", (t) => {
  const result = runDeploy(t, {
    DISABLE_SCOPED_RUNTIME_ADAPTER: "true",
    CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(lifecycleConfig),
  });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /Remove CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON/);
  assert.deepEqual(result.events, []);
});

test("adapter revocation rejects other production changes in the same dispatch", (t) => {
  for (const other of [
    { CLEAR_DAYTONA_SNAPSHOT: "true" },
    { CRABBOX_ACKNOWLEDGE_LEASE_POLICY_REPLACEMENT: "1" },
    { CRABBOX_LEASE_POLICY_REPLACEMENT: "{}" },
    { CRABBOX_EXPECTED_LIVE_LEASE_POLICY_SHA256: "a".repeat(64) },
  ]) {
    const result = runDeploy(t, { DISABLE_SCOPED_RUNTIME_ADAPTER: "true", ...other });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /Dispatch runtime adapter revocation separately/);
    assert.deepEqual(result.events, []);
  }
});

test("adapter revocation stops before mutation after a failed policy snapshot", (t) => {
  const result = runDeploy(t, {
    DISABLE_SCOPED_RUNTIME_ADAPTER: "true",
    SNAPSHOT_EXIT_CODE: "17",
  });
  assert.equal(result.status, 17);
  assert.equal(result.events.length, 1);
  assert.equal(result.events[0].command, "node");
});

test("adapter revocation stops after a failed bulk mutation", (t) => {
  const result = runDeploy(t, {
    DISABLE_SCOPED_RUNTIME_ADAPTER: "true",
    BULK_EXIT_CODE: "17",
  });
  assert.equal(result.status, 17);
  assert.equal(result.events.length, 2);
  assert.equal(result.events[1].command, "npx");
});

test("invalid bundle prevents an otherwise valid clear request", (t) => {
  const result = runDeploy(t, {
    CLEAR_DAYTONA_SNAPSHOT: "true",
    CRABBOX_ARTIFACTS_CREDENTIALS_JSON: "synthetic-invalid-json",
  });
  assert.equal(result.status, 1);
  assert.equal(result.stdout, "");
  assert.equal(result.stderr, invalidBundleMessage);
  assert.deepEqual(result.events, []);
});

test("secrets preparation reports file failures without paths or values", (t) => {
  const f = fixture(t, {
    CRABBOX_ARTIFACTS_CREDENTIALS_JSON: JSON.stringify(artifactPair),
  });
  const result = spawnSync(
    process.execPath,
    [path.join(repoRoot, "scripts", "prepare-coordinator-deploy-secrets.mjs")],
    {
      env: { ...f.env, SECRETS_FILE: path.join(f.runnerTemp, "synthetic-missing-file") },
      encoding: "utf8",
    },
  );
  assert.ifError(result.error);
  assert.equal(result.status, 1);
  assert.equal(result.stdout, "");
  assert.equal(result.stderr, "::error::Unable to prepare coordinator deploy secrets file.\n");
  assert.deepEqual(fs.readdirSync(f.runnerTemp), []);
});

const requesterBinding = "CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON";
const requesterConfig = {
  adapterID: connectorConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID,
  githubAccountID: 9_000_000_000_001,
  githubOrg: "synthetic-requester-org",
};

test("private requester config travels only through the protected environment secret file", (t) => {
  assert.match(workflow, /CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON: \$\{\{ secrets\.CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON \}\}/);
  assert.doesNotMatch(workflow, /(?:vars|inputs)\.CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON/);
  const input = JSON.stringify({ ...requesterConfig }, null, 2);
  const env = {
    [requesterBinding]: input,
    CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(lifecycleConfig),
  };
  const expected = { ...lifecycleConfig, [requesterBinding]: JSON.stringify(requesterConfig) };
  const prepared = runPrepare(t, env);
  assert.equal(prepared.status, 0, prepared.stderr);
  assert.equal(prepared.mode, 0o600);
  assert.deepEqual(JSON.parse(prepared.contents), expected);
  const deployed = runDeploy(t, env);
  assert.equal(deployed.status, 0, deployed.stderr);
  assert.equal(deployed.events.length, 1);
  assertDeploy(deployed.events[0], expected);
});

test("connector disable keeps the distinct private requester source", (t) => {
  const value = JSON.stringify(requesterConfig);
  const prepared = runPrepare(t, {
    DISABLE_SCOPED_RUNTIME_ADAPTER: "true",
    [requesterBinding]: value,
  });
  assert.equal(prepared.status, 0, prepared.stderr);
  assert.deepEqual(JSON.parse(prepared.contents), { [requesterBinding]: value });
  const deployed = runDeploy(t, {
    DISABLE_SCOPED_RUNTIME_ADAPTER: "true",
    [requesterBinding]: value,
  });
  assert.equal(deployed.status, 0, deployed.stderr);
  assert.equal(deployed.events.length, 3);
  assert.deepEqual(deployed.events[1].secrets, { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: null });
  assertDeploy(deployed.events[2], { [requesterBinding]: value });
});

test("invalid, mismatched or unscoped requester input stops before secrets or deploy", (t) => {
  for (const [value, connector] of [
    ["{", lifecycleConfig],
    [JSON.stringify({ ...requesterConfig, githubAccountID: Number.MAX_SAFE_INTEGER + 1 }), lifecycleConfig],
    [JSON.stringify({ ...requesterConfig, githubOrg: "invalid.org" }), lifecycleConfig],
    [JSON.stringify({ ...requesterConfig, extra: true }), lifecycleConfig],
    [JSON.stringify({ ...requesterConfig, adapterID: "different-fixture" }), lifecycleConfig],
    [JSON.stringify(requesterConfig), connectorConfig],
  ]) {
    const env = {
      [requesterBinding]: value,
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(connector),
    };
    const prepared = runPrepare(t, env);
    assert.equal(prepared.status, 1);
    assert.equal(prepared.contents, "");
    assert.equal(prepared.mode, 0o644);
    const deployed = runDeploy(t, env);
    assert.equal(deployed.status, 1);
    assert.deepEqual(deployed.events, []);
  }
});

test("metrics require an exact connector and never echo a rejected grant", (t) => {
  const binding = "CRABBOX_POOL_METRICS_ACCESS_JSON";
  const grant = {
    teamDomain: "demo.cloudflareaccess.com",
    audience: "sample-app",
    clientID: "synthetic-reader.access",
    adapterID: lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID,
    owner: lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_OWNER,
    org: lifecycleConfig.CRABBOX_RUNTIME_ADAPTER_ORG,
  };
  const env = {
    CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(lifecycleConfig),
    [binding]: JSON.stringify(grant),
    CRABBOX_OWNER_METRICS: "true",
  };
  const result = runPrepare(t, env);
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(JSON.parse(result.contents), {
    ...lifecycleConfig, [binding]: JSON.stringify(grant), CRABBOX_OWNER_METRICS: "true",
  });
  for (const change of [{ owner: "other" }, { org: "other" }, { adapterID: "other" }, { extra: true }]) {
    const rejected = runPrepare(t, { ...env, [binding]: JSON.stringify({ ...grant, ...change }) });
    assert.equal(rejected.status, 1);
    assert.doesNotMatch(rejected.stderr, /synthetic-reader/);
  }
});

test("managed metrics pin the adapter and emit only the Worker grant", (t) => {
  const binding = "CRABBOX_POOL_METRICS_ACCESS_JSON";
  const reader = {
    teamDomain: "demo.cloudflareaccess.com",
    audience: "sample-app",
    clientID: "synthetic-reader.access",
    adapterID: connectorConfig.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID,
  };
  const managed = { ...reader, bindToConnector: true };
  const env = {
    CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON: JSON.stringify(connectorConfig),
    [binding]: JSON.stringify(managed),
  };
  const result = runPrepare(t, env);
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(JSON.parse(JSON.parse(result.contents)[binding]), {
    ...reader,
    owner: connectorConfig.CRABBOX_RUNTIME_ADAPTER_OWNER,
    org: connectorConfig.CRABBOX_RUNTIME_ADAPTER_ORG,
  });

  for (const change of [
    { adapterID: "other" }, { adapterID: undefined }, { owner: "other" }, { org: "other" },
    { extra: true }, { bindToConnector: false }, { bindToConnector: "true" },
    { bindToConnector: null }, { bindToConnector: undefined }, { clientID: "" },
  ]) {
    const rejected = runPrepare(t, { ...env, [binding]: JSON.stringify({ ...managed, ...change }) });
    assert.equal(rejected.status, 1);
    assert.equal(rejected.contents, "");
  }
  const missing = runPrepare(t, { [binding]: env[binding] });
  assert.equal(missing.status, 1);
  assert.equal(missing.contents, "");
  const revoked = runPrepare(t, { [binding]: env[binding], DISABLE_SCOPED_RUNTIME_ADAPTER: "true" });
  assert.equal(revoked.status, 0, revoked.stderr);
  assert.equal(JSON.parse(revoked.contents)[binding], "disabled");
});

test("metrics can explicitly revoke persisted Worker bindings", (t) => {
  const flags = { CRABBOX_POOL_METRICS_ACCESS_JSON: "disabled", CRABBOX_OWNER_METRICS: "false" };
  const result = runPrepare(t, flags);
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(JSON.parse(result.contents), flags);
});

test("missing metrics inputs explicitly disable both deployed routes", () => {
  assert.ok(workflow.includes("CRABBOX_POOL_METRICS_ACCESS_JSON: ${{ secrets.CRABBOX_POOL_METRICS_ACCESS_JSON || 'disabled' }}"));
  assert.ok(workflow.includes("CRABBOX_OWNER_METRICS: ${{ vars.CRABBOX_OWNER_METRICS == 'true' && 'true' || 'false' }}"));
});

test("provider admission is optional and an active KV reader requires a namespace", (t) => {
  const issuerKey = Buffer.alloc(32, 1).toString("base64");
  for (const binding of ["CRABBOX_AWS_SHARED_IMAGE_ADMISSION", "CRABBOX_AZURE_SHARED_IMAGE_ADMISSION"]) {
    assert.ok(workflow.includes(binding + ": ${{ secrets." + binding + " }}"));
    assert.equal(runPrepare(t, {[binding]: "bad"}).status, 1);
    assert.equal(runPrepare(t, {[binding]: JSON.stringify({issuerKey})}).status, 1);
    const raw = JSON.stringify({issuerKey, records: {}});
    const prepared = runPrepare(t, {[binding]: raw});
    assert.equal(prepared.status, 0, prepared.stderr);
    assert.deepEqual(JSON.parse(prepared.contents), {[binding]: raw});
    assert.equal(prepared.mode, 0o600);
  }
});

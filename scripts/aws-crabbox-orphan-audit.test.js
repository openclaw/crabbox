import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { writeExecutable } from "./test-support/smoke-fixtures.mjs";

const root = path.resolve(import.meta.dirname, "..");

function setupFakes({ active = false, invalidLeases = false, regionDiscoveryFails = false } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "crabbox-aws-orphan-audit-"));
  test.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const bin = path.join(dir, "bin");
  fs.mkdirSync(bin);
  const calls = path.join(dir, "calls.jsonl");

  writeExecutable(
    path.join(bin, "aws"),
    `#!/usr/bin/env node
const fs = require("node:fs");
const args = process.argv.slice(2);
fs.appendFileSync(process.env.CRABBOX_FAKE_CALLS, JSON.stringify(["aws", ...args]) + "\\n");

if (args[0] === "sts" && args[1] === "get-caller-identity") {
  process.stdout.write(JSON.stringify({ Account: "123456789012" }) + "\\n");
  process.exit(0);
}

if (args[0] === "ec2" && args[1] === "describe-instances") {
  process.stdout.write(JSON.stringify({
    Reservations: [{
      Instances: [{
        InstanceId: "i-orphan",
        State: { Name: "running" },
        InstanceType: "t3.small",
        LaunchTime: "2026-01-01T00:00:00Z",
        PublicIpAddress: "203.0.113.10",
        Tags: [
          { Key: "crabbox", Value: "true" },
          { Key: "lease", Value: "cbx-live" },
          { Key: "created_at", Value: "1" },
          { Key: "keep", Value: process.env.CRABBOX_FAKE_KEEP ?? "false" },
          { Key: "expires_at", Value: process.env.CRABBOX_FAKE_EXPIRY ?? "1" }
        ]
      }]
    }]
  }) + "\\n");
  process.exit(0);
}

if (args[0] === "ec2" && args[1] === "describe-regions") {
  if (process.env.CRABBOX_FAKE_REGION_DISCOVERY_FAILS === "1") {
    process.stderr.write("region discovery failed\\n");
    process.exit(42);
  }
  process.stdout.write(JSON.stringify({
    Regions: [{ RegionName: "us-east-1", OptInStatus: "opt-in-not-required" }]
  }) + "\\n");
  process.exit(0);
}

if (args[0] === "ec2" && args[1] === "terminate-instances") {
  process.stderr.write("terminate must not be called by aws-crabbox-orphan-audit\\n");
  process.exit(70);
}

process.stderr.write("unexpected aws args: " + JSON.stringify(args) + "\\n");
process.exit(64);
`,
  );

  const fakeCrabbox = path.join(dir, "crabbox");
  writeExecutable(
    fakeCrabbox,
    `#!/usr/bin/env node
const fs = require("node:fs");
fs.appendFileSync(process.env.CRABBOX_FAKE_CALLS, JSON.stringify(["crabbox", ...process.argv.slice(2)]) + "\\n");

if (process.argv.slice(2).join(" ") !== "admin leases --json -state active -limit 1000") {
  process.stderr.write("unexpected crabbox args: " + JSON.stringify(process.argv.slice(2)) + "\\n");
  process.exit(64);
}

if (process.env.CRABBOX_FAKE_INVALID_LEASES === "1") {
  process.stdout.write(JSON.stringify([{ id: "cbx-live", cloudID: "i-orphan" }, "bad-record"]) + "\\n");
} else if (process.env.CRABBOX_FAKE_ACTIVE === "1") {
  process.stdout.write(JSON.stringify([{ id: "cbx-live", cloudID: "i-orphan" }]) + "\\n");
} else {
  process.stdout.write("[]\\n");
}
`,
  );

  return {
    calls,
    env: {
      PATH: `${bin}${path.delimiter}${process.env.PATH ?? ""}`,
      HOME: process.env.HOME ?? dir,
      TMPDIR: process.env.TMPDIR ?? os.tmpdir(),
      CRABBOX_BIN: fakeCrabbox,
      CRABBOX_FAKE_ACTIVE: active ? "1" : "0",
      CRABBOX_FAKE_INVALID_LEASES: invalidLeases ? "1" : "0",
      CRABBOX_FAKE_REGION_DISCOVERY_FAILS: regionDiscoveryFails ? "1" : "0",
      CRABBOX_FAKE_CALLS: calls,
      CRABBOX_AWS_ORPHAN_AUDIT_GRACE_SECONDS: "0",
    },
  };
}

function runAudit(fake, extraArgs = [], { explicitRegion = true } = {}) {
  const args = ["scripts/aws-crabbox-orphan-audit.sh", "--profile", "test"];
  if (explicitRegion) {
    args.push("--region", "us-east-1");
  }
  args.push(...extraArgs);
  return spawnSync(
    "bash",
    args,
    {
      cwd: root,
      env: { ...process.env, ...fake.env },
      encoding: "utf8",
    },
  );
}

function readCalls(fake) {
  if (!fs.existsSync(fake.calls)) {
    return [];
  }
  return fs
    .readFileSync(fake.calls, "utf8")
    .trim()
    .split("\n")
    .filter(Boolean)
    .map((line) => JSON.parse(line));
}

test("AWS orphan audit refuses destructive termination", () => {
  const fake = setupFakes();
  const result = runAudit(fake, ["--terminate"]);

  assert.equal(result.status, 2, result.stderr || result.stdout);
  assert.match(result.stderr, /--terminate is disabled/);
  assert.deepEqual(readCalls(fake), []);
});

test("AWS orphan audit reports stale unmanaged candidates in read-only mode", () => {
  const fake = setupFakes();
  const result = runAudit(fake);

  assert.equal(result.status, 0, result.stderr || result.stdout);
  assert.match(result.stdout, /"instanceId":"i-orphan"/);
  assert.match(result.stdout, /"reason":"expired-and-orphaned"/);
  assert.equal(
    readCalls(fake).some((args) => args[0] === "aws" && args[1] === "ec2" && args[2] === "terminate-instances"),
    false,
  );
});

test("AWS orphan audit shows kept instances only after expiry and grace", () => {
  const fake = setupFakes();
  fake.env.CRABBOX_FAKE_KEEP = "true";
  const expired = runAudit(fake);
  assert.equal(expired.status, 0, expired.stderr);
  const row = JSON.parse(expired.stdout);
  assert.equal(row.keep, true);
  assert.equal(row.reason, "expired-kept");
  fake.env.CRABBOX_AWS_ORPHAN_AUDIT_GRACE_SECONDS = "900";
  for (const expiry of ["", String(Math.floor(Date.now() / 1000) - 30)]) {
    fake.env.CRABBOX_FAKE_EXPIRY = expiry;
    const protectedResult = runAudit(fake);
    assert.equal(protectedResult.status, 0, protectedResult.stderr);
    assert.equal(protectedResult.stdout, "");
  }
  fake.env.CRABBOX_FAKE_ACTIVE = "1";
  fake.env.CRABBOX_FAKE_EXPIRY = "1";
  const active = runAudit(fake);
  assert.equal(active.status, 0, active.stderr);
  assert.equal(active.stdout, "");
});

test("AWS orphan audit fails closed on malformed active lease data", () => {
  const fake = setupFakes({ invalidLeases: true });
  const result = runAudit(fake);

  assert.equal(result.status, 1, result.stderr || result.stdout);
  assert.match(result.stderr, /invalid active coordinator lease response/);
  assert.equal(
    readCalls(fake).some((args) => args[0] === "aws"),
    false,
    "AWS should not be queried when coordinator lease data is malformed",
  );
});

test("AWS orphan audit fails closed when automatic region discovery fails", () => {
  const fake = setupFakes({ regionDiscoveryFails: true });
  const result = runAudit(fake, [], { explicitRegion: false });

  assert.equal(result.status, 1, result.stderr || result.stdout);
  assert.match(result.stderr, /failed to discover enabled AWS regions for profile test/);
  assert.equal(result.stdout.trim(), "");
  assert.equal(
    readCalls(fake).some((args) => args[0] === "aws" && args[1] === "ec2" && args[2] === "describe-instances"),
    false,
    "AWS instances should not be queried when region discovery fails",
  );
});

test("AWS orphan audit suppresses candidates with an active cloud lease", () => {
  const fake = setupFakes({ active: true });
  const result = runAudit(fake);

  assert.equal(result.status, 0, result.stderr || result.stdout);
  assert.equal(result.stdout.trim(), "");
  assert.equal(
    readCalls(fake).some((args) => args[0] === "aws" && args[1] === "ec2" && args[2] === "terminate-instances"),
    false,
  );
});

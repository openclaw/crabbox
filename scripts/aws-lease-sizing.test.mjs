import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import test from "node:test";

function run(input) {
  return spawnSync(process.execPath, ["scripts/aws-lease-sizing.mjs"], {
    encoding: "utf8",
    input: typeof input === "string" ? input : JSON.stringify(input),
  });
}

function report(rows) {
  const result = run(rows);
  assert.equal(result.status, 0, result.stderr);
  assert.doesNotMatch(result.stdout + result.stderr, /private/);
  return JSON.parse(result.stdout);
}

const time = (minute) => new Date(Date.UTC(2026, 0, 1, 0, minute)).toISOString();

function lease(minute, patch = {}) {
  const telemetryHistory = [0, 5, 10].map((offset) => ({
    source: "ssh-linux",
    capturedAt: time(minute + offset),
    load1: offset,
    memoryPercent: 30 - offset,
    cpuCount: 6,
  }));
  return {
    provider: "aws",
    target: "linux",
    serverType: "c7a.2xlarge",
    org: "private-org",
    owner: "private-owner",
    profile: "private-profile",
    id: "private-lease-" + minute,
    cloudID: "private-cloud-" + minute,
    image: { id: "private-image" },
    region: "private-region",
    class: "standard",
    architecture: "amd64",
    state: "released",
    createdAt: time(minute),
    cleanupCompletedAt: time(minute + 15),
    updatedAt: time(200),
    telemetryHistory,
    telemetry: telemetryHistory.at(-1),
    ...patch,
  };
}

test("weights leases equally, deduplicates snapshots and counts only observed spans", () => {
  const rows = Array.from({ length: 10 }, (_, i) => lease(i * 25));
  rows[0].telemetryHistory[1].load1 = 100;
  const { groups } = report(rows.reverse());
  assert.deepEqual(groups, [
    {
      serverType: "c7a.2xlarge",
      leases: 10,
      samples: 30,
      measuredLeases: 10,
      sampleSpanVCPUHours: 10,
      p90PeakLoad1: 10,
      p90PeakMemoryPercent: 30,
      comparableLeases: 10,
      closeRepeatRequests: 9,
    },
  ]);
});

test("counts request admission even when instance telemetry starts much later", () => {
  const delayed = lease(35, { createdAt: time(20) });
  const [group] = report([lease(0), delayed]).groups;
  assert.equal(group.closeRepeatRequests, 1);
  assert.equal(group.sampleSpanVCPUHours, 2);
});

test("ambiguous organization labels contribute sizing data but cannot establish repeats", () => {
  const [group] = report([lease(0, { org: "unknown" }), lease(20, { org: "unknown" })]).groups;
  assert.equal(group.leases, 2);
  assert.equal(group.measuredLeases, 2);
  assert.equal(group.comparableLeases, 0);
  assert.equal(group.closeRepeatRequests, 0);
});

test("incomplete, out-of-window or conflicting samples do not imply low demand", () => {
  const rows = [lease(0), lease(30), lease(60), lease(90, { telemetryHistory: [] })];
  rows[0].telemetryHistory[0].memoryPercent = null;
  rows[1].telemetryHistory[0].cpuCount = 1;
  rows[2].telemetryHistory[0].capturedAt = time(100);
  const [group] = report(rows).groups;
  assert.equal(group.measuredLeases, 0);
  assert.equal(group.samples, 8);
  assert.equal(group.p90PeakLoad1, null);
  assert.equal(group.p90PeakMemoryPercent, null);
});

test("separates types, owners, images and scopes and excludes overlap and long gaps", () => {
  const rows = [lease(0), lease(10), lease(36)];
  for (const field of [
    "owner",
    "org",
    "image",
    "profile",
    "class",
    "region",
    "architecture",
    "serverType",
  ]) {
    rows.push(
      lease(rows.length * 20, {
        [field]:
          field === "image" ? { id: "other" } : field === "serverType" ? "m7a.large" : "other",
      }),
    );
  }
  rows.push(
    lease(240, { cleanupCompletedAt: undefined }),
    lease(260, { releaseDeletesServer: false }),
  );
  const { groups } = report(rows);
  assert.deepEqual(
    groups.map((g) => [g.serverType, g.comparableLeases, g.closeRepeatRequests]),
    [
      ["c7a.2xlarge", 10, 0],
      ["m7a.large", 1, 0],
    ],
  );
});

test("filters unsupported rows and keeps parse failures private", () => {
  const rows = [
    { provider: "azure" },
    { target: "windows" },
    { state: "active" },
    { lifecycle: "registered" },
    { serverType: "private-data" },
  ].map((patch, i) => lease(i, patch));
  assert.deepEqual(report(rows), { inputLeases: 5, groups: [] });
  for (const input of ['{"private-data":', [lease(0), lease(0)], {}]) {
    const result = run(input);
    assert.equal(result.status, 1);
    assert.equal(result.stdout, "");
    assert.doesNotMatch(result.stderr, /private/);
  }
});

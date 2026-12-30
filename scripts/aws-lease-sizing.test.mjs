import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import test from "node:test";

function run(input, ...args) {
  return spawnSync(process.execPath, ["scripts/aws-lease-sizing.mjs", ...args], {
    encoding: "utf8",
    input: typeof input === "string" ? input : JSON.stringify(input),
  });
}

function report(rows, ...args) {
  const result = run(rows, ...args);
  assert.equal(result.status, 0, result.stderr);
  assert.doesNotMatch(result.stdout + result.stderr, /private|i-[0-9a-f]{8}/);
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
    cloudID: "i-" + minute.toString(16).padStart(17, "0"),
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
      halfSizeBenchmarkLeases: 0,
      halfSizeBenchmarkSpanVCPUHours: 0,
      p90PeakLoad1: 10,
      p90PeakMemoryPercent: 30,
    },
  ]);
});

test("excludes time before the first telemetry sample from the interval", () => {
  const delayed = lease(35, { createdAt: time(20) });
  const [group] = report([lease(0), delayed]).groups;
  assert.equal(group.sampleSpanVCPUHours, 2);
});

test("keeps identical legacy and current organization labels in sizing totals only", () => {
  const { groups } = report([
    lease(0, { org: "science_team" }),
    lease(20, { org: "science_team" }),
    lease(40, { org: "unknown" }),
  ]);
  assert.deepEqual(groups, [
    {
      serverType: "c7a.2xlarge",
      leases: 3,
      samples: 9,
      measuredLeases: 3,
      sampleSpanVCPUHours: 3,
      halfSizeBenchmarkLeases: 0,
      halfSizeBenchmarkSpanVCPUHours: 0,
      p90PeakLoad1: 10,
      p90PeakMemoryPercent: 30,
    },
  ]);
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

test("groups by actual instance type across terminal states", () => {
  const rows = [
    lease(0, { serverType: "m7a.large" }),
    lease(20, { requestedServerType: "m7a.large", state: "expired" }),
    lease(40),
  ];
  assert.deepEqual(
    report(rows).groups.map((group) => [group.serverType, group.leases]),
    [
      ["c7a.2xlarge", 2],
      ["m7a.large", 1],
    ],
  );
});

test("counts allocated leases without telemetry but excludes canceled requests", () => {
  const missing = { telemetry: undefined, telemetryHistory: undefined };
  const rows = [
    lease(0, { lifecycle: "managed" }),
    lease(20, { ...missing, cloudID: "", releaseDeletesServer: true }),
    lease(40, { ...missing, cloudID: undefined }),
    lease(60, { cloudID: "0" }),
    lease(80, { cloudID: "i-abcd1234", ...missing }),
    lease(100, { lifecycle: "registered" }),
    lease(120, { lifecycle: "other" }),
    lease(140, { state: "provisioning" }),
    lease(160, { state: "failed" }),
  ];
  const { inputLeases, groups } = report(rows);
  assert.equal(inputLeases, rows.length);
  assert.equal(groups.length, 1);
  assert.equal(groups[0].leases, 2);
  assert.equal(groups[0].measuredLeases, 1);
  assert.equal(groups[0].samples, 3);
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
  for (const input of ['{"private-data":', "private-sample", [lease(0), lease(0)], {}]) {
    const result = run(input);
    assert.equal(result.status, 1);
    assert.equal(result.stdout, "");
    assert.doesNotMatch(result.stderr, /private/);
  }
});

test("screens load and memory together on densely sampled leases only", () => {
  function measured(minute, patch = {}) {
    const telemetryHistory = [3, 1.5, 0].map((offset) => ({
      source: "ssh-linux",
      capturedAt: new Date(Date.parse(time(minute)) + offset * 60_000).toISOString(),
      cpuCount: 8,
      load1: 3,
      memoryPercent: 37.5,
    }));
    return lease(minute, {
      telemetryHistory,
      telemetry: telemetryHistory[0],
      cleanupCompletedAt: time(minute + 6),
      ...patch,
    });
  }
  const busy = measured(10);
  busy.telemetryHistory[1].load1 = 3.01;
  const full = measured(20);
  full.telemetryHistory[1].memoryPercent = 37.51;
  const gap = measured(30);
  gap.telemetryHistory[1].capturedAt = time(31);
  const conflict = measured(70);
  conflict.telemetry = { ...conflict.telemetry, load1: 1 };
  const incomplete = measured(80);
  incomplete.telemetryHistory.push({ ...incomplete.telemetry, load1: null });
  const short = measured(90);
  short.telemetryHistory[0].capturedAt = time(91);
  short.cleanupCompletedAt = time(93);
  const rows = [
    measured(0),
    busy,
    full,
    gap,
    conflict,
    incomplete,
    short,
    measured(40, { createdAt: time(36) }),
    measured(50, { cleanupCompletedAt: time(57) }),
    measured(60, { cleanupCompletedAt: undefined }),
  ];
  const [group] = report(rows).groups;
  assert.equal(group.measuredLeases, rows.length);
  assert.equal(group.halfSizeBenchmarkLeases, 1);
  assert.equal(group.halfSizeBenchmarkSpanVCPUHours, 0.4);
});

test("splits sizing by recorded outcome without inferring missing keep flags", () => {
  const rows = [
    lease(0, { state: "expired", keep: true }),
    lease(20, { keep: true }),
    lease(40, { keep: false }),
    lease(60, { keep: "private-value" }),
    lease(80),
    lease(100, { keep: true, state: "active" }),
  ];
  const split = report(rows, "--by-outcome");
  assert.deepEqual(split, report(rows.reverse(), "--by-outcome"));
  assert.equal(split.inputLeases, rows.length);
  assert.deepEqual(
    split.groups.map((g) => [g.state, g.keep, g.leases, g.sampleSpanVCPUHours]),
    [
      ["expired", true, 1, 1],
      ["released", false, 1, 1],
      ["released", null, 2, 2],
      ["released", true, 1, 1],
    ],
  );
  assert.equal(report(rows).groups.length, 1);
  assert.equal(run(rows, "--private-option").status, 1);
});

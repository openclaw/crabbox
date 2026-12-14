import { readFileSync } from "node:fs";

const present = (value) => typeof value === "string" && value.trim() !== "";
const timestamp = (value) =>
  present(value) && /(Z|[+-]\d\d:\d\d)$/.test(value) ? Date.parse(value) : NaN;

function measurements(lease) {
  // The current snapshot is usually also the newest history entry.
  const byTime = new Map();
  const start = timestamp(lease.createdAt);
  const end = timestamp(lease.cleanupCompletedAt);
  let complete = Number.isFinite(end);
  if (lease.cleanupCompletedAt && !Number.isFinite(end)) return { byTime, complete: false };
  for (const point of [...(lease.telemetryHistory ?? []), lease.telemetry]) {
    if (point === undefined) continue;
    const at = timestamp(point?.capturedAt);
    if (
      !(at >= start) ||
      at > end ||
      point.source !== "ssh-linux" ||
      !Number.isSafeInteger(point.cpuCount) ||
      point.cpuCount < 1 ||
      !Number.isFinite(point.load1) ||
      point.load1 < 0 ||
      !Number.isFinite(point.memoryPercent) ||
      point.memoryPercent < 0 ||
      point.memoryPercent > 100
    ) {
      complete = false;
      continue;
    }
    const prior = byTime.get(at);
    if (
      prior &&
      (prior.cpuCount !== point.cpuCount ||
        prior.load1 !== point.load1 ||
        prior.memoryPercent !== point.memoryPercent)
    ) {
      complete = false;
    }
    byTime.set(at, point);
  }
  return { byTime, complete };
}

function p90(values) {
  return values.toSorted((a, b) => a - b)[Math.ceil(values.length * 0.9) - 1] ?? null;
}

function summarize({ rows, ...dimensions }) {
  let hours = 0;
  let samples = 0;
  let halfSizeBenchmarkLeases = 0;
  let benchmarkHours = 0;
  const loads = [];
  const memory = [];

  for (const lease of rows) {
    const { byTime: points, complete } = measurements(lease);
    samples += points.size;
    const values = [...points.values()];
    if (points.size >= 3 && values.every((p) => p.cpuCount === values[0].cpuCount)) {
      const times = [...points.keys()].sort((a, b) => a - b);
      const span = times.at(-1) - times[0];
      const cpus = values[0].cpuCount;
      const spanHours = (span * cpus) / 3_600_000;
      const peakLoad = Math.max(...values.map((p) => p.load1));
      const peakMemory = Math.max(...values.map((p) => p.memoryPercent));
      hours += spanHours;
      loads.push(peakLoad);
      memory.push(peakMemory);

      // Require coverage at both edges of the bounded ring. Leave 25% headroom
      // against half the current capacity on both dimensions of the same lease.
      if (
        complete &&
        cpus >= 2 &&
        (peakLoad / cpus) * 100 <= 37.5 &&
        peakMemory <= 37.5 &&
        span >= 120_000 &&
        times[0] - timestamp(lease.createdAt) <= 180_000 &&
        timestamp(lease.cleanupCompletedAt) - times.at(-1) <= 180_000 &&
        times.every((at, i) => i === 0 || at - times[i - 1] <= 90_000)
      ) {
        halfSizeBenchmarkLeases++;
        benchmarkHours += spanHours;
      }
    }
  }
  return {
    ...dimensions,
    leases: rows.length,
    samples,
    measuredLeases: loads.length,
    sampleSpanVCPUHours: Number(hours.toFixed(3)),
    halfSizeBenchmarkLeases,
    halfSizeBenchmarkSpanVCPUHours: Number(benchmarkHours.toFixed(3)),
    p90PeakLoad1: p90(loads),
    p90PeakMemoryPercent: p90(memory),
  };
}

function report(rows, byOutcome) {
  if (!Array.isArray(rows)) throw new Error();
  const groups = new Map();
  const ids = new Set();
  for (const row of rows) {
    if (!present(row?.id) || ids.has(row.id)) throw new Error();
    ids.add(row.id);
    if (
      row.provider !== "aws" ||
      row.target !== "linux" ||
      (row.lifecycle !== undefined && row.lifecycle !== "managed") ||
      // Admission already assigns serverType. Require an allocation ID in
      // the same form the AWS provider accepts for exact instance lookups.
      !present(row.cloudID) ||
      !/^i-[a-f0-9]{8,17}$/.test(row.cloudID) ||
      !Number.isFinite(timestamp(row.createdAt)) ||
      !["released", "expired"].includes(row.state) ||
      !present(row.serverType) ||
      !/^[a-z][a-z0-9-]*\.(?:nano|micro|small|medium|large|\d*xlarge|metal(?:-\d+xl)?)$/.test(
        row.serverType,
      )
    )
      continue;
    const dimensions = { serverType: row.serverType };
    if (byOutcome) {
      dimensions.state = row.state;
      // Older listings may omit keep. Never count unknown values as explicit false.
      dimensions.keep = typeof row.keep === "boolean" ? row.keep : null;
    }
    const key = JSON.stringify(dimensions);
    if (!groups.has(key)) groups.set(key, { ...dimensions, rows: [] });
    groups.get(key).rows.push(row);
  }
  return {
    inputLeases: rows.length,
    groups: [...groups.keys()].sort().map((key) => summarize(groups.get(key))),
  };
}

const [option, extra] = process.argv.slice(2);
if (option !== undefined && (option !== "--by-outcome" || extra !== undefined)) {
  console.error("Usage: node scripts/aws-lease-sizing.mjs [--by-outcome]");
  process.exit(1);
}

try {
  const rows = JSON.parse(readFileSync(0, "utf8"));
  console.log(JSON.stringify(report(rows, option === "--by-outcome"), null, 2));
} catch {
  // Parser exceptions may quote private lease data.
  console.error("Expected one crabbox admin leases --json array with unique lease IDs.");
  process.exitCode = 1;
}

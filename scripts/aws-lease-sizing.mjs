import { readFileSync } from "node:fs";

const present = (value) => typeof value === "string" && value.trim() !== "";
const timestamp = (value) =>
  present(value) && /(Z|[+-]\d\d:\d\d)$/.test(value) ? Date.parse(value) : NaN;

function measurements(lease) {
  // The current snapshot is usually also the newest history entry.
  const byTime = new Map();
  const start = timestamp(lease.createdAt);
  const end = timestamp(lease.cleanupCompletedAt);
  if (lease.cleanupCompletedAt && !Number.isFinite(end)) return byTime;
  for (const point of [...(lease.telemetryHistory ?? []), lease.telemetry]) {
    const at = timestamp(point?.capturedAt);
    if (!(at >= start) || at > end || point.source !== "ssh-linux") continue;
    if (
      !Number.isSafeInteger(point.cpuCount) ||
      point.cpuCount < 1 ||
      !Number.isFinite(point.load1) ||
      point.load1 < 0 ||
      !Number.isFinite(point.memoryPercent) ||
      point.memoryPercent < 0 ||
      point.memoryPercent > 100
    )
      continue;
    byTime.set(at, point);
  }
  return byTime;
}

function p90(values) {
  return values.toSorted((a, b) => a - b)[Math.ceil(values.length * 0.9) - 1] ?? null;
}

function summarize(serverType, rows) {
  let hours = 0;
  let samples = 0;
  const loads = [];
  const memory = [];

  for (const lease of rows) {
    const points = measurements(lease);
    samples += points.size;
    const values = [...points.values()];
    if (points.size >= 3 && values.every((p) => p.cpuCount === values[0].cpuCount)) {
      hours +=
        ((Math.max(...points.keys()) - Math.min(...points.keys())) * values[0].cpuCount) /
        3_600_000;
      loads.push(Math.max(...values.map((p) => p.load1)));
      memory.push(Math.max(...values.map((p) => p.memoryPercent)));
    }
  }
  return {
    serverType,
    leases: rows.length,
    samples,
    measuredLeases: loads.length,
    sampleSpanVCPUHours: Number(hours.toFixed(3)),
    p90PeakLoad1: p90(loads),
    p90PeakMemoryPercent: p90(memory),
  };
}

function report(rows) {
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
    if (!groups.has(row.serverType)) groups.set(row.serverType, []);
    groups.get(row.serverType).push(row);
  }
  return {
    inputLeases: rows.length,
    groups: [...groups.keys()].sort().map((type) => summarize(type, groups.get(type))),
  };
}

try {
  console.log(JSON.stringify(report(JSON.parse(readFileSync(0, "utf8"))), null, 2));
} catch {
  // Parser exceptions may quote private lease data.
  console.error("Expected one crabbox admin leases --json array with unique lease IDs.");
  process.exitCode = 1;
}

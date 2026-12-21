import { coordinatorDiagnosticText } from "./coordinator-diagnostics";
import type { Env, RunRecord, RunEventRecord, RunSource } from "./types";
export const workloadCategories = ["test", "build", "lint", "script", "command"] as const;
export function workloadCategory(command: string[]): string {
  if (command[0] === "--script" || command[0] === "--script-stdin") return "script";
  const category = command
    .slice(0, 3)
    .find((arg) => arg === "test" || arg === "build" || arg === "lint");
  return category ?? "command";
}

export function validCommandDigest(value: unknown): value is string {
  return typeof value === "string" && value.length === 71 && /^sha256:[a-f0-9]{64}$/.test(value);
}

// Only RFC 3339 timestamps are admissible in signed and historical views.
export function safeRunTimestamp(value: unknown): string | undefined {
  if (
    typeof value !== "string" ||
    !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(value) ||
    !Number.isFinite(Date.parse(value))
  )
    return undefined;
  return value;
}

export function workloadRetentionDays(value: string | undefined): number {
  const parsed = Number(value);
  return Number.isFinite(parsed) && parsed >= 1 ? Math.min(30, Math.trunc(parsed)) : 30;
}

export function evidenceDeadline(
  run: RunRecord,
  kind: "workload" | "diagnostic" | "record",
  workloadDays = 30,
): number {
  const timestamp = Date.parse(safeRunTimestamp(run.endedAt ?? run.startedAt) ?? "");
  if (kind === "workload") return timestamp + workloadDays * 86400000;
  if (kind === "diagnostic") return timestamp + (run.state === "failed" ? 7 : 1) * 86400000;
  const date = new Date(timestamp);
  const month = date.getUTCMonth();
  date.setUTCFullYear(date.getUTCFullYear() + 1);
  if (date.getUTCMonth() !== month) date.setUTCDate(0);
  return date.getTime();
}

const eventTypes = new Set([
  "run.started",
  "run.failed",
  "leasing.started",
  "lease.created",
  "lease.released",
  "lease.replace.started",
  "lease.replace.failed",
  "lease.replace.finished",
  "actions.hydrate.started",
  "actions.hydrate.failed",
  "actions.hydrate.finished",
  "bootstrap.waiting",
  "sync.started",
  "sync.finished",
  "script.uploaded",
  "command.started",
  "command.finished",
  "output.truncated",
  "stdout",
  "stderr",
]);
const phases = new Set([
  "starting",
  "leasing",
  "leased",
  "hydrate",
  "bootstrap",
  "sync",
  "synced",
  "script",
  "command",
  "released",
  "succeeded",
  "failed",
  "cleanup",
]);
export function safePhase(value: unknown): string | undefined {
  return typeof value === "string" && phases.has(value) ? value : undefined;
}

export function runEventSummary(event: RunEventRecord, includeData = false): RunEventRecord {
  const phase = safePhase(event.phase);
  return {
    ...(includeData && event.evidenceVersion === 1 && typeof event.data === "string"
      ? { data: event.data }
      : {}),
    runID: event.runID,
    seq: event.seq,
    createdAt: safeRunTimestamp(event.createdAt) ?? "",
    type: eventTypes.has(event.type) ? event.type : "event",
    ...(phase && { phase }),
    ...(event.stream === "stdout" || event.stream === "stderr" ? { stream: event.stream } : {}),
    ...(typeof event.leaseID === "string" && /^cbx_[a-f0-9]{12}$/.test(event.leaseID)
      ? { leaseID: event.leaseID }
      : {}),
    ...(Number.isInteger(event.exitCode) ? { exitCode: event.exitCode! } : {}),
  };
}

export function expiredEvidence(run: RunRecord, now: number, workloadDays = 30) {
  return {
    diagnostic: !(now < evidenceDeadline(run, "diagnostic")),
    workload: !(now < evidenceDeadline(run, "workload", workloadDays)),
    record: !(now < evidenceDeadline(run, "record")),
  };
}

const runClassifications = new Set([
  "true",
  "false",
  "unknown",
  "workspace",
  "artifacts",
  "cleanup",
  "resource_exhaustion",
  "sync",
  "actions_cancelled",
  "testbox_stalled_after_ready",
  "ssh",
  "provider_auth",
  "install",
  "build",
  "test",
  "model_call",
]);
export function sanitizeRunClassification(value: unknown): string | undefined {
  return typeof value === "string" && runClassifications.has(value) ? value : undefined;
}

function safeSourceField(value: unknown, pattern: RegExp, env: Env, request: Request) {
  if (typeof value !== "string" || !pattern.test(value)) return undefined;
  if (/(?:github_pat_[a-z0-9_]{12,}|gh[opur]_[a-z0-9_]{12,}|ghs_[a-z0-9._-]{36,})/i.test(value))
    return undefined;
  const normalized = value.toLowerCase();
  if (coordinatorDiagnosticText(env, value, request) !== value) return undefined;
  if (normalized !== value && coordinatorDiagnosticText(env, normalized, request) !== normalized)
    return undefined;
  return normalized;
}

export function sanitizeRunSource(
  value: unknown,
  env: Env,
  request: Request,
): RunSource | undefined {
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
  const { repository, head } = value as RunSource;
  const safeRepository = safeSourceField(
    repository,
    /^[a-z0-9_.-]{1,100}\/[a-z0-9_.-]{1,100}$/i,
    env,
    request,
  );
  const safeHead = safeSourceField(head, /^[a-f0-9]{40}$/i, env, request);
  return safeRepository || safeHead
    ? {
        ...(safeRepository ? { repository: safeRepository } : {}),
        ...(safeHead ? { head: safeHead } : {}),
      }
    : undefined;
}

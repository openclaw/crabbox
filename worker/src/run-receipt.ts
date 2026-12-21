import { bytesToBase64, base64ToBytes, sha256Hex } from "./encoding";
import { safeRunTimestamp, workloadCategories } from "./run-evidence";
import type { RunRecord, TerminalRunReceipt } from "./types";

const terminalReceiptMaxBytes = 16 * 1024;
const terminalReceiptFieldMaxBytes = 4 * 1024;
const terminalReceiptIdentityMaxBytes = 256;
const terminalReceiptClockSkewMs = 30_000;
const terminalReceiptFields = [
  "schema_version",
  "receipt_type",
  "started_at",
  "ended_at",
  "provider",
  "lease_id",
  "slug",
  "run_id",
  "command",
  "command_sha256",
  "exit_code",
  "sync_ms",
  "command_ms",
  "duration_ms",
  "log_sha256",
  "retained_log_sha256",
  "log_truncated",
  "public_key",
  "signer",
  "signature",
] as const;
const terminalReceiptSigningFields = terminalReceiptFields.filter((field) => field !== "signature");
const encoder = new TextEncoder();

export async function verifyTerminalReceipt(
  value: unknown,
  binding: {
    run: RunRecord;
    exitCode: number;
    syncMs: number;
    commandMs: number;
    log: string;
    logTruncated: boolean;
    observedAt: Date;
  },
): Promise<TerminalRunReceipt> {
  const receipt = parseTerminalReceipt(value);
  const startedAt = Date.parse(receipt.started_at);
  const endedAt = Date.parse(receipt.ended_at);
  if (
    !Number.isFinite(startedAt) ||
    !Number.isFinite(endedAt) ||
    endedAt < startedAt ||
    endedAt > binding.observedAt.getTime() + terminalReceiptClockSkewMs ||
    receipt.duration_ms !== endedAt - startedAt ||
    receipt.duration_ms < binding.syncMs + binding.commandMs
  ) {
    throw new Error("invalid terminal receipt timestamps");
  }
  if (
    startedAt !== Date.parse(binding.run.startedAt) ||
    receipt.provider !== binding.run.provider ||
    receipt.lease_id !== (binding.run.leaseID || undefined) ||
    (receipt.schema_version === 2 && binding.run.legacySlugSHA256
      ? binding.run.legacySlugSHA256 !== (await sha256Digest(encoder.encode(receipt.slug ?? "")))
      : receipt.slug !== (binding.run.slug || undefined)) ||
    receipt.run_id !== binding.run.id ||
    receipt.exit_code !== binding.exitCode ||
    receipt.sync_ms !== binding.syncMs ||
    receipt.command_ms !== binding.commandMs ||
    receipt.log_truncated !== binding.logTruncated
  ) {
    throw new Error("terminal receipt run binding mismatch");
  }
  if (
    (receipt.schema_version === 3 &&
      binding.run.evidenceVersion === 1 &&
      receipt.command !== binding.run.command[0]) ||
    receipt.command_sha256 !==
      (binding.run.commandSHA256 ?? (await commandSHA256(binding.run.command)))
  ) {
    throw new Error("terminal receipt command binding mismatch");
  }
  const retainedDigest = await sha256Digest(encoder.encode(binding.log));
  if (
    receipt.retained_log_sha256 !== retainedDigest ||
    (!binding.logTruncated && receipt.log_sha256 !== retainedDigest)
  ) {
    throw new Error("terminal receipt log binding mismatch");
  }
  const publicKey = decodeBase64(
    receipt.public_key,
    32,
    "public_key",
    receipt.schema_version === 3,
  );
  if (receipt.signer !== (await sha256Digest(publicKey))) {
    throw new Error("terminal receipt signer mismatch");
  }
  const signature = decodeBase64(receipt.signature, 64, "signature", receipt.schema_version === 3);
  const key = await crypto.subtle.importKey("raw", publicKey, "Ed25519", false, ["verify"]);
  if (
    !(await crypto.subtle.verify("Ed25519", key, signature, terminalReceiptSigningBytes(receipt)))
  ) {
    throw new Error("terminal receipt signature mismatch");
  }
  return receipt;
}

const cleanupFailures: Record<string, string> = {
  release: "The lease could not be released. Check its status before trying again.",
  release_permission:
    "Permission was denied while releasing the lease. Check your access and the lease status before trying again.",
  release_owner_changed:
    "The lease owner changed before release. Check with the current owner before taking action.",
  release_timeout: "Releasing the lease timed out. Check whether it stopped before trying again.",
  release_canceled:
    "Releasing the lease was canceled. Check whether it stopped before trying again.",
  local_cleanup:
    "The box stopped, but local cleanup failed. Retry crabbox stop for this lease on the original computer.",
  workspace_busy:
    "Cleanup could not confirm that the workspace was idle. Check for active commands before stopping or reusing the box.",
  workspace_close:
    "The workspace could not be closed. Check who is using it before stopping or reusing the box.",
  runtime:
    "The command runtime could not be cleaned up. Check for leftover command processes and files before reusing the box.",
  command_files:
    "Temporary command files may remain. Remove the forwarded environment file before reusing the host.",
  pool_scrub:
    "The workspace could not be cleaned. Keep the box out of the pool until the workspace is clean.",
  pool_return:
    "The box could not be returned to the pool. Check the pool and lease status before trying again.",
};

export function cleanupFailureMessage(reason: unknown): string | undefined {
  if (typeof reason !== "string") return undefined;
  if (Object.hasOwn(cleanupFailures, reason)) return cleanupFailures[reason];
  if (/^release_http_[45]\d{2}$/.test(reason) && reason.length === 16) {
    return `The coordinator returned HTTP ${reason.slice(-3)} during release. Check the lease status before trying again.`;
  }
  return undefined;
}

export async function terminalFinishSHA256(input: {
  exitCode: number;
  syncMs: number;
  commandMs: number;
  log: string;
  logTruncated: boolean;
  cleanupFailure?: string | undefined;
  commandStatus?: number | undefined;
  blockedStage: string | undefined;
  retryLikely: string | undefined;
  results: unknown;
  telemetry: unknown;
  receipt: TerminalRunReceipt | undefined;
}): Promise<string> {
  return sha256Digest(
    encoder.encode(
      JSON.stringify([
        input.exitCode,
        input.syncMs,
        input.commandMs,
        input.log,
        input.logTruncated,
        input.blockedStage ?? "",
        input.retryLikely ?? "",
        stableJSONValue(input.results),
        stableJSONValue(input.telemetry),
        stableJSONValue(input.receipt),
        ...(input.cleanupFailure || input.commandStatus !== undefined
          ? [input.cleanupFailure ?? null, input.commandStatus ?? null]
          : []),
      ]),
    ),
  );
}

export function sameTerminalRunBinding(left: RunRecord, right: RunRecord): boolean {
  return (
    left.provider === right.provider &&
    left.leaseID === right.leaseID &&
    left.slug === right.slug &&
    left.legacySlugSHA256 === right.legacySlugSHA256 &&
    left.startedAt === right.startedAt &&
    left.commandSHA256 === right.commandSHA256 &&
    left.command.length === right.command.length &&
    left.command.every((argument, index) => argument === right.command[index])
  );
}

function stableJSONValue(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(stableJSONValue);
  if (!value || typeof value !== "object") return value ?? null;
  return Object.fromEntries(
    Object.entries(value)
      .toSorted(([left], [right]) => left.localeCompare(right))
      .map(([key, entry]) => [key, stableJSONValue(entry)]),
  );
}

function parseTerminalReceipt(value: unknown): TerminalRunReceipt {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error("terminal receipt must be an object");
  }
  if (encoder.encode(JSON.stringify(value)).byteLength > terminalReceiptMaxBytes) {
    throw new Error("terminal receipt is too large");
  }
  const record = value as Record<string, unknown>;
  const allowed = new Set<string>(terminalReceiptFields);
  if (Object.keys(record).some((field) => !allowed.has(field))) {
    throw new Error("terminal receipt has unknown fields");
  }
  for (const field of terminalReceiptFields) {
    if ((field === "lease_id" || field === "slug") && record[field] === undefined) continue;
    if (record[field] === undefined) throw new Error(`terminal receipt is missing ${field}`);
  }
  const receipt = record as unknown as TerminalRunReceipt;
  if (
    (receipt.schema_version !== 2 && receipt.schema_version !== 3) ||
    receipt.receipt_type !== "terminal"
  ) {
    throw new Error("unsupported terminal receipt");
  }
  if (
    receipt.schema_version === 3 &&
    (!safeRunTimestamp(receipt.started_at) ||
      !safeRunTimestamp(receipt.ended_at) ||
      !workloadCategories.some((category) => category === receipt.command))
  )
    throw new Error("invalid receipt workload category");
  for (const field of [
    "started_at",
    "ended_at",
    "provider",
    "run_id",
    "command",
    "command_sha256",
    "log_sha256",
    "retained_log_sha256",
    "public_key",
    "signer",
    "signature",
  ] as const) {
    if (
      typeof receipt[field] !== "string" ||
      !receipt[field] ||
      encoder.encode(receipt[field]).byteLength > terminalReceiptFieldMaxBytes
    ) {
      throw new Error(`invalid terminal receipt ${field}`);
    }
  }
  for (const field of ["lease_id", "slug"] as const) {
    if (
      receipt[field] !== undefined &&
      (typeof receipt[field] !== "string" ||
        !receipt[field] ||
        encoder.encode(receipt[field]).byteLength > terminalReceiptIdentityMaxBytes)
    ) {
      throw new Error(`invalid terminal receipt ${field}`);
    }
  }
  for (const field of ["exit_code", "sync_ms", "command_ms", "duration_ms"] as const) {
    if (!Number.isSafeInteger(receipt[field]) || receipt[field] < 0) {
      throw new Error(`invalid terminal receipt ${field}`);
    }
  }
  if (typeof receipt.log_truncated !== "boolean") {
    throw new Error("invalid terminal receipt log_truncated");
  }
  for (const field of ["command_sha256", "log_sha256", "retained_log_sha256", "signer"] as const) {
    if (!/^sha256:[0-9a-f]{64}$/u.test(receipt[field])) {
      throw new Error(`invalid terminal receipt ${field}`);
    }
  }
  return receipt;
}

function terminalReceiptSigningBytes(receipt: TerminalRunReceipt): Uint8Array {
  return lengthPrefixedPayload(
    `crabbox-terminal-receipt-v${receipt.schema_version}\0`,
    terminalReceiptSigningFields.map((field) => String(receipt[field] ?? "")),
  );
}

export async function commandSHA256(command: string[]): Promise<string> {
  return sha256Digest(lengthPrefixedPayload("crabbox-command-v1\0", command));
}

function lengthPrefixedPayload(prefix: string, values: string[]): Uint8Array {
  const parts = [encoder.encode(prefix)];
  for (const entry of values) {
    const value = encoder.encode(entry);
    const length = new Uint8Array(4);
    new DataView(length.buffer).setUint32(0, value.byteLength);
    parts.push(length, value);
  }
  const payload = new Uint8Array(parts.reduce((total, part) => total + part.byteLength, 0));
  let offset = 0;
  for (const part of parts) {
    payload.set(part, offset);
    offset += part.byteLength;
  }
  return payload;
}

async function sha256Digest(value: BufferSource): Promise<string> {
  return `sha256:${await sha256Hex(value)}`;
}

function decodeBase64(
  value: string,
  length: number,
  field: string,
  canonical: boolean,
): Uint8Array {
  try {
    const decoded = base64ToBytes(value);
    if (decoded.byteLength === length && (!canonical || bytesToBase64(decoded) === value))
      return decoded;
  } catch {
    // Report one stable validation error below.
  }
  throw new Error(`invalid terminal receipt ${field}`);
}

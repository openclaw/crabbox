import { leaseProviderCleanupCompleted } from "./lease-cleanup";
import { publicLifetimePolicy } from "./lease-lifetime";
import { leaseHasEffectiveKeep } from "./lease-state";
import {
  MISSING_ORG_KEY,
  isCurrentOrgKey,
  isLegacyOrgKey,
  orgLabelForDisplay,
} from "./org-identity";
import {
  safeRunTimestamp,
  sanitizeRunClassification,
  validCommandDigest,
  workloadCategories,
  safePhase,
} from "./run-evidence";
import { cleanupFailureMessage } from "./run-receipt";
import { isCoordinatorProvider } from "./types";
import type { ExternalRunnerRecord, LeaseRecord, ReadyPoolEntry, RunRecord } from "./types";

export type PortalOrgKind = "missing" | "legacy" | "unsupported";
type LeaseCleanupStatus = "pending" | "failed" | "blocked" | "complete" | "retained";
export type PublicLeaseRecord = LeaseRecord & {
  cleanupStatus?: LeaseCleanupStatus;
  provisioningPhase?:
    | "preparing"
    | "provider-request"
    | "awaiting-instance"
    | "interrupted-recovering";
};
export type PortalLeaseRecord = PublicLeaseRecord & { portalOrgKind?: PortalOrgKind };
export type PortalExternalRunnerRecord = ExternalRunnerRecord & {
  portalOrgKind?: PortalOrgKind;
};

export function publicLeaseRecord(record: LeaseRecord): PublicLeaseRecord {
  const publicRecord: PublicLeaseRecord = {
    ...record,
    keep: leaseHasEffectiveKeep(record),
    org: orgLabelForDisplay(record.org),
  };
  if (record.lifetimePolicy)
    publicRecord.lifetimePolicy = publicLifetimePolicy(record.lifetimePolicy);
  if (record.provisioningRecoveryObservedAt || record.provisioningRecoveryMissingSince) {
    publicRecord.provisioningPhase = "interrupted-recovering";
  } else if (record.state === "provisioning") {
    publicRecord.provisioningPhase = record.cloudID
      ? "awaiting-instance"
      : record.provisioningRequestStartedAt
        ? "provider-request"
        : "preparing";
  }
  if (record.state === "released") {
    publicRecord.cleanupStatus = releaseCleanupStatus(record);
    if (leaseProviderCleanupCompleted(record)) {
      publicRecord.host = "";
      delete publicRecord.tailscale;
      delete publicRecord.sshHostKey;
      delete publicRecord.sshJump;
      delete publicRecord.providerAccessExpiresAt;
    }
  }
  delete publicRecord.provisioningCoordinatorVersion;
  delete publicRecord.provisioningRequestSettledAt;
  delete publicRecord.provisioningRecoveryObservedAt;
  delete publicRecord.provisioningRecoveryMissingSince;
  delete publicRecord.sshHostAllocation;
  delete publicRecord.fixedCreateIntentVersion;
  delete publicRecord.fixedCreateIntentHash;
  delete publicRecord.createAttemptID;
  delete publicRecord.createAttemptGeneration;
  return publicRecord;
}

function releaseCleanupStatus(record: LeaseRecord): LeaseCleanupStatus {
  if (record.releaseDeletesServer === false) return "retained";
  if (record.lifecycle === "registered") return "complete";
  // A retry's current claim supersedes historical failure diagnostics; failures
  // clear that claim. This is an observation, never provider deletion authority.
  if (record.cleanupStartedAt) {
    return Number.isFinite(Date.parse(record.cleanupStartedAt)) ? "pending" : "failed";
  }
  if (
    record.cleanupBlockedAt ||
    (record.deferredCleanupBlocked && !record.deferredCleanupBlocked.retryingAt)
  ) {
    return "blocked";
  }
  if (
    record.releaseDeletesServer === true &&
    Number.isFinite(Date.parse(record.provisioningRequestStartedAt ?? "")) &&
    !record.provisioningRequestSettledAt &&
    !record.provisioningRecoveryObservedAt &&
    !record.provisioningRecoveryMissingSince &&
    !record.failureError &&
    !record.cleanupFailedAt &&
    !record.cleanupAttempts
  ) {
    // Release can precede the allocation response. Keep legacy diagnostics for
    // older clients while current observers wait for the create owner's outcome.
    return "pending";
  }
  if (
    record.cleanupError ||
    record.cleanupRetryAt ||
    record.cleanupFailedAt ||
    record.cleanupAttempts ||
    record.provisioningRequestStartedAt ||
    record.provisioningRequestSettledAt ||
    record.provisioningRecoveryObservedAt ||
    record.provisioningRecoveryMissingSince ||
    record.provisioningResourceMayExist ||
    record.providerKeyCleanupPending
  ) {
    return "failed";
  }
  if (!leaseProviderCleanupCompleted(record)) return "failed";
  // A re-armed deferred candidate may still refuse, so its lease is not complete yet.
  return record.deferredCleanupBlocked ? "pending" : "complete";
}

export function publicRunRecord(record: RunRecord): RunRecord {
  const trusted = record.evidenceVersion === 1;
  const category =
    trusted && workloadCategories.some((c) => c === record.command?.[0])
      ? record.command[0]!
      : "command";
  const result: RunRecord = {
    id: record.id,
    owner: record.owner,
    org: orgLabelForDisplay(record.org),
    leaseID: /^cbx_[a-f0-9]{12}$/.test(record.leaseID) ? record.leaseID : "",
    leaseIDs: (Array.isArray(record.leaseIDs) ? record.leaseIDs : []).filter((id) =>
      /^cbx_[a-f0-9]{12}$/.test(id),
    ),
    provider: isCoordinatorProvider(record.provider) ? record.provider : "unknown",
    class: trusted ? record.class : "",
    serverType: trusted ? record.serverType : "",
    command: [category],
    state: record.state === "running" || record.state === "succeeded" ? record.state : "failed",
    startedAt: safeRunTimestamp(record.startedAt) ?? "",
    eventAppendIdempotent: true,
    logBytes: Number.isFinite(record.logBytes) ? record.logBytes : 0,
    logTruncated: record.logTruncated === true,
  };
  if (trusted) result.evidenceVersion = 1;
  if (validCommandDigest(record.commandSHA256)) result.commandSHA256 = record.commandSHA256;
  if (validCommandDigest(record.retainedLogSHA256))
    result.retainedLogSHA256 = record.retainedLogSHA256;
  const phase = safePhase(record.phase);
  if (phase) result.phase = phase;
  if (record.leaseBinding === true) result.leaseBinding = true;
  if (record.admissionFailedBeforeWork === true) result.admissionFailedBeforeWork = true;
  if (trusted && record.slug) result.slug = record.slug;
  const lastEventAt = safeRunTimestamp(record.lastEventAt);
  if (lastEventAt) result.lastEventAt = lastEventAt;
  const endedAt = safeRunTimestamp(record.endedAt);
  if (endedAt) result.endedAt = endedAt;
  for (const key of ["blockedStage", "retryLikely"] as const) {
    const value = sanitizeRunClassification(record[key]);
    if (value) result[key] = value;
  }
  if (record.cleanupFailure && cleanupFailureMessage(record.cleanupFailure))
    result.cleanupFailure = record.cleanupFailure;
  if (trusted && record.leaseOwners)
    result.leaseOwners = record.leaseOwners.map(({ owner, org }) => ({
      owner,
      org: orgLabelForDisplay(org),
    }));
  if (record.logEvicted === "retention" || record.logEvicted === "storage_pressure")
    result.logEvicted = record.logEvicted;
  for (const key of [
    "exitCode",
    "syncMs",
    "commandMs",
    "commandStatus",
    "durationMs",
    "eventCount",
    "estimatedHourlyUSD",
  ] as const) {
    if (Number.isFinite(record[key])) result[key] = record[key]!;
  }
  if (record.target === "linux" || record.target === "macos" || record.target === "windows")
    result.target = record.target;
  if (record.windowsMode === "normal" || record.windowsMode === "wsl2")
    result.windowsMode = record.windowsMode;
  return result;
}

export function publicReadyPoolEntry(entry: ReadyPoolEntry): ReadyPoolEntry {
  return {
    ...entry,
    org: orgLabelForDisplay(entry.org),
  };
}

export function publicExternalRunnerRecord(record: ExternalRunnerRecord): ExternalRunnerRecord {
  return {
    ...record,
    org: orgLabelForDisplay(record.org),
  };
}

/** Portal rows carry a non-secret identity kind so display labels never drive authorization links. */
export function portalLeaseRecord(record: LeaseRecord): PortalLeaseRecord {
  const publicRecord = publicLeaseRecord(record);
  const portalOrgKind = portalOrgKindForKey(record.org);
  return portalOrgKind ? { ...publicRecord, portalOrgKind } : publicRecord;
}

export function portalExternalRunnerRecord(
  record: ExternalRunnerRecord,
): PortalExternalRunnerRecord {
  const publicRecord = {
    ...record,
    org: orgLabelForDisplay(record.org),
  };
  const portalOrgKind = portalOrgKindForKey(record.org);
  return portalOrgKind ? { ...publicRecord, portalOrgKind } : publicRecord;
}

function portalOrgKindForKey(key: string): PortalOrgKind | undefined {
  if (key === MISSING_ORG_KEY) return "missing";
  if (isCurrentOrgKey(key)) return undefined;
  return isLegacyOrgKey(key) ? "legacy" : "unsupported";
}

import { leaseProviderCleanupCompleted } from "./lease-cleanup";
import { publicLifetimePolicy } from "./lease-lifetime";
import { leaseHasEffectiveKeep } from "./lease-state";
import {
  MISSING_ORG_KEY,
  isCurrentOrgKey,
  isLegacyOrgKey,
  orgLabelForDisplay,
} from "./org-identity";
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
  const publicRecord = {
    ...record,
    eventAppendIdempotent: true,
    org: orgLabelForDisplay(record.org),
  };
  delete publicRecord.githubVerifiedAtAdmission;
  delete publicRecord.terminalReceipt;
  delete publicRecord.terminalFinishSHA256;
  delete publicRecord.terminalLogPrefix;
  delete publicRecord.storedLogBytes;
  delete publicRecord.logIncidentHold;
  delete publicRecord.createRequestSHA256;
  if (!record.leaseOwners) {
    return publicRecord;
  }
  return {
    ...publicRecord,
    leaseOwners: record.leaseOwners.map((owner) => ({
      ...owner,
      org: orgLabelForDisplay(owner.org),
    })),
  };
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

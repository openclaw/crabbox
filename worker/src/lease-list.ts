import { validRegisteredLeaseID } from "./lease-state";
import { openStorageCursor, sealStorageCursor } from "./storage-cursor";
import type { Env, LeaseRecord } from "./types";

export const leaseListPagination = "keyset-v1";
export const leaseListPageSize = 100;

// Project before redaction clones the record, so histories never enter the response graph.
export function leaseListSummary(lease: LeaseRecord): LeaseRecord {
  const {
    creationEvents: _events,
    telemetryHistory: _telemetry,
    provisioningAttempts: _attempts,
    ...summary
  } = lease;
  return summary;
}

const leaseListContext = "crabbox/lease-list/keyset-v1";

export function leaseListCursorSecret(env: Env): string | undefined {
  return (
    env.CRABBOX_SESSION_SECRET ||
    env.CRABBOX_ADMIN_TOKEN ||
    env.CRABBOX_SHARED_TOKEN ||
    env.CRABBOX_TRUSTED_PROXY_SECRET
  );
}

export function sealLeaseListCursor(key: string, secret: string): Promise<string> {
  return sealStorageCursor(leaseListContext, key, secret);
}

export async function openLeaseListCursor(
  cursor: string,
  secret: string,
): Promise<string | undefined> {
  const key = await openStorageCursor(leaseListContext, cursor, secret);
  const id = key && /^lease(?:-maintenance|-current)?:(.+)$/.exec(key)?.[1];
  return validRegisteredLeaseID(id) ? key : undefined;
}

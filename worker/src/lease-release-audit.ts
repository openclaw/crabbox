import type { CoordinatorStorageView } from "./coordinator-runtime";
import { isRegisteredLease } from "./lease-state";
import type { LeaseRecord } from "./types";

const releaseAuditKey = (id: string) => `lease-release-audit:${id}`;

export interface LeaseReleaseAttribution {
  at: string;
  requestID: string;
  reason:
    | "release"
    | "admin-release"
    | "cancel-create"
    | "admin-retire-create"
    | "admin-delete"
    | "portal-release";
  actor:
    | { auth: "github" | "proxy" | "device"; owner: string }
    | { auth: "admin-token" | "shared-token" };
}

export interface LeaseReleaseAudit {
  generation: string;
  attribution: LeaseReleaseAttribution;
}

const requestAudits = new WeakMap<Request, { id: string; audit: LeaseReleaseAudit }>();

function releaseGeneration(lease: LeaseRecord): string | undefined {
  return isRegisteredLease(lease) || lease.workspaceID ? undefined : lease.createAttemptGeneration;
}

export function releaseAudit(
  request: Request,
  lease: LeaseRecord,
  reason: LeaseReleaseAttribution["reason"],
): LeaseReleaseAudit | undefined {
  const generation = releaseGeneration(lease);
  if (!generation || lease.state === "released") return undefined;
  const auth = request.headers.get("x-crabbox-auth");
  const owner = request.headers.get("x-crabbox-owner");
  const audit: LeaseReleaseAudit = {
    generation,
    attribution: {
      at: new Date().toISOString(),
      requestID: crypto.randomUUID(),
      reason,
      actor:
        owner && (auth === "github" || auth === "proxy" || auth === "device")
          ? { auth, owner }
          : {
              auth:
                request.headers.get("x-crabbox-admin") === "true" ? "admin-token" : "shared-token",
            },
    },
  };
  requestAudits.set(request, { id: lease.id, audit });
  return audit;
}

export async function releaseAttribution(
  storage: CoordinatorStorageView,
  lease: LeaseRecord,
): Promise<LeaseReleaseAttribution | undefined> {
  const generation = releaseGeneration(lease);
  if (!generation || lease.state !== "released") return undefined;
  const audit = await storage.get<LeaseReleaseAudit>(releaseAuditKey(lease.id));
  return audit?.generation === generation ? audit.attribution : undefined;
}

export async function releaseResponseID(
  storage: CoordinatorStorageView,
  request: Request,
): Promise<string | undefined> {
  const pending = requestAudits.get(request);
  if (!pending) return undefined;
  const saved = await storage.get<LeaseReleaseAudit>(releaseAuditKey(pending.id));
  if (
    saved?.generation === pending.audit.generation &&
    saved.attribution.requestID === pending.audit.attribution.requestID
  ) {
    return saved.attribution.requestID;
  }
  return undefined;
}

// Call only inside the transaction that commits the release. The previous
// state must still be live/history other than released, including on rollback.
export async function recordLeaseRelease(
  transaction: CoordinatorStorageView,
  previous: LeaseRecord,
  audit: LeaseReleaseAudit,
): Promise<void> {
  if (previous.state === "released" || releaseGeneration(previous) !== audit.generation) return;
  const key = releaseAuditKey(previous.id);
  const saved = await transaction.get<LeaseReleaseAudit>(key);
  if (saved?.generation !== audit.generation) await transaction.put(key, audit);
}

export function deleteLeaseReleaseAudit(
  storage: CoordinatorStorageView,
  id: string,
): Promise<unknown> {
  return storage.delete(releaseAuditKey(id));
}

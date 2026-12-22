import type { CoordinatorStorage, CoordinatorStorageView } from "./coordinator-runtime";
import { orgKeyForLabel, orgLabelFromKey } from "./org-identity";
import { validRuntimeAdapterID } from "./runtime-adapter-relay";

type RequesterBinding = { owner: string; orgKey: string; confirmed: boolean };
type RequesterBindings = Record<string, RequesterBinding>;
const githubOrgPattern = /^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?$/;
const requesterBindingsKey = "runtime-adapter-requester-bindings:v1";

type RuntimeAdapterRequesterPolicy =
  | { state: "off" }
  | { state: "invalid"; adapterID?: string }
  | { state: "bound"; adapterID: string; owner: string; orgKey: string };

export function parseRuntimeAdapterRequesterPolicy(
  raw: string | undefined,
  connectorID?: string,
): RuntimeAdapterRequesterPolicy {
  if (raw === undefined) return { state: "off" };
  let value: unknown;
  try {
    value = JSON.parse(raw);
  } catch {
    return { state: "invalid" };
  }
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    return { state: "invalid" };
  }
  const { adapterID, githubAccountID, githubOrg } = value as Record<string, unknown>;
  if (!validRuntimeAdapterID(adapterID)) return { state: "invalid" };
  if (
    (connectorID !== undefined && adapterID !== connectorID) ||
    Object.keys(value).some(
      (key) => key !== "adapterID" && key !== "githubAccountID" && key !== "githubOrg",
    ) ||
    typeof githubAccountID !== "number" ||
    !Number.isSafeInteger(githubAccountID) ||
    githubAccountID <= 0 ||
    typeof githubOrg !== "string" ||
    !githubOrgPattern.test(githubOrg)
  ) {
    return { state: "invalid", adapterID };
  }
  return {
    state: "bound",
    adapterID,
    owner: `github:${githubAccountID}`,
    orgKey: orgKeyForLabel(githubOrg),
  };
}

function requesterLeaseKey(leaseID: string): string {
  return `runtime-adapter-requester-lease:v1:${leaseID}`;
}

export async function restrictRuntimeAdapterRequesterLease(
  storage: CoordinatorStorageView,
  leaseID: string,
): Promise<void> {
  await storage.put(requesterLeaseKey(leaseID), true);
}

export async function runtimeAdapterRequesterLeaseIsRestricted(
  storage: CoordinatorStorageView,
  leaseID: string,
): Promise<boolean> {
  return (await storage.get(requesterLeaseKey(leaseID))) !== undefined;
}

function ownBinding(bindings: RequesterBindings, id: string): RequesterBinding | undefined {
  return Object.hasOwn(bindings, id) ? bindings[id] : undefined;
}

export async function readRuntimeAdapterRequesterBindings(
  storage: CoordinatorStorageView,
): Promise<RequesterBindings> {
  const stored = await storage.get<RequesterBindings>(requesterBindingsKey, { noCache: true });
  if (stored === undefined) return {};
  if (
    !stored ||
    typeof stored !== "object" ||
    Array.isArray(stored) ||
    Object.entries(stored).some(
      ([id, entry]) =>
        !validRuntimeAdapterID(id) ||
        !entry ||
        typeof entry.owner !== "string" ||
        !/^github:[1-9][0-9]*$/.test(entry.owner) ||
        !Number.isSafeInteger(Number(entry.owner.slice(7))) ||
        !githubOrgPattern.test(orgLabelFromKey(entry.orgKey) ?? "") ||
        typeof entry.confirmed !== "boolean",
    )
  ) {
    throw new Error("Invalid stored runtime adapter requester bindings");
  }
  return stored;
}

export async function hasStoredRuntimeAdapterRequesterBindings(
  storage: CoordinatorStorageView,
): Promise<boolean> {
  return Object.keys(await readRuntimeAdapterRequesterBindings(storage)).length > 0;
}

/**
 * Save the restriction before letting the coordinator grant any human access.
 * An omitted or conflicting configuration cannot reinterpret previously bound
 * resources as ordinary adapter resources.
 */
export async function loadRuntimeAdapterRequesterBindings(
  storage: CoordinatorStorage,
  policy: RuntimeAdapterRequesterPolicy,
  readOnly = false,
): Promise<RequesterBindings> {
  const existing = await readRuntimeAdapterRequesterBindings(storage);
  if (policy.state !== "bound" || ownBinding(existing, policy.adapterID)) return existing;
  if (readOnly) throw new Error("Requester binding has not been initialized");
  return storage.transaction(async (transaction) => {
    const latest = await readRuntimeAdapterRequesterBindings(transaction);
    if (ownBinding(latest, policy.adapterID)) return latest;
    const next = {
      ...latest,
      [policy.adapterID]: { owner: policy.owner, orgKey: policy.orgKey, confirmed: false },
    };
    await transaction.put(requesterBindingsKey, next);
    return next;
  });
}

export async function confirmRuntimeAdapterRequesterBinding(
  storage: CoordinatorStorage,
  policy: RuntimeAdapterRequesterPolicy,
  adapterID: string,
): Promise<void> {
  if (policy.state !== "bound" || policy.adapterID !== adapterID) return;
  await storage.transaction(async (transaction) => {
    const bindings = await readRuntimeAdapterRequesterBindings(transaction);
    const stored = ownBinding(bindings, adapterID);
    if (!stored || stored.owner !== policy.owner || stored.orgKey !== policy.orgKey) return;
    if (stored.confirmed) return;
    await transaction.put(requesterBindingsKey, {
      ...bindings,
      [adapterID]: { ...stored, confirmed: true },
    });
  });
}

/**
 * Legacy authorization continues when the binding does not cover this resource.
 * Fleet receives these headers only from verified, sanitized coordinator ingress.
 */
export function runtimeAdapterRequesterAccess(
  policy: RuntimeAdapterRequesterPolicy,
  bindings: RequesterBindings,
  adapterID: string | undefined,
  request?: Request,
): boolean | undefined {
  if (!adapterID) return undefined;
  const stored = ownBinding(bindings, adapterID);
  if (!stored && (policy.state === "off" || (policy.adapterID && policy.adapterID !== adapterID))) {
    return undefined;
  }
  if (
    policy.state !== "bound" ||
    policy.adapterID !== adapterID ||
    !stored?.confirmed ||
    stored.owner !== policy.owner ||
    stored.orgKey !== policy.orgKey ||
    !request ||
    request.headers.get("x-crabbox-auth") !== "github" ||
    request.headers.get("x-crabbox-owner") !== policy.owner ||
    !request.headers.get("x-crabbox-github-token-id") ||
    !request.headers.get("x-crabbox-github-sealed-credential")?.trim()
  ) {
    return false;
  }
  const org = request.headers.get("x-crabbox-org");
  if (!org) return false;
  try {
    return orgKeyForLabel(org) === policy.orgKey;
  } catch {
    return false;
  }
}

import { isAdminRequest, verifiedGitHubRunPrincipal } from "./auth";
import type { CoordinatorRuntime, CoordinatorStorageView } from "./coordinator-runtime";
import { orgKeyForLabel } from "./org-identity";
import { validRuntimeAdapterID } from "./runtime-adapter-relay";
import {
  hasStoredRuntimeAdapterRequesterBindings,
  parseRuntimeAdapterRequesterPolicy,
  readRuntimeAdapterRequesterBindings,
  runtimeAdapterRequesterAccess,
  runtimeAdapterRequesterLeaseIsRestricted,
} from "./runtime-adapter-requester";
import { openStorageCursor, sealStorageCursor } from "./storage-cursor";
import type { Env, LeaseRecord, RunRecord } from "./types";

export const runLogInventoryPath = "/v1/admin/run-log-inventory";
export const ownRunLogInventoryPath = "/v1/history/run-log-inventory";
const pageSize = 32;
const maxOwnRuns = 16;
const maxLeasesPerRun = 8;

function utcInstant(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const match = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?Z$/.exec(value);
  if (!match) return undefined;
  const nanoseconds = (match[2] ?? "").padEnd(9, "0");
  const canonical = `${match[1]}.${nanoseconds.slice(0, 3)}Z`;
  const date = new Date(canonical);
  return Number.isFinite(date.valueOf()) && date.toISOString() === canonical
    ? `${match[1]}.${nanoseconds}Z`
    : undefined;
}

function dispositions() {
  return { retained: 0, evicted: 0, empty: 0, unknown: 0 };
}

type RunMetadata = Pick<
  RunRecord,
  "state" | "endedAt" | "logBytes" | "logEvicted" | "storedLogBytes"
>;

function runGroup(run: RunMetadata | null, cutoff: string) {
  if (run?.state === "running") return "active";
  if (run?.state !== "succeeded" && run?.state !== "failed") return "unknownState";
  const end = utcInstant(run.endedAt);
  if (!end) return "invalidOrMissingEndedAt";
  return end < cutoff ? "finishedBefore" : "finishedAtOrAfter";
}

function logDisposition(run: RunMetadata | null) {
  if (run?.logEvicted) return "evicted";
  const bytes = run?.storedLogBytes ?? run?.logBytes;
  if (typeof bytes !== "number" || !Number.isSafeInteger(bytes) || bytes < 0) return "unknown";
  return bytes > 0 ? "retained" : "empty";
}

function emptyCounts() {
  return {
    finishedBefore: dispositions(),
    active: dispositions(),
    finishedAtOrAfter: dispositions(),
    invalidOrMissingEndedAt: dispositions(),
    unknownState: dispositions(),
  };
}

function countRun(counts: ReturnType<typeof emptyCounts>, run: RunMetadata | null, cutoff: string) {
  counts[runGroup(run, cutoff)][logDisposition(run)]++;
}

function reply(body: unknown, status = 200) {
  return Response.json(body, { status, headers: { "cache-control": "no-store" } });
}

export async function runLogInventory(request: Request, runtime: CoordinatorRuntime, env: Env) {
  if (!isAdminRequest(request)) return reply({ error: "forbidden" }, 403);
  if (request.method !== "GET") return reply({ error: "method_not_allowed" }, 405);
  const params = new URL(request.url).searchParams;
  for (const key of params.keys()) {
    if (key !== "cutoff" && key !== "cursor")
      return reply({ error: "unsupported_inventory_parameter" }, 400);
  }
  const cutoff = utcInstant(params.get("cutoff"));
  if (!cutoff || params.getAll("cutoff").length !== 1)
    return reply({ error: "invalid_cutoff" }, 400);
  if (env.CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON !== undefined)
    return reply({ error: "requester_restricted_inventory_unavailable" }, 409);
  const secret = env.CRABBOX_SESSION_SECRET || env.CRABBOX_ADMIN_TOKEN;
  if (!secret) return reply({ error: "inventory_cursor_unavailable" }, 503);
  const context = `crabbox/run-log-inventory/v1/${cutoff}`;
  const cursor = params.get("cursor");
  const startAfter = cursor ? await openStorageCursor(context, cursor, secret) : undefined;
  if (params.getAll("cursor").length > 1 || (cursor !== null && !startAfter?.startsWith("run:")))
    return reply({ error: "invalid_inventory_cursor" }, 400);

  const read = async (view: CoordinatorStorageView) => {
    if (await hasStoredRuntimeAdapterRequesterBindings(view)) return null;
    const counts = emptyCounts();
    const rows = await view.list<RunMetadata>({
      prefix: "run:",
      limit: pageSize,
      noCache: true,
      allowConcurrency: true,
      ...(startAfter && { startAfter }),
    });
    let lastKey: string | undefined;
    for (const [key, row] of rows) {
      countRun(counts, row, cutoff);
      lastKey = key;
    }
    return { counts, lastKey: rows.size === pageSize ? lastKey : undefined };
  };
  const page = runtime.readSnapshot
    ? await runtime.readSnapshot(read)
    : await runtime.storage.transaction(read);
  if (page === undefined)
    return Response.json(
      { error: "inventory_busy" },
      { status: 503, headers: { "cache-control": "no-store", "retry-after": "1" } },
    );
  if (page === null) return reply({ error: "requester_restricted_inventory_unavailable" }, 409);
  const nextCursor = page.lastKey ? await sealStorageCursor(context, page.lastKey, secret) : null;
  return reply({ cutoff: params.get("cutoff"), counts: page.counts, nextCursor });
}

type AttributedRun = RunMetadata &
  Pick<
    RunRecord,
    "id" | "owner" | "org" | "leaseID" | "leaseIDs" | "leaseBinding" | "githubVerifiedAtAdmission"
  >;

export async function ownRunLogInventory(request: Request, runtime: CoordinatorRuntime, env: Env) {
  const principal = verifiedGitHubRunPrincipal(request);
  if (!principal) return reply({ error: "forbidden" }, 403);
  if (request.method !== "GET") return reply({ error: "method_not_allowed" }, 405);
  const orgKey = orgKeyForLabel(principal.org);
  const params = new URL(request.url).searchParams;
  const cutoff = utcInstant(params.get("cutoff"));
  const ids = params.getAll("id");
  if (
    !cutoff ||
    params.getAll("cutoff").length !== 1 ||
    [...params.keys()].some((key) => key !== "cutoff" && key !== "id") ||
    ids.length > maxOwnRuns ||
    ids.some((id) => !/^run_(?:[0-9a-f]{12}|[0-9a-f]{32})$/.test(id))
  )
    return reply({ error: "invalid_inventory_parameters" }, 400);
  const policy = parseRuntimeAdapterRequesterPolicy(
    env.CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON,
    env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID ?? "",
  );
  if (policy.state === "invalid") return reply({ error: "inventory_unavailable" }, 503);
  const read = async (view: CoordinatorStorageView) => {
    const bindings = await readRuntimeAdapterRequesterBindings(view);
    if (policy.state === "bound" && !Object.hasOwn(bindings, policy.adapterID)) {
      throw new Error("requester binding unavailable");
    }
    const restricted = policy.state !== "off" || Object.keys(bindings).length > 0;
    const counts = { githubVerifiedAtAdmission: emptyCounts(), attributionOnly: emptyCounts() };
    for (const id of new Set(ids)) {
      // oxlint-disable-next-line no-await-in-loop -- keep the storage fanout bounded.
      const run = await view.get<AttributedRun>(`run:${id}`, { noCache: true });
      if (!run || run.id !== id || run.owner !== principal.owner || run.org !== orgKey) continue;
      if (
        run.leaseIDs !== undefined &&
        (!Array.isArray(run.leaseIDs) || run.leaseIDs.length > maxLeasesPerRun)
      )
        continue;
      // Unbound events can change the current lease without recording an absent previous lease.
      if (
        restricted &&
        (run.leaseBinding !== true ||
          !Array.isArray(run.leaseIDs) ||
          (run.leaseIDs.at(-1) ?? "") !== run.leaseID)
      )
        continue;
      const leases = new Set(run.leaseIDs);
      if (run.leaseID) leases.add(run.leaseID);
      if (
        leases.size > maxLeasesPerRun ||
        [...leases].some((lease) => typeof lease !== "string" || !/^cbx_[a-f0-9]{12}$/.test(lease))
      )
        continue;
      // oxlint-disable-next-line no-await-in-loop -- at most one run's backing leases in flight.
      const allowed = await Promise.all(
        [...leases].map(async (leaseID) => {
          if (await runtimeAdapterRequesterLeaseIsRestricted(view, leaseID)) return false;
          if (!restricted) return true;
          const lease = await view.get<Pick<LeaseRecord, "id" | "runtimeAdapterID">>(
            `lease:${leaseID}`,
            { noCache: true },
          );
          return (
            lease?.id === leaseID &&
            (lease.runtimeAdapterID === undefined ||
              validRuntimeAdapterID(lease.runtimeAdapterID)) &&
            runtimeAdapterRequesterAccess(policy, bindings, lease.runtimeAdapterID) !== false
          );
        }),
      );
      if (allowed.every(Boolean))
        countRun(
          run.githubVerifiedAtAdmission === true
            ? counts.githubVerifiedAtAdmission
            : counts.attributionOnly,
          run,
          cutoff,
        );
    }
    return counts;
  };
  const counts = runtime.readSnapshot
    ? await runtime.readSnapshot(read)
    : await runtime.storage.transaction(read);
  if (!counts)
    return Response.json(
      { error: "inventory_busy" },
      { status: 503, headers: { "cache-control": "no-store", "retry-after": "1" } },
    );
  return reply({
    schemaVersion: 1,
    scope: "supplied IDs only",
    cutoff: params.get("cutoff"),
    counts,
  });
}

import { isAdminRequest } from "./auth";
import type { CoordinatorRuntime, CoordinatorStorageView } from "./coordinator-runtime";
import { hasStoredRuntimeAdapterRequesterBindings } from "./runtime-adapter-requester";
import { openStorageCursor, sealStorageCursor } from "./storage-cursor";
import type { Env, RunRecord } from "./types";

export const runLogInventoryPath = "/v1/admin/run-log-inventory";
const pageSize = 32;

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
    const counts = {
      finishedBefore: dispositions(),
      active: dispositions(),
      finishedAtOrAfter: dispositions(),
      invalidOrMissingEndedAt: dispositions(),
      unknownState: dispositions(),
    };
    const rows = await view.list<RunMetadata>({
      prefix: "run:",
      limit: pageSize,
      noCache: true,
      allowConcurrency: true,
      ...(startAfter && { startAfter }),
    });
    let lastKey: string | undefined;
    for (const [key, row] of rows) {
      counts[runGroup(row, cutoff)][logDisposition(row)]++;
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

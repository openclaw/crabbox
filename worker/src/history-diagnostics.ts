import { AsyncLocalStorage } from "node:async_hooks";

// One aggregate per request, including any retried transaction callbacks.
// Only fixed labels and counts belong here. Never record keys or request data.
type Reason =
  | "cold"
  | "month"
  | "concurrentWrite"
  | "untrackedWrite"
  | "invalidKey"
  | "chargeLimit"
  | "stringLimit"
  | "rereadLimit"
  | "sparse"
  | "candidateLimit";

class HistoryCounters {
  hits = 0;
  scans = 0;
  pages = 0;
  rows = 0;
  pointReads = 0;
  overrides = 0;
  eligible = 0;
  published = 0;
  settled = 0;
  chargeBufferBytes = 0;
  chargeStrings = 0;
  chargeStringCharacters = 0;
  rereads = 0;
  changed = 0;
  declare listing?: { mode: "recent" | "page"; source: "raw" | "maintenance" | "current" };
  reasons: Partial<Record<Reason, number>> = {};

  reason(reason: Reason) {
    this.reasons[reason] = (this.reasons[reason] ?? 0) + 1;
  }
}

const current = new AsyncLocalStorage<HistoryCounters>();

export function historyCounters() {
  return current.getStore();
}

function historyRoute(request: Request) {
  const path = new URL(request.url).pathname;
  if (request.method === "GET" && path === "/v1/runs") return "runs";
  if (request.method === "GET" && path === "/v1/admin/leases") return "adminLeases";
  if (
    request.method === "POST" &&
    /^\/v1\/leases(?:\/(?:capability-aware|resource-constrained|from-checkpoint|aws-image-refresh))?$/.test(
      path,
    )
  )
    return "admission";
  if (
    request.method === "PUT" &&
    /^\/v1\/leases\/[^/]+(?:\/(?:resource-constrained|region-bound|from-checkpoint|aws-image-refresh))?$/.test(
      path,
    )
  )
    return "admission";
  return undefined;
}

export function withHistoryDiagnostics(
  request: Request,
  operation: () => Promise<Response>,
): Promise<Response> {
  const route = historyRoute(request);
  if (!route) return operation();
  const counts = new HistoryCounters();
  return current.run(counts, async () => {
    try {
      return await operation();
    } finally {
      // Always explain scans. Sample one in 32 requests served entirely from hints.
      if (
        counts.scans ||
        Object.keys(counts.reasons).length ||
        ((counts.hits || counts.listing) && Math.random() < 1 / 32)
      ) {
        console.log(JSON.stringify({ event: "coordinator.history", route, ...counts }));
      }
    }
  });
}

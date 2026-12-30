import { AsyncMutex } from "./async-mutex";
import type { CoordinatorStorageView } from "./coordinator-runtime";
import { historyCounters } from "./history-diagnostics";
import { storagePageYield, storageRecordScanBatchSize } from "./storage-scan";
import type { RunRecord } from "./types";

export type RunHint = Pick<
  RunRecord,
  | "id"
  | "startedAt"
  | "owner"
  | "org"
  | "state"
  | "leaseID"
  | "leaseIDs"
  | "leaseOwners"
  | "readers"
>;

const maxRows = 8192;
const maxCharacters = 2 * 1024 * 1024;
const maxDirty = 4 * storageRecordScanBatchSize;
const maxQueries = 8;
const maxCandidates = 1024;

// A complete set of possible IDs can answer a selective query even when
// matches lie outside the recent window. Never retain an authorization result.
class Candidates {
  readonly ids = new Set<string>();
  ready = false;

  add(id: string): boolean {
    if (id.length > 64) return false;
    this.ids.add(id);
    return this.ids.size <= maxCandidates;
  }
}

export async function* runCandidatePages(storage: CoordinatorStorageView, ids: string[]) {
  const between = storagePageYield();
  const counters = historyCounters();
  if (counters) {
    counters.hits++;
    counters.pointReads += ids.length;
  }
  // Match canonical storage order, including ties, with bounded read fan-out.
  const batch = 32;
  for (let start = 0; start < ids.length; start += batch) {
    // oxlint-disable-next-line no-await-in-loop -- only one batch may be in flight.
    const values = await Promise.all(
      ids.slice(start, start + batch).map(async (id) => {
        const key = "run:" + id;
        const run = await storage.get<RunRecord>(key, { noCache: true, allowConcurrency: true });
        return { key, run };
      }),
    );
    const page = new Map<string, RunRecord>();
    for (const { key, run } of values) if (run) page.set(key, run);
    yield page;
    // oxlint-disable-next-line no-await-in-loop -- let attachment requests enter during large reads.
    if (start + batch < ids.length) await between();
  }
}

function hint({
  id,
  startedAt,
  owner,
  org,
  state,
  leaseID,
  leaseIDs,
  leaseOwners,
  readers,
  evidenceVersion,
}: RunRecord): RunHint {
  return {
    id,
    startedAt,
    owner,
    org,
    state,
    leaseID,
    ...(leaseIDs && { leaseIDs }),
    ...(leaseOwners && { leaseOwners }),
    ...(evidenceVersion === 1 && readers && { readers }),
  };
}

function size(row: RunHint): number {
  let total =
    row.id.length +
    row.startedAt.length +
    (row.owner?.length ?? 0) +
    (row.org?.length ?? 0) +
    (row.leaseID?.length ?? 0);
  for (const reader of row.readers ?? []) total += reader.length + 8;
  for (const id of row.leaseIDs ?? []) total += id.length + 8;
  for (const entry of row.leaseOwners ?? []) total += entry.owner.length + entry.org.length + 16;
  return total;
}

type Observe = (run: RunRecord, key: string) => void;
type Scan = (observe?: Observe, ids?: string[]) => Promise<RunRecord[]>;

type Position = Pick<RunHint, "startedAt" | "id">;

function newestFirst(a: Position, b: Position): number {
  // Preserve the canonical run: key order for equal timestamps.
  return b.startedAt.localeCompare(a.startedAt) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);
}

function stateBit(state: string): number {
  switch (state) {
    case "running":
      return 1;
    case "succeeded":
      return 2;
    case "failed":
      return 4;
    default:
      return 7;
  }
}

// Bound memory independently of retention. When the window fills, drop
// its oldest half. Never insert rows beyond a known gap, even if a later
// write touches an old run. Sparse queries can fall back to the full scan.
class RecentWindow {
  // Conservative across refreshes. Even an updated row older than the cutoff
  // can introduce a new state outside the window.
  omittedStates = 0;
  readonly rows: RunHint[] = [];
  private characters = 0;
  cutoff: Position | undefined;

  add(row: RunHint): void {
    if (this.cutoff && newestFirst(row, this.cutoff) >= 0) {
      this.omittedStates |= stateBit(row.state);
      return;
    }
    this.rows.push(row);
    this.characters += size(row);
    if (this.rows.length <= maxRows && this.characters <= maxCharacters) return;
    this.rows.sort(newestFirst);
    while (this.rows.length > maxRows / 2 || this.characters > maxCharacters / 2) {
      const removed = this.rows.pop()!;
      this.omittedStates |= stateBit(removed.state);
      this.characters -= size(removed);
      this.cutoff = { id: removed.id, startedAt: removed.startedAt };
    }
  }
}

// One Fleet object owns all run writes. Hints only rule out impossible
// candidates; callers must check visibility against the actual stored record.
export class RunHistory {
  private readonly refresh = new AsyncMutex();
  private readonly queries = new Map<string, Candidates>();
  private ordered: RecentWindow | undefined;
  private dirty = new Set<string>();

  constructor(private readonly writesPending: () => boolean) {}

  invalidate(key?: unknown): void {
    if (typeof key === "string") {
      if (!key.startsWith("run:")) return;
      const id = key.slice(4);
      // Include every write, even while building and before commit. Aborts
      // may add an extra read but cannot hide a later match.
      for (const [query, entry] of this.queries) {
        if (!entry.add(id)) this.queries.delete(query);
      }
      this.dirty.add(id);
      if (this.dirty.size <= maxDirty) return;
    }
    this.ordered = undefined;
    this.queries.clear();
    this.dirty = new Set();
  }

  private async capture(
    query: string,
    possible: (row: RunHint) => boolean,
    scan: Scan,
    observe?: Observe,
  ): Promise<RunRecord[]> {
    if (!query || query.length > 2048 || this.writesPending()) return scan(observe);
    if (this.queries.size >= maxQueries) this.queries.delete(this.queries.keys().next().value!);
    const entry = new Candidates();
    this.queries.set(query, entry);
    let rows = 0;
    let valid = true;
    try {
      const result = await scan((run, key) => {
        observe?.(run, key);
        rows++;
        if (valid && (key !== "run:" + run.id || (possible(run) && !entry.add(run.id))))
          valid = false;
      });
      // Small histories are already fully covered by the shared window.
      entry.ready = valid && rows > maxRows;
      return result;
    } finally {
      if (!entry.ready && this.queries.get(query) === entry) this.queries.delete(query);
    }
  }

  async recent(
    storage: CoordinatorStorageView,
    limit: number,
    possible: (row: RunHint) => boolean,
    accept: (run: RunRecord) => Promise<boolean>,
    scan: Scan,
    state = "",
    query = "",
  ): Promise<RunRecord[]> {
    const counters = historyCounters();
    const capture = (observe?: Observe) => this.capture(query, possible, scan, observe);
    const fallback = () => {
      const entry = this.queries.get(query);
      return entry?.ready ? scan(undefined, [...entry.ids].toSorted()) : capture();
    };
    // The newest-first window can stop at the page limit. Read the complete
    // candidate set only when the window would otherwise require a scan.
    const window = await this.refresh.run(() => this.snapshot(storage, capture));
    if (!window) return scan();
    if (Array.isArray(window)) return window;
    let reads = 0;
    const recent: RunRecord[] = [];
    for (const row of window.rows) {
      if (recent.length >= limit) break;
      if (!possible(row)) continue;
      // Legacy rows may lack attribution. Avoid turning a scan into thousands
      // of individual reads when the index cannot narrow the candidates.
      if (++reads > limit + storageRecordScanBatchSize) {
        counters?.reason("candidateLimit");
        return fallback();
      }
      if (counters) counters.pointReads++;
      // oxlint-disable-next-line no-await-in-loop -- stop reading at the requested number of matches.
      const run = await storage.get<RunRecord>(`run:${row.id}`, {
        noCache: true,
        allowConcurrency: true,
      });
      // oxlint-disable-next-line no-await-in-loop -- attribution repair may require transactional reads.
      if (run && (await accept(run))) recent.push(run);
    }
    if (window.omittedStates & stateBit(state) && recent.length < limit) {
      counters?.reason("sparse");
      return fallback();
    }
    if (counters) counters.hits++;
    return recent;
  }

  private async snapshot(
    storage: CoordinatorStorageView,
    scan: Scan,
  ): Promise<RecentWindow | RunRecord[] | undefined> {
    const previous = this.ordered;
    if (previous && !this.dirty.size) return previous;
    // A transaction may have invalidated an ID before its commit. Retain
    // that invalidation until we can start a refresh free of pending writers.
    const publish = !this.writesPending();
    const counters = historyCounters();
    if (!previous) counters?.reason(publish ? "cold" : "concurrentWrite");
    if (!previous && !publish) return undefined;
    const changed = new Set(this.dirty);
    if (publish) this.dirty = new Set();
    const concurrent = this.dirty;
    try {
      const next = new RecentWindow();
      let cold: RunRecord[] | undefined;
      if (!previous) {
        // Answer this request during the initial walk, even if the history is
        // larger than the window or a sparse filter needs the oldest rows.
        let valid = true;
        cold = await scan((run, key) => {
          if (key !== `run:${run.id}`) valid = false;
          if (valid) next.add(hint(run));
        });
        if (!valid) {
          counters?.reason("invalidKey");
          return cold;
        }
      } else {
        next.cutoff = previous.cutoff;
        next.omittedStates = previous.omittedStates;
        if (counters) counters.changed += changed.size;
        for (const row of previous.rows) {
          if (!changed.has(row.id)) next.add(row);
        }
        for (const id of changed) {
          if (counters) counters.pointReads++;
          // oxlint-disable-next-line no-await-in-loop -- bound live record memory during refresh.
          const run = await storage.get<RunRecord>(`run:${id}`, {
            noCache: true,
            allowConcurrency: true,
          });
          if (run && run.id !== id) {
            counters?.reason("invalidKey");
            this.invalidate();
            return undefined;
          }
          if (run) next.add(hint(run));
        }
      }
      next.rows.sort(newestFirst);
      if (publish && this.dirty === concurrent) this.ordered = next;
      return cold ?? next;
    } catch (error) {
      this.invalidate();
      throw error;
    }
  }
}

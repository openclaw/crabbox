import { AsyncMutex } from "./async-mutex";
import type { CoordinatorStorageView } from "./coordinator-runtime";
import { historyCounters } from "./history-diagnostics";
import { storageRecordScanBatchSize } from "./storage-scan";
import type { RunRecord } from "./types";

export type RunHint = Pick<
  RunRecord,
  "id" | "startedAt" | "owner" | "org" | "state" | "leaseID" | "leaseIDs" | "leaseOwners"
>;

const maxRows = 8192;
const maxCharacters = 2 * 1024 * 1024;
const maxDirty = 4 * storageRecordScanBatchSize;

function hint({
  id,
  startedAt,
  owner,
  org,
  state,
  leaseID,
  leaseIDs,
  leaseOwners,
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
  };
}

function size(row: RunHint): number {
  let total =
    row.id.length +
    row.startedAt.length +
    (row.owner?.length ?? 0) +
    (row.org?.length ?? 0) +
    (row.leaseID?.length ?? 0);
  for (const id of row.leaseIDs ?? []) total += id.length + 8;
  for (const entry of row.leaseOwners ?? []) total += entry.owner.length + entry.org.length + 16;
  return total;
}

type Scan = (observe: (run: RunRecord, key: string) => void) => Promise<RunRecord[]>;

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
  private ordered: RecentWindow | undefined;
  private dirty = new Set<string>();

  constructor(private readonly writesPending: () => boolean) {}

  invalidate(key?: unknown): void {
    if (typeof key === "string") {
      if (!key.startsWith("run:")) return;
      this.dirty.add(key.slice(4));
      if (this.dirty.size <= maxDirty) return;
    }
    this.ordered = undefined;
    this.dirty = new Set();
  }

  async recent(
    storage: CoordinatorStorageView,
    limit: number,
    possible: (row: RunHint) => boolean,
    accept: (run: RunRecord) => Promise<boolean>,
    scan: Scan,
    state = "",
  ): Promise<RunRecord[] | undefined> {
    const counters = historyCounters();
    const window = await this.refresh.run(() => this.snapshot(storage, scan));
    if (!window || Array.isArray(window)) return window;
    let reads = 0;
    const recent: RunRecord[] = [];
    for (const row of window.rows) {
      if (recent.length >= limit) break;
      if (!possible(row)) continue;
      // Legacy rows may lack attribution. Avoid turning a scan into thousands
      // of individual reads when the index cannot narrow the candidates.
      if (++reads > limit + storageRecordScanBatchSize) {
        counters?.reason("candidateLimit");
        return undefined;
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
      return undefined;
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

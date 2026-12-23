import type { CoordinatorStorageView } from "./coordinator-runtime";
import { historyCounters } from "./history-diagnostics";
import { MonthlyCharges } from "./monthly-charges";
import { coordinatorStoragePages, storageRecordScanBatchSize } from "./storage-scan";
import type { LeaseRecord } from "./types";
import { type CostLimitUsage, hasUnboundedPricingFallback, leaseCostCanSettle } from "./usage";

// Keep the index useful beyond one page of active leases, but cap both the
// total number of live records and the number of outstanding storage reads.
const maxRereads = 4 * storageRecordScanBatchSize;

interface History {
  month: string;
  // Canonical storage order, retained across refreshes for per-row rounding.
  charges: MonthlyCharges;
  reread: Set<string>;
}

// One Durable Object owns every write. Never share this across PostgreSQL workers or
// persist it. Transactions may consume a snapshot but never publish speculative rows.
export class AdmissionHistory {
  private history: History | undefined;
  private revision = 0;
  private miss: "cold" | "rereadLimit" | "untrackedWrite" = "cold";
  private staged: { storage: CoordinatorStorageView; history?: History } | undefined;

  constructor(private readonly canPublish: (storage: CoordinatorStorageView) => boolean) {}

  // Native callbacks can retry. Only the final committed attempt can seed the
  // cache. An overlapping attempt displaces this candidate, never the live view.
  beginTransaction(storage: CoordinatorStorageView): void {
    this.staged = { storage };
  }

  finishTransaction(storage: CoordinatorStorageView, committed: boolean): void {
    if (this.staged?.storage !== storage) return;
    if (committed && this.staged.history) this.publish(this.staged.history);
    this.staged = undefined;
  }

  private publish(history: History): void {
    this.history = history;
    const counters = historyCounters();
    if (counters) counters.published++;
  }

  invalidate(key?: unknown): void {
    if (typeof key !== "string") {
      this.history = undefined;
      this.miss = "untrackedWrite";
      this.staged = undefined;
    } else {
      if (!key.startsWith("lease:")) return;
      // New reservations can be written after the accounting scan within
      // the very transaction that produced it. Reread them on the next visit.
      const id = key.slice("lease:".length);
      this.history?.reread.add(id);
      this.staged?.history?.reread.add(id);
      if (this.history && this.history.reread.size > maxRereads) {
        this.history = undefined;
        this.miss = "rereadLimit";
      }
      if (this.staged?.history && this.staged.history.reread.size > maxRereads)
        this.staged = undefined;
    }
    this.revision++;
  }

  async visit(
    storage: CoordinatorStorageView,
    usage: CostLimitUsage,
    overrides: ReadonlySet<string>,
    ownsAccess: (lease: LeaseRecord) => boolean,
    visit: (lease: LeaseRecord) => number | undefined,
  ): Promise<void> {
    const revision = this.revision;
    const history = this.history;
    const publishable = this.canPublish(storage);
    const stage = this.staged?.storage === storage ? this.staged : undefined;
    const ids = new Set(history?.reread);
    for (const id of overrides) ids.add(id);
    const counters = historyCounters();
    if (counters) counters.overrides += overrides.size;
    const eligible = publishable || !!stage;
    if (eligible && counters) counters.eligible++;
    const reread = new Set<string>();
    let valid = eligible;
    let rereadCount = 0;
    const account = (key: string, lease: LeaseRecord) => {
      const committedUSD = visit(lease);
      if (!valid) return undefined;
      if (key !== lease.id) {
        counters?.reason("invalidKey");
        valid = false;
        return undefined;
      }
      // The visitor already priced the lease and excluded settled prior-month
      // and registered records. Never cache a live or unresolved reservation.
      if (
        committedUSD === undefined ||
        overrides.has(key) ||
        !leaseCostCanSettle(lease) ||
        ownsAccess(lease) ||
        (committedUSD > 0 && hasUnboundedPricingFallback(lease))
      ) {
        if (++rereadCount <= maxRereads) reread.add(key);
        return undefined;
      }
      return committedUSD ? { lease, committedUSD } : undefined;
    };

    const reusable = history?.month === usage.month && ids.size <= maxRereads;
    let charges: MonthlyCharges | undefined;
    let settledCount = 0;
    if (history && reusable) {
      const current = new Map<string, LeaseRecord | undefined>();
      const keysToRead = [...ids].toSorted();
      if (counters) counters.pointReads += keysToRead.length;
      for (let i = 0; i < keysToRead.length; i += storageRecordScanBatchSize) {
        // oxlint-disable-next-line eslint/no-await-in-loop -- limit concurrent point reads to one page.
        await Promise.all(
          keysToRead.slice(i, i + storageRecordScanBatchSize).map(async (id) => {
            current.set(id, await storage.get<LeaseRecord>(`lease:${id}`, { noCache: true }));
          }),
        );
      }
      // Contribute nothing until concurrent invalidation has been ruled out.
      if (revision === this.revision) {
        if (counters) counters.hits++;
        charges = history.charges.replay(usage, keysToRead, eligible, (id) => {
          const lease = current.get(id);
          return lease && account(id, lease);
        });
        settledCount = charges.length;
      }
    }
    if (!charges) {
      charges = new MonthlyCharges();
      if (counters) {
        counters.scans++;
        if (!history) counters.reason(this.miss);
        else if (history.month !== usage.month) counters.reason("month");
        else if (ids.size > maxRereads) counters.reason("rereadLimit");
        if (!publishable && !stage && revision === this.revision)
          counters.reason("concurrentWrite");
      }
      for await (const page of coordinatorStoragePages<LeaseRecord>(storage, {
        prefix: "lease:",
        limit: storageRecordScanBatchSize,
        noCache: true,
      })) {
        if (counters) {
          counters.pages++;
          counters.rows += page.size;
        }
        for (const [key, lease] of page) {
          const charge = account(key.slice("lease:".length), lease);
          if (!charge) continue;
          settledCount++;
          // Keep pricing and counting after a limit, but stop packing rows.
          if (rereadCount <= maxRereads && !charges.overflow)
            charges.append(lease, charge.committedUSD);
        }
      }
    }
    if (revision !== this.revision) {
      counters?.reason("concurrentWrite");
      return;
    }
    if (!valid) return;
    if (counters) {
      counters.settled += settledCount;
      counters.rereads += rereadCount;
      counters.chargeBufferBytes += charges.bufferBytes;
      counters.chargeStrings += charges.stringCount;
      counters.chargeStringCharacters += charges.stringCharacters;
    }
    if (charges.overflow) counters?.reason(charges.overflow);
    if (rereadCount > maxRereads) counters?.reason("rereadLimit");
    if (charges.overflow || rereadCount > maxRereads) return;
    const next: History = { month: usage.month, charges, reread };
    if (stage && stage === this.staged) stage.history = next;
    else if (publishable && this.canPublish(storage)) this.publish(next);
  }
}

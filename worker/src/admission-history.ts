import type { CoordinatorStorageView } from "./coordinator-runtime";
import { historyCounters } from "./history-diagnostics";
import { coordinatorStoragePages, storageRecordScanBatchSize } from "./storage-scan";
import type { LeaseRecord } from "./types";
import {
  addCommittedCost,
  type CostLimitUsage,
  hasUnboundedPricingFallback,
  leaseCostCanSettle,
} from "./usage";

// Keep the index useful beyond one page of active leases, but cap both the
// total number of live records and the number of outstanding storage reads.
const maxRereads = 4 * storageRecordScanBatchSize;
const maxCharges = 16_384;

type Charge = Pick<LeaseRecord, "id" | "owner" | "org"> & { committedUSD: number };
interface History {
  month: string;
  // Canonical storage order, retained across refreshes for per-row rounding.
  charges: Charge[];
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

  private remember(
    history: History,
    lease: LeaseRecord,
    committedUSD: number,
    ownsAccess: (lease: LeaseRecord) => boolean,
  ): void {
    if (!leaseCostCanSettle(lease) || ownsAccess(lease)) {
      history.reread.add(lease.id);
    } else if (committedUSD) {
      // The accounting visitor already excluded registered and prior-month
      // settled records. Do not price or parse timestamps a second time.
      if (hasUnboundedPricingFallback(lease)) history.reread.add(lease.id);
      else history.charges.push({ id: lease.id, owner: lease.owner, org: lease.org, committedUSD });
    }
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
    let next: History | undefined =
      publishable || stage ? { month: usage.month, charges: [], reread: new Set() } : undefined;
    if (next && counters) counters.eligible++;
    const checkBounds = () => {
      if (!next) return;
      if (next.charges.length > maxCharges || next.reread.size > maxRereads) {
        counters?.reason(next.charges.length > maxCharges ? "chargeLimit" : "rereadLimit");
        next = undefined;
      }
    };
    const account = (key: string, lease: LeaseRecord) => {
      const charged = visit(lease);
      if (!next) return;
      if (key !== lease.id) {
        counters?.reason("invalidKey");
        next = undefined;
        return;
      }
      if (charged === undefined || overrides.has(key)) next.reread.add(key);
      else this.remember(next, lease, charged, ownsAccess);
      checkBounds();
    };

    const reusable = history?.month === usage.month && ids.size <= maxRereads;
    let hit = false;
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
        hit = true;
        if (counters) counters.hits++;
        // Merge the small sorted reread set into the already ordered settled
        // charges. A reread replaces the old charge even on deletion. Never
        // mutate the committed snapshot while refreshing inside a transaction.
        const accountCurrent = (id: string) => {
          const lease = current.get(id);
          if (lease) account(id, lease);
        };
        let i = 0;
        for (const charge of history.charges) {
          while (i < keysToRead.length && keysToRead[i]! < charge.id) {
            accountCurrent(keysToRead[i++]!);
          }
          if (keysToRead[i] === charge.id) {
            accountCurrent(keysToRead[i++]!);
            continue;
          }
          addCommittedCost(usage, charge, charge.committedUSD);
          next?.charges.push(charge);
          checkBounds();
        }
        while (i < keysToRead.length) accountCurrent(keysToRead[i++]!);
      }
    }
    if (!hit) {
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
        for (const [key, lease] of page) account(key.slice("lease:".length), lease);
      }
    }
    if (revision !== this.revision) {
      counters?.reason("concurrentWrite");
      return;
    }
    if (!next) return;
    if (counters) {
      counters.settled += next.charges.length;
      counters.rereads += next.reread.size;
    }
    if (stage && stage === this.staged) stage.history = next;
    else if (publishable && this.canPublish(storage)) this.publish(next);
  }
}

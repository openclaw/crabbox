import type { CoordinatorStorageView } from "./coordinator-runtime";
import { isRegisteredLease } from "./lease-state";
import { coordinatorStorageEntries, storageRecordScanBatchSize } from "./storage-scan";
import type { LeaseRecord } from "./types";
import {
  addCommittedCost,
  type CostLimitUsage,
  hasUnboundedPricingFallback,
  leaseCostCanSettle,
  leaseUsage,
  monthKey,
} from "./usage";

// Keep the index useful beyond one page of active leases, but cap both the
// total number of live records and the number of outstanding storage reads.
const maxRereads = 4 * storageRecordScanBatchSize;
const maxCharges = 16_384;

type Charge = Pick<LeaseRecord, "owner" | "org"> & { committedUSD: number };
interface History {
  month: string;
  charges: Map<string, Charge>;
  reread: Set<string>;
}

// One Durable Object owns every write. Never share this across PostgreSQL workers or
// persist it. Transactions may consume a snapshot but never publish speculative rows.
export class AdmissionHistory {
  private history: History | undefined;
  private revision = 0;
  private staged: { storage: CoordinatorStorageView; history?: History } | undefined;

  constructor(private readonly canPublish: (storage: CoordinatorStorageView) => boolean) {}

  // Native callbacks can retry. Only the final committed attempt can seed the
  // cache. An overlapping attempt displaces this candidate, never the live view.
  beginTransaction(storage: CoordinatorStorageView): void {
    this.staged = { storage };
  }

  finishTransaction(storage: CoordinatorStorageView, committed: boolean): void {
    if (this.staged?.storage !== storage) return;
    if (committed && this.staged.history) this.history = this.staged.history;
    this.staged = undefined;
  }

  invalidate(key?: unknown): void {
    if (typeof key !== "string") {
      this.history = undefined;
      this.staged = undefined;
    } else {
      if (!key.startsWith("lease:")) return;
      // New reservations can be written after the accounting scan within
      // the very transaction that produced it. Reread them on the next visit.
      const id = key.slice("lease:".length);
      this.history?.reread.add(id);
      this.staged?.history?.reread.add(id);
      if (this.history && this.history.reread.size > maxRereads) this.history = undefined;
      if (this.staged?.history && this.staged.history.reread.size > maxRereads)
        this.staged = undefined;
    }
    this.revision++;
  }

  private remember(
    history: History,
    lease: LeaseRecord,
    now: Date,
    ownsAccess: (lease: LeaseRecord) => boolean,
  ): void {
    if (!leaseCostCanSettle(lease) || ownsAccess(lease)) {
      history.reread.add(lease.id);
    } else if (!isRegisteredLease(lease) && monthKey(new Date(lease.createdAt)) === history.month) {
      const { committedUSD } = leaseUsage(lease, now);
      if (hasUnboundedPricingFallback(lease) && committedUSD > 0) history.reread.add(lease.id);
      else if (committedUSD)
        history.charges.set(lease.id, { owner: lease.owner, org: lease.org, committedUSD });
    }
  }

  async visit(
    storage: CoordinatorStorageView,
    usage: CostLimitUsage,
    now: Date,
    overrides: ReadonlySet<string>,
    ownsAccess: (lease: LeaseRecord) => boolean,
    visit: (lease: LeaseRecord) => void,
  ): Promise<void> {
    const revision = this.revision;
    const history = this.history;
    const publishable = this.canPublish(storage);
    const stage = this.staged?.storage === storage ? this.staged : undefined;
    const ids = new Set(history?.reread);
    for (const id of overrides) ids.add(id);
    if (history?.month === usage.month && ids.size <= maxRereads) {
      const current = new Map<string, LeaseRecord | undefined>();
      const keysToRead = [...ids];
      for (let i = 0; i < keysToRead.length; i += storageRecordScanBatchSize) {
        // oxlint-disable-next-line eslint/no-await-in-loop -- limit concurrent point reads to one page.
        await Promise.all(
          keysToRead.slice(i, i + storageRecordScanBatchSize).map(async (id) => {
            current.set(id, await storage.get<LeaseRecord>(`lease:${id}`, { noCache: true }));
          }),
        );
      }
      // A write during hydration may have changed the set itself. Fall back before
      // contributing anything to the caller's usage or access list.
      if (revision === this.revision) {
        // Verified costs may contain fractional cents. Round in canonical storage
        // order, not in two groups of settled and current records.
        const keys = new Set([...history.charges.keys(), ...ids]);
        for (const id of [...keys].toSorted()) {
          const charge = history.charges.get(id);
          const lease = current.get(id);
          if (lease) visit(lease);
          else if (charge && !current.has(id)) addCommittedCost(usage, charge, charge.committedUSD);
        }
        if (publishable && this.canPublish(storage)) {
          for (const [id, lease] of current) {
            if (!history.reread.has(id) || overrides.has(id)) continue;
            if (lease && lease.id !== id) {
              this.history = undefined;
              break;
            }
            history.charges.delete(id);
            history.reread.delete(id);
            if (lease) this.remember(history, lease, now, ownsAccess);
          }
          if (history.charges.size > maxCharges) this.history = undefined;
        }
        return;
      }
    }

    let next: History | undefined =
      publishable || stage
        ? { month: usage.month, charges: new Map(), reread: new Set() }
        : undefined;
    for await (const [key, lease] of coordinatorStorageEntries<LeaseRecord>(storage, {
      prefix: "lease:",
      limit: storageRecordScanBatchSize,
      noCache: true,
    })) {
      visit(lease);
      if (!next) continue;
      if (key !== `lease:${lease.id}`) {
        next = undefined;
        continue;
      }
      if (overrides.has(lease.id)) next.reread.add(lease.id);
      else this.remember(next, lease, now, ownsAccess);
      // Bound memory and point reads even when history or active capacity grows.
      if (next.charges.size > maxCharges || next.reread.size > maxRereads) next = undefined;
    }
    if (!next || revision !== this.revision) return;
    if (stage && stage === this.staged) stage.history = next;
    else if (publishable && this.canPublish(storage)) this.history = next;
  }
}

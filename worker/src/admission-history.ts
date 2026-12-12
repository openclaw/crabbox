import type { CoordinatorStorageView } from "./coordinator-runtime";
import { isRegisteredLease } from "./lease-state";
import { coordinatorStorageEntries, storageRecordScanBatchSize } from "./storage-scan";
import type { LeaseRecord } from "./types";
import {
  addCommittedCost,
  type CostLimitUsage,
  leaseReservesBudget,
  leaseUsage,
  monthKey,
} from "./usage";

const maxRereads = 512;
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

  constructor(private readonly canPublish: (storage: CoordinatorStorageView) => boolean) {}

  invalidate(key?: unknown): void {
    if (typeof key !== "string") {
      this.history = undefined;
    } else {
      if (!key.startsWith("lease:")) return;
      this.history?.reread.add(key.slice("lease:".length));
      if (this.history && this.history.reread.size > maxRereads) this.history = undefined;
    }
    this.revision++;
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
    if (history?.month === usage.month && history.reread.size + overrides.size <= maxRereads) {
      const ids = new Set([...history.reread, ...overrides]);
      const current = await Promise.all(
        [...ids].toSorted().map((id) => storage.get<LeaseRecord>(`lease:${id}`, { noCache: true })),
      );
      // A write during hydration may have changed the set itself. Fall back before
      // contributing anything to the caller's usage or access list.
      if (revision === this.revision) {
        for (const [id, charge] of history.charges) {
          if (!ids.has(id)) addCommittedCost(usage, charge, charge.committedUSD);
        }
        for (const lease of current) if (lease) visit(lease);
        return;
      }
    }

    let next: History | undefined = this.canPublish(storage)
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
      if (leaseReservesBudget(lease) || ownsAccess(lease)) {
        next.reread.add(lease.id);
      } else if (!isRegisteredLease(lease) && monthKey(new Date(lease.createdAt)) === usage.month) {
        const { committedUSD } = leaseUsage(lease, now);
        if (lease.pricingFallback && committedUSD > 0) next.reread.add(lease.id);
        else if (committedUSD)
          next.charges.set(lease.id, { owner: lease.owner, org: lease.org, committedUSD });
      }
      // Bound memory and point reads even when history or active capacity grows.
      if (next.charges.size > maxCharges || next.reread.size > maxRereads) next = undefined;
    }
    if (next && revision === this.revision && this.canPublish(storage)) this.history = next;
  }
}

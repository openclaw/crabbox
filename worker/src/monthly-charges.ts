import { orgMatchesForAccounting } from "./org-identity";
import type { LeaseRecord } from "./types";
import { addCommittedCost, type CostLimitUsage } from "./usage";

// At most 2.5 MiB of typed arrays per snapshot. Allocate one 20 KiB page at
// a time. The string table has independent bounds on entries and UTF-16 units.
const pageSize = 1024;
const maxPages = 128;
// The former cache retained up to three strings per charge. Keep that capacity
// for smaller histories, including distinct 320-character owners and 87-character
// encoded org keys. Cap total text even for unexpectedly long legacy records.
const previousMaxCharges = 16_384;
const smallMaxCharacters = previousMaxCharges * 512;
const largeMaxStrings = 8192;
const largeMaxCharacters = 256 * 1024;

class ChargePage {
  readonly ids = new Float64Array(pageSize);
  readonly amounts = new Float64Array(pageSize);
  readonly owners = new Uint16Array(pageSize);
  readonly orgs = new Uint16Array(pageSize);

  get byteLength(): number {
    return (
      this.ids.byteLength + this.amounts.byteLength + this.owners.byteLength + this.orgs.byteLength
    );
  }
}

type Replacement = { lease: LeaseRecord; committedUSD: number };

// Append in lease: key order. A committed index is never edited in place.
// Each amount retains its original precision until the normal per-row rounding.
export class MonthlyCharges {
  private readonly pages: ChargePage[] = [];
  private readonly strings: string[] = [];
  private readonly codes = new Map<string, number>();
  private characters = 0;
  length = 0;
  overflow: "chargeLimit" | "stringLimit" | undefined;

  get bufferBytes(): number {
    return this.pages.length * (this.pages[0]?.byteLength ?? 0);
  }

  get stringCharacters(): number {
    return this.characters;
  }

  get stringCount(): number {
    return this.strings.length;
  }

  private intern(value: string): number {
    const known = this.codes.get(value);
    if (known !== undefined) return known;
    const large = this.length > previousMaxCharges;
    const maxCharacters = large ? largeMaxCharacters : smallMaxCharacters;
    if (
      typeof value !== "string" ||
      (large && this.strings.length >= largeMaxStrings) ||
      this.characters + value.length > maxCharacters
    ) {
      this.overflow = "stringLimit";
      return -1;
    }
    this.characters += value.length;
    const code = this.strings.length;
    this.strings.push(value);
    this.codes.set(value, code);
    return code;
  }

  append(lease: LeaseRecord, committedUSD: number): void {
    // Every 48-bit ID is exactly representable. Preserve noncanonical keys
    // verbatim using negative references, including legacy IDs and leading zeros.
    const id = /^cbx_[a-f0-9]{12}$/.test(lease.id)
      ? Number.parseInt(lease.id.slice(4), 16)
      : lease.id;
    this.push(id, lease.owner, lease.org, committedUSD);
  }

  private push(id: number | string, owner: string, org: string, amount: number): void {
    const i = this.length++;
    // Keep counting through the end of an oversized scan, without growing it.
    if (this.overflow) return;
    if (i >= maxPages * pageSize) {
      this.overflow = "chargeLimit";
      return;
    }
    // At the boundary the next row might reuse every string. Check the table
    // built so far even when intern() would only return existing codes.
    if (
      i === previousMaxCharges &&
      (this.strings.length > largeMaxStrings || this.characters > largeMaxCharacters)
    ) {
      this.overflow = "stringLimit";
      return;
    }
    const key = typeof id === "number" ? id : -1 - this.intern(id);
    const ownerCode = this.intern(owner);
    const orgCode = this.intern(org);
    if (this.overflow) return;
    const offset = i % pageSize;
    if (offset === 0) this.pages.push(new ChargePage());
    const page = this.pages.at(-1)!;
    page.ids[offset] = key;
    page.amounts[offset] = amount;
    page.owners[offset] = ownerCode;
    page.orgs[offset] = orgCode;
  }

  private idAt(index: number): string {
    const id = this.pages[Math.floor(index / pageSize)]!.ids[index % pageSize]!;
    return id < 0 ? this.strings[-1 - id]! : "cbx_" + id.toString(16).padStart(12, "0");
  }

  private lowerBound(id: string, start: number): number {
    let end = this.length;
    while (start < end) {
      const mid = Math.floor((start + end) / 2);
      if (this.idAt(mid) < id) start = mid + 1;
      else end = mid;
    }
    return start;
  }

  private copyTo(target: MonthlyCharges, start: number, end: number): void {
    for (let i = start; i < end; i++) {
      const page = this.pages[Math.floor(i / pageSize)]!;
      const offset = i % pageSize;
      const id = page.ids[offset]!;
      target.push(
        id < 0 ? this.strings[-1 - id]! : id,
        this.strings[page.owners[offset]!]!,
        this.strings[page.orgs[offset]!]!,
        page.amounts[offset]!,
      );
    }
  }

  // Interleave current records with cached costs. Only rebuild when a settled
  // charge is inserted, replaced or removed. Live-only reads share the index.
  replay(
    usage: CostLimitUsage,
    sortedIDs: readonly string[],
    refresh: boolean,
    visit: (id: string) => Replacement | undefined,
  ): MonthlyCharges {
    let from = 0;
    let copied = 0;
    let next: MonthlyCharges | undefined;
    const matchesOrg: boolean[] = [];
    const addUntil = (end: number) => {
      for (; from < end; from++) {
        const page = this.pages[Math.floor(from / pageSize)]!;
        const offset = from % pageSize;
        const org = page.orgs[offset]!;
        // Legacy org keys can match multiple modern labels. Resolve each
        // distinct key once per request using the accounting predicate.
        const match = (matchesOrg[org] ??= orgMatchesForAccounting(this.strings[org]!, usage.org));
        addCommittedCost(
          usage,
          page.amounts[offset]!,
          this.strings[page.owners[offset]!] === usage.owner,
          match,
        );
      }
    };
    for (const id of sortedIDs) {
      const position = this.lowerBound(id, from);
      addUntil(position);
      const replaces = position < this.length && this.idAt(position) === id;
      if (replaces) from++;
      const replacement = visit(id);
      if (!refresh || (!replaces && !replacement)) continue;
      next ??= new MonthlyCharges();
      this.copyTo(next, copied, position);
      copied = from;
      if (replacement) next.append(replacement.lease, replacement.committedUSD);
    }
    addUntil(this.length);
    if (!next) return this;
    this.copyTo(next, copied, this.length);
    return next;
  }
}

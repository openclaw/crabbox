import type { CoordinatorStorageView } from "./coordinator-runtime";

export const storageRecordScanBatchSize = 128;

// Local Durable Object reads can resolve entirely in microtasks. Return to
// the event loop between storage pages so other requests can enter Fleet.
export function storagePageYield(interval = 4) {
  let pages = 0;
  return () =>
    ++pages % interval === 0 ? new Promise<void>((resolve) => setImmediate(resolve)) : undefined;
}

// Read ordered, bounded pages lazily. Callers own transactions, record policy,
// and early termination; a consumer that stops never fetches another page.
type ScanOptions = { prefix: string; limit: number } & NonNullable<
  Parameters<CoordinatorStorageView["list"]>[0]
>;
export async function* coordinatorStorageEntries<T>(
  storage: Pick<CoordinatorStorageView, "list">,
  options: ScanOptions,
  betweenPages?: () => Promise<void> | undefined,
): AsyncGenerator<[string, T]> {
  for await (const page of coordinatorStoragePages<T>(storage, options, betweenPages)) yield* page;
}

// Large scans with synchronous visitors need only one async iteration per page.
export async function* coordinatorStoragePages<T>(
  storage: Pick<CoordinatorStorageView, "list">,
  options: ScanOptions,
  betweenPages?: () => Promise<void> | undefined,
): AsyncGenerator<Map<string, T>> {
  let cursor = options.reverse ? options.end : options.startAfter;
  for (;;) {
    // oxlint-disable-next-line eslint/no-await-in-loop -- each page follows the previous page's final key.
    const page = await storage.list<T>({
      ...options,
      // Bounds retain their meaning in either direction: reverse pages lower the exclusive end.
      ...(cursor === undefined ? {} : options.reverse ? { end: cursor } : { startAfter: cursor }),
    });
    if (page.size === 0) return;
    yield page;
    const next = [...page.keys()].at(-1);
    if (!next || next === cursor) {
      throw new Error(`${options.prefix} record scan did not advance`);
    }
    cursor = next;
    if (page.size < options.limit) return;
    // oxlint-disable-next-line eslint/no-await-in-loop -- let the opt-in caller yield before the next page.
    if (betweenPages) await betweenPages();
  }
}

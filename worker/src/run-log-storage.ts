import type { CoordinatorStorage, CoordinatorStorageView } from "./coordinator-runtime";
import { evidenceDuePrefix, evidenceWakeKey } from "./coordinator-runtime";
import { sha256Hex } from "./encoding";
import { publicRunRecord } from "./org-records";
import { evidenceDeadline, expiredEvidence, validCommandDigest } from "./run-evidence";
import type { RunRecord } from "./types";

const stateKey = "run-log-storage:state";
const terminalPrefix = "run-log-storage:terminal:";
const reservationPrefix = "run-log-storage:reservation:";
const pageSize = 128;
const evictionBatchSize = 128;
const reservationLifetimeMs = 3_600_000;
const reservationCursorKey = "maintenance:run-reservation-cursor";
const defaultBudget = 512 * 1024 * 1024;

interface LogStorageState {
  bytes: number;
  ready: boolean;
  cursor?: string | undefined;
  warned?: boolean;
}
interface Reservation {
  prefix: string;
  bytes: number;
  createdAt: number;
  dueAt?: number;
}

export function runLogBudget(value?: string): number {
  const parsed = Number(value);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : defaultBudget;
}

function terminalKey(run: RunRecord): string {
  return `${terminalPrefix}${run.endedAt ?? run.lastEventAt ?? run.startedAt}:${run.id}`;
}

/** Payload accounting uses the same transactional store in both coordinator runtimes. */
export class RunLogStorage {
  private lastWarningAt = 0;
  private readonly activeReservations = new Set<string>();

  constructor(
    private readonly storage: CoordinatorStorage,
    private readonly budget: number,
    private readonly reading: (id: string) => boolean,
    private readonly workloadDays = 30,
    private readonly commitAndWake: CoordinatorStorage["transaction"] = (write) =>
      storage.transaction(write),
  ) {}

  private async state(storage: CoordinatorStorageView): Promise<LogStorageState> {
    const current = await storage.get<LogStorageState>(stateKey);
    if (current) return current;
    // A fresh coordinator needs no migration. Existing payloads are accounted only by maintenance.
    const payloads = await storage.list({ prefix: "runlog:", limit: 1, noCache: true });
    return { bytes: 0, ready: payloads.size === 0 };
  }

  async capacity() {
    const state = await this.state(this.storage);
    return {
      storedBytes: state.bytes,
      budgetBytes: this.budget,
      accountingComplete: state.ready,
      pressure: !state.ready || state.bytes >= this.budget * 0.8,
    };
  }

  private async save(storage: CoordinatorStorageView, state: LogStorageState): Promise<void> {
    state.warned = state.bytes >= this.budget * 0.8;
    await storage.put(stateKey, state);
  }

  async warn(): Promise<void> {
    const state = await this.storage.get<LogStorageState>(stateKey);
    if (state?.warned && Date.now() - this.lastWarningAt >= 60_000) {
      this.lastWarningAt = Date.now();
      console.warn(
        JSON.stringify({
          event: "coordinator.run_log_storage_pressure",
          storedBytes: state.bytes,
          budgetBytes: this.budget,
          accountingComplete: state.ready,
        }),
      );
    }
  }

  async reserve(prefix: string, bytes: number): Promise<boolean> {
    if (!Number.isSafeInteger(bytes) || bytes < 0 || bytes > this.budget) return false;
    this.activeReservations.add(prefix);
    try {
      await this.evictToFit(bytes);
      const reserved = await this.commitAndWake(async (storage) => {
        const state = await this.state(storage);
        if (!state.ready || state.bytes + bytes > this.budget) return false;
        state.bytes += bytes;
        const createdAt = Date.now();
        const dueAt = createdAt + reservationLifetimeMs;
        await storage.put(`${reservationPrefix}${prefix}`, { prefix, bytes, createdAt, dueAt });
        await storage.put(this.dueKey("stage:" + prefix, dueAt), dueAt);
        await this.refreshWake(storage);
        await this.save(storage, state);
        return true;
      });
      if (!reserved) this.release(prefix);
      return reserved;
    } catch (error) {
      this.activeReservations.delete(prefix);
      throw error;
    }
  }

  async account(storage: CoordinatorStorageView, run: RunRecord): Promise<void> {
    if (run.storedLogBytes !== undefined) return;
    const state = await this.state(storage);
    run.storedLogBytes = run.logEvicted ? 0 : Math.max(0, run.logBytes || 0);
    state.bytes += run.storedLogBytes;
    await this.save(storage, state);
  }

  async index(storage: CoordinatorStorageView, run: RunRecord): Promise<void> {
    if (
      run.evidenceVersion === 1 &&
      !run.logIncidentHold &&
      run.state !== "running" &&
      (run.storedLogBytes ?? 0) > 0
    ) {
      await storage.put(terminalKey(run), run.id);
    }
  }

  async incidentHold(storage: CoordinatorStorageView, run: RunRecord, place: boolean) {
    const status =
      run.state === "running"
        ? "running"
        : (run.logEvicted ?? ((run.storedLogBytes ?? run.logBytes) > 0 ? "retained" : "empty"));
    if (place && status === "retained" && !run.logIncidentHold) {
      run.logIncidentHold = true;
      await storage.put(`run:${run.id}`, run);
      await storage.delete(terminalKey(run));
    }
    return { runID: run.id, held: run.logIncidentHold === true, status };
  }

  async commit(storage: CoordinatorStorageView, run: RunRecord, prefix: string, retained: boolean) {
    // The reservation already counts staged bytes. Publish its ownership atomically with the run.
    if (retained) {
      const reservation = await storage.get<Reservation>(`${reservationPrefix}${prefix}`);
      if (!reservation) throw new Error("run log reservation missing");
      run.storedLogBytes = (run.storedLogBytes ?? 0) + reservation.bytes;
      await storage.delete(`${reservationPrefix}${prefix}`);
      if (reservation.dueAt !== undefined) {
        await storage.delete(this.dueKey("stage:" + prefix, reservation.dueAt));
        await this.refreshWake(storage);
      }
    } else {
      run.logEvicted = "storage_pressure";
      run.storedLogBytes ??= 0;
    }
    await this.index(storage, run);
  }

  release(prefix: string): void {
    this.activeReservations.delete(prefix);
  }

  private validStagePrefix(prefix: string): boolean {
    return /^runlog:run_[a-z0-9_]{1,80}:finish:[a-f0-9]{64}:[a-f0-9-]{36}:$/.test(prefix);
  }

  async discard(prefix: string): Promise<void> {
    if (!this.validStagePrefix(prefix)) return;
    await this.storage.transaction(async (storage) => {
      const reservation = await storage.get<Reservation>(`${reservationPrefix}${prefix}`);
      if (reservation?.prefix !== prefix) return;
      if (!(await this.deletePayloadPage(storage, prefix))) return;
      const state = await this.state(storage);
      state.bytes = Math.max(0, state.bytes - reservation.bytes);
      await storage.delete(`${reservationPrefix}${prefix}`);
      if (reservation.dueAt !== undefined) {
        await storage.delete(this.dueKey("stage:" + prefix, reservation.dueAt));
        await this.refreshWake(storage);
      }
      await this.save(storage, state);
    });
    this.release(prefix);
  }

  private async deletePayloadPage(
    storage: CoordinatorStorageView,
    prefix: string,
  ): Promise<boolean> {
    // One extra key distinguishes an exact full page from a continuation.
    const page = await storage.list({ prefix, limit: pageSize + 1, noCache: true });
    await Promise.all([...page.keys()].slice(0, pageSize).map((key) => storage.delete(key)));
    return page.size <= pageSize;
  }

  async evict(
    id: string,
    reason: "storage_pressure" | "retention",
    cutoff?: number,
    indexKey?: string,
  ): Promise<boolean> {
    return this.storage.transaction(async (storage) => {
      const run = await storage.get<RunRecord>(`run:${id}`);
      if (!run || (indexKey && indexKey !== terminalKey(run))) {
        if (indexKey) await storage.delete(indexKey);
        return false;
      }
      if (run.evidenceVersion !== 1) {
        if (indexKey) await storage.delete(indexKey);
        return false;
      }
      if (run.logIncidentHold || run.state === "running" || this.reading(id)) return false;
      const ended = Date.parse(run.endedAt ?? run.lastEventAt ?? run.startedAt);
      if (cutoff !== undefined && (!Number.isFinite(ended) || ended > cutoff)) return false;
      if (run.logEvicted && !run.storedLogBytes) {
        if (indexKey) await storage.delete(indexKey);
        return false;
      }
      // An uncommitted sibling attempt owns a separate reservation and tally.
      const prefix = run.terminalLogPrefix?.startsWith(`runlog:${id}:finish:`)
        ? run.terminalLogPrefix
        : `runlog:${id}:chunk:`;
      if (!(await this.deletePayloadPage(storage, prefix))) return false;
      await storage.delete(`runlog:${id}`);
      const state = await this.state(storage);
      state.bytes = Math.max(0, state.bytes - (run.storedLogBytes ?? 0));
      run.storedLogBytes = 0;
      run.logEvicted = reason;
      await storage.put(`run:${id}`, run);
      await storage.delete(terminalKey(run));
      await this.save(storage, state);
      return true;
    });
  }

  private dueKey(id: string, at: number): string {
    return evidenceDuePrefix + new Date(at).toISOString() + ":" + id;
  }

  // The run row and its single next deadline change in the same transaction.
  async setDeadline(storage: CoordinatorStorageView, run: RunRecord, at?: number): Promise<void> {
    if (run.evidenceVersion !== 1 || run.evidenceDueAt === at) return;
    if (Number.isFinite(run.evidenceDueAt))
      await storage.delete(this.dueKey(run.id, run.evidenceDueAt!));
    if (at === undefined) delete run.evidenceDueAt;
    else {
      run.evidenceDueAt = at;
      await storage.put(this.dueKey(run.id, at), at);
    }
    await this.refreshWake(storage);
  }

  private async refreshWake(storage: CoordinatorStorageView): Promise<void> {
    const earliest = (await storage.list<number>({ prefix: evidenceDuePrefix, limit: 1 }))
      .values()
      .next().value;
    if (earliest === undefined) await storage.delete(evidenceWakeKey);
    else await storage.put(evidenceWakeKey, earliest);
  }

  private async scheduleReservation(prefix: string, at: number): Promise<void> {
    if (!this.validStagePrefix(prefix)) return;
    await this.storage.transaction(async (storage) => {
      const key = reservationPrefix + prefix;
      const current = await storage.get<Reservation>(key);
      if (!current || current.prefix !== prefix || current.dueAt === at) return;
      if (current.dueAt !== undefined)
        await storage.delete(this.dueKey("stage:" + prefix, current.dueAt));
      current.dueAt = at;
      await storage.put(key, current);
      await storage.put(this.dueKey("stage:" + prefix, at), at);
      await this.refreshWake(storage);
    });
  }

  async expireDue(now: number): Promise<void> {
    const page = await this.storage.list<number>({
      prefix: evidenceDuePrefix,
      end: evidenceDuePrefix + new Date(now).toISOString() + ";",
      limit: 16,
    });
    for (const [key, at] of page) {
      if (!Number.isFinite(at) || at > now) continue;
      const identity = key.slice(this.dueKey("", at).length);
      if (key !== this.dueKey(identity, at)) continue;
      if (identity.startsWith("stage:")) {
        const prefix = identity.slice(6);
        if (this.activeReservations.has(prefix)) {
          // oxlint-disable-next-line no-await-in-loop -- defer the marker while its writer is live.
          await this.scheduleReservation(prefix, now + 60_000);
        } else {
          // oxlint-disable-next-line no-await-in-loop -- release bytes only on the last committed page.
          await this.discard(prefix);
        }
      } else {
        // oxlint-disable-next-line no-await-in-loop -- each run has its own bounded transaction.
        await this.expireEvidence(identity, now);
      }
    }
  }

  private async legacyPlan(run: RunRecord, now: number) {
    if (
      run.evidenceVersion !== undefined ||
      run.state === "running" ||
      !Number.isFinite(evidenceDeadline(run, "record"))
    )
      return undefined;
    const expires = expiredEvidence(run, now, this.workloadDays);
    const review = await sha256Hex(
      JSON.stringify(["legacy-expiry-v1", run, this.workloadDays, expires]),
    );
    return { id: run.id, expires, review };
  }

  async inventoryLegacy(after: string | null, now: number) {
    const page = await this.storage.list<RunRecord>({
      prefix: "run:run_",
      limit: 16,
      noCache: true,
      ...(after && { startAfter: "run:" + after }),
    });
    const rows = await Promise.all(
      [...page].map(([key, run]) =>
        key === "run:" + run.id && /^run_(?:[a-f0-9]{12}|[a-f0-9]{32})$/.test(run.id)
          ? this.legacyPlan(run, now)
          : undefined,
      ),
    );
    return {
      rows: rows.filter((row) => row !== undefined),
      next: page.size === 16 ? [...page.keys()].at(-1)!.slice(4) : null,
    };
  }

  async expireEvidence(id: string, now: number, review?: string): Promise<boolean | undefined> {
    if (!/^run_(?:[a-f0-9]{12}|[a-f0-9]{32})$/.test(id)) return review ? undefined : true;
    return this.storage.transaction(async (storage) => {
      const key = `run:${id}`;
      let run = await storage.get<RunRecord>(key);
      if (!run || run.id !== id) return review ? undefined : true;
      if (review !== undefined) {
        const plan = await this.legacyPlan(run, now);
        if (this.reading(id) || !plan || review !== plan.review) return undefined;
      } else if (run.evidenceVersion !== 1 || run.logIncidentHold) return true;
      // Withhold malformed dates on reads. A missing deadline cannot authorize deletion.
      if (!Number.isFinite(evidenceDeadline(run, "record"))) return true;
      const expired = expiredEvidence(run, now, this.workloadDays);
      const deadlines = [
        evidenceDeadline(run, "record"),
        evidenceDeadline(run, "workload", this.workloadDays),
        evidenceDeadline(run, "diagnostic"),
      ];
      const next = Math.min(...deadlines.filter((at) => at > now));
      const clearDiagnostics =
        expired.diagnostic && (run.telemetry !== undefined || run.source !== undefined);
      if (!expired.workload && !clearDiagnostics) {
        if (run.evidenceVersion === 1 && run.evidenceDueAt !== next) {
          await this.setDeadline(storage, run, next);
          await storage.put(key, run);
        }
        return true;
      }
      let changed = false;
      if (clearDiagnostics) {
        delete run.source;
        delete run.telemetry;
        changed = true;
      }
      if (expired.workload) {
        if (!run.leaseIDs && !run.evidenceAttributionIncomplete) {
          run.evidenceAttributionIncomplete = true;
          changed = true;
        }
        if (run.results || run.readers || run.sealedStreams) {
          delete run.results;
          delete run.readers;
          delete run.sealedStreams;
          changed = true;
        }
        if (run.evidenceVersion !== 1 && !run.legacySummaryOnly) {
          const original = run;
          run = publicRunRecord(original);
          // The display org can differ from the internal identity. Preserve the
          // authorization boundary and tallies, never the signed legacy object.
          run.org = original.org;
          if (original.source !== undefined) run.source = original.source;
          if (original.telemetry !== undefined) run.telemetry = original.telemetry;
          run.legacySummaryOnly = true;
          if (original.evidenceAttributionIncomplete) run.evidenceAttributionIncomplete = true;
          if (Number.isFinite(original.storedLogBytes))
            run.storedLogBytes = original.storedLogBytes!;
          if (Number.isFinite(original.evidenceDueAt)) run.evidenceDueAt = original.evidenceDueAt!;
          if (validCommandDigest(original.terminalFinishSHA256))
            run.terminalFinishSHA256 = original.terminalFinishSHA256;
          if (validCommandDigest(original.createRequestSHA256))
            run.createRequestSHA256 = original.createRequestSHA256;
          changed = true;
        }
        if (changed) await storage.put(key, run);
        await storage.delete(`runlog:${id}`);
        // Prefixes contain a delimiter after a canonical id. Deletion resumes at
        // the first remaining key; the scan cursor stays before unfinished runs.
        const prefixes = [`runevent:${id}:`, `runevent-id:${id}:`, `runlog:${id}:`];
        if (expired.record) prefixes.push(`run-audit:${id}:`);
        let remaining = 32;
        for (const prefix of prefixes) {
          // oxlint-disable-next-line no-await-in-loop -- bounded transaction budget across prefixes.
          const page = await storage.list({ prefix, limit: remaining, noCache: true });
          // oxlint-disable-next-line no-await-in-loop -- cursor advances only after deletion commits.
          await Promise.all([...page.keys()].map((k) => storage.delete(k)));
          remaining -= page.size;
          if (!remaining) {
            // oxlint-disable-next-line no-await-in-loop -- publish the continuation and row together.
            await this.setDeadline(storage, run, now + 1000);
            // oxlint-disable-next-line no-await-in-loop -- final write before returning from this page.
            await storage.put(key, run);
            return false;
          }
        }
        if (run.logEvicted !== "retention" || run.storedLogBytes !== 0) {
          // Charge legacy bytes exactly once before releasing them.
          await this.account(storage, run);
          const state = await this.state(storage);
          state.bytes = Math.max(0, state.bytes - (run.storedLogBytes ?? 0));
          await this.save(storage, state);
          run.storedLogBytes = 0;
          run.logEvicted = "retention";
          await storage.put(key, run);
          await storage.delete(terminalKey(run));
        }
      }
      await this.setDeadline(storage, run, Number.isFinite(next) ? next : undefined);
      if (expired.record) await storage.delete(key);
      else await storage.put(key, run);
      return true;
    });
  }

  private async evictToFit(incoming: number): Promise<void> {
    const state = await this.state(this.storage);
    if (!state.ready || state.bytes + incoming <= this.budget) return;
    const initialBytes = state.bytes;
    const candidates = await this.storage.list<string>({
      prefix: terminalPrefix,
      limit: evictionBatchSize,
    });
    for (const [key, id] of candidates) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- oldest terminal payloads first, bounded by the index page.
      await this.evict(id, "storage_pressure", undefined, key);
      // oxlint-disable-next-line eslint/no-await-in-loop -- stop as soon as admission fits.
      const remaining = (await this.state(this.storage)).bytes;
      if (remaining + incoming <= this.budget || initialBytes - remaining >= 16 * 1024 * 1024)
        break;
    }
  }

  async maintain(): Promise<boolean> {
    await this.storage.transaction(async (storage) => {
      const state = await this.state(storage);
      if (state.ready) return;
      const page = await storage.list<RunRecord>({
        prefix: "run:",
        limit: pageSize,
        noCache: true,
        ...(state.cursor ? { startAfter: state.cursor } : {}),
      });
      for (const [key, run] of page) {
        if (key !== `run:${run.id}` || run.storedLogBytes !== undefined) continue;
        // Legacy logBytes is the UTF-8 payload length. Avoid reading bulk payloads during migration.
        run.storedLogBytes = run.logEvicted ? 0 : Math.max(0, run.logBytes || 0);
        state.bytes += run.storedLogBytes;
        // oxlint-disable-next-line eslint/no-await-in-loop -- bounded metadata-only migration transaction.
        await storage.put(key, run);
        // oxlint-disable-next-line eslint/no-await-in-loop -- publish the eviction index with accounting.
        await this.index(storage, run);
      }
      state.cursor = [...page.keys()].at(-1) ?? state.cursor;
      state.ready = page.size < pageSize;
      await this.save(storage, state);
    });
    // Backfill reservations written by older coordinators, including pages
    // beyond currently active writers. A crash can safely repeat this page.
    const cursor = await this.storage.get<string>(reservationCursorKey);
    const reservations = await this.storage.list<Reservation>({
      prefix: reservationPrefix,
      limit: 16,
      ...(cursor && { startAfter: cursor }),
    });
    for (const [key, reservation] of reservations) {
      if (
        key !== reservationPrefix + reservation.prefix ||
        !this.validStagePrefix(reservation.prefix) ||
        !Number.isFinite(reservation.createdAt)
      )
        continue;
      const at = reservation.createdAt + reservationLifetimeMs;
      if (at <= Date.now() && !this.activeReservations.has(reservation.prefix)) {
        // oxlint-disable-next-line no-await-in-loop -- reconcile one owned prefix per transaction.
        await this.discard(reservation.prefix);
      } else if (reservation.dueAt === undefined) {
        // oxlint-disable-next-line no-await-in-loop -- backfill only unindexed legacy reservations.
        await this.scheduleReservation(reservation.prefix, at);
      }
    }
    if (reservations.size === 16)
      await this.storage.put(reservationCursorKey, [...reservations.keys()].at(-1));
    else if (cursor) await this.storage.delete(reservationCursorKey);
    await this.warn();
    await this.evictToFit(0);
    const state = await this.state(this.storage);
    if (!state.ready || reservations.size === 16) return true;
    if (state.bytes <= this.budget) return false;
    // Held or running payloads can exceed a reduced budget indefinitely.
    return (await this.storage.list({ prefix: terminalPrefix, limit: 1, noCache: true })).size > 0;
  }
}

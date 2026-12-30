import { describe, expect, it, vi } from "vitest";

import {
  coordinatorRequestQueue,
  type CloudflareCoordinatorRuntime,
} from "../src/coordinator-runtime";
import { FleetDurableObject } from "../src/fleet";
import worker from "../src/index";
import { openLeaseListCursor } from "../src/lease-list";
import { orgKeyForLabel } from "../src/org-identity";
import { runLogInventory, runLogInventoryPath } from "../src/run-log-inventory";
import type { Env } from "../src/types";
import { ProvisioningTestRuntime, ProvisioningTestStorage } from "./provisioning-fixtures";

const cutoff = "2099-07-13T01:23:45.123456789Z";
const before = "2099-07-13T01:23:45.123456788Z";
const after = "2099-07-13T01:23:45.124Z";

async function fixture(overrides: Partial<Env> = {}) {
  const storage = new ProvisioningTestStorage();
  const pending: Promise<unknown>[] = [];
  const env = {
    CRABBOX_ADMIN_TOKEN: "fixture-admin",
    CRABBOX_SHARED_TOKEN: "fixture-user",
    ...overrides,
  } as Env;
  const fleet = new FleetDurableObject(
    {
      storage,
      getWebSockets: () => [],
      blockConcurrencyWhile<T>(fn: () => Promise<T>) {
        const result = fn();
        pending.push(result);
        return result;
      },
      waitUntil(task: Promise<unknown>) {
        pending.push(task);
      },
    } as unknown as DurableObjectState,
    env,
  );
  // oxlint-disable-next-line eslint/no-await-in-loop -- startup may enqueue another maintenance task.
  while (pending.length) await Promise.all(pending.splice(0));
  storage.writes.length = 0;
  storage.listOptions.length = 0;
  const config = {
    ...env,
    FLEET: {
      idFromName: (name: string) => {
        expect(name).toBe("default");
        return name;
      },
      get: () => fleet,
    },
  } as unknown as Env;
  const request = (
    query: Record<string, string> = { cutoff },
    token = "fixture-admin",
    method = "GET",
  ) =>
    worker.fetch(
      new Request(`https://example.test${runLogInventoryPath}?${new URLSearchParams(query)}`, {
        method,
        headers: { authorization: `Bearer ${token}`, "x-crabbox-admin": "true" },
      }),
      config,
    );
  return {
    storage,
    request,
    runtime: (fleet as unknown as { runtime: CloudflareCoordinatorRuntime }).runtime,
  };
}

describe("run log inventory", () => {
  it("returns aggregate dispositions for one read-only page, preserving strict end-time boundaries", async () => {
    const { storage, request } = await fixture();
    const records = [
      { state: "succeeded", endedAt: before, storedLogBytes: 64 },
      { state: "failed", endedAt: before, logBytes: 12 },
      { state: "failed", endedAt: before, logEvicted: "retention", storedLogBytes: 5 },
      { state: "failed", endedAt: cutoff, logBytes: 4, storedLogBytes: 0 },
      { state: "failed", endedAt: after, logEvicted: "storage_pressure" },
      { state: "running", endedAt: before, logBytes: 0 },
      { state: "failed", lastEventAt: before, startedAt: before },
      { state: "failed", endedAt: "2099-02-31T00:00:00Z", storedLogBytes: -1 },
      { state: "unexpected", endedAt: before, logBytes: 0 },
    ];
    for (const [i, row] of records.entries()) {
      storage.values.set(`run:fixture-run-${i}`, {
        ...row,
        command: ["fixture-command"],
        terminalReceipt: { command: "fixture-receipt" },
      });
    }
    storage.values.set("runlog:fixture-run-0", "fixture-body");
    storage.values.set("runevent:fixture-run-0", "fixture-event");
    const res = await request();
    expect(res.status).toBe(200);
    expect(res.headers.get("cache-control")).toBe("no-store");
    const empty = { retained: 0, evicted: 0, empty: 0, unknown: 0 };
    expect(await res.json()).toEqual({
      cutoff,
      nextCursor: null,
      counts: {
        finishedBefore: { ...empty, retained: 2, evicted: 1 },
        active: { ...empty, empty: 1 },
        finishedAtOrAfter: { ...empty, empty: 1, evicted: 1 },
        invalidOrMissingEndedAt: { ...empty, unknown: 2 },
        unknownState: { ...empty, empty: 1 },
      },
    });
    expect(storage.listOptions).toEqual([
      { prefix: "run:", limit: 32, noCache: true, allowConcurrency: true },
    ]);
    expect(storage.writes).toEqual([]);
    expect(coordinatorRequestQueue(new Request(`https://example.test${runLogInventoryPath}`))).toBe(
      "direct",
    );
  });

  it("binds opaque continuation to the cutoff and walks past a full page without overlap", async () => {
    const { storage, request } = await fixture();
    for (let i = 0; i < 32; i++)
      storage.values.set(`run:fixture-${String(i).padStart(2, "0")}`, {
        state: "running",
        logBytes: 0,
      });
    storage.values.set("run:fixture-last", { state: "succeeded", endedAt: before, logBytes: 1 });
    const first = await (
      await request()
    ).json<{ nextCursor: string; counts: { active: { empty: number } } }>();
    expect(first.counts.active.empty).toBe(32);
    expect(first.nextCursor).toBeTruthy();
    expect(first.nextCursor).not.toContain("fixture");
    expect(await openLeaseListCursor(first.nextCursor, "fixture-admin")).toBeUndefined();
    const query = { cutoff, cursor: first.nextCursor };
    const second = await (
      await request(query)
    ).json<{
      nextCursor: null;
      counts: { finishedBefore: { retained: number }; active: { empty: number } };
    }>();
    expect(second.nextCursor).toBeNull();
    expect(second.counts.finishedBefore.retained).toBe(1);
    expect(second.counts.active.empty).toBe(0);
    expect(await (await request(query)).json()).toEqual(second);
    expect((await request({ ...query, cutoff: after })).status).toBe(400);
    expect((await request({ cutoff, cursor: "run:fixture-00" })).status).toBe(400);
    expect(storage.writes).toEqual([]);
  });

  it("rejects missing, malformed or normalized dates and unprivileged callers before listing", async () => {
    const { storage, request } = await fixture();
    const invalidCutoffs = [
      "",
      "2099-02-30T00:00:00Z",
      "2099-07-13",
      "2099-07-13T24:00:00Z",
      "2099-07-13T01:23:45+00:00",
    ];
    const replies = await Promise.all(invalidCutoffs.map((value) => request({ cutoff: value })));
    expect(replies.map((reply) => reply.status)).toEqual(invalidCutoffs.map(() => 400));
    expect((await request({}, "fixture-admin")).status).toBe(400);
    expect((await request({ cutoff, org: "example-org" })).status).toBe(400);
    expect((await request({ cutoff }, "fixture-user")).status).toBe(403);
    expect((await request({ cutoff }, "other")).status).toBe(401);
    expect((await request({ cutoff }, "fixture-admin", "POST")).status).toBe(405);
    expect(storage.listOptions).toEqual([]);
    expect(storage.writes).toEqual([]);
  });

  it("refuses both configured and persisted restrictions without listing or repairing", async () => {
    const configured = await fixture({ CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON: "invalid" });
    expect((await configured.request()).status).toBe(409);
    expect(configured.storage.listOptions).toEqual([]);
    expect(configured.storage.writes).toEqual([]);
    const persisted = await fixture();
    persisted.storage.values.set("runtime-adapter-requester-bindings:v1", {
      example: { owner: "github:123", orgKey: orgKeyForLabel("example-org"), confirmed: false },
    });
    expect((await persisted.request()).status).toBe(409);
    expect(persisted.storage.listOptions).toEqual([]);
    expect(persisted.storage.writes).toEqual([]);
  });

  it("returns a retryable busy response when a write overlaps the Cloudflare page", async () => {
    const { storage, request, runtime } = await fixture();
    storage.beforeGet = async () => {
      storage.beforeGet = async () => {};
      await runtime.storage.put("fixture-concurrent-write", true);
    };
    const response = await request();
    expect(response.status).toBe(503);
    expect(response.headers.get("retry-after")).toBe("1");
    expect(await response.json()).toEqual({ error: "inventory_busy" });
    expect(storage.writes).toEqual(["fixture-concurrent-write"]);
    const transaction = vi.spyOn(storage, "transaction");
    expect((await request()).status).toBe(200);
    expect(transaction).not.toHaveBeenCalled();
  });

  it("uses a single read-only transaction on runtimes without optimistic snapshots", async () => {
    const storage = new ProvisioningTestStorage();
    const transaction = vi.spyOn(storage, "transaction");
    const response = await runLogInventory(
      new Request(`https://example.test${runLogInventoryPath}?cutoff=${cutoff}`, {
        headers: { "x-crabbox-admin": "true" },
      }),
      new ProvisioningTestRuntime(storage),
      { CRABBOX_ADMIN_TOKEN: "fixture-admin" } as Env,
    );
    expect(response.status).toBe(200);
    expect(transaction).toHaveBeenCalledTimes(1);
    expect(storage.listOptions).toHaveLength(1);
    expect(storage.writes).toEqual([]);
  });

  it("keeps storage exception content out of responses", async () => {
    const { storage, request } = await fixture();
    vi.spyOn(storage, "list").mockRejectedValueOnce(new Error("fixture record content"));
    const response = await request();
    expect(response.status).toBe(503);
    expect(await response.json()).toEqual({ error: "inventory_unavailable" });
  });
});

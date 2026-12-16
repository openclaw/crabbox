import assert from "node:assert/strict";

import { describe, it } from "vitest";

import type { CoordinatorStorage } from "../src/coordinator-runtime";
import {
  confirmRuntimeAdapterRequesterBinding,
  loadRuntimeAdapterRequesterBindings,
  parseRuntimeAdapterRequesterPolicy,
  restrictRuntimeAdapterRequesterLease,
  runtimeAdapterRequesterAccess,
  runtimeAdapterRequesterLeaseIsRestricted,
} from "../src/runtime-adapter-requester";

const adapterID = "private-fixture";
const githubAccountID = 9_000_000_000_001;
const githubOrg = "fixture-org";
const setting = JSON.stringify({ adapterID, githubAccountID, githubOrg });
const policy = parseRuntimeAdapterRequesterPolicy(setting);
const off = parseRuntimeAdapterRequesterPolicy(undefined);

function memoryStorage(): CoordinatorStorage {
  const records = new Map<string, unknown>();
  const storage: CoordinatorStorage = {
    async get<T>(key: string) {
      return structuredClone(records.get(key)) as T | undefined;
    },
    async put(key, value) {
      records.set(key, structuredClone(value));
    },
    async delete(key) {
      return records.delete(key);
    },
    async list<T>() {
      return structuredClone(records) as Map<string, T>;
    },
    async transaction(callback) {
      return callback(storage);
    },
  };
  return storage;
}

function requester(overrides: Record<string, string | null> = {}): Request {
  const headers = new Headers({
    "x-crabbox-auth": "github",
    "x-crabbox-owner": `github:${githubAccountID}`,
    "x-crabbox-org": githubOrg,
    "x-crabbox-github-token-id": "synthetic-token-id",
    "x-crabbox-github-sealed-credential": "synthetic-sealed-credential",
  });
  for (const [name, value] of Object.entries(overrides)) {
    if (value === null) headers.delete(name);
    else headers.set(name, value);
  }
  return new Request("https://fixture.example.test/", { headers });
}

async function confirmed(storage: CoordinatorStorage) {
  await loadRuntimeAdapterRequesterBindings(storage, policy);
  await confirmRuntimeAdapterRequesterBinding(storage, policy, adapterID);
  return loadRuntimeAdapterRequesterBindings(storage, policy);
}

describe("runtime adapter requester rules", () => {
  it("preserves legacy authorization for unrelated adapters and ordinary resources", async () => {
    const storage = memoryStorage();
    const bindings = await confirmed(storage);
    assert.equal(runtimeAdapterRequesterAccess(policy, bindings, undefined), undefined);
    assert.equal(runtimeAdapterRequesterAccess(policy, bindings, "other-fixture"), undefined);
    assert.equal(runtimeAdapterRequesterAccess(off, {}, adapterID, requester()), undefined);
  });

  it("stages durably and requires confirmation of the exact adapter", async () => {
    const storage = memoryStorage();
    const before = await loadRuntimeAdapterRequesterBindings(storage, policy);
    assert.equal(runtimeAdapterRequesterAccess(policy, before, adapterID, requester()), false);
    await confirmRuntimeAdapterRequesterBinding(storage, policy, "other-fixture");
    const pending = await loadRuntimeAdapterRequesterBindings(storage, policy);
    assert.equal(runtimeAdapterRequesterAccess(policy, pending, adapterID, requester()), false);
    const after = await confirmed(storage);
    assert.equal(runtimeAdapterRequesterAccess(policy, after, adapterID, requester()), true);
    assert.equal(runtimeAdapterRequesterAccess(policy, after, adapterID), false);
  });

  it.each([
    off,
    parseRuntimeAdapterRequesterPolicy(""),
    parseRuntimeAdapterRequesterPolicy(JSON.stringify({ adapterID, githubOrg })),
    parseRuntimeAdapterRequesterPolicy(
      JSON.stringify({ adapterID, githubOrg, githubAccountID: githubAccountID + 1 }),
    ),
    parseRuntimeAdapterRequesterPolicy(
      JSON.stringify({ adapterID, githubOrg: "other-fixture-org", githubAccountID }),
    ),
  ])("retains durable denial under later policy %j", async (later) => {
    const storage = memoryStorage();
    const original = await confirmed(storage);
    const loaded = await loadRuntimeAdapterRequesterBindings(storage, later);
    await confirmRuntimeAdapterRequesterBinding(storage, later, adapterID);
    assert.deepEqual(loaded, original);
    assert.equal(runtimeAdapterRequesterAccess(later, loaded, adapterID, requester()), false);
    assert.deepEqual(await loadRuntimeAdapterRequesterBindings(storage, policy), original);
  });

  it("admits only the exact explicitly signed requester and org, regardless of admin status", async () => {
    const bindings = await confirmed(memoryStorage());
    assert.equal(runtimeAdapterRequesterAccess(policy, bindings, adapterID, requester()), true);
    const denied: Record<string, string | null>[] = [
      { "x-crabbox-owner": `github:${githubAccountID + 1}`, "x-crabbox-admin": "true" },
      { "x-crabbox-owner": "fixture-service@example.test", "x-crabbox-admin": "true" },
      { "x-crabbox-org": "other-fixture-org" },
      { "x-crabbox-org": null },
      { "x-crabbox-auth": null },
      { "x-crabbox-auth": "device" },
      { "x-crabbox-auth": "admin" },
      { "x-crabbox-github-token-id": null },
      { "x-crabbox-github-sealed-credential": null, "x-crabbox-github-credential-token": "legacy" },
    ];
    for (const headers of denied) {
      assert.equal(
        runtimeAdapterRequesterAccess(policy, bindings, adapterID, requester(headers)),
        false,
      );
    }
  });

  it("recognizes only exact historical restricted lease IDs after a lease row disappears", async () => {
    const storage = memoryStorage();
    const restricted = "cbx_000000000001";
    const unrelated = "cbx_000000000002";
    await storage.transaction(async (transaction) => {
      await restrictRuntimeAdapterRequesterLease(transaction, restricted);
      await transaction.put(`lease:${restricted}`, { runtimeAdapterID: adapterID });
    });
    await storage.delete(`lease:${restricted}`);
    assert.equal(await runtimeAdapterRequesterLeaseIsRestricted(storage, restricted), true);
    assert.equal(await runtimeAdapterRequesterLeaseIsRestricted(storage, unrelated), false);
  });

  it.each(["", "other-fixture"])(
    "refuses the unexpected configured connector %j",
    async (connector) => {
      const invalid = parseRuntimeAdapterRequesterPolicy(setting, connector);
      assert.deepEqual(await loadRuntimeAdapterRequesterBindings(memoryStorage(), invalid), {});
      assert.equal(runtimeAdapterRequesterAccess(invalid, {}, adapterID, requester()), false);
    },
  );

  it("keeps the existing binding denied when the exact connector is disabled", async () => {
    const storage = memoryStorage();
    const bound = parseRuntimeAdapterRequesterPolicy(setting, adapterID);
    const bindings = await loadRuntimeAdapterRequesterBindings(storage, bound);
    await confirmRuntimeAdapterRequesterBinding(storage, bound, adapterID);
    const afterDisable = parseRuntimeAdapterRequesterPolicy(setting, "");
    const retained = await loadRuntimeAdapterRequesterBindings(storage, afterDisable);
    assert.notDeepEqual(retained, bindings);
    assert.equal(
      runtimeAdapterRequesterAccess(afterDisable, retained, adapterID, requester()),
      false,
    );
  });

  it("fails closed for malformed configured scope and corrupt durable state", async () => {
    const storage = memoryStorage();
    const invalid = parseRuntimeAdapterRequesterPolicy(
      JSON.stringify({ adapterID, githubOrg, githubAccountID: "9000000000001" }),
    );
    assert.equal(runtimeAdapterRequesterAccess(invalid, {}, adapterID, requester()), false);
    assert.equal(runtimeAdapterRequesterAccess(invalid, {}, "other-fixture"), undefined);
    const unknown = parseRuntimeAdapterRequesterPolicy("not JSON");
    assert.equal(runtimeAdapterRequesterAccess(unknown, {}, "other-fixture", requester()), false);
    await storage.put("runtime-adapter-requester-bindings:v1", {
      [adapterID]: { owner: "github:0", orgKey: "garbage", confirmed: true },
    });
    await assert.rejects(
      loadRuntimeAdapterRequesterBindings(storage, off),
      /Invalid stored runtime adapter requester bindings/,
    );
  });
});

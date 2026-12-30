import { describe, expect, it, vi } from "vitest";

import { issueUserToken } from "../src/auth";
import { routeCoordinatorRequest } from "../src/coordinator-entry";
import { CloudflareCoordinatorRuntime, coordinatorRequestQueue } from "../src/coordinator-runtime";
import { FleetCoordinator } from "../src/fleet";
import { orgKeyForLabel } from "../src/org-identity";
import { ownRunLogInventoryPath, runLogInventoryPath } from "../src/run-log-inventory";
import type { Env, RunRecord } from "../src/types";
import { ProvisioningTestStorage, ProvisioningTestRuntime } from "./provisioning-fixtures";

const account = "github:12345";
const org = "example-org";
const cutoff = "2099-07-04T06:00:00Z";
const orgKey = orgKeyForLabel(org);
const runID = (i: number) => "run_" + i.toString(16).padStart(32, "0");
const leaseID = (i: number) => "cbx_" + i.toString(16).padStart(12, "0");
const bindingsKey = "runtime-adapter-requester-bindings:v1";

async function fixture(overrides: Partial<Env> = {}, cloudflare = false) {
  const env = {
    CRABBOX_SESSION_SECRET: "fixture-session-secret",
    CRABBOX_ADMIN_TOKEN: "fixture-admin",
    CRABBOX_SHARED_TOKEN: "fixture-shared",
    ...overrides,
  } as Env;
  const storage = new ProvisioningTestStorage();
  const pending: Promise<unknown>[] = [];
  const runtime = cloudflare
    ? new CloudflareCoordinatorRuntime({
        storage,
        getWebSockets: () => [],
        blockConcurrencyWhile: (callback: () => Promise<unknown>) => pending.push(callback()),
        waitUntil: (task: Promise<unknown>) => pending.push(task),
      } as unknown as DurableObjectState)
    : new ProvisioningTestRuntime(storage);
  const fleet = new FleetCoordinator(runtime, env);
  await Promise.all(pending);
  storage.writes.length = 0;
  const token = await issueUserToken(env, {
    owner: account,
    ownerSource: "github-verified-email",
    org,
    login: "example-user",
    githubAccessToken: "fixture-credential",
  });
  const membership = vi.fn<() => Promise<void>>(async () => {});
  const request = (path: string, bearer = token, method = "GET", payload?: unknown) =>
    routeCoordinatorRequest(
      new Request("https://example.test" + path, {
        method,
        headers: {
          authorization: "Bearer " + bearer,
          "x-crabbox-auth": "github",
          "x-crabbox-owner": account,
          "x-crabbox-org": org,
          "x-crabbox-admin": "true",
          "x-crabbox-github-token-id": "forged",
          "x-crabbox-github-sealed-credential": "forged",
        },
        ...(payload && { body: JSON.stringify(payload) }),
      }),
      env,
      (req) => fleet.fetch(req),
      { githubMembership: membership },
    );
  const summary = (ids: string[], bearer?: string) => {
    const query = new URLSearchParams({ cutoff });
    for (const id of ids) query.append("id", id);
    return request(ownRunLogInventoryPath + "?" + query, bearer);
  };
  return { env, storage, request, summary, membership, runtime };
}

describe("signed-in run log inventory", () => {
  it.each([false, true])(
    "counts only supplied attributed ordinary runs (GitHub admin %s)",
    async (admin) => {
      const { storage, summary, membership, request } = await fixture({
        CRABBOX_GITHUB_ADMIN_OWNERS: admin ? account : "",
        CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON: JSON.stringify({
          adapterID: "private",
          githubAccountID: 12345,
          githubOrg: org,
        }),
        CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "private",
      });
      storage.values.set(bindingsKey, { private: { owner: account, orgKey, confirmed: true } });
      const base = {
        owner: account,
        org: orgKey,
        leaseBinding: true,
        leaseID: leaseID(1),
        leaseIDs: [leaseID(1)],
        state: "failed",
        endedAt: "2099-07-04T05:00:00Z",
        storedLogBytes: 8,
        logIncidentHold: true,
        command: ["private-command"],
      };
      const rows = [
        { githubVerifiedAtAdmission: true },
        { state: "running", logEvicted: "retention" },
        { owner: "github:456", leaseOwners: [{ owner: account, org: orgKey }] },
        { org: orgKeyForLabel("other") },
        { leaseIDs: [leaseID(2), leaseID(1)] },
        { leaseIDs: [leaseID(3), leaseID(1)] },
        { leaseIDs: [leaseID(4), leaseID(1)] },
        { leaseIDs: undefined },
        { leaseBinding: false },
        { leaseIDs: [] },
        { id: runID(51) },
        { leaseIDs: Array(10).fill(leaseID(1)) },
        { org },
        { leaseIDs: [leaseID(5), leaseID(1)] },
      ];
      rows.forEach((row, i) =>
        storage.values.set("run:" + runID(i), { ...base, id: runID(i), ...row }),
      );
      storage.values.set("lease:" + leaseID(1), { id: leaseID(1) });
      storage.values.set("lease:" + leaseID(2), { id: leaseID(2), runtimeAdapterID: "private" });
      storage.values.set("lease:" + leaseID(3), { id: leaseID(3) });
      storage.values.set("runtime-adapter-requester-lease:v1:" + leaseID(3), true);
      storage.values.set("lease:" + leaseID(5), { id: leaseID(7) });
      const reads: string[] = [];
      storage.beforeGet = async (k) => {
        reads.push(k);
      };
      const response = await summary([...rows.map((_, i) => runID(i)), runID(0), runID(95)]);
      expect(response.status).toBe(200);
      expect(response.headers.get("cache-control")).toBe("no-store");
      const report = await response.json<{
        scope: string;
        schemaVersion: number;
        counts: Record<string, Record<string, Record<string, number>>>;
      }>();
      expect(report).toMatchObject({
        schemaVersion: 1,
        scope: "supplied IDs only",
        counts: {
          githubVerifiedAtAdmission: { finishedBefore: { retained: 1 } },
          attributionOnly: { active: { evicted: 1 } },
        },
      });
      expect(
        Object.values(report.counts)
          .flatMap((groups) => Object.values(groups))
          .flatMap((group) => Object.values(group))
          .reduce((a, b) => a + b, 0),
      ).toBe(2);
      expect(JSON.stringify(report)).not.toMatch(
        /github:|run_|private-command|logIncidentHold|leaseID/,
      );
      expect(storage.listOptions).toEqual([]);
      expect(storage.writes).toEqual([]);
      expect(
        reads.every(
          (k) =>
            k === bindingsKey ||
            /^(?:run:run_|lease:cbx_|runtime-adapter-requester-lease:v1:cbx_)/.test(k),
        ),
      ).toBe(true);
      expect(membership).toHaveBeenCalled();
      expect(await (await summary([runID(95)])).text()).toEqual(
        await (await summary([runID(2)])).text(),
      );
      expect(
        (await request(runLogInventoryPath + "?cutoff=" + cutoff, "fixture-admin")).status,
      ).toBe(409);
    },
  );

  it("rejects other credentials and invalid batches before reading any run", async () => {
    const { storage, summary } = await fixture();
    const get = vi.spyOn(storage, "get");
    expect((await summary([runID(1)], "fixture-admin")).status).toBe(403);
    expect((await summary([runID(1)], "fixture-shared")).status).toBe(403);
    expect((await summary([runID(1)], "invalid")).status).toBe(401);
    expect((await summary(Array(17).fill(runID(1)))).status).toBe(400);
    expect((await summary(["not-a-run"])).status).toBe(400);
    expect(get).not.toHaveBeenCalled();
    expect(storage.writes).toEqual([]);
    expect(
      coordinatorRequestQueue(new Request("https://example.test" + ownRunLogInventoryPath)),
    ).toBe("direct");
  });

  it("uses durable historical bindings, fails closed on invalid data, and never initializes policy on a read", async () => {
    const { storage, summary } = await fixture();
    storage.values.set("run:" + runID(1), {
      id: runID(1),
      owner: account,
      org: orgKey,
      state: "running",
      logBytes: 0,
      leaseBinding: true,
      leaseID: leaseID(1),
      leaseIDs: [leaseID(1)],
    });
    storage.values.set("lease:" + leaseID(1), { id: leaseID(1), runtimeAdapterID: "old-adapter" });
    const before = await summary([runID(1)]);
    expect(await before.json()).toMatchObject({
      counts: { attributionOnly: { active: { empty: 1 } } },
    });
    storage.values.set(bindingsKey, {
      "old-adapter": { owner: account, orgKey, confirmed: false },
    });
    expect(await (await summary([runID(1)])).text()).toBe(await (await summary([])).text());
    storage.values.set(bindingsKey, "bad-record");
    expect((await summary([])).status).toBe(503);
    expect(storage.writes).toEqual([]);
    const missing = await fixture({
      CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON: JSON.stringify({
        adapterID: "example",
        githubAccountID: 12345,
        githubOrg: org,
      }),
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "example",
    });
    expect((await missing.summary([])).status).toBe(503);
    expect(missing.storage.writes).toEqual([]);
  });

  it("discards counts if lease authority changes during the Cloudflare snapshot", async () => {
    const { storage, summary, runtime } = await fixture({}, true);
    storage.values.set("run:" + runID(1), {
      id: runID(1),
      owner: account,
      org: orgKey,
      leaseID: leaseID(1),
      leaseIDs: [leaseID(1)],
      leaseBinding: true,
      state: "running",
      logBytes: 0,
    });
    storage.beforeGet = async (key) => {
      if (key !== "runtime-adapter-requester-lease:v1:" + leaseID(1)) return;
      storage.beforeGet = async () => {};
      await runtime.storage.put(key, true);
    };
    const overlapping = await summary([runID(1)]);
    expect(overlapping.status).toBe(503);
    expect(overlapping.headers.get("retry-after")).toBe("1");
    expect(await overlapping.json()).toEqual({ error: "inventory_busy" });
    expect(await (await summary([runID(1)])).text()).toEqual(await (await summary([])).text());
    expect(storage.writes).toEqual(["runtime-adapter-requester-lease:v1:" + leaseID(1)]);
  });

  it("records verified admission only on insertion and excludes the fact from public runs", async () => {
    const { storage, request, summary } = await fixture();
    const body = { leaseBinding: true, command: ["test"], githubVerifiedAtAdmission: true };
    const insert = (id: number, token?: string) =>
      request("/v1/runs/" + runID(id), token, "PUT", body);
    const github = await insert(0);
    expect(github.status).toBe(201);
    expect(await github.text()).not.toContain("githubVerifiedAtAdmission");
    expect((storage.values.get("run:" + runID(0)) as RunRecord).githubVerifiedAtAdmission).toBe(
      true,
    );
    const legacy = await request("/v1/runs", undefined, "POST", body);
    expect(legacy.status).toBe(201);
    const inserted = await legacy.json<{ run: { id: string } }>();
    expect(
      (storage.values.get("run:" + inserted.run.id) as RunRecord).githubVerifiedAtAdmission,
    ).toBe(true);
    expect((await insert(1, "fixture-admin")).status).toBe(201);
    expect((await insert(1)).status).toBe(404);
    expect((await insert(1, "fixture-admin")).status).toBe(200);
    expect(
      (storage.values.get("run:" + runID(1)) as RunRecord).githubVerifiedAtAdmission,
    ).toBeUndefined();
    const recovered = await request(
      "/v1/runs/" + runID(2) + "/admission-failure",
      undefined,
      "POST",
      { admission: body, exitCode: 1, message: "fixture" },
    );
    expect(recovered.status).toBe(200);
    expect((await insert(2)).status).toBe(200);
    expect(
      (storage.values.get("run:" + runID(2)) as RunRecord).githubVerifiedAtAdmission,
    ).toBeUndefined();
    const readback = await request("/v1/runs/" + runID(0));
    expect(readback.status).toBe(200);
    expect(await readback.text()).not.toContain("githubVerifiedAtAdmission");
    expect(await (await summary([runID(0), runID(1), runID(2)])).json()).toMatchObject({
      counts: {
        githubVerifiedAtAdmission: { active: { empty: 1 } },
        attributionOnly: { active: { empty: 1 }, finishedBefore: { retained: 1 } },
      },
    });
  });
});

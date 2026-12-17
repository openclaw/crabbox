import { afterEach, describe, expect, it, vi } from "vitest";

import {
  coordinatorRequestQueue,
  type CloudflareCoordinatorRuntime,
} from "../src/coordinator-runtime";
import { FleetDurableObject } from "../src/fleet";
import worker from "../src/index";
import { orgKeyForLabel } from "../src/org-identity";
import type { Env, LeaseRecord } from "../src/types";
import { ProvisioningTestStorage } from "./provisioning-fixtures";

const token = "cd".repeat(32);
const connector = "ab".repeat(32);
const adapter = "example-adapter";
const leaseID = "example-lease";
const env = {
  CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: token,
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: connector,
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: adapter,
  CRABBOX_RUNTIME_ADAPTER_OWNER: "alice@example.com",
  CRABBOX_RUNTIME_ADAPTER_ORG: "example-org",
  CRABBOX_SHARED_TOKEN: "ordinary-token",
  CRABBOX_SHARED_OWNER: "alice@example.com",
  CRABBOX_DEFAULT_ORG: "example-org",
} as Env;
const binding = {
  runtimeAdapterID: adapter,
  runtimeAdapterWorkspaceID: "example-workspace",
  runtimeAdapterRegistrationID: "generation-one",
};
const registration = { provider: "external", target: "linux", host: "192.0.2.1", ...binding };
const completion = {
  expectedProvider: "external",
  runtimeAdapterDeleteCompletion: {
    adapterID: adapter,
    workspaceID: "example-workspace",
    registrationID: "generation-one",
    status: "absent",
  },
};
const maintenance: Promise<unknown>[] = [];

afterEach(async () => {
  await Promise.all(maintenance.splice(0));
  vi.unstubAllGlobals();
});

async function fixture(overrides: Partial<Env> = {}) {
  const config = { ...env, ...overrides } as Env;
  vi.stubGlobal(
    "fetch",
    vi.fn<() => never>(() => {
      throw new Error("unexpected external request");
    }),
  );
  const storage = new ProvisioningTestStorage();
  const initializers: Promise<unknown>[] = [];
  const fleet = new FleetDurableObject(
    {
      storage,
      getWebSockets: () => [],
      blockConcurrencyWhile<T>(callback: () => Promise<T>): Promise<T> {
        const promise = callback();
        initializers.push(promise);
        return promise;
      },
      waitUntil(promise: Promise<unknown>) {
        maintenance.push(promise);
      },
    } as unknown as DurableObjectState,
    config,
    {},
    "scoped-lifecycle-test",
  );
  await Promise.all(initializers);
  const workerEnv = {
    ...config,
    FLEET: {
      idFromName: () => "default",
      get: () => ({ fetch: (request: Request) => fleet.fetch(request) }),
    },
  } as unknown as Env;
  const send = (path: string, method: string, body: unknown, bearer = token) =>
    worker.fetch(
      new Request(`https://example.test${path}`, {
        method,
        headers: { authorization: `Bearer ${bearer}`, "content-type": "application/json" },
        body: JSON.stringify(body),
      }),
      workerEnv,
    );
  expect((await send(`/v1/adapters/${adapter}/ticket`, "POST", {}, connector)).status).toBe(200);
  return {
    fleet,
    workerEnv,
    storage,
    send,
    runtime: (fleet as unknown as { runtime: CloudflareCoordinatorRuntime }).runtime,
    register: (body: unknown = registration, bearer = token) =>
      send(`/v1/leases/${leaseID}/registration`, "PUT", body, bearer),
    release: (body: unknown = completion) => send(`/v1/leases/${leaseID}/release`, "POST", body),
    lease: () => storage.get<LeaseRecord>(`lease:${leaseID}`),
  };
}

function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

describe("scoped lifecycle through the Fleet Durable Object owner", () => {
  it("rejects a stale requester generation before any delete claim or relay", async () => {
    const f = await fixture();
    expect((await f.register()).status).toBe(201);
    const previous = await f.lease();
    const path = `https://example.test/v1/leases/${leaseID}/adapter-release`;
    // This goes directly to Fleet as the sanitized, already authenticated edge request.
    const request = new Request(path, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-crabbox-auth": "github",
        "x-crabbox-owner": "alice@example.com",
        "x-crabbox-org": "example-org",
      },
      body: JSON.stringify({
        delete: true,
        expectedProvider: "external",
        expectedRuntimeAdapterBinding: {
          adapterID: adapter,
          workspaceID: binding.runtimeAdapterWorkspaceID,
          registrationID: "stale-generation",
        },
      }),
    });
    expect(coordinatorRequestQueue(request)).toBe("direct");
    const malformed = await f.fleet.fetch(
      new Request(path, { method: "POST", headers: request.headers, body: "null" }),
    );
    expect(malformed.status).toBe(400);
    expect(await malformed.json()).toEqual({ error: "invalid_runtime_adapter_release_binding" });
    const response = await f.fleet.fetch(request);
    expect(response.status).toBe(409);
    expect(await response.json()).toEqual({ error: "runtime_adapter_binding_changed" });
    expect(await f.lease()).toEqual(previous);
    expect(vi.mocked(fetch)).not.toHaveBeenCalled();
  });

  it("registers, refreshes, completes and replays one exact generation", async () => {
    const f = await fixture();
    expect((await f.register()).status).toBe(201);
    expect((await f.register()).status).toBe(200);
    expect(await f.lease()).toMatchObject({
      id: leaseID,
      ...binding,
      owner: "alice@example.com",
      state: "active",
    });
    expect((await f.release()).status).toBe(200);
    const released = await f.lease();
    expect(released).toMatchObject({ ...binding, state: "released" });
    expect((await f.release()).status).toBe(200);
    expect(await f.lease()).toEqual(released);
    expect((await f.register()).status).toBe(409);
    expect(
      (await f.register({ ...registration, runtimeAdapterRegistrationID: "generation-two" }))
        .status,
    ).toBe(200);
    const stale = await f.release();
    expect(stale.status).toBe(409);
    expect(await stale.json()).toEqual({ error: "runtime_adapter_delete_completion_mismatch" });
    expect(await f.lease()).toMatchObject({
      state: "active",
      runtimeAdapterRegistrationID: "generation-two",
    });
    expect(
      (
        await f.release({
          ...completion,
          runtimeAdapterDeleteCompletion: {
            ...completion.runtimeAdapterDeleteCompletion,
            registrationID: "generation-two",
          },
        })
      ).status,
    ).toBe(200);
  });

  it.each([
    { provider: "google" },
    { provider: "google-cloud" },
    { provider: " External " },
    { runtimeAdapterID: undefined },
    { runtimeAdapterID: "sibling-adapter" },
    { runtimeAdapterWorkspaceID: undefined },
    { runtimeAdapterWorkspaceID: "Invalid" },
    { runtimeAdapterRegistrationID: undefined },
    { runtimeAdapterRegistrationID: "Invalid" },
  ])("requires an explicit exact adapter and valid workspace/generation: %j", async (override) => {
    const f = await fixture();
    expect((await f.register({ ...registration, ...override })).status).toBe(403);
    expect(await f.lease()).toBeUndefined();
  });

  it("supports another canonical provider without a provider-specific privilege", async () => {
    const f = await fixture();
    expect((await f.register({ ...registration, provider: "gcp" })).status).toBe(201);
    expect((await f.release({ ...completion, expectedProvider: "google" })).status).toBe(403);
    expect((await f.release({ ...completion, expectedProvider: "gcp" })).status).toBe(200);
  });

  it.each([
    {
      runtimeAdapterID: undefined,
      runtimeAdapterWorkspaceID: undefined,
      runtimeAdapterRegistrationID: undefined,
    },
    { runtimeAdapterID: "sibling-adapter" },
    { runtimeAdapterWorkspaceID: "sibling-workspace" },
    { runtimeAdapterRegistrationID: undefined },
    { owner: "bob@example.com" },
    { org: "other-org" },
    { lifecycle: "managed" },
    { workspaceID: "managed-workspace" },
  ])("cannot take over an existing unbound, sibling or managed record: %j", async (override) => {
    const f = await fixture();
    expect((await f.register()).status).toBe(201);
    const original = { ...(await f.lease()), ...override };
    await f.storage.put(`lease:${leaseID}`, original);
    expect([403, 409]).toContain((await f.register()).status);
    expect(await f.lease()).toEqual(original);
  });

  it("requires the adapter's existing owner claim", async () => {
    const f = await fixture();
    await f.storage.delete(`runtime-adapter-identity:${adapter}`);
    expect((await f.register()).status).toBe(409);
    expect(await f.lease()).toBeUndefined();
  });

  it.each([
    {},
    { delete: true },
    { expectedProvider: "external", delete: false },
    { ...completion, delete: true },
    { ...completion, delete: false },
    { ...completion, expectedProvider: undefined },
    { ...completion, expectedProvider: " External " },
    { ...completion, expectedProvider: "other" },
    { ...completion, expectedProvider: "google" },
    {
      ...completion,
      runtimeAdapterLegacyDeleteCompletion: {
        adapterID: adapter,
        workspaceID: "example-workspace",
        status: "absent",
      },
    },
    {
      ...completion,
      runtimeAdapterDeleteCompletion: {
        ...completion.runtimeAdapterDeleteCompletion,
        status: "present",
      },
    },
    {
      ...completion,
      runtimeAdapterDeleteCompletion: {
        ...completion.runtimeAdapterDeleteCompletion,
        registrationID: undefined,
      },
    },
    {
      ...completion,
      runtimeAdapterDeleteCompletion: {
        ...completion.runtimeAdapterDeleteCompletion,
        adapterID: "sibling-adapter",
      },
    },
    {
      ...completion,
      runtimeAdapterDeleteCompletion: {
        ...completion.runtimeAdapterDeleteCompletion,
        workspaceID: "sibling-workspace",
      },
    },
    {
      ...completion,
      runtimeAdapterDeleteCompletion: {
        ...completion.runtimeAdapterDeleteCompletion,
        registrationID: "generation-two",
      },
    },
  ])("refuses broad, legacy or mismatched completion: %j", async (body) => {
    const f = await fixture();
    expect((await f.register()).status).toBe(201);
    const original = await f.lease();
    expect([403, 409]).toContain((await f.release(body)).status);
    expect(await f.lease()).toEqual(original);
  });

  it("does not resolve a slug or allow a foreign owner completion", async () => {
    const f = await fixture();
    expect((await f.register({ ...registration, slug: "example-slug" })).status).toBe(201);
    const original = await f.lease();
    const slug = await f.send("/v1/leases/example-slug/release", "POST", completion);
    expect(slug.status).toBe(409);
    expect(await slug.json()).toEqual({ error: "runtime_adapter_delete_completion_mismatch" });
    await f.storage.put(`lease:${leaseID}`, { ...original, owner: "bob@example.com" });
    const foreign = await f.release();
    expect(foreign.status).toBe(409);
    expect(await foreign.json()).toEqual({ error: "runtime_adapter_delete_completion_mismatch" });
  });

  it("requires internal scope and rejects forged public internal routes", async () => {
    const f = await fixture();
    const path = `/v1/internal/adapter-lifecycle/leases/${leaseID}/registration`;
    expect((await f.send(path, "PUT", registration, "ordinary-token")).status).toBe(404);
    expect(
      (
        await f.fleet.fetch(
          new Request(`https://example.test${path}`, {
            method: "PUT",
            body: JSON.stringify(registration),
          }),
        )
      ).status,
    ).toBe(403);
    expect(await f.lease()).toBeUndefined();
  });

  it("serializes the scoped registration check with an ordinary registration", async () => {
    const f = await fixture();
    const entered = deferred();
    const proceed = deferred();
    let block = true;
    f.storage.beforeGet = async (key) => {
      if (key === `lease:${leaseID}` && block) {
        block = false;
        entered.resolve();
        await proceed.promise;
      }
    };
    const ordinary = f.register(
      { provider: "external", target: "linux", host: "192.0.2.2" },
      "ordinary-token",
    );
    await entered.promise;
    const scoped = f.register();
    proceed.resolve();
    expect((await ordinary).status).toBe(201);
    expect((await scoped).status).toBe(403);
    expect(await f.lease()).toMatchObject({ host: "192.0.2.2", state: "active" });
    expect((await f.lease())?.runtimeAdapterID).toBeUndefined();
  });

  it.each([
    { id: "sibling-lease" },
    { owner: "bob@example.com", share: { users: { "alice@example.com": "manage" } } },
    { org: orgKeyForLabel("sibling-org"), share: { users: { "alice@example.com": "manage" } } },
    { lifecycle: "managed" },
    { workspaceID: "managed-workspace" },
    { runtimeAdapterID: undefined },
    { runtimeAdapterID: "sibling-adapter" },
    { runtimeAdapterWorkspaceID: "sibling-workspace" },
    { runtimeAdapterRegistrationID: "generation-two" },
  ])("denies an out-of-scope record independently of provider: %j", async (override) => {
    const f = await fixture();
    expect((await f.register()).status).toBe(201);
    const original = { ...(await f.lease()), ...override };
    await f.storage.put(`lease:${leaseID}`, original);
    await Promise.all(
      ["external", "gcp"].map(async (expectedProvider) => {
        const response = await f.release({ ...completion, expectedProvider });
        expect(response.status).toBe(409);
        expect(await response.json()).toEqual({
          error: "runtime_adapter_delete_completion_mismatch",
        });
      }),
    );
    expect(await f.lease()).toEqual(original);
  });

  it.each(
    [
      { id: "sibling-lease" },
      { owner: "bob@example.com" },
      { org: orgKeyForLabel("sibling-org") },
      { lifecycle: "managed" },
      { workspaceID: "managed-workspace" },
      { runtimeAdapterID: undefined },
      { runtimeAdapterID: "sibling-adapter" },
      { runtimeAdapterWorkspaceID: "sibling-workspace" },
      { runtimeAdapterRegistrationID: "generation-two" },
    ].flatMap((override) => ["external", "gcp"].map((provider) => ({ ...override, provider }))),
  )("rechecks scope before provider in the final release fence: %j", async (override) => {
    const f = await fixture();
    expect((await f.register()).status).toBe(201);
    const entered = deferred();
    const proceed = deferred();
    let reads = 0;
    f.storage.beforeGet = async (key) => {
      if (key === `lease:${leaseID}` && ++reads === 2) {
        entered.resolve();
        await proceed.promise;
      }
    };
    const release = f.release();
    await entered.promise;
    // Model an already committed replacement seen by the final locked read.
    // The real Durable Object owns the release queue and per-lease delete lock.
    const current = f.storage.values.get(`lease:${leaseID}`) as LeaseRecord;
    const replacement = { ...current, ...override };
    f.storage.values.set(`lease:${leaseID}`, replacement);
    proceed.resolve();
    const response = await release;
    expect(response.status).toBe(409);
    expect(await response.json()).toEqual({ error: "runtime_adapter_delete_completion_mismatch" });
    expect(await f.lease()).toEqual(replacement);
  });

  it("keeps registration queued and release outside the outer queue", () => {
    const base = "https://example.test/v1/internal/adapter-lifecycle/leases/example-lease/";
    expect(coordinatorRequestQueue(new Request(base + "registration", { method: "PUT" }))).toBe(
      "lifecycle",
    );
    expect(coordinatorRequestQueue(new Request(base + "release", { method: "POST" }))).toBe(
      "direct",
    );
  });
});

it("accepts only the current scoped generation and drops its samples on replacement", async () => {
  const { fleet, workerEnv, runtime } = await fixture({
    CRABBOX_POOL_METRICS_ACCESS_JSON: JSON.stringify({
      teamDomain: "demo.cloudflareaccess.com",
      audience: "pool",
      clientID: "reader.access",
      adapterID: adapter,
      owner: env.CRABBOX_RUNTIME_ADAPTER_OWNER,
      org: env.CRABBOX_RUNTIME_ADAPTER_ORG,
    }),
  });
  const agents = (fleet as unknown as { runtimeAdapterAgents: Map<string, WebSocket> })
    .runtimeAdapterAgents;
  const connect = (generation: string) => {
    const socket = { readyState: WebSocket.OPEN } as WebSocket;
    runtime.setSocketAttachment(socket, {
      kind: "runtime-adapter-agent",
      adapterID: adapter,
      owner: env.CRABBOX_RUNTIME_ADAPTER_OWNER,
      org: orgKeyForLabel("example-org"),
      scopedConnector: true,
      poolGeneration: generation,
    });
    agents.set(adapter, socket);
  };
  const body = JSON.stringify({
    type: "telemetry.snapshot",
    version: 1,
    sequence: 1,
    observedAt: Math.floor(Date.now() / 1000),
    capacity: {
      workers: 8,
      fresh: 8,
      paused: 0,
      slots: 16,
      assigned: 1,
      cores: 128,
      memoryBytes: 1024,
    },
  });
  const post = (generation: string, bearer = connector, payload = body) =>
    worker.fetch(
      new Request("https://example.test/v1/adapters/" + adapter + "/snapshot", {
        method: "POST",
        headers: { authorization: "Bearer " + bearer, "x-crabbox-pool-generation": generation },
        body: payload,
      }),
      workerEnv,
    );
  const read = async () =>
    (await fleet.fetch(new Request("https://crabbox.internal/v1/internal/pool-metrics"))).text();
  const first = "a".repeat(32),
    second = "b".repeat(32);
  expect((await post(first)).status).toBe(409);
  connect(first);
  expect((await post(first, token)).status).toBe(403);
  expect((await post(first, "ordinary-token")).status).toBe(403);
  expect((await post(first, connector, "x".repeat(16385))).status).toBe(413);
  expect((await post(first)).status).toBe(204);
  expect((await post(first)).status).toBe(400);
  expect(await read()).toContain("crabbox_pool_workers 8");
  connect(second);
  expect((await post(first)).status).toBe(409);
  expect(await read()).not.toContain("crabbox_pool_workers ");
  expect((await post(second)).status).toBe(204);
  expect(
    coordinatorRequestQueue(
      new Request("https://crabbox.internal/v1/internal/pool-metrics", { method: "POST" }),
    ),
  ).toBe("direct");
});

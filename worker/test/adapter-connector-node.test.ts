import { once } from "node:events";
import { request, type OutgoingHttpHeaders, type Server } from "node:http";

import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";

import type { Env } from "../src/types";

const fixture = vi.hoisted(() => ({
  server: undefined as Server | undefined,
  fleetFetch: vi.fn<(request: Request) => Promise<Response>>(async (_request: Request) =>
    Response.json({ ticket: "synthetic-ticket" }),
  ),
  ready: vi.fn<() => Promise<void>>(async () => {}),
  token: "ab".repeat(32),
  lifecycleToken: "cd".repeat(32),
  env: {} as Env,
}));

// Load the actual HTTP/upgrade handlers on a kernel-assigned loopback port.
// Only storage and provider startup are replaced; no database or remote I/O is needed.
vi.mock("node:http", async (importOriginal) => {
  const http = await importOriginal<typeof import("node:http")>();
  return {
    ...http,
    createServer: (handler: Parameters<typeof http.createServer>[1]) => {
      const server = http.createServer(handler);
      fixture.server = server;
      const listen = server.listen.bind(server);
      server.listen = (() => listen(0, "127.0.0.1")) as typeof server.listen;
      return server;
    },
  };
});

vi.mock("../node/aws-deployment", () => ({
  nodeCoordinatorEnv: () =>
    Object.assign(fixture.env, {
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: fixture.token,
      CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: fixture.lifecycleToken,
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "example-adapter",
      CRABBOX_RUNTIME_ADAPTER_OWNER: "alice@example.com",
      CRABBOX_RUNTIME_ADAPTER_ORG: "example-org",
      CRABBOX_SHARED_TOKEN: "synthetic-shared",
      CRABBOX_SHARED_OWNER: "operator@example.com",
      CRABBOX_DEFAULT_ORG: "example-org",
    }),
  createAWSDeploymentGuard: () => ({ start: async () => {}, ready: fixture.ready }),
  requiresAWSDeploymentReadiness: () => false,
}));

vi.mock("../node/node-runtime", () => ({
  NodeCoordinatorRuntime: class {
    storage = { ready: fixture.ready };
    setOperationRunner() {}
    async start() {}
    runWithUpgrade(_context: unknown, callback: () => Promise<Response>) {
      return callback();
    }
  },
}));

vi.mock("../src/fleet", () => ({
  FleetCoordinator: class {
    async prepareBridgeRequest() {}
    fetch = fixture.fleetFetch;
  },
}));

function nodeResponse(url: string, headers: OutgoingHttpHeaders, method = "GET") {
  return new Promise<{ status: number | undefined; body: string }>((resolve, reject) => {
    const client = request(url, { headers, method });
    client.once("error", reject);
    client.once("upgrade", (_response, socket) => {
      socket.destroy();
      reject(new Error("connector credential upgraded"));
    });
    client.setTimeout(2_000, () => client.destroy(new Error("fixture request timed out")));
    client.once("response", (response) => {
      let body = "";
      response.setEncoding("utf8");
      response.on("data", (chunk: string) => {
        body += chunk;
      });
      response.once("error", reject);
      response.once("end", () => resolve({ status: response.statusCode, body }));
    });
    client.end();
  });
}

describe("Node adapter connector boundary", () => {
  const signals = ["SIGINT", "SIGTERM"] as const;
  const previousListeners = new Map(signals.map((name) => [name, process.listeners(name)]));
  let origin: string;

  beforeAll(async () => {
    vi.stubEnv("DATABASE_URL", "postgresql://example.invalid/unused");
    await import("../node/server");
    const server = fixture.server;
    if (!server) throw new Error("fixture server missing");
    if (!server.listening) await once(server, "listening");
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("fixture address missing");
    origin = `http://127.0.0.1:${address.port}`;
  });

  afterAll(async () => {
    for (const name of signals) {
      for (const listener of process.listeners(name)) {
        if (!previousListeners.get(name)?.includes(listener)) process.off(name, listener);
      }
    }
    fixture.server?.closeAllConnections();
    if (fixture.server?.listening) {
      await new Promise<void>((resolve, reject) => {
        fixture.server!.close((error) => (error ? reject(error) : resolve()));
      });
    }
    vi.unstubAllEnvs();
  });

  it.each(["/v1/ready", "/portal/assets/app.js", "/v1/health", "/portal/login"])(
    "rejects the connector before the HTTP shortcut %s",
    async (path) => {
      fixture.fleetFetch.mockClear();
      fixture.ready.mockClear();
      const response = await fetch(origin + path, {
        headers: { authorization: `Bearer ${fixture.token}` },
        redirect: "manual",
      });
      expect(response.status).toBe(403);
      expect(await response.json()).toEqual({ error: "adapter_connector_scope_forbidden" });
      expect(fixture.fleetFetch).not.toHaveBeenCalled();
      expect(fixture.ready).not.toHaveBeenCalled();
    },
  );

  it("preserves unauthenticated readiness and ordinary coordinator authentication", async () => {
    const ready = await fetch(origin + "/v1/ready");
    expect(ready.status).toBe(200);
    expect(await ready.json()).toEqual({ ok: true });
    const ordinary = await fetch(origin + "/v1/leases", {
      headers: { authorization: "Bearer synthetic-shared" },
    });
    expect(ordinary.status).toBe(200);
    await ordinary.arrayBuffer();
    expect(fixture.fleetFetch.mock.lastCall?.[0].headers.get("x-crabbox-owner")).toBe(
      "operator@example.com",
    );
  });

  it.each([
    ["token", "CRABBOX_ADMIN_TOKEN"],
    ["token", "CRABBOX_SHARED_TOKEN"],
    ["lifecycleToken", "CRABBOX_ADMIN_TOKEN"],
    ["lifecycleToken", "CRABBOX_SHARED_TOKEN"],
  ] as const)(
    "reserves cookie-derived %s against %s on the actual Node entry",
    async (key, ordinaryKey) => {
      const previous = fixture.env[ordinaryKey];
      fixture.env[ordinaryKey] = fixture[key];
      try {
        fixture.fleetFetch.mockClear();
        const response = await nodeResponse(origin + "/portal", {
          cookie: `__Host-crabbox_session=${fixture[key]}`,
        });
        expect(response.status).toBe(302);
        expect(fixture.fleetFetch).not.toHaveBeenCalled();
      } finally {
        fixture.env[ordinaryKey] = previous;
      }
    },
  );

  it("keeps an ordinary browser credential on its existing Node path", async () => {
    fixture.fleetFetch.mockClear();
    const response = await nodeResponse(origin + "/portal", {
      cookie: "__Host-crabbox_session=synthetic-shared",
    });
    expect(response.status).toBe(200);
    expect(fixture.fleetFetch.mock.lastCall?.[0].headers.get("x-crabbox-owner")).toBe(
      "operator@example.com",
    );
  });

  it("passes an HTTP ticket body to Fleet without the connector bearer", async () => {
    fixture.fleetFetch.mockClear();
    const response = await fetch(origin + "/v1/adapters/example-adapter/ticket", {
      method: "POST",
      headers: { authorization: `Bearer ${fixture.token}`, "content-type": "application/json" },
      body: "{}",
    });
    expect(response.status).toBe(200);
    await response.arrayBuffer();
    expect(fixture.fleetFetch).toHaveBeenCalledOnce();
    const forwarded = fixture.fleetFetch.mock.lastCall![0];
    expect(forwarded.headers.get("authorization")).toBeNull();
    expect(forwarded.headers.get("x-crabbox-admin")).toBe("false");
    expect(forwarded.headers.get("x-crabbox-owner")).toBe("alice@example.com");
    expect(await forwarded.text()).toBe("{}");
  });

  it("bounds the Node upload and strips credentials before dispatch", async () => {
    const endpoint = origin + "/v1/adapters/example-adapter/snapshot";
    const post = (body: string) =>
      fetch(endpoint, {
        method: "POST",
        headers: {
          authorization: "Bearer " + fixture.token,
          "x-crabbox-pool-generation": "a".repeat(32),
        },
        body,
      });
    fixture.fleetFetch.mockClear();
    expect((await post("{}")).status).toBe(403);
    fixture.env.CRABBOX_POOL_METRICS_ACCESS_JSON = JSON.stringify({
      teamDomain: "demo.cloudflareaccess.com",
      audience: "pool",
      clientID: "reader.access",
      adapterID: "example-adapter",
      owner: "alice@example.com",
      org: "example-org",
    });
    try {
      expect((await post("x".repeat(16385))).status).toBe(413);
      expect((await post("{}")).status).toBe(200);
      expect(fixture.fleetFetch).toHaveBeenCalledOnce();
      const forwarded = fixture.fleetFetch.mock.lastCall![0];
      expect(forwarded.url).toBe("https://crabbox.internal/v1/internal/pool-metrics");
      expect(forwarded.headers.has("authorization")).toBe(false);
      expect(await forwarded.text()).toBe("{}");
    } finally {
      delete fixture.env.CRABBOX_POOL_METRICS_ACCESS_JSON;
    }
  });

  it("rejects the connector on the actual Node upgrade event", async () => {
    fixture.fleetFetch.mockClear();
    const result = await nodeResponse(origin + "/v1/adapters/example-adapter/agent", {
      authorization: `Bearer ${fixture.token}`,
      connection: "Upgrade",
      upgrade: "websocket",
    });
    expect(result.status).toBe(403);
    expect(JSON.parse(result.body)).toEqual({ error: "adapter_connector_scope_forbidden" });
    expect(fixture.fleetFetch).not.toHaveBeenCalled();
  });

  it.each([
    [false, false],
    [false, true],
    [true, false],
    [true, true],
  ])(
    "reserves raw duplicate Authorization fields (upgrade=%s, connectorFirst=%s)",
    async (upgrade, connectorFirst) => {
      fixture.fleetFetch.mockClear();
      const authorization = [`Bearer synthetic-shared`, `Bearer ${fixture.token}`];
      if (connectorFirst) authorization.reverse();
      const result = await nodeResponse(
        origin + `/v1/adapters/example-adapter/${upgrade ? "agent" : "ticket"}`,
        {
          authorization,
          ...(upgrade ? { connection: "Upgrade", upgrade: "websocket" } : {}),
        },
        upgrade ? "GET" : "POST",
      );
      expect(result.status).toBe(403);
      expect(fixture.fleetFetch).not.toHaveBeenCalled();
    },
  );

  it("preserves ordinary first-Authorization behavior without a connector credential", async () => {
    const result = await nodeResponse(origin + "/v1/leases", {
      authorization: ["Bearer synthetic-shared", "Bearer unrelated"],
    });
    expect(result.status).toBe(200);
  });

  it.each(["/v1/ready", "/v1/health", "/portal/assets/app.js", "/portal/login"])(
    "rejects the lifecycle bearer before HTTP shortcut %s",
    async (path) => {
      fixture.fleetFetch.mockClear();
      fixture.ready.mockClear();
      const result = await nodeResponse(origin + path, {
        authorization: `Bearer ${fixture.lifecycleToken}`,
      });
      expect(result.status).toBe(403);
      expect(JSON.parse(result.body)).toEqual({ error: "adapter_lifecycle_scope_forbidden" });
      expect(fixture.fleetFetch).not.toHaveBeenCalled();
      expect(fixture.ready).not.toHaveBeenCalled();
    },
  );

  it.each([
    [false, false],
    [false, true],
    [true, false],
    [true, true],
  ])(
    "reserves duplicate lifecycle headers (upgrade=%s, lifecycleFirst=%s)",
    async (upgrade, lifecycleFirst) => {
      fixture.fleetFetch.mockClear();
      const authorization = ["Bearer synthetic-shared", `Bearer ${fixture.lifecycleToken}`];
      if (lifecycleFirst) authorization.reverse();
      const result = await nodeResponse(
        origin + "/v1/leases/example-lease/registration",
        {
          authorization,
          ...(upgrade ? { connection: "Upgrade", upgrade: "websocket" } : {}),
        },
        "PUT",
      );
      expect(result.status).toBe(403);
      expect(JSON.parse(result.body)).toEqual({ error: "adapter_lifecycle_scope_forbidden" });
      expect(fixture.fleetFetch).not.toHaveBeenCalled();
    },
  );

  it.each([
    [true, 409, '{"error":"runtime_adapter_delete_completion_mismatch"}'],
    [false, 404, "old backend route is missing"],
  ])(
    "keeps an old backend release miss unconfirmed for scoped=%s",
    async (scoped, status, body) => {
      const path = "/v1/leases/example-lease/release";
      fixture.fleetFetch.mockClear();
      fixture.fleetFetch.mockResolvedValueOnce(
        new Response("old backend route is missing", { status: 404 }),
      );
      const result = await nodeResponse(
        origin + path,
        {
          authorization: `Bearer ${scoped ? fixture.lifecycleToken : "synthetic-shared"}`,
          "x-crabbox-adapter-lifecycle-id": "forged-adapter",
        },
        "POST",
      );
      expect(result).toMatchObject({ status, body });
      expect(fixture.fleetFetch).toHaveBeenCalledOnce();
      const forwarded = fixture.fleetFetch.mock.lastCall![0];
      expect(new URL(forwarded.url).pathname).toBe(
        scoped ? "/v1/internal/adapter-lifecycle/leases/example-lease/release" : path,
      );
    },
  );

  it("forwards only internal scoped registration and rejects its upgrade", async () => {
    const headers = { authorization: `Bearer ${fixture.lifecycleToken}` };
    fixture.fleetFetch.mockClear();
    const result = await nodeResponse(
      origin + "/v1/leases/example-lease/registration",
      headers,
      "PUT",
    );
    expect(result.status).toBe(200);
    const forwarded = fixture.fleetFetch.mock.lastCall![0];
    expect(new URL(forwarded.url).pathname).toBe(
      "/v1/internal/adapter-lifecycle/leases/example-lease/registration",
    );
    expect(forwarded.headers.get("x-crabbox-adapter-lifecycle-id")).toBe("example-adapter");
    expect(forwarded.headers.has("authorization")).toBe(false);
    fixture.fleetFetch.mockClear();
    expect(
      (
        await nodeResponse(
          origin + "/v1/leases/example-lease/registration",
          { ...headers, connection: "Upgrade", upgrade: "websocket" },
          "PUT",
        )
      ).status,
    ).toBe(403);
    expect(fixture.fleetFetch).not.toHaveBeenCalled();
  });
});

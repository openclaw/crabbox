import { EventEmitter } from "node:events";
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";

import { beforeEach, describe, expect, it, vi } from "vitest";
import { WebSocket as NodeWebSocket } from "ws";

import { AsyncMutex } from "../src/async-mutex";
import { routeCoordinatorRequest } from "../src/coordinator-entry";
import type { CoordinatorStorageView } from "../src/coordinator-runtime";
import { sha256Hex } from "../src/encoding";
import { FleetCoordinator } from "../src/fleet";
import { orgKeyForLabel } from "../src/org-identity";
import type { Env } from "../src/types";
import { ProvisioningTestStorage } from "./provisioning-fixtures";

type OperationRunner = <T>(callback: () => Promise<T>) => Promise<T>;

function deferred<T>(): { promise: Promise<T>; resolve: (value: T) => void } {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((resolvePromise) => {
    resolve = resolvePromise;
  });
  return { promise, resolve };
}

const mocks = vi.hoisted(() => {
  const executeSql = vi.fn<(...args: unknown[]) => Promise<void>>(async () => {});
  const boss = {
    on: vi.fn<(...args: unknown[]) => unknown>(),
    start: vi.fn<() => Promise<void>>(async () => {}),
    stop: vi.fn<(...args: unknown[]) => Promise<void>>(async () => {}),
    createQueue: vi.fn<(...args: unknown[]) => Promise<void>>(async () => {}),
    work: vi.fn<(...args: unknown[]) => Promise<string>>(async () => "worker-id"),
    schedule: vi.fn<(...args: unknown[]) => Promise<void>>(async () => {}),
    send: vi.fn<(...args: unknown[]) => Promise<string | null>>(async () => "job-id"),
    getDb: () => ({ executeSql }),
  };
  const storage = {
    transaction:
      vi.fn<
        (callback: (transaction: CoordinatorStorageView) => Promise<unknown>) => Promise<unknown>
      >(),
    list: vi.fn<(...args: unknown[]) => Promise<Map<string, unknown>>>(),
    initialize: vi.fn<() => Promise<void>>(async () => {}),
    close: vi.fn<() => Promise<void>>(async () => {}),
    get: vi.fn<(key: string) => Promise<unknown>>(async () => undefined),
    put: vi.fn<(key: string, value: unknown) => Promise<void>>(async () => {}),
    delete: vi.fn<(key: string) => Promise<void>>(async () => {}),
    take: vi.fn<(key: string) => Promise<unknown>>(async () => undefined),
  };
  return { boss, storage, executeSql };
});

vi.mock("pg-boss", () => ({
  PgBoss: function PgBoss() {
    return mocks.boss;
  },
}));

vi.mock("../node/postgres-storage", () => ({
  PostgresCoordinatorStorage: function PostgresCoordinatorStorage() {
    return mocks.storage;
  },
}));

import { NodeCoordinatorRuntime } from "../node/node-runtime";
import { fleetRequestQueue } from "../node/server-support";

describe("NodeCoordinatorRuntime", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    const storage = new ProvisioningTestStorage();
    mocks.storage.get.mockImplementation((key) => storage.get(key));
    mocks.storage.put.mockImplementation((key, value) => storage.put(key, value));
    mocks.storage.delete.mockImplementation((key) => storage.delete(key));
    mocks.storage.transaction.mockImplementation((callback) => storage.transaction(callback));
    mocks.storage.list.mockImplementation((options) =>
      storage.list(options as Parameters<CoordinatorStorageView["list"]>[0]),
    );
  });

  it("admits host credentials through the shared entrypoint and durable Node fleet boundary", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const env = {
      CRABBOX_ADMIN_TOKEN: "synthetic-admin-token",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const fleet = new FleetCoordinator(runtime, env);
    const hostID = "11111111-1111-4111-8111-111111111111";
    const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
    const token = `cbxh_${hostID}_1_${"ab".repeat(32)}`;
    const call = (path: string, secret: string, body?: unknown, method = "POST") =>
      routeCoordinatorRequest(
        new Request(`https://broker.example.com${path}`, {
          method,
          headers: {
            authorization: `Bearer ${secret}`,
            "content-type": "application/json",
            "x-crabbox-owner": "operator@example.com",
            "x-crabbox-admin": "true",
          },
          ...(body === undefined ? {} : { body: JSON.stringify(body) }),
        }),
        env,
        (r) => fleet.fetch(r),
      );
    const enrollment = await call("/v1/ssh-hosts", "synthetic-admin-token", {
      id: hostID,
      name: "node-builder",
      target: "linux",
      architecture: "amd64",
      runtime: "native-user",
      template: "tools-v1",
      capabilities: [],
      hostKey: key,
      credential: {
        purpose: "agent",
        version: 1,
        generation: 1,
        tokenHash: await sha256Hex(token),
        expiresAt: new Date(Date.now() + 86400_000).toISOString(),
      },
    });
    expect(enrollment.status).toBe(201);
    expect((await call(`/v1/ssh-hosts/${hostID}/heartbeat`, token, { hostKey: key })).status).toBe(
      200,
    );
    expect((await call("/v1/ssh-hosts", token, undefined, "GET")).status).toBe(403);
    expect((await call("/v1/leases", token, {})).status).toBe(403);
    expect(
      (await call(`/v1/ssh-hosts/${hostID}/heartbeat`, "synthetic-admin-token", { hostKey: key }))
        .status,
    ).toBe(401);
    expect(
      (await call(`/v1/ssh-hosts/${hostID}/credential/revoke`, "synthetic-admin-token", {})).status,
    ).toBe(200);
    expect((await call(`/v1/ssh-hosts/${hostID}/heartbeat`, token, { hostKey: key })).status).toBe(
      401,
    );
  });

  it("accepts control traffic during unrelated lifecycle work without holding its grant checks", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const mutex = new AsyncMutex();
    runtime.setOperationRunner((callback) => mutex.run(callback));
    const env = {
      CRABBOX_SHARED_TOKEN: "synthetic-control-token",
      CRABBOX_SHARED_OWNER: "alice@example.com",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const fleet = new FleetCoordinator(runtime, env);
    const server = createServer();
    const upgrades: Promise<unknown>[] = [];
    server.on("upgrade", (request, socket, head) => {
      const headers = new Headers();
      for (let index = 0; index < request.rawHeaders.length; index += 2) {
        headers.append(request.rawHeaders[index]!, request.rawHeaders[index + 1]!);
      }
      const context = { request, socket, head, upgraded: false };
      upgrades.push(
        runtime.runWithUpgrade(context, () =>
          routeCoordinatorRequest(
            new Request(`http://localhost${request.url}`, { headers }),
            env,
            (prepared) =>
              fleetRequestQueue(prepared) === "direct"
                ? fleet.fetch(prepared)
                : mutex.run(() => fleet.fetch(prepared)),
          ),
        ),
      );
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("missing fixture listener");
    const release = deferred<void>();
    const entered = deferred<void>();
    const lifecycle = runtime.runExclusive(async () => {
      entered.resolve();
      await release.promise;
    });
    await entered.promise;
    const client = new NodeWebSocket(`ws://127.0.0.1:${address.port}/v1/control`, {
      headers: { authorization: "Bearer synthetic-control-token" },
    });
    const opened = new Promise<void>((resolve, reject) => {
      client.once("open", resolve);
      client.once("error", reject);
    });
    const messages: unknown[] = [];
    client.on("message", (data) => messages.push(JSON.parse(data.toString())));
    try {
      await vi.waitFor(() =>
        expect(messages).toEqual([expect.objectContaining({ type: "hello" })]),
      );
      client.send(JSON.stringify({ type: "ping" }));
      const transportPong = new Promise<void>((resolve) => client.once("pong", resolve));
      client.ping();
      await transportPong;
      await vi.waitFor(() => expect(messages.at(-1)).toEqual({ type: "pong" }));
      release.resolve();
      await lifecycle;
      await vi.waitFor(() => expect(messages.at(-1)).toEqual({ type: "pong" }));
      const closed = new Promise<number>((resolve) => client.once("close", resolve));
      env.CRABBOX_SHARED_TOKEN = "synthetic-rotated-token";
      client.send(JSON.stringify({ type: "heartbeat", leaseID: "cbx_abcdef012345" }));
      expect(await closed).toBe(1008);
      expect(messages).not.toContainEqual(expect.objectContaining({ type: "heartbeat" }));
    } finally {
      release.resolve();
      await lifecycle;
      await Promise.all(upgrades);
      await opened;
      client.terminate();
      await runtime.stop();
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });

  it("delivers a retained WebVNC greeting once over real sockets after reconstruction", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const env = { CRABBOX_DEFAULT_ORG: "example-org" } as Env;
    const id = "cbx_000000000001";
    const owner = "alice@example.com";
    const org = orgKeyForLabel("example-org");
    await mocks.storage.put(`lease:${id}`, {
      id,
      owner,
      org,
      provider: "external",
      lifecycle: "registered",
      state: "active",
      desktop: true,
      host: "192.0.2.1",
      createdAt: new Date().toISOString(),
      expiresAt: new Date(Date.now() + 60_000).toISOString(),
    });
    let fleet = new FleetCoordinator(runtime, env);
    const accept = runtime.acceptWebSocket.bind(runtime);
    vi.spyOn(runtime, "acceptWebSocket").mockImplementation((socket, attachment, tags) => {
      accept(socket, attachment, tags, {
        message: (data) => fleet.webSocketMessage(socket, data),
        close: (code, reason) => fleet.webSocketClose(socket, code, reason, true),
        error: () => fleet.webSocketError(socket, new Error("socket error")),
      });
    });
    const server = createServer();
    const upgrades: Promise<unknown>[] = [];
    let agentSocket: WebSocket | undefined;
    server.on("upgrade", (request, socket, head) => {
      const context = { request, socket, head, upgraded: false };
      upgrades.push(
        runtime.runWithUpgrade(context, async () => {
          if (request.url === "/agent") {
            agentSocket = runtime.createWebSocketUpgrade().socket;
            runtime.acceptWebSocket(
              agentSocket,
              {
                kind: "webvnc-agent",
                leaseID: id,
                id: "agent_restart",
                capabilities: new Set<string>(),
                auth: "proxy",
                owner,
                org,
                admin: false,
              },
              [],
              { message() {}, close() {}, error() {} },
            );
            return;
          }
          const response = await fleet.fetch(
            new Request(`http://localhost${request.url}`, {
              headers: {
                upgrade: "websocket",
                "x-crabbox-auth": "proxy",
                "x-crabbox-owner": owner,
                "x-crabbox-org": "example-org",
              },
            }),
          );
          if (!context.upgraded) {
            socket.destroy();
            throw new Error(`viewer upgrade failed: ${response.status} ${await response.text()}`);
          }
        }),
      );
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("missing fixture listener");
    const agent = new NodeWebSocket(`ws://127.0.0.1:${address.port}/agent`);
    let viewer: NodeWebSocket | undefined;
    try {
      await new Promise<void>((resolve, reject) => {
        agent.once("open", resolve);
        agent.once("error", reject);
      });
      fleet = new FleetCoordinator(runtime, env);
      agent.send(Buffer.from("RFB 003.008\n"));
      await vi.waitFor(() =>
        expect(runtime.socketAttachment(agentSocket!)).toHaveProperty("pendingWebVNC.bytes", 12),
      );
      fleet = new FleetCoordinator(runtime, env);
      const received: string[] = [];
      viewer = new NodeWebSocket(`ws://127.0.0.1:${address.port}/portal/leases/${id}/vnc/viewer`);
      viewer.on("message", (data) => received.push(data.toString()));
      viewer.on("error", () => {});
      await vi.waitFor(() => expect(received).toEqual(["RFB 003.008\n"]));
      fleet = new FleetCoordinator(runtime, env);
      agent.send(Buffer.from("paired-frame"));
      await vi.waitFor(() => expect(received).toEqual(["RFB 003.008\n", "paired-frame"]));
      const reply = new Promise<string>((resolve) =>
        agent.once("message", (data) => resolve(data.toString())),
      );
      viewer.send(Buffer.from("viewer-reply"));
      expect(await reply).toBe("viewer-reply");
      expect(runtime.socketAttachment(agentSocket!)).not.toHaveProperty("pendingWebVNC");
    } finally {
      agent.terminate();
      viewer?.terminate();
      await Promise.all(upgrades);
      await runtime.stop();
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });

  it("allows an active alarm to enqueue one successor", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");

    await runtime.start(async () => {});

    expect(mocks.boss.createQueue).toHaveBeenCalledWith(
      "coordinator-alarm",
      expect.objectContaining({ policy: "short" }),
    );
  });

  it("starts storage recovery after initialization and before scheduling jobs", async () => {
    const initialized = deferred<void>();
    mocks.storage.initialize.mockImplementationOnce(() => initialized.promise);
    const recovery = vi.fn<() => void>();
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    try {
      const startup = runtime.start(async () => {}, recovery);
      expect(recovery).not.toHaveBeenCalled();
      initialized.resolve();
      await startup;
      expect(recovery).toHaveBeenCalledTimes(1);
      expect(recovery.mock.invocationCallOrder[0]).toBeLessThan(
        mocks.boss.start.mock.invocationCallOrder[0]!,
      );
    } finally {
      await runtime.stop();
    }
  });

  it("persists the scheduled alarm time across Node coordinator restarts", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    mocks.storage.get.mockResolvedValueOnce(1234);

    await expect(runtime.getAlarm()).resolves.toBe(1234);
    await runtime.scheduleAlarm(5678);
    await expect(runtime.getAlarm()).resolves.toBe(5678);
    await runtime.clearAlarm();

    await expect(runtime.getAlarm()).resolves.toBeUndefined();
    expect(mocks.storage.transaction).toHaveBeenCalledTimes(2);
    expect(mocks.executeSql).toHaveBeenCalledTimes(2);
    for (const [sql, params] of mocks.executeSql.mock.calls) {
      expect(params).toEqual(["coordinator-alarm"]);
      expect(sql).toContain("state in ('created', 'retry')");
      expect(sql).not.toMatch(/\boffset\b/i);
    }
  });

  it("keeps an unchanged alarm and replaces it once when the wake time changes", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const first = Date.now() + 120_000;
    const next = first - 60_000;
    try {
      await runtime.scheduleAlarm(first);
      mocks.executeSql.mockClear();
      mocks.boss.send.mockClear();

      await runtime.scheduleAlarm(first);
      await runtime.commitAndWake(async (tx) => tx.put("unrelated", true));
      expect(mocks.executeSql).not.toHaveBeenCalled();
      expect(mocks.boss.send).not.toHaveBeenCalled();

      await runtime.scheduleAlarm(next);
      await runtime.scheduleAlarm(next);
      expect(mocks.executeSql).toHaveBeenCalledTimes(1);
      expect(mocks.boss.send).toHaveBeenCalledExactlyOnceWith(
        "coordinator-alarm",
        null,
        expect.objectContaining({ startAfter: new Date(next) }),
      );
      await runtime.clearAlarm();
      await runtime.scheduleAlarm(next);
      expect(mocks.boss.send).toHaveBeenCalledTimes(2);
    } finally {
      await runtime.stop();
    }
  });

  it("allows a delivered alarm to schedule a successor at the same deadline", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const time = Date.now() + 60_000;
    try {
      await runtime.start(() => runtime.scheduleAlarm(time));
      mocks.boss.send.mockClear();
      await runtime.scheduleAlarm(time);
      const deliver = mocks.boss.work.mock.calls.find(
        ([name]) => name === "coordinator-alarm",
      )![2] as (jobs: { id: string }[]) => Promise<void>;
      await deliver([{ id: "job-id" }]);
      expect(mocks.boss.send).toHaveBeenCalledTimes(2);
    } finally {
      await runtime.stop();
    }
  });

  it("retries an unconfirmed alarm and forgets the old deadline after a failed replacement", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    const first = Date.now() + 120_000;
    try {
      mocks.boss.send.mockResolvedValueOnce(null);
      await runtime.scheduleAlarm(first);
      await runtime.scheduleAlarm(first);
      expect(mocks.boss.send).toHaveBeenCalledTimes(2);
      mocks.boss.send.mockRejectedValueOnce(new Error("lost queue notification"));
      await runtime.scheduleAlarm(first - 60_000);
      await runtime.scheduleAlarm(first);
      expect(mocks.boss.send).toHaveBeenCalledTimes(4);
    } finally {
      log.mockRestore();
      await runtime.stop();
    }
  });

  it("repairs a committed due marker with no queued job at startup and during slow maintenance", async () => {
    vi.useFakeTimers();
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const at = Date.now();
    const due = `provisioning-due:${at.toString().padStart(16, "0")}:lease`;
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    mocks.boss.send.mockRejectedValueOnce(new Error("lost queue notification"));
    await runtime.commitAndWake(async (transaction) => {
      await transaction.put(due, { operationID: "lease", at });
    });
    await runtime.stop();
    const restarted = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const ticks = vi.fn<() => Promise<void>>(async () => {
      await restarted.storage.delete(due);
    });
    restarted.registerProvisioningTick(ticks);
    await restarted.start(async () => {});
    expect(ticks).toHaveBeenCalledTimes(1);
    const maintenance = deferred<void>();
    restarted.ownMaintenance(maintenance.promise);
    await restarted.storage.put(due, { operationID: "lease", at: Date.now() });
    await vi.advanceTimersByTimeAsync(1000);
    expect(ticks).toHaveBeenCalledTimes(2);
    maintenance.resolve();
    await restarted.stop();
    log.mockRestore();
    vi.useRealTimers();
  });

  it("keeps scanning due work when the queue hint is stalled", async () => {
    vi.useFakeTimers();
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const ticks = vi.fn<() => Promise<void>>(async () => {});
    runtime.registerProvisioningTick(ticks);
    await runtime.start(async () => {});
    const stalled = deferred<void>();
    mocks.executeSql.mockImplementationOnce(() => stalled.promise);
    const at = Date.now();
    const committed = runtime.commitAndWake(async (transaction) => {
      await transaction.put(`provisioning-due:${at.toString().padStart(16, "0")}:lease`, {
        operationID: "lease",
        at,
      });
    });
    await vi.advanceTimersByTimeAsync(1000);
    await committed;
    expect(ticks).toHaveBeenCalled();
    stalled.resolve();
    await runtime.stop();
    vi.useRealTimers();
  });

  it("classifies job queue failures", () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      const [event, onError] = mocks.boss.on.mock.calls[0];
      expect(event).toBe("error");
      (onError as (error: unknown) => void)({
        message: "Network connection lost fixture-message",
        stack: "fixture-stack",
        remote: true,
      });
      expect(log.mock.calls).toEqual([[expect.any(String)]]);
      expect(JSON.parse(log.mock.calls[0][0])).toEqual({
        event: "coordinator.node_failure",
        context: "job_queue",
        kind: "unavailable",
        overloaded: false,
        retryable: false,
        remote: true,
      });
    } finally {
      runtime.beginShutdown();
      log.mockRestore();
    }
  });

  it("contains WebSocket handler failures and logs only their classification", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const failure = Object.assign(new Error("fixture-message"), {
      name: "fixture-name",
      stack: "fixture-stack",
      overloaded: true,
      retryable: true,
    });
    function fail(): never {
      throw failure;
    }
    const socket = Object.assign(new EventEmitter(), {
      close: vi.fn<(code?: number, reason?: string) => void>(fail),
      terminate: vi.fn<() => void>(),
    });
    const log = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      runtime.acceptWebSocket(socket as unknown as WebSocket, {}, [], {
        message: fail,
        close: fail,
        error: fail,
      });
      socket.emit("message", Buffer.from("fixture-frame"), false);
      await vi.waitFor(() => expect(socket.terminate).toHaveBeenCalledOnce());
      expect(socket.close).toHaveBeenCalledWith(1011, "coordinator handler failed");
      socket.emit("error", failure);
      socket.emit("close", 1011, "fixture-reason");
      await vi.waitFor(() => expect(log).toHaveBeenCalledTimes(4));
      const contexts = log.mock.calls.map((args) => {
        expect(args).toEqual([expect.any(String)]);
        const { context, ...metadata } = JSON.parse(args[0]);
        expect(metadata).toEqual({
          event: "coordinator.node_failure",
          kind: "overloaded",
          overloaded: true,
          retryable: true,
          remote: false,
        });
        return context;
      });
      expect(contexts.toSorted()).toEqual([
        "websocket_close",
        "websocket_close_handler",
        "websocket_error_handler",
        "websocket_message",
      ]);
    } finally {
      runtime.beginShutdown();
      log.mockRestore();
    }
  });

  it("accepts ephemeral sockets through the Node websocket runtime", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const socket = Object.assign(new EventEmitter(), {
      close: vi.fn<(code?: number, reason?: string) => void>(),
      terminate: vi.fn<() => void>(),
    });
    const message = vi.fn<() => Promise<void>>(async () => {});

    runtime.acceptEphemeralWebSocket(socket as unknown as WebSocket, {
      message,
      close: vi.fn<(code: number, reason: string) => void>(),
      error: vi.fn<() => void>(),
    });
    socket.emit("message", Buffer.from("terminal"), false);

    await vi.waitFor(() => {
      expect(message).toHaveBeenCalledWith("terminal");
    });
    expect((socket as unknown as { accept?: unknown }).accept).toBeUndefined();
  });

  it("delegates workspace terminal acceptance to the coordinator runtime", async () => {
    const source = await readFile(new URL("../src/fleet.ts", import.meta.url), "utf8");
    const start = source.indexOf("private async workspaceTerminal");
    const end = source.indexOf("private async connectWorkspaceTerminal", start);
    const terminalRoute = source.slice(start, end);

    expect(terminalRoute).toContain(
      "createWebSocketUpgrade({\n        maxPayload: workspaceTerminalMaxBufferedBytes",
    );
    expect(terminalRoute).toContain("return await this.state.runExclusive");
    expect(terminalRoute.indexOf("trackWorkspaceTerminal")).toBeLessThan(
      terminalRoute.indexOf("connectWorkspaceTerminal"),
    );
    expect(terminalRoute).not.toContain("socket.accept()");
  });

  it("defaults terminal bootstrap fields for persisted workspaces", async () => {
    const source = await readFile(new URL("../src/fleet.ts", import.meta.url), "utf8");
    const start = source.indexOf("function workspaceTerminalBootstrapCommand");
    const end = source.indexOf("function shellQuote", start);
    const bootstrap = source.slice(start, end);

    expect(bootstrap).toContain('workspace.branch?.trim() || "main"');
    expect(bootstrap).toContain('workspace.command?.trim() || "exec bash -l"');
    expect(bootstrap).not.toContain("checkout -B");
    expect(bootstrap).not.toContain("fetch --depth=1");
    expect(bootstrap).toContain("Workspace command exited with status %s");
    expect(bootstrap).toContain("exec bash -l");
  });

  it("bounds terminal input by bytes and queued frame count", async () => {
    const source = await readFile(new URL("../src/fleet.ts", import.meta.url), "utf8");
    const start = source.indexOf("private async connectWorkspaceTerminal");
    const end = source.indexOf("private trackWorkspaceTerminal", start);
    const terminal = source.slice(start, end);
    const ssh = await readFile(new URL("../src/workspace-ssh.ts", import.meta.url), "utf8");

    expect(terminal).toContain("workspaceTerminalMaxBufferedFrames");
    expect(source).toContain("workspaceTerminalTransportMemoryBudgetBytes");
    expect(source).toContain("this.state.ephemeralWebSocketMaxPayloadBytes");
    expect(terminal).toContain("pending.length + queuedInputFrames");
    expect(terminal).toContain("queuedInputFrames -= 1");
    expect(terminal).toContain("if (length === 0) return");
    expect(ssh).toContain("observedHostKey = fingerprint");
    expect(ssh).toContain("return expectedHostKey === fingerprint");
    expect(ssh).toContain('cipher: ["aes128-ctr", "aes192-ctr", "aes256-ctr"]');
    expect(ssh).toContain('"hmac-sha2-256-etm@openssh.com"');
    expect(ssh).toContain('"hmac-sha2-512"');
    expect(ssh).toContain("workspaceTerminalSSHReadyTimeoutMs");
    expect(ssh).toContain("for (const port of ports)");
    expect(ssh).toContain("await new Promise<void>((resolve) => setTimeout(resolve, 2_000))");
    expect(terminal).not.toContain("!workspace.sshHostKeySha256");
  });

  it.each(["code-agent", "serve-relay"])(
    "lets %s replies bypass the lifecycle queue",
    async (kind) => {
      const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
      const socket = Object.assign(new EventEmitter(), {
        close: vi.fn<(code?: number, reason?: string) => void>(),
        terminate: vi.fn<() => void>(),
      });
      const operationRunner = vi.fn<OperationRunner>(
        async <T>(_callback: () => Promise<T>): Promise<T> => await new Promise<T>(() => {}),
      );
      const message = vi.fn<() => Promise<void>>(async () => {});
      runtime.setOperationRunner(operationRunner);

      runtime.acceptWebSocket(socket as unknown as WebSocket, { kind }, [], {
        message,
        close: vi.fn<(code: number, reason: string) => void>(),
        error: vi.fn<() => void>(),
      });
      socket.emit("message", Buffer.from("{}"), false);

      await vi.waitFor(() => {
        expect(message).toHaveBeenCalledOnce();
      });
      expect(operationRunner).not.toHaveBeenCalled();
    },
  );

  it("lets runtime-adapter replies bypass the lifecycle queue", async () => {
    const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
    const socket = Object.assign(new EventEmitter(), {
      close: vi.fn<(code?: number, reason?: string) => void>(),
      terminate: vi.fn<() => void>(),
    });
    const operationRunner = vi.fn<OperationRunner>(
      async <T>(_callback: () => Promise<T>): Promise<T> => await new Promise<T>(() => {}),
    );
    const message = vi.fn<() => Promise<void>>(async () => {});
    runtime.setOperationRunner(operationRunner);

    runtime.acceptWebSocket(socket as unknown as WebSocket, { kind: "runtime-adapter-agent" }, [], {
      message,
      close: vi.fn<(code: number, reason: string) => void>(),
      error: vi.fn<() => void>(),
    });
    socket.emit("message", Buffer.from("{}"), false);

    await vi.waitFor(() => {
      expect(message).toHaveBeenCalledOnce();
    });
    expect(operationRunner).not.toHaveBeenCalled();
  });

  it.each([
    { kind: "control", payload: "{}", isBinary: false },
    { kind: "control", payload: '{"type":"subscribe"}', isBinary: false },
    { kind: "control", payload: '{"type":"heartbeat"', isBinary: false },
    { kind: "control", payload: '{"type":"heartbeat"}', isBinary: true },
    { kind: "unknown", payload: '{"type":"heartbeat"}', isBinary: false },
  ])(
    "dispatches $kind messages ($payload, binary=$isBinary) with the proper lifecycle boundary",
    async ({ kind, payload, isBinary }) => {
      const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
      const socket = Object.assign(new EventEmitter(), {
        close: vi.fn<(code?: number, reason?: string) => void>(),
        terminate: vi.fn<() => void>(),
      });
      const mutex = new AsyncMutex();
      const operationRunner = vi.fn<OperationRunner>((callback) => mutex.run(callback));
      runtime.setOperationRunner(operationRunner);
      const lifecycleDone = deferred<void>();
      const lifecycle = runtime.runExclusive(async () => lifecycleDone.promise);
      const message = vi.fn<() => Promise<void>>(async () => {});

      runtime.acceptWebSocket(socket as unknown as WebSocket, { kind }, [], {
        message,
        close: vi.fn<(code: number, reason: string) => void>(),
        error: vi.fn<() => void>(),
      });
      socket.emit("message", Buffer.from(payload), isBinary);

      await new Promise<void>((resolve) => setImmediate(resolve));
      expect(message.mock.calls).toHaveLength(kind === "control" ? 1 : 0);
      lifecycleDone.resolve();
      await lifecycle;

      await vi.waitFor(() => {
        expect(message).toHaveBeenCalledWith(
          isBinary ? Uint8Array.from(Buffer.from(payload)).buffer : payload,
        );
      });
      expect(operationRunner).toHaveBeenCalledTimes(kind === "control" ? 1 : 2);
    },
  );

  it.each(["code-agent", "runtime-adapter-agent", "serve-relay"])(
    "keeps %s data-plane close callbacks behind earlier messages",
    async (kind) => {
      const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
      const socket = Object.assign(new EventEmitter(), {
        close: vi.fn<(code?: number, reason?: string) => void>(),
        terminate: vi.fn<() => void>(),
      });
      const order: string[] = [];
      const messageDone = deferred<void>();

      runtime.acceptWebSocket(socket as unknown as WebSocket, { kind }, [], {
        message: async () => {
          order.push("message");
          await messageDone.promise;
        },
        close: () => {
          order.push("close");
        },
        error: vi.fn<() => void>(),
      });
      socket.emit("message", Buffer.from('{"type":"heartbeat"}'), false);
      socket.emit("message", Buffer.from("{}"), false);
      socket.emit("close", 1000, Buffer.from("done"));

      await vi.waitFor(() => {
        expect(order).toEqual(["message"]);
      });
      messageDone.resolve();
      await vi.waitFor(() => {
        expect(order).toEqual(["message", "message", "close"]);
      });
    },
  );

  it.each(["code-agent", "runtime-adapter-agent", "control"])(
    "drains %s socket operations that own lifecycle transactions before stopping jobs and closing storage",
    async (kind) => {
      const runtime = new NodeCoordinatorRuntime("postgresql://example.invalid/test");
      const mutex = new AsyncMutex();
      runtime.setOperationRunner((callback) => mutex.run(callback));
      const messageDone = deferred<void>();
      const socket = new EventEmitter();
      const close = vi.fn<() => void>(() => {
        queueMicrotask(() => socket.emit("close", 1000, Buffer.from("shutdown")));
      });
      Object.assign(socket, {
        close,
        terminate: vi.fn<() => void>(),
        readyState: 1,
      });
      let heartbeatCompleted = false;
      const message = vi.fn<() => Promise<void>>(async () => {
        await runtime.runExclusive(async () => {
          await runtime.scheduleAlarm(Date.now() + 60_000);
        });
        heartbeatCompleted = true;
        await messageDone.promise;
      });

      runtime.acceptWebSocket(socket as unknown as WebSocket, { kind }, [], {
        message,
        close: vi.fn<(code: number, reason: string) => void>(),
        error: vi.fn<() => void>(),
      });
      socket.emit("message", Buffer.from('{"type":"heartbeat"}'), false);
      await vi.waitFor(() => expect(heartbeatCompleted).toBe(true));
      const followingLifecycle = vi.fn<() => Promise<void>>(async () => {});
      await runtime.runExclusive(followingLifecycle);
      await mutex.drain();
      expect(followingLifecycle).toHaveBeenCalledOnce();

      runtime.beginShutdown();
      expect(close).toHaveBeenCalledOnce();
      const maintenanceDone = deferred<void>();
      runtime.ownMaintenance(maintenanceDone.promise);
      const stopped = runtime.stop();
      await new Promise<void>((resolve) => setImmediate(resolve));
      expect(mocks.boss.stop).not.toHaveBeenCalled();
      expect(mocks.storage.close).not.toHaveBeenCalled();
      messageDone.resolve();
      await new Promise<void>((resolve) => setImmediate(resolve));
      expect(mocks.boss.stop).not.toHaveBeenCalled();
      expect(mocks.storage.close).not.toHaveBeenCalled();
      maintenanceDone.resolve();
      await stopped;
      await mutex.drain();

      expect(mocks.boss.send).toHaveBeenCalledWith(
        "coordinator-alarm",
        null,
        expect.objectContaining({ singletonKey: "fleet" }),
      );
      expect(mocks.boss.send.mock.invocationCallOrder.at(-1)).toBeLessThan(
        mocks.boss.stop.mock.invocationCallOrder.at(-1) ?? 0,
      );
      expect(mocks.storage.close).toHaveBeenCalledOnce();
    },
  );
});

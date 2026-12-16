import { describe, expect, it, vi } from "vitest";

import { adminGrantVersion } from "../src/auth";
import { coordinatorDiagnosticText, coordinatorErrorMessage } from "../src/coordinator-diagnostics";
import { prepareCoordinatorRequest, routeCoordinatorRequest } from "../src/coordinator-entry";
import type { Env } from "../src/types";

const token = "ab".repeat(32);
const ticketPath = "/v1/adapters/example-adapter/ticket";
const env = {
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: token,
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "example-adapter",
  CRABBOX_RUNTIME_ADAPTER_OWNER: "alice@example.com",
  CRABBOX_RUNTIME_ADAPTER_ORG: "example-org",
  CRABBOX_RUNTIME_ADAPTER_TOKEN: "workspace-service-token",
  CRABBOX_ADMIN_TOKEN: "admin-token",
  CRABBOX_SHARED_TOKEN: "shared-token",
  CRABBOX_SHARED_OWNER: "operator@example.com",
  CRABBOX_DEFAULT_ORG: "other-org",
  CRABBOX_TRUSTED_USER_HEADER: "x-authenticated-user",
  CRABBOX_TRUSTED_PROXY_SECRET: "proxy-secret",
  CRABBOX_TRUSTED_USER_ORG: "proxy-org",
} as Env;

function request(path = ticketPath, method = "POST", bearer = token): Request {
  return new Request(`https://example.test${path}`, {
    method,
    headers: {
      authorization: `Bearer ${bearer}`,
      "content-type": "application/json",
    },
    ...(method === "POST" ? { body: "{}" } : {}),
  });
}

describe("adapter connector credential", () => {
  it("forwards only authoritative non-admin identity, with the original ticket body", async () => {
    const incoming = request();
    for (const name of [
      "cookie",
      "cf-access-authenticated-user-email",
      "cf-access-jwt-assertion",
      "x-authenticated-user",
      "x-crabbox-internal",
      "x-crabbox-auth",
      "x-crabbox-admin",
      "x-crabbox-owner",
      "x-crabbox-org",
      "x-crabbox-github-login",
      "x-crabbox-token-expires-at",
      "x-crabbox-admin-grant-version",
      "x-crabbox-github-token-id",
      "x-crabbox-github-sealed-credential",
      "x-crabbox-github-credential-token",
      "x-crabbox-portal-session",
      "x-crabbox-proxy-secret",
      "x-crabbox-adapter-lifecycle-id",
      "x-crabbox-adapter-connector-id",
    ]) {
      incoming.headers.set(name, "caller-assertion");
    }
    const fleetFetch = vi.fn<(request: Request) => Promise<Response>>(
      async (forwarded: Request) => {
        expect(forwarded.url).toBe(incoming.url);
        expect(forwarded.method).toBe("POST");
        expect(await forwarded.text()).toBe("{}");
        expect(Object.fromEntries(forwarded.headers)).toEqual({
          "content-type": "application/json",
          "x-crabbox-auth": "bearer",
          "x-crabbox-admin": "false",
          "x-crabbox-owner": "alice@example.com",
          "x-crabbox-org": "example-org",
          "x-crabbox-admin-grant-version": await adminGrantVersion(env),
          "x-crabbox-adapter-connector-id": "example-adapter",
        });
        return Response.json({ ticket: "synthetic-one-use-ticket" });
      },
    );
    const result = await routeCoordinatorRequest(incoming, env, fleetFetch, { trustedProxy: true });
    expect(result.status).toBe(200);
    expect(fleetFetch).toHaveBeenCalledOnce();
  });

  it.each([
    ["GET", ticketPath],
    ["DELETE", ticketPath],
    ["OPTIONS", ticketPath],
    ["POST", `${ticketPath}?next=other`],
    ["POST", `${ticketPath}?`],
    ["POST", `${ticketPath}#fragment`],
    ["POST", `${ticketPath}/`],
    ["POST", "/v1//adapters/example-adapter/ticket"],
    ["POST", "/v1/adapters/%65xample-adapter/ticket"],
    ["POST", "/v1/adapters/other-adapter/ticket"],
    ["GET", "/v1/adapters/example-adapter"],
    ["GET", "/v1/adapters/example-adapter/agent"],
    ["POST", "/v1/adapters/example-adapter/proxy/v1/workspaces"],
    ["POST", "/v1/workspaces"],
    ["GET", "/v1/leases"],
    ["GET", "/v1/admin/status"],
    ["GET", "/v1/health"],
    ["GET", "/v1/ready"],
    ["GET", "/"],
    ["GET", "/portal/login"],
    ["GET", "/portal/assets/app.js"],
    ["GET", "/v1/auth/github/callback"],
    ["POST", "/v1/pairing/exchange"],
    ["GET", "/v1/internal/status"],
    ["POST", "/portal/leases/example/vnc/bootstrap"],
  ])("denies %s %s without any Fleet call or auth fallback", async (method, path) => {
    const incoming = request(path, method);
    incoming.headers.set("x-authenticated-user", "proxy@example.com");
    incoming.headers.set("x-crabbox-proxy-secret", "proxy-secret");
    const fleetFetch = vi.fn<(request: Request) => Promise<Response>>();
    const result = await routeCoordinatorRequest(incoming, env, fleetFetch, { trustedProxy: true });
    expect(result.status).toBe(403);
    expect(await result.json()).toEqual({ error: "adapter_connector_scope_forbidden" });
    expect(fleetFetch).not.toHaveBeenCalled();
  });

  it.each([
    ticketPath,
    "/v1/adapters/example-adapter/agent",
    "/v1/leases/example/webvnc/agent",
    "/v1/leases/example/code/agent",
    "/v1/leases/example/egress/client",
    "/v1/native-vnc/handoff",
    "/v1/workspaces/example/terminal",
  ])("denies upgrades on %s", async (path) => {
    const incoming = request(path, path === ticketPath ? "POST" : "GET");
    incoming.headers.set("upgrade", "websocket");
    const prepared = await prepareCoordinatorRequest(incoming, env);
    expect(prepared).toMatchObject({ authenticated: false, response: { status: 403 } });
  });

  it.each([
    `Bearer ${token} ignored`,
    `Bearer  ${token}`,
    `Bearer\t${token}`,
    `Bearer ${token}, Bearer admin-token`,
    `Bearer admin-token, Bearer ${token}`,
  ])("denies the entire malformed Authorization field: %s", async (authorization) => {
    const incoming = request();
    incoming.headers.set("authorization", authorization);
    incoming.headers.set("x-authenticated-user", "proxy@example.com");
    incoming.headers.set("x-crabbox-proxy-secret", "proxy-secret");
    const fleetFetch = vi.fn<(request: Request) => Promise<Response>>();
    const result = await routeCoordinatorRequest(incoming, env, fleetFetch, { trustedProxy: true });
    expect(result.status).toBe(403);
    expect(fleetFetch).not.toHaveBeenCalled();
  });

  it.each([
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "" },
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "Example-Adapter" },
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "example-adapter/other" },
    { CRABBOX_RUNTIME_ADAPTER_OWNER: "" },
    { CRABBOX_RUNTIME_ADAPTER_OWNER: " owner " },
    { CRABBOX_RUNTIME_ADAPTER_OWNER: "owner\n" },
    { CRABBOX_RUNTIME_ADAPTER_OWNER: "x".repeat(255) },
    { CRABBOX_RUNTIME_ADAPTER_ORG: "" },
    { CRABBOX_RUNTIME_ADAPTER_ORG: " org " },
    { CRABBOX_RUNTIME_ADAPTER_ORG: "org\n" },
    { CRABBOX_ADMIN_TOKEN: token },
    { CRABBOX_SHARED_TOKEN: token },
    { CRABBOX_RUNTIME_ADAPTER_TOKEN: token },
    { CRABBOX_RUNTIME_ADAPTER_TOKEN: ` ${token} ` },
    { CRABBOX_SESSION_SECRET: token },
    { CRABBOX_TRUSTED_PROXY_SECRET: token },
    { CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: token },
  ])("fails closed for incomplete or colliding configuration: %j", async (override) => {
    const prepared = await prepareCoordinatorRequest(request(), { ...env, ...override });
    expect(prepared).toMatchObject({ authenticated: false, response: { status: 403 } });
    // A misconfigured connector does not disable unrelated ordinary credentials.
    const ordinary = await prepareCoordinatorRequest(
      request("/v1/leases", "GET", "unrelated-admin"),
      { ...env, ...override, CRABBOX_ADMIN_TOKEN: "unrelated-admin" },
    );
    expect(ordinary).toMatchObject({ authenticated: true });
  });

  it.each([
    "short",
    "A".repeat(64),
    "a".repeat(63),
    "a".repeat(65),
    ` ${token} `,
    "cbxh_bad",
    "bad,token",
  ])("reserves a malformed configured credential without forwarding it: %s", async (configured) => {
    const prepared = await prepareCoordinatorRequest(
      request(ticketPath, "POST", configured.trim()),
      {
        ...env,
        CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: configured,
        CRABBOX_ADMIN_TOKEN: configured.trim(),
      },
    );
    expect(prepared).toMatchObject({ authenticated: false, response: { status: 403 } });
  });

  it.each(["Bearer bad,token ignored", "Bearer admin-token, Bearer bad,token ignored"])(
    "reserves a malformed colliding credential before splitting fields: %s",
    async (authorization) => {
      const incoming = request();
      incoming.headers.set("authorization", authorization);
      incoming.headers.set("x-authenticated-user", "proxy@example.com");
      incoming.headers.set("x-crabbox-proxy-secret", "proxy-secret");
      const fleetFetch = vi.fn<(request: Request) => Promise<Response>>();
      const result = await routeCoordinatorRequest(
        incoming,
        {
          ...env,
          CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: "bad,token",
          CRABBOX_ADMIN_TOKEN: "bad,token",
        },
        fleetFetch,
        { trustedProxy: true },
      );
      expect(result.status).toBe(403);
      expect(fleetFetch).not.toHaveBeenCalled();
    },
  );

  it.each([false, true])(
    "keeps both scoped credentials denied after adapter disable (overlap: %s)",
    async (overlap) => {
      const lifecycleToken = "cd".repeat(32);
      const disabled = {
        ...env,
        CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: undefined,
        CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: lifecycleToken,
        ...(overlap ? { CRABBOX_ADMIN_TOKEN: token, CRABBOX_SHARED_TOKEN: lifecycleToken } : {}),
      };
      const fleetFetch = vi.fn<(request: Request) => Promise<Response>>();
      const requests = [
        request(ticketPath, "POST", token),
        request("/v1/leases/cbx_abcdef123456/registration", "PUT", lifecycleToken),
        request("/v1/whoami", "GET", token),
        request("/v1/whoami", "GET", lifecycleToken),
      ];
      const replies = await Promise.all(
        requests.map((incoming) => routeCoordinatorRequest(incoming, disabled, fleetFetch)),
      );
      expect(replies.map((reply) => reply.status)).toEqual([403, 403, 403, 403]);
      expect(fleetFetch).not.toHaveBeenCalled();
    },
  );

  it("leaves absent, wrong, ordinary, and one-use ticket credentials on their existing paths", async () => {
    const wrong = await prepareCoordinatorRequest(request(ticketPath, "POST", "wrong"), env);
    expect(wrong).toMatchObject({ authenticated: false, response: { status: 401 } });
    const absent = request();
    absent.headers.delete("authorization");
    expect(await prepareCoordinatorRequest(absent, env)).toMatchObject({
      authenticated: false,
      response: { status: 401 },
    });
    const disabled = { ...env };
    delete (disabled as Partial<Env>).CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN;
    expect(await prepareCoordinatorRequest(request(), disabled)).toMatchObject({
      authenticated: false,
      response: { status: 401 },
    });
    await Promise.all(
      ["admin-token", "shared-token"].map(async (bearer) => {
        const prepared = await prepareCoordinatorRequest(request(ticketPath, "POST", bearer), env);
        expect(prepared).toMatchObject({ authenticated: true });
      }),
    );
    const workspace = await prepareCoordinatorRequest(
      request("/v1/workspaces", "POST", "workspace-service-token"),
      env,
    );
    expect(workspace).toMatchObject({ authenticated: true });
    const agent = request("/v1/adapters/example-adapter/agent", "GET", "adapter_ticket");
    agent.headers.set("upgrade", "websocket");
    const prepared = await prepareCoordinatorRequest(agent, env);
    if (!("request" in prepared)) throw new Error("one-use ticket was rejected");
    expect(prepared.request.headers.get("authorization")).toBe("Bearer adapter_ticket");
    expect(prepared.authenticated).toBe(false);
  });

  it("redacts the connector secret from coordinator diagnostics", () => {
    expect(coordinatorDiagnosticText(env, `failed ${token}`)).not.toContain(token);
    expect(coordinatorErrorMessage(env, new Error(`failed ${token}`))).not.toContain(token);
  });
});

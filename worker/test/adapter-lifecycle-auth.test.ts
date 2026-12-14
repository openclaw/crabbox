import { describe, expect, it, vi } from "vitest";

import {
  authenticateRequest,
  issuePortalToken,
  issueUserToken,
  requestWithAuthContext,
  requestWithoutTrustedHeaders,
  userTokenSigningConfigurationError,
  type AuthRequestContext,
} from "../src/auth";
import { portalSessionCookieName } from "../src/cookies";
import { coordinatorDiagnosticText, coordinatorErrorMessage } from "../src/coordinator-diagnostics";
import { prepareCoordinatorRequest, routeCoordinatorRequest } from "../src/coordinator-entry";
import worker from "../src/index";
import type { Env } from "../src/types";

const token = "cd".repeat(32);
const env = {
  CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: token,
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN: "ab".repeat(32),
  CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "example-adapter",
  CRABBOX_RUNTIME_ADAPTER_OWNER: "alice@example.com",
  CRABBOX_RUNTIME_ADAPTER_ORG: "example-org",
  CRABBOX_ADMIN_TOKEN: "admin-token",
  CRABBOX_SHARED_TOKEN: "shared-token",
  CRABBOX_SHARED_OWNER: "operator@example.com",
  CRABBOX_TRUSTED_USER_HEADER: "x-authenticated-user",
  CRABBOX_TRUSTED_PROXY_SECRET: "proxy-secret",
} as Env;
const registration = "/v1/leases/example-lease/registration";
const release = "/v1/leases/example-lease/release";
const scopeHeader = "x-crabbox-adapter-lifecycle-id";

function request(path = registration, method = "PUT", bearer = token) {
  return new Request(`https://example.test${path}`, {
    method,
    headers: {
      authorization: `Bearer ${bearer}`,
      "content-type": "application/json",
      [scopeHeader]: "forged-adapter",
      "x-crabbox-owner": "forged@example.com",
      "x-crabbox-admin": "true",
      "x-crabbox-org": "forged-org",
      "x-crabbox-proxy-secret": "proxy-secret",
      "x-authenticated-user": "forged@example.com",
      cookie: "forged-cookie",
    },
    ...(["POST", "PUT"].includes(method) ? { body: "{}" } : {}),
  });
}

describe("adapter lifecycle credential boundary", () => {
  it.each([
    ["CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN", "CRABBOX_ADMIN_TOKEN"],
    ["CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN", "CRABBOX_SHARED_TOKEN"],
    ["CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN", "CRABBOX_ADMIN_TOKEN"],
    ["CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN", "CRABBOX_SHARED_TOKEN"],
  ] as const)(
    "reserves cookie-derived %s before ordinary %s authorization",
    async (key, ordinaryKey) => {
      const scopedToken = env[key]!;
      const configured = { ...env, [ordinaryKey]: scopedToken };
      const incoming = new Request("https://example.test/portal", {
        headers: {
          cookie: `${portalSessionCookieName}=${scopedToken}`,
          "x-authenticated-user": "forged@example.com",
          "x-crabbox-proxy-secret": "proxy-secret",
        },
      });
      const fleet = vi.fn<(request: Request) => Promise<Response>>();
      const response = await routeCoordinatorRequest(incoming, configured, fleet, {
        trustedProxy: true,
      });
      expect(response.status).toBe(302);
      expect(fleet).not.toHaveBeenCalled();
      const workerEnv = {
        ...configured,
        FLEET: { idFromName: () => "default", get: () => ({ fetch: fleet }) },
      } as unknown as Env;
      expect((await worker.fetch(incoming, workerEnv)).status).toBe(302);
      expect(fleet).not.toHaveBeenCalled();
    },
  );

  it("preserves a legitimate signed portal session on the shared entry", async () => {
    const configured = { ...env, CRABBOX_SESSION_SECRET: "independent-session-secret" };
    const identity = {
      owner: "github:12345",
      ownerSource: "github-verified-email" as const,
      org: "example-org",
      login: "example-user",
      githubAccessToken: "synthetic-github-token",
    };
    const session = await issuePortalToken(configured, identity);
    const fleet = vi.fn<(request: Request) => Promise<Response>>(async (forwarded) => {
      expect(forwarded.headers.get("x-crabbox-owner")).toBe(identity.owner);
      expect(forwarded.headers.get("x-crabbox-admin")).toBe("false");
      expect(forwarded.headers.has(scopeHeader)).toBe(false);
      return Response.json({ ok: true });
    });
    const response = await routeCoordinatorRequest(
      new Request("https://example.test/portal", {
        headers: { cookie: `${portalSessionCookieName}=${session}` },
      }),
      configured,
      fleet,
      { githubMembership: async () => {} },
    );
    expect(response.status).toBe(200);
    expect(fleet).toHaveBeenCalledOnce();
  });

  it.each([
    [registration, "PUT"],
    [release, "POST"],
  ])("forwards %s through a new internal route", async (path, method) => {
    const incoming = request(path, method);
    const prepared = await prepareCoordinatorRequest(incoming, env);
    if (!("request" in prepared)) throw new Error("expected scoped request");
    expect(prepared.authenticated).toBe(true);
    expect(prepared.request.url).toBe(
      `https://example.test${path.replace("/v1/leases/", "/v1/internal/adapter-lifecycle/leases/")}`,
    );
    expect(await prepared.request.text()).toBe("{}");
    expect(prepared.request.headers.get(scopeHeader)).toBe("example-adapter");
    expect(prepared.request.headers.get("x-crabbox-owner")).toBe("alice@example.com");
    expect(prepared.request.headers.get("x-crabbox-org")).toBe("example-org");
    expect(prepared.request.headers.get("x-crabbox-admin")).toBe("false");
    for (const header of [
      "authorization",
      "cookie",
      "x-authenticated-user",
      "x-crabbox-proxy-secret",
    ]) {
      expect(prepared.request.headers.has(header)).toBe(false);
    }
  });

  it.each([
    ["GET", registration],
    ["POST", registration],
    ["PUT", release],
    ["PUT", `${registration}?`],
    ["PUT", `${registration}?x=1`],
    ["PUT", `${registration}#x`],
    ["PUT", `${registration}/`],
    ["PUT", "/v1//leases/example-lease/registration"],
    ["PUT", "/v1/leases/%65xample-lease/registration"],
    ["POST", "/v1/leases/example-lease/heartbeat"],
    ["POST", "/v1/leases/example-lease/extend"],
    ["POST", "/v1/adapters/example-adapter/ticket"],
    ["GET", "/v1/adapters/example-adapter/agent"],
    ["POST", "/v1/workspaces"],
    ["GET", "/v1/leases"],
    ["GET", "/v1/health"],
    ["GET", "/v1/ready"],
    ["GET", "/"],
    ["GET", "/portal/assets/app.js"],
    ["GET", "/portal/login"],
    ["GET", "/v1/auth/github/callback"],
    ["POST", "/v1/pairing/exchange"],
    ["PUT", "/v1/internal/adapter-lifecycle/leases/example-lease/registration"],
  ])("denies %s %s before shortcuts or ordinary auth", async (method, path) => {
    const fleet = vi.fn<(request: Request) => Promise<Response>>();
    const response = await routeCoordinatorRequest(request(path, method), env, fleet, {
      trustedProxy: true,
    });
    expect(response.status).toBe(403);
    expect(await response.json()).toEqual({ error: "adapter_lifecycle_scope_forbidden" });
    expect(fleet).not.toHaveBeenCalled();
  });

  it.each([registration, release, "/v1/adapters/example-adapter/agent", "/v1/native-vnc/handoff"])(
    "rejects upgrades on %s",
    async (path) => {
      const incoming = request(path, path === registration ? "PUT" : "POST");
      incoming.headers.set("upgrade", "websocket");
      expect(await prepareCoordinatorRequest(incoming, env)).toMatchObject({
        response: { status: 403 },
      });
    },
  );

  it.each([
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "" },
    { CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: "Example" },
    { CRABBOX_RUNTIME_ADAPTER_OWNER: "" },
    { CRABBOX_RUNTIME_ADAPTER_OWNER: " owner " },
    { CRABBOX_RUNTIME_ADAPTER_ORG: "" },
    { CRABBOX_RUNTIME_ADAPTER_ORG: " org " },
    ...[
      "CRABBOX_ADMIN_TOKEN",
      "CRABBOX_SHARED_TOKEN",
      "CRABBOX_RUNTIME_ADAPTER_TOKEN",
      "CRABBOX_SESSION_SECRET",
      "CRABBOX_TRUSTED_PROXY_SECRET",
      "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
    ].map((name) => ({ [name]: token })),
  ])("fails closed for invalid configuration %j", async (override) => {
    const configured = { ...env, ...override };
    expect(await prepareCoordinatorRequest(request(), configured)).toMatchObject({
      response: { status: 403 },
    });
    expect(
      await prepareCoordinatorRequest(request("/v1/leases", "GET", "other-admin"), {
        ...configured,
        CRABBOX_ADMIN_TOKEN: "other-admin",
      }),
    ).toMatchObject({ authenticated: true });
  });

  it.each(["short", "A".repeat(64), ` ${token} `, "bad,token"])(
    "reserves malformed token %s despite broader collisions",
    async (configured) => {
      const incoming = request(registration, "PUT", configured.trim());
      expect(
        await prepareCoordinatorRequest(incoming, {
          ...env,
          CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: configured,
          CRABBOX_ADMIN_TOKEN: configured.trim(),
        }),
      ).toMatchObject({ response: { status: 403 } });
    },
  );

  it.each([
    `Bearer ${token} ignored`,
    `Bearer  ${token}`,
    `Bearer admin-token, Bearer ${token}`,
    `Bearer ${token}, Bearer admin-token`,
    "Bearer bad,token ignored",
    "Bearer admin-token, Bearer bad,token ignored",
  ])("reserves malformed/duplicate authorization %s", async (authorization) => {
    const incoming = request();
    incoming.headers.set("authorization", authorization);
    const configured = authorization.includes("bad,token")
      ? {
          ...env,
          CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: "bad,token",
          CRABBOX_ADMIN_TOKEN: "bad,token",
        }
      : env;
    expect(
      await prepareCoordinatorRequest(incoming, configured, { trustedProxy: true }),
    ).toMatchObject({ response: { status: 403 } });
  });

  it("discards client scope on ordinary and passthrough authentication", async () => {
    const ordinary = await prepareCoordinatorRequest(
      request(registration, "PUT", "admin-token"),
      env,
    );
    if (!("request" in ordinary)) throw new Error("expected ordinary request");
    expect(ordinary.request.url).toBe(`https://example.test${registration}`);
    expect(ordinary.request.headers.has(scopeHeader)).toBe(false);
    expect(requestWithoutTrustedHeaders(request()).headers.has(scopeHeader)).toBe(false);
    expect(
      requestWithAuthContext(request(), {
        authorized: true,
        admin: false,
        auth: "bearer",
        owner: "alice@example.com",
        org: "example-org",
      }).headers.has(scopeHeader),
    ).toBe(false);
  });

  it.each([
    [registration, "PUT", token, 404, "old backend route is missing"],
    [release, "POST", token, 409, '{"error":"runtime_adapter_delete_completion_mismatch"}'],
    [release, "POST", "admin-token", 404, "old backend route is missing"],
  ])(
    "interprets an old Fleet miss for %s (%s) within the admitted scope",
    async (path, method, bearer, status, body) => {
      const fleet = vi.fn<(request: Request) => Promise<Response>>(async (forwarded) => {
        const forwardedPath =
          bearer === token
            ? path.replace("/v1/leases/", "/v1/internal/adapter-lifecycle/leases/")
            : path;
        expect(new URL(forwarded.url).pathname).toBe(forwardedPath);
        expect(forwarded.headers.get("authorization")).toBe(
          bearer === token ? null : `Bearer ${bearer}`,
        );
        return new Response("old backend route is missing", { status: 404 });
      });
      const configured = {
        ...env,
        FLEET: { idFromName: () => "default", get: () => ({ fetch: fleet }) },
      } as unknown as Env;
      const response = await worker.fetch(request(path, method, bearer), configured);
      expect(response.status).toBe(status);
      expect(await response.text()).toBe(body);
      expect(fleet).toHaveBeenCalledOnce();
    },
  );

  it("redacts lifecycle credentials and leaves unconfigured ordinary auth unchanged", async () => {
    expect(coordinatorDiagnosticText(env, `failure ${token}`)).not.toContain(token);
    expect(coordinatorErrorMessage(env, new Error(token))).not.toContain(token);
    expect(
      await prepareCoordinatorRequest(request(registration, "PUT", "admin-token"), {
        ...env,
        CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN: undefined,
      }),
    ).toMatchObject({ authenticated: true });
  });

  it.each([
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
    "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN",
  ] as const)("prevents %s reuse through the no-Bearer proxy channel", async (key) => {
    const incoming = request("/v1/leases", "GET");
    incoming.headers.delete("authorization");
    incoming.headers.set("x-crabbox-proxy-secret", token);
    const configured = {
      ...env,
      [key]: token,
      CRABBOX_TRUSTED_PROXY_SECRET: token,
      CRABBOX_TRUSTED_USER_ORG: "example-org",
    };
    expect(await authenticateRequest(incoming, configured, { trustedProxy: true })).toBeUndefined();
    incoming.headers.set("x-crabbox-proxy-secret", "distinct-proxy");
    expect(
      await authenticateRequest(
        incoming,
        { ...configured, CRABBOX_TRUSTED_PROXY_SECRET: "distinct-proxy" },
        { trustedProxy: true },
      ),
    ).toMatchObject({ auth: "proxy" });
  });

  it.each([
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
    "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN",
  ] as const)("prevents %s reuse as signed user and portal authority", async (key) => {
    const signing = { CRABBOX_SHARED_TOKEN: "shared-token", CRABBOX_SESSION_SECRET: token };
    const identity = {
      owner: "github:12345",
      ownerSource: "github-verified-email" as const,
      org: "example-org",
      login: "example-user",
      githubAccessToken: "synthetic-github-token",
    };
    const userToken = await issueUserToken(signing, identity);
    const portalToken = await issuePortalToken(signing, identity);
    const githubMembership = vi.fn<NonNullable<AuthRequestContext["githubMembership"]>>(
      async () => {},
    );
    const configured = { ...signing, [key]: token };
    expect(userTokenSigningConfigurationError(configured)).toContain("scoped adapter");
    await expect(issueUserToken(configured, identity)).rejects.toThrow("scoped adapter");
    const userRequest = new Request("https://example.test/v1/leases", {
      headers: { authorization: `Bearer ${userToken}` },
    });
    expect(
      await authenticateRequest(userRequest, configured, { githubMembership }),
    ).toBeUndefined();
    expect(
      await authenticateRequest(
        new Request("https://example.test/portal"),
        configured,
        { githubMembership },
        portalToken,
      ),
    ).toBeUndefined();
    expect(githubMembership).not.toHaveBeenCalled();
    const distinct = { ...signing, [key]: "ef".repeat(32) };
    expect(await authenticateRequest(userRequest, distinct, { githubMembership })).toMatchObject({
      owner: identity.owner,
    });
    expect(
      await authenticateRequest(
        new Request("https://example.test/portal"),
        distinct,
        { githubMembership },
        portalToken,
      ),
    ).toMatchObject({ owner: identity.owner });
  });
});

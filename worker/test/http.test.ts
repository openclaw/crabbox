import { once } from "node:events";
import { createServer } from "node:http";

import { describe, expect, it, vi } from "vitest";

import coordinator from "../src";
import {
  adminGrantVersion,
  authenticateRequest,
  githubUserGrantIsCurrent,
  issuePortalToken,
  issueUserToken,
  requestWithAuthContext,
  requestGitHubCredential,
} from "../src/auth";
import { codeOriginForLease } from "../src/code-origin";
import { prepareCoordinatorRequest } from "../src/coordinator-entry";
import { base64URL } from "../src/encoding";
import { GitHubAuthorizationError } from "../src/github-membership";
import { errorMessage, json, redactDiagnosticSecrets, requestOwner } from "../src/http";
import { MISSING_ORG_KEY, requestOrg, requestOrgLabel } from "../src/org-identity";
import type { Env } from "../src/types";
import { gcpBillingBody, gcpBillingError, gcpBillingMessage } from "./fixtures/gcp-billing-error";

function proxyIdentityRequest(secret?: string): Request {
  return new Request("https://example.test/v1/whoami", {
    headers: {
      "x-authenticated-user": "alice@example.com",
      ...(secret ? { "x-crabbox-proxy-secret": secret } : {}),
    },
  });
}

const allowGitHubMembership = {
  githubMembership: async (): Promise<void> => {},
};

describe("coordinator health", () => {
  it("probes only the requested deployment and returns only the default Fleet version", async () => {
    const version = { id: "worker", tag: "a".repeat(40) };
    const old = { id: "fleet", tag: "b".repeat(40) };
    const fetch = vi.fn<(request: Request) => Promise<Response>>(async () =>
      Response.json({
        ok: true,
        fleet: "default",
        version: { ...old, extra: "private" },
        extra: "private",
      }),
    );
    const idFromName = vi.fn<(name: string) => string>(() => "default");
    const env = {
      CF_VERSION_METADATA: version,
      FLEET: { idFromName, get: () => ({ fetch }) },
    } as unknown as Env;
    const health = async (query = "") =>
      (
        await coordinator.fetch(
          new Request("https://example.test/v1/health" + query, {
            headers: {
              authorization: "Bearer private",
              cookie: "private",
              "x-crabbox-owner": "private",
            },
          }),
          env,
        )
      ).json();
    const edge = { ok: true, service: "crabbox-coordinator", version };
    expect(await health()).toEqual(edge);
    expect(await health("?deployment=" + old.tag)).toEqual(edge);
    expect(fetch).not.toHaveBeenCalled();
    const query = "?deployment=" + version.tag;
    expect(await health(query)).toEqual({ ...edge, fleetVersion: old });
    expect(idFromName).toHaveBeenCalledWith("default");
    const probe = fetch.mock.calls[0]![0];
    expect(probe.url).toBe("https://crabbox.internal/v1/health");
    expect([...probe.headers]).toEqual([]);
    for (const reply of [
      Response.json({ ok: true, fleet: "default" }),
      Response.json({ ok: true, fleet: "other", version }),
      new Response(null, { status: 503 }),
    ]) {
      fetch.mockResolvedValueOnce(reply);
      // oxlint-disable-next-line no-await-in-loop -- exercise one simulated Fleet response per poll.
      expect(await health(query)).toEqual({ ...edge, fleetVersion: null });
    }
  });

  it.each([undefined, { id: "version-id", tag: "commit-sha", timestamp: "2026-10-13T00:00:00Z" }])(
    "returns public, uncached health with available version metadata: %j",
    async (version) => {
      const prepared = await prepareCoordinatorRequest(
        new Request("https://example.test/v1/health"),
        { CF_VERSION_METADATA: version } as Env,
      );
      if (!("response" in prepared)) throw new Error("expected direct health response");
      expect(prepared.authenticated).toBe(false);
      expect(prepared.response.status).toBe(200);
      expect(prepared.response.headers.get("cache-control")).toBe("no-store");
      expect(await prepared.response.json()).toEqual({
        ok: true,
        service: "crabbox-coordinator",
        ...(version ? { version: { id: version.id, tag: version.tag } } : {}),
      });
    },
  );
});

describe("coordinator auth", () => {
  it("requires authentication for an exact admin lease read", async () => {
    const result = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/admin/leases/cbx_abcdef123456"),
      { CRABBOX_ADMIN_TOKEN: "fixture-admin" } as Env,
    );
    expect(result).toMatchObject({ authenticated: false, response: { status: 401 } });
  });

  it.each(["/v1/admin/leases", "/v1/pool", "/v1/usage?scope=all"])(
    "keeps %s bearer-only for signed-in portal admins",
    async (path) => {
      const env = {
        CRABBOX_SESSION_SECRET: "session-secret",
        CRABBOX_GITHUB_ADMIN_OWNERS: "github:12345",
      } as Env;
      const identity = {
        owner: "github:12345",
        ownerSource: "github-verified-email" as const,
        org: "example-org",
        login: "example-admin",
        githubAccessToken: "github-access-token",
      };
      const portalToken = await issuePortalToken(env, identity);
      const apiToken = await issueUserToken(env, identity);
      const cookie = `__Host-crabbox_session=${encodeURIComponent(portalToken)}`;
      const portal = await prepareCoordinatorRequest(
        new Request("https://example.test/portal", { headers: { cookie } }),
        env,
        allowGitHubMembership,
      );
      expect(portal.authenticated).toBe(true);
      if ("response" in portal) throw new Error("portal admin session was rejected");
      expect(portal.request.headers.get("x-crabbox-admin")).toBe("true");

      const url = `https://example.test${path}`;
      const browser = await prepareCoordinatorRequest(
        new Request(url, { headers: { cookie } }),
        env,
        allowGitHubMembership,
      );
      expect(browser).toMatchObject({ authenticated: false, response: { status: 401 } });
      if (!("response" in browser)) throw new Error("portal cookie authorized an API request");
      expect(await browser.response.json()).toEqual({ error: "unauthorized" });

      const api = await prepareCoordinatorRequest(
        new Request(url, { headers: { authorization: `Bearer ${apiToken}` } }),
        env,
        allowGitHubMembership,
      );
      expect(api.authenticated).toBe(true);
      if ("response" in api) throw new Error("admin API bearer was rejected");
      expect(api.request.headers.get("x-crabbox-admin")).toBe("true");
    },
  );

  it.each([
    ["github:12345", true],
    ["github:23456", true],
    ["github:34567", false],
  ])("applies the effective GitHub admin grant to %s", async (owner, admin) => {
    const env = {
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_GITHUB_ADMIN_OWNERS: "github:12345,github:23456",
    } as Env;
    const token = await issueUserToken(env, {
      owner,
      ownerSource: "github-verified-email",
      org: "example-org",
      login: "example-user",
      githubAccessToken: "github-access-token",
    });
    const request = new Request("https://example.test/v1/whoami", {
      headers: { authorization: `Bearer ${token}` },
    });
    const prepared = await prepareCoordinatorRequest(request, env, allowGitHubMembership);
    if ("response" in prepared) throw new Error("member's GitHub token was rejected");
    expect(prepared.request.headers.get("x-crabbox-admin")).toBe(String(admin));
    expect(prepared.request.headers.get("x-crabbox-admin-grant-version")).toBe(
      await adminGrantVersion(env),
    );

    const reducedEnv = { ...env, CRABBOX_GITHUB_ADMIN_OWNERS: "github:12345" };
    const removed = await prepareCoordinatorRequest(request, reducedEnv, allowGitHubMembership);
    if ("response" in removed) throw new Error("member's GitHub token was rejected after removal");
    expect(removed.request.headers.get("x-crabbox-admin")).toBe(String(owner === "github:12345"));
    expect(removed.request.headers.get("x-crabbox-admin-grant-version")).toBe(
      await adminGrantVersion(reducedEnv),
    );

    const denied = await prepareCoordinatorRequest(request, env, {
      githubMembership: async () => {
        throw new GitHubAuthorizationError("membership denied");
      },
    });
    expect(denied).toMatchObject({ authenticated: false, response: { status: 401 } });
  });

  it("changes the bridge generation when the GitHub admin owner list changes", async () => {
    const env = {
      CRABBOX_ADMIN_TOKEN: "fixture-admin",
      CRABBOX_GITHUB_ADMIN_OWNERS: "github:12345,github:23456",
    };
    const version = await adminGrantVersion(env);
    expect(
      await adminGrantVersion({
        ...env,
        CRABBOX_GITHUB_ADMIN_OWNERS: "github:23456,github:12345,github:23456",
      }),
    ).toBe(version);
    expect(
      await adminGrantVersion({ ...env, CRABBOX_GITHUB_ADMIN_OWNERS: "github:12345" }),
    ).not.toBe(version);
  });

  it("keeps colliding org labels distinct after coordinator authentication", async () => {
    const sharedEnv = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SHARED_OWNER: "automation@example.com",
      CRABBOX_DEFAULT_ORG: "science team",
    } as Env;
    const proxyEnv = {
      CRABBOX_TRUSTED_USER_HEADER: "X-Authenticated-User",
      CRABBOX_TRUSTED_USER_ORG: "science_team",
    } as Env;
    const shared = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/whoami", {
        headers: { authorization: "Bearer shared" },
      }),
      sharedEnv,
    );
    const proxy = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/whoami", {
        headers: { "x-authenticated-user": "alice@example.com" },
      }),
      proxyEnv,
      { trustedProxy: true },
    );
    if ("response" in shared || "response" in proxy) {
      throw new Error("expected authenticated coordinator requests");
    }

    expect(requestOrgLabel(shared.request, sharedEnv)).toBe("science team");
    expect(requestOrgLabel(proxy.request, proxyEnv)).toBe("science_team");
    expect(requestOrg(shared.request, sharedEnv)).not.toBe(requestOrg(proxy.request, proxyEnv));
  });

  it("keeps a missing authenticated org distinct from the literal unknown org", async () => {
    const missingEnv = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SHARED_OWNER: "automation@example.com",
    } as Env;
    const unknownEnv = { ...missingEnv, CRABBOX_DEFAULT_ORG: "unknown" } as Env;
    const githubEnv = { CRABBOX_SESSION_SECRET: "session-secret" } as Env;
    const githubToken = await issueUserToken(githubEnv, {
      owner: "alice@example.com",
      ownerSource: "github-verified-email",
      org: "unknown",
      login: "alice",
      githubAccessToken: "github-access-token",
    });
    const [missingShared, missingProxy, configuredUnknown, signedUnknown] = await Promise.all([
      prepareCoordinatorRequest(
        new Request("https://example.test/v1/whoami", {
          headers: { authorization: "Bearer shared" },
        }),
        missingEnv,
      ),
      prepareCoordinatorRequest(
        proxyIdentityRequest(),
        { CRABBOX_TRUSTED_USER_HEADER: "X-Authenticated-User" } as Env,
        { trustedProxy: true },
      ),
      prepareCoordinatorRequest(
        new Request("https://example.test/v1/whoami", {
          headers: { authorization: "Bearer shared" },
        }),
        unknownEnv,
      ),
      prepareCoordinatorRequest(
        new Request("https://example.test/v1/whoami", {
          headers: { authorization: `Bearer ${githubToken}` },
        }),
        githubEnv,
        allowGitHubMembership,
      ),
    ]);
    if (
      "response" in missingShared ||
      "response" in missingProxy ||
      "response" in configuredUnknown ||
      "response" in signedUnknown
    ) {
      throw new Error("expected authenticated coordinator requests");
    }

    expect(missingShared.request.headers.get("x-crabbox-org")).toBe("");
    expect(missingProxy.request.headers.get("x-crabbox-org")).toBe("");
    expect(configuredUnknown.request.headers.get("x-crabbox-org")).toBe("unknown");
    expect(signedUnknown.request.headers.get("x-crabbox-org")).toBe("unknown");
    expect(requestOrg(missingShared.request, unknownEnv)).toBe(MISSING_ORG_KEY);
    expect(requestOrg(missingProxy.request, unknownEnv)).toBe(MISSING_ORG_KEY);
    const configuredUnknownKey = requestOrg(configuredUnknown.request, unknownEnv);
    expect(configuredUnknownKey).not.toBe(MISSING_ORG_KEY);
    expect(requestOrg(signedUnknown.request, unknownEnv)).toBe(configuredUnknownKey);
    expect(
      [missingShared, missingProxy, configuredUnknown, signedUnknown].map((prepared) =>
        requestOrgLabel(prepared.request, unknownEnv),
      ),
    ).toEqual(["unknown", "unknown", "unknown", "unknown"]);
  });

  it("rejects invalid authenticated org configuration before coordinator forwarding", async () => {
    const invalidOrg = " science_team";
    const [shared, runtimeAdapter, trustedProxy] = await Promise.all([
      prepareCoordinatorRequest(
        new Request("https://example.test/v1/whoami", {
          headers: { authorization: "Bearer shared" },
        }),
        {
          CRABBOX_SHARED_TOKEN: "shared",
          CRABBOX_DEFAULT_ORG: invalidOrg,
        } as Env,
      ),
      prepareCoordinatorRequest(
        new Request("https://example.test/v1/workspaces", {
          method: "POST",
          headers: { authorization: "Bearer runtime-adapter" },
        }),
        {
          CRABBOX_RUNTIME_ADAPTER_TOKEN: "runtime-adapter",
          CRABBOX_DEFAULT_ORG: invalidOrg,
        } as Env,
      ),
      prepareCoordinatorRequest(
        proxyIdentityRequest(),
        {
          CRABBOX_TRUSTED_USER_HEADER: "X-Authenticated-User",
          CRABBOX_TRUSTED_USER_ORG: invalidOrg,
        } as Env,
        { trustedProxy: true },
      ),
    ]);

    const responses = [shared, runtimeAdapter, trustedProxy].map((prepared) => {
      expect(prepared).toMatchObject({ authenticated: false, response: { status: 503 } });
      if (!("response" in prepared)) throw new Error("invalid org reached the coordinator");
      return prepared.response;
    });
    const expectedError = {
      error: "invalid_org_identity",
      message:
        "organization must be 1-63 printable ASCII characters without leading or trailing spaces",
    };
    await expect(Promise.all(responses.map((response) => response.json()))).resolves.toEqual([
      expectedError,
      expectedError,
      expectedError,
    ]);
  });

  it("requires same-origin intent for portal-cookie mutations and viewer sockets", async () => {
    const env = {
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_PUBLIC_URL: "https://broker.example.test",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const token = await issueUserToken(env, {
      owner: "alice@example.com",
      ownerSource: "github-verified-email",
      org: "example-org",
      login: "alice",
      githubAccessToken: "github-access-token",
    });
    const cookie = `__Host-crabbox_session=${encodeURIComponent(token)}`;
    const mutationURL = "https://broker.example.test/portal/leases/blue-lobster/share";
    const viewerURL = "https://broker.example.test/portal/leases/blue-lobster/vnc/viewer";

    const denied = await Promise.all(
      [
        new Request(mutationURL, { method: "POST", headers: { cookie } }),
        new Request(mutationURL, {
          method: "POST",
          headers: { cookie, origin: "https://lease.code.example.test" },
        }),
        new Request("https://broker.example.test/portal/logout", {
          method: "POST",
          headers: { cookie },
        }),
        new Request("https://broker.example.test/portal/logout", {
          method: "POST",
          headers: { cookie, origin: "https://attacker.example" },
        }),
        new Request(viewerURL, { headers: { cookie, upgrade: "websocket" } }),
        new Request(viewerURL, {
          headers: { cookie, origin: "https://attacker.example", upgrade: "websocket" },
        }),
      ].map((request) => prepareCoordinatorRequest(request, env, allowGitHubMembership)),
    );
    await Promise.all(
      denied.map(async (prepared) => {
        expect(prepared).toMatchObject({ authenticated: false, response: { status: 403 } });
        if (!("response" in prepared)) throw new Error("cross-origin portal request was accepted");
        await expect(prepared.response.json()).resolves.toEqual({
          error: "portal_request_origin_forbidden",
        });
      }),
    );

    const accepted = await Promise.all(
      [
        new Request(mutationURL, {
          method: "POST",
          headers: { cookie, origin: "https://broker.example.test" },
        }),
        new Request("https://broker.example.test/portal/logout", {
          method: "POST",
          headers: { cookie, origin: "https://broker.example.test" },
        }),
        new Request("https://broker.example.test/portal/logout", {
          headers: { cookie, origin: "https://attacker.example" },
        }),
        new Request(viewerURL, {
          headers: {
            cookie,
            origin: "https://broker.example.test",
            upgrade: "websocket",
          },
        }),
        new Request("https://broker.example.test/portal/leases/blue-lobster", {
          headers: { cookie },
        }),
        new Request(mutationURL, {
          method: "POST",
          headers: {
            authorization: `Bearer ${token}`,
            origin: "https://automation.example.test",
          },
        }),
      ].map((request) => prepareCoordinatorRequest(request, env, allowGitHubMembership)),
    );
    for (const prepared of accepted) {
      expect(prepared).toMatchObject({ authenticated: true });
    }
  });

  it("admits only the WebVNC viewer bootstrap and scoped session routes without portal OAuth", async () => {
    const env = {
      CRABBOX_PUBLIC_URL: "https://broker.example.test",
    } as Env;
    const sessionCookie = "crabbox_webvnc_session=webvnc_session_0123456789abcdef0123456789abcdef";

    const bootstrap = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/leases/cbx_000000000001/vnc/bootstrap", {
        method: "POST",
        headers: {
          "content-type": "application/x-www-form-urlencoded",
          "x-crabbox-admin-grant-version": "f".repeat(64),
          "x-crabbox-owner": "forged@example.test",
        },
        body: "ticket=webvnc_view_0123456789abcdef0123456789abcdef",
      }),
      env,
    );
    expect(bootstrap).toMatchObject({ authenticated: false });
    if ("response" in bootstrap) {
      throw new Error("WebVNC viewer bootstrap did not reach the coordinator");
    }
    expect(bootstrap.request.headers.get("x-crabbox-admin-grant-version")).toBe(
      await adminGrantVersion(env),
    );
    expect(bootstrap.request.headers.has("x-crabbox-owner")).toBe(false);
    expect(bootstrap.request.headers.has("x-crabbox-auth")).toBe(false);

    const page = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/leases/cbx_000000000001/vnc", {
        headers: { cookie: `crabbox_session=existing-github-session; ${sessionCookie}` },
      }),
      env,
    );
    expect(page).toMatchObject({ authenticated: false });
    expect("response" in page).toBe(false);

    const missingOrigin = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/leases/cbx_000000000001/vnc/control", {
        method: "POST",
        headers: { cookie: sessionCookie },
      }),
      env,
    );
    expect(missingOrigin).toMatchObject({ authenticated: false, response: { status: 403 } });

    const sameOrigin = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/leases/cbx_000000000001/vnc/control", {
        method: "POST",
        headers: {
          cookie: sessionCookie,
          origin: "https://broker.example.test",
        },
      }),
      env,
    );
    expect(sameOrigin).toMatchObject({ authenticated: false });
    expect("response" in sameOrigin).toBe(false);

    const outsideViewerScope = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/leases/cbx_000000000001/share", {
        headers: { cookie: sessionCookie },
      }),
      env,
    );
    expect(outsideViewerScope).toMatchObject({ authenticated: false, response: { status: 302 } });
  });

  it("allows a verified same-origin portal logout without GitHub membership", async () => {
    const env = {
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_PUBLIC_URL: "https://broker.example.test",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const token = await issueUserToken(env, {
      owner: "alice@example.com",
      ownerSource: "github-verified-email",
      org: "example-org",
      login: "alice",
      githubAccessToken: "github-access-token",
    });
    const headers = {
      cookie: `__Host-crabbox_session=${encodeURIComponent(token)}`,
      origin: "https://broker.example.test",
    };
    const membershipUnavailable = {
      githubMembership: async (): Promise<void> => {
        throw new Error("GitHub unavailable");
      },
    };

    const logout = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/logout", { method: "POST", headers }),
      env,
      membershipUnavailable,
    );
    expect(logout).toMatchObject({ authenticated: true });

    const normalMutation = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal/leases/blue-lobster/share", {
        method: "POST",
        headers,
      }),
      env,
      membershipUnavailable,
    );
    expect(normalMutation).toMatchObject({ authenticated: false, response: { status: 424 } });
  });

  it("fails closed when a live GitHub grant can no longer be decrypted", async () => {
    const env = {
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const token = await issueUserToken(env, {
      owner: "alice@example.com",
      ownerSource: "github-verified-email",
      org: "example-org",
      login: "alice",
      githubAccessToken: "github-access-token",
    });
    const auth = await authenticateRequest(
      new Request("https://broker.example.test/v1/whoami", {
        headers: { authorization: `Bearer ${token}` },
      }),
      env,
      allowGitHubMembership,
    );
    expect(auth?.githubGrant).toBeDefined();

    await expect(
      githubUserGrantIsCurrent(
        auth!.githubGrant!,
        { owner: auth!.owner, org: auth!.org, login: auth!.login! },
        { CRABBOX_SESSION_SECRET: "rotated-session-secret" },
        allowGitHubMembership,
      ),
    ).resolves.toBe(false);
  });

  it("treats malformed portal cookies as absent across request types", async () => {
    const env = {
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_PUBLIC_URL: "https://broker.example.test",
    } as Env;
    const cookie = "__Host-crabbox_session=%ZZ";

    const portalGet = await prepareCoordinatorRequest(
      new Request("https://broker.example.test/portal?provider=aws", { headers: { cookie } }),
      env,
    );
    expect(portalGet).toMatchObject({ authenticated: false, response: { status: 302 } });
    if (!("response" in portalGet)) throw new Error("malformed portal cookie authenticated");
    expect(portalGet.response.headers.get("location")).toBe(
      "/portal/login?returnTo=%2Fportal%3Fprovider%3Daws",
    );

    const unauthorized = await Promise.all(
      [
        new Request("https://broker.example.test/portal/leases/blue-lobster/share", {
          method: "POST",
          headers: { cookie, origin: "https://attacker.example" },
        }),
        new Request("https://broker.example.test/v1/pool", { headers: { cookie } }),
      ].map((request) => prepareCoordinatorRequest(request, env)),
    );
    await Promise.all(
      unauthorized.map(async (prepared) => {
        expect(prepared).toMatchObject({ authenticated: false, response: { status: 401 } });
        if (!("response" in prepared)) throw new Error("malformed portal cookie authenticated");
        await expect(prepared.response.json()).resolves.toEqual({ error: "unauthorized" });
      }),
    );
  });

  it("ignores legacy portal cookies and rejects duplicate host-prefixed sessions", async () => {
    const env = {
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_PUBLIC_URL: "https://broker.example.test",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const token = await issueUserToken(env, {
      owner: "alice@example.com",
      ownerSource: "github-verified-email",
      org: "example-org",
      login: "alice",
      githubAccessToken: "github-access-token",
    });
    const url = "https://broker.example.test/portal/leases/blue-lobster";
    const prepare = async (cookie: string) =>
      await prepareCoordinatorRequest(
        new Request(url, { headers: { cookie } }),
        env,
        allowGitHubMembership,
      );

    const hostOnly = await prepare(
      `crabbox_session=attacker; __Host-crabbox_session=${encodeURIComponent(token)}`,
    );
    expect(hostOnly).toMatchObject({ authenticated: true });

    const rejected = await Promise.all(
      [
        `crabbox_session=${encodeURIComponent(token)}`,
        `__Host-crabbox_session=${encodeURIComponent(token)}; __Host-crabbox_session=${encodeURIComponent(token)}`,
      ].map(prepare),
    );
    for (const prepared of rejected) {
      expect(prepared).toMatchObject({ authenticated: false, response: { status: 302 } });
    }
  });

  it("routes only the exact per-lease Code origin without portal-cookie authority", async () => {
    const env = {
      CRABBOX_CODE_ORIGIN_TEMPLATE: "https://{lease}.code.example.test",
      CRABBOX_PUBLIC_URL: "https://broker.example.test",
    } as Env;
    const leaseID = "cbx_000000000001";
    const origin = await codeOriginForLease(env, leaseID);
    const isolated = await prepareCoordinatorRequest(
      new Request(`${origin}/portal/leases/${leaseID}/code/static/app.js`, {
        headers: { cookie: "__Host-crabbox_session=must-not-authorize-code-origin" },
      }),
      env,
    );

    const isolatedRequest = "request" in isolated ? isolated.request : undefined;
    expect(isolatedRequest).toBeDefined();
    expect(isolated.authenticated).toBe(false);
    expect("bodyLimit" in isolated ? isolated.bodyLimit : undefined).toBe(10 * 1024 * 1024);
    expect(isolatedRequest?.headers.get("authorization")).toBeNull();

    const wrongLease = await prepareCoordinatorRequest(
      new Request(`${origin}/portal/leases/cbx_000000000002/code/`),
      env,
    );
    const wrongLeaseResponse = "response" in wrongLease ? wrongLease.response : undefined;
    expect(wrongLeaseResponse?.status).toBe(302);
    expect(wrongLeaseResponse?.headers.get("location")).toBe(
      "https://broker.example.test/portal/leases/cbx_000000000002/code/",
    );
  });

  it("denies requests when no shared token is configured", async () => {
    const request = new Request("https://example.test/v1/pool");
    await expect(authenticateRequest(request, {})).resolves.toBeUndefined();
  });

  it("requires the configured bearer token", async () => {
    const denied = new Request("https://example.test/v1/pool");
    const wrongSameLength = new Request("https://example.test/v1/pool", {
      headers: { authorization: "Bearer secres" },
    });
    const wrongLength = new Request("https://example.test/v1/pool", {
      headers: { authorization: "Bearer secret-extra" },
    });
    const allowed = new Request("https://example.test/v1/pool", {
      headers: { authorization: "Bearer secret" },
    });
    await Promise.all(
      [denied, wrongSameLength, wrongLength].map((request) =>
        expect(
          authenticateRequest(request, { CRABBOX_SHARED_TOKEN: "secret" }),
        ).resolves.toBeUndefined(),
      ),
    );
    await expect(
      authenticateRequest(allowed, { CRABBOX_SHARED_TOKEN: "secret" }),
    ).resolves.toMatchObject({ authorized: true, admin: false, auth: "bearer" });
  });

  it("accepts a reverse-proxy identity only from a trusted proxy source", async () => {
    const request = new Request("https://example.test/v1/whoami", {
      headers: { "x-authenticated-user": "alice@example.com" },
    });

    await expect(
      authenticateRequest(
        request,
        {
          CRABBOX_TRUSTED_USER_HEADER: "X-Authenticated-User",
          CRABBOX_TRUSTED_USER_ORG: "example-org",
        },
        { trustedProxy: true },
      ),
    ).resolves.toEqual({
      authorized: true,
      admin: false,
      auth: "proxy",
      owner: "alice@example.com",
      org: "example-org",
    });
    await expect(
      authenticateRequest(request, {
        CRABBOX_TRUSTED_USER_HEADER: "X-Authenticated-User",
        CRABBOX_TRUSTED_USER_ORG: "example-org",
      }),
    ).resolves.toBeUndefined();
    await expect(authenticateRequest(request, {})).resolves.toBeUndefined();
  });

  it("requires the configured reverse-proxy secret before trusting identity", async () => {
    const env = {
      CRABBOX_TRUSTED_USER_HEADER: "X-Authenticated-User",
      CRABBOX_TRUSTED_USER_ORG: "example-org",
      CRABBOX_TRUSTED_PROXY_SECRET: "proxy-secret",
    };

    await expect(
      authenticateRequest(proxyIdentityRequest("proxy-secret"), env, { trustedProxy: true }),
    ).resolves.toMatchObject({ auth: "proxy", owner: "alice@example.com" });
    await expect(
      authenticateRequest(proxyIdentityRequest("wrong-secret"), env, { trustedProxy: true }),
    ).resolves.toBeUndefined();
    await expect(
      authenticateRequest(proxyIdentityRequest(), env, { trustedProxy: true }),
    ).resolves.toBeUndefined();
    await expect(
      authenticateRequest(proxyIdentityRequest("proxy-secret"), env),
    ).resolves.toBeUndefined();
    await expect(
      authenticateRequest(
        proxyIdentityRequest(),
        { ...env, CRABBOX_TRUSTED_PROXY_SECRET: "" },
        { trustedProxy: true },
      ),
    ).resolves.toBeUndefined();
    await expect(
      authenticateRequest(
        new Request("https://example.test/v1/whoami", {
          headers: { "x-crabbox-proxy-secret": "proxy-secret" },
        }),
        { ...env, CRABBOX_TRUSTED_USER_HEADER: "X-Crabbox-Proxy-Secret" },
        { trustedProxy: true },
      ),
    ).resolves.toBeUndefined();
  });

  it.each(["x-crabbox-github-sealed-credential", "x-crabbox-github-credential-token"])(
    "reads a rolling-deployment grant from %s",
    (header) => {
      expect(
        requestGitHubCredential(
          new Request("https://example.test", {
            headers: { [header]: "encrypted-grant" },
          }),
        ),
      ).toBe("encrypted-grant");
    },
  );

  it("prefers an old writer's authoritative grant over a forwarded new-name header", () => {
    const incoming = new Request("https://example.test", {
      headers: {
        "x-crabbox-github-sealed-credential": "authoritative-grant",
        "x-crabbox-github-credential-token": "caller-supplied-grant",
      },
    });
    expect(requestGitHubCredential(incoming)).toBe("authoritative-grant");
  });

  it.each([true, false])("keeps stage A compatible with old readers: %s", (hasGrant) => {
    const routed = requestWithAuthContext(
      new Request("https://example.test", {
        headers: {
          "x-crabbox-github-sealed-credential": "forged-old",
          "x-crabbox-github-credential-token": "forged-new",
        },
      }),
      {
        authorized: true,
        admin: false,
        auth: "github",
        owner: "alice@example.com",
        org: "example-org",
        ...(hasGrant
          ? {
              githubGrant: {
                tokenID: "test-id",
                sealedCredential: "encrypted-grant",
                expiresAt: "2099-01-01T00:00:00Z",
              },
            }
          : {}),
      },
    );
    // This legacy reader is the transport contract of the pre-migration DO.
    expect(routed.headers.get("x-crabbox-github-sealed-credential")).toBe(
      hasGrant ? "encrypted-grant" : null,
    );
    expect(requestGitHubCredential(routed)).toBe(hasGrant ? "encrypted-grant" : undefined);
    expect(routed.headers.get("x-crabbox-github-credential-token")).toBeNull();
  });

  it("strips trusted headers from unauthenticated pass-through routes", async () => {
    const requests = [
      new Request("https://example.test/v1/auth/github/callback", {
        headers: { "x-crabbox-proxy-secret": "proxy-secret" },
      }),
      new Request("https://example.test/portal/login", {
        headers: { "x-crabbox-proxy-secret": "proxy-secret" },
      }),
      new Request("https://example.test/v1/leases/lease-1/webvnc/agent", {
        headers: { upgrade: "websocket", "x-crabbox-proxy-secret": "proxy-secret" },
      }),
      new Request("https://example.test/v1/adapters/example-adapter/agent", {
        headers: {
          upgrade: "websocket",
          authorization: "Bearer adapter_ticket",
          "x-crabbox-proxy-secret": "proxy-secret",
        },
      }),
    ];
    requests.forEach((request) => {
      request.headers.set("x-crabbox-internal", "scheduled");
      request.headers.set("x-crabbox-admin-grant-version", "a".repeat(64));
      request.headers.set("x-crabbox-github-token-id", "forged-token-id");
      request.headers.set("x-crabbox-github-sealed-credential", "forged-credential");
      request.headers.set("x-crabbox-github-credential-token", "forged-new-credential");
    });

    const routedRequests = await Promise.all(
      requests.map(async (request) => {
        const prepared = await prepareCoordinatorRequest(request, {} as Env);
        if ("response" in prepared) {
          throw new Error("expected pass-through request");
        }
        return prepared.request;
      }),
    );

    expect(routedRequests.map((request) => request.headers.get("x-crabbox-proxy-secret"))).toEqual([
      null,
      null,
      null,
      null,
    ]);
    expect(routedRequests.map((request) => request.headers.get("x-crabbox-internal"))).toEqual([
      null,
      null,
      null,
      null,
    ]);
    expect(
      routedRequests.map((request) => request.headers.get("x-crabbox-admin-grant-version")),
    ).toEqual([null, null, null, null]);
    expect(
      routedRequests.map((request) => request.headers.get("x-crabbox-github-token-id")),
    ).toEqual([null, null, null, null]);
    expect(
      routedRequests.map((request) => request.headers.get("x-crabbox-github-sealed-credential")),
    ).toEqual([null, null, null, null]);
    expect(
      routedRequests.map((request) => request.headers.get("x-crabbox-github-credential-token")),
    ).toEqual([null, null, null, null]);
  });

  it.each([
    ["GET", "/v1/admin/leases", "admin-secret", "true"],
    ["GET", "/v1/admin/leases/cbx_abcdef123456", "admin-secret", "true"],
    ["GET", "/v1/leases/cbx_abcdef123456/cleanup", "shared-secret", "false"],
    ["POST", "/v1/leases/cbx_abcdef123456/cleanup", "shared-secret", "false"],
  ])(
    "replaces caller-supplied admin authority after authentication for %s %s",
    async (method, path, token, admin) => {
      const env = {
        CRABBOX_ADMIN_TOKEN: "admin-secret",
        CRABBOX_SHARED_TOKEN: "shared-secret",
        CRABBOX_SHARED_OWNER: "alice@example.com",
        CRABBOX_DEFAULT_ORG: "example-org",
      } as Env;
      const forgedVersion = "a".repeat(64);
      const prepared = await prepareCoordinatorRequest(
        new Request(`https://example.test${path}`, {
          method,
          headers: {
            authorization: `Bearer ${token}`,
            "x-crabbox-admin": "true",
            "x-crabbox-admin-grant-version": forgedVersion,
          },
        }),
        env,
      );

      expect(prepared).toMatchObject({ authenticated: true });
      if ("response" in prepared) throw new Error("authenticated request was rejected");
      expect(prepared.request.headers.get("x-crabbox-admin")).toBe(admin);
      expect(prepared.request.headers.get("x-crabbox-admin-grant-version")).toBe(
        await adminGrantVersion(env),
      );
      expect(prepared.request.headers.get("x-crabbox-admin-grant-version")).not.toBe(forgedVersion);
    },
  );

  it("requires normal coordinator authentication for workspace terminals", async () => {
    const unauthorized = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/workspaces/fleet-is-101/terminal", {
        headers: { upgrade: "websocket" },
      }),
      {},
    );
    const authorized = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/workspaces/fleet-is-101/terminal", {
        headers: { upgrade: "websocket", authorization: "Bearer shared" },
      }),
      {
        CRABBOX_SHARED_TOKEN: "shared",
        CRABBOX_SHARED_OWNER: "alice@example.com",
        CRABBOX_DEFAULT_ORG: "example-org",
      },
    );
    const authorizedRequest = "request" in authorized ? authorized.request : undefined;

    expect(unauthorized).toMatchObject({
      authenticated: false,
      response: { status: 401 },
    });
    expect(authorized).toMatchObject({ authenticated: true });
    expect(authorizedRequest?.headers.get("x-crabbox-owner")).toBe("alice@example.com");
    expect(authorizedRequest?.headers.get("x-crabbox-org")).toBe("example-org");
  });

  it("rejects the runtime adapter token from workspace terminals", async () => {
    const prepared = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/workspaces/fleet-is-101/terminal", {
        headers: {
          upgrade: "websocket",
          authorization: "Bearer runtime-adapter",
        },
      }),
      { CRABBOX_RUNTIME_ADAPTER_TOKEN: "runtime-adapter" },
    );

    expect(prepared).toMatchObject({ authenticated: false, response: { status: 401 } });
  });

  it("lets one-time native VNC websocket tickets bypass user authentication", async () => {
    const prepared = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/native-vnc/handoff", {
        headers: { upgrade: "websocket", authorization: "Bearer native_vnc_ticket" },
      }),
      {} as Env,
    );
    expect(prepared).toMatchObject({ authenticated: false });
    if ("response" in prepared) throw new Error("native VNC websocket was rejected");
    expect(prepared.request.headers.get("authorization")).toBe("Bearer native_vnc_ticket");

    const plain = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/native-vnc/handoff", {
        headers: { authorization: "Bearer native_vnc_ticket" },
      }),
      {} as Env,
    );
    expect(plain).toMatchObject({ authenticated: false, response: { status: 401 } });
  });

  it("accepts the runtime adapter token only for workspace routes", async () => {
    const env = {
      CRABBOX_DEFAULT_ORG: "openclaw",
      CRABBOX_RUNTIME_ADAPTER_TOKEN: "runtime-adapter",
    } as Env;
    const accepted = await Promise.all(
      [
        new Request("https://example.test/v1/workspaces", { method: "POST" }),
        new Request("https://example.test/v1/workspaces/fleet-is-101"),
        new Request("https://example.test/v1/workspaces/fleet-is-101/connections/desktop", {
          method: "POST",
        }),
        new Request("https://example.test/v1/workspaces/fleet-is-101/connections/native-vnc", {
          method: "POST",
        }),
      ].map((request) => {
        request.headers.set("authorization", "Bearer runtime-adapter");
        return prepareCoordinatorRequest(request, env);
      }),
    );
    expect(
      accepted.map((prepared) =>
        "response" in prepared
          ? null
          : {
              authenticated: prepared.authenticated,
              owner: prepared.request.headers.get("x-crabbox-owner"),
              org: prepared.request.headers.get("x-crabbox-org"),
            },
      ),
    ).toEqual([
      { authenticated: true, owner: "service@openclaw.org", org: "openclaw" },
      { authenticated: true, owner: "service@openclaw.org", org: "openclaw" },
      { authenticated: true, owner: "service@openclaw.org", org: "openclaw" },
      { authenticated: true, owner: "service@openclaw.org", org: "openclaw" },
    ]);

    const denied = await Promise.all(
      [
        new Request("https://example.test/v1/workspaces", {
          headers: { authorization: "Bearer runtime-adapter" },
        }),
        new Request("https://example.test/v1/workspaces/fleet-is-101/terminal", {
          headers: {
            upgrade: "websocket",
            authorization: "Bearer runtime-adapter",
          },
        }),
        new Request("https://example.test/v1/leases", {
          headers: { authorization: "Bearer runtime-adapter" },
        }),
        new Request("https://example.test/v1/workspaces", {
          method: "POST",
          headers: { authorization: "Bearer wrong" },
        }),
      ].map((request) => prepareCoordinatorRequest(request, env)),
    );
    expect(
      denied.map((prepared) =>
        "response" in prepared
          ? { authenticated: prepared.authenticated, status: prepared.response.status }
          : null,
      ),
    ).toEqual([
      { authenticated: false, status: 401 },
      { authenticated: false, status: 401 },
      { authenticated: false, status: 401 },
      { authenticated: false, status: 401 },
    ]);
  });

  it("requires the dedicated runtime token for private AWS workspace routes", async () => {
    const env = {
      CRABBOX_WORKSPACE_AWS_PRIVATE: "1",
      CRABBOX_RUNTIME_ADAPTER_TOKEN: "dedicated",
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_ADMIN_TOKEN: "admin",
      CRABBOX_DEFAULT_ORG: "example-org",
    } as Env;
    const rejected = await Promise.all(
      [undefined, "Bearer wrong", "Bearer shared", "Bearer admin"].map(async (authorization) => {
        const headers = new Headers();
        if (authorization) headers.set("authorization", authorization);
        return await prepareCoordinatorRequest(
          new Request("https://example.test/v1/workspaces/private-gateway", { headers }),
          env,
        );
      }),
    );
    expect(
      rejected.map((prepared) => ("response" in prepared ? prepared.response.status : 0)),
    ).toEqual([401, 401, 401, 401]);

    const accepted = await prepareCoordinatorRequest(
      new Request("https://example.test/v1/workspaces/private-gateway", {
        headers: { authorization: "Bearer dedicated" },
      }),
      env,
    );
    expect(accepted).toMatchObject({ authenticated: true });
  });

  it("keeps shared bearer token non-admin and ignores caller-supplied identity headers", async () => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SHARED_OWNER: "automation@example.com",
      CRABBOX_ADMIN_TOKEN: "admin",
      CRABBOX_DEFAULT_ORG: "openclaw",
    };
    const shared = await authenticateRequest(
      new Request("https://example.test/v1/pool", {
        headers: {
          authorization: "Bearer shared",
          "x-crabbox-owner": "operator@example.com",
          "x-crabbox-org": "attacker-org",
          "cf-access-authenticated-user-email": "spoof@example.com",
        },
      }),
      env,
    );
    const admin = await authenticateRequest(
      new Request("https://example.test/v1/pool", {
        headers: { authorization: "Bearer admin", "x-crabbox-owner": "operator@example.com" },
      }),
      env,
    );

    expect(shared).toMatchObject({
      authorized: true,
      admin: false,
      owner: "automation@example.com",
      org: "openclaw",
    });
    expect(admin).toMatchObject({
      authorized: true,
      admin: true,
      owner: "operator@example.com",
    });
  });

  it("limits signed service access to one configured metrics read", async () => {
    const policy = {
      teamDomain: "pool-test.cloudflareaccess.com",
      audience: "metrics-app",
      clientID: "reader.access",
      adapterID: "test-pool",
      owner: "test-owner",
      org: "demo",
    };
    const env = {
      CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID: policy.adapterID,
      CRABBOX_RUNTIME_ADAPTER_OWNER: policy.owner,
      CRABBOX_RUNTIME_ADAPTER_ORG: policy.org,
      CRABBOX_POOL_METRICS_ACCESS_JSON: JSON.stringify(policy),
    } as Env;
    const { jwt, publicJwk } = await accessJwt({
      kid: "pool-key",
      aud: policy.audience,
      iss: "https://" + policy.teamDomain,
      clientID: policy.clientID,
    });
    const mock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValue(Response.json({ keys: [publicJwk] }));
    try {
      const path = "/v1/metrics/pools";
      const prepare = (target: string, config: Env, headers: Record<string, string> = {}) =>
        prepareCoordinatorRequest(
          new Request("https://example.test" + target, {
            headers: { "cf-access-jwt-assertion": jwt, ...headers },
          }),
          config,
        );
      const mirror = `CF_Authorization=${jwt}`;
      const accepted = await Promise.all([
        prepare(path, env),
        prepare(path, env, { cookie: mirror }),
      ]);
      for (const result of accepted) {
        if (!("request" in result)) throw new Error("expected authorized scrape");
        expect(result.request.url).toBe("https://crabbox.internal/v1/internal/pool-metrics");
        expect([...result.request.headers]).toEqual([]);
      }
      const denied: Record<string, string>[] = [
        { cookie: "" },
        { cookie: "CF_Authorization=other" },
        { cookie: `session=${jwt}` },
        { cookie: `${mirror}; session=other` },
        { cookie: `${mirror}; ${mirror}` },
        { cookie: mirror, "cf-access-jwt-assertion": "" },
        { cookie: "CF_Authorization=invalid", "cf-access-jwt-assertion": "invalid" },
      ];
      const rejected = await Promise.all(denied.map((headers) => prepare(path, env, headers)));
      for (const result of rejected) expect(result).toMatchObject({ response: { status: 403 } });
      await Promise.all(
        [
          { audience: "other" },
          { clientID: "other" },
          { owner: "other" },
          { org: "other" },
          { adapterID: "other" },
        ].map(async (change) => {
          expect(
            await prepare(path, {
              ...env,
              CRABBOX_POOL_METRICS_ACCESS_JSON: JSON.stringify({ ...policy, ...change }),
            }),
          ).toMatchObject({ response: { status: 403 } });
        }),
      );
      expect(await prepare(path, env, { authorization: "Bearer synthetic" })).toMatchObject({
        response: { status: 403 },
      });
      expect(await prepare(path, env, { "cf-access-jwt-assertion": "invalid" })).toMatchObject({
        response: { status: 403 },
      });
      expect(await prepare("/v1/internal/pool-metrics", env)).toMatchObject({
        response: { status: 404 },
      });
      expect(await prepare(path + "?all=true", env)).toMatchObject({ response: { status: 404 } });
    } finally {
      mock.mockRestore();
    }
  });

  it("uses Cloudflare Access identity only after verifying the Access JWT", async () => {
    const { jwt, publicJwk } = await accessJwt({
      kid: "access-test-kid",
      aud: "access-aud",
      iss: "https://team.example.cloudflareaccess.com",
      email: "verified@example.com",
    });
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ keys: [publicJwk] }), {
        headers: { "content-type": "application/json" },
      }),
    );
    try {
      const auth = await authenticateRequest(
        new Request("https://example.test/v1/whoami", {
          headers: {
            authorization: "Bearer shared",
            "cf-access-authenticated-user-email": "spoof@example.com",
            "cf-access-jwt-assertion": jwt,
            "x-crabbox-owner": "operator@example.com",
          },
        }),
        {
          CRABBOX_SHARED_TOKEN: "shared",
          CRABBOX_DEFAULT_ORG: "openclaw",
          CRABBOX_ACCESS_TEAM_DOMAIN: "team.example.cloudflareaccess.com",
          CRABBOX_ACCESS_AUD: "access-aud",
        },
      );

      expect(auth).toMatchObject({
        authorized: true,
        admin: false,
        owner: "verified@example.com",
      });
      expect(fetchMock).toHaveBeenCalledWith(
        "https://team.example.cloudflareaccess.com/cdn-cgi/access/certs",
        { signal: expect.any(AbortSignal) },
      );
    } finally {
      fetchMock.mockRestore();
    }
  });

  it("does not fetch Cloudflare Access keys before Crabbox bearer authentication", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ keys: [] }), {
        headers: { "content-type": "application/json" },
      }),
    );
    try {
      const env = {
        CRABBOX_SHARED_TOKEN: "shared",
        CRABBOX_ACCESS_TEAM_DOMAIN: "preauth.example.cloudflareaccess.com",
        CRABBOX_ACCESS_AUD: "access-aud",
      };
      await Promise.all(
        [undefined, "Bearer wrong"].map(async (authorization) => {
          const headers = new Headers({
            "cf-access-jwt-assertion": accessJwtShape("unknown-kid"),
          });
          if (authorization) {
            headers.set("authorization", authorization);
          }
          await expect(
            authenticateRequest(new Request("https://example.test/v1/leases", { headers }), env),
          ).resolves.toBeUndefined();
        }),
      );
      expect(fetchMock).not.toHaveBeenCalled();
    } finally {
      fetchMock.mockRestore();
    }
  });

  it("bounds Cloudflare Access key fetches for unknown kids", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ keys: [] }), {
        headers: { "content-type": "application/json" },
      }),
    );
    try {
      const env = {
        CRABBOX_SHARED_TOKEN: "shared",
        CRABBOX_SHARED_OWNER: "automation@example.com",
        CRABBOX_ACCESS_TEAM_DOMAIN: "unknown-kid.example.cloudflareaccess.com",
        CRABBOX_ACCESS_AUD: "access-aud",
      };
      const authenticateKid = (kid: string) =>
        authenticateRequest(
          new Request("https://example.test/v1/leases", {
            headers: {
              authorization: "Bearer shared",
              "cf-access-jwt-assertion": accessJwtShape(kid),
            },
          }),
          env,
        );
      const [first, repeated, different] = await Promise.all([
        authenticateKid("missing-one"),
        authenticateKid("missing-one"),
        authenticateKid("missing-two"),
      ]);
      expect([first?.owner, repeated?.owner, different?.owner]).toEqual([
        "automation@example.com",
        "automation@example.com",
        "automation@example.com",
      ]);
      expect(fetchMock).toHaveBeenCalledTimes(1);
    } finally {
      fetchMock.mockRestore();
    }
  });

  it.each(["headers", "body"] as const)(
    "bounds stalled Access key %s while preserving shared and admin authentication",
    async (phase) => {
      vi.useFakeTimers();
      let signal: AbortSignal | undefined;
      const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((_input, init) => {
        signal = init?.signal ?? undefined;
        return phase === "headers"
          ? new Promise<Response>(() => {})
          : Promise.resolve({ ok: true, json: () => new Promise(() => {}) } as Response);
      });
      try {
        const env = {
          CRABBOX_SHARED_TOKEN: "shared",
          CRABBOX_SHARED_OWNER: "automation@example.com",
          CRABBOX_ADMIN_TOKEN: "admin",
          CRABBOX_ACCESS_TEAM_DOMAIN: `timeout-${phase}.example.cloudflareaccess.com`,
          CRABBOX_ACCESS_AUD: "access-aud",
        };
        let completed = false;
        const pending = Promise.all(
          ["shared", "admin"].map((token) =>
            authenticateRequest(
              new Request("https://example.test/v1/whoami", {
                headers: {
                  authorization: `Bearer ${token}`,
                  "x-crabbox-owner": "operator@example.com",
                  "cf-access-authenticated-user-email": "spoof@example.com",
                  "cf-access-jwt-assertion": accessJwtShape("missing"),
                },
              }),
              env,
            ),
          ),
        ).then((results) => {
          completed = true;
          return results;
        });
        await vi.advanceTimersByTimeAsync(14_999);
        expect(completed).toBe(false);
        expect(fetchMock).toHaveBeenCalledTimes(1);
        await vi.advanceTimersByTimeAsync(1);
        expect(completed).toBe(true);
        expect(signal?.aborted).toBe(true);
        expect(await pending).toMatchObject([
          { authorized: true, admin: false, owner: "automation@example.com" },
          { authorized: true, admin: true, owner: "operator@example.com" },
        ]);
      } finally {
        fetchMock.mockRestore();
        vi.useRealTimers();
      }
    },
  );

  it.each(["headers", "body"] as const)(
    "preserves the Access refresh budget and fences late %s from newer loads",
    async (phase) => {
      const domain = `late-${phase}.example.cloudflareaccess.com`;
      const current = await accessJwt({
        kid: "current",
        aud: "access-aud",
        iss: `https://${domain}`,
        email: "verified@example.com",
      });
      const stale = { ...current.publicJwk, kid: "stale" };
      const finishRequests: Array<(key: JsonWebKey) => void> = [];
      const signals: Array<AbortSignal | null | undefined> = [];
      const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation((_input, init) => {
        signals.push(init?.signal);
        if (phase === "headers") {
          return new Promise<Response>((resolve) => {
            finishRequests.push((key) => resolve(Response.json({ keys: [key] })));
          });
        }
        const body = new Promise<{ keys: JsonWebKey[] }>((resolve) => {
          finishRequests.push((key) => resolve({ keys: [key] }));
        });
        return Promise.resolve({ ok: true, json: () => body } as Response);
      });
      const authenticate = () =>
        authenticateRequest(
          new Request("https://example.test/v1/whoami", {
            headers: {
              authorization: "Bearer shared",
              "cf-access-jwt-assertion": current.jwt,
            },
          }),
          {
            CRABBOX_SHARED_TOKEN: "shared",
            CRABBOX_SHARED_OWNER: "automation@example.com",
            CRABBOX_ACCESS_TEAM_DOMAIN: domain,
            CRABBOX_ACCESS_AUD: "access-aud",
          },
        );
      vi.useFakeTimers();
      try {
        const initial = authenticate();
        await vi.advanceTimersByTimeAsync(15_000);
        expect((await initial)?.owner).toBe("automation@example.com");
        // A cached miss retains the existing one-refresh allowance after initial failure.
        const refresh = authenticate();
        await vi.advanceTimersByTimeAsync(15_000);
        expect((await refresh)?.owner).toBe("automation@example.com");
        expect(signals.map((signal) => signal?.aborted)).toEqual([true, true]);
        await vi.advanceTimersByTimeAsync(29_999);
        expect((await authenticate())?.owner).toBe("automation@example.com");
        expect(fetchMock).toHaveBeenCalledTimes(2);
        await vi.advanceTimersByTimeAsync(1);
        const recovered = authenticate();
        expect(fetchMock).toHaveBeenCalledTimes(3);
        finishRequests[0](stale);
        await vi.advanceTimersByTimeAsync(0);
        const concurrent = authenticate();
        expect(fetchMock).toHaveBeenCalledTimes(3);
        finishRequests[2](current.publicJwk);
        expect((await recovered)?.owner).toBe("verified@example.com");
        expect((await concurrent)?.owner).toBe("verified@example.com");
        finishRequests[1](stale);
        await vi.advanceTimersByTimeAsync(0);
        expect((await authenticate())?.owner).toBe("verified@example.com");
        expect(fetchMock).toHaveBeenCalledTimes(3);
      } finally {
        fetchMock.mockRestore();
        vi.useRealTimers();
      }
    },
  );

  it("aborts a real HTTP Access key body and retains bearer authentication", async () => {
    const nativeFetch = fetch;
    let requests = 0;
    let connectionClosed = false;
    const server = createServer((request, response) => {
      requests += 1;
      request.resume();
      response.on("close", () => {
        connectionClosed = true;
      });
      response.writeHead(200, { "content-type": "application/json" });
      response.write('{"keys":[');
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    if (!address || typeof address === "string") throw new Error("loopback server required");
    let headersReceived!: () => void;
    const received = new Promise<void>((resolve) => {
      headersReceived = resolve;
    });
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      expect(String(input)).toBe(
        "https://native-timeout.example.cloudflareaccess.com/cdn-cgi/access/certs",
      );
      const response = await nativeFetch(`http://127.0.0.1:${address.port}/certs`, init);
      headersReceived();
      return response;
    });
    try {
      const pending = authenticateRequest(
        new Request("https://example.test/v1/whoami", {
          headers: {
            authorization: "Bearer shared",
            "cf-access-jwt-assertion": accessJwtShape("missing"),
          },
        }),
        {
          CRABBOX_SHARED_TOKEN: "shared",
          CRABBOX_SHARED_OWNER: "automation@example.com",
          CRABBOX_ACCESS_TEAM_DOMAIN: "native-timeout.example.cloudflareaccess.com",
          CRABBOX_ACCESS_AUD: "access-aud",
        },
      );
      await received;
      await vi.advanceTimersByTimeAsync(15_000);
      expect(await pending).toMatchObject({
        authorized: true,
        admin: false,
        owner: "automation@example.com",
      });
      vi.useRealTimers();
      await vi.waitFor(() => expect(connectionClosed).toBe(true));
      expect(requests).toBe(1);
    } finally {
      fetchMock.mockRestore();
      vi.useRealTimers();
      server.closeAllConnections();
      await new Promise<void>((resolve, reject) =>
        server.close((error) => (error ? reject(error) : resolve())),
      );
    }
  });

  it("refreshes a cached Cloudflare Access key set once for key rotation", async () => {
    const domain = "rotation.example.cloudflareaccess.com";
    const firstKey = await accessJwt({
      kid: "rotation-one",
      aud: "access-aud",
      iss: `https://${domain}`,
      email: "first@example.com",
    });
    const rotatedKey = await accessJwt({
      kid: "rotation-two",
      aud: "access-aud",
      iss: `https://${domain}`,
      email: "second@example.com",
    });
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(new Response(JSON.stringify({ keys: [firstKey.publicJwk] })))
      .mockResolvedValueOnce(new Response(JSON.stringify({ keys: [rotatedKey.publicJwk] })));
    try {
      const env = {
        CRABBOX_SHARED_TOKEN: "shared",
        CRABBOX_ACCESS_TEAM_DOMAIN: domain,
        CRABBOX_ACCESS_AUD: "access-aud",
      };
      const authenticate = (jwt: string) =>
        authenticateRequest(
          new Request("https://example.test/v1/leases", {
            headers: {
              authorization: "Bearer shared",
              "cf-access-jwt-assertion": jwt,
            },
          }),
          env,
        );
      await expect(authenticate(firstKey.jwt)).resolves.toMatchObject({
        owner: "first@example.com",
      });
      const rotated = await Promise.all([
        authenticate(rotatedKey.jwt),
        authenticate(rotatedKey.jwt),
        authenticate(rotatedKey.jwt),
      ]);
      expect(rotated.map((auth) => auth?.owner)).toEqual([
        "second@example.com",
        "second@example.com",
        "second@example.com",
      ]);
      expect(fetchMock).toHaveBeenCalledTimes(2);
    } finally {
      fetchMock.mockRestore();
    }
  });

  it("rejects oversized Cloudflare Access key ids without fetching", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ keys: [] }), {
        headers: { "content-type": "application/json" },
      }),
    );
    try {
      const auth = await authenticateRequest(
        new Request("https://example.test/v1/leases", {
          headers: {
            authorization: "Bearer shared",
            "cf-access-jwt-assertion": accessJwtShape("x".repeat(257)),
          },
        }),
        {
          CRABBOX_SHARED_TOKEN: "shared",
          CRABBOX_SHARED_OWNER: "automation@example.com",
          CRABBOX_ACCESS_TEAM_DOMAIN: "oversized.example.cloudflareaccess.com",
          CRABBOX_ACCESS_AUD: "access-aud",
        },
      );
      expect(auth?.owner).toBe("automation@example.com");
      expect(fetchMock).not.toHaveBeenCalled();
    } finally {
      fetchMock.mockRestore();
    }
  });

  it("normalizes Cloudflare Access team domains before fetching certs", async () => {
    const { jwt, publicJwk } = await accessJwt({
      kid: "access-test-kid-url",
      aud: "access-aud",
      iss: "https://team-url.example.cloudflareaccess.com",
      email: "verified@example.com",
    });
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ keys: [publicJwk] }), {
        headers: { "content-type": "application/json" },
      }),
    );
    try {
      const auth = await authenticateRequest(
        new Request("https://example.test/v1/whoami", {
          headers: {
            authorization: "Bearer shared",
            "cf-access-authenticated-user-email": "spoof@example.com",
            "cf-access-jwt-assertion": jwt,
          },
        }),
        {
          CRABBOX_SHARED_TOKEN: "shared",
          CRABBOX_DEFAULT_ORG: "example-org",
          CRABBOX_ACCESS_TEAM_DOMAIN: "https://team-url.example.cloudflareaccess.com/path",
          CRABBOX_ACCESS_AUD: "access-aud",
        },
      );

      expect(auth.owner).toBe("verified@example.com");
      expect(fetchMock).toHaveBeenCalledWith(
        "https://team-url.example.cloudflareaccess.com/cdn-cgi/access/certs",
        { signal: expect.any(AbortSignal) },
      );
    } finally {
      fetchMock.mockRestore();
    }
  });

  it("accepts signed GitHub user tokens without admin rights", async () => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "openclaw",
    };
    const token = await issueUserToken(env, {
      owner: "friend@example.com",
      ownerSource: "github-verified-email",
      org: "openclaw",
      login: "friend",
      githubAccessToken: "github-access-token",
    });
    const request = new Request("https://example.test/v1/whoami", {
      headers: { authorization: `Bearer ${token}`, "x-crabbox-owner": "spoof@example.com" },
    });
    const auth = await authenticateRequest(request, env, allowGitHubMembership);
    expect(auth).toMatchObject({
      authorized: true,
      admin: false,
      auth: "github",
      owner: "friend@example.com",
      org: "openclaw",
      login: "friend",
    });
    expect(auth?.tokenExpiresAt).toMatch(/^\d{4}-\d{2}-\d{2}T/);
  });

  it("rejects non-canonical signed user token spellings", async () => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "example-org",
    };
    const token = await issueUserToken(env, {
      owner: "friend@example.com",
      ownerSource: "github-verified-email",
      org: "example-org",
      login: "friend",
      githubAccessToken: "github-access-token",
    });

    const authResults = await Promise.all(
      [`${token}.ignored`, `${token}.`, `${token}..ignored`].map((malformed) =>
        authenticateRequest(
          new Request("https://example.test/v1/whoami", {
            headers: { authorization: `Bearer ${malformed}` },
          }),
          env,
        ),
      ),
    );
    expect(authResults).toEqual([undefined, undefined, undefined]);
  });

  it("issues a distinct identity for each GitHub user session", async () => {
    const env = { CRABBOX_SESSION_SECRET: "session-secret" };
    const input = {
      owner: "friend@example.com",
      ownerSource: "github-verified-email" as const,
      org: "openclaw",
      login: "friend",
      githubAccessToken: "github-access-token",
    };

    const first = await issueUserToken(env, input);
    const second = await issueUserToken(env, input);

    expect(second).not.toBe(first);
  });

  it.each([
    ["legacy schema", {}],
    ["unverified owner provenance", { version: 2, ownerSource: "github-public-email" }],
  ])("rejects signed user tokens with %s", async (_label, schema) => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "openclaw",
    };
    const now = Math.floor(Date.now() / 1000);
    const token = await signedUserToken("session-secret", {
      typ: "crabbox-user",
      ...schema,
      owner: "friend@example.com",
      org: "openclaw",
      login: "friend",
      iat: now,
      exp: now + 300,
    });

    const auth = await authenticateRequest(
      new Request("https://example.test/v1/whoami", {
        headers: { authorization: `Bearer ${token}` },
      }),
      env,
      allowGitHubMembership,
    );

    expect(auth).toBeUndefined();
  });

  it("promotes configured GitHub user tokens to admin", async () => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "openclaw",
      CRABBOX_GITHUB_ADMIN_OWNERS: "vincentkoc@ieee.org",
      CRABBOX_GITHUB_ADMIN_LOGINS: "steipete",
    };
    const ownerToken = await issueUserToken(env, {
      owner: "vincentkoc@ieee.org",
      ownerSource: "github-verified-email",
      org: "openclaw",
      login: "vincentkoc",
      githubAccessToken: "github-access-token",
    });
    const loginToken = await issueUserToken(env, {
      owner: "peter@example.com",
      ownerSource: "github-verified-email",
      org: "openclaw",
      login: "steipete",
      githubAccessToken: "github-access-token",
    });

    const ownerAuth = await authenticateRequest(
      new Request("https://example.test/v1/whoami", {
        headers: { authorization: `Bearer ${ownerToken}` },
      }),
      env,
      allowGitHubMembership,
    );
    const loginAuth = await authenticateRequest(
      new Request("https://example.test/v1/whoami", {
        headers: { authorization: `Bearer ${loginToken}` },
      }),
      env,
      allowGitHubMembership,
    );
    // Mutable email and login allowlists are legacy inputs and must no longer grant authority.
    expect(ownerAuth).toMatchObject({ admin: false, owner: "vincentkoc@ieee.org" });
    expect(loginAuth).toMatchObject({ admin: false, login: "steipete" });
    expect(
      requestWithAuthContext(
        new Request("https://example.test/v1/admin/leases"),
        ownerAuth!,
      ).headers.get("x-crabbox-admin"),
    ).toBe("false");
  });

  it("rejects signed user tokens with admin claims", async () => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "openclaw",
    };
    const now = Math.floor(Date.now() / 1000);
    const token = await signedUserToken("session-secret", {
      typ: "crabbox-user",
      version: 2,
      ownerSource: "github-verified-email",
      owner: "friend@example.com",
      org: "openclaw",
      login: "friend",
      admin: true,
      iat: now,
      exp: now + 300,
    });

    const auth = await authenticateRequest(
      new Request("https://example.test/v1/admin/leases", {
        headers: { authorization: `Bearer ${token}` },
      }),
      env,
    );

    expect(auth).toBeUndefined();
  });

  it("does not route admin-claim user tokens to the coordinator", async () => {
    const now = Math.floor(Date.now() / 1000);
    const token = await signedUserToken("session-secret", {
      typ: "crabbox-user",
      version: 2,
      ownerSource: "github-verified-email",
      owner: "friend@example.com",
      org: "openclaw",
      login: "friend",
      admin: true,
      iat: now,
      exp: now + 300,
    });
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_SESSION_SECRET: "session-secret",
      CRABBOX_DEFAULT_ORG: "openclaw",
      FLEET: {
        idFromName: () => "default",
        get: () => {
          throw new Error("admin-claim user token reached coordinator");
        },
      },
    } as unknown as Env;

    const response = await coordinator.fetch(
      new Request("https://example.test/v1/admin/leases", {
        headers: { authorization: `Bearer ${token}` },
      }),
      env,
    );

    expect(response.status).toBe(401);
  });

  it("rejects user tokens signed with the shared automation token", async () => {
    const now = Math.floor(Date.now() / 1000);
    const token = await signedUserToken("shared", {
      typ: "crabbox-user",
      version: 2,
      ownerSource: "github-verified-email",
      owner: "friend@example.com",
      org: "openclaw",
      login: "friend",
      iat: now,
      exp: now + 300,
    });
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_DEFAULT_ORG: "openclaw",
    };

    const auth = await authenticateRequest(
      new Request("https://example.test/v1/whoami", {
        headers: { authorization: `Bearer ${token}` },
      }),
      env,
    );

    expect(auth).toBeUndefined();
  });

  it("requires independent signing material when issuing user tokens", async () => {
    const input = {
      owner: "friend@example.com",
      ownerSource: "github-verified-email" as const,
      org: "openclaw",
      login: "friend",
      githubAccessToken: "github-access-token",
    };

    await expect(issueUserToken({ CRABBOX_SHARED_TOKEN: "shared" }, input)).rejects.toThrow(
      "CRABBOX_SESSION_SECRET is required",
    );
    await expect(
      issueUserToken({ CRABBOX_SHARED_TOKEN: "shared", CRABBOX_SESSION_SECRET: "shared" }, input),
    ).rejects.toThrow("CRABBOX_SESSION_SECRET must differ");
  });

  it.each([
    "/v1/internal/scheduled",
    "/v1//internal/scheduled",
    "/v1///internal/scheduled",
    "//v1/internal/scheduled",
  ])("does not expose internal scheduled maintenance through public fetch: %s", async (path) => {
    const env = {
      CRABBOX_SHARED_TOKEN: "shared",
      CRABBOX_DEFAULT_ORG: "example-org",
      FLEET: {
        idFromName: () => "default",
        get: () => {
          throw new Error("internal maintenance reached coordinator");
        },
      },
    } as unknown as Env;

    const response = await coordinator.fetch(
      new Request(`https://example.test${path}`, {
        method: "POST",
        headers: {
          authorization: "Bearer shared",
          "x-crabbox-internal": "scheduled",
        },
      }),
      env,
    );

    expect(response.status).toBe(404);
  });

  it("does not let caller-supplied Access identity override signed user token identity", async () => {
    const request = new Request("https://example.test/v1/whoami", {
      method: "POST",
      body: "request-body",
      headers: {
        "cf-access-authenticated-user-email": "spoof@example.com",
        "x-crabbox-proxy-secret": "proxy-secret",
        "x-crabbox-internal": "scheduled",
        "x-crabbox-owner": "spoof@example.com",
      },
    });
    const next = requestWithAuthContext(request, {
      authorized: true,
      admin: false,
      auth: "github",
      owner: "friend@example.com",
      org: "openclaw",
      login: "friend",
    });

    expect(next.headers.get("cf-access-authenticated-user-email")).toBeNull();
    expect(next.headers.get("cf-access-jwt-assertion")).toBeNull();
    expect(next.headers.get("x-crabbox-proxy-secret")).toBeNull();
    expect(next.headers.get("x-crabbox-internal")).toBeNull();
    expect(requestOwner(next)).toBe("friend@example.com");
    await expect(next.text()).resolves.toBe("request-body");
  });

  it("redirects browser portal auth routes to the configured public origin", async () => {
    let fleetCalled = false;
    const env = {
      CRABBOX_PUBLIC_URL: "https://broker.example.com",
      FLEET: {
        idFromName: () => "default",
        get: () => {
          fleetCalled = true;
          return { fetch: () => new Response("unexpected", { status: 599 }) };
        },
      },
    } as unknown as Env;

    const login = await coordinator.fetch(
      new Request(
        "https://crabbox-coordinator.steipete.workers.dev/portal/login?returnTo=%2Fportal%2Fleases%2Fcbx_1%2Fvnc",
      ),
      env,
    );
    expect(login.status).toBe(302);
    expect(login.headers.get("location")).toBe(
      "https://broker.example.com/portal/login?returnTo=%2Fportal%2Fleases%2Fcbx_1%2Fvnc",
    );

    const logout = await coordinator.fetch(
      new Request("https://crabbox-coordinator.steipete.workers.dev/portal/logout"),
      env,
    );
    expect(logout.status).toBe(302);
    expect(logout.headers.get("location")).toBe("https://broker.example.com/portal/logout");

    const bootstrap = await coordinator.fetch(
      new Request(
        "https://crabbox-coordinator.steipete.workers.dev/portal/leases/cbx_1/vnc/bootstrap",
        {
          method: "POST",
          headers: { "content-type": "application/x-www-form-urlencoded" },
          body: "ticket=webvnc_view_0123456789abcdef0123456789abcdef",
        },
      ),
      env,
    );
    expect(bootstrap.status).toBe(200);
    expect(bootstrap.headers.get("location")).toBeNull();
    expect(bootstrap.headers.get("content-type")).toBe("text/html; charset=utf-8");
    expect(bootstrap.headers.get("referrer-policy")).toBe("no-referrer");
    expect(bootstrap.headers.get("content-security-policy")).toContain(
      "form-action https://broker.example.com",
    );
    expect(bootstrap.headers.get("cache-control")).toBe("no-store");
    const bootstrapBody = await bootstrap.text();
    expect(bootstrapBody).toContain(
      'action="https://broker.example.com/portal/leases/cbx_1/vnc/bootstrap"',
    );
    expect(bootstrapBody).toContain('value="webvnc_view_0123456789abcdef0123456789abcdef"');
    expect(bootstrapBody).toContain('document.getElementById("webvnc-bootstrap").requestSubmit()');
    expect(fleetCalled).toBe(false);
  });
});

describe("http responses", () => {
  it("does not serialize stack traces from response payloads", async () => {
    const response = json({
      error: new Error("boom\n    at hidden"),
      nested: { stack: "hidden stack" },
    });

    expect(await response.json()).toEqual({
      error: { name: "Error", message: "boom" },
      nested: {},
    });
  });

  it("handles circular arrays while redacting response payloads", async () => {
    const circular: unknown[] = [];
    circular.push(circular);

    const response = json({ circular });

    expect(await response.json()).toEqual({ circular: ["[Circular]"] });
  });

  it("handles self-returning toJSON methods while redacting response payloads", async () => {
    const value = { ok: true, stack: "hidden", toJSON: () => value };

    const response = json({ value });

    expect(await response.json()).toEqual({ value: { ok: true } });
  });

  it("keeps public error messages to the first line", () => {
    expect(errorMessage(new Error("boom\n    at hidden"))).toBe("boom");
  });

  it.each([gcpBillingBody, JSON.stringify(gcpBillingError)])(
    "preserves quoted provider JSON in bounded diagnostics",
    async (body) => {
      const diagnostic = `gcp GET /global/firewalls/crabbox-ssh-8aa5859a: http 403: ${body}`;
      const message = errorMessage(new Error(diagnostic));
      expect(message).toContain(gcpBillingMessage);
      expect(message).toContain('"reason":');
      expect(message).not.toContain("\n");
      expect(message.length).toBeLessThanOrEqual(2048);
      await expect(json({ error: message }).json()).resolves.toEqual({ error: message });
    },
  );

  it("redacts multiline JSON credentials before flattening and bounding diagnostics", () => {
    const secret = "configured-credential".repeat(200);
    const body = JSON.stringify(
      { ...gcpBillingError, token: "reflected-secret", detail: secret, padding: "x".repeat(3000) },
      null,
      2,
    );
    const message = errorMessage(new Error(`provider failed: ${body}`), [secret]);
    expect(message).toContain(gcpBillingMessage);
    expect(message).toContain('"token": "[redacted]"');
    expect(message).toContain('"detail": "[redacted]"');
    expect(message).not.toContain("configured-credential");
    expect(message).toHaveLength(2048);
  });

  it("redacts configured and structured credentials from diagnostics", () => {
    const secrets = ["configured-provider-secret", "longer-configured-provider-secret", undefined];
    const diagnostic = [
      "provider failed",
      "longer-configured-provider-secret",
      "configured-provider-secret",
      "Authorization: Bearer bearer-secret",
      "Authorization: Bearer: colon-bearer-secret",
      "Authorization: Bearer\n folded-bearer-secret",
      "Authorization: Bearer:\r\n folded-colon-bearer-secret",
      "Authorization: Bearer :\r\n spaced-folded-colon-bearer-secret",
      "standalone Bearer   spaced-standalone-secret",
      "standalone Bearer: colon-standalone-secret",
      "standalone Bearer\n folded-standalone-secret",
      "standalone Bearer:\r\n folded-colon-standalone-secret",
      "standalone Bearer :\r\n spaced-folded-colon-standalone-secret",
      "standalone Bearer [redacted]",
      "Proxy-Authorization=Basic basic-secret",
      "refresh_token=refresh-assignment-value",
      "api-secret=api-assignment-value",
      "refreshToken=refresh-camel-assignment-value",
      "idToken=id-camel-assignment-value",
      "secretAccessKey=aws-camel-assignment-value",
      "apiSecret=api-camel-assignment-value",
      "Authorization: Token token-scheme-secret",
      "Proxy-Authorization: Digest digest-scheme-secret",
      'Authorization: Digest username="digest-user", response="digest-response"',
      "Authorization: 1custom digit-scheme-secret",
      "X-API-Key=header-secret",
      "client_secret=plain-secret",
      '{"token":"json-secret\\"escaped-tail-leak","clientSecret":"client-secret","x-api-key":"json-api-secret","accessToken":"access-json-value","refresh_token":"refresh-snake-value\\"refresh-escaped-tail","refreshToken":"refresh-camel-value","refresh-token":"refresh-kebab-value","id_token":"id-snake-value","idToken":"id-camel-value","id-token":"id-kebab-value","secretAccessKey":"aws-camel-value","secret_access_key":"aws-snake-value","secret-access-key":"aws-kebab-value","apiSecret":"api-camel-value","api_secret":"api-snake-value","api-secret":"api-kebab-value","nextToken":"page-2","token_type":"Bearer"}',
      "https://alice:password@example.test/path?api_key=query-secret&refresh_token=query-refresh-token&id_token=query-id-token&secret_access_key=query-aws-secret&api_secret=query-api-secret&x-api-key=query-api-key&authorization=query-authorization&proxy-authorization=query-proxy-authorization&session_token=query-session-token&X-Amz-Signature=signed-secret&X-Goog-Credential=gcp-credential&X-Goog-Signature=gcp-signature&X-Goog-Security-Token=gcp-security-token&region=eu",
      "https://single-userinfo-token@other.example.test/path",
      "https://first-userinfo-value@second-userinfo-value@multi.example.test/path",
      ["-----BEGIN", "PRIVATE KEY-----\nprivate-key-body\n-----END PRIVATE KEY-----"].join(" "),
      "safe suffix",
    ].join("\n");

    const redacted = redactDiagnosticSecrets(diagnostic, secrets);

    for (const secret of [
      "configured-provider-secret",
      "longer-configured-provider-secret",
      "bearer-secret",
      "colon-bearer-secret",
      "folded-bearer-secret",
      "folded-colon-bearer-secret",
      "spaced-folded-colon-bearer-secret",
      "spaced-standalone-secret",
      "colon-standalone-secret",
      "folded-standalone-secret",
      "folded-colon-standalone-secret",
      "spaced-folded-colon-standalone-secret",
      "basic-secret",
      "refresh-assignment-value",
      "api-assignment-value",
      "refresh-camel-assignment-value",
      "id-camel-assignment-value",
      "aws-camel-assignment-value",
      "api-camel-assignment-value",
      "token-scheme-secret",
      "digest-scheme-secret",
      "digest-user",
      "digest-response",
      "digit-scheme-secret",
      "header-secret",
      "plain-secret",
      "json-secret",
      "escaped-tail-leak",
      "client-secret",
      "json-api-secret",
      "access-json-value",
      "refresh-snake-value",
      "refresh-escaped-tail",
      "refresh-camel-value",
      "refresh-kebab-value",
      "id-snake-value",
      "id-camel-value",
      "id-kebab-value",
      "aws-camel-value",
      "aws-snake-value",
      "aws-kebab-value",
      "api-camel-value",
      "api-snake-value",
      "api-kebab-value",
      "alice",
      "password",
      "single-userinfo-token",
      "first-userinfo-value",
      "second-userinfo-value",
      "query-secret",
      "query-refresh-token",
      "query-id-token",
      "query-aws-secret",
      "query-api-secret",
      "query-api-key",
      "query-authorization",
      "query-proxy-authorization",
      "query-session-token",
      "signed-secret",
      "gcp-credential",
      "gcp-signature",
      "gcp-security-token",
      "PRIVATE KEY",
      "private-key-body",
    ]) {
      expect(redacted).not.toContain(secret);
    }
    expect(redacted).toContain("[redacted]");
    expect(redacted).toContain("standalone Bearer [redacted]");
    expect(redacted).toContain("region=eu");
    expect(redacted).toContain('"nextToken":"page-2"');
    expect(redacted).toContain('"token_type":"Bearer"');
    expect(redacted).toContain("multi.example.test/path");
    expect(redacted).toContain("safe suffix");
    expect(redactDiagnosticSecrets(redacted, secrets)).toBe(redacted);
  });

  it.each([
    [
      "compound AWS environment name",
      "bootstrap failed: AWS_SECRET_ACCESS_KEY=aws-secret-value",
      "aws-secret-value",
    ],
    [
      "compound GitHub environment name",
      "sh: GITHUB_TOKEN=github-secret-value: not found",
      "github-secret-value",
    ],
    [
      "auth-key environment name",
      "export TAILSCALE_AUTHKEY=auth-secret-value",
      "auth-secret-value",
    ],
    ["cookie assignment", 'COOKIE="cookie secret value"', "cookie secret value"],
    [
      "Set-Cookie header",
      'Set-Cookie: sid="quoted-cookie-secret"; HttpOnly',
      "quoted-cookie-secret",
    ],
    [
      "multi-pair Cookie header",
      "Cookie: theme=light; sid=later-cookie-secret",
      "later-cookie-secret",
    ],
    [
      "AWS security-token header",
      "x-amz-security-token: security-token-secret",
      "security-token-secret",
    ],
    ["camel-case API token", "apiToken: api-token-secret", "api-token-secret"],
    ["double-quoted assignment", 'GITHUB_TOKEN="github quoted secret"', "github quoted secret"],
    ["single-quoted assignment", "DB_PASSWORD='database quoted secret'", "database quoted secret"],
    ["mixed shell assignment", "DB_PASSWORD=prefix'secret middle'suffix", "secret middle"],
    ["adjacent shell segments", "TOKEN=''actual-secret", "actual-secret"],
  ])("redacts %s", (_label, diagnostic, secret) => {
    const redacted = redactDiagnosticSecrets(diagnostic);
    expect(redacted).not.toContain(secret);
    expect(redacted).toContain("[redacted]");
    expect(redactDiagnosticSecrets(redacted)).toBe(redacted);
  });

  it("bounds structured credentials without hiding diagnostic context", () => {
    expect(redactDiagnosticSecrets('env "DB_PASSWORD=correct horse" command')).toBe(
      'env "DB_PASSWORD=[redacted]" command',
    );
    expect(redactDiagnosticSecrets("env 'GITHUB_TOKEN='ghp_secret command")).toBe(
      "env 'GITHUB_TOKEN='[redacted] command",
    );
    expect(redactDiagnosticSecrets('GITHUB_TOKEN="line-secret\nnext diagnostic remains')).toBe(
      "GITHUB_TOKEN=[redacted]\nnext diagnostic remains",
    );
    expect(
      redactDiagnosticSecrets("DB_PASSWORD=prefix'correct horse\nnext diagnostic remains"),
    ).toBe("DB_PASSWORD=[redacted]\nnext diagnostic remains");
    expect(redactDiagnosticSecrets("DB_PASSWORD=line-secret\\\ncontinued-secret remains")).toBe(
      "DB_PASSWORD=[redacted] remains",
    );
  });

  it("redacts an unquoted shell continuation as one assignment value", () => {
    expect(redactDiagnosticSecrets("GITHUB_TOKEN=\\\nghp_actual_secret requestId=useful")).toBe(
      "GITHUB_TOKEN=[redacted] requestId=useful",
    );
  });

  it("redacts quoted assignments that close across diagnostic lines", () => {
    expect(
      redactDiagnosticSecrets("DB_PASSWORD='first-secret\nsecond-secret'\nnext diagnostic remains"),
    ).toBe("DB_PASSWORD=[redacted]\nnext diagnostic remains");
    expect(redactDiagnosticSecrets('env "DB_PASSWORD=first-secret\nsecond-secret" command')).toBe(
      'env "DB_PASSWORD=[redacted]" command',
    );
    expect(redactDiagnosticSecrets('env "prefix\nDB_PASSWORD=correct horse" command')).toBe(
      'env "prefix\nDB_PASSWORD=[redacted]" command',
    );
  });

  it("redacts balanced structured environment values through internal whitespace", () => {
    expect(
      redactDiagnosticSecrets(
        'GOOGLE_CREDENTIALS={"type":"service_account", "private_key":"structured-secret"} requestId=useful',
      ),
    ).toBe("GOOGLE_CREDENTIALS=[redacted] requestId=useful");
  });

  it("recognizes strong credential components before an environment-name suffix", () => {
    expect(redactDiagnosticSecrets("SECRET_KEY_BASE=rails-secret requestId=useful")).toBe(
      "SECRET_KEY_BASE=[redacted] requestId=useful",
    );
  });

  it.each([
    ["Cookie", "Cookie: sid=first-cookie;\r\n private=second-cookie"],
    ["AWS security token", "x-amz-security-token: first-token\n second-token"],
  ])("redacts folded %s headers without consuming the next diagnostic", (_label, header) => {
    const redacted = redactDiagnosticSecrets(`${header}\nnext diagnostic remains`);
    expect(redacted).toBe(
      `${header.slice(0, header.indexOf(":"))}: [redacted]\nnext diagnostic remains`,
    );
  });

  it("redacts every equals-form cookie pair without hiding later context", () => {
    expect(redactDiagnosticSecrets("Cookie=theme=light; sid=session-secret requestId=useful")).toBe(
      "Cookie=[redacted] requestId=useful",
    );
    expect(
      redactDiagnosticSecrets("Cookie=theme=light ; sid=spaced-session-secret requestId=useful"),
    ).toBe("Cookie=[redacted] requestId=useful");
    expect(redactDiagnosticSecrets("worker's Cookie: marker=abc'; session=apostrophe-secret")).toBe(
      "worker's Cookie: [redacted]",
    );
    expect(
      redactDiagnosticSecrets("Set-Cookie=safe=1; session=set-cookie-secret requestId=useful"),
    ).toBe("Set-Cookie=[redacted] requestId=useful");
  });

  it.each([
    [
      "flag assignment",
      "docker --env=AWS_SECRET_ACCESS_KEY=flag-secret requestId=useful",
      "docker --env=AWS_SECRET_ACCESS_KEY=[redacted] requestId=useful",
    ],
    [
      "colon prefix",
      "env:AWS_SECRET_ACCESS_KEY=colon-secret requestId=useful",
      "env:AWS_SECRET_ACCESS_KEY=[redacted] requestId=useful",
    ],
    [
      "ambiguous comma value",
      "AWS_SECRET_ACCESS_KEY=comma-secret,region=eu",
      "AWS_SECRET_ACCESS_KEY=[redacted]",
    ],
    [
      "semicolon context",
      "AWS_SECRET_ACCESS_KEY=semicolon-secret;requestId=useful",
      "AWS_SECRET_ACCESS_KEY=[redacted]",
    ],
    [
      "query assignment",
      "https://example.test/p?AWS_SECRET_ACCESS_KEY=query-secret&region=eu",
      "https://example.test/p?AWS_SECRET_ACCESS_KEY=[redacted]&region=eu",
    ],
    [
      "leading underscore name",
      "_SERVICE_TOKEN=leading-secret requestId=useful",
      "_SERVICE_TOKEN=[redacted] requestId=useful",
    ],
    [
      "repeated underscore name",
      "DATABASE__PASSWORD=nested-secret requestId=useful",
      "DATABASE__PASSWORD=[redacted] requestId=useful",
    ],
    [
      "process.env qualifier",
      "process.env.AWS_SECRET_ACCESS_KEY=qualified-secret requestId=useful",
      "process.env.AWS_SECRET_ACCESS_KEY=[redacted] requestId=useful",
    ],
    [
      "env qualifier",
      "env.GITHUB_TOKEN=qualified-token requestId=useful",
      "env.GITHUB_TOKEN=[redacted] requestId=useful",
    ],
  ])("bounds a compound environment %s", (_label, diagnostic, expected) => {
    expect(redactDiagnosticSecrets(diagnostic)).toBe(expected);
  });

  it("fails closed on assignment-like text inside a comma-bearing credential", () => {
    expect(redactDiagnosticSecrets("AWS_SECRET_ACCESS_KEY=,region=eu")).toBe(
      "AWS_SECRET_ACCESS_KEY=[redacted]",
    );
    expect(redactDiagnosticSecrets("DB_PASSWORD=prefix,part=secret")).toBe(
      "DB_PASSWORD=[redacted]",
    );
  });

  it("fails closed on punctuation-bearing environment values", () => {
    expect(redactDiagnosticSecrets("DB_PASSWORD=abc;def requestId=useful")).toBe(
      "DB_PASSWORD=[redacted] requestId=useful",
    );
    expect(redactDiagnosticSecrets("DB_PASSWORD=abc&def requestId=useful")).toBe(
      "DB_PASSWORD=[redacted] requestId=useful",
    );
  });

  it("fails closed on ambiguous spaced equals-form assignments", () => {
    expect(redactDiagnosticSecrets("TOKEN= requestId=useful")).toBe("TOKEN= [redacted]");
    expect(redactDiagnosticSecrets("TOKEN= top-secret requestId=useful")).toBe(
      "TOKEN= [redacted] requestId=useful",
    );
    expect(redactDiagnosticSecrets("AWS_SECRET_ACCESS_KEY = aws-secret requestId=useful")).toBe(
      "AWS_SECRET_ACCESS_KEY = [redacted] requestId=useful",
    );
  });

  it("stops a whole quoted assignment at compact structured punctuation", () => {
    expect(redactDiagnosticSecrets('{"message":"DB_PASSWORD=secret","requestId":"useful"}')).toBe(
      '{"message":"DB_PASSWORD=[redacted]","requestId":"useful"}',
    );
  });

  it("rescans a shared separator for nested environment assignments", () => {
    expect(
      redactDiagnosticSecrets("env=AWS_SECRET_ACCESS_KEY=nested-secret requestId=useful"),
    ).toBe("env=AWS_SECRET_ACCESS_KEY=[redacted] requestId=useful");
  });

  it("bounds header and colon-form fields embedded in structured strings", () => {
    expect(
      redactDiagnosticSecrets('{"message":"Cookie: sid=cookie-secret","requestId":"useful"}'),
    ).toBe('{"message":"Cookie: [redacted]","requestId":"useful"}');
    expect(redactDiagnosticSecrets('{"message":"apiToken: api-secret","requestId":"useful"}')).toBe(
      '{"message":"apiToken: [redacted]","requestId":"useful"}',
    );
    expect(
      redactDiagnosticSecrets(
        '{"message":"upstream Cookie: sid=prefixed-cookie-secret","requestId":"useful"}',
      ),
    ).toBe('{"message":"upstream Cookie: [redacted]","requestId":"useful"}');
    expect(
      redactDiagnosticSecrets(
        '{"message":"upstream x-api-key: prefixed-api-secret","requestId":"useful"}',
      ),
    ).toBe('{"message":"upstream x-api-key: [redacted]","requestId":"useful"}');
  });

  it("uses JSON and query bounds for newly recognized credential fields", () => {
    expect(
      redactDiagnosticSecrets(
        '{"set-cookie":["sid=array-secret; HttpOnly","csrf=second-secret"],"requestId":"useful"}',
      ),
    ).toBe('{"set-cookie":["[redacted]","[redacted]"],"requestId":"useful"}');
    expect(redactDiagnosticSecrets('{"set-cookie":["unterminated-array-secret"')).toBe(
      '{"set-cookie":["[redacted]"',
    );
    expect(
      redactDiagnosticSecrets('{"Set-Cookie":["sid=capitalized-array-secret"],"region":"eu"}'),
    ).toBe('{"Set-Cookie":["[redacted]"],"region":"eu"}');
    expect(
      redactDiagnosticSecrets(
        '{"cookie":"json-cookie-secret","apiToken":"json-api-secret","requestId":"useful"}',
      ),
    ).toBe('{"cookie":"[redacted]","apiToken":"[redacted]","requestId":"useful"}');
    expect(
      redactDiagnosticSecrets(
        "https://host.example.test/p?api_token=query-api-secret&cookie=query-cookie-secret&region=eu",
      ),
    ).toBe("https://host.example.test/p?api_token=[redacted]&cookie=[redacted]&region=eu");
  });

  it("leaves operational assignment context readable", () => {
    for (const diagnostic of [
      "region=eu-central-1",
      "requestId=req-123",
      "retry_count=3",
      "instance-type=c7a.4xlarge",
      "token_type=Bearer_placeholder",
    ]) {
      expect(redactDiagnosticSecrets(diagnostic)).toBe(diagnostic);
    }
  });

  it("preserves already-redacted and non-userinfo URL at-signs", () => {
    const value =
      "http://<redacted>@broker.example.test https://[redacted]@api.example.test https://host.example.test?email=alice@example.test https://host.example.test#realm@tenant";
    expect(redactDiagnosticSecrets(value, ["redacted"])).toBe(value);
  });

  it("removes whole exact secrets that contain structured credentials", () => {
    for (const [value, secret, expected] of [
      ["prefix Bearer opaque-suffix", "prefix Bearer opaque-suffix", "[redacted]"],
      ["abc?token=xyz", "abc?token=xyz", "[redacted]"],
      ["?token=xyz&supersecretSuffix", "token=xyz&supersecretSuffix", "?[redacted]"],
    ]) {
      expect(redactDiagnosticSecrets(value, [secret])).toBe(expected);
    }
  });

  it("stabilizes structural boundaries created by exact redaction", () => {
    const secrets = ["refresh_token"];
    const redacted = redactDiagnosticSecrets('refresh_tokenBearer b?token=""', secrets);
    expect(redacted).not.toContain("Bearer b");
    expect(redactDiagnosticSecrets(redacted, secrets)).toBe(redacted);
  });

  it("redacts structured values before overlapping exact secrets", () => {
    const redacted = redactDiagnosticSecrets(
      '{"refresh_token":"upstream-minted-value","region":"iad"}',
      ["refresh_token"],
    );
    expect(redacted).not.toContain("upstream-minted-value");
    expect(redacted).toContain("region");
  });

  it("redacts exact secrets that overlap an existing marker", () => {
    for (const [value, secrets] of [
      ["[redacted]suffix route=iad", ["[redacted]suffix"]],
      ["prefix[redacted]suffix route=iad", ["redacted]suffix"]],
      ["[redacted]suffix route=iad", ["redacted", "acted]suffix"]],
      ["triggersuffix route=iad", ["trigger", "redacted]suffix"]],
    ] as const) {
      const redacted = redactDiagnosticSecrets(value, secrets);
      expect(redacted).not.toContain("suffix");
      expect(redacted).toContain("route=iad");
      expect(redacted).not.toContain("[[redacted]");
      expect(redacted).not.toContain("[red[redacted]");
      expect(redactDiagnosticSecrets(redacted, secrets)).toBe(redacted);
    }
  });

  it("fails closed when redaction does not converge within its pass limit", () => {
    const value = "trigger" + "x".repeat(72);
    expect(redactDiagnosticSecrets(value, ["trigger", "redacted]x"])).toBe("[redacted]");
  });

  it("redacts unterminated secret JSON values", () => {
    for (const diagnostic of [
      '{"refresh_token":"unterminated-refresh-value',
      ['{"refresh_token":"dangling-backslash-refresh-value', "\\"].join(""),
    ]) {
      expect(redactDiagnosticSecrets(diagnostic)).not.toContain("refresh-value");
    }
  });

  it("redacts punctuation-bearing credential suffixes while preserving context", () => {
    for (const separator of [",", ";", "'", "}", "&", "#", "?", '\\"']) {
      const credential = `prefix${separator}secret-suffix`;
      expect(redactDiagnosticSecrets(`Authorization: Bearer ${credential} route=iad`)).toBe(
        "Authorization: [redacted] route=iad",
      );
      expect(redactDiagnosticSecrets(`upstream Bearer ${credential} request=retry`)).toBe(
        "upstream Bearer [redacted] request=retry",
      );
    }
    expect(redactDiagnosticSecrets("provider:Authorization: Bearer prefix}secret route=iad")).toBe(
      "provider:Authorization: [redacted] route=iad",
    );
  });
});

async function signedUserToken(secret: string, payload: Record<string, unknown>): Promise<string> {
  const encoder = new TextEncoder();
  const encodedPayload = base64URL(encoder.encode(JSON.stringify(payload)));
  const key = await crypto.subtle.importKey(
    "raw",
    encoder.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const signature = await crypto.subtle.sign("HMAC", key, encoder.encode(encodedPayload));
  return `cbxu_${encodedPayload}.${base64URL(new Uint8Array(signature))}`;
}

async function accessJwt(input: {
  kid: string;
  aud: string;
  iss: string;
  email?: string;
  clientID?: string;
}): Promise<{ jwt: string; publicJwk: JsonWebKey & { kid: string } }> {
  const keyPair = (await crypto.subtle.generateKey(
    {
      name: "RSASSA-PKCS1-v1_5",
      modulusLength: 2048,
      publicExponent: new Uint8Array([1, 0, 1]),
      hash: "SHA-256",
    },
    true,
    ["sign", "verify"],
  )) as CryptoKeyPair;
  const publicJwk = (await crypto.subtle.exportKey("jwk", keyPair.publicKey)) as JsonWebKey & {
    kid: string;
  };
  publicJwk.kid = input.kid;
  publicJwk.alg = "RS256";
  publicJwk.use = "sig";
  const now = Math.floor(Date.now() / 1000);
  const header = base64URL(
    new TextEncoder().encode(JSON.stringify({ alg: "RS256", kid: input.kid, typ: "JWT" })),
  );
  const payload = base64URL(
    new TextEncoder().encode(
      JSON.stringify({
        aud: input.aud,
        email: input.email,
        common_name: input.clientID,
        exp: now + 300,
        iat: now,
        iss: input.iss,
        sub: "access-subject",
      }),
    ),
  );
  const signature = await crypto.subtle.sign(
    "RSASSA-PKCS1-v1_5",
    keyPair.privateKey,
    new TextEncoder().encode(`${header}.${payload}`),
  );
  return { jwt: `${header}.${payload}.${base64URL(new Uint8Array(signature))}`, publicJwk };
}

function accessJwtShape(kid: string): string {
  return `${encodeAccessJwtPart({ alg: "RS256", kid, typ: "JWT" })}.${encodeAccessJwtPart({})}.signature`;
}

function encodeAccessJwtPart(value: object): string {
  return base64URL(new TextEncoder().encode(JSON.stringify(value)));
}

it("scrubs nested credential values and numeric tokens while preserving adjacent fields", () => {
  const source =
    '{"credentials":{"inner":["private",{"deeper":"value"}]},"token":12345,"status":"ready"}';
  const output = redactDiagnosticSecrets(source);
  expect(output).not.toContain("private");
  expect(output).not.toContain("deeper");
  expect(output).not.toContain("12345");
  expect(output).toContain('"status":"ready"');
  expect(redactDiagnosticSecrets(output)).toBe(output);
});

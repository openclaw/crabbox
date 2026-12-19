import {
  authenticatePortalTokenForRevocation,
  authenticateUserTokenForRevocation,
  authenticateRequest,
  poolMetricsAuthorized,
  poolMetricsGrant,
  requestWithAdminGrantVersion,
  requestWithAuthContext,
  requestWithoutTrustedHeaders,
  type AuthContext,
  type AuthRequestContext,
} from "./auth";
import { codeProxyRequestBodyBytes, isIsolatedCodeRequest } from "./code-origin";
import { cookieValue, portalSessionCookieName } from "./cookies";
import { GitHubTransientError } from "./github-request";
import { bearerToken, json, pathParts, readBoundedRequestText } from "./http";
import { validRegisteredLeaseID } from "./lease-state";
import { InvalidOrgLabelError, orgKeyForLabel } from "./org-identity";
import {
  coordinatorOriginStatus,
  deviceTokenRouteAllowed,
  isDeviceManagementRequest,
  isDeviceTokenRequest,
  isPairingExchangeRequest,
  isPairingGrantRequest,
  pairingRequestBodyBytes,
} from "./pairing";
import { withRunTiming } from "./run-timing";
import {
  runtimeAdapterProxyPath,
  runtimeAdapterRelayMethodAllowed,
  validRuntimeAdapterID,
} from "./runtime-adapter-relay";
import { serveDisabledResponse, serveBodyLimit } from "./serve";
import { hostCredentialRequest, hostCredentialRouteAllowed } from "./ssh-host-auth";
import { timingSafeEqual } from "./timing-safe";
import type { Env } from "./types";

export type CoordinatorFetch = (request: Request) => Promise<Response>;
export type PreparedCoordinatorRequest =
  | { response: Response; authenticated: false }
  | {
      request: Request;
      authenticated: boolean;
      bodyLimit?: number;
      scopedAdapterRelease?: true;
    };

export function coordinatorFleetResponse(
  prepared: Extract<PreparedCoordinatorRequest, { request: Request }>,
  response: Response,
): Response {
  // A scoped miss also covers an older Fleet without the internal route.
  // The CLI retries a typed mismatch and treats 404 as completed cleanup.
  if (prepared.scopedAdapterRelease && response.status === 404)
    return json({ error: "runtime_adapter_delete_completion_mismatch" }, { status: 409 });
  return response;
}

export async function routeCoordinatorRequest(
  request: Request,
  env: Env,
  fleetFetch: CoordinatorFetch,
  authContext: AuthRequestContext = {},
): Promise<Response> {
  return withRunTiming(request, "coordinator", async () => {
    const prepared = await prepareCoordinatorRequest(request, env, authContext, fleetFetch);
    if ("response" in prepared) return prepared.response;
    return coordinatorFleetResponse(prepared, await fleetFetch(prepared.request));
  });
}

async function readFleetVersion(fetchFleet: CoordinatorFetch) {
  // Never forward client headers, cookies, query parameters or credentials.
  // During cutover an older Fleet may be missing metadata or resetting.
  const response = await fetchFleet(new Request("https://crabbox.internal/v1/health"));
  if (!response.ok) return null;
  const result = await response.json<{
    ok?: boolean;
    fleet?: string;
    version?: { id?: string; tag?: string };
  }>();
  const version = result?.version;
  if (
    result?.ok !== true ||
    result.fleet !== "default" ||
    typeof version?.id !== "string" ||
    typeof version.tag !== "string"
  )
    return null;
  return { id: version.id, tag: version.tag };
}

export async function prepareCoordinatorRequest(
  request: Request,
  env: Env,
  authContext: AuthRequestContext = {},
  fleetFetch?: CoordinatorFetch,
): Promise<PreparedCoordinatorRequest> {
  const url = new URL(request.url);
  // Only this dispatch can produce the internal read. Never forward caller
  // identity headers or pass a metrics token through normal authentication.
  const path = pathParts(request).join("/");
  if (path === "v1/internal/pool-metrics" || path === "v1/metrics/pools") {
    if (
      request.method !== "GET" ||
      url.href !== url.origin + "/v1/metrics/pools" ||
      !env.CRABBOX_POOL_METRICS_ACCESS_JSON
    ) {
      return { response: json({ error: "not_found" }, { status: 404 }), authenticated: false };
    }
    // Access may mirror its assertion in a cookie. Accept only that exact copy.
    // The signed header remains mandatory and neither value reaches the fleet.
    const cookie = request.headers.get("cookie");
    const jwt = request.headers.get("cf-access-jwt-assertion");
    if (
      request.headers.has("authorization") ||
      (cookie !== null && (!jwt || !timingSafeEqual(cookie, `CF_Authorization=${jwt}`))) ||
      request.headers.has("upgrade") ||
      !(await poolMetricsAuthorized(request, env))
    ) {
      return {
        response: json({ error: "metrics_forbidden" }, { status: 403 }),
        authenticated: false,
      };
    }
    return {
      request: new Request("https://crabbox.internal/v1/internal/pool-metrics"),
      authenticated: true,
    };
  }
  // Reserve scoped bearers before public, ticket, and fallback authentication.
  // Invalid configuration must never turn either into a broader credential.
  const adapterScope = runtimeAdapterScopedAuthorization(request.headers.get("authorization"), env);
  // Reserve the upload before any fallback identity, including tickets and admins.
  if (/^v1\/adapters\/[^/]+\/snapshot$/.test(path)) {
    const generation = request.headers.get("x-crabbox-pool-generation") ?? "";
    if (
      adapterScope !== "connector" ||
      !/^[a-f0-9]{32}$/.test(generation) ||
      !runtimeAdapterScopedAuth(request, env, url, adapterScope) ||
      !poolMetricsGrant(env)
    ) {
      return {
        response: json({ error: "adapter_connector_scope_forbidden" }, { status: 403 }),
        authenticated: false,
      };
    }
    // Finish the bounded read before dispatch so a slow sender cannot occupy Fleet.
    try {
      const body = await readBoundedRequestText(request, 16384, "pool snapshot");
      // Node prepares request metadata first and attaches the bounded body afterwards.
      return {
        request: new Request("https://crabbox.internal/v1/internal/pool-metrics", {
          method: "POST",
          headers: { "x-crabbox-pool-generation": generation },
          ...(body === undefined ? {} : { body }),
        }),
        authenticated: true,
        bodyLimit: 16384,
      };
    } catch (error) {
      return {
        response: json(
          { error: "invalid_snapshot" },
          { status: error instanceof RangeError ? 413 : 400 },
        ),
        authenticated: false,
      };
    }
  }
  if (adapterScope) {
    const auth = runtimeAdapterScopedAuth(request, env, url, adapterScope);
    if (!auth) {
      return {
        response: json({ error: `adapter_${adapterScope}_scope_forbidden` }, { status: 403 }),
        authenticated: false,
      };
    }
    const clean = requestWithoutCoordinatorAuthContext(request);
    const headers = new Headers(clean.headers);
    headers.delete("authorization");
    headers.delete("cookie");
    const trustedHeader = env.CRABBOX_TRUSTED_USER_HEADER?.trim().toLowerCase();
    for (const name of headers.keys()) {
      if (name === trustedHeader) headers.delete(name);
    }
    let forwarded = new Request(clean, { headers });
    if (auth.runtimeAdapterLifecycleID) {
      // Older Fleets cannot enforce this scope. A new internal-only route makes
      // mixed-version deployments fail closed instead of granting ordinary lease access.
      url.pathname = url.pathname.replace("/v1/leases/", "/v1/internal/adapter-lifecycle/leases/");
      forwarded = new Request(url, forwarded);
    }
    return authenticatedCoordinatorRequest(forwarded, auth, env);
  }
  // Host credentials never enter user/admin authentication, including proxy fallback.
  if (hostCredentialRequest(request)) {
    if (!hostCredentialRouteAllowed(request))
      return {
        response: json({ error: "host_scope_forbidden" }, { status: 403 }),
        authenticated: false,
      };
    return {
      request: requestWithoutCoordinatorAuthContext(request),
      authenticated: false,
      bodyLimit: serveBodyLimit,
    };
  }
  if (request.method === "GET" && url.pathname === "/v1/health") {
    // Ordinary health checks stay at the edge. Probe the actual Fleet only
    // for a deployment check that has reached the requested Worker build.
    const tag = env.CF_VERSION_METADATA?.tag;
    const probe =
      fleetFetch && tag && /^[0-9a-f]{40}$/.test(tag) && url.searchParams.get("deployment") === tag;
    return {
      response: json(
        {
          ok: true,
          service: "crabbox-coordinator",
          ...(env.CF_VERSION_METADATA
            ? { version: { id: env.CF_VERSION_METADATA.id, tag: env.CF_VERSION_METADATA.tag } }
            : {}),
          ...(probe ? { fleetVersion: await readFleetVersion(fleetFetch) } : {}),
        },
        { headers: { "cache-control": "no-store" } },
      ),
      authenticated: false,
    };
  }
  if (request.method === "GET" && url.pathname === "/") {
    return {
      response: new Response(null, { status: 302, headers: { location: "/portal" } }),
      authenticated: false,
    };
  }
  const isolatedCode = await isIsolatedCodeRequest(request, env);
  const canonicalPortal = await canonicalPortalRedirect(request, env, url, isolatedCode);
  if (canonicalPortal) {
    return { response: canonicalPortal, authenticated: false };
  }
  if (url.pathname.startsWith("/v1/auth/")) {
    return { request: requestWithoutTrustedHeaders(request), authenticated: false };
  }
  if (url.pathname === "/portal/login") {
    return { request: requestWithoutTrustedHeaders(request), authenticated: false };
  }
  if (
    request.method === "GET" &&
    url.pathname === "/v1/native-vnc/handoff" &&
    request.headers.get("upgrade")?.toLowerCase() === "websocket"
  ) {
    return { request: requestWithoutTrustedHeaders(request), authenticated: false };
  }
  const route = pathParts(request);
  if (route[0] === "v1" && route[1] === "internal") {
    return {
      response: json({ error: "not_found" }, { status: 404 }),
      authenticated: false,
    };
  }
  const deviceTokenRequest =
    isDeviceTokenRequest(request) && !configuredCoordinatorBearer(request, env);
  if (isPairingExchangeRequest(request) || deviceTokenRequest) {
    const origin = coordinatorOriginStatus(request, env, true);
    if (origin === "unavailable") {
      return {
        response: json({ error: "pairing_unavailable" }, { status: 503 }),
        authenticated: false,
      };
    }
    if (origin === "forbidden") {
      return {
        response: json({ error: "coordinator_origin_forbidden" }, { status: 403 }),
        authenticated: false,
      };
    }
    if (deviceTokenRequest && !deviceTokenRouteAllowed(request)) {
      return {
        response: json({ error: "device_scope_forbidden" }, { status: 403 }),
        authenticated: false,
      };
    }
    return {
      request: requestWithoutCoordinatorAuthContext(request),
      authenticated: false,
      ...(isPairingExchangeRequest(request) ? { bodyLimit: pairingRequestBodyBytes } : {}),
    };
  }
  if (isolatedCode) {
    return {
      request: requestWithoutTrustedHeaders(request),
      authenticated: false,
      bodyLimit: codeProxyRequestBodyBytes,
    };
  }
  if (
    request.method === "GET" &&
    request.headers.get("upgrade")?.toLowerCase() === "websocket" &&
    (/^\/v1\/leases\/[^/]+\/webvnc\/agent$/.test(url.pathname) ||
      /^\/v1\/leases\/[^/]+\/code\/agent$/.test(url.pathname) ||
      /^\/v1\/leases\/[^/]+\/egress\/(?:host|client)$/.test(url.pathname) ||
      /^\/v1\/adapters\/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\/agent$/.test(url.pathname))
  ) {
    return { request: requestWithoutTrustedHeaders(request), authenticated: false };
  }
  const runtimeAdapterAuth = runtimeAdapterServiceAuth(request, env, route);
  if (runtimeAdapterAuth) {
    return await authenticatedCoordinatorRequest(
      requestWithoutTrustedHeaders(request),
      runtimeAdapterAuth,
      env,
    );
  }
  const runtimeAdapterPath = runtimeAdapterProxyPath(route);
  if (
    env.CRABBOX_WORKSPACE_AWS_PRIVATE?.trim() === "1" &&
    runtimeAdapterPath &&
    runtimeAdapterRelayMethodAllowed(request.method, runtimeAdapterPath)
  ) {
    return {
      response: json({ error: "unauthorized" }, { status: 401 }),
      authenticated: false,
    };
  }
  const portal = url.pathname.startsWith("/portal");
  const browserSessionRequest =
    isPairingGrantRequest(request) || isDeviceManagementRequest(request);
  if ((portal || browserSessionRequest) && !portalCookieRequestIntentAllowed(request, env, url)) {
    return {
      response: json({ error: "portal_request_origin_forbidden" }, { status: 403 }),
      authenticated: false,
    };
  }
  if (isWebVNCViewerBootstrap(request, url) || isWebVNCViewerSessionRequest(request, url)) {
    return {
      request: await requestWithAdminGrantVersion(
        requestWithoutCoordinatorAuthContext(request),
        env,
      ),
      authenticated: false,
    };
  }
  const authRequest = portal || browserSessionRequest ? requestWithPortalCookie(request) : request;
  const portalCookieToken =
    (portal || browserSessionRequest) && !request.headers.has("authorization")
      ? cookieValue(request.headers.get("cookie") ?? "", portalSessionCookieName)
      : undefined;
  const portalLogoutToken =
    portal &&
    request.method === "POST" &&
    url.pathname === "/portal/logout" &&
    !request.headers.has("authorization")
      ? portalCookieToken
      : undefined;
  let auth: AuthContext | undefined;
  try {
    if (portalLogoutToken) {
      auth =
        (await authenticatePortalTokenForRevocation(portalLogoutToken, env)) ??
        (await authenticateUserTokenForRevocation(portalLogoutToken, env));
    } else {
      auth = await authenticateRequest(authRequest, env, authContext, portalCookieToken);
    }
  } catch (error) {
    if (!(error instanceof GitHubTransientError)) throw error;
    return {
      response: json(
        {
          error: "github_verification_unavailable",
          message: "Couldn't verify your GitHub membership. Please try again shortly.",
        },
        // A 5xx on a mutation can tell existing clients the operation may have committed.
        { status: request.method === "GET" || request.method === "HEAD" ? 503 : 424 },
      ),
      authenticated: false,
    };
  }
  if (!auth?.authorized) {
    if (portal && request.method === "GET" && request.headers.get("upgrade") !== "websocket") {
      const login = new URL("/portal/login", url.origin);
      login.searchParams.set("returnTo", `${url.pathname}${url.search}`);
      return {
        response: new Response(null, {
          status: 302,
          headers: { location: login.pathname + login.search },
        }),
        authenticated: false,
      };
    }
    return {
      response: json({ error: "unauthorized" }, { status: 401 }),
      authenticated: false,
    };
  }
  return await authenticatedCoordinatorRequest(authRequest, auth, env);
}

async function authenticatedCoordinatorRequest(
  request: Request,
  auth: AuthContext,
  env: Env,
): Promise<PreparedCoordinatorRequest> {
  try {
    if (auth.org) {
      orgKeyForLabel(auth.org);
    }
  } catch (error) {
    if (!(error instanceof InvalidOrgLabelError)) {
      throw error;
    }
    return {
      response: json({ error: "invalid_org_identity", message: error.message }, { status: 503 }),
      authenticated: false,
    };
  }
  const serveRoute = new URL(request.url).pathname.startsWith("/v1/serve/");
  const relayRoute = /^\/v1\/serve\/(?:relay\/[^/]+\/(?:agent|client)|leases\/[^/]+\/relay)$/.test(
    new URL(request.url).pathname,
  );
  // Relay admission is bound to its provider and current principals in Fleet.
  const disabled = serveRoute && !relayRoute ? serveDisabledResponse(env, auth.owner) : undefined;
  if (disabled)
    return {
      response: /\/v1\/serve\/(?:relay\/|leases\/[^/]+\/relay$)/.test(new URL(request.url).pathname)
        ? json({ error: "serve_relay_not_allowed" }, { status: 403 })
        : disabled,
      authenticated: false,
    };
  return {
    request: await requestWithAdminGrantVersion(requestWithAuthContext(request, auth), env),
    authenticated: true,
    ...(serveRoute ? { bodyLimit: serveBodyLimit } : {}),
    ...(auth.runtimeAdapterLifecycleID && request.method === "POST"
      ? { scopedAdapterRelease: true }
      : {}),
  };
}

function portalCookieRequestIntentAllowed(request: Request, env: Env, url: URL): boolean {
  if (request.headers.get("authorization")) return true;
  const cookie = request.headers.get("cookie") ?? "";
  if (
    !cookieValue(cookie, portalSessionCookieName) &&
    !cookieValue(cookie, "crabbox_webvnc_session")
  ) {
    return true;
  }
  const method = request.method.toUpperCase();
  const websocket =
    method === "GET" && request.headers.get("upgrade")?.toLowerCase() === "websocket";
  if (!websocket && (method === "GET" || method === "HEAD" || method === "OPTIONS")) return true;
  const origin = request.headers.get("origin")?.trim();
  if (!origin) return false;
  try {
    const trustedOrigin = env.CRABBOX_PUBLIC_URL
      ? new URL(env.CRABBOX_PUBLIC_URL).origin
      : url.origin;
    return url.origin === trustedOrigin && new URL(origin).origin === trustedOrigin;
  } catch {
    return false;
  }
}

function isWebVNCViewerBootstrap(request: Request, url: URL): boolean {
  return (
    request.method.toUpperCase() === "POST" &&
    /^\/portal\/leases\/[^/]+\/vnc\/bootstrap$/.test(url.pathname)
  );
}

function isWebVNCViewerSessionRequest(request: Request, url: URL): boolean {
  if (request.headers.has("authorization")) {
    return false;
  }
  const session = cookieValue(request.headers.get("cookie") ?? "", "crabbox_webvnc_session");
  return (
    /^webvnc_session_[a-f0-9]{32}$/.test(session) &&
    /^\/portal\/leases\/[^/]+\/vnc(?:\/(?:status|control|theme|handoff|viewer))?$/.test(
      url.pathname,
    )
  );
}

function requestWithoutCoordinatorAuthContext(request: Request): Request {
  const clean = requestWithoutTrustedHeaders(request);
  const headers = new Headers(clean.headers);
  for (const name of [
    "x-crabbox-auth",
    "x-crabbox-admin",
    "x-crabbox-owner",
    "x-crabbox-org",
    "x-crabbox-github-login",
    "x-crabbox-token-expires-at",
  ]) {
    headers.delete(name);
  }
  return new Request(clean, { headers });
}

function runtimeAdapterServiceAuth(
  request: Request,
  env: Pick<
    Env,
    | "CRABBOX_RUNTIME_ADAPTER_TOKEN"
    | "CRABBOX_RUNTIME_ADAPTER_OWNER"
    | "CRABBOX_RUNTIME_ADAPTER_ORG"
    | "CRABBOX_DEFAULT_ORG"
  >,
  route: string[],
): AuthContext | undefined {
  const path = runtimeAdapterProxyPath(route);
  if (!path || !runtimeAdapterRelayMethodAllowed(request.method, path)) {
    return undefined;
  }
  const expected = env.CRABBOX_RUNTIME_ADAPTER_TOKEN?.trim();
  if (!expected || !timingSafeEqual(bearerToken(request) ?? "", expected)) {
    return undefined;
  }
  return {
    authorized: true,
    admin: false,
    auth: "bearer",
    owner: env.CRABBOX_RUNTIME_ADAPTER_OWNER || "service@openclaw.org",
    org: env.CRABBOX_RUNTIME_ADAPTER_ORG || env.CRABBOX_DEFAULT_ORG || "openclaw",
  };
}

export function runtimeAdapterScopedAuthorization(
  authorization: string | null | undefined,
  env: Pick<
    Env,
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN" | "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN"
  >,
): "connector" | "lifecycle" | undefined {
  if (scopedBearerMatches(authorization, env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN))
    return "connector";
  if (scopedBearerMatches(authorization, env.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN))
    return "lifecycle";
  return undefined;
}

function scopedBearerMatches(
  authorization: string | null | undefined,
  configured?: string,
): boolean {
  const expected = configured?.trim();
  if (!expected || !authorization) return false;
  // Reserve malformed and joined fields too, so another authentication method
  // cannot widen a scoped request. Admission below requires one complete field.
  for (const match of authorization.matchAll(/(?:^|,)\s*Bearer\s+/gi)) {
    const start = match.index + match[0].length;
    const token = authorization.slice(start, start + expected.length);
    const next = authorization[start + expected.length];
    if (timingSafeEqual(token, expected) && (next === undefined || /[\s,]/.test(next))) return true;
  }
  return false;
}

function runtimeAdapterScopedAuth(
  request: Request,
  env: Env,
  url: URL,
  scope: "connector" | "lifecycle",
): AuthContext | undefined {
  const token =
    (scope === "connector"
      ? env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN
      : env.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN) ?? "";
  const adapterID = env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID;
  const owner = env.CRABBOX_RUNTIME_ADAPTER_OWNER ?? "";
  const org = env.CRABBOX_RUNTIME_ADAPTER_ORG ?? "";
  const authorization = /^Bearer (\S+)$/i.exec(request.headers.get("authorization") ?? "");
  if (
    !/^[a-f0-9]{64}$/.test(token) ||
    !authorization ||
    !timingSafeEqual(authorization[1]!, token) ||
    !validRuntimeAdapterID(adapterID) ||
    request.headers.has("upgrade") ||
    !owner ||
    owner.length > 254 ||
    owner !== owner.trim() ||
    /[^\x20-\x7e]/.test(owner) ||
    [
      env.CRABBOX_ADMIN_TOKEN,
      env.CRABBOX_SHARED_TOKEN,
      env.CRABBOX_RUNTIME_ADAPTER_TOKEN,
      env.CRABBOX_SESSION_SECRET,
      env.CRABBOX_TRUSTED_PROXY_SECRET,
      scope === "connector"
        ? env.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN
        : env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN,
    ].some((other) => other && timingSafeEqual(token, other.trim()))
  ) {
    return undefined;
  }
  if (scope === "connector") {
    if (
      request.method !== "POST" ||
      (url.href !== `${url.origin}/v1/adapters/${adapterID}/ticket` &&
        url.href !== `${url.origin}/v1/adapters/${adapterID}/snapshot`)
    )
      return undefined;
  } else {
    const parts = url.pathname.split("/");
    if (
      parts.length !== 5 ||
      parts[1] !== "v1" ||
      parts[2] !== "leases" ||
      !validRegisteredLeaseID(parts[3]) ||
      url.href !== `${url.origin}${url.pathname}` ||
      !(
        (request.method === "PUT" && parts[4] === "registration") ||
        (request.method === "POST" && parts[4] === "release")
      )
    )
      return undefined;
  }
  try {
    orgKeyForLabel(org);
  } catch (error) {
    if (!(error instanceof InvalidOrgLabelError)) throw error;
    return undefined;
  }
  return {
    authorized: true,
    admin: false,
    auth: "bearer",
    owner,
    org,
    ...(scope === "lifecycle"
      ? { runtimeAdapterLifecycleID: adapterID }
      : { runtimeAdapterConnectorID: adapterID }),
  };
}

function configuredCoordinatorBearer(
  request: Request,
  env: Pick<Env, "CRABBOX_ADMIN_TOKEN" | "CRABBOX_SHARED_TOKEN" | "CRABBOX_RUNTIME_ADAPTER_TOKEN">,
): boolean {
  const token = bearerToken(request);
  return Boolean(
    token &&
    [env.CRABBOX_ADMIN_TOKEN, env.CRABBOX_SHARED_TOKEN, env.CRABBOX_RUNTIME_ADAPTER_TOKEN].some(
      (configured) => configured && timingSafeEqual(token, configured),
    ),
  );
}

async function canonicalPortalRedirect(
  request: Request,
  env: Env,
  url: URL,
  isolatedCode: boolean,
): Promise<Response | undefined> {
  const bootstrap = isWebVNCViewerBootstrap(request, url);
  if (
    (request.method !== "GET" && !bootstrap) ||
    request.headers.get("upgrade")?.toLowerCase() === "websocket" ||
    !url.pathname.startsWith("/portal") ||
    isolatedCode ||
    !env.CRABBOX_PUBLIC_URL
  ) {
    return undefined;
  }
  let publicURL: URL;
  try {
    publicURL = new URL(env.CRABBOX_PUBLIC_URL);
  } catch {
    return undefined;
  }
  if (url.origin === publicURL.origin) {
    return undefined;
  }
  const location = new URL(`${url.pathname}${url.search}`, publicURL.origin);
  if (bootstrap) {
    const contentType = request.headers.get("content-type")?.split(";", 1)[0]?.trim().toLowerCase();
    const ticket =
      contentType === "application/x-www-form-urlencoded"
        ? (new URLSearchParams(await request.clone().text()).get("ticket") ?? "")
        : "";
    if (/^webvnc_view_[a-f0-9]{32}$/.test(ticket)) {
      const nonce = crypto.randomUUID().replaceAll("-", "");
      return new Response(
        // Palette: vendored carapace v0.6.1 neutral product tokens; self-contained flash page.
        `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="referrer" content="no-referrer"><title>Opening WebVNC</title><style nonce="${nonce}">:root{color-scheme:dark light;font:16px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif}body{min-height:100vh;margin:0;display:grid;place-items:center;background:#0d0b0b;color:#f4f1ef}form{text-align:center}button{font:inherit;font-weight:700;padding:.55rem 1rem;border:1px solid transparent;border-radius:.5rem;background:#ff8a5f;color:#15100e;cursor:pointer}@media (prefers-color-scheme:light){body{background:#fbfaf7;color:#171514}button{background:#d75a37;color:#fff}}</style></head><body><form id="webvnc-bootstrap" method="post" action="${escapeHTMLAttribute(location.toString())}" autocomplete="off"><input type="hidden" name="ticket" value="${escapeHTMLAttribute(ticket)}"><p>Opening WebVNC...</p><button type="submit">Continue</button></form><script nonce="${nonce}">document.getElementById("webvnc-bootstrap").requestSubmit()</script></body></html>`,
        {
          status: 200,
          headers: {
            "cache-control": "no-store",
            "content-security-policy": `default-src 'none'; base-uri 'none'; form-action ${publicURL.origin}; frame-ancestors 'none'; script-src 'nonce-${nonce}'; style-src 'nonce-${nonce}'`,
            "content-type": "text/html; charset=utf-8",
            "referrer-policy": "no-referrer",
            "x-content-type-options": "nosniff",
          },
        },
      );
    }
  }
  return new Response(null, {
    status: bootstrap ? 307 : 302,
    headers: {
      location: location.toString(),
      ...(bootstrap ? { "cache-control": "no-store" } : {}),
    },
  });
}

function escapeHTMLAttribute(value: string): string {
  return value
    .replaceAll("&", "&amp;")
    .replaceAll('"', "&quot;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;");
}

function requestWithPortalCookie(request: Request): Request {
  if (request.headers.get("authorization")) {
    return request;
  }
  const token = cookieValue(request.headers.get("cookie") ?? "", portalSessionCookieName);
  if (!token) {
    return request;
  }
  const headers = new Headers(request.headers);
  headers.set("authorization", `Bearer ${token}`);
  return new Request(request, { headers });
}

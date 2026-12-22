import { base64URL, base64URLDecode, sha256Hex } from "./encoding";
import {
  GitHubAuthorizationError,
  GitHubCredentialError,
  githubAccountID,
  requireCurrentGitHubMembership,
  type GitHubMembershipEnv,
  type GitHubMembershipIdentity,
} from "./github-membership";
import { GitHubTransientError } from "./github-request";
import { bearerToken } from "./http";
import { timingSafeEqual } from "./timing-safe";
import type { Env } from "./types";

const userTokenPrefix = "cbxu_";
const portalTokenPrefix = "cbwp_";
const encoder = new TextEncoder();
const decoder = new TextDecoder();
const accessJwtHeaderMaxChars = 2048;
const accessJwtMaxChars = 32 * 1024;
const accessKidMaxChars = 256;
const accessKeySetTTLMS = 5 * 60 * 1000;
const accessKeySetFailureTTLMS = 30 * 1000;
const accessKeySetTimeoutMS = 15 * 1000;
const accessKeySetCacheMaxEntries = 8;
const githubAccessTokenMaxChars = 4096;
const userTokenVersion = 3;
const accessKeySetCache = new Map<string, AccessKeySetCacheEntry>();
const accessKeySetLoads = new Map<string, Promise<AccessKeySetCacheEntry>>();

type GitHubAdminOwnerEnv = Pick<Env, "CRABBOX_GITHUB_ADMIN_OWNERS">;
export type AdminGrantEnv = GitHubAdminOwnerEnv & Pick<Env, "CRABBOX_ADMIN_TOKEN">;

type ScopedAdapterSecrets = Pick<
  Env,
  "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN" | "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN"
>;
type SessionAuthEnv = Pick<Env, "CRABBOX_SHARED_TOKEN" | "CRABBOX_SESSION_SECRET"> &
  ScopedAdapterSecrets;

export interface AuthContext {
  authorized: boolean;
  admin: boolean;
  auth: "bearer" | "device" | "github" | "proxy";
  owner: string;
  org: string;
  login?: string;
  portalSession?: boolean;
  tokenExpiresAt?: string;
  githubGrant?: GitHubUserGrant;
  runtimeAdapterLifecycleID?: string;
  runtimeAdapterConnectorID?: string;
}

export interface GitHubUserGrant {
  tokenID: string;
  sealedCredential: string;
  expiresAt: string;
}

export type GitHubUserGrantStatus = "current" | "reauth_required" | "unauthorized";

export interface AuthRequestContext {
  trustedProxy?: boolean;
  githubMembership?: (
    identity: GitHubMembershipIdentity,
    env: GitHubMembershipEnv,
  ) => Promise<void>;
}

interface UserTokenPayload {
  typ: "crabbox-user" | "crabbox-portal";
  version: typeof userTokenVersion;
  ownerSource: "github-verified-email";
  jti: string;
  owner: string;
  org: string;
  login: string;
  githubCredential: string;
  name?: string;
  exp: number;
  iat: number;
}

export async function authenticateRequest(
  request: Request,
  env: AdminGrantEnv &
    Pick<
      Env,
      | "CRABBOX_SHARED_TOKEN"
      | "CRABBOX_SHARED_OWNER"
      | "CRABBOX_SESSION_SECRET"
      | "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN"
      | "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN"
      | "CRABBOX_DEFAULT_ORG"
      | "CRABBOX_ACCESS_TEAM_DOMAIN"
      | "CRABBOX_ACCESS_AUD"
      | "CRABBOX_GITHUB_ALLOWED_ORG"
      | "CRABBOX_GITHUB_ALLOWED_ORGS"
      | "CRABBOX_GITHUB_ALLOWED_TEAM"
      | "CRABBOX_GITHUB_ALLOWED_TEAMS"
      | "CRABBOX_GITHUB_REVOKED_USERS"
      | "CRABBOX_GITHUB_MEMBERSHIP_CACHE_SECONDS"
      | "CRABBOX_TRUSTED_USER_HEADER"
      | "CRABBOX_TRUSTED_USER_ORG"
      | "CRABBOX_TRUSTED_PROXY_SECRET"
    >,
  context: AuthRequestContext = {},
  portalCookieToken?: string,
): Promise<AuthContext | undefined> {
  const token = bearerToken(request);
  // Browser sessions can become bearers after ingress reservation. Recheck at
  // the authority owner so a scoped secret cannot acquire ordinary privileges.
  if (token && scopedAdapterSecretOverlap(token, env)) return undefined;
  const trustedIdentity = context.trustedProxy ? trustedProxyIdentity(request, env) : undefined;
  if (portalCookieToken) {
    const payload = await verifyPortalToken(portalCookieToken, env).catch(() => undefined);
    if (payload) {
      const auth = await authenticateGitHubSession(payload, env, context, trustedIdentity);
      if (auth) return auth;
    }
  }
  if (env.CRABBOX_ADMIN_TOKEN && timingSafeEqual(token ?? "", env.CRABBOX_ADMIN_TOKEN)) {
    const accessIdentity = await verifiedAccessIdentity(request, env).catch(() => undefined);
    return {
      authorized: true,
      admin: true,
      auth: "bearer",
      owner:
        accessIdentity?.email ??
        trustedIdentity?.owner ??
        request.headers.get("x-crabbox-owner") ??
        "unknown",
      org: request.headers.get("x-crabbox-org") ?? env.CRABBOX_DEFAULT_ORG ?? "",
    };
  }
  if (env.CRABBOX_SHARED_TOKEN && timingSafeEqual(token ?? "", env.CRABBOX_SHARED_TOKEN)) {
    const accessIdentity = await verifiedAccessIdentity(request, env).catch(() => undefined);
    return {
      authorized: true,
      admin: false,
      auth: "bearer",
      owner:
        accessIdentity?.email ??
        trustedIdentity?.owner ??
        env.CRABBOX_SHARED_OWNER?.trim() ??
        "unknown",
      org: env.CRABBOX_DEFAULT_ORG ?? "",
    };
  }
  if (token) {
    const payload = await verifyUserToken(token, env).catch(() => undefined);
    if (payload) return authenticateGitHubSession(payload, env, context);
  }
  return trustedIdentity;
}

async function authenticateGitHubSession(
  payload: UserTokenPayload,
  env: GitHubMembershipEnv & GitHubAdminOwnerEnv & Pick<Env, "CRABBOX_SHARED_TOKEN">,
  context: AuthRequestContext,
  portalProxyIdentity?: AuthContext,
): Promise<AuthContext | undefined> {
  const accessToken = await openGitHubCredential(
    payload.githubCredential,
    sessionSecret(env),
  ).catch(() => undefined);
  if (!accessToken) return undefined;
  const membership = context.githubMembership ?? requireCurrentGitHubMembership;
  try {
    await membership(
      {
        accessToken,
        tokenID: payload.jti,
        owner: payload.owner,
        org: payload.org,
        login: payload.login,
      },
      env,
    );
  } catch (error) {
    if (error instanceof GitHubAuthorizationError) return undefined;
    if (portalProxyIdentity) return portalProxyIdentity;
    throw new GitHubTransientError("GitHub membership verification unavailable", { cause: error });
  }
  return authContextForPayload(payload, env, payload.typ === "crabbox-portal");
}

export function githubUserIsAdmin(payload: { owner: string }, env: GitHubAdminOwnerEnv): boolean {
  const owner = payload.owner.trim().toLowerCase();
  return (
    githubAccountID(owner) !== undefined && envList(env.CRABBOX_GITHUB_ADMIN_OWNERS).includes(owner)
  );
}

function authContextForPayload(
  payload: UserTokenPayload,
  env: GitHubAdminOwnerEnv,
  portalSession = false,
): AuthContext {
  const expiresAt = new Date(payload.exp * 1000).toISOString();
  return {
    authorized: true,
    admin: githubUserIsAdmin(payload, env),
    auth: "github",
    owner: payload.owner,
    org: payload.org,
    login: payload.login,
    ...(portalSession ? { portalSession: true } : {}),
    tokenExpiresAt: expiresAt,
    githubGrant: {
      tokenID: payload.jti,
      sealedCredential: payload.githubCredential,
      expiresAt,
    },
  };
}

function envList(value: string | undefined): string[] {
  return (value ?? "")
    .split(",")
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
}

export function requestWithAuthContext(request: Request, auth: AuthContext): Request {
  const headers = new Headers(request.headers);
  headers.delete("cf-access-authenticated-user-email");
  headers.delete("cf-access-jwt-assertion");
  headers.delete("x-crabbox-internal");
  headers.delete("x-crabbox-proxy-secret");
  headers.delete("x-crabbox-github-credential-token");
  headers.set("x-crabbox-auth", auth.auth);
  headers.set("x-crabbox-admin", auth.admin ? "true" : "false");
  headers.set("x-crabbox-owner", auth.owner);
  headers.set("x-crabbox-org", auth.org);
  if (auth.runtimeAdapterConnectorID) {
    headers.set("x-crabbox-adapter-connector-id", auth.runtimeAdapterConnectorID);
  } else {
    headers.delete("x-crabbox-adapter-connector-id");
  }
  if (auth.runtimeAdapterLifecycleID) {
    headers.set("x-crabbox-adapter-lifecycle-id", auth.runtimeAdapterLifecycleID);
  } else {
    headers.delete("x-crabbox-adapter-lifecycle-id");
  }
  if (auth.login) {
    headers.set("x-crabbox-github-login", auth.login);
  } else {
    headers.delete("x-crabbox-github-login");
  }
  if (auth.portalSession) {
    headers.set("x-crabbox-portal-session", "true");
  } else {
    headers.delete("x-crabbox-portal-session");
  }
  if (auth.tokenExpiresAt) {
    headers.set("x-crabbox-token-expires-at", auth.tokenExpiresAt);
  } else {
    headers.delete("x-crabbox-token-expires-at");
  }
  if (auth.githubGrant) {
    headers.set("x-crabbox-github-token-id", auth.githubGrant.tokenID);
    headers.set("x-crabbox-github-sealed-credential", auth.githubGrant.sealedCredential);
  } else {
    headers.delete("x-crabbox-github-token-id");
    headers.delete("x-crabbox-github-sealed-credential");
  }
  return new Request(request, { headers });
}

export function verifiedGitHubRunPrincipal(
  request: Request,
): { owner: string; org: string } | undefined {
  const owner = request.headers.get("x-crabbox-owner") ?? "";
  const accountID = githubAccountID(owner);
  const org = request.headers.get("x-crabbox-org");
  if (
    request.headers.get("x-crabbox-auth") !== "github" ||
    accountID === undefined ||
    owner !== `github:${accountID}` ||
    !org ||
    !request.headers.get("x-crabbox-github-token-id") ||
    !request.headers.get("x-crabbox-github-sealed-credential")?.trim()
  )
    return undefined;
  return { owner, org };
}

// Reader-first migration: old Workers may forward an untrusted new-name header.
// Prefer their authoritative legacy value until all writers use the redacted name.
export function requestGitHubCredential(request: Request): string | undefined {
  return (
    request.headers.get("x-crabbox-github-sealed-credential")?.trim() ||
    request.headers.get("x-crabbox-github-credential-token")?.trim() ||
    undefined
  );
}

export async function requestWithAdminGrantVersion(
  request: Request,
  env: AdminGrantEnv,
): Promise<Request> {
  const headers = new Headers(request.headers);
  headers.set("x-crabbox-admin-grant-version", await adminGrantVersion(env));
  return new Request(request, { headers });
}

export function requestWithoutTrustedHeaders(request: Request): Request {
  if (
    !request.headers.has("x-crabbox-internal") &&
    !request.headers.has("x-crabbox-proxy-secret") &&
    !request.headers.has("x-crabbox-adapter-lifecycle-id") &&
    !request.headers.has("x-crabbox-adapter-connector-id") &&
    !request.headers.has("x-crabbox-admin-grant-version") &&
    !request.headers.has("x-crabbox-github-token-id") &&
    !request.headers.has("x-crabbox-github-sealed-credential") &&
    !request.headers.has("x-crabbox-github-credential-token") &&
    !request.headers.has("x-crabbox-portal-session")
  ) {
    return request;
  }
  const headers = new Headers(request.headers);
  headers.delete("x-crabbox-internal");
  headers.delete("x-crabbox-proxy-secret");
  headers.delete("x-crabbox-adapter-lifecycle-id");
  headers.delete("x-crabbox-adapter-connector-id");
  headers.delete("x-crabbox-admin-grant-version");
  headers.delete("x-crabbox-github-token-id");
  headers.delete("x-crabbox-github-sealed-credential");
  headers.delete("x-crabbox-github-credential-token");
  headers.delete("x-crabbox-portal-session");
  return new Request(request, { headers });
}

export function isAdminRequest(request: Request): boolean {
  return request.headers.get("x-crabbox-admin") === "true";
}

interface SignedUserTokenInput {
  owner: string;
  ownerSource: "github-verified-email";
  org: string;
  login: string;
  githubAccessToken: string;
  name?: string;
  ttlSeconds?: number;
}

export async function issueUserToken(
  env: SessionAuthEnv,
  input: SignedUserTokenInput,
): Promise<string> {
  return issueSignedUserToken(env, input, "crabbox-user", userTokenPrefix);
}

export async function issuePortalToken(
  env: SessionAuthEnv,
  input: SignedUserTokenInput,
): Promise<string> {
  return issueSignedUserToken(env, input, "crabbox-portal", portalTokenPrefix);
}

export async function sealPendingGitHubCredential(
  env: SessionAuthEnv,
  accessToken: string,
): Promise<string> {
  if (!accessToken || accessToken.length > githubAccessTokenMaxChars) {
    throw new Error("GitHub access token is invalid");
  }
  return sealGitHubCredential(accessToken, sessionSecret(env));
}

export async function openPendingGitHubCredential(
  env: SessionAuthEnv,
  credential: string,
): Promise<string | undefined> {
  return openGitHubCredential(credential, sessionSecret(env));
}

async function issueSignedUserToken(
  env: SessionAuthEnv,
  input: SignedUserTokenInput,
  typ: UserTokenPayload["typ"],
  prefix: string,
): Promise<string> {
  const now = Math.floor(Date.now() / 1000);
  if (!input.githubAccessToken || input.githubAccessToken.length > githubAccessTokenMaxChars) {
    throw new Error("GitHub access token is required for signed user tokens");
  }
  const payload: UserTokenPayload = {
    typ,
    version: userTokenVersion,
    ownerSource: input.ownerSource,
    jti: crypto.randomUUID(),
    owner: input.owner,
    org: input.org,
    login: input.login,
    githubCredential: await sealGitHubCredential(input.githubAccessToken, sessionSecret(env)),
    iat: now,
    exp: now + (input.ttlSeconds ?? 30 * 24 * 60 * 60),
  };
  if (input.name) {
    payload.name = input.name;
  }
  const encodedPayload = base64URL(encoder.encode(JSON.stringify(payload)));
  const sig = await sign(encodedPayload, sessionSecret(env));
  return `${prefix}${encodedPayload}.${sig}`;
}

export function userTokenExpiresAt(token: string): string | undefined {
  const payload = decodeSignedUserTokenPayload(token, userTokenPrefix);
  if (typeof payload?.exp !== "number") {
    return undefined;
  }
  return new Date(payload.exp * 1000).toISOString();
}

export function portalTokenExpiresAt(token: string): string | undefined {
  const payload = decodeSignedUserTokenPayload(token, portalTokenPrefix);
  if (typeof payload?.exp !== "number") {
    return undefined;
  }
  return new Date(payload.exp * 1000).toISOString();
}

// Logout must revoke local sessions even when GitHub membership revalidation is unavailable.
export async function verifiedUserTokenExpiresAtForRevocation(
  token: string,
  env: SessionAuthEnv,
): Promise<string | undefined> {
  const payload = await verifyUserToken(token, env).catch(() => undefined);
  return payload ? new Date(payload.exp * 1000).toISOString() : undefined;
}

export async function verifiedPortalTokenExpiresAtForRevocation(
  token: string,
  env: SessionAuthEnv,
): Promise<string | undefined> {
  const payload = await verifyPortalToken(token, env).catch(() => undefined);
  return payload ? new Date(payload.exp * 1000).toISOString() : undefined;
}

// Logout must remain available when GitHub membership revalidation is unavailable or revoked.
export async function authenticateUserTokenForRevocation(
  token: string,
  env: GitHubAdminOwnerEnv & SessionAuthEnv,
): Promise<AuthContext | undefined> {
  const payload = await verifyUserToken(token, env).catch(() => undefined);
  if (!payload) return undefined;
  return {
    authorized: true,
    admin: githubUserIsAdmin(payload, env),
    auth: "github",
    owner: payload.owner,
    org: payload.org,
    login: payload.login,
    tokenExpiresAt: new Date(payload.exp * 1000).toISOString(),
    githubGrant: {
      tokenID: payload.jti,
      sealedCredential: payload.githubCredential,
      expiresAt: new Date(payload.exp * 1000).toISOString(),
    },
  };
}

export async function authenticatePortalTokenForRevocation(
  token: string,
  env: GitHubAdminOwnerEnv & SessionAuthEnv,
): Promise<AuthContext | undefined> {
  const payload = await verifyPortalToken(token, env).catch(() => undefined);
  if (!payload) return undefined;
  return authContextForPayload(payload, env, true);
}

export async function githubUserGrantIsCurrent(
  grant: GitHubUserGrant,
  identity: Pick<GitHubMembershipIdentity, "owner" | "org" | "login">,
  env: SessionAuthEnv & GitHubMembershipEnv,
  context: AuthRequestContext = {},
): Promise<boolean> {
  return (await githubUserGrantStatus(grant, identity, env, context)) === "current";
}

export async function githubUserGrantStatus(
  grant: GitHubUserGrant,
  identity: Pick<GitHubMembershipIdentity, "owner" | "org" | "login">,
  env: SessionAuthEnv & GitHubMembershipEnv,
  context: AuthRequestContext = {},
): Promise<GitHubUserGrantStatus> {
  if (
    !/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(grant.tokenID) ||
    !grant.sealedCredential ||
    !Number.isFinite(Date.parse(grant.expiresAt))
  ) {
    return "unauthorized";
  }
  if (Date.parse(grant.expiresAt) <= Date.now()) return "reauth_required";
  let accessToken: string;
  try {
    const opened = await openGitHubCredential(grant.sealedCredential, sessionSecret(env));
    if (!opened) return "reauth_required";
    accessToken = opened;
  } catch {
    return "reauth_required";
  }
  const membership = context.githubMembership ?? requireCurrentGitHubMembership;
  try {
    await membership({ accessToken, tokenID: grant.tokenID, ...identity }, env);
    return "current";
  } catch (error) {
    return error instanceof GitHubCredentialError ? "reauth_required" : "unauthorized";
  }
}

async function verifyUserToken(
  token: string,
  env: SessionAuthEnv,
): Promise<UserTokenPayload | undefined> {
  return verifySignedUserToken(token, env, userTokenPrefix, "crabbox-user");
}

async function verifyPortalToken(
  token: string,
  env: SessionAuthEnv,
): Promise<UserTokenPayload | undefined> {
  return verifySignedUserToken(token, env, portalTokenPrefix, "crabbox-portal");
}

async function verifySignedUserToken(
  token: string,
  env: SessionAuthEnv,
  prefix: string,
  typ: UserTokenPayload["typ"],
): Promise<UserTokenPayload | undefined> {
  const parts = signedUserTokenParts(token, prefix);
  if (!parts) {
    return undefined;
  }
  const { encodedPayload, signature } = parts;
  const expected = await sign(encodedPayload, sessionSecret(env));
  if (!timingSafeEqual(signature, expected)) {
    return undefined;
  }
  const payload = decodeSignedUserTokenPayload(token, prefix);
  if (
    payload.typ !== typ ||
    payload.version !== userTokenVersion ||
    payload.ownerSource !== "github-verified-email" ||
    typeof payload.owner !== "string" ||
    typeof payload.org !== "string" ||
    typeof payload.login !== "string" ||
    typeof payload.jti !== "string" ||
    !/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(payload.jti) ||
    typeof payload.githubCredential !== "string" ||
    typeof payload.iat !== "number" ||
    payload.iat <= 0 ||
    payload.iat > Math.floor(Date.now() / 1000) + 60 ||
    typeof payload.exp !== "number" ||
    payload.exp <= payload.iat ||
    payload.exp <= Math.floor(Date.now() / 1000) ||
    "admin" in payload
  ) {
    return undefined;
  }
  return payload as UserTokenPayload;
}

function decodeSignedUserTokenPayload(token: string, prefix: string): Partial<UserTokenPayload> {
  const parts = signedUserTokenParts(token, prefix);
  if (!parts) {
    return {};
  }
  try {
    return JSON.parse(
      decoder.decode(base64URLDecode(parts.encodedPayload)),
    ) as Partial<UserTokenPayload>;
  } catch {
    return {};
  }
}

function signedUserTokenParts(
  token: string,
  prefix: string,
): { encodedPayload: string; signature: string } | undefined {
  if (!token.startsWith(prefix)) {
    return undefined;
  }
  const parts = token.slice(prefix.length).split(".");
  if (parts.length !== 2 || !parts[0] || !parts[1]) {
    return undefined;
  }
  return { encodedPayload: parts[0], signature: parts[1] };
}

function sessionSecret(env: SessionAuthEnv): string {
  const error = userTokenSigningConfigurationError(env);
  if (error) {
    throw new Error(error);
  }
  return env.CRABBOX_SESSION_SECRET!;
}

export function userTokenSigningConfigurationError(env: SessionAuthEnv): string | undefined {
  if (!env.CRABBOX_SESSION_SECRET) {
    return "CRABBOX_SESSION_SECRET is required for signed user tokens";
  }
  if (
    env.CRABBOX_SHARED_TOKEN &&
    timingSafeEqual(env.CRABBOX_SESSION_SECRET, env.CRABBOX_SHARED_TOKEN)
  ) {
    return "CRABBOX_SESSION_SECRET must differ from CRABBOX_SHARED_TOKEN";
  }
  if (scopedAdapterSecretOverlap(env.CRABBOX_SESSION_SECRET, env)) {
    return "CRABBOX_SESSION_SECRET must differ from scoped adapter credentials";
  }
  return undefined;
}

export function scopedAdapterSecretOverlap(value: string, env: ScopedAdapterSecrets): boolean {
  return [
    env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN,
    env.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN,
  ].some((token) => token?.trim() && timingSafeEqual(value.trim(), token.trim()));
}

interface AccessIdentity {
  clientID?: string;
  email?: string;
  subject?: string;
}

function trustedProxyIdentity(
  request: Request,
  env: Pick<
    Env,
    "CRABBOX_TRUSTED_USER_HEADER" | "CRABBOX_TRUSTED_USER_ORG" | "CRABBOX_TRUSTED_PROXY_SECRET"
  > &
    ScopedAdapterSecrets,
): AuthContext | undefined {
  const requiredSecret = env.CRABBOX_TRUSTED_PROXY_SECRET;
  // Possession of a scoped token must not become arbitrary proxy identity through
  // another header when deployment secrets accidentally overlap.
  if (requiredSecret && scopedAdapterSecretOverlap(requiredSecret, env)) return undefined;
  if (
    requiredSecret !== undefined &&
    (!requiredSecret ||
      !timingSafeEqual(request.headers.get("x-crabbox-proxy-secret") ?? "", requiredSecret))
  ) {
    return undefined;
  }
  const header = env.CRABBOX_TRUSTED_USER_HEADER?.trim();
  if (
    !header ||
    header.toLowerCase() === "x-crabbox-proxy-secret" ||
    !/^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/.test(header)
  ) {
    return undefined;
  }
  const owner = request.headers.get(header)?.trim();
  if (!owner || owner.length > 320 || hasControlCharacter(owner)) {
    return undefined;
  }
  return {
    authorized: true,
    admin: false,
    auth: "proxy",
    owner,
    org: env.CRABBOX_TRUSTED_USER_ORG ?? "",
  };
}

function hasControlCharacter(value: string): boolean {
  for (const character of value) {
    const code = character.charCodeAt(0);
    if (code <= 31 || code === 127) {
      return true;
    }
  }
  return false;
}

interface AccessJwtPayload {
  common_name?: string;
  aud?: string | string[];
  email?: string;
  exp?: number;
  iat?: number;
  iss?: string;
  nbf?: number;
  sub?: string;
}

interface AccessJwtHeader {
  alg?: string;
  kid?: string;
}

interface AccessCerts {
  keys?: AccessPublicJwk[];
}

interface AccessPublicJwk extends JsonWebKey {
  kid?: string;
}

interface AccessKeySetCacheEntry {
  expiresAt: number;
  jwks: Map<string, AccessPublicJwk>;
  imported: Map<string, CryptoKey>;
  invalid: Set<string>;
  missRefreshUsed: boolean;
}

interface AccessKeySetLookup {
  entry: AccessKeySetCacheEntry;
  fromCache: boolean;
}

export function poolMetricsGrant(env: Env) {
  const grant = env.CRABBOX_POOL_METRICS_ACCESS_JSON;
  if (
    !grant ||
    !env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID ||
    !env.CRABBOX_RUNTIME_ADAPTER_OWNER ||
    !env.CRABBOX_RUNTIME_ADAPTER_ORG
  )
    return undefined;
  try {
    const policy: unknown = JSON.parse(grant);
    if (!policy || typeof policy !== "object" || Array.isArray(policy)) return undefined;
    const { teamDomain, audience, clientID, adapterID, owner, org } = policy as Record<
      string,
      unknown
    >;
    if (
      Object.keys(policy).length !== 6 ||
      typeof teamDomain !== "string" ||
      !/^[a-z0-9-]+[.]cloudflareaccess[.]com$/.test(teamDomain) ||
      typeof audience !== "string" ||
      !audience.trim() ||
      audience !== audience.trim() ||
      audience === env.CRABBOX_ACCESS_AUD?.trim() ||
      typeof clientID !== "string" ||
      !clientID.trim() ||
      adapterID !== env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID ||
      owner !== env.CRABBOX_RUNTIME_ADAPTER_OWNER ||
      org !== env.CRABBOX_RUNTIME_ADAPTER_ORG
    )
      return undefined;
    return { teamDomain, audience, clientID };
  } catch {
    return undefined;
  }
}

// This capability authorizes exactly one aggregate read. It never constructs a
// user, connector, admin or lifecycle principal.
export async function poolMetricsAuthorized(request: Request, env: Env): Promise<boolean> {
  const grant = poolMetricsGrant(env);
  if (!grant) return false;
  const { teamDomain, audience, clientID } = grant;
  try {
    const identity = await verifiedAccessIdentity(request, {
      CRABBOX_ACCESS_TEAM_DOMAIN: teamDomain,
      CRABBOX_ACCESS_AUD: audience,
    });
    return identity?.clientID === clientID && !identity.email;
  } catch {
    return false;
  }
}

async function verifiedAccessIdentity(
  request: Request,
  env: Pick<Env, "CRABBOX_ACCESS_TEAM_DOMAIN" | "CRABBOX_ACCESS_AUD">,
): Promise<AccessIdentity | undefined> {
  const jwt = request.headers.get("cf-access-jwt-assertion");
  const teamDomain = normalizedAccessTeamDomain(env.CRABBOX_ACCESS_TEAM_DOMAIN);
  const expectedAud = env.CRABBOX_ACCESS_AUD?.trim();
  if (!jwt || !teamDomain || !expectedAud) {
    return undefined;
  }
  if (jwt.length > accessJwtMaxChars) {
    return undefined;
  }
  const parts = jwt.split(".");
  if (parts.length !== 3) {
    return undefined;
  }
  const [encodedHeader, encodedPayload, encodedSignature] = parts;
  if (
    !encodedHeader ||
    encodedHeader.length > accessJwtHeaderMaxChars ||
    !encodedPayload ||
    !encodedSignature
  ) {
    return undefined;
  }
  const header = JSON.parse(decoder.decode(base64URLDecode(encodedHeader))) as AccessJwtHeader;
  if (
    header.alg !== "RS256" ||
    typeof header.kid !== "string" ||
    header.kid.length === 0 ||
    header.kid.length > accessKidMaxChars
  ) {
    return undefined;
  }
  const key = await accessPublicKey(teamDomain, header.kid);
  if (!key) {
    return undefined;
  }
  const verified = await crypto.subtle.verify(
    "RSASSA-PKCS1-v1_5",
    key,
    base64URLDecode(encodedSignature),
    encoder.encode(`${encodedHeader}.${encodedPayload}`),
  );
  if (!verified) {
    return undefined;
  }
  const payload = JSON.parse(decoder.decode(base64URLDecode(encodedPayload))) as AccessJwtPayload;
  if (!validAccessPayload(payload, teamDomain, expectedAud)) {
    return undefined;
  }
  const identity: AccessIdentity = {};
  if (typeof payload.common_name === "string") identity.clientID = payload.common_name;
  if (typeof payload.email === "string" && payload.email !== "") {
    identity.email = payload.email;
  }
  if (typeof payload.sub === "string" && payload.sub !== "") {
    identity.subject = payload.sub;
  }
  return identity;
}

async function accessPublicKey(teamDomain: string, kid: string): Promise<CryptoKey | undefined> {
  const lookup = await accessKeySet(teamDomain);
  let keySet = lookup.entry;
  const cached = keySet.imported.get(kid);
  if (cached) {
    return cached;
  }
  if (keySet.invalid.has(kid)) {
    return undefined;
  }
  let jwk = keySet.jwks.get(kid);
  if (!jwk && lookup.fromCache && !keySet.missRefreshUsed) {
    keySet.missRefreshUsed = true;
    keySet = await refreshAccessKeySet(teamDomain);
    jwk = keySet.jwks.get(kid);
  } else if (!jwk && lookup.fromCache) {
    const refreshing = accessKeySetLoads.get(teamDomain);
    if (refreshing) {
      keySet = await refreshing;
      jwk = keySet.jwks.get(kid);
    }
  }
  if (!jwk) {
    return undefined;
  }
  try {
    const key = await crypto.subtle.importKey(
      "jwk",
      jwk,
      { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" },
      false,
      ["verify"],
    );
    keySet.imported.set(kid, key);
    return key;
  } catch {
    keySet.invalid.add(kid);
    return undefined;
  }
}

async function accessKeySet(teamDomain: string): Promise<AccessKeySetLookup> {
  const loading = accessKeySetLoads.get(teamDomain);
  if (loading) {
    return { entry: await loading, fromCache: false };
  }
  const now = Date.now();
  const cached = accessKeySetCache.get(teamDomain);
  if (cached && cached.expiresAt > now) {
    accessKeySetCache.delete(teamDomain);
    accessKeySetCache.set(teamDomain, cached);
    return { entry: cached, fromCache: true };
  }
  accessKeySetCache.delete(teamDomain);
  const load = fetchAccessKeySet(teamDomain).finally(() => accessKeySetLoads.delete(teamDomain));
  accessKeySetLoads.set(teamDomain, load);
  return { entry: await load, fromCache: false };
}

async function refreshAccessKeySet(teamDomain: string): Promise<AccessKeySetCacheEntry> {
  const loading = accessKeySetLoads.get(teamDomain);
  if (loading) {
    return loading;
  }
  accessKeySetCache.delete(teamDomain);
  const load = fetchAccessKeySet(teamDomain, true).finally(() =>
    accessKeySetLoads.delete(teamDomain),
  );
  accessKeySetLoads.set(teamDomain, load);
  return load;
}

async function fetchAccessKeySet(
  teamDomain: string,
  missRefreshUsed = false,
): Promise<AccessKeySetCacheEntry> {
  let keys: AccessPublicJwk[] = [];
  let ttl = accessKeySetFailureTTLMS;
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeout = new Promise<never>((_resolve, reject) => {
    timer = setTimeout(() => {
      reject(new Error("Cloudflare Access key request timed out"));
      controller.abort();
    }, accessKeySetTimeoutMS);
  });
  try {
    const certs = await Promise.race([
      (async (): Promise<AccessCerts | undefined> => {
        const response = await fetch(`https://${teamDomain}/cdn-cgi/access/certs`, {
          signal: controller.signal,
        });
        return response.ok ? ((await response.json()) as AccessCerts) : undefined;
      })(),
      timeout,
    ]);
    // Only the winning result may populate the cache, even if fetch ignores abort.
    if (Array.isArray(certs?.keys)) {
      keys = certs.keys;
      ttl = accessKeySetTTLMS;
    }
  } catch {
    // Cache fetch failures briefly so an upstream outage cannot amplify request load.
  } finally {
    if (timer !== undefined) clearTimeout(timer);
  }
  const entry: AccessKeySetCacheEntry = {
    expiresAt: Date.now() + ttl,
    jwks: new Map(
      keys
        .filter(
          (key): key is AccessPublicJwk & { kid: string } =>
            typeof key.kid === "string" &&
            key.kid.length > 0 &&
            key.kid.length <= accessKidMaxChars,
        )
        .map((key) => [key.kid, key]),
    ),
    imported: new Map(),
    invalid: new Set(),
    missRefreshUsed,
  };
  accessKeySetCache.delete(teamDomain);
  accessKeySetCache.set(teamDomain, entry);
  while (accessKeySetCache.size > accessKeySetCacheMaxEntries) {
    const oldest = accessKeySetCache.keys().next().value;
    if (oldest === undefined) {
      break;
    }
    accessKeySetCache.delete(oldest);
  }
  return entry;
}

function normalizedAccessTeamDomain(value: string | undefined): string {
  let trimmed = value?.trim() ?? "";
  if (!trimmed) {
    return "";
  }
  const lower = trimmed.toLowerCase();
  if (lower.startsWith("https://")) {
    trimmed = trimmed.slice("https://".length);
  } else if (lower.startsWith("http://")) {
    trimmed = trimmed.slice("http://".length);
  }
  for (const separator of ["/", "?", "#"]) {
    const index = trimmed.indexOf(separator);
    if (index >= 0) {
      trimmed = trimmed.slice(0, index);
    }
  }
  return trimmed;
}

function validAccessPayload(
  payload: AccessJwtPayload,
  teamDomain: string,
  expectedAud: string,
): boolean {
  const now = Math.floor(Date.now() / 1000);
  const audiences = Array.isArray(payload.aud) ? payload.aud : payload.aud ? [payload.aud] : [];
  return (
    audiences.includes(expectedAud) &&
    payload.iss === `https://${teamDomain}` &&
    typeof payload.exp === "number" &&
    payload.exp > now &&
    (typeof payload.nbf !== "number" || payload.nbf <= now)
  );
}

async function sign(value: string, secret: string): Promise<string> {
  const key = await crypto.subtle.importKey(
    "raw",
    encoder.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const signature = await crypto.subtle.sign("HMAC", key, encoder.encode(value));
  return base64URL(new Uint8Array(signature));
}

async function sealGitHubCredential(accessToken: string, secret: string): Promise<string> {
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const ciphertext = await crypto.subtle.encrypt(
    { name: "AES-GCM", iv },
    await userTokenCredentialKey(secret),
    encoder.encode(accessToken),
  );
  return `${base64URL(iv)}.${base64URL(new Uint8Array(ciphertext))}`;
}

async function openGitHubCredential(value: string, secret: string): Promise<string | undefined> {
  const parts = value.split(".");
  if (parts.length !== 2 || !parts[0] || !parts[1]) return undefined;
  const iv = base64URLDecode(parts[0]);
  const ciphertext = base64URLDecode(parts[1]);
  if (iv.length !== 12 || ciphertext.length <= 16) return undefined;
  const plaintext = await crypto.subtle.decrypt(
    { name: "AES-GCM", iv },
    await userTokenCredentialKey(secret),
    ciphertext,
  );
  const accessToken = decoder.decode(plaintext);
  return accessToken && accessToken.length <= githubAccessTokenMaxChars ? accessToken : undefined;
}

async function userTokenCredentialKey(secret: string): Promise<CryptoKey> {
  const material = await crypto.subtle.digest(
    "SHA-256",
    encoder.encode(`crabbox-user-github-credential-v1\0${secret}`),
  );
  return crypto.subtle.importKey("raw", material, "AES-GCM", false, ["encrypt", "decrypt"]);
}

export async function adminGrantVersion(env: AdminGrantEnv): Promise<string> {
  const tokenHash = env.CRABBOX_ADMIN_TOKEN ? await sha256Hex(env.CRABBOX_ADMIN_TOKEN) : "";
  return sha256Hex(
    JSON.stringify({
      tokenHash,
      owners: [...new Set(envList(env.CRABBOX_GITHUB_ADMIN_OWNERS))].toSorted(),
    }),
  );
}

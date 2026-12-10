import {
  GitHubTransientError,
  withGitHubRequestDeadline,
  type GitHubRequestDeadline,
} from "./github-request";
import type { Env } from "./types";

const defaultMembershipCacheSeconds = 5 * 60;
const maxMembershipCacheSeconds = 60 * 60;
const maxGitHubTeamPages = 10;
const membershipCacheMaxEntries = 1024;

interface GitHubTeam {
  slug?: string;
  organization?: {
    login?: string;
  };
}

interface GitHubUser {
  id?: number;
  login?: string;
}

interface AllowedGitHubTeam {
  org: string;
  slug: string;
}

export interface GitHubMembershipPolicy {
  org: string;
  allowedTeams: readonly string[];
  cacheKey: string;
}

export interface GitHubMembershipIdentity {
  accessToken: string;
  tokenID: string;
  owner: string;
  org: string;
  login: string;
}

export type GitHubMembershipEnv = Pick<
  Env,
  | "CRABBOX_DEFAULT_ORG"
  | "CRABBOX_GITHUB_ALLOWED_ORG"
  | "CRABBOX_GITHUB_ALLOWED_ORGS"
  | "CRABBOX_GITHUB_ALLOWED_TEAM"
  | "CRABBOX_GITHUB_ALLOWED_TEAMS"
  | "CRABBOX_GITHUB_REVOKED_USERS"
  | "CRABBOX_GITHUB_MEMBERSHIP_CACHE_SECONDS"
  | "CRABBOX_SESSION_SECRET"
>;

const membershipCache = new Map<string, number>();
const membershipRetryAt = new Map<string, number>();
const membershipLoads = new Map<string, () => Promise<void>>();

export async function requireGitHubLoginMembership(
  accessToken: string,
  identity: Pick<GitHubMembershipIdentity, "owner" | "login">,
  requestedOrg: string,
  env: GitHubMembershipEnv,
  deadline: GitHubRequestDeadline,
): Promise<string> {
  requireSafeGitHubRevocationConfig(env);
  if (githubUserIsRevoked(identity, env)) {
    throw new GitHubAuthorizationError(`GitHub user ${identity.login} has been revoked.`);
  }
  const allowed = allowedGitHubOrgs(env);
  const requested = requestedOrg.toLowerCase();
  const org = allowed.includes(requested) ? requested : allowed[0];
  if (!org) {
    throw new GitHubAuthorizationError("GitHub login is not configured with an allowed org.");
  }
  const policy = githubMembershipPolicy({ ...identity, org }, env);
  return requireExactGitHubMembership(accessToken, identity.login, policy, deadline);
}

export async function requireCurrentGitHubMembership(
  identity: GitHubMembershipIdentity,
  env: GitHubMembershipEnv,
): Promise<void> {
  const policy = githubMembershipPolicy(identity, env);
  const ttlSeconds = membershipCacheSeconds(env);
  const key = JSON.stringify([membershipCacheKey(identity, policy), ttlSeconds]);
  const now = Date.now();
  const cachedUntil = membershipCache.get(key) ?? 0;
  if (cachedUntil > now) {
    return;
  }
  membershipCache.delete(key);
  const join = membershipLoads.get(key);
  if (join) return join();
  let recoverable = false;
  const load = async (recovery?: GitHubRequestDeadline) => {
    const shared = ttlSeconds > 0 ? await sharedMembershipCache(key, env) : undefined;
    const sharedExpiry =
      shared && !recovery ? await sharedMembershipExpiry(shared, ttlSeconds) : undefined;
    if (sharedExpiry !== undefined) {
      membershipCache.set(key, sharedExpiry);
      trimMembershipCache();
      return;
    }
    if (recovery) await verifyMembership(identity, policy, recovery);
    else
      await withGitHubRequestDeadline(async (deadline) => {
        try {
          await verifyMembership(identity, policy, deadline);
        } catch (error) {
          recoverable =
            deadline.canRecover(error) &&
            (membershipRetryAt.get(identity.tokenID) ?? 0) <= Date.now();
          throw error;
        }
      });
    if (ttlSeconds > 0) {
      const expiresAt = Date.now() + ttlSeconds * 1000;
      membershipCache.set(key, expiresAt);
      trimMembershipCache();
      if (shared) {
        try {
          await shared.cache.put(
            shared.request,
            new Response(String(expiresAt), {
              headers: { "Cache-Control": `max-age=${ttlSeconds}` },
            }),
          );
        } catch {
          // Cache availability must not change a successful GitHub check.
        }
      }
    }
  };
  let joined: Promise<void> | undefined;
  const first = load().finally(() => {
    if (!joined) membershipLoads.delete(key);
  });
  // One waiter owns recovery and starts its clock when joining, not when the leader fails.
  const recover = (deadline: GitHubRequestDeadline) =>
    first
      .catch((error: unknown) => {
        if (!recoverable) throw error;
        return deadline.wait(() => load(deadline));
      })
      .finally(() => membershipLoads.delete(key));
  membershipLoads.set(key, () => (joined ??= withGitHubRequestDeadline(recover)));
  return first;
}

interface SharedMembershipCache {
  cache: Cache;
  request: Request;
}

async function sharedMembershipCache(
  key: string,
  env: GitHubMembershipEnv,
): Promise<SharedMembershipCache | undefined> {
  // Node has no Cache API; its existing isolate-local behavior is unchanged.
  if (typeof caches === "undefined" || !env.CRABBOX_SESSION_SECRET) return undefined;
  try {
    const encoder = new TextEncoder();
    const hmacKey = await crypto.subtle.importKey(
      "raw",
      encoder.encode(env.CRABBOX_SESSION_SECRET),
      { name: "HMAC", hash: "SHA-256" },
      false,
      ["sign"],
    );
    const signature = await crypto.subtle.sign(
      "HMAC",
      hmacKey,
      encoder.encode(`crabbox:github-membership:v1:${key}`),
    );
    const digest = [...new Uint8Array(signature)]
      .map((byte) => byte.toString(16).padStart(2, "0"))
      .join("");
    return {
      cache: caches.default,
      request: new Request(`https://crabbox.internal/github-membership/v1/${digest}`),
    };
  } catch {
    return undefined;
  }
}

async function sharedMembershipExpiry(
  shared: SharedMembershipCache,
  ttlSeconds: number,
): Promise<number | undefined> {
  try {
    const response = await shared.cache.match(shared.request);
    if (!response?.ok) return undefined;
    const expiresAt = Number(await response.text());
    const now = Date.now();
    // Preserve the original deadline when promoting a regional hit into L1.
    return Number.isSafeInteger(expiresAt) &&
      expiresAt > now &&
      expiresAt <= now + ttlSeconds * 1000
      ? expiresAt
      : undefined;
  } catch {
    return undefined;
  }
}

export async function requireFreshGitHubMembership(
  identity: GitHubMembershipIdentity,
  env: GitHubMembershipEnv,
  normalizedPolicy?: GitHubMembershipPolicy,
): Promise<void> {
  const policy = normalizedPolicy ?? githubMembershipPolicy(identity, env);
  await withGitHubRequestDeadline((deadline) => verifyMembership(identity, policy, deadline));
}

async function verifyMembership(
  identity: GitHubMembershipIdentity,
  policy: GitHubMembershipPolicy,
  deadline: GitHubRequestDeadline,
): Promise<void> {
  if ((membershipRetryAt.get(identity.tokenID) ?? 0) > Date.now()) {
    throw new GitHubTransientError(
      "GitHub requested a delay before verifying this credential again.",
    );
  }
  try {
    await requireExactGitHubAccount(identity.accessToken, identity.owner, identity.login, deadline);
    await requireExactGitHubMembership(identity.accessToken, identity.login, policy, deadline);
  } catch (error) {
    if (error instanceof GitHubRateLimitError && error.retryAt > Date.now()) {
      membershipRetryAt.set(
        identity.tokenID,
        Math.max(membershipRetryAt.get(identity.tokenID) ?? 0, error.retryAt),
      );
      trimMembershipCache(membershipRetryAt);
    }
    throw error;
  }
}

export function githubMembershipPolicy(
  identity: Pick<GitHubMembershipIdentity, "owner" | "org" | "login">,
  env: GitHubMembershipEnv,
): GitHubMembershipPolicy {
  requireSafeGitHubRevocationConfig(env);
  if (githubUserIsRevoked(identity, env)) {
    throw new GitHubAuthorizationError(`GitHub user ${identity.login} has been revoked.`);
  }
  const org = identity.org.trim().toLowerCase();
  const allowedOrgs = allowedGitHubOrgs(env);
  if (!allowedOrgs.includes(org)) {
    throw new GitHubAuthorizationError(`GitHub organization ${identity.org} is no longer allowed.`);
  }
  const configuredTeams = allowedGitHubTeams(env, org)
    .map((team) => teamKey(team.org, team.slug))
    .toSorted();
  const normalizedTeams = [...new Set(configuredTeams)];
  const allowedTeams = normalizedTeams.filter((team) => team.startsWith(`${org}/`));
  if (normalizedTeams.length > 0 && allowedTeams.length === 0) {
    throw new GitHubAuthorizationError(
      `GitHub organization ${org} has no allowed team configured.`,
    );
  }
  return {
    org,
    allowedTeams,
    cacheKey: JSON.stringify([[...new Set(allowedOrgs)].toSorted(), normalizedTeams]),
  };
}

function githubUserIsRevoked(
  identity: Pick<GitHubMembershipIdentity, "owner">,
  env: Pick<GitHubMembershipEnv, "CRABBOX_GITHUB_REVOKED_USERS">,
): boolean {
  const owner = identity.owner.trim().toLowerCase();
  return envList(env.CRABBOX_GITHUB_REVOKED_USERS).some((entry) => {
    if (entry.startsWith("owner:")) return entry.slice("owner:".length) === owner;
    return entry === owner;
  });
}

function requireSafeGitHubRevocationConfig(
  env: Pick<GitHubMembershipEnv, "CRABBOX_GITHUB_REVOKED_USERS">,
): void {
  const invalid = envList(env.CRABBOX_GITHUB_REVOKED_USERS).find((entry) => {
    if (githubAccountID(entry) !== undefined) return false;
    return (
      !entry.startsWith("owner:") || githubAccountID(entry.slice("owner:".length)) === undefined
    );
  });
  if (invalid) {
    throw new GitHubAuthorizationError(
      "CRABBOX_GITHUB_REVOKED_USERS contains a mutable or invalid selector. Replace email or login selectors with github:<numeric-id>.",
    );
  }
}

async function requireExactGitHubAccount(
  accessToken: string,
  owner: string,
  login: string,
  deadline: GitHubRequestDeadline,
): Promise<void> {
  const expectedID = githubAccountID(owner);
  if (expectedID === undefined) {
    throw new GitHubAuthorizationError(
      "This GitHub session uses a legacy mutable identity. Log in again.",
    );
  }
  const response = await deadline.api("/user", accessToken);
  if (!response.ok) {
    throw await githubResponseError(
      response,
      `Could not verify GitHub user ${login}: GitHub returned ${response.status}.`,
      deadline,
    );
  }
  const user = await deadline.json<GitHubUser>(response);
  if (typeof user.id !== "number" || !Number.isSafeInteger(user.id) || user.id !== expectedID) {
    throw new GitHubAuthorizationError("The GitHub credential no longer matches this session.");
  }
}

export function githubAccountID(owner: string): number | undefined {
  const match = /^github:([1-9][0-9]*)$/.exec(owner.trim().toLowerCase());
  if (!match) return undefined;
  const value = Number(match[1]);
  return Number.isSafeInteger(value) ? value : undefined;
}

async function requireExactGitHubMembership(
  accessToken: string,
  login: string,
  policy: GitHubMembershipPolicy,
  deadline: GitHubRequestDeadline,
): Promise<string> {
  const exactOrg = policy.org;
  const response = await deadline.api(
    `/user/memberships/orgs/${encodeURIComponent(exactOrg)}`,
    accessToken,
  );
  if (!response.ok) {
    throw await githubResponseError(
      response,
      `GitHub user ${login} is not an active member of ${exactOrg}.`,
      deadline,
    );
  }
  const membership = await deadline.json<{
    state?: string;
    organization?: { login?: string };
  }>(response);
  if (membership.state !== "active" || membership.organization?.login?.toLowerCase() !== exactOrg) {
    throw new GitHubAuthorizationError(
      `GitHub user ${login} is not an active member of ${exactOrg}.`,
    );
  }
  await requireAllowedTeamMembership(accessToken, login, policy, deadline);
  return membership.organization.login || exactOrg;
}

async function requireAllowedTeamMembership(
  accessToken: string,
  login: string,
  policy: GitHubMembershipPolicy,
  deadline: GitHubRequestDeadline,
): Promise<void> {
  if (policy.allowedTeams.length === 0) return;
  const allowedKeys = new Set(policy.allowedTeams);
  for (const team of await userGitHubTeams(accessToken, deadline)) {
    const teamOrg = team.organization?.login?.toLowerCase() ?? "";
    const teamSlug = team.slug?.toLowerCase() ?? "";
    if (teamOrg && teamSlug && allowedKeys.has(teamKey(teamOrg, teamSlug))) return;
  }
  throw new GitHubAuthorizationError(
    `GitHub user ${login} is not a member of an allowed team in ${policy.org}.`,
  );
}

function allowedGitHubOrgs(env: GitHubMembershipEnv): string[] {
  const raw = env.CRABBOX_GITHUB_ALLOWED_ORGS || env.CRABBOX_GITHUB_ALLOWED_ORG;
  const configured = envList(raw);
  if (configured.length > 0) return configured;
  return envList(env.CRABBOX_DEFAULT_ORG);
}

function allowedGitHubTeams(env: GitHubMembershipEnv, defaultOrg: string): AllowedGitHubTeam[] {
  const plural = env.CRABBOX_GITHUB_ALLOWED_TEAMS;
  const raw =
    plural === undefined || plural.trim() === "" ? env.CRABBOX_GITHUB_ALLOWED_TEAM : plural;
  if (raw === undefined || raw.trim() === "") return [];
  const values = raw.split(",").map((value) => value.trim().toLowerCase());
  if (values.some((value) => value === "")) throw invalidAllowedTeamConfig();
  return values.map((value) => parseAllowedGitHubTeam(value, defaultOrg));
}

function parseAllowedGitHubTeam(value: string, defaultOrg: string): AllowedGitHubTeam {
  const segments = value.split("/");
  if (segments.length > 2) throw invalidAllowedTeamConfig();
  const [org, slug] = segments.length === 2 ? segments : [defaultOrg, segments[0]];
  if (!validGitHubOrgSelector(org) || !validGitHubTeamSlug(slug)) {
    throw invalidAllowedTeamConfig();
  }
  return { org, slug };
}

function validGitHubOrgSelector(value: string | undefined): value is string {
  return Boolean(
    value &&
    value.length <= 39 &&
    /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/.test(value) &&
    !value.includes("--"),
  );
}

function validGitHubTeamSlug(value: string | undefined): value is string {
  return Boolean(value && value.length <= 100 && /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/.test(value));
}

function invalidAllowedTeamConfig(): GitHubAuthorizationError {
  return new GitHubAuthorizationError(
    "CRABBOX_GITHUB_ALLOWED_TEAMS contains an invalid entry. Use team-slug or org/team-slug without empty entries.",
  );
}

async function userGitHubTeams(
  accessToken: string,
  deadline: GitHubRequestDeadline,
): Promise<GitHubTeam[]> {
  const teams: GitHubTeam[] = [];
  for (let page = 1; page <= maxGitHubTeamPages; page += 1) {
    // oxlint-disable-next-line eslint/no-await-in-loop -- each page determines whether another exists.
    const response = await deadline.api(`/user/teams?per_page=100&page=${page}`, accessToken);
    if (!response.ok) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- classify the current page response before advancing.
      throw await githubResponseError(
        response,
        `Could not verify GitHub team membership: GitHub returned ${response.status}.`,
        deadline,
      );
    }
    // oxlint-disable-next-line eslint/no-await-in-loop -- parse the current page before continuing.
    const pageTeams = await deadline.json<GitHubTeam[]>(response);
    teams.push(...pageTeams);
    if (pageTeams.length < 100) return teams;
  }
  return teams;
}

function membershipCacheKey(
  identity: Pick<GitHubMembershipIdentity, "tokenID" | "owner" | "org">,
  policy: GitHubMembershipPolicy,
): string {
  return JSON.stringify([
    identity.tokenID,
    identity.owner.toLowerCase(),
    identity.org.toLowerCase(),
    policy.cacheKey,
  ]);
}

function membershipCacheSeconds(
  env: Pick<GitHubMembershipEnv, "CRABBOX_GITHUB_MEMBERSHIP_CACHE_SECONDS">,
): number {
  const value = Number(env.CRABBOX_GITHUB_MEMBERSHIP_CACHE_SECONDS?.trim());
  if (!Number.isFinite(value) || value < 0) return defaultMembershipCacheSeconds;
  return Math.min(maxMembershipCacheSeconds, Math.trunc(value));
}

function trimMembershipCache(cache = membershipCache): void {
  const now = Date.now();
  for (const [key, expiresAt] of cache) {
    if (expiresAt <= now) cache.delete(key);
  }
  while (cache.size > membershipCacheMaxEntries) {
    const oldest = cache.keys().next().value;
    if (oldest === undefined) break;
    cache.delete(oldest);
  }
}

function envList(value: string | undefined): string[] {
  return (value ?? "")
    .split(",")
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
}

function teamKey(org: string, slug: string): string {
  return `${org.toLowerCase()}/${slug.toLowerCase()}`;
}

class GitHubRateLimitError extends GitHubTransientError {
  readonly retryAt: number;

  constructor(message: string, response: Response) {
    super(message);
    const value = response.headers.get("retry-after") ?? "";
    const now = Date.now();
    const until = /^[0-9]+$/.test(value)
      ? now + Number(value) * 1000
      : /^(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun)[a-z]*[, ]/.test(value)
        ? Date.parse(value)
        : 0;
    this.retryAt = Math.min(until, now + maxMembershipCacheSeconds * 1000);
  }
}

async function githubResponseError(
  response: Response,
  message: string,
  deadline: GitHubRequestDeadline,
): Promise<Error> {
  if (response.status === 429) return new GitHubRateLimitError(message, response);
  if (response.status >= 500) {
    return new GitHubTransientError(message);
  }
  if (response.status === 401) return new GitHubCredentialError(message);
  if (response.status !== 403) return new GitHubAuthorizationError(message);

  const sso = response.headers.get("x-github-sso")?.trim().toLowerCase() ?? "";
  if (/^required(?:;|$)/.test(sso)) return new GitHubCredentialError(message);

  const details = await githubErrorDetails(response, deadline);
  if (github403RequiresReauthentication(details)) return new GitHubCredentialError(message);
  if (
    response.headers.get("x-ratelimit-remaining") === "0" ||
    response.headers.has("retry-after") ||
    details.message.includes("secondary rate limit")
  ) {
    deadline.observeBackoff(response, true);
    return new GitHubRateLimitError(message, response);
  }
  return new GitHubAuthorizationError(message);
}

async function githubErrorDetails(
  response: Response,
  deadline: GitHubRequestDeadline,
): Promise<{ message: string; documentationURL: string }> {
  try {
    const body = await deadline.json<{ message?: unknown; documentation_url?: unknown } | null>(
      response,
    );
    return {
      message: typeof body?.message === "string" ? body.message.trim().toLowerCase() : "",
      documentationURL:
        typeof body?.documentation_url === "string"
          ? body.documentation_url.trim().toLowerCase()
          : "",
    };
  } catch (error) {
    if (error instanceof SyntaxError) return { message: "", documentationURL: "" };
    if (error instanceof GitHubTransientError) throw error;
    throw new GitHubTransientError("Could not read GitHub's response.", { cause: error });
  }
}

function github403RequiresReauthentication(details: {
  message: string;
  documentationURL: string;
}): boolean {
  if (
    details.message === "bad credentials" ||
    details.message.includes("resource protected by organization saml enforcement") ||
    details.message.includes("oauth app access restrictions") ||
    /\b(?:token|credentials?) (?:has |have |is |are )?(?:expired|revoked|invalid)\b/.test(
      details.message,
    ) ||
    /\b(?:expired|revoked|invalid) (?:token|credentials?)\b/.test(details.message)
  ) {
    return true;
  }
  return (
    details.documentationURL.startsWith("https://docs.github.com/") &&
    (details.documentationURL.includes("/token-expiration-and-revocation") ||
      details.documentationURL.includes("#saml-sso-authentication"))
  );
}

export class GitHubAuthorizationError extends Error {}

export class GitHubCredentialError extends GitHubAuthorizationError {}

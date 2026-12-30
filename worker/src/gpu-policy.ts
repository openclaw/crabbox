import type { LeaseConfig } from "./config";
import { githubAccountID } from "./github-membership";
import type { Env, LeaseRequest, Provider } from "./types";

type GPUAllowlistEnv = Pick<Env, "CRABBOX_GPU_ALLOWED_OWNERS">;

export type GPUAllowlistConfig =
  | { valid: true; allowedOwners: ReadonlySet<string> }
  | { valid: false; reason: "not_configured" | "invalid_selector"; message: string };

export type GPUAllocationDecision =
  | { allowed: true; owner: string }
  | { allowed: false; error: "gpu_allocation_forbidden" | "gpu_policy_invalid"; message: string };

const awsGPUOrAcceleratorPattern = /^(?:p|gr?|inf|trn|dl)[0-9][a-z0-9-]*\.[a-z0-9]+$/;
const azureGPUPattern = /^n(?:c|d|g|v)[0-9][a-z0-9_]*$/;
const gcpGPUPattern = /^(?:a2|a3|a4|a4x|g2|g4)(?:-[a-z0-9]+)+$/;
const ovhGPUPattern =
  /^(?:t1|t2|l4|l40s|a10|a100|h100|h200|b200|v100|rtx[0-9a-z]*)(?:-[a-z0-9]+)*$/;
const genericGPUTokenPattern = /(?:^|[-_./])gpu(?:$|[-_./])/;
const hetznerGPUPattern = /(?:^|[-_./])gex[0-9]+(?:$|[-_./])/;

function envList(value: string | undefined): string[] {
  return (value ?? "")
    .split(",")
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
}

/**
 * Classifies cloud instance types and flavors backed by GPUs or AI accelerators.
 * Non-GPU CPU instance families return false.
 */
export function isGPUServerType(provider: Provider, rawServerType: string): boolean {
  const serverType = rawServerType.trim().toLowerCase();
  if (!serverType) return false;
  if (genericGPUTokenPattern.test(serverType)) return true;

  switch (provider) {
    case "aws":
      return awsGPUOrAcceleratorPattern.test(serverType);
    case "azure":
      return azureGPUPattern.test(serverType.replace(/^standard_/, ""));
    case "gcp": {
      const name = serverType.slice(serverType.lastIndexOf("/") + 1);
      return gcpGPUPattern.test(name);
    }
    case "ovh":
      return ovhGPUPattern.test(serverType);
    case "hetzner":
      return hetznerGPUPattern.test(serverType);
    default:
      return false;
  }
}

export function collectRequestedGPUServerTypes(
  config: Pick<LeaseConfig, "provider" | "serverType" | "awsInstanceTypes">,
  input?: Partial<Pick<LeaseRequest, "serverType" | "awsInstanceTypes">>,
  extraCandidates: readonly string[] = [],
): string[] {
  const candidates = [
    config.serverType,
    input?.serverType ?? "",
    ...(config.awsInstanceTypes ?? []),
    ...(input?.awsInstanceTypes ?? []),
    ...extraCandidates,
  ];
  const matched = new Set<string>();
  for (const raw of candidates) {
    const trimmed = raw.trim();
    if (trimmed && isGPUServerType(config.provider, trimmed)) {
      matched.add(trimmed);
    }
  }
  return [...matched];
}

/**
 * Parses CRABBOX_GPU_ALLOWED_OWNERS strictly as immutable github:<numeric-id> entries.
 * An optional owner: prefix is accepted to match CRABBOX_GITHUB_REVOKED_USERS.
 * Missing, empty, or malformed/mutable configuration fails closed.
 */
export function parseGPUAllowedOwners(env: GPUAllowlistEnv): GPUAllowlistConfig {
  const entries = envList(env.CRABBOX_GPU_ALLOWED_OWNERS);
  if (entries.length === 0) {
    return {
      valid: false,
      reason: "not_configured",
      message: "GPU allocations are disabled because CRABBOX_GPU_ALLOWED_OWNERS is not configured.",
    };
  }
  const allowedOwners = new Set<string>();
  for (const entry of entries) {
    const normalized = entry.startsWith("owner:") ? entry.slice("owner:".length) : entry;
    const accountID = githubAccountID(normalized);
    if (accountID === undefined || normalized !== `github:${accountID}`) {
      return {
        valid: false,
        reason: "invalid_selector",
        message:
          "CRABBOX_GPU_ALLOWED_OWNERS contains a mutable or invalid selector. Use comma-separated github:<numeric-id> owners.",
      };
    }
    allowedOwners.add(normalized);
  }
  return { valid: true, allowedOwners };
}

/**
 * Authorizes a GPU allocation strictly against CRABBOX_GPU_ALLOWED_OWNERS using
 * immutable github:<numeric-id> identity. Role-based admin auth does not grant access.
 */
export function authorizeGPUAllocation(
  request: Request,
  env: GPUAllowlistEnv,
): GPUAllocationDecision {
  const policy = parseGPUAllowedOwners(env);
  if (!policy.valid) {
    return {
      allowed: false,
      error: "gpu_policy_invalid",
      message: policy.message,
    };
  }
  if (request.headers.get("x-crabbox-auth") !== "github") {
    return {
      allowed: false,
      error: "gpu_allocation_forbidden",
      message:
        "GPU allocations require an immutable GitHub owner identity listed in CRABBOX_GPU_ALLOWED_OWNERS.",
    };
  }
  const owner = (request.headers.get("x-crabbox-owner") ?? "").trim().toLowerCase();
  const accountID = githubAccountID(owner);
  if (accountID === undefined || owner !== `github:${accountID}`) {
    return {
      allowed: false,
      error: "gpu_allocation_forbidden",
      message: "GPU allocations require a verified immutable github:<numeric-id> owner identity.",
    };
  }
  if (!policy.allowedOwners.has(owner)) {
    return {
      allowed: false,
      error: "gpu_allocation_forbidden",
      message: `Owner ${owner} is not permitted to allocate GPU leases.`,
    };
  }
  return { allowed: true, owner };
}

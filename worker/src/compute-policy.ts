import type { LeaseConfig } from "./config";
import { githubAccountID } from "./github-membership";
import type { Env, LeaseRequest, Provider } from "./types";

type StandardComputeEnv = Pick<
  Env,
  | "CRABBOX_STANDARD_COMPUTE_ONLY"
  | "CRABBOX_STANDARD_COMPUTE_ALLOWED_CLASSES"
  | "CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS"
>;

export type NonStandardComputeDecision =
  | { allowed: true }
  | {
      allowed: false;
      error: "nonstandard_compute_forbidden" | "compute_policy_invalid";
      message: string;
      reasons: string[];
    };

export const defaultStandardComputeClasses = ["tiny", "small", "standard", "fast"] as const;

const awsOversizedPattern = /\.(?:24|32|48|56|96|112)xlarge$/i;
const awsNonStandardFamilyPattern = /^(?:u-|hpc[0-9]|x[12][a-z0-9]*\.)/i;
const awsMetalPattern = /\.metal(?:-|$)/i;

function envList(value: string | undefined): string[] {
  return (value ?? "")
    .split(",")
    .map((item) => item.trim().toLowerCase())
    .filter(Boolean);
}

export function standardComputeOnlyEnabled(
  env: Pick<Env, "CRABBOX_STANDARD_COMPUTE_ONLY">,
): boolean {
  const raw = env.CRABBOX_STANDARD_COMPUTE_ONLY?.trim().toLowerCase();
  return raw === "true" || raw === "1";
}

export function standardComputeAllowedClasses(
  env: Pick<Env, "CRABBOX_STANDARD_COMPUTE_ALLOWED_CLASSES">,
): ReadonlySet<string> {
  const configured = envList(env.CRABBOX_STANDARD_COMPUTE_ALLOWED_CLASSES);
  return new Set(configured.length > 0 ? configured : defaultStandardComputeClasses);
}

export function isNonStandardAzureVMSize(rawSize: string): boolean {
  const size = rawSize
    .trim()
    .toLowerCase()
    .replace(/^standard_/, "");
  if (!size) return false;
  if (/^(?:m|hb|hc|hx)[0-9]/.test(size)) return true;
  const vcpu = /^[a-z]+([0-9]+)/.exec(size);
  return vcpu !== null && Number(vcpu[1]) >= 96;
}

/**
 * Classifies non-standard AWS EC2 instance types (bare-metal, HPC, high-memory,
 * or 24xlarge+ sizes). GPU/accelerator families are separately gated by gpu-policy.ts.
 */
export function isNonStandardAWSInstanceType(rawInstanceType: string): boolean {
  const instanceType = rawInstanceType.trim().toLowerCase();
  if (!instanceType) return false;
  return (
    awsMetalPattern.test(instanceType) ||
    awsOversizedPattern.test(instanceType) ||
    awsNonStandardFamilyPattern.test(instanceType)
  );
}

export function isNonStandardGCPMachineType(rawType: string): boolean {
  const normalized = rawType.trim().toLowerCase();
  const name = normalized.slice(normalized.lastIndexOf("/") + 1);
  if (!name) return false;
  if (/^(?:h3|h4d|m1|m2|m3|m4|x4|x5)(?:-|$)/.test(name)) return true;
  const vcpu = /-([0-9]+)$/.exec(name);
  return vcpu !== null && Number(vcpu[1]) >= 96;
}

export function isNonStandardOVHFlavor(rawFlavor: string): boolean {
  const flavor = rawFlavor.trim().toLowerCase();
  if (!flavor) return false;
  if (/^(?:r[0-9]|i[0-9]|bm(?:-|$))/.test(flavor)) return true;
  const ram = /^[a-z][0-9]+-([0-9]+)$/.exec(flavor);
  return ram !== null && Number(ram[1]) >= 256;
}

export function nonStandardComputeReasons(
  config: Pick<
    LeaseConfig,
    "provider" | "class" | "serverType" | "awsInstanceTypes" | "hostID" | "awsMacHostID"
  >,
  input:
    | Partial<
        Pick<
          LeaseRequest,
          "class" | "serverType" | "awsInstanceTypes" | "hostID" | "hostId" | "awsMacHostID"
        >
      >
    | undefined,
  env: Pick<Env, "CRABBOX_STANDARD_COMPUTE_ALLOWED_CLASSES">,
): string[] {
  const reasons: string[] = [];
  const allowedClasses = standardComputeAllowedClasses(env);
  const requestedClass = (config.class || input?.class || "").trim().toLowerCase();
  if (!requestedClass || !allowedClasses.has(requestedClass)) {
    reasons.push(`class:${requestedClass || "unset"}`);
  }
  if (
    config.hostID ||
    config.awsMacHostID ||
    input?.hostID ||
    input?.hostId ||
    input?.awsMacHostID
  ) {
    reasons.push("dedicated_host");
  }
  const provider: Provider = config.provider;
  if (provider === "azure") {
    const candidates = [config.serverType, input?.serverType ?? ""];
    for (const raw of new Set(candidates.map((item) => item.trim()).filter(Boolean))) {
      if (isNonStandardAzureVMSize(raw)) {
        reasons.push(`azure:${raw}`);
      }
    }
  }
  if (provider === "gcp") {
    const candidates = [config.serverType, input?.serverType ?? ""];
    for (const raw of new Set(candidates.map((item) => item.trim()).filter(Boolean))) {
      if (isNonStandardGCPMachineType(raw)) {
        reasons.push(`gcp:${raw}`);
      }
    }
  }
  if (provider === "ovh") {
    const candidates = [config.serverType, input?.serverType ?? ""];
    for (const raw of new Set(candidates.map((item) => item.trim()).filter(Boolean))) {
      if (isNonStandardOVHFlavor(raw)) {
        reasons.push(`ovh:${raw}`);
      }
    }
  }
  if (provider === "aws") {
    const candidates = [
      config.serverType,
      input?.serverType ?? "",
      ...(config.awsInstanceTypes ?? []),
      ...(input?.awsInstanceTypes ?? []),
    ];
    for (const raw of new Set(candidates.map((item) => item.trim()).filter(Boolean))) {
      if (isNonStandardAWSInstanceType(raw)) {
        reasons.push(`aws:${raw}`);
      }
    }
  }
  if (provider === "hetzner") {
    const candidates = [config.serverType, input?.serverType ?? ""];
    for (const raw of new Set(candidates.map((item) => item.trim()).filter(Boolean))) {
      if (isNonStandardHetznerServerType(raw)) {
        reasons.push(`hetzner:${raw}`);
      }
    }
  }
  return reasons;
}

export function isNonStandardHetznerServerType(rawType: string): boolean {
  const serverType = rawType.trim().toLowerCase();
  if (!serverType) return false;
  return /^ccx(?:53|63)$/.test(serverType);
}

function parseNonStandardAllowedOwners(
  env: Pick<Env, "CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS">,
): { valid: true; allowedOwners: ReadonlySet<string> } | { valid: false; message: string } {
  const entries = envList(env.CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS);
  if (entries.length === 0) {
    return { valid: true, allowedOwners: new Set() };
  }
  const allowedOwners = new Set<string>();
  for (const entry of entries) {
    const normalized = entry.startsWith("owner:") ? entry.slice("owner:".length) : entry;
    const accountID = githubAccountID(normalized);
    if (accountID === undefined || normalized !== `github:${accountID}`) {
      return {
        valid: false,
        message:
          "CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS contains a mutable or invalid selector. Use comma-separated github:<numeric-id> owners.",
      };
    }
    allowedOwners.add(normalized);
  }
  return { valid: true, allowedOwners };
}

/**
 * When CRABBOX_STANDARD_COMPUTE_ONLY is enabled, rejects non-standard compute
 * unless the caller presents an immutable github:<numeric-id> identity listed
 * in CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS. Admin role does not bypass.
 */
export function authorizeComputePolicy(
  request: Request,
  config: Pick<
    LeaseConfig,
    "provider" | "class" | "serverType" | "awsInstanceTypes" | "hostID" | "awsMacHostID"
  >,
  input:
    | Partial<
        Pick<
          LeaseRequest,
          "class" | "serverType" | "awsInstanceTypes" | "hostID" | "hostId" | "awsMacHostID"
        >
      >
    | undefined,
  env: StandardComputeEnv,
): NonStandardComputeDecision {
  if (!standardComputeOnlyEnabled(env)) {
    return { allowed: true };
  }
  const reasons = nonStandardComputeReasons(config, input, env);
  if (reasons.length === 0) {
    return { allowed: true };
  }
  const policy = parseNonStandardAllowedOwners(env);
  if (!policy.valid) {
    return {
      allowed: false,
      error: "compute_policy_invalid",
      message: policy.message,
      reasons,
    };
  }
  if (request.headers.get("x-crabbox-auth") !== "github") {
    return {
      allowed: false,
      error: "nonstandard_compute_forbidden",
      message:
        "Non-standard compute requires an immutable GitHub owner listed in CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS.",
      reasons,
    };
  }
  const owner = (request.headers.get("x-crabbox-owner") ?? "").trim().toLowerCase();
  const accountID = githubAccountID(owner);
  if (
    accountID === undefined ||
    owner !== `github:${accountID}` ||
    !policy.allowedOwners.has(owner)
  ) {
    return {
      allowed: false,
      error: "nonstandard_compute_forbidden",
      message: `Owner ${owner || "unknown"} is not permitted to request non-standard compute (${reasons.join(", ")}).`,
      reasons,
    };
  }
  return { allowed: true };
}

export type SSHKEXPolicy = "provider-default" | "hybrid-required" | "classical-only";

export class SSHKEXPolicyError extends Error {
  constructor(reason: string, options?: ErrorOptions) {
    super(`workspace SSH KEX policy: ${reason}; no weaker retry was attempted`, options);
    this.name = "SSHKEXPolicyError";
  }
}

export function parseSSHKEXPolicy(value?: string): SSHKEXPolicy {
  switch (value?.trim() || "provider-default") {
    case "provider-default":
      return "provider-default";
    case "hybrid-required":
      return "hybrid-required";
    case "classical-only":
      return "classical-only";
    default:
      throw new SSHKEXPolicyError("expected provider-default, hybrid-required, or classical-only");
  }
}

// This descriptor belongs to the locked ssh2 provider. It cannot select a
// subprocess or move the workspace private key to another implementation.
export function workspaceSSHKEXAlgorithms(policy: SSHKEXPolicy): { kex?: ["curve25519-sha256"] } {
  switch (policy) {
    case "provider-default":
      return {};
    case "classical-only":
      return { kex: ["curve25519-sha256"] };
    case "hybrid-required":
      throw new SSHKEXPolicyError(
        "locked ssh2 does not support hybrid-required; use a separately authorized classical-only request or a qualified provider",
      );
    default:
      throw new SSHKEXPolicyError("invalid policy");
  }
}

export function workspaceSSHKEXPolicyError(value?: string): string | undefined {
  try {
    workspaceSSHKEXAlgorithms(parseSSHKEXPolicy(value));
    return undefined;
  } catch (error) {
    if (error instanceof SSHKEXPolicyError) return error.message;
    throw error;
  }
}

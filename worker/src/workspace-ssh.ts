import ssh2, { type Client as SSHClient } from "ssh2";

import {
  SSHKEXPolicyError,
  workspaceSSHKEXAlgorithms,
  type SSHKEXPolicy,
} from "./ssh-crypto-policy";
import type { LeaseRecord } from "./types";

const { Client: SSHClientConstructor } = ssh2;
const workspaceTerminalSSHReadyTimeoutMs = 2 * 60_000;

export async function connectWorkspaceSSH(
  privateKey: string,
  expectedHostKey: string,
  lease: LeaseRecord,
  options: {
    kexPolicy?: SSHKEXPolicy;
    shouldStop?: () => boolean;
    connecting?: (client: SSHClient) => void;
  } = {},
): Promise<SSHClient> {
  const policy = options.kexPolicy ?? "provider-default";
  const kex = workspaceSSHKEXAlgorithms(policy);
  const readyDeadline = Date.now() + workspaceTerminalSSHReadyTimeoutMs;
  const ports = uniqueNonEmpty([lease.sshPort, ...(lease.sshFallbackPorts ?? [])]);
  let lastError: unknown = new Error("workspace SSH service is not ready");
  let observedHostKey = "";
  while (Date.now() < readyDeadline) {
    if (options.shouldStop?.()) throw new Error("workspace connection closed");
    for (const port of ports) {
      if (options.shouldStop?.()) throw new Error("workspace connection closed");
      const candidate = new SSHClientConstructor();
      options.connecting?.(candidate);
      try {
        if (options.shouldStop?.()) throw new Error("workspace connection closed");
        // oxlint-disable-next-line eslint/no-await-in-loop -- SSH readiness retries are sequential.
        await new Promise<void>((resolve, reject) => {
          let settled = false;
          const settle = (callback: () => void) => {
            if (settled) return;
            settled = true;
            callback();
          };
          candidate
            .once("ready", () => settle(resolve))
            .once("error", (error) => settle(() => reject(error)))
            .once("close", () =>
              settle(() => reject(new Error("SSH connection closed before ready"))),
            )
            .connect({
              host: lease.host,
              port: Number.parseInt(port || "22", 10) || 22,
              username: lease.sshUser || "root",
              privateKey,
              readyTimeout: 10_000,
              keepaliveInterval: 15_000,
              keepaliveCountMax: 3,
              algorithms: {
                ...kex,
                serverHostKey: ["ssh-ed25519"],
                cipher: ["aes128-ctr", "aes192-ctr", "aes256-ctr"],
                hmac: [
                  "hmac-sha2-256-etm@openssh.com",
                  "hmac-sha2-512-etm@openssh.com",
                  "hmac-sha2-256",
                  "hmac-sha2-512",
                ],
              },
              hostHash: "sha256",
              hostVerifier: (fingerprint: string) => {
                observedHostKey = fingerprint;
                return expectedHostKey === fingerprint;
              },
            });
        });
        if (options.shouldStop?.()) {
          candidate.end();
          throw new Error("workspace connection closed");
        }
        return candidate;
      } catch (error) {
        lastError = error;
        candidate.end();
        if (options.shouldStop?.()) {
          throw new Error("workspace connection closed", { cause: error });
        }
        if (policy !== "provider-default" && !retryableWorkspaceSSHConnectionError(error)) {
          throw new SSHKEXPolicyError("ssh2 rejected negotiation, authentication, or host trust", {
            cause: error,
          });
        }
      }
    }
    if (!options.shouldStop?.() && Date.now() < readyDeadline) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- delay before the next SSH sweep.
      await new Promise<void>((resolve) => setTimeout(resolve, 2_000));
    }
  }
  if (observedHostKey && observedHostKey !== expectedHostKey) {
    throw new Error(
      `workspace SSH host key mismatch expected=${expectedHostKey.slice(0, 16)} observed=${observedHostKey.slice(0, 16)}`,
    );
  }
  throw lastError;
}

function retryableWorkspaceSSHConnectionError(error: unknown): boolean {
  const code = (error as { code?: unknown } | null)?.code;
  return (
    typeof code === "string" &&
    ["ECONNREFUSED", "ETIMEDOUT", "EHOSTUNREACH", "ENETUNREACH", "ENOTFOUND", "EAI_AGAIN"].includes(
      code,
    )
  );
}

function uniqueNonEmpty(values: Array<string | undefined>): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const value of values) {
    const normalized = (value || "").trim();
    if (normalized && !seen.has(normalized)) {
      seen.add(normalized);
      out.push(normalized);
    }
  }
  return out;
}

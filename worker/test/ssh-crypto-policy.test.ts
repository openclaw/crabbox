import { createHash } from "node:crypto";
import type { EventEmitter } from "node:events";
import { createRequire } from "node:module";
import type { AddressInfo } from "node:net";

import { describe, expect, it } from "vitest";

import {
  parseSSHKEXPolicy,
  SSHKEXPolicyError,
  workspaceSSHKEXAlgorithms,
  workspaceSSHKEXPolicyError,
} from "../src/ssh-crypto-policy";
import { generateSSHHostKeyPair } from "../src/ssh-host-key";
import type { LeaseRecord } from "../src/types";
import { connectWorkspaceSSH } from "../src/workspace-ssh";

// Crabbox's production declaration deliberately exposes only the client API.
// These test-only types describe the real locked supplier's loopback server.
interface TestAuthContext {
  method: string;
  username: string;
  key: { algo: string; data: Buffer };
  blob: Buffer;
  signature?: Buffer;
  hashAlgo?: string;
  accept(): void;
  reject(): void;
}
interface TestConnection extends EventEmitter {
  end(): void;
}
interface TestServer extends EventEmitter {
  listen(port: number, host: string, callback: () => void): void;
  address(): AddressInfo;
  close(callback: () => void): void;
}
interface TestParsedKey {
  type: string;
  getPublicSSH(): Buffer;
  verify(blob: Buffer, signature: Buffer, hashAlgorithm?: string): boolean | Error;
}
const wireSSH = createRequire(import.meta.url)("ssh2") as {
  Server: new (
    options: { hostKeys: string[]; algorithms: { kex: string[] } },
    connected: (client: TestConnection) => void,
  ) => TestServer;
  utils: { parseKey(key: string): TestParsedKey };
};

async function realWorkspaceSSHPeer() {
  const host = generateSSHHostKeyPair("test host");
  const user = generateSSHHostKeyPair("test user");
  const allowed = wireSSH.utils.parseKey(user.public);
  const clients = new Set<TestConnection>();
  const negotiated: string[] = [];
  let authenticated = 0;
  const server = new wireSSH.Server(
    { hostKeys: [host.private], algorithms: { kex: ["curve25519-sha256"] } },
    (client) => {
      clients.add(client);
      client.on("close", () => clients.delete(client));
      client.on("error", () => {});
      client.on("handshake", (algorithms: { kex: string }) => negotiated.push(algorithms.kex));
      client.on("authentication", (ctx: TestAuthContext) => {
        if (
          ctx.method !== "publickey" ||
          ctx.username !== "alice" ||
          ctx.key.algo !== allowed.type ||
          !ctx.key.data.equals(allowed.getPublicSSH()) ||
          (ctx.signature && allowed.verify(ctx.blob, ctx.signature, ctx.hashAlgo) !== true)
        ) {
          ctx.reject();
          return;
        }
        ctx.accept();
      });
      client.on("ready", () => authenticated++);
    },
  );
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
  });
  const lease = {
    host: "127.0.0.1",
    sshPort: String(server.address().port),
    sshUser: "alice",
    sshFallbackPorts: [],
  } as LeaseRecord;
  const fingerprint = createHash("sha256")
    .update(Buffer.from(host.public.split(" ")[1], "base64"))
    .digest("hex");
  return {
    lease,
    privateKey: user.private,
    fingerprint,
    negotiated,
    authenticated: () => authenticated,
    close: () =>
      new Promise<void>((resolve) => {
        for (const client of clients) client.end();
        server.close(resolve);
      }),
  };
}

describe("workspace SSH KEX policy", () => {
  it("has a closed vocabulary and keeps the default provider algorithms", () => {
    expect(parseSSHKEXPolicy()).toBe("provider-default");
    expect(workspaceSSHKEXAlgorithms("provider-default")).toEqual({});
    expect(workspaceSSHKEXAlgorithms("classical-only")).toEqual({
      kex: ["curve25519-sha256"],
    });
    expect(() => parseSSHKEXPolicy("prefer-hybrid")).toThrow(SSHKEXPolicyError);
    expect(workspaceSSHKEXPolicyError("hybrid-required")).toContain("locked ssh2");
    expect(workspaceSSHKEXPolicyError("invalid")).toContain("expected provider-default");
  });

  it("negotiates classical-only through the real connector and locked supplier", async () => {
    const peer = await realWorkspaceSSHPeer();
    try {
      const client = await connectWorkspaceSSH(peer.privateKey, peer.fingerprint, peer.lease, {
        kexPolicy: "classical-only",
      });
      expect(peer.negotiated).toEqual(["curve25519-sha256"]);
      expect(peer.authenticated()).toBe(1);
      client.end();
    } finally {
      await peer.close();
    }
  });

  it("rejects required hybrid before client creation, then permits deliberate recovery", async () => {
    const peer = await realWorkspaceSSHPeer();
    let attempts = 0;
    try {
      await expect(
        connectWorkspaceSSH("unused invalid key", peer.fingerprint, peer.lease, {
          kexPolicy: "hybrid-required",
          connecting: () => attempts++,
        }),
      ).rejects.toThrow(SSHKEXPolicyError);
      expect(attempts).toBe(0);
      expect(peer.negotiated).toEqual([]);
      const client = await connectWorkspaceSSH(peer.privateKey, peer.fingerprint, peer.lease, {
        kexPolicy: "classical-only",
        connecting: () => attempts++,
      });
      expect(attempts).toBe(1);
      expect(peer.authenticated()).toBe(1);
      client.end();
    } finally {
      await peer.close();
    }
  });

  it("ends explicit host and authentication failures without a second attempt", async () => {
    const peer = await realWorkspaceSSHPeer();
    try {
      for (const [fingerprint, lease] of [
        ["0".repeat(64), peer.lease],
        [peer.fingerprint, { ...peer.lease, sshUser: "other" }],
      ] as const) {
        let attempts = 0;
        let originalError: Error | undefined;
        // oxlint-disable-next-line eslint/no-await-in-loop -- independent admission failures.
        const failure: unknown = await connectWorkspaceSSH(peer.privateKey, fingerprint, lease, {
          kexPolicy: "classical-only",
          connecting: (client) => {
            attempts++;
            client.once("error", (error) => {
              originalError = error;
            });
          },
        }).catch((error: unknown) => error);
        expect(failure).toBeInstanceOf(SSHKEXPolicyError);
        expect(originalError).toBeInstanceOf(Error);
        expect((failure as SSHKEXPolicyError).cause).toBe(originalError);
        expect((failure as SSHKEXPolicyError).message).toBe(
          "workspace SSH KEX policy: ssh2 rejected negotiation, authentication, or host trust; no weaker retry was attempted",
        );
        expect(attempts).toBe(1);
      }
      expect(peer.authenticated()).toBe(0);
    } finally {
      await peer.close();
    }
  });

  it("preserves the original SSH error when its owning workspace is cancelled", async () => {
    const peer = await realWorkspaceSSHPeer();
    try {
      for (const kexPolicy of ["provider-default", "classical-only"] as const) {
        let cancelled = false;
        let attempts = 0;
        let endCalls = 0;
        let originalError: Error | undefined;
        let clientClosed: Promise<void> | undefined;
        // oxlint-disable-next-line eslint/no-await-in-loop -- independent cancellation policies.
        const failure: unknown = await connectWorkspaceSSH(
          peer.privateKey,
          "0".repeat(64),
          peer.lease,
          {
            kexPolicy,
            shouldStop: () => cancelled,
            connecting: (client) => {
              attempts++;
              const end = client.end.bind(client);
              client.end = () => {
                endCalls++;
                return end();
              };
              clientClosed = new Promise<void>((resolve) => client.once("close", resolve));
              client.once("error", (error) => {
                originalError = error;
                cancelled = true;
              });
            },
          },
        ).catch((error: unknown) => error);
        expect(failure).toBeInstanceOf(Error);
        expect(originalError).toBeInstanceOf(Error);
        expect((failure as Error).cause).toBe(originalError);
        expect((failure as Error).message).toBe("workspace connection closed");
        expect(attempts).toBe(1);
        expect(endCalls).toBeGreaterThan(0);
        expect(clientClosed).toBeDefined();
        // oxlint-disable-next-line eslint/no-await-in-loop -- join the real cancelled client.
        await clientClosed;
      }
      expect(peer.authenticated()).toBe(0);
    } finally {
      await peer.close();
    }
  });

  it("does not create a client after the owning workspace is cancelled", async () => {
    let attempts = 0;
    await expect(
      connectWorkspaceSSH("unused", "unused", { sshPort: "22" } as LeaseRecord, {
        kexPolicy: "classical-only",
        shouldStop: () => true,
        connecting: () => attempts++,
      }),
    ).rejects.toThrow("workspace connection closed");
    expect(attempts).toBe(0);
  });
});

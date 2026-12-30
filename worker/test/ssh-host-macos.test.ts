import { describe, expect, it } from "vitest";

import type { CoordinatorRuntime } from "../src/coordinator-runtime";
import { SSHHostCoordinator } from "../src/ssh-host";
import { sshHostCloudProvider } from "../src/ssh-host-provider";
import type { Env, LeaseRecord } from "../src/types";
import { ProvisioningTestStorage } from "./provisioning-fixtures";

const hostID = "11111111-1111-4111-8111-111111111111";
const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
const env = { CRABBOX_DEFAULT_ORG: "example-org" } as Env;
function req(
  owner = "operator@example.com",
  admin = false,
  org = "example-org",
  method = "POST",
  body: unknown = {},
) {
  return new Request("http://localhost/v1/ssh-hosts", {
    method,
    headers: {
      "x-crabbox-owner": owner,
      "x-crabbox-org": org,
      "x-crabbox-admin": admin ? "true" : "false",
      "content-type": "application/json",
    },
    ...(method === "GET" ? {} : { body: JSON.stringify(body) }),
  });
}
function fixture() {
  const storage = new ProvisioningTestStorage();
  const runtime = {
    storage,
    runExclusive: async <T>(f: () => Promise<T>) => f(),
  } as CoordinatorRuntime;
  const coordinator = new SSHHostCoordinator(runtime, env);
  const route = (
    parts: string[],
    body: unknown = {},
    owner = "operator@example.com",
    admin = true,
    method = "POST",
    org = "example-org",
  ) => coordinator.route(req(owner, admin, org, method, body), ["v1", "ssh-hosts", ...parts]);
  const create = (id = "cbx_000000000001", owner = "borrower@example.com", extra = {}) =>
    coordinator.create(req(owner), {
      provider: "ssh-host",
      leaseID: id,
      sshPublicKey: key,
      target: "linux",
      architecture: "amd64",
      ...extra,
    });
  const beat = (report?: unknown) => route([hostID, "heartbeat"], { hostKey: key, report });
  return { runtime, route, create, beat };
}

describe("managed macOS guests", () => {
  it("requires the VM runtime identity and reserves one exclusive borrower", async () => {
    const f = fixture();
    const descriptor = {
      id: hostID,
      name: "macos-build-vm-1",
      target: "macos",
      architecture: "arm64",
      capabilities: ["build"],
      template: "macos-tools-v1",
      runtime: "macos-vm-user",
    };
    expect((await f.route([], { ...descriptor, runtime: "native-user" })).status).toBe(400);
    expect((await f.route([], descriptor)).status).toBe(201);
    expect(
      (await f.create(undefined, undefined, { target: "macos", architecture: "arm64" })).status,
    ).toBe(409);
    await f.beat();
    await f.route([hostID], { enabled: true }, undefined, true, "PATCH");
    const first = await f.create(undefined, undefined, { target: "macos", architecture: "arm64" });
    expect(first.ok).toBe(true);
    expect(
      (
        await f.create("cbx_000000000002", "other@example.com", {
          target: "macos",
          architecture: "arm64",
        })
      ).status,
    ).toBe(409);
  });
  it("allows portable identity only with managed allocation custody", () => {
    const f = fixture();
    const provider = sshHostCloudProvider(f.runtime, env);
    expect(provider.supportsReadyPoolTarget!({ target: "macos" } as LeaseRecord)).toBe(false);
    expect(
      provider.supportsReadyPoolTarget!({ target: "macos", sshHostAllocation: {} } as LeaseRecord),
    ).toBe(true);
  });
});

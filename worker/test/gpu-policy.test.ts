import { describe, expect, it } from "vitest";

import {
  authorizeGPUAllocation,
  collectRequestedGPUServerTypes,
  isGPUServerType,
  parseGPUAllowedOwners,
} from "../src/gpu-policy";

// Obviously fake IDs per AGENTS.md (no person-specific IDs in repo/tests).
const ALLOWED_OWNER_A = "github:10001";
const ALLOWED_OWNER_B = "github:10002";
const OTHER_ADMIN_OWNER = "github:20001";
const NON_ADMIN_OWNER = "github:30001";

function authRequest(headers: Record<string, string>): Request {
  return new Request("https://broker.example.test/v1/leases", {
    method: "POST",
    headers,
  });
}

describe("isGPUServerType", () => {
  it.each([
    ["aws", "p4d.24xlarge"],
    ["aws", "p5.48xlarge"],
    ["aws", "p5e.48xlarge"],
    ["aws", "p5en.48xlarge"],
    ["aws", "p6-b200.48xlarge"],
    ["aws", "g4dn.xlarge"],
    ["aws", "g5.2xlarge"],
    ["aws", "g6.12xlarge"],
    ["aws", "g6e.48xlarge"],
    ["aws", "gr6.4xlarge"],
    ["aws", "inf2.8xlarge"],
    ["aws", "trn1.32xlarge"],
    ["aws", "dl1.24xlarge"],
    ["azure", "Standard_NC24ads_A100_v4"],
    ["azure", "Standard_ND96isr_H100_v5"],
    ["azure", "Standard_NV36ads_A10_v5"],
    ["azure", "Standard_NG32ads_V620_v1"],
    ["azure", "nc6s_v3"],
    ["gcp", "a2-highgpu-1g"],
    ["gcp", "a3-ultragpu-8g"],
    ["gcp", "a4-highgpu-8g"],
    ["gcp", "g2-standard-4"],
    ["gcp", "g4-standard-48"],
    ["gcp", "zones/us-central1-a/machineTypes/g2-standard-4"],
    ["ovh", "l4-90"],
    ["ovh", "l40s-180"],
    ["ovh", "a100-180"],
    ["ovh", "h100-380"],
    ["ovh", "t1-45"],
    ["ovh", "t2-le-45"],
    ["ovh", "rtx5000-28"],
    ["hetzner", "gex44"],
    ["hetzner", "gex130"],
    ["daytona", "nvidia-gpu-small"],
  ] as const)("detects GPU/accelerator class %s:%s", (provider, serverType) => {
    expect(isGPUServerType(provider, serverType)).toBe(true);
  });

  it.each([
    ["aws", "c7a.2xlarge"],
    ["aws", "c7i.8xlarge"],
    ["aws", "m7i.xlarge"],
    ["aws", "r7a.24xlarge"],
    ["aws", "t3.small"],
    ["aws", "i4i.large"],
    ["aws", "d3.xlarge"],
    ["aws", "mac2.metal"],
    ["azure", "Standard_D4s_v5"],
    ["azure", "Standard_E8s_v5"],
    ["azure", "Standard_F8s_v2"],
    ["gcp", "c4-standard-8"],
    ["gcp", "c3-standard-22"],
    ["gcp", "n2-standard-32"],
    ["ovh", "b3-8"],
    ["ovh", "c3-8"],
    ["ovh", "d2-2"],
    ["hetzner", "cpx31"],
    ["hetzner", "ccx33"],
    ["daytona", "snapshot"],
    ["aws", ""],
  ] as const)("allows non-GPU class %s:%s", (provider, serverType) => {
    expect(isGPUServerType(provider, serverType)).toBe(false);
  });
});

describe("collectRequestedGPUServerTypes", () => {
  it("inspects config serverType, input serverType, and awsInstanceTypes candidates", () => {
    expect(
      collectRequestedGPUServerTypes(
        {
          provider: "aws",
          serverType: "c7a.2xlarge",
          awsInstanceTypes: ["c7a.2xlarge", "g5.2xlarge"],
        },
        { serverType: "p5e.48xlarge", awsInstanceTypes: ["g5.2xlarge"] },
      ),
    ).toEqual(["p5e.48xlarge", "g5.2xlarge"]);
  });

  it("returns empty for CPU-only configurations", () => {
    expect(
      collectRequestedGPUServerTypes({
        provider: "aws",
        serverType: "c7a.8xlarge",
        awsInstanceTypes: ["c7a.8xlarge", "m7i.8xlarge"],
      }),
    ).toEqual([]);
  });
});

describe("parseGPUAllowedOwners", () => {
  it("accepts immutable github numeric IDs with optional owner: prefix", () => {
    const parsed = parseGPUAllowedOwners({
      CRABBOX_GPU_ALLOWED_OWNERS: ` ${ALLOWED_OWNER_A}, owner:${ALLOWED_OWNER_B} `,
    });
    expect(parsed).toEqual({
      valid: true,
      allowedOwners: new Set([ALLOWED_OWNER_A, ALLOWED_OWNER_B]),
    });
  });

  it.each([
    undefined,
    "",
    "   ",
    " , ",
    "example-user",
    "alice@example.com",
    "owner:alice@example.com",
    "github:0",
    "github:abc",
    `${ALLOWED_OWNER_A},example-user`,
  ])("fails closed on missing or invalid allowlist value %j", (raw) => {
    const parsed = parseGPUAllowedOwners({ CRABBOX_GPU_ALLOWED_OWNERS: raw });
    expect(parsed.valid).toBe(false);
  });
});

describe("authorizeGPUAllocation", () => {
  const env = { CRABBOX_GPU_ALLOWED_OWNERS: `${ALLOWED_OWNER_A},${ALLOWED_OWNER_B}` };

  it.each([ALLOWED_OWNER_A, ALLOWED_OWNER_B])(
    "allows listed immutable GitHub owner %s",
    (owner) => {
      const decision = authorizeGPUAllocation(
        authRequest({
          "x-crabbox-auth": "github",
          "x-crabbox-owner": owner,
          "x-crabbox-admin": "false",
        }),
        env,
      );
      expect(decision).toEqual({ allowed: true, owner });
    },
  );

  it("denies another admin whose immutable ID is not allowlisted", () => {
    const decision = authorizeGPUAllocation(
      authRequest({
        "x-crabbox-auth": "github",
        "x-crabbox-owner": OTHER_ADMIN_OWNER,
        "x-crabbox-admin": "true",
      }),
      env,
    );
    expect(decision).toMatchObject({ allowed: false, error: "gpu_allocation_forbidden" });
  });

  it("denies non-admin GitHub owner not in allowlist", () => {
    const decision = authorizeGPUAllocation(
      authRequest({
        "x-crabbox-auth": "github",
        "x-crabbox-owner": NON_ADMIN_OWNER,
        "x-crabbox-admin": "false",
      }),
      env,
    );
    expect(decision.allowed).toBe(false);
  });

  it("denies bearer admin token without immutable GitHub owner", () => {
    const decision = authorizeGPUAllocation(
      authRequest({
        "x-crabbox-auth": "bearer",
        "x-crabbox-owner": "admin",
        "x-crabbox-admin": "true",
      }),
      env,
    );
    expect(decision.allowed).toBe(false);
  });

  it.each([
    {},
    { "x-crabbox-auth": "github" },
    { "x-crabbox-auth": "github", "x-crabbox-owner": "" },
    { "x-crabbox-auth": "github", "x-crabbox-owner": "unknown" },
    { "x-crabbox-auth": "github", "x-crabbox-owner": "example-user" },
    { "x-crabbox-auth": "github", "x-crabbox-owner": "github:0" },
    { "x-crabbox-owner": ALLOWED_OWNER_A },
  ])("fails closed on missing or non-GitHub identity headers %j", (headers) => {
    const decision = authorizeGPUAllocation(authRequest(headers), env);
    expect(decision.allowed).toBe(false);
  });

  it("fails closed when allowlist env is unset even for valid GitHub identity", () => {
    const decision = authorizeGPUAllocation(
      authRequest({
        "x-crabbox-auth": "github",
        "x-crabbox-owner": ALLOWED_OWNER_A,
        "x-crabbox-admin": "true",
      }),
      {},
    );
    expect(decision).toMatchObject({ allowed: false, error: "gpu_policy_invalid" });
  });
});

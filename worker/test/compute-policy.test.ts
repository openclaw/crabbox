import { describe, expect, it } from "vitest";

import {
  authorizeComputePolicy,
  isNonStandardAWSInstanceType,
  isNonStandardAzureVMSize,
  isNonStandardGCPMachineType,
  isNonStandardHetznerServerType,
  isNonStandardOVHFlavor,
  nonStandardComputeReasons,
  standardComputeOnlyEnabled,
} from "../src/compute-policy";

// Obviously fake IDs per AGENTS.md (no person-specific IDs in repo/tests).
const ALLOWED_OWNER = "github:10001";
const OTHER_ADMIN = "github:20001";
const NON_ADMIN = "github:30001";

function authRequest(headers: Record<string, string>): Request {
  return new Request("https://broker.example.test/v1/leases", {
    method: "POST",
    headers,
  });
}

describe("standard compute policy (AWS)", () => {
  it("treats unset CRABBOX_STANDARD_COMPUTE_ONLY as disabled", () => {
    expect(standardComputeOnlyEnabled({})).toBe(false);
    expect(
      authorizeComputePolicy(
        authRequest({}),
        { provider: "aws", class: "beast", serverType: "c7a.48xlarge", awsInstanceTypes: [] },
        undefined,
        {},
      ),
    ).toEqual({ allowed: true });
  });

  it.each([
    "c7a.metal-48xl",
    "m7i.metal-24xl",
    "mac2.metal",
    "c7a.24xlarge",
    "m7i.32xlarge",
    "r7a.48xlarge",
    "u-6tb1.56xlarge",
    "hpc7a.96xlarge",
    "x2idn.16xlarge",
  ])("flags non-standard AWS instance type %s", (instanceType) => {
    expect(isNonStandardAWSInstanceType(instanceType)).toBe(true);
  });

  it.each(["c7a.xlarge", "c7a.2xlarge", "c7a.8xlarge", "c7a.16xlarge", "m7i.4xlarge", "t3.small"])(
    "allows standard AWS instance type %s",
    (instanceType) => {
      expect(isNonStandardAWSInstanceType(instanceType)).toBe(false);
    },
  );

  it("collects class, dedicated host, and AWS instance reasons", () => {
    const reasons = nonStandardComputeReasons(
      {
        provider: "aws",
        class: "beast",
        serverType: "c7a.2xlarge",
        awsInstanceTypes: ["c7a.48xlarge"],
        hostID: "h-123",
      },
      undefined,
      {},
    );
    expect(reasons).toEqual(["class:beast", "dedicated_host", "aws:c7a.48xlarge"]);
  });

  it("enforces standard-compute-only with strict immutable owner bypass and no admin role bypass", () => {
    const env = {
      CRABBOX_STANDARD_COMPUTE_ONLY: "true",
      CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS: ALLOWED_OWNER,
    };
    const standardConfig = {
      provider: "aws" as const,
      class: "standard",
      serverType: "c7a.8xlarge",
      awsInstanceTypes: [],
    };
    const nonStandardConfig = {
      provider: "aws" as const,
      class: "beast",
      serverType: "c7a.48xlarge",
      awsInstanceTypes: [],
    };

    expect(
      authorizeComputePolicy(
        authRequest({ "x-crabbox-auth": "github", "x-crabbox-owner": NON_ADMIN }),
        standardConfig,
        undefined,
        env,
      ),
    ).toEqual({ allowed: true });

    expect(
      authorizeComputePolicy(
        authRequest({
          "x-crabbox-auth": "github",
          "x-crabbox-owner": OTHER_ADMIN,
          "x-crabbox-admin": "true",
        }),
        nonStandardConfig,
        undefined,
        env,
      ),
    ).toMatchObject({ allowed: false, error: "nonstandard_compute_forbidden" });

    expect(
      authorizeComputePolicy(
        authRequest({
          "x-crabbox-auth": "bearer",
          "x-crabbox-owner": "admin",
          "x-crabbox-admin": "true",
        }),
        nonStandardConfig,
        undefined,
        env,
      ),
    ).toMatchObject({ allowed: false, error: "nonstandard_compute_forbidden" });

    expect(
      authorizeComputePolicy(
        authRequest({
          "x-crabbox-auth": "github",
          "x-crabbox-owner": ALLOWED_OWNER,
          "x-crabbox-admin": "false",
        }),
        nonStandardConfig,
        undefined,
        env,
      ),
    ).toEqual({ allowed: true });
  });

  it("fails closed when override allowlist has a mutable or invalid selector", () => {
    const env = {
      CRABBOX_STANDARD_COMPUTE_ONLY: "1",
      CRABBOX_NONSTANDARD_COMPUTE_ALLOWED_OWNERS: "example-user",
    };
    expect(
      authorizeComputePolicy(
        authRequest({ "x-crabbox-auth": "github", "x-crabbox-owner": ALLOWED_OWNER }),
        { provider: "aws", class: "large", serverType: "c7a.24xlarge", awsInstanceTypes: [] },
        undefined,
        env,
      ),
    ).toMatchObject({ allowed: false, error: "compute_policy_invalid" });
  });
});

describe("standard compute policy (GCP)", () => {
  it.each([
    "c4-standard-96",
    "c4-standard-192",
    "n2d-standard-224",
    "h3-standard-88",
    "m3-megamem-64",
    "x4-megamem-960",
    "zones/us-central1-a/machineTypes/c4-standard-96",
  ])("flags non-standard GCP machine type %s", (machineType) => {
    expect(isNonStandardGCPMachineType(machineType)).toBe(true);
  });
  it.each([
    "c4-standard-4",
    "c4-standard-8",
    "c4-standard-32",
    "c4-standard-64",
    "c3-standard-44",
    "n2-standard-32",
  ])("allows standard GCP machine type %s", (machineType) => {
    expect(isNonStandardGCPMachineType(machineType)).toBe(false);
  });
});

describe("standard compute policy (Azure)", () => {
  it.each([
    "Standard_D96ads_v6",
    "Standard_D128ds_v6",
    "Standard_D192ds_v6",
    "Standard_M64s",
    "Standard_HB120rs_v3",
    "Standard_HC44rs",
    "Standard_HX176rs",
  ])("flags non-standard Azure SKU %s", (sku) => {
    expect(isNonStandardAzureVMSize(sku)).toBe(true);
  });
  it.each([
    "Standard_D2ads_v6",
    "Standard_D8ds_v6",
    "Standard_D32ads_v6",
    "Standard_D64ads_v6",
    "Standard_F64s_v2",
  ])("allows standard Azure SKU %s", (sku) => {
    expect(isNonStandardAzureVMSize(sku)).toBe(false);
  });
});

describe("standard compute policy (OVH)", () => {
  it.each(["r3-64", "i1-90", "bm-1", "b3-256", "c3-512"])(
    "flags non-standard OVH flavor %s",
    (flavor) => {
      expect(isNonStandardOVHFlavor(flavor)).toBe(true);
    },
  );
  it.each(["b3-8", "b3-16", "b3-32", "c3-8", "d2-4"])("allows standard OVH flavor %s", (flavor) => {
    expect(isNonStandardOVHFlavor(flavor)).toBe(false);
  });
});

describe("standard compute policy (Hetzner)", () => {
  it.each(["ccx53", "ccx63"])("flags non-standard Hetzner server type %s", (serverType) => {
    expect(isNonStandardHetznerServerType(serverType)).toBe(true);
  });
  it.each(["ccx13", "ccx23", "ccx33", "ccx43", "cpx22", "cpx32", "cpx62", "cx53"])(
    "allows standard Hetzner server type %s",
    (serverType) => {
      expect(isNonStandardHetznerServerType(serverType)).toBe(false);
    },
  );
});

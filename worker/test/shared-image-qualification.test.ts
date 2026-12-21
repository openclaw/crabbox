import { createHash } from "node:crypto";

import { describe, expect, it, vi } from "vitest";

import { AWSProvider, AzureProvider, FleetCoordinator } from "../src/fleet";
import type { Env, ProviderImage } from "../src/types";
import { ProvisioningTestRuntime, ProvisioningTestStorage } from "./provisioning-fixtures";

const region = "eu-west-1";
function awsImage(id: string): ProviderImage {
  return {
    provider: "aws",
    kind: "aws-ami",
    id,
    name: id,
    resourceID: id,
    immutableID: id,
    accountID: "123456789012",
    snapshots: ["snap-01020304"],
    region,
    state: "available",
    architecture: "x86_64",
  };
}
function qualification(image: ProviderImage) {
  return {
    provider: image.provider,
    region: image.region,
    resourceID: image.resourceID,
    immutableID: image.immutableID,
    accountID: image.accountID,
    snapshots: image.snapshots,
    target: "linux",
    os: "ubuntu:24.04",
    architecture: image.architecture,
    sourceSha: "a".repeat(40),
    capsuleSha256: "b".repeat(64),
    evidenceSha256: "c".repeat(64),
    leaseDigest: "d".repeat(64),
    instanceDigest: "e".repeat(64),
    qualifiedAt: new Date().toISOString(),
  };
}
const image = awsImage("ami-01020304");
function approvedRecords(records: object[]): string {
  return JSON.stringify(
    records.map((record) => ({
      sha256: createHash("sha256")
        .update(JSON.stringify(record, Object.keys(record).toSorted()))
        .digest("hex"),
      record,
    })),
  );
}
function fixture(records: object[]) {
  const storage = new ProvisioningTestStorage();
  const env = { CRABBOX_SHARED_IMAGE_QUALIFICATIONS: approvedRecords(records) } as Env;
  const provider = new AWSProvider(env, region, storage);
  const getImage = vi.spyOn(provider, "getImage").mockImplementation(async (id) => awsImage(id));
  const fsr = vi.spyOn(provider, "enableFastSnapshotRestore").mockResolvedValue([]);
  const fleet = new FleetCoordinator(new ProvisioningTestRuntime(storage), env, { aws: provider });
  const promote = (id: string, action: string, body: object = {}) =>
    fleet.fetch(
      new Request(
        `https://example.test/v1/images/${id}/${action}?provider=aws&region=${region}&os=ubuntu:24.04`,
        {
          method: "POST",
          headers: { "x-crabbox-admin": "true", "content-type": "application/json" },
          body: JSON.stringify(body),
        },
      ),
    );
  return { env, getImage, storage, promote, fsr };
}

describe("shared image admission", () => {
  it.each(["promote", "promote-catalog", "promote-cas"])(
    "requires trusted evidence before %s writes or FSR",
    async (action) => {
      const { promote, fsr, storage } = fixture([]);
      const result = await promote(image.id, action, {
        qualification: qualification(image),
        fastSnapshotRestore: true,
        fastSnapshotRestoreAvailabilityZones: [region + "a"],
        ...(action === "promote-cas" ? { expectedCurrent: { state: "capture" } } : {}),
        ...(action === "promote-catalog" ? { variantSelectors: { runtimes: { node: "24" } } } : {}),
      });
      expect(result.status).toBe(409);
      await expect(result.json()).resolves.toMatchObject({ error: "image_qualification_required" });
      expect(fsr).not.toHaveBeenCalled();
      expect(await storage.list({ prefix: "image:" })).toHaveLength(0);
    },
  );
  it.each([
    { sourceSha: "main" },
    { leaseDigest: "" },
    { instanceDigest: "" },
    { capsuleSha256: "" },
    { qualifiedAt: "2000-01-01T00:00:00Z" },
    { qualifiedAt: "2200-01-01T00:00:00Z" },
    { snapshots: ["snap-99999999"] },
    { accountID: "000000000000" },
    { region: "us-east-1" },
    { immutableID: "ami-other" },
    { architecture: "arm64" },
    { target: "windows" },
    { os: "ubuntu:26.04" },
  ])("rejects a mismatched or stale qualification %j", async (change) => {
    const { promote } = fixture([{ ...qualification(image), ...change }]);
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it("rejects a source substitution under the original trusted digest", async () => {
    const { env, promote } = fixture([qualification(image)]);
    const entries = JSON.parse(env.CRABBOX_SHARED_IMAGE_QUALIFICATIONS!);
    entries[0].record.sourceSha = "9".repeat(40);
    env.CRABBOX_SHARED_IMAGE_QUALIFICATIONS = JSON.stringify(entries);
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it("rejects ambiguous qualification", async () => {
    const proof = qualification(image);
    const { promote } = fixture([proof, proof]);
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it("publishes an exact qualified catalog variant", async () => {
    const { promote } = fixture([qualification(image)]);
    const result = await promote(image.id, "promote-catalog", {
      variantSelectors: { runtimes: { node: "24" } },
    });
    expect(result.status).toBe(200);
    expect(await result.json()).toMatchObject({ image: { id: image.id, catalogOnly: true } });
  });
  it("restores only the captured aliases while the previous immutable image is still qualified", async () => {
    const other = awsImage("ami-11111111");
    const { env, promote, storage } = fixture([qualification(image), qualification(other)]);
    expect((await promote(image.id, "promote")).status).toBe(200);
    const result = await promote(other.id, "promote-cas", {
      expectedCurrent: { state: "capture" },
    });
    expect(result.status).toBe(200);
    const receipt = (await result.json()) as {
      image: { revision: string };
      previous: { aliases: { image?: ProviderImage }[] };
    };
    const rollback = (restorePrevious: unknown) =>
      promote(other.id, "promote-cas", {
        expectedCurrent: { state: "present", imageId: other.id, revision: receipt.image.revision },
        retireExpectedCatalog: true,
        restorePrevious,
      });
    const before = await storage.list({ prefix: "image:" });
    const tampered = structuredClone(receipt.previous);
    tampered.aliases.find((alias) => alias.image)!.image!.name = "changed";
    expect((await rollback(tampered)).status).toBe(409);
    env.CRABBOX_SHARED_IMAGE_QUALIFICATIONS = approvedRecords([qualification(other)]);
    expect((await rollback(receipt.previous)).status).toBe(409);
    expect(await storage.list({ prefix: "image:" })).toEqual(before);
    env.CRABBOX_SHARED_IMAGE_QUALIFICATIONS = approvedRecords([qualification(image)]);
    expect((await rollback(receipt.previous)).status).toBe(200);
  });
  it("compares the live Azure snapshot generation with its capture and trusted qualification", async () => {
    const storage = new ProvisioningTestStorage();
    const snapshot: ProviderImage = {
      provider: "azure",
      kind: "azure-os-disk-snapshot",
      id: "tools",
      name: "tools",
      resourceID:
        "/subscriptions/example/resourceGroups/test/providers/Microsoft.Compute/snapshots/tools",
      immutableID: "immutable-one",
      state: "succeeded",
      region: "westeurope",
      target: "linux",
      os: "ubuntu:24.04",
      architecture: "amd64",
      serverType: "standard-small",
    };
    const env = {
      CRABBOX_SHARED_IMAGE_QUALIFICATIONS: approvedRecords([qualification(snapshot)]),
    } as Env;
    const adapter = new AzureProvider(env, undefined, storage, "westeurope");
    const observe = vi
      .spyOn(adapter, "getImage")
      .mockResolvedValue({ ...snapshot, immutableID: "replacement" });
    const url = new URL("https://example.test/v1/images/tools/promote?provider=azure");
    const promote = () =>
      adapter.promoteImage(
        snapshot.id,
        snapshot,
        new Request(url, { method: "POST", body: "{}" }),
        url,
      );
    expect(await promote()).toMatchObject({ status: 409 });
    expect(await storage.list({ prefix: "image:" })).toHaveLength(0);
    observe.mockResolvedValue(snapshot);
    expect(await promote()).toMatchObject({ image: { id: "tools", immutableID: "immutable-one" } });
  });
});

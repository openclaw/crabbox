import { createHash, generateKeyPairSync, sign } from "node:crypto";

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
    schema: "crabbox.dedicated-image-bake.v1",
    builderRun: "synthetic-protected-run",
    sourceBase: "stock",
    sourceUse: "exclusive-new-builder",
    candidateTest: "fresh-explicit-full-smoke",
    sourceLeaseDigest: "1".repeat(64),
    sourceInstanceDigest: "2".repeat(64),
    baseImageDigest: "3".repeat(64),
    captureEvidenceDigest: "4".repeat(64),
    smokeEvidenceDigest: "5".repeat(64),
    serverType: image.serverType,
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
    leaseDigest: "d".repeat(64),
    instanceDigest: "e".repeat(64),
    qualifiedAt: new Date().toISOString(),
  };
}
const image = awsImage("ami-01020304");
const issuer = generateKeyPairSync("ed25519");
const issuerKey = Buffer.from(issuer.publicKey.export({ format: "jwk" }).x!, "base64url").toString(
  "base64",
);
function approvedRecords(records: object[]): string {
  const entries = records.map((record) => {
    const value = record as ProviderImage;
    const key = createHash("sha256")
      .update(
        JSON.stringify([
          value.provider,
          value.region,
          value.provider === "azure" ? value.resourceID?.toLowerCase() : value.resourceID,
        ]),
      )
      .digest("hex");
    const statement = JSON.stringify(record);
    return [
      key,
      {
        statement,
        signature: sign(null, Buffer.from(statement), issuer.privateKey).toString("base64"),
      },
    ];
  });
  return JSON.stringify({ issuerKey, records: Object.fromEntries(entries) });
}
function fixture(records: object[]) {
  const storage = new ProvisioningTestStorage();
  const env = { CRABBOX_AWS_SHARED_IMAGE_ADMISSION: approvedRecords(records) } as Env;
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
    { sourceUse: "tenant-checkpoint" },
    { sourceBase: "promoted" },
    { captureEvidenceDigest: "" },
    { sourceLeaseDigest: "d".repeat(64) },
    { sourceInstanceDigest: "e".repeat(64) },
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
    const entries = JSON.parse(env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION!);
    const stored = Object.values(entries.records)[0] as { statement: string };
    stored.statement = stored.statement.replace("stock", "qualified-parent");
    env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION = JSON.stringify(entries);
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it("accepts retained evidence and rejects a replaced capture lease", async () => {
    const { getImage, promote } = fixture([
      { ...qualification(image), qualifiedAt: "2000-01-01T00:00:00Z" },
    ]);
    expect((await promote(image.id, "promote")).status).toBe(200);
    getImage.mockResolvedValue({ ...image, checkpointSourceLeaseID: "other" });
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it("admits the first promotion with the private reader before a catalog revision exists", async () => {
    const { env, promote } = fixture([qualification(image)]);
    const policy = JSON.parse(env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION!);
    const get = vi.fn<(key: string, type: "json") => Promise<unknown>>(
      async (key) => policy.records[key],
    );
    env.CRABBOX_SHARED_IMAGE_RECORDS = { get };
    env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION = JSON.stringify({ issuerKey });
    expect((await promote(image.id, "promote")).status).toBe(200);
    expect(get).toHaveBeenCalledTimes(1);
    get.mockRejectedValue(new Error("reader unavailable"));
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it("stages the reader without affecting ordinary bakes and fails closed on invalid policy", async () => {
    const { env, promote } = fixture([]);
    delete env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION;
    expect((await promote(image.id, "promote")).status).toBe(200);
    env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION = "";
    expect((await promote(image.id, "promote")).status).toBe(409);
  });
  it.each(["windows", "macos"] as const)(
    "accepts the authorized AWS %s scope on first promotion",
    async (target) => {
      const serverType = target === "macos" ? "mac2.metal" : "m7i.large";
      const architecture = target === "macos" ? "arm64" : "x86_64";
      const observed = { ...image, serverType, architecture };
      const { getImage, promote } = fixture([
        { ...qualification(observed), target, os: undefined },
      ]);
      getImage.mockResolvedValue(observed);
      expect(
        (
          await promote(image.id, "promote-cas", {
            target,
            serverType,
            expectedCurrent: { state: "capture" },
          })
        ).status,
      ).toBe(200);
    },
  );
  it("publishes an exact qualified catalog variant", async () => {
    const { promote } = fixture([qualification(image)]);
    const result = await promote(image.id, "promote-catalog", {
      variantSelectors: { runtimes: { node: "24" } },
    });
    expect(result.status).toBe(200);
    expect(await result.json()).toMatchObject({ image: { id: image.id, catalogOnly: true } });
  });
  it("preserves a legacy default at activation, rejects an unbound receipt and allows CAS clear", async () => {
    const { env, storage, promote } = fixture([]);
    delete env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION;
    const result = await promote(image.id, "promote-cas", {
      expectedCurrent: { state: "capture" },
    });
    const receipt = (await result.json()) as {
      image: { id: string; revision: string };
      previous: object;
    };
    for (const [key, row] of storage.values) {
      if (typeof row === "object" && row && "rollbackDigest" in row) {
        const { rollbackDigest: _digest, ...legacy } = row;
        storage.values.set(key, legacy);
      }
    }
    const before = await storage.list({ prefix: "image:" });
    env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION = approvedRecords([]);
    const expectedCurrent = {
      state: "present",
      imageId: receipt.image.id,
      revision: receipt.image.revision,
    };
    expect(
      (
        await promote(image.id, "promote-cas", {
          expectedCurrent,
          restorePrevious: receipt.previous,
          retireExpectedCatalog: true,
        })
      ).status,
    ).toBe(409);
    expect(await storage.list({ prefix: "image:" })).toEqual(before);
    expect(
      (
        await promote(image.id, "promote-cas", {
          expectedCurrent,
          clearDefault: true,
          retireExpectedCatalog: true,
        })
      ).status,
    ).toBe(200);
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
    env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION = approvedRecords([qualification(other)]);
    expect((await rollback(receipt.previous)).status).toBe(409);
    expect(await storage.list({ prefix: "image:" })).toEqual(before);
    env.CRABBOX_AWS_SHARED_IMAGE_ADMISSION = approvedRecords([qualification(image)]);
    expect((await rollback(receipt.previous)).status).toBe(200);
  });
  it.each(["linux", "windows"] as const)(
    "checks the Azure %s generation against capture and signed evidence",
    async (target) => {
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
        target,
        ...(target === "linux" ? { os: "ubuntu:24.04" } : {}),
        architecture: "amd64",
        serverType: "standard-small",
      };
      const env = {
        CRABBOX_AZURE_SHARED_IMAGE_ADMISSION: approvedRecords([
          { ...qualification(snapshot), target, os: snapshot.os },
        ]),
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
      expect(await promote()).toMatchObject({
        image: { id: "tools", immutableID: "immutable-one" },
      });
    },
  );
});

import { generateKeyPairSync, sign } from "node:crypto";

import { describe, expect, it, vi } from "vitest";

import { lookupAWSLegacyAllocation } from "../src/aws-cleanup-recovery";
import { sha256Hex } from "../src/encoding";
import { providerKeyForLease } from "../src/provider-key";
import type { LeaseRecord } from "../src/types";

const account = "123456789012";
const region = "eu-west-1";
const leaseID = "cbx_0123456789ab";
const cloudID = "i-0123456789abcdef0";
const keyName = providerKeyForLease(leaseID);
const slug = "archived-test-lease";
const owner = "github:12345";
const eventID = "72ffb65f-957e-4723-9942-4293821e3b9e";
const eventTime = "2025-01-01T11:09:00Z";
const digestTime = "2025-01-01T12:31:00Z";
const digestStart = "2025-01-01T11:31:00Z";
const fingerprint = "19b65f010b9a47a7a98ed1ac45882d51";
const bucket = "example-cloudtrail-archive";
const prefix = `AWSLogs/${account}`;
const logObject = `${prefix}/CloudTrail/${region}/2025/01/01/example.json.gz`;
const digestObject = `${prefix}/CloudTrail-Digest/${region}/2025/01/01/example.json.gz`;
const previousSignature = "a".repeat(512);
const signingKey = generateKeyPairSync("rsa", { modulusLength: 2048 });
const lease = {
  id: leaseID,
  cloudID,
  owner,
  slug,
  provider: "aws",
  region,
  state: "released",
  createdAt: "2025-01-01T11:07:00Z",
  endedAt: "2025-01-01T11:28:00Z",
  expiresAt: "2025-01-01T11:37:00Z",
  releaseDeletesServer: true,
  cleanupError: "AWS lease account scope was not persisted",
  providerKey: keyName,
  providerKeyCleanupOwned: true,
} as LeaseRecord;

function launch(requestKey = keyName) {
  return {
    eventID,
    eventTime,
    awsRegion: region,
    recipientAccountId: account,
    eventName: "RunInstances",
    eventSource: "ec2.amazonaws.com",
    eventType: "AwsApiCall",
    requestParameters: {
      instancesSet: { items: [{ keyName: requestKey }] },
      tagSpecificationSet: {
        items: [
          {
            resourceType: "instance",
            tags: Object.entries({
              owner: "github_12345",
              crabbox: "true",
              created_by: "crabbox",
              lease: leaseID,
              slug,
              provider: "aws",
              provider_key: keyName,
            }).map(([key, value]) => ({ key, value })),
          },
        ],
      },
    },
    responseElements: { instancesSet: { items: [{ instanceId: cloudID }] } },
  };
}

async function signedArchive(events = [launch()]) {
  const log = JSON.stringify({ Records: events });
  const digest = JSON.stringify({
    awsAccountId: account,
    digestS3Bucket: bucket,
    digestS3Object: digestObject,
    digestStartTime: digestStart,
    digestEndTime: digestTime,
    digestPublicKeyFingerprint: fingerprint,
    digestSignatureAlgorithm: "SHA256withRSA",
    previousDigestSignature: previousSignature,
    logFiles: [
      {
        s3Bucket: bucket,
        s3Object: logObject,
        hashAlgorithm: "SHA-256",
        hashValue: await sha256Hex(log),
      },
    ],
  });
  const data = [
    digestTime,
    `${bucket}/${digestObject}`,
    await sha256Hex(digest),
    previousSignature,
  ].join("\n");
  return {
    digest,
    log,
    signature: sign("sha256", Buffer.from(data), signingKey.privateKey).toString("hex"),
  };
}

function keyFetch(type: "pkcs1" | "spki" | "wrapped" = "pkcs1") {
  const der = signingKey.publicKey.export({
    type: type === "spki" ? "spki" : "pkcs1",
    format: "der",
  });
  const encoded = der.toString("base64");
  const keyValue = type === "wrapped" ? Buffer.from(encoded, "ascii").toString("base64") : encoded;
  return vi.fn<(url: string, init: RequestInit) => Promise<Response>>(async () =>
    Response.json({ PublicKeyList: [{ Fingerprint: fingerprint, Value: keyValue }] }),
  );
}

async function approved(proof: { digest: string; log: string; signature: string }) {
  return {
    proof,
    approvedSHA256: await sha256Hex(
      JSON.stringify([leaseID, proof.digest, proof.log, proof.signature]),
    ),
  };
}

describe("archived AWS lease allocation proof", () => {
  it.each(["pkcs1", "spki", "wrapped"] as const)(
    "authenticates EC2 Query events outside LookupEvents retention with %s keys",
    async (type) => {
      const fetch = keyFetch(type);
      const archive = await signedArchive();
      await expect(lookupAWSLegacyAllocation(lease, account, fetch)).rejects.toThrow("90-day");
      expect(fetch).not.toHaveBeenCalled();
      await expect(
        lookupAWSLegacyAllocation(lease, account, fetch, await approved(archive)),
      ).resolves.toEqual({
        region,
        providerScope: `aws:account:${account}`,
        eventID,
        eventTime: "2025-01-01T11:09:00.000Z",
      });
      expect(fetch).toHaveBeenCalledWith(
        `https://cloudtrail.${region}.amazonaws.com/`,
        expect.objectContaining({
          headers: expect.objectContaining({
            "x-amz-target": expect.stringContaining(".ListPublicKeys"),
          }),
        }),
      );
    },
  );

  it("rejects changed signatures and log bytes", async () => {
    const archive = await signedArchive();
    const candidates = [
      { ...archive, signature: "0".repeat(512) },
      { ...archive, log: archive.log + " " },
    ];
    await Promise.all(
      candidates.map(async (candidate) => {
        await expect(
          lookupAWSLegacyAllocation(lease, account, keyFetch(), await approved(candidate)),
        ).rejects.toThrow("archive evidence is incomplete, corrupt, or conflicts");
      }),
    );
  });

  it("preserves owned-key and unambiguous allocation checks for signed logs", async () => {
    const candidates = [[launch("another-key")], [launch(), launch()]];
    await Promise.all(
      candidates.map(async (events) => {
        const archive = await signedArchive(events);
        await expect(
          lookupAWSLegacyAllocation(lease, account, keyFetch(), await approved(archive)),
        ).rejects.toThrow("allocation evidence is incomplete or conflicts");
      }),
    );
  });

  it("does not accept a valid signed event for a different lease", async () => {
    const archive = await signedArchive();
    await expect(
      lookupAWSLegacyAllocation(
        { ...lease, slug: "other-lease" },
        account,
        keyFetch(),
        await approved(archive),
      ),
    ).rejects.toThrow("allocation evidence is incomplete or conflicts");
  });

  it("refuses signed evidence without coordinator approval for this exact bundle", async () => {
    const archive = await signedArchive();
    const fetch = keyFetch();
    await expect(
      lookupAWSLegacyAllocation(lease, account, fetch, {
        proof: archive,
        approvedSHA256: "0".repeat(64),
      }),
    ).rejects.toThrow("coordinator-approved allocation proof");
    expect(fetch).not.toHaveBeenCalled();
  });

  it("reports refused access and malformed provider key responses without provider data", async () => {
    const archive = await approved(await signedArchive());
    await expect(
      lookupAWSLegacyAllocation(
        lease,
        account,
        async () => new Response("secret error body", { status: 403 }),
        archive,
      ),
    ).rejects.toThrow("ListPublicKeys failed (HTTP 403)");
    await expect(
      lookupAWSLegacyAllocation(lease, account, async () => new Response("{truncated"), archive),
    ).rejects.toThrow("archive evidence is incomplete, corrupt, or conflicts");
  });
});

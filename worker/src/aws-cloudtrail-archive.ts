import { base64ToBytes, sha256Hex } from "./encoding";
import { waitForProviderSignal } from "./provider-deadline";
import { ProviderResourceUnresolvedError } from "./provider-provisioning";

const maxDigestBytes = 128 * 1024;
const maxLogBytes = 2 * 1024 * 1024;
const rsaAlgorithm = "RSASSA-PKCS1-v1_5";
// DER AlgorithmIdentifier for rsaEncryption, with NULL parameters.
const rsaPublicKeyAlgorithm = [
  0x30, 0x0d, 0x06, 0x09, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x01, 0x01, 0x01, 0x05, 0x00,
];

/**
 * An administrator can transport the original objects without granting the
 * coordinator S3 access. The coordinator authenticates the regional signing key
 * through CloudTrail and uses the signed digest to authenticate the log bytes.
 */
export async function verifyAWSCloudTrailArchive(
  input: unknown,
  approval: { leaseID: string; sha256: string | undefined },
  region: string,
  account: string,
  fetch: (input: string, init: RequestInit) => Promise<Response>,
): Promise<unknown[]> {
  const archive = record(input);
  const { digest, log, signature, backfillGenerationTimestamp } = archive;
  if (
    typeof digest !== "string" ||
    !digest ||
    digest.length > maxDigestBytes ||
    typeof log !== "string" ||
    !log ||
    log.length > maxLogBytes ||
    typeof signature !== "string" ||
    !/^(?:[a-f0-9]{512}|[a-f0-9]{768}|[a-f0-9]{1024})$/i.test(signature) ||
    (backfillGenerationTimestamp !== undefined &&
      (typeof backfillGenerationTimestamp !== "string" ||
        !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(
          backfillGenerationTimestamp,
        )))
  ) {
    invalidArchive();
  }
  const encoder = new TextEncoder();
  if (encoder.encode(digest).length > maxDigestBytes || encoder.encode(log).length > maxLogBytes) {
    invalidArchive();
  }
  // An individually signed log establishes inclusion. Pin the bundle reviewed
  // against the full archive so an API administrator cannot select another log.
  const bundle = [approval.leaseID, digest, log, signature];
  if (backfillGenerationTimestamp !== undefined) bundle.push(backfillGenerationTimestamp);
  if (
    !approval.sha256 ||
    !/^[a-f0-9]{64}$/.test(approval.sha256) ||
    approval.sha256 !== (await sha256Hex(JSON.stringify(bundle)))
  ) {
    throw new ProviderResourceUnresolvedError(
      "AWS archive recovery requires a coordinator-approved allocation proof",
    );
  }
  const metadata = parseRecord(digest);
  const {
    digestStartTime,
    digestEndTime,
    digestS3Bucket,
    digestS3Object,
    digestPublicKeyFingerprint,
    previousDigestSignature,
    logFiles,
  } = metadata;
  if (
    metadata["awsAccountId"] !== account ||
    typeof digestStartTime !== "string" ||
    typeof digestEndTime !== "string" ||
    typeof digestS3Bucket !== "string" ||
    !/^[a-z0-9.-]{3,63}$/.test(digestS3Bucket) ||
    typeof digestS3Object !== "string" ||
    digestS3Object.length > 1024 ||
    !digestS3Object.includes(`/${account}/CloudTrail-Digest/${region}/`) ||
    /[\r\n]/.test(digestS3Object) ||
    metadata["digestSignatureAlgorithm"] !== "SHA256withRSA" ||
    typeof digestPublicKeyFingerprint !== "string" ||
    !/^[a-f0-9]{16,128}$/i.test(digestPublicKeyFingerprint) ||
    (previousDigestSignature != null &&
      (typeof previousDigestSignature !== "string" ||
        !/^[a-f0-9]+$/i.test(previousDigestSignature))) ||
    !Array.isArray(logFiles)
  ) {
    invalidArchive();
  }
  const start = Date.parse(digestStartTime);
  const end = Date.parse(digestEndTime);
  const backfillTime =
    backfillGenerationTimestamp === undefined ? undefined : Date.parse(backfillGenerationTimestamp);
  if (
    !Number.isFinite(start) ||
    !Number.isFinite(end) ||
    start >= end ||
    end - start > 86_400_000 ||
    end > Date.now() ||
    digestS3Object.endsWith("_backfill.json.gz") !== (backfillTime !== undefined) ||
    (backfillTime !== undefined && (!Number.isFinite(backfillTime) || backfillTime > Date.now()))
  ) {
    invalidArchive();
  }

  const logHash = await sha256Hex(log);
  const matchingLogs = logFiles
    .map(record)
    .filter(
      (entry) =>
        entry["hashAlgorithm"] === "SHA-256" &&
        entry["hashValue"] === logHash &&
        entry["s3Bucket"] === digestS3Bucket &&
        typeof entry["s3Object"] === "string" &&
        entry["s3Object"].includes(`/${account}/CloudTrail/${region}/`),
    );
  if (matchingLogs.length !== 1) invalidArchive();

  let key = await cloudTrailPublicKey(region, start, end, digestPublicKeyFingerprint, fetch);
  if (!key && backfillTime !== undefined) {
    // CloudTrail may rotate keys between a backfill's historical interval and its generation.
    // AWS's validator searches one hour to each side of the S3 generation timestamp on a miss.
    const hour = 60 * 60_000;
    key = await cloudTrailPublicKey(
      region,
      backfillTime - hour,
      backfillTime + hour,
      digestPublicKeyFingerprint,
      fetch,
    );
  }
  if (!key) invalidArchive();
  const signingString = [
    digestEndTime,
    `${digestS3Bucket}/${digestS3Object}`,
    await sha256Hex(digest),
    previousDigestSignature ?? "null",
  ].join("\n");
  const signatureBytes = Uint8Array.from(signature.match(/../g)!, (byte) =>
    Number.parseInt(byte, 16),
  );
  if (
    !(await crypto.subtle.verify(rsaAlgorithm, key, signatureBytes, encoder.encode(signingString)))
  ) {
    invalidArchive();
  }

  const records = parseRecord(log)["Records"];
  if (!Array.isArray(records)) invalidArchive();
  return records;
}

async function cloudTrailPublicKey(
  region: string,
  start: number,
  end: number,
  fingerprint: string,
  fetch: (input: string, init: RequestInit) => Promise<Response>,
): Promise<CryptoKey | undefined> {
  const signal = AbortSignal.timeout(15_000);
  const response = await fetch(`https://cloudtrail.${region}.amazonaws.com/`, {
    method: "POST",
    headers: {
      "content-type": "application/x-amz-json-1.1",
      "x-amz-target": "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.ListPublicKeys",
    },
    body: JSON.stringify({ StartTime: start / 1000, EndTime: end / 1000 }),
    signal,
  }).catch(() => {
    throw new ProviderResourceUnresolvedError(
      "AWS CloudTrail archive key lookup could not be completed",
    );
  });
  if (!response.ok) {
    void response.body?.cancel().catch(() => undefined);
    throw new ProviderResourceUnresolvedError(
      `AWS CloudTrail ListPublicKeys failed (HTTP ${response.status}); verify existing public-key read permission`,
    );
  }
  const body = record(
    (await readAWSCloudTrailJSON(response, 64 * 1024, invalidArchive, signal)).value,
  );
  const keys = body["PublicKeyList"];
  if (!Array.isArray(keys) || body["NextToken"]) invalidArchive();
  const matching = keys.map(record).filter((key) => key["Fingerprint"] === fingerprint);
  if (matching.length === 0) return undefined;
  if (matching.length !== 1 || typeof matching[0]?.["Value"] !== "string") invalidArchive();
  try {
    // CloudTrail returns PKCS#1 DER. Web Crypto imports the same RSA key inside SPKI.
    const encoded = matching[0]["Value"];
    if (encoded.length > 2048) invalidArchive();
    let key = base64ToBytes(encoded);
    if (key[0] !== 0x30) key = base64ToBytes(new TextDecoder().decode(key));
    if (key.length < 256 || key.length > 1024) invalidArchive();
    const importKey = (spki: Uint8Array<ArrayBuffer>) =>
      crypto.subtle.importKey("spki", spki, { name: rsaAlgorithm, hash: "SHA-256" }, false, [
        "verify",
      ]);
    // CloudTrail examples include both SPKI and bare PKCS#1 RSA encodings.
    return await importKey(key).catch(() => {
      const bitString = der(0x03, [0, ...key]);
      return importKey(der(0x30, [...rsaPublicKeyAlgorithm, ...bitString]));
    });
  } catch {
    return invalidArchive();
  }
}

export async function readAWSCloudTrailJSON(
  response: Response,
  limit: number,
  invalid: () => never,
  signal?: AbortSignal,
): Promise<{ value: unknown; bytes: number }> {
  if (!response.body || limit <= 0) invalid();
  const reader = response.body.getReader();
  const decoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: false });
  let text = "";
  let bytes = 0;
  try {
    while (true) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- The provider response is read sequentially under a byte limit.
      const chunk = await (signal
        ? waitForProviderSignal(signal, () => reader.read())
        : reader.read());
      if (chunk.done) break;
      bytes += chunk.value.byteLength;
      if (bytes > limit) invalid();
      text += decoder.decode(chunk.value, { stream: true });
    }
    return { value: JSON.parse(text + decoder.decode()), bytes };
  } catch {
    return invalid();
  } finally {
    void reader.cancel().catch(() => undefined);
    reader.releaseLock();
  }
}

function der(tag: number, content: number[]): Uint8Array<ArrayBuffer> {
  const size = content.length;
  const length = [0x82, size >> 8, size & 0xff];
  return Uint8Array.of(tag, ...length, ...content);
}

function parseRecord(text: string): Record<string, unknown> {
  try {
    return record(JSON.parse(text));
  } catch {
    return invalidArchive();
  }
}

function record(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}

function invalidArchive(): never {
  throw new ProviderResourceUnresolvedError(
    "AWS CloudTrail archive evidence is incomplete, corrupt, or conflicts with the retained scope",
  );
}

// This module is also used by the offline admission reader.
export interface AdmissionPolicy {
  issuerKey: string;
  records?: Record<string, unknown>;
}

const sha256 = /^[a-f0-9]{64}$/;
const isObject = (v: unknown): v is Record<string, unknown> =>
  typeof v === "object" && v !== null && !Array.isArray(v);

export function admissionPolicy(raw: string): AdmissionPolicy {
  const value: unknown = JSON.parse(raw);
  if (
    !isObject(value) ||
    typeof value["issuerKey"] !== "string" ||
    !/^[A-Za-z0-9+/]{43}=$/.test(value["issuerKey"]) ||
    (value["records"] !== undefined && !isObject(value["records"])) ||
    Object.keys(value).some((key) => key !== "issuerKey" && key !== "records")
  )
    throw new Error("Invalid shared image admission policy");
  return {
    issuerKey: value["issuerKey"],
    ...(value["records"] ? { records: value["records"] } : {}),
  };
}

async function hash(value: string) {
  const bytes = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(value));
  return Array.from(new Uint8Array(bytes), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

export function admissionKey(provider: string, region: string, resourceID: string) {
  return hash(
    JSON.stringify([
      provider,
      region,
      provider === "azure" ? resourceID.toLowerCase() : resourceID,
    ]),
  );
}

const bytes = (base64: string) => Uint8Array.from(atob(base64), (char) => char.charCodeAt(0));

function dedicatedBakeSource(proof: Record<string, unknown>): boolean {
  const qualifiedAt =
    typeof proof["qualifiedAt"] === "string" ? Date.parse(proof["qualifiedAt"]) : NaN;
  return (
    proof["schema"] === "crabbox.dedicated-image-bake.v1" &&
    (proof["sourceBase"] === "stock" || proof["sourceBase"] === "qualified-parent") &&
    proof["sourceUse"] === "exclusive-new-builder" &&
    proof["candidateTest"] === "fresh-explicit-full-smoke" &&
    typeof proof["builderRun"] === "string" &&
    proof["builderRun"].trim().length > 0 &&
    typeof proof["sourceSha"] === "string" &&
    /^[0-9a-f]{40}$/.test(proof["sourceSha"]) &&
    [
      "baseImageDigest",
      "sourceLeaseDigest",
      "sourceInstanceDigest",
      "capsuleSha256",
      "captureEvidenceDigest",
      "smokeEvidenceDigest",
      "leaseDigest",
      "instanceDigest",
    ].every((field) => typeof proof[field] === "string" && sha256.test(proof[field])) &&
    proof["sourceLeaseDigest"] !== proof["leaseDigest"] &&
    proof["sourceInstanceDigest"] !== proof["instanceDigest"] &&
    Number.isFinite(qualifiedAt) &&
    qualifiedAt <= Date.now()
  );
}

export async function verifyBakeStatement(issuerKey: string, envelope: unknown) {
  if (
    !isObject(envelope) ||
    typeof envelope["statement"] !== "string" ||
    envelope["statement"].length > 8192 ||
    typeof envelope["signature"] !== "string" ||
    !/^[A-Za-z0-9+/]{86}==$/.test(envelope["signature"])
  )
    throw new Error("Invalid bake attestation envelope");
  const key = await crypto.subtle.importKey("raw", bytes(issuerKey), "Ed25519", false, ["verify"]);
  if (
    !(await crypto.subtle.verify(
      "Ed25519",
      key,
      bytes(envelope["signature"]),
      new TextEncoder().encode(envelope["statement"]),
    ))
  )
    throw new Error("Unauthenticated bake attestation");
  const proof: unknown = JSON.parse(envelope["statement"]);
  if (
    !isObject(proof) ||
    !dedicatedBakeSource(proof) ||
    !(proof["provider"] === "aws" || proof["provider"] === "azure") ||
    typeof proof["region"] !== "string" ||
    !proof["region"] ||
    typeof proof["resourceID"] !== "string" ||
    !proof["resourceID"] ||
    typeof proof["immutableID"] !== "string" ||
    !proof["immutableID"] ||
    (proof["target"] !== "linux" &&
      proof["target"] !== "windows" &&
      !(proof["target"] === "macos" && proof["provider"] === "aws")) ||
    typeof proof["architecture"] !== "string" ||
    !proof["architecture"] ||
    (proof["target"] === "linux"
      ? typeof proof["os"] !== "string" || !proof["os"]
      : proof["os"] !== undefined) ||
    ((proof["target"] === "macos" || proof["provider"] === "azure") &&
      (typeof proof["serverType"] !== "string" || !proof["serverType"])) ||
    (proof["provider"] === "aws" &&
      (typeof proof["accountID"] !== "string" ||
        !/^\d{12}$/.test(proof["accountID"]) ||
        !/^ami-[0-9a-f]+$/.test(proof["resourceID"]) ||
        proof["resourceID"] !== proof["immutableID"] ||
        !Array.isArray(proof["snapshots"]) ||
        !proof["snapshots"].length ||
        proof["snapshots"].some((v) => typeof v !== "string" || !/^snap-[0-9a-f]+$/.test(v)) ||
        new Set(proof["snapshots"]).size !== proof["snapshots"].length)) ||
    (proof["provider"] === "azure" &&
      !/^\/subscriptions\/[^/]+\/resourceGroups\/[^/]+\/providers\/Microsoft\.Compute\/snapshots\/[^/]+$/i.test(
        proof["resourceID"],
      ))
  )
    throw new Error("Incomplete dedicated image bake evidence");
  return {
    proof,
    digest: await hash(envelope["statement"]),
    key: await admissionKey(proof["provider"], proof["region"], proof["resourceID"]),
  };
}

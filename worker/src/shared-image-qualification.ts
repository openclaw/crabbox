import { sha256Hex } from "./encoding";
import { json } from "./http";
import type { Env, ProviderImage } from "./types";

interface SharedImageQualification {
  provider: "aws" | "azure";
  region: string;
  resourceID: string;
  immutableID: string;
  accountID?: string;
  snapshots?: string[];
  target: string;
  os?: string;
  architecture: string;
  sourceSha: string;
  capsuleSha256: string;
  evidenceSha256: string;
  leaseDigest: string;
  instanceDigest: string;
  qualifiedAt: string;
}

type PromotionScope = Pick<ProviderImage, "target" | "os" | "architecture" | "region">;

export async function sharedImageQualification(
  env: Env,
  observed: ProviderImage,
  scope: PromotionScope,
): Promise<string | undefined> {
  // The protected qualification Worker uses a separate per-run Fleet namespace.
  if (
    observed.provider === "aws" &&
    typeof env.CRABBOX_AWS_QUALIFICATION_TRANSPORT?.execute === "function"
  ) {
    return "isolated-qualification";
  }
  if (
    !observed.resourceID ||
    !observed.immutableID ||
    !observed.region ||
    observed.region !== scope.region ||
    !scope.architecture ||
    !scope.target
  )
    return undefined;
  const aws = observed.provider === "aws";
  if (aws) {
    if (
      observed.kind !== "aws-ami" ||
      observed.state !== "available" ||
      observed.id !== observed.resourceID ||
      observed.id !== observed.immutableID ||
      !/^ami-[0-9a-f]+$/.test(observed.id) ||
      !/^\d{12}$/.test(observed.accountID ?? "") ||
      observed.architecture !== scope.architecture ||
      !observed.snapshots?.length ||
      observed.snapshots.some((id) => !/^snap-[0-9a-f]+$/.test(id)) ||
      new Set(observed.snapshots).size !== observed.snapshots.length
    )
      return undefined;
  } else if (
    observed.provider !== "azure" ||
    observed.kind !== "azure-os-disk-snapshot" ||
    !/^\/subscriptions\/[^/]+\/resourceGroups\/[^/]+\/providers\/Microsoft\.Compute\/snapshots\/[^/]+$/i.test(
      observed.resourceID,
    ) ||
    !["available", "ready", "succeeded", "completed"].includes(observed.state.toLowerCase())
  )
    return undefined;

  let entries: unknown;
  try {
    entries = JSON.parse(env.CRABBOX_SHARED_IMAGE_QUALIFICATIONS ?? "[]");
  } catch {
    return undefined;
  }
  if (!Array.isArray(entries)) return undefined;
  const matches = entries.filter((entry) => {
    const record = entry?.record;
    return (
      record?.provider === observed.provider &&
      record.region === observed.region &&
      typeof record.resourceID === "string" &&
      (aws
        ? record.resourceID === observed.resourceID
        : record.resourceID.toLowerCase() === observed.resourceID!.toLowerCase())
    );
  });
  if (matches.length !== 1) return undefined;
  const { sha256, record: proof } = matches[0] as {
    sha256: string;
    record: SharedImageQualification;
  };
  const age = Date.now() - Date.parse(proof.qualifiedAt);
  if (
    proof.immutableID !== observed.immutableID ||
    proof.target !== scope.target ||
    proof.os !== scope.os ||
    proof.architecture !== scope.architecture ||
    typeof proof.qualifiedAt !== "string" ||
    !Number.isFinite(age) ||
    age < 0 ||
    age >= 30 * 86400_000 ||
    typeof proof.sourceSha !== "string" ||
    !/^[a-f0-9]{40}$/.test(proof.sourceSha) ||
    typeof proof.capsuleSha256 !== "string" ||
    !/^[a-f0-9]{64}$/.test(proof.capsuleSha256) ||
    ![proof.evidenceSha256, proof.leaseDigest, proof.instanceDigest].every(
      (value) => typeof value === "string" && /^[a-f0-9]{64}$/.test(value),
    )
  )
    return undefined;
  if (
    aws &&
    (proof.accountID !== observed.accountID ||
      !Array.isArray(proof.snapshots) ||
      JSON.stringify(proof.snapshots.toSorted()) !== JSON.stringify(observed.snapshots!.toSorted()))
  )
    return undefined;
  const fingerprint = await sha256Hex(JSON.stringify(proof, Object.keys(proof).toSorted()));
  return fingerprint === sha256 ? fingerprint : undefined;
}

export function imageQualificationRequired(): Response {
  return json(
    {
      error: "image_qualification_required",
      message: "Shared promotion requires current qualification for the exact image and source.",
    },
    { status: 409 },
  );
}

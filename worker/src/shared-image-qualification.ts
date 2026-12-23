import { sha256Hex } from "./encoding";
import { json } from "./http";
import { admissionKey, admissionPolicy, verifyBakeStatement } from "./shared-image-attestation";
import type { Env, ProviderImage } from "./types";

type Scope = Pick<ProviderImage, "target" | "os" | "architecture" | "region" | "serverType">;

export async function sharedImageQualification(
  policyInput: string,
  env: Env,
  observed: ProviderImage,
  scope: Scope,
): Promise<string | undefined> {
  if (
    !observed.provider ||
    !observed.resourceID ||
    !observed.immutableID ||
    !observed.region ||
    observed.region !== scope.region
  )
    return undefined;
  try {
    const policy = admissionPolicy(policyInput);
    const key = await admissionKey(observed.provider, observed.region, observed.resourceID);
    const envelope = policy.records
      ? policy.records[key]
      : await env.CRABBOX_SHARED_IMAGE_RECORDS?.get(key, "json");
    const {
      proof,
      digest,
      key: attestedKey,
    } = await verifyBakeStatement(policy.issuerKey, envelope);
    if (
      attestedKey !== key ||
      proof["immutableID"] !== observed.immutableID ||
      proof["target"] !== scope.target ||
      proof["os"] !== scope.os ||
      proof["architecture"] !== scope.architecture ||
      ((scope.target === "macos" || observed.provider === "azure") &&
        proof["serverType"] !== scope.serverType) ||
      (observed.checkpointSourceLeaseID &&
        proof["sourceLeaseDigest"] !== (await sha256Hex(observed.checkpointSourceLeaseID)))
    )
      return undefined;
    if (observed.provider === "aws") {
      if (
        observed.kind !== "aws-ami" ||
        observed.state !== "available" ||
        observed.id !== observed.resourceID ||
        observed.accountID !== proof["accountID"] ||
        observed.architecture !== proof["architecture"] ||
        JSON.stringify(observed.snapshots?.toSorted()) !==
          JSON.stringify((proof["snapshots"] as string[]).toSorted())
      )
        return undefined;
    } else if (
      observed.provider !== "azure" ||
      observed.kind !== "azure-os-disk-snapshot" ||
      !["available", "ready", "succeeded", "completed"].includes(observed.state.toLowerCase())
    )
      return undefined;
    return digest;
  } catch {
    return undefined;
  }
}

export function imageQualificationRequired(): Response {
  return json(
    {
      error: "image_qualification_required",
      message: "Shared promotion requires an authorized bake of this exact image.",
    },
    { status: 409 },
  );
}

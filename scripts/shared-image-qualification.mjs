import assert from "node:assert/strict";
import { readFileSync, realpathSync } from "node:fs";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";

import {
  loadCohort,
  measurementPolicy,
  projectManifest,
  validateCohort,
  validatePromotionReceipt,
} from "./devtools-image-proof.mjs";
import { parseStrictJSON } from "./generate-linux-readiness.mjs";
import {
  canonical,
  digest,
  qualificationConfig,
  verifyAttestationIdentity,
} from "./image-qualification-control.mjs";

const sha40 = /^[0-9a-f]{40}$/;
const sha64 = /^[0-9a-f]{64}$/;
const runIdPattern = /^image-qualification-[0-9]+-1$/;
const read = (path) => parseStrictJSON(readFileSync(path, "utf8"), "qualification evidence");

export function sharedRetainedQualification(
  deployment,
  finalization,
  proof,
  config,
  authorityPolicy,
) {
  const retained = config.retainedImage;
  if (
    !retained ||
    finalization.result !== "finalized" ||
    finalization.runId !== deployment.runId ||
    !runIdPattern.test(deployment.runId) ||
    !sha40.test(deployment.candidateSha) ||
    !sha40.test(retained.sourceSha) ||
    !sha64.test(retained.capsuleSha256) ||
    !/^\d{12}$/.test(authorityPolicy.accountId) ||
    deployment.policyConfigDigest !== digest(canonical(config)) ||
    deployment.policyHash !== digest(canonical(authorityPolicy)) ||
    ["region", "baseAmiId", "subnetId", "securityGroupId"].some(
      (key) => config[key] !== authorityPolicy[key],
    )
  ) {
    throw new Error("retained qualification does not match protected deployment and policy");
  }
  const attestation = finalization.attestation;
  verifyAttestationIdentity(attestation, deployment, { finalized: true });
  // The protected finalizer has already verified the private finalReceipt. Its
  // public projection omits that receipt. Recheck the exported launch and smoke.
  const execution = proof.execution;
  const launches = attestation.operations
    .filter((op) => op.action === "RunInstances")
    .flatMap((op) => op.signerDispatches);
  if (
    launches.length !== 1 ||
    launches[0]?.outcome !== "accepted" ||
    !sha64.test(execution.leaseDigest) ||
    !sha64.test(execution.instanceDigest) ||
    execution.launchCount !== 1 ||
    execution.smokeCount < 1 ||
    !Number.isInteger(execution.smokeCount) ||
    execution.mintExit !== 86 ||
    execution.injectedAfterPromotedSmoke !== true ||
    execution.normalSelection !== true ||
    execution.exactPromotedRevision !== true ||
    execution.selectedImageDigest !== digest(retained.imageId) ||
    execution.selectedImageDigest !== proof.catalog.failedImageDigest ||
    !sha64.test(execution.selectedRevisionDigest) ||
    execution.selectedRevisionDigest !== proof.catalog.failedRevisionDigest
  ) {
    throw new Error("retained execution does not prove a fresh smoke of the exact image");
  }
  return {
    provider: "aws",
    region: config.region,
    resourceID: retained.imageId,
    immutableID: retained.imageId,
    snapshots: [retained.snapshotId],
    accountID: authorityPolicy.accountId,
    target: "linux",
    os: "ubuntu:24.04",
    architecture: "x86_64",
    sourceSha: retained.sourceSha,
    capsuleSha256: retained.capsuleSha256,
    qualifiedAt: attestation.enrolledAt,
    leaseDigest: execution.leaseDigest,
    instanceDigest: execution.instanceDigest,
    evidenceSha256: digest(canonical([deployment, finalization, proof.execution, proof.catalog])),
  };
}

export function sharedMeasuredQualification(policyInput, cohorts, manifest, receipt) {
  const policy = measurementPolicy(policyInput);
  const { image } = receipt;
  assert.match(image.id, /^ami-[0-9a-f]+$/);
  assert.equal(image.resourceID, image.id);
  assert.equal(image.provider, "aws");
  assert.equal(image.kind, "aws-ami");
  assert.equal(image.target, "linux");
  assert.equal(image.architecture, "x86_64");
  assert.ok(["ubuntu:24.04", "ubuntu:26.04"].includes(image.os));
  const accountID = image.accountID ?? image.accountId;
  assert.match(accountID, /^\d{12}$/);
  assert.ok(!image.accountID || !image.accountId || image.accountID === image.accountId);
  assert.ok(
    Array.isArray(image.snapshots) &&
      image.snapshots.length > 0 &&
      image.snapshots.every((id) => /^snap-[0-9a-f]+$/.test(id)) &&
      new Set(image.snapshots).size === image.snapshots.length,
  );
  assert.ok(Number.isFinite(Date.parse(image.promotedAt)));
  validatePromotionReceipt(policy, cohorts[0].selections[0], receipt, image.id);
  const summaries = ["baseline", "candidate", "promoted"].map((phase, index) =>
    validateCohort(policy, phase, cohorts[index], cohorts.slice(0, index), image.id),
  );
  assert.deepEqual(manifest, projectManifest(policy, summaries, receipt));
  return {
    provider: "aws",
    region: policy.region,
    resourceID: image.id,
    immutableID: image.id,
    accountID,
    snapshots: image.snapshots,
    target: image.target,
    architecture: image.architecture,
    os: image.os,
    sourceSha: policy.sourceRevision,
    capsuleSha256: policy.recipeDigest.slice(7),
    qualifiedAt: image.promotedAt,
    leaseDigest: digest(cohorts[1].selections[0].id),
    instanceDigest: digest(cohorts[1].selections[0].cloudID),
    evidenceSha256: digest(canonical([manifest, receipt, policy])),
  };
}

async function main([mode, ...args]) {
  if (mode === "retained" && args.length === 3) {
    const [deployment, finalization, directory] = args;
    const config = qualificationConfig();
    const { baseAmiId, region, securityGroupId, subnetId } = config;
    return sharedRetainedQualification(
      read(deployment),
      read(finalization),
      {
        execution: read(resolve(directory, "execution-state.json")),
        catalog: read(resolve(directory, "catalog-rollback.json")),
      },
      config,
      {
        accountId: process.env.QUALIFICATION_AWS_ACCOUNT_ID,
        rootGB: Number(process.env.QUALIFICATION_ROOT_GB),
        baseAmiId,
        region,
        securityGroupId,
        subnetId,
      },
    );
  }
  if (mode === "measured" && args.length === 3) {
    const [directory, manifest, receipt] = args;
    const cohorts = await Promise.all(
      ["baseline", "candidate", "promoted"].map((phase) => loadCohort(directory, phase)),
    );
    return sharedMeasuredQualification(
      read(resolve(directory, "policy.json")),
      cohorts,
      read(manifest),
      read(receipt),
    );
  }
  throw new Error(
    "usage: shared-image-qualification.mjs retained DEPLOYMENT FINALIZATION EXECUTION_DIR | measured MEASUREMENT_DIR MANIFEST RECEIPT",
  );
}

if (process.argv[1] && realpathSync(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const record = await main(process.argv.slice(2));
  console.log(JSON.stringify([{ sha256: digest(canonical(record)), record }]));
}

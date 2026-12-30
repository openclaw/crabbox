import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash, generateKeyPairSync, sign } from "node:crypto";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

test("offline import binds an authorized capture and fresh candidate before publication", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "bake-statement-"));
  t.after(() => rmSync(dir, {recursive: true, force: true}));
  const {publicKey, privateKey} = generateKeyPairSync("ed25519");
  const keyFile = join(dir, "issuer");
  const file = join(dir, "bake");
  writeFileSync(keyFile, Buffer.from(publicKey.export({format: "jwk"}).x, "base64url").toString("base64"));
  const digest = value => createHash("sha256").update(value).digest("hex");
  const proof = {
    schema: "crabbox.dedicated-image-bake.v1", builderRun: "approved-run", sourceBase: "stock",
    sourceUse: "exclusive-new-builder", candidateTest: "fresh-explicit-full-smoke",
    sourceSha: "a".repeat(40), capsuleSha256: digest("recipe"), baseImageDigest: digest("stock"),
    captureEvidenceDigest: digest("capture"), smokeEvidenceDigest: digest("candidate"),
    sourceLeaseDigest: digest("builder"), sourceInstanceDigest: digest("source-instance"),
    leaseDigest: digest("candidate-lease"), instanceDigest: digest("new-instance"),
    qualifiedAt: "2025-01-01T00:00:00Z", provider: "aws", region: "us-west-2",
    resourceID: "ami-12345", immutableID: "ami-12345", accountID: "123456789012",
    snapshots: ["snap-12345"], target: "windows", architecture: "x86_64",
  };
  const statement = JSON.stringify(proof);
  const envelope = {statement, signature: sign(null, Buffer.from(statement), privateKey).toString("base64")};
  writeFileSync(file, JSON.stringify(envelope));
  const run = () => spawnSync(process.execPath, [join(import.meta.dirname, "shared-image-qualification.mjs"), keyFile, file], {encoding: "utf8"});
  const imported = run();
  assert.equal(imported.status, 0, imported.stderr);
  assert.deepEqual(JSON.parse(imported.stdout), [{
    key: digest(JSON.stringify([proof.provider, proof.region, proof.resourceID])),
    value: JSON.stringify(envelope),
  }]);
  writeFileSync(file, JSON.stringify({...envelope, statement: statement.replace("ami-12345", "ami-23456")}));
  const rejected = run();
  assert.notEqual(rejected.status, 0);
  assert.equal(rejected.stdout, "");
});

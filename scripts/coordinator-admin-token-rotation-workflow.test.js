import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";

const repoRoot = path.resolve(import.meta.dirname, "..");
const workflow = fs.readFileSync(
  path.join(repoRoot, ".github", "workflows", "coordinator-admin-token-rotate.yml"),
  "utf8",
);
const deployWorkflow = fs.readFileSync(
  path.join(repoRoot, ".github", "workflows", "coordinator-deploy.yml"),
  "utf8",
);

test("coordinator admin-token rotation is protected and manual", () => {
  assert.match(workflow, /^  workflow_dispatch:$/m);
  assert.doesNotMatch(workflow, /^  (?:push|pull_request|schedule):/m);
  assert.match(workflow, /environment: coordinator/);
  assert.match(
    workflow,
    /expected_workflow_ref="\$GITHUB_REPOSITORY\/\.github\/workflows\/coordinator-admin-token-rotate\.yml@\$expected_ref"/,
  );
  assert.match(workflow, /\[\[ "\$GITHUB_REF" == "\$expected_ref" \]\]/);
  assert.match(workflow, /\[\[ "\$REF_PROTECTED" == true \]\]/);
  assert.match(workflow, /\[\[ "\$WORKFLOW_SHA" == "\$RUN_SHA" \]\]/);
  assert.match(workflow, /ref: \$\{\{ github\.workflow_sha \}\}/);
  assert.match(workflow, /persist-credentials: false/);
});

test("deployment and rotation share a writer slot without cancelling one another", () => {
  assert.match(
    deployWorkflow,
    /^concurrency:\n  group: coordinator-deploy\n  cancel-in-progress: false$/m,
  );
  assert.match(
    workflow,
    /^concurrency:\n  group: coordinator-admin-token-rotate\n  cancel-in-progress: false$/m,
  );
  const writerSlot =
    /^    concurrency:\n      group: coordinator-production-write\n      cancel-in-progress: false$/m;
  const deployJob = deployWorkflow.split(/^  deploy:\n/m)[1];
  const rotateJob = workflow.split(/^  rotate:\n/m)[1];
  assert.match(deployJob.split(/^  [\w-]+:\n/m)[0], writerSlot);
  assert.match(rotateJob.split(/^  [\w-]+:\n/m)[0], writerSlot);
});

test("rotation keeps both credentials environment-scoped and off argv", () => {
  assert.equal((workflow.match(/secrets\.CLOUDFLARE_API_TOKEN/g) ?? []).length, 1);
  assert.equal((workflow.match(/secrets\.CRABBOX_ADMIN_TOKEN_NEXT/g) ?? []).length, 1);
  assert.match(
    workflow,
    /printf '%s' "\$CRABBOX_ADMIN_TOKEN_NEXT" \| npx wrangler secret put CRABBOX_ADMIN_TOKEN/,
  );
  assert.doesNotMatch(workflow, /echo "\$CRABBOX_ADMIN_TOKEN_NEXT"/);
  assert.doesNotMatch(workflow, /--token|--secret/);
});

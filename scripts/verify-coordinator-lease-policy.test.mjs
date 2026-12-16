import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { cpSync, existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

import {
  readCoordinatorPolicySnapshot,
  verifyCoordinatorLeasePolicy,
} from "./verify-coordinator-lease-policy.mjs";

const bindingName = "CRABBOX_LEASE_POLICY_OVERRIDES";
const desired = { orgs: { "example-org": { maxTTLSeconds: 7200 } } };
const config = { accountId: "a".repeat(32), apiToken: "synthetic-api-token" };
const plaintext = (value) => ({
  name: bindingName,
  type: "plain_text",
  text: JSON.stringify(value),
});
const settings = (...bindings) => ({ success: true, result: { bindings } });

function fixture(reply, desiredPolicy) {
  const calls = [];
  return {
    calls,
    run: (overrides = {}) =>
      verifyCoordinatorLeasePolicy({
        ...config,
        desiredOverrides: JSON.stringify(desiredPolicy),
        ...overrides,
        fetchImpl: async (url, options) => {
          calls.push({ url, options });
          if (reply instanceof Error) throw reply;
          return reply instanceof Response ? reply : Response.json(reply);
        },
      }),
  };
}

function assertInvalidSourceGuidance(message) {
  assert.match(message, /Source lease policy is invalid; deployment stopped/);
  for (const text of [
    bindingName,
    "reviewed deployment configuration",
    "owners",
    "orgs",
    "defaultTTLSeconds",
    "defaultIdleTimeoutSeconds",
    "maxTTLSeconds",
    "extension",
    "autoExtend",
    "allow or deny",
    "Then retry.",
  ]) {
    assert.ok(message.includes(text), `missing repair guidance: ${text}`);
  }
  assert.match(message, /integers from 1 to 86400/);
  assert.doesNotMatch(message, /synthetic-/);
}

test("reads only exact Worker settings without forwarding credentials", async () => {
  const f = fixture(settings({ name: "OTHER_SECRET", type: "secret_text" }));
  await f.run();
  assert.equal(f.calls.length, 1);
  const [{ url, options }] = f.calls;
  assert.equal(
    url,
    `https://api.cloudflare.com/client/v4/accounts/${config.accountId}/workers/scripts/crabbox-coordinator/settings`,
  );
  assert.equal(options.method ?? "GET", "GET");
  assert.equal(options.redirect, "error");
  assert.equal(options.cache, "no-store");
  assert.ok(options.signal instanceof AbortSignal);
  assert.deepEqual(options.headers, { authorization: `Bearer ${config.apiToken}` });
});

for (const resource of ["deployments", "settings", "version"]) {
  test(`identifies a failed ${resource} read without exposing the Cloudflare reply`, async () => {
    const deploymentId = "11111111-1111-4111-8111-111111111111";
    const versionId = "22222222-2222-4222-8222-222222222222";
    const responses = {
      deployments: {
        deployments: [{ id: deploymentId, versions: [{ version_id: versionId, percentage: 100 }] }],
      },
      settings: { bindings: [] },
      version: { resources: { bindings: [] } },
    };
    await assert.rejects(
      readCoordinatorPolicySnapshot({
        ...config,
        fetchImpl: async (url) => {
          const path = new URL(url).pathname.split("/crabbox-coordinator/")[1];
          const read = path === `versions/${versionId}` ? "version" : path;
          assert.ok(Object.hasOwn(responses, read), `unexpected Cloudflare resource ${path}`);
          return read === resource
            ? new Response("synthetic-private-reply", { status: 404 })
            : Response.json({ success: true, result: responses[read] });
        },
      }),
      {
        message: `Cloudflare Worker ${resource} request failed (HTTP 404). Check that the targeted resource exists and the configured token can read it.`,
      },
    );
  });
}

for (const [label, live, source] of [
  ["absent documents", settings(), undefined],
  ["absent live and empty source", settings(), {}],
  ["empty live and absent source", settings(plaintext({})), undefined],
  ["empty live groups", settings(plaintext({ orgs: {}, owners: {} })), undefined],
  ["empty source groups", settings(), { orgs: {}, owners: {} }],
  ["equal policies", settings(plaintext(desired)), desired],
  [
    "duration bounds and both switches",
    settings(
      plaintext({
        orgs: { "example-org": { defaultTTLSeconds: 1, defaultIdleTimeoutSeconds: 86400 } },
        owners: { alice: { maxTTLSeconds: 86400, extension: "deny", autoExtend: "allow" } },
      }),
    ),
    {
      orgs: { "example-org": { defaultTTLSeconds: 1, defaultIdleTimeoutSeconds: 86400 } },
      owners: { alice: { maxTTLSeconds: 86400, extension: "deny", autoExtend: "allow" } },
    },
  ],
  [
    "equal policies regardless of key order",
    settings(
      plaintext({
        orgs: desired.orgs,
        owners: { "github:12345": { extension: "deny", maxTTLSeconds: 7200 } },
      }),
    ),
    { owners: { "github:12345": { maxTTLSeconds: 7200, extension: "deny" } }, orgs: desired.orgs },
  ],
]) {
  test(`permits ${label}`, async () => {
    assert.equal(await fixture(live, source).run(), undefined);
  });
}

for (const [label, live, source, summary] of [
  ["removed org", desired, undefined, '"orgs"["example-org"]'],
  ["added org", undefined, desired, '"orgs"["example-org"]'],
  [
    "changed policy",
    desired,
    { orgs: { "example-org": { maxTTLSeconds: 14400 } } },
    '"orgs"["example-org"]',
  ],
  [
    "removed owner",
    { owners: { "github:12345": { maxTTLSeconds: 7200 } } },
    undefined,
    '"owners"["github:12345"]',
  ],
  ["empty owner entry", { owners: { "github:12345": {} } }, undefined, '"owners"["github:12345"]'],
  ["unknown field", { additional: "synthetic-policy-value" }, undefined, '"additional"'],
  ["unknown empty object", { additional: {} }, undefined, '"additional"'],
  [
    "invalid duration repaired with valid source",
    { orgs: { "example-org": { maxTTLSeconds: "7200" } } },
    desired,
    '"orgs"["example-org"]',
  ],
  ["prototype key", JSON.parse('{"owners":{"__proto__":{}}}'), undefined, '"owners"["__proto__"]'],
  [
    "multiple groups",
    { owners: { "github:12345": { extension: "synthetic-policy-value" } }, orgs: desired.orgs },
    undefined,
    '"orgs"["example-org"], "owners"["github:12345"]',
  ],
]) {
  test(`requires acknowledgment and reports only keys: ${label}`, async () => {
    const f = fixture(live === undefined ? settings() : settings(plaintext(live)), source);
    let failure;
    await assert.rejects(f.run(), (error) => {
      failure = error.message;
      assert.ok(failure.includes(`Live and source lease policy differ at: ${summary}.`));
      assert.match(failure, /CRABBOX_ACKNOWLEDGE_LEASE_POLICY_REPLACEMENT=1/);
      assert.doesNotMatch(failure, /synthetic-|7200|14400/);
      return true;
    });
    const acknowledged = await f.run({ acknowledgeReplacement: true });
    assert.equal(acknowledged, `Live and source lease policy differ at: ${summary}.`);
    assert.ok(failure.startsWith(acknowledged));
  });
}

for (const [label, live, message] of [
  [
    "secret-valued override",
    settings({ name: bindingName, type: "secret_text" }),
    /not one readable plaintext/,
  ],
  [
    "missing plaintext",
    settings({ name: bindingName, type: "plain_text" }),
    /not one readable plaintext/,
  ],
  [
    "duplicate binding",
    settings(plaintext(desired), plaintext(desired)),
    /not one readable plaintext/,
  ],
  [
    "invalid override JSON",
    settings({ name: bindingName, type: "plain_text", text: "synthetic-private-invalid" }),
    /not readable JSON/,
  ],
  [
    "empty override text",
    settings({ name: bindingName, type: "plain_text", text: "" }),
    /not readable JSON/,
  ],
  ["null document", settings(plaintext(null)), /invalid document shape/],
  ["array document", settings(plaintext([])), /invalid document shape/],
  ["array group", settings(plaintext({ owners: [] })), /invalid document shape/],
  ["null group", settings(plaintext({ orgs: null })), /invalid document shape/],
  [
    "invalid entry",
    settings(plaintext({ owners: { "github:12345": 123 } })),
    /invalid document shape/,
  ],
  ["missing bindings", { success: true, result: {} }, /did not confirm/],
  ["API rejection", { success: false, errors: [{ message: config.apiToken }] }, /did not confirm/],
  ["HTTP failure", new Response(config.apiToken, { status: 403 }), /HTTP 403/],
  ["non-JSON reply", new Response(config.apiToken), /returned invalid JSON/],
  ["transport failure", new Error(config.apiToken), /request failed/],
]) {
  for (const acknowledgeReplacement of [false, true]) {
    test(`fails closed without disclosing values (${acknowledgeReplacement}): ${label}`, async () => {
      await assert.rejects(fixture(live).run({ acknowledgeReplacement }), (error) => {
        assert.match(error.message, message);
        assert.doesNotMatch(error.message, /synthetic-/);
        return true;
      });
    });
  }
}

for (const overrides of [
  { accountId: "../synthetic-value" },
  { apiToken: "" },
  { desiredOverrides: "synthetic-invalid" },
  { desiredOverrides: "null" },
  { desiredOverrides: JSON.stringify({ orgs: [] }) },
]) {
  test(`rejects invalid source or authority before reading settings: ${JSON.stringify(overrides)}`, async () => {
    const f = fixture(settings());
    await assert.rejects(f.run({ ...overrides, acknowledgeReplacement: true }));
    assert.equal(f.calls.length, 0);
  });
}

for (const policy of [
  { orgs: { "example-org": { maxTTLSeconds: "7200" } } },
  { owners: { alice: { defaultTTLSeconds: 1.5 } } },
  { owners: { alice: { defaultIdleTimeoutSeconds: 0 } } },
  { owners: { alice: { maxTTLSeconds: 86401 } } },
  { owners: { alice: { extension: "yes" } } },
  { owners: { alice: { autoExtend: true } } },
  { owners: { alice: { runtimeExtension: true } } },
  { unknown: {} },
]) {
  test(`rejects runtime-invalid source before fetching, even when acknowledged: ${JSON.stringify(policy)}`, async () => {
    for (const acknowledgeReplacement of [false, true]) {
      const f = fixture(settings(plaintext(policy)), policy);
      // oxlint-disable-next-line eslint/no-await-in-loop -- verify both acknowledgment modes independently.
      await assert.rejects(f.run({ acknowledgeReplacement }), (error) => {
        assertInvalidSourceGuidance(error.message);
        return true;
      });
      assert.equal(f.calls.length, 0);
    }
  });
}

test("CLI rejects arguments before reading settings", () => {
  const result = spawnSync(
    process.execPath,
    [new URL("./verify-coordinator-lease-policy.mjs", import.meta.url).pathname, "unexpected"],
    { encoding: "utf8" },
  );
  assert.equal(result.status, 1);
  assert.match(result.stderr, /takes no arguments/);
});

test("CLI explains invalid source without reading Cloudflare settings", (t) => {
  const root = mkdtempSync(join(tmpdir(), "crabbox-policy-cli-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const scripts = join(root, "scripts");
  const worker = join(root, "worker");
  const wrangler = join(worker, "node_modules", "wrangler");
  mkdirSync(scripts, { recursive: true });
  mkdirSync(join(worker, "src"), { recursive: true });
  mkdirSync(wrangler, { recursive: true });
  cpSync(
    new URL("./verify-coordinator-lease-policy.mjs", import.meta.url),
    join(scripts, "verify-coordinator-lease-policy.mjs"),
  );
  cpSync(
    new URL("../worker/src/lease-policy-overrides.mjs", import.meta.url),
    join(worker, "src", "lease-policy-overrides.mjs"),
  );
  writeFileSync(join(worker, "package.json"), "{}\n");
  writeFileSync(
    join(worker, "wrangler.jsonc"),
    JSON.stringify({
      name: "crabbox-coordinator",
      vars: {
        [bindingName]: JSON.stringify({
          owners: { "synthetic-private-owner": { maxTTLSeconds: "synthetic-private-value" } },
        }),
      },
    }),
  );
  // Only Wrangler's config reader is stubbed; the actual CLI and validator run.
  // Trap fetch so a regression cannot contact Cloudflare with fixture credentials.
  writeFileSync(
    join(wrangler, "index.js"),
    `const fs = require("node:fs");
globalThis.fetch = async () => {
  fs.writeFileSync(__dirname + "/fetch-called", "called");
  throw new Error("unexpected network call");
};
exports.unstable_readConfig = ({ config }) => JSON.parse(fs.readFileSync(config, "utf8"));
`,
  );
  for (const acknowledgeReplacement of ["0", "1"]) {
    const result = spawnSync(
      process.execPath,
      [join(scripts, "verify-coordinator-lease-policy.mjs")],
      {
        encoding: "utf8",
        timeout: 5000,
        env: {
          CLOUDFLARE_ACCOUNT_ID: config.accountId,
          CLOUDFLARE_API_TOKEN: config.apiToken,
          CRABBOX_ACKNOWLEDGE_LEASE_POLICY_REPLACEMENT: acknowledgeReplacement,
        },
      },
    );
    assert.ifError(result.error);
    assert.equal(result.status, 1);
    assert.equal(result.stdout, "");
    assert.match(result.stderr, /^::error::/);
    assertInvalidSourceGuidance(result.stderr);
    assert.equal(existsSync(join(wrangler, "fetch-called")), false);
  }
});

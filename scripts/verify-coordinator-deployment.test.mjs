import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import test from "node:test";
import { verifyCoordinatorDeployment } from "./verify-coordinator-deployment.mjs";
import { bindingName, policyDigest } from "./verify-coordinator-lease-policy.mjs";

const sha = "a".repeat(40);
const config = { accountId: "b".repeat(32), apiToken: "synthetic-api-token", sha };
const versionId = "11111111-1111-4111-8111-111111111111";
const deployment = {
  id: "22222222-2222-4222-8222-222222222222",
  strategy: "percentage",
  versions: [{ version_id: versionId, percentage: 100 }],
};
const api = (latest = deployment) => ({ success: true, result: { deployments: [latest] } });
const health = {
  ok: true,
  service: "crabbox-coordinator",
  version: { id: versionId, tag: sha },
  fleetVersion: { id: versionId, tag: sha },
};

const scopedPolicy = {
  owners: { "github:1000000001": { maxTTLSeconds: 43200 } },
  orgs: { "example-org": { autoExtend: "deny" } },
};
const bindings = (policy) => [
  { name: bindingName, type: "plain_text", text: JSON.stringify(policy) },
];
const policyReplies = (policy) => [
  api(),
  { success: true, result: { bindings: bindings(policy) } },
  { success: true, result: { resources: { bindings: bindings(policy) } } },
  api(),
];

test("final workflow verification checks the complete policy after optional secret changes", async () => {
  const f = fixture([api(), health, ...policyReplies(scopedPolicy), api()]);
  assert.deepEqual(await f.run({ expectedPolicySHA256: policyDigest(scopedPolicy) }), {
    sha,
    deploymentId: deployment.id,
    versionId,
  });
  assert.equal(f.calls.length, 7);
  for (const { url, options } of f.calls) {
    assert.deepEqual(
      options.headers,
      new URL(url).origin === "https://api.cloudflare.com"
        ? { authorization: `Bearer ${config.apiToken}` }
        : {},
    );
    assert.equal(options.redirect, "error");
  }
});

test("final verification accepts a disabled adapter with credential reservations intact", async () => {
  const replies = policyReplies(scopedPolicy);
  const retainedBindings = [
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
    "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN",
    "CRABBOX_RUNTIME_ADAPTER_OWNER",
    "CRABBOX_RUNTIME_ADAPTER_ORG",
  ].map((name) => ({ name, type: "secret_text" }));
  replies[1].result.bindings.push(...retainedBindings);
  replies[2].result.resources.bindings.push(...retainedBindings);
  const f = fixture([api(), health, ...replies, api()]);
  assert.deepEqual(
    await f.run({
      expectedPolicySHA256: policyDigest(scopedPolicy),
      expectRuntimeAdapterDisabled: true,
    }),
    { sha, deploymentId: deployment.id, versionId },
  );
});

test("final verification rejects a retained adapter ID on the serving version", async () => {
  const replies = policyReplies(scopedPolicy);
  replies[2].result.resources.bindings.push({
    name: "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID",
    type: "secret_text",
  });
  const f = fixture([api(), health, ...replies]);
  await assert.rejects(
    f.run({ expectRuntimeAdapterDisabled: true }),
    /expected-absent binding remains/,
  );
});

test("final verification detects a lost or changed policy even when the requested commit serves", async () => {
  const f = fixture([api(), health, ...policyReplies({})]);
  await assert.rejects(
    f.run({ expectedPolicySHA256: policyDigest(scopedPolicy) }),
    /lease policy or serving version changed/,
  );
});

test("final verification rejects a deployment that changes during policy readback", async () => {
  const changed = api({ ...deployment, id: "33333333-3333-4333-8333-333333333333" });
  const replies = policyReplies(scopedPolicy);
  replies[3] = changed;
  const f = fixture([api(), health, ...replies]);
  await assert.rejects(
    f.run({ expectedPolicySHA256: policyDigest(scopedPolicy) }),
    /deployment changed during policy capture/,
  );
});

test("missing workflow policy output fails before network access", async () => {
  const f = fixture([]);
  await assert.rejects(f.run({ expectedPolicySHA256: "" }), /digest is missing or invalid/);
  assert.equal(f.calls.length, 0);
});

function fixture(replies = [api(), health, api()]) {
  const calls = [];
  return {
    calls,
    run: (overrides = {}) =>
      verifyCoordinatorDeployment({
        ...config,
        timeoutMs: 0,
        ...overrides,
        fetchImpl: async (url, options) => {
          calls.push({ url, options });
          assert.ok(calls.length <= replies.length, "unexpected extra request");
          const reply = replies[calls.length - 1];
          if (reply instanceof Error) throw reply;
          return reply instanceof Response ? reply : Response.json(reply);
        },
      }),
  };
}

function pollingClock(timeoutMs = 15_000) {
  let elapsed = 0;
  const delays = [];
  return {
    delays,
    options: {
      timeoutMs,
      pollIntervalMs: 5_000,
      now: () => elapsed,
      sleep: async (ms) => {
        delays.push(ms);
        elapsed += ms;
      },
    },
  };
}

test("waits for deferred Fleet adoption even after the Worker has switched", async () => {
  const pending = { ...health, fleetVersion: { id: "old", tag: "f".repeat(40) } };
  const f = fixture([api(), ...Array(61).fill(pending), health, api()]);
  const clock = pollingClock();
  const { now, sleep } = clock.options;
  assert.deepEqual(await f.run({ timeoutMs: undefined, now, sleep }), {
    sha,
    deploymentId: deployment.id,
    versionId,
  });
  assert.equal(now(), 305_000);
});

test("reports sanitized Fleet metadata when cutover stalls", async () => {
  const f = fixture([
    api(),
    { ...health, fleetVersion: { id: config.apiToken, tag: "old-tag", secret: "unrelated" } },
  ]);
  await assert.rejects(f.run(), (error) => {
    assert.match(error.message, /old-tag/);
    assert.doesNotMatch(error.message, /synthetic-api-token|unrelated/);
    return true;
  });
});

test("waits for public health to propagate before confirming the deployment", async () => {
  const stale = { ...health, version: { id: "previous-version", tag: "c".repeat(40) } };
  const f = fixture([api(), stale, stale, health, api()]);
  const clock = pollingClock();
  assert.deepEqual(await f.run(clock.options), { sha, deploymentId: deployment.id, versionId });
  assert.deepEqual(clock.delays, [5_000, 5_000]);
  assert.equal(f.calls.length, 5);
  for (const { url, options } of f.calls.slice(1, -1)) {
    assert.equal(new URL(url).searchParams.get("deployment"), sha);
    assert.deepEqual(options.headers, {});
    assert.ok(options.signal instanceof AbortSignal);
    assert.equal(options.cache, "no-store");
  }
});

for (const [label, version] of [
  ["never propagates", { id: "previous-version", tag: "c".repeat(40) }],
  ["keeps serving the wrong commit", { id: versionId, tag: "d".repeat(40) }],
]) {
  test(`exhausts the health budget when it ${label} and reports the last version`, async () => {
    const stale = { ...health, version };
    const f = fixture([api(), healthWithOldVersion(), stale, stale]);
    const clock = pollingClock(12_000);
    await assert.rejects(f.run(clock.options), (error) => {
      assert.match(error.message, /health did not confirm the active version and requested commit/);
      assert.ok(error.message.includes(JSON.stringify(version)));
      assert.doesNotMatch(error.message, /first-version|synthetic-api-token/);
      return true;
    });
    assert.deepEqual(clock.delays, [5_000, 5_000, 2_000]);
    assert.equal(f.calls.length, 4);
  });
}

function healthWithOldVersion() {
  return { ...health, version: { id: "first-version", tag: "e".repeat(40) } };
}

test("rejects a deployment that changes while health is propagating", async () => {
  const f = fixture([
    api(),
    healthWithOldVersion(),
    health,
    api({ ...deployment, id: "replacement-deployment" }),
  ]);
  const clock = pollingClock();
  await assert.rejects(f.run(clock.options), /changed during verification/);
  assert.deepEqual(clock.delays, [5_000]);
  assert.equal(f.calls.length, 4);
});

test("health mismatch diagnostics omit unrelated fields and redact the API token", async () => {
  const f = fixture([
    api(),
    {
      ...health,
      version: { id: config.apiToken, tag: `prefix-${config.apiToken}`, secret: "unrelated" },
      detail: "unrelated",
    },
  ]);
  await assert.rejects(f.run(), (error) => {
    assert.match(error.message, /\[redacted\]/);
    assert.doesNotMatch(error.message, /synthetic-api-token|unrelated/);
    return true;
  });
});

for (const [name, failure] of [
  ["timeout", () => new DOMException(config.apiToken, "TimeoutError")],
  ["connection reset", () => new TypeError("fetch failed", { cause: { code: "ECONNRESET" } })],
  ["temporary HTTP failure", () => new Response(null, { status: 503 })],
]) {
  test(`continues health polling after a ${name} during Fleet adoption`, async () => {
    const clock = pollingClock();
    const f = fixture([
      api(),
      { ...health, fleetVersion: null },
      failure(),
      health,
      ...policyReplies(scopedPolicy),
      api(),
    ]);
    const result = await f.run({
      ...clock.options,
      expectedPolicySHA256: policyDigest(scopedPolicy),
    });
    assert.equal(result.versionId, versionId);
    assert.deepEqual(clock.delays, [5_000, 5_000]);
    assert.equal(f.calls.length, 9);
    for (const { url, options } of f.calls.slice(1, 4)) {
      assert.equal(new URL(url).searchParams.get("deployment"), sha);
      assert.deepEqual(options.headers, {});
      assert.equal(options.redirect, "error");
    }
  });
}

test("transient failures cannot extend the deadline or erase the last Fleet version", async () => {
  const clock = pollingClock(12_000);
  const stale = { ...health, fleetVersion: { id: "previous-fleet", tag: "d".repeat(40) } };
  const f = fixture([
    api(),
    stale,
    new Response(null, { status: 504 }),
    new DOMException(config.apiToken, "TimeoutError"),
  ]);
  await assert.rejects(f.run(clock.options), (err) => {
    assert.match(err.message, /previous-fleet/);
    assert.match(err.message, /12000ms/);
    assert.match(err.message, /timed out/i);
    assert.doesNotMatch(err.message, /synthetic-api-token/);
    return true;
  });
  assert.deepEqual(clock.delays, [5_000, 5_000, 2_000]);
  assert.equal(f.calls.length, 4);
});

test("a timeout followed by a healthy response still requires a stable deployment", async () => {
  const f = fixture([
    api(),
    new DOMException("timeout", "TimeoutError"),
    health,
    api({ ...deployment, id: "other" }),
  ]);
  await assert.rejects(f.run(pollingClock().options), /changed during verification/);
});

test("a Cloudflare API timeout is not retried as a public health failure", async () => {
  const f = fixture([new DOMException(config.apiToken, "TimeoutError")]);
  await assert.rejects(f.run(pollingClock().options), /Cloudflare deployments.*timed out/);
  assert.equal(f.calls.length, 1);
});

for (const [name, response] of [
  ["forbidden", new Response(null, { status: 403 })],
  ["malformed JSON", new Response("not JSON")],
]) {
  test(`fails immediately on ${name} even with polling time left`, async () => {
    const f = fixture([api(), response, health, api()]);
    await assert.rejects(f.run(pollingClock().options), /HTTP 403|invalid JSON/);
    assert.equal(f.calls.length, 2);
  });
}

test("a failed health retry includes the last reported version", async () => {
  const stale = healthWithOldVersion();
  const f = fixture([api(), stale, new Error(config.apiToken)]);
  const clock = pollingClock();
  await assert.rejects(f.run(clock.options), (error) => {
    assert.match(error.message, /Coordinator health request failed/);
    assert.ok(error.message.includes(JSON.stringify(stale.version)));
    assert.doesNotMatch(error.message, /synthetic-api-token/);
    return true;
  });
  assert.deepEqual(clock.delays, [5_000]);
});

test("confirms public health matches the sole active version across the check", async () => {
  const f = fixture();
  assert.deepEqual(await f.run(), { sha, deploymentId: deployment.id, versionId });
  assert.equal(f.calls.length, 3);
  assert.equal(f.calls[0].url, f.calls[2].url);
  assert.equal(new URL(f.calls[0].url).origin, "https://api.cloudflare.com");
  assert.equal(new URL(f.calls[1].url).origin, "https://crabbox.openclaw.ai");
  assert.equal(new URL(f.calls[1].url).searchParams.get("deployment"), sha);
  for (const [index, { options }] of f.calls.entries()) {
    assert.equal(options.method ?? "GET", "GET");
    assert.equal(options.redirect, "error");
    assert.equal(options.cache, "no-store");
    assert.ok(options.signal instanceof AbortSignal);
    assert.deepEqual(
      options.headers,
      index === 1 ? {} : { authorization: `Bearer ${config.apiToken}` },
    );
  }
});

for (const [label, override] of [
  ["missing token", { apiToken: "" }],
  ["missing account", { accountId: undefined }],
  ["invalid account path", { accountId: "../synthetic-api-token" }],
  ["abbreviated SHA", { sha: "a".repeat(7) }],
  ["missing SHA", { sha: undefined }],
]) {
  test(`rejects ${label} before making any request`, async () => {
    const f = fixture();
    await assert.rejects(f.run(override), /before verification|full commit SHA/);
    assert.equal(f.calls.length, 0);
  });
}

for (const [label, data] of [
  ["Cloudflare API rejection", { success: false, errors: [{ message: config.apiToken }] }],
  ["empty deployment history", { success: true, result: { deployments: [] } }],
  ["missing result", { success: true }],
  ["missing deployment identity", api({ ...deployment, id: "" })],
  ["missing version identity", api({ ...deployment, versions: [{ percentage: 100 }] })],
  [
    "partial deployment",
    api({ ...deployment, versions: [{ version_id: versionId, percentage: 50 }] }),
  ],
  [
    "gradual rollout",
    api({
      ...deployment,
      versions: [
        { version_id: versionId, percentage: 90 },
        { version_id: "previous-version", percentage: 10 },
      ],
    }),
  ],
  ["malformed versions", api({ ...deployment, versions: {} })],
]) {
  test(`fails visibly on ${label}`, async () => {
    const f = fixture([data]);
    await assert.rejects(f.run(), /Expected one active coordinator version at 100%/);
    assert.equal(f.calls.length, 1);
  });
}

test("uses the latest deployment rather than a matching historical deployment", async () => {
  const f = fixture([
    {
      success: true,
      result: { deployments: [{ ...deployment, versions: [] }, deployment] },
    },
  ]);
  await assert.rejects(f.run(), /Expected one active coordinator version/);
});

for (const [label, body] of [
  ["edge-only health", { ...health, fleetVersion: undefined }],
  ["Fleet resetting", { ...health, fleetVersion: null }],
  ["stale Fleet version", { ...health, fleetVersion: { id: "old", tag: sha } }],
  ["stale Fleet tag", { ...health, fleetVersion: { id: versionId, tag: "f".repeat(40) } }],
  ["stale commit", { ...health, version: { ...health.version, tag: "c".repeat(40) } }],
  ["wrong serving version", { ...health, version: { ...health.version, id: "previous-version" } }],
  ["untagged version after secret change", { ...health, version: { id: versionId } }],
  ["missing metadata", { ok: true, service: health.service }],
  ["unhealthy coordinator", { ...health, ok: false }],
  ["wrong service", { ...health, service: "another-worker" }],
  ["null health", null],
]) {
  test(`rejects ${label}`, async () => {
    const f = fixture([api(), body]);
    await assert.rejects(f.run(), /health did not confirm the active version and requested commit/);
    assert.equal(f.calls.length, 2);
  });
}

for (const [label, latest] of [
  ["deployment changed", { ...deployment, id: "replacement-deployment" }],
  [
    "version changed",
    { ...deployment, versions: [{ version_id: "replacement-version", percentage: 100 }] },
  ],
]) {
  test(`rejects a concurrent rollout when ${label}`, async () => {
    await assert.rejects(
      fixture([api(), health, api(latest)]).run(),
      /changed during verification/,
    );
  });
}

for (const index of [0, 1, 2]) {
  for (const [label, response, expected] of [
    ["HTTP failure", new Response(config.apiToken, { status: 403 }), /request failed \(HTTP 403\)/],
    ["redirect", new Error(`redirect: ${config.apiToken}`), /request failed; check connectivity/],
    [
      "network failure",
      new Error(`network: ${config.apiToken}`),
      /request failed; check connectivity/,
    ],
    ["invalid JSON", new Response(config.apiToken), /returned invalid JSON/],
  ]) {
    test(`sanitizes ${label} at request ${index + 1}`, async () => {
      const replies = [api(), health, api()];
      replies[index] = response;
      await assert.rejects(fixture(replies).run(), (error) => {
        assert.match(error.message, expected);
        assert.doesNotMatch(error.message, /synthetic-api-token/);
        return true;
      });
    });
  }
}

test("CLI fails without credentials instead of reporting success", () => {
  const result = spawnSync(
    process.execPath,
    [new URL("./verify-coordinator-deployment.mjs", import.meta.url).pathname],
    { env: {}, encoding: "utf8" },
  );
  assert.ifError(result.error);
  assert.equal(result.status, 1);
  assert.equal(result.stdout, "");
  assert.match(result.stderr, /::error::Set CLOUDFLARE_ACCOUNT_ID and CLOUDFLARE_API_TOKEN/);
});

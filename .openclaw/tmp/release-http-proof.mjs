import assert from "node:assert/strict";
import { execFile, spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import { once } from "node:events";
import { resolve } from "node:path";
import { promisify } from "node:util";
import { Miniflare } from "../../worker/node_modules/miniflare/dist/src/index.js";
import pg from "../../worker/node_modules/pg/lib/index.js";

const root = resolve(import.meta.dirname, "../..");
const admin = randomBytes(24).toString("hex");
const shared = randomBytes(24).toString("hex");
const bindings = {
  CRABBOX_ADMIN_TOKEN: admin,
  CRABBOX_SHARED_TOKEN: shared,
  CRABBOX_SHARED_OWNER: "alice@example.com",
  CRABBOX_DEFAULT_ORG: "example-org",
  CRABBOX_AWS_ORPHAN_SWEEP_ENABLED: "0",
  CRABBOX_AZURE_ORPHAN_SWEEP_ENABLED: "0",
};
const baseEnv = Object.fromEntries(["PATH", "HOME", "TMPDIR", "TMP", "TEMP"].map(k => [k, process.env[k]]));
const adminPath = "/v1/admin/leases?state=released";
const id = "cbx_abcd12340001";
const releasePath = "/v1/leases/" + id;
const brokerURL = "postgresql://crabbox_test:crabbox-test-only@127.0.0.1:55432/crabbox_attribution_smoke";
const maintURL = "postgresql://crabbox_test:crabbox-test-only@127.0.0.1:55432/postgres";
const pool = new pg.Pool({connectionString: maintURL});
let local;
async function startNode() {
  const port = 58341;
  const child = spawn(process.execPath, [root + "/worker/dist-node/server.mjs"], {
    env: {...baseEnv, ...bindings, DATABASE_URL: brokerURL, PORT: String(port)},
    stdio: ["ignore", "pipe", "pipe"],
  });
  local = { close: async () => {
    if (child.exitCode === null) {
      const exit = once(child, "exit");
      child.kill("SIGTERM");
      await exit;
    }
  }};
  child.stderr.pipe(process.stderr);
  await new Promise((res, reject) => {
    const timeout = setTimeout(() => reject(Error("Node broker readiness timeout")), 15_000);
    child.stdout.on("data", (chunk) => {
      if (String(chunk).includes("coordinator listening")) { clearTimeout(timeout); res(); }
    });
    child.once("exit", code => { clearTimeout(timeout); reject(Error("Node broker exited " + code)); });
  });
  return "http://127.0.0.1:" + port;
}
async function startWorker() {
  const mf = new Miniflare({
    host: "127.0.0.1", modules: true, scriptPath: root + "/worker/dist/index.js",
    compatibilityDate: "2026-04-30", compatibilityFlags: ["nodejs_compat"],
    durableObjects: {
      FLEET: {className: "FleetDurableObject", useSQLite: true},
      SERVE_RELAY: {className: "ServeRelayDurableObject", useSQLite: true},
    },
    durableObjectsPersist: root + "/.openclaw/tmp/release-smoke-state",
    bindings,
  });
  local = {close: () => mf.dispose()};
  return (await mf.ready).origin;
}
async function run(name, start) {
  let origin = await start();
  const req = async (method, path, token, body) => {
    const response = await fetch(origin + path, {method, signal: AbortSignal.timeout(5000),
      headers: {authorization: "Bearer " + token, "x-crabbox-owner": "forged@example.com",
        "x-crabbox-admin": "true", "x-crabbox-release-request-id": "spoofed", "x-request-id": "spoofed",
        ...(body ? {"content-type": "application/json"} : {})},
      ...(body ? {body: JSON.stringify(body)} : {}),
    });
    return {status: response.status, headers: response.headers, data: await response.json()};
  };
  const register = () => req("PUT", releasePath + "/registration", shared,
    {provider: "local", target: "linux", host: "192.0.2.1", ttlSeconds: 3600});
  const list = async () => {
    const response = await req("GET", adminPath, admin);
    assert.equal(response.status, 200, JSON.stringify(response.data));
    return response.data.leases.find(lease => lease.id === id);
  };
  const reg = await register();
  assert.equal(reg.status, 201, JSON.stringify(reg.data));
  assert.equal((await req("GET", adminPath, shared)).status, 403);
  const release = await req("POST", releasePath + "/release", shared, {});
  assert.equal(release.status, 200, JSON.stringify(release.data));
  assert.equal(release.data.lease.state, "released");
  assert.equal(release.data.lease.releaseAttribution, undefined);
  const audit = (await list()).releaseAttribution;
  assert.equal(audit.reason, "release");
  assert.deepEqual(audit.actor, {auth: "shared-token"});
  assert.match(audit.requestID, /^[0-9a-f-]{36}$/);
  assert.equal(audit.requestID, release.headers.get("x-crabbox-release-request-id"));
  assert.ok(Number.isFinite(Date.parse(audit.at)));
  const retry = await req("POST", "/v1/admin/leases/" + id + "/release", admin, {});
  assert.equal(retry.status, 200, JSON.stringify(retry.data));
  assert.deepEqual((await list()).releaseAttribution, audit);
  assert.equal((await req("GET", releasePath, shared)).data.lease.releaseAttribution, undefined);
  assert.equal((await req("GET", "/v1/leases?state=released", admin)).data.leases[0].releaseAttribution, undefined);
  await local.close(); local = undefined;
  origin = await start();
  assert.deepEqual((await list()).releaseAttribution, audit);
  const cli = await promisify(execFile)(root + "/bin/crabbox", ["admin", "leases", "--state", "released", "--json"], {
    env: {...baseEnv, HOME: import.meta.dirname, XDG_CONFIG_HOME: import.meta.dirname, XDG_STATE_HOME: import.meta.dirname,
      CRABBOX_COORDINATOR: origin, CRABBOX_COORDINATOR_ADMIN_TOKEN: admin},
  });
  assert.deepEqual(JSON.parse(cli.stdout).find(lease => lease.id === id).releaseAttribution, audit);
  const again = await register();
  assert.equal(again.status, 200, JSON.stringify(again.data));
  const newRelease = await req("POST", "/v1/admin/leases/" + id + "/release", admin, {});
  assert.equal(newRelease.status, 200, JSON.stringify(newRelease.data));
  const newAudit = (await list()).releaseAttribution;
  assert.equal(newAudit.reason, "admin-release");
  assert.deepEqual(newAudit.actor, {auth: "admin-token"});
  assert.notEqual(newAudit.requestID, audit.requestID);
  assert.equal(newAudit.requestID, newRelease.headers.get("x-crabbox-release-request-id"));
  await local.close(); local = undefined;
  console.log(name + ": HTTP authorization, broker correlation, retry, restart, CLI JSON, and new incarnation passed");
}
try {
  const target = process.argv[2];
  if (target !== "worker") await pool.query("CREATE DATABASE crabbox_attribution_smoke");
  if (target !== "worker") await run("Node/PostgreSQL", startNode);
  if (target !== "node") await run("Cloudflare Worker/workerd SQLite", startWorker);
} finally {
  await local?.close();
  await pool.end();
}

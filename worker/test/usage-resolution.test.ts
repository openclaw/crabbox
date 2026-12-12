import { describe, expect, it } from "vitest";

import { FleetCoordinator } from "../src/fleet";
import { putLeaseRecord } from "../src/lease-record-store";
import type { Env, LeaseRecord } from "../src/types";
import {
  addLeaseToCostLimitUsage,
  costLimits,
  type CostLimitUsage,
  createCostLimitUsage,
  enforceCostLimitUsage,
  usageSummary,
} from "../src/usage";
import { ProvisioningTestRuntime, ProvisioningTestStorage } from "./provisioning-fixtures";

const now = new Date("2026-12-04T12:00:00Z");
const id = "cbx_000000000001";
const fallback = { reason: "timeout" as const, message: "provider pricing request timed out" };
function lease(overrides: Partial<LeaseRecord> = {}): LeaseRecord {
  return {
    id,
    provider: "aws",
    cloudID: "i-example",
    region: "eu-west-1",
    owner: "alice@example.com",
    org: "example-org",
    profile: "test",
    class: "standard",
    serverType: "c7a.4xlarge",
    serverID: 0,
    serverName: id,
    providerKey: id,
    host: "203.0.113.10",
    sshUser: "crabbox",
    sshPort: "22",
    workRoot: "/work",
    keep: false,
    ttlSeconds: 7200,
    estimatedHourlyUSD: 4,
    maxEstimatedUSD: 8,
    state: "released",
    createdAt: "2026-12-01T00:00:00Z",
    updatedAt: "2026-12-01T01:00:00Z",
    expiresAt: "2026-12-01T02:00:00Z",
    pricingFallback: fallback,
    ...overrides,
  };
}
function admission(records: LeaseRecord[], env: Partial<Env> = { CRABBOX_MAX_MONTHLY_USD: "10" }) {
  const candidate = lease({
    id: "cbx_000000000002",
    state: "active",
    pricingFallback: undefined,
    maxEstimatedUSD: 1,
  });
  const usage = createCostLimitUsage(candidate, now);
  records.forEach((record) => addLeaseToCostLimitUsage(usage, record, now));
  return { usage, error: enforceCostLimitUsage(usage, candidate, costLimits(env as Env)) };
}
async function fixture(record = lease()) {
  const storage = new ProvisioningTestStorage();
  await putLeaseRecord(storage, record);
  const fleet = new FleetCoordinator(new ProvisioningTestRuntime(storage), {} as Env);
  const resolve = (body: unknown, admin = true, actor = "admin@example.com") =>
    fleet.fetch(
      new Request(`https://example.test/v1/admin/leases/${id}/usage-resolution`, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "x-crabbox-owner": actor,
          ...(admin ? { "x-crabbox-admin": "true" } : {}),
        },
        body: JSON.stringify(body),
      }),
    );
  const read = () => storage.get<LeaseRecord>(`lease:${id}`) as Promise<LeaseRecord>;
  return { storage, fleet, resolve, read };
}

describe("usage accounting resolution", () => {
  it.each(["verified-cost", "accept-estimate"] as const)(
    "ignores a stored live %s resolution when a later extension grows the reservation",
    async (kind) => {
      const f = await fixture(
        lease({
          state: "active",
          accountingResolutions: [
            {
              kind,
              amountUSD: 0,
              reason: "Prior review",
              actor: "admin@example.com",
              timestamp: now.toISOString(),
            },
          ],
        }),
      );
      const extended = { ...(await f.read()), maxEstimatedUSD: 16 };
      const result = admission([extended]);
      expect(result.usage.committedUSD).toBe(16);
      expect(result.error).toContain("monthly budget cannot be verified");
      expect(result.error).toContain("running leases must end before resolving");
      expect(
        usageSummary([extended], { scope: "all", month: "2026-12" }, now).pricingFallbacks,
      ).toHaveLength(1);
    },
  );

  const liveStates: Partial<LeaseRecord>[] = [
    { state: "active" },
    { state: "provisioning" },
    {
      pricingFallback: { ...fallback, maxHourlyUSD: 4 },
      releaseDeletesServer: true,
      cleanupStartedAt: now.toISOString(),
    },
    { releaseDeletesServer: false },
    { state: "failed", provisioningResourceMayExist: true },
    {
      releaseDeletesServer: false,
      lifetimePolicy: {
        mode: "enforce",
        workload: "batch",
        deadlineAt: "2026-12-05T00:00:00Z",
        retainSeconds: 3600,
        compute: { state: "running", accumulatedMs: 0, runningSince: "2026-12-01T00:00:00Z" },
      },
    },
  ];
  for (const source of ["canonical", "provider-access"]) {
    it.each(liveStates)(
      `refuses resolution while the ${source} record owns compute: %j`,
      async (overrides) => {
        const f = await fixture(source === "canonical" ? lease(overrides) : lease());
        if (source === "provider-access")
          await f.storage.put(`provider-access:${id}`, lease(overrides));
        const response = await f.resolve({
          kind: "verified-cost",
          amountUSD: 0,
          reason: "No charge yet",
        });
        expect(response.status).toBe(409);
        expect(await response.json()).toEqual({
          error: "lease_still_live",
          message:
            "the lease is still running; stop it or wait for it to end, then resolve its final cost",
        });
        expect((await f.read()).accountingResolutions).toBeUndefined();
      },
    );
  }

  it("accepts the final committed estimate after both lease records end", async () => {
    const f = await fixture(lease({ state: "active", maxEstimatedUSD: 16 }));
    await f.storage.put(`provider-access:${id}`, lease({ state: "active" }));
    expect((await f.resolve({ kind: "accept-estimate", reason: "Review" })).status).toBe(409);
    const ended = {
      ...(await f.read()),
      state: "released" as const,
      endedAt: "2026-12-01T03:00:00Z",
    };
    await putLeaseRecord(f.storage, ended);
    expect((await f.resolve({ kind: "accept-estimate", reason: "Review" })).status).toBe(409);
    // A stale terminal access row must not replace the canonical final runtime.
    await f.storage.put(`provider-access:${id}`, lease());
    expect(
      (await f.resolve({ kind: "accept-estimate", reason: "Final runtime reviewed" })).status,
    ).toBe(200);
    expect((await f.read()).accountingResolutions?.[0]?.amountUSD).toBe(12);
    expect(admission([await f.read()]).usage.committedUSD).toBe(12);
  });

  it("records a verified cost, unblocks admission, and counts that cost in every scope", async () => {
    const f = await fixture();
    expect(admission([await f.read()]).error).toContain("monthly budget cannot be verified");
    const response = await f.resolve({
      kind: "verified-cost",
      amountUSD: 2.25,
      reason: "Invoice line verified",
    });
    expect(response.status).toBe(200);
    const record = await f.read();
    expect(record.accountingResolutions).toEqual([
      {
        kind: "verified-cost",
        amountUSD: 2.25,
        reason: "Invoice line verified",
        actor: "admin@example.com",
        timestamp: expect.any(String),
      },
    ]);
    expect(record.pricingFallback).toEqual(fallback);
    expect(record.updatedAt).toBe("2026-12-01T01:00:00Z");
    expect(admission([record])).toMatchObject({
      error: "",
      usage: { committedUSD: 2.25, ownerCommittedUSD: 2.25, orgCommittedUSD: 2.25 },
    });
    const summary = usageSummary([record], { scope: "all", month: "2026-12" }, now);
    expect(summary).toMatchObject({ estimatedUSD: 4, reservedUSD: 8, committedUSD: 2.25 });
    expect(summary.pricingFallbacks).toBeUndefined();
    for (const group of [summary.byOwner, summary.byOrg, summary.byProvider, summary.byServerType])
      expect(group[0]?.committedUSD).toBe(2.25);
    expect(admission([record], { CRABBOX_MAX_MONTHLY_USD: "3" }).error).toContain(
      "monthly budget exceeded",
    );
  });

  it("accepts the recorded committed estimate and preserves superseded audit records", async () => {
    const f = await fixture();
    expect(
      (await f.resolve({ kind: "accept-estimate", reason: "Accept recorded runtime estimate" }))
        .status,
    ).toBe(200);
    expect(admission([await f.read()]).usage.committedUSD).toBe(4);
    expect(
      (
        await f.resolve(
          {
            kind: "verified-cost",
            amountUSD: 12,
            reason: "Final invoice",
            actor: "spoofed",
            timestamp: "spoofed",
          },
          true,
          "second@example.com",
        )
      ).status,
    ).toBe(200);
    const record = await f.read();
    expect(record.accountingResolutions).toHaveLength(2);
    expect(record.accountingResolutions?.[0]).toMatchObject({
      kind: "accept-estimate",
      amountUSD: 4,
      actor: "admin@example.com",
    });
    expect(record.accountingResolutions?.[1]).toMatchObject({
      kind: "verified-cost",
      amountUSD: 12,
      actor: "second@example.com",
    });
    expect(admission([record]).error).toContain("monthly budget exceeded");
    const readback = await f.fleet.fetch(
      new Request(`https://example.test/v1/admin/leases/${id}/usage-resolution`, {
        headers: { "x-crabbox-admin": "true" },
      }),
    );
    expect(await readback.json()).toMatchObject({
      leaseID: id,
      resolutions: record.accountingResolutions,
    });
  });

  it("blocks a completed uncapped fallback only when its committed cost rounds above zero", () => {
    const completed = (endedAt: string) =>
      lease({
        provider: "hetzner",
        serverType: "cx53",
        cloudID: "123",
        estimatedHourlyUSD: 0.08,
        endedAt,
        cleanupCompletedAt: endedAt,
      });
    expect(admission([completed("2026-12-01T00:02:00Z")]).error).toBe("");
    expect(admission([completed("2026-12-01T00:04:00Z")]).error).toContain("cannot be verified");
  });

  it("keeps old unresolved records fail-closed with bounded, scope-specific recovery commands", () => {
    const records = Array.from({ length: 12 }, (_, index) =>
      lease({ id: `cbx_${index.toString(16).padStart(12, "0")}` }),
    );
    const result = admission(records);
    expect(result.error).toContain(
      'crabbox usage resolve cbx_000000000000 --cost <usd> --reason "<reason>"',
    );
    expect(result.error).toContain('--accept-estimate --reason "<reason>"');
    expect(result.error).toContain("and 7 more");
    expect(result.error).not.toContain("cbx_000000000005");
    expect(
      admission([lease({ owner: "other@example.com", org: "other-org" })], {
        CRABBOX_MAX_MONTHLY_USD_PER_OWNER: "10",
        CRABBOX_MAX_MONTHLY_USD_PER_ORG: "10",
      }).error,
    ).toBe("");
    expect(admission([lease({ pricingFallback: undefined })]).error).toBe("");
  });

  it("refuses non-admin writes and readback without changing old records", async () => {
    const f = await fixture();
    expect(
      (await f.resolve({ kind: "verified-cost", amountUSD: 0, reason: "No charge" }, false)).status,
    ).toBe(403);
    const readback = await f.fleet.fetch(
      new Request(`https://example.test/v1/admin/leases/${id}/usage-resolution`),
    );
    expect(readback.status).toBe(403);
    expect((await f.read()).accountingResolutions).toBeUndefined();
    expect(admission([await f.read()]).error).toContain("monthly budget cannot be verified");
  });

  it.each([
    {},
    { kind: "verified-cost", amountUSD: -1, reason: "negative" },
    { kind: "verified-cost", amountUSD: "2", reason: "string" },
    { kind: "verified-cost", amountUSD: 1, reason: "  " },
    { kind: "accept-estimate", amountUSD: 1, reason: "mixed" },
    { kind: "unknown", reason: "invalid" },
  ])("rejects invalid resolution %j", async (body) => {
    const f = await fixture();
    expect((await f.resolve(body)).status).toBe(400);
    expect((await f.read()).accountingResolutions).toBeUndefined();
  });

  it("rejects leases without a recorded pricing fallback", async () => {
    const f = await fixture(lease({ pricingFallback: undefined }));
    expect((await f.resolve({ kind: "accept-estimate", reason: "Reviewed" })).status).toBe(409);
  });

  it("ignores canonical resolutions when admission uses a live provider-access reservation", async () => {
    const f = await fixture();
    expect(
      (await f.resolve({ kind: "verified-cost", amountUSD: 0, reason: "No charge" })).status,
    ).toBe(200);
    const access = lease({ state: "active", maxEstimatedUSD: 16 });
    await f.storage.put(`provider-access:${id}`, access);
    const admissionState = f.fleet as unknown as {
      mergedLeaseAdmissionState: (
        candidate: LeaseRecord,
        now: Date,
        access: LeaseRecord[],
      ) => Promise<{ costUsage: CostLimitUsage }>;
    };
    const result = await admissionState.mergedLeaseAdmissionState(lease(), now, [access]);
    expect(result.costUsage.committedUSD).toBe(16);
    expect(result.costUsage.pricingFallbacks?.fleet).toBe(1);
  });

  it("serializes concurrent corrections without losing audit history", async () => {
    const f = await fixture();
    const responses = await Promise.all([
      f.resolve({ kind: "verified-cost", amountUSD: 2, reason: "First review" }),
      f.resolve({ kind: "verified-cost", amountUSD: 3, reason: "Second review" }),
    ]);
    expect(responses.map((response) => response.status)).toEqual([200, 200]);
    expect((await f.read()).accountingResolutions).toHaveLength(2);
  });

  it("allows a verified zero cost", async () => {
    const f = await fixture();
    expect(
      (await f.resolve({ kind: "verified-cost", amountUSD: 0, reason: "Provider waived charge" }))
        .status,
    ).toBe(200);
    expect(admission([await f.read()])).toMatchObject({ error: "", usage: { committedUSD: 0 } });
  });
});

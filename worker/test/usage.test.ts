import { describe, expect, it, vi } from "vitest";

import {
  CloudflareCoordinatorRuntime,
  type CoordinatorStorageView,
} from "../src/coordinator-runtime";
import { withHistoryDiagnostics } from "../src/history-diagnostics";
import { completeLeaseProviderCleanup } from "../src/lease-cleanup";
import {
  InvalidOrgLabelError,
  MISSING_ORG_KEY,
  orgAuthLabelFromKey,
  orgKeyForLabel,
  orgLabelForDisplay,
  orgLabelFromKey,
  orgMatchesForAccounting,
  orgMatchesForFilter,
  requestOrg,
  requestOrgLabel,
  sameOrgIdentityKey,
} from "../src/org-identity";
import type { Env, LeaseRecord } from "../src/types";
import {
  activeLeaseLimitsForOwner,
  addLeaseToCostLimitUsage,
  costLimits,
  createCostLimitUsage,
  enforceCostLimitUsage,
  leaseCost,
  leaseExtensionReservationUSD,
  quotedLeaseCost,
  usageSummary,
  type CostLimits,
} from "../src/usage";
import { ProvisioningTestStorage } from "./provisioning-fixtures";

function enforceCostLimits(
  leases: LeaseRecord[],
  candidate: LeaseRecord,
  limits: CostLimits,
  now: Date,
): string {
  const usage = createCostLimitUsage(candidate, now);
  for (const lease of leases) {
    addLeaseToCostLimitUsage(usage, lease, now);
  }
  return enforceCostLimitUsage(usage, candidate, limits);
}

describe("organization identity", () => {
  it("keeps colliding legacy labels distinct in authorization keys", () => {
    const spaced = orgKeyForLabel("science team");
    const underscored = orgKeyForLabel("science_team");

    expect(spaced).not.toBe(underscored);
    expect(spaced).toMatch(/^~1\./);
    expect(orgLabelFromKey(spaced)).toBe("science team");
    expect(orgLabelFromKey(underscored)).toBe("science_team");
    expect(sameOrgIdentityKey(spaced, underscored)).toBe(false);
  });

  it("rejects malformed labels and non-canonical keys", () => {
    expect(() => orgKeyForLabel(" science team")).toThrow(InvalidOrgLabelError);
    expect(() => orgKeyForLabel("science team ")).toThrow(InvalidOrgLabelError);
    expect(() => orgKeyForLabel("science	t eam")).toThrow(InvalidOrgLabelError);
    expect(() => orgKeyForLabel("science\n")).toThrow(InvalidOrgLabelError);
    expect(() => orgKeyForLabel("science\r\n")).toThrow(InvalidOrgLabelError);
    expect(() => orgKeyForLabel("sciencé")).toThrow(InvalidOrgLabelError);
    expect(() => orgKeyForLabel("a".repeat(64))).toThrow(InvalidOrgLabelError);

    const key = orgKeyForLabel("science team");
    expect(orgLabelFromKey(`${key}=`)).toBeUndefined();
    expect(orgLabelFromKey("~1.!!")).toBeUndefined();
    expect(orgLabelFromKey("science_team")).toBeUndefined();
    expect(orgLabelForDisplay("~1.!!")).toBe("unknown");
    expect(orgLabelForDisplay("~2.future-key")).toBe("unknown");
  });

  it("keeps a missing identity distinct from the literal unknown label", () => {
    const request = new Request("https://coordinator.example/v1/leases");

    expect(requestOrg(request, {})).toBe(MISSING_ORG_KEY);
    expect(requestOrgLabel(request, {})).toBe("unknown");
    expect(requestOrg(request, { CRABBOX_DEFAULT_ORG: "unknown" })).not.toBe(MISSING_ORG_KEY);
    expect(orgAuthLabelFromKey(MISSING_ORG_KEY)).toBe("");
    expect(orgLabelForDisplay(MISSING_ORG_KEY)).toBe("unknown");
  });

  it("never authorizes legacy identities but conservatively accounts for them", () => {
    const spaced = orgKeyForLabel("science team");
    const underscored = orgKeyForLabel("science_team");
    const unrelated = orgKeyForLabel("unrelated");

    expect(sameOrgIdentityKey("science_team", "science_team")).toBe(false);
    expect(orgMatchesForFilter("science_team", "science_team")).toBe(true);
    expect(orgMatchesForFilter("science_team", underscored)).toBe(false);
    expect(orgMatchesForAccounting("science_team", spaced)).toBe(true);
    expect(orgMatchesForAccounting("science_team", underscored)).toBe(true);
    expect(orgMatchesForAccounting("science_team", unrelated)).toBe(false);
    expect(orgMatchesForAccounting("unknown", MISSING_ORG_KEY)).toBe(true);
    expect(orgMatchesForAccounting("unknown", orgKeyForLabel("unknown"))).toBe(true);
    expect(orgMatchesForAccounting("unknown", unrelated)).toBe(false);
    expect(orgMatchesForAccounting("unknown", "unrelated")).toBe(false);
  });
});

describe("azure cost overrides", () => {
  it("honors CRABBOX_COST_RATES_JSON for Azure SKUs", () => {
    const cost = leaseCost(
      {
        CRABBOX_COST_RATES_JSON: JSON.stringify({ "azure:Standard_D16as_v5": 0.77 }),
      },
      "azure",
      "Standard_D16as_v5",
      3600,
      undefined,
    );
    expect(cost.hourlyUSD).toBe(0.77);
  });
});

describe("usage accounting", () => {
  const serveLease = (machineID: string, cpus: number, overrides: Partial<LeaseRecord> = {}) =>
    testLease({
      provider: "serve",
      cloudID: `${machineID}/cbx_000000000001`,
      estimatedHourlyUSD: 0,
      maxEstimatedUSD: 0,
      serve: { machineID, cpus, memoryMB: 2048, sshPublicKey: "synthetic", image: "test" },
      ...overrides,
    });

  it("aggregates serve machines by stable ID and assigned CPUs across active and released leases", () => {
    const summary = usageSummary(
      [
        serveLease("machine-a", 2),
        serveLease("machine-a", 8, { state: "released", endedAt: "2026-05-01T00:30:00Z" }),
        serveLease("machine-b", 4, { state: "released", endedAt: "2026-05-01T01:00:00Z" }),
        testLease({}),
      ],
      { scope: "all", month: "2026-05" },
      new Date("2026-05-01T02:00:00Z"),
    );
    expect(summary.leases).toBe(4);
    expect(summary.byMachine).toEqual([
      {
        key: "machine-a",
        leases: 2,
        activeLeases: 1,
        runtimeSeconds: 9000,
        cpuSeconds: 28800,
        estimatedUSD: 0,
        reservedUSD: 0,
        committedUSD: 0,
      },
      {
        key: "machine-b",
        leases: 1,
        activeLeases: 0,
        runtimeSeconds: 3600,
        cpuSeconds: 14400,
        estimatedUSD: 0,
        reservedUSD: 0,
        committedUSD: 0,
      },
    ]);
  });

  it.each([
    [{ scope: "user" as const, owner: "owner@example.com", org: orgKeyForLabel("example.com") }, 1],
    [{ scope: "user" as const, owner: "owner@example.com" }, 2],
    [{ scope: "org" as const, org: orgKeyForLabel("example.com") }, 2],
    [{ scope: "all" as const }, 3],
  ])("keeps machine usage inside the existing scope and creation month (%j)", (filter, count) => {
    const summary = usageSummary(
      [
        serveLease("machine-a", 2),
        serveLease("machine-b", 2, { owner: "other@example.com" }),
        serveLease("machine-c", 2, { org: orgKeyForLabel("other") }),
        serveLease("previous-month", 2, { createdAt: "2026-04-30T23:59:59Z" }),
        serveLease("next-month", 2, { createdAt: "2026-06-01T00:00:00Z" }),
      ],
      { ...filter, month: "2026-05" },
      new Date("2026-06-01T00:00:00Z"),
    );
    expect(summary.byMachine).toHaveLength(count);
    expect(summary.byMachine.map((group) => group.key)).not.toContain("previous-month");
    expect(summary.byMachine.map((group) => group.key)).not.toContain("next-month");
  });

  it("falls back to cloudID prefixes or unknown without inventing assigned CPUs", () => {
    const summary = usageSummary(
      [
        serveLease("fallback", 2, { serve: undefined }),
        serveLease("missing", 2, { serve: undefined, cloudID: "" }),
        serveLease("malformed", 2, { serve: undefined, cloudID: "no-prefix" }),
      ],
      { scope: "all", month: "2026-05" },
      new Date("2026-05-01T01:00:00Z"),
    );
    expect(summary.byMachine).toMatchObject([
      { key: "fallback", leases: 1, runtimeSeconds: 3600, cpuSeconds: 0 },
      { key: "unknown", leases: 2, runtimeSeconds: 7200, cpuSeconds: 0 },
    ]);
  });

  it("reserves retained running compute and settles its confirmed stop/resume intervals", () => {
    const now = new Date("2026-05-20T00:00:00Z");
    const running = testLease({
      state: "released",
      releaseDeletesServer: false,
      endedAt: "2026-05-01T00:10:00Z",
      lifetimePolicy: {
        mode: "enforce",
        workload: "batch",
        deadlineAt: "2026-05-21T00:00:00Z",
        retainSeconds: 3600,
        compute: { state: "running", accumulatedMs: 600_000, runningSince: "2026-05-19T23:50:00Z" },
      },
    });
    expect(usageSummary([running], { scope: "all", month: "2026-05" }, now)).toMatchObject({
      activeLeases: 1,
      estimatedUSD: 3,
      reservedUSD: 13.5,
    });
    const stopped = testLease({
      ...running,
      lifetimePolicy: {
        ...running.lifetimePolicy!,
        stoppedAt: "2026-05-20T00:00:00Z",
        compute: { state: "stopped", accumulatedMs: 1_200_000 },
      },
    });
    expect(usageSummary([stopped], { scope: "all", month: "2026-05" }, now)).toMatchObject({
      activeLeases: 0,
      runtimeSeconds: 1200,
      estimatedUSD: 3,
      reservedUSD: 13.5,
      committedUSD: 3,
    });
  });

  it.each(["released", "failed", "expired"] as const)(
    "settles %s leases at elapsed cost capped by their admission reservation",
    (state) => {
      const now = new Date("2026-05-20T00:00:00Z");
      const leases = [
        testLease({ state, endedAt: "2026-05-01T00:30:00Z", maxEstimatedUSD: 13.5 }),
        testLease({ state, endedAt: "2026-05-01T02:00:00Z", maxEstimatedUSD: 13.5 }),
        testLease({ state, endedAt: "2026-05-01T02:00:00Z", maxEstimatedUSD: 0 }),
      ];
      const summary = usageSummary(leases, { scope: "all", month: "2026-05" }, now);
      expect(summary).toMatchObject({
        activeLeases: 0,
        estimatedUSD: 40.5,
        reservedUSD: 27,
        committedUSD: 18,
      });
      const budget = createCostLimitUsage(leases[0]!, now);
      for (const lease of leases) addLeaseToCostLimitUsage(budget, lease, now);
      expect(budget).toMatchObject({
        committedUSD: 18,
        ownerCommittedUSD: 18,
        orgCommittedUSD: 18,
      });
    },
  );

  it("stops failed runtime at its persisted observation and charges nothing when never allocated", () => {
    const now = new Date("2026-05-20T00:00:00Z");
    const observed = testLease({
      state: "failed",
      endedAt: "2026-05-01T00:10:00Z",
      updatedAt: "2026-05-01T00:10:00Z",
    });
    const legacy = testLease({ ...observed, endedAt: undefined });
    const neverRan = testLease({ ...observed, cloudID: "", provisioningResourceMayExist: false });
    expect(
      usageSummary([observed, legacy, neverRan], { scope: "all", month: "2026-05" }, now),
    ).toMatchObject({ runtimeSeconds: 1200, estimatedUSD: 3, reservedUSD: 40.5, committedUSD: 3 });
  });

  it.each([
    ["fleet", { maxMonthlyUSD: 10 }],
    ["owner", { maxMonthlyUSDPerOwner: 10 }],
    ["org", { maxMonthlyUSDPerOrg: 10 }],
  ])(
    "admits exactly at the %s cap and refuses the next candidate reservation",
    (_scope, limits) => {
      const now = new Date("2026-05-01T02:00:00Z");
      const settled = testLease({ state: "released", endedAt: "2026-05-01T00:20:00Z" });
      const live = testLease({ maxEstimatedUSD: 5 });
      const candidate = testLease({ maxEstimatedUSD: 2 });
      const caps = { ...costLimits({} as never), ...limits };
      expect(enforceCostLimits([settled, live], candidate, caps, now)).toBe("");
      expect(
        enforceCostLimits([settled, live], { ...candidate, maxEstimatedUSD: 2.01 }, caps, now),
      ).toContain("monthly budget");
    },
  );

  it("estimates cost and aggregates by owner and org", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const org = orgKeyForLabel("openclaw");
    const lease = testLease({
      owner: "peter@example.com",
      org,
      createdAt: "2026-05-01T01:00:00Z",
      endedAt: "2026-05-01T02:00:00Z",
      state: "released",
      estimatedHourlyUSD: 2,
      maxEstimatedUSD: 3,
    });
    const usage = usageSummary([lease], { scope: "org", org, month: "2026-05" }, now);
    expect(usage.leases).toBe(1);
    expect(usage.runtimeSeconds).toBe(3600);
    expect(usage.estimatedUSD).toBe(2);
    expect(usage.reservedUSD).toBe(3);
    expect(usage.committedUSD).toBe(2);
    expect(usage.byOwner[0]?.key).toBe("peter@example.com");
    expect(usage.byOrg[0]?.key).toBe("openclaw");
  });

  it.each(["active", "provisioning"] as const)("keeps the full %s reservation", (state) => {
    const now = new Date("2026-05-01T00:30:00Z");
    const lease = testLease({ state, cloudID: state === "provisioning" ? "" : "i-live" });
    expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now)).toMatchObject({
      estimatedUSD: 4.5,
      reservedUSD: 13.5,
      committedUSD: 13.5,
    });
  });

  it.each(["released", "expired", "failed"] as const)(
    "settles a provisioned %s lease on read",
    (state) => {
      const lease = testLease({ state, endedAt: "2026-05-01T00:30:00Z", host: "" });
      const before = structuredClone(lease);
      for (const now of [new Date("2026-05-01T02:00:00Z"), new Date("2026-05-30T02:00:00Z")]) {
        const usage = usageSummary([lease], { scope: "all", month: "2026-05" }, now);
        expect(usage).toMatchObject({ activeLeases: 0, reservedUSD: 13.5, committedUSD: 4.5 });
        for (const groups of [usage.byOwner, usage.byOrg, usage.byProvider, usage.byServerType]) {
          expect(groups[0]).toMatchObject({ reservedUSD: 13.5, committedUSD: 4.5 });
        }
      }
      expect(lease).toEqual(before);
    },
  );

  it.each(["released", "expired", "failed"] as const)(
    "settles an unprovisioned %s lease to zero",
    (state) => {
      const lease = testLease({
        state,
        cloudID: "",
        serverID: 0,
        host: "",
        endedAt: "2026-05-01T00:30:00Z",
      });
      const now = new Date("2026-05-01T02:00:00Z");
      const usage = usageSummary([lease], { scope: "all", month: "2026-05" }, now);
      expect(usage).toMatchObject({ reservedUSD: 13.5, committedUSD: 0 });
      const candidate = testLease({ maxEstimatedUSD: 1 });
      expect(
        enforceCostLimits(
          [lease],
          candidate,
          { ...costLimits({} as never), maxMonthlyUSD: 1 },
          now,
        ),
      ).toBe("");
    },
  );

  it.each([0, 1, 13.5])("caps settlement at the recorded $%s reservation", (maxEstimatedUSD) => {
    const lease = testLease({
      state: "released",
      endedAt: "2026-05-02T00:00:00Z",
      maxEstimatedUSD,
    });
    expect(
      usageSummary([lease], { scope: "all", month: "2026-05" }, new Date("2026-05-03T00:00:00Z"))
        .committedUSD,
    ).toBe(maxEstimatedUSD);
  });

  it("uses retained compute intervals and reserves until compute stops", () => {
    const now = new Date("2026-05-02T00:00:00Z");
    const lease = testLease({
      state: "released",
      releaseDeletesServer: false,
      endedAt: "2026-05-01T00:10:00Z",
      lifetimePolicy: {
        mode: "enforce",
        workload: "batch",
        status: "stopping",
        retainSeconds: 3600,
        deadlineAt: "2026-05-02T00:00:00Z",
        compute: { state: "running", accumulatedMs: 900000, runningSince: "2026-05-01T23:45:00Z" },
      },
    });
    expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now).committedUSD).toBe(13.5);
    lease.lifetimePolicy!.compute = { state: "stopped", accumulatedMs: 1800000 };
    lease.lifetimePolicy!.stoppedAt = "2026-05-02T00:00:00Z";
    expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now).committedUSD).toBe(4.5);
  });

  it.each(["released", "expired", "failed"] as const)(
    "keeps retained %s resources reserved without lifetime enrollment",
    (state) => {
      const lease = testLease({
        state,
        releaseDeletesServer: false,
        endedAt: "2026-05-01T00:30:00Z",
      });
      const now = new Date("2026-06-01T00:00:00Z");
      expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now).committedUSD).toBe(
        13.5,
      );
      const candidate = testLease({ createdAt: now.toISOString(), maxEstimatedUSD: 1 });
      expect(
        enforceCostLimits(
          [lease],
          candidate,
          { ...costLimits({} as never), maxMonthlyUSD: 14 },
          now,
        ),
      ).toContain("monthly budget exceeded");
      lease.cleanupCompletedAt = "2026-05-01T00:35:00Z";
      expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now).committedUSD).toBe(4.5);
      expect(
        enforceCostLimits(
          [lease],
          candidate,
          { ...costLimits({} as never), maxMonthlyUSD: 14 },
          now,
        ),
      ).toBe("");
    },
  );

  it.each(["", "i-cleanup"])(
    "reserves unresolved failed provisioning with resource %s until cleanup",
    (cloudID) => {
      const now = new Date("2026-05-01T02:00:00Z");
      const lease = testLease({
        state: "failed",
        cloudID,
        serverID: 0,
        endedAt: "2026-05-01T00:30:00Z",
        provisioningResourceMayExist: true,
      });
      expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now).committedUSD).toBe(
        13.5,
      );
      const candidate = testLease({ maxEstimatedUSD: 1 });
      expect(
        enforceCostLimits(
          [lease],
          candidate,
          { ...costLimits({} as never), maxMonthlyUSD: 14 },
          now,
        ),
      ).toContain("monthly budget exceeded");
      lease.cleanupCompletedAt = "2026-05-01T00:30:00Z";
      lease.provisioningResourceMayExist = false;
      expect(usageSummary([lease], { scope: "all", month: "2026-05" }, now).committedUSD).toBe(
        cloudID ? 4.5 : 0,
      );
      expect(
        enforceCostLimits(
          [lease],
          candidate,
          { ...costLimits({} as never), maxMonthlyUSD: 14 },
          now,
        ),
      ).toBe("");
    },
  );

  it("aggregates mixed months and identities consistently for fleet, owner and org budgets", () => {
    const now = new Date("2026-06-02T00:00:00Z");
    const org = orgKeyForLabel("example-org");
    const base = testLease({
      owner: "alice@example.com",
      org,
      createdAt: "2026-06-01T00:00:00Z",
      endedAt: "2026-06-01T01:00:00Z",
      state: "released",
      estimatedHourlyUSD: 1,
      maxEstimatedUSD: 10,
    });
    const leases = [
      base,
      {
        ...base,
        id: "live-prior",
        state: "active" as const,
        createdAt: "2026-05-31T23:00:00Z",
        maxEstimatedUSD: 4,
      },
      {
        ...base,
        id: "finished-prior",
        createdAt: "2026-05-31T20:00:00Z",
        endedAt: "2026-05-31T21:00:00Z",
      },
      { ...base, id: "other-owner", owner: "bob@example.com", estimatedHourlyUSD: 2 },
      { ...base, id: "other-org", org: orgKeyForLabel("another-org"), estimatedHourlyUSD: 3 },
      { ...base, id: "unprovisioned", cloudID: "", serverID: 0 },
      { ...base, id: "registered", lifecycle: "registered" as const },
    ];
    const totals = createCostLimitUsage(base, now);
    leases.forEach((lease) => addLeaseToCostLimitUsage(totals, lease, now));
    expect(totals).toMatchObject({
      activeLeases: 1,
      committedUSD: 10,
      ownerCommittedUSD: 8,
      orgCommittedUSD: 7,
    });
    expect(usageSummary(leases, { scope: "all", month: "2026-06" }, now).committedUSD).toBe(6);
    expect(
      usageSummary(leases, { scope: "user", owner: base.owner, month: "2026-06" }, now)
        .committedUSD,
    ).toBe(4);
    expect(usageSummary(leases, { scope: "org", org, month: "2026-06" }, now).committedUSD).toBe(3);
    for (const [field, amount, message] of [
      ["maxMonthlyUSD", 10, "monthly budget exceeded"],
      ["maxMonthlyUSDPerOwner", 8, "monthly budget for owner exceeded"],
      ["maxMonthlyUSDPerOrg", 7, "monthly budget for org exceeded"],
    ] as const) {
      const candidate = { ...base, id: "candidate", maxEstimatedUSD: 1 };
      expect(
        enforceCostLimits(leases, candidate, { ...costLimits({} as never), [field]: amount }, now),
      ).toContain(message);
      expect(
        enforceCostLimits(
          leases,
          candidate,
          { ...costLimits({} as never), [field]: amount + 1 },
          now,
        ),
      ).toBe("");
    }
  });

  it("keeps user-visible usage inside the requested owner and org", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const org = orgKeyForLabel("org-a");
    const matching = testLease({ owner: "alice@example.com", org });
    const otherOrg = testLease({
      id: "cbx_other_org",
      owner: "alice@example.com",
      org: orgKeyForLabel("org-b"),
    });

    const usage = usageSummary(
      [matching, otherOrg],
      { scope: "user", owner: "alice@example.com", org, month: "2026-05" },
      now,
    );

    expect(usage.leases).toBe(1);
    expect(usage.byOrg.map((group) => group.key)).toEqual(["org-a"]);
  });

  it("keeps collision-resistant org budgets independent", () => {
    const now = new Date("2026-05-01T00:30:00Z");
    const existing = testLease({
      org: orgKeyForLabel("science team"),
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const candidate = testLease({
      id: "cbx_collision_candidate",
      org: orgKeyForLabel("science_team"),
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const limits = {
      ...costLimits({} as never),
      maxActiveLeasesPerOrg: 1,
    };

    expect(enforceCostLimits([existing], candidate, limits, now)).toBe("");
  });

  it("counts ambiguous legacy org records against every matching current budget", () => {
    const now = new Date("2026-05-01T00:30:00Z");
    const legacy = testLease({
      org: "science_team",
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const candidate = testLease({
      id: "cbx_legacy_candidate",
      org: orgKeyForLabel("science team"),
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const limits = {
      ...costLimits({} as never),
      maxActiveLeasesPerOrg: 1,
    };

    expect(enforceCostLimits([legacy], candidate, limits, now)).toContain(
      "active lease limit for org exceeded: 2/1",
    );
  });

  it.each(["active", "provisioning"] as const)(
    "counts expired %s records against active lease limits until cleanup completes",
    (state) => {
      const now = new Date("2026-05-01T02:00:00Z");
      const existing = testLease({
        state,
        expiresAt: "2026-05-01T01:00:00Z",
      });
      const candidate = testLease({
        id: "cbx_expired_limit_candidate",
        createdAt: now.toISOString(),
        expiresAt: "2026-05-01T03:00:00Z",
      });

      expect(
        enforceCostLimits(
          [existing],
          candidate,
          { ...costLimits({} as never), maxActiveLeases: 1 },
          now,
        ),
      ).toContain("fleet active lease limit exceeded: 2/1");
      expect(
        enforceCostLimits(
          [existing],
          candidate,
          { ...costLimits({} as never), maxActiveLeasesPerOwner: 1 },
          now,
        ),
      ).toContain("active lease limit for owner exceeded: 2/1");
      expect(
        enforceCostLimits(
          [existing],
          candidate,
          { ...costLimits({} as never), maxActiveLeasesPerOrg: 1 },
          now,
        ),
      ).toContain("active lease limit for org exceeded: 2/1");
      expect(usageSummary([existing], { scope: "all", month: "2026-05" }, now).activeLeases).toBe(
        1,
      );
    },
  );

  it("keeps legacy settled costs in matching monthly org budgets", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const legacy = testLease({
      org: "science_team",
      state: "released",
      endedAt: "2026-05-01T01:00:00Z",
      maxEstimatedUSD: 9,
    });
    const candidate = testLease({
      id: "cbx_legacy_monthly_candidate",
      org: orgKeyForLabel("science team"),
      createdAt: "2026-05-01T02:00:00Z",
      maxEstimatedUSD: 2,
    });
    const limits = {
      ...costLimits({} as never),
      maxMonthlyUSDPerOrg: 10,
    };

    expect(enforceCostLimits([legacy], candidate, limits, now)).toContain(
      "monthly budget for org exceeded",
    );
  });

  it("blocks new leases when owner monthly budget would be exceeded", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const existing = testLease({
      owner: "peter@example.com",
      org: "openclaw",
      createdAt: "2026-05-01T01:00:00Z",
      maxEstimatedUSD: 9,
    });
    const candidate = testLease({
      id: "cbx_000000000002",
      owner: "peter@example.com",
      org: "openclaw",
      createdAt: "2026-05-01T02:00:00Z",
      maxEstimatedUSD: 2,
    });
    const error = enforceCostLimits(
      [existing],
      candidate,
      { ...costLimits({} as never), maxMonthlyUSDPerOwner: 10 },
      now,
    );
    expect(error).toContain("monthly budget for owner exceeded");
  });

  it.each([
    ["fleet", { maxMonthlyUSD: 10 }, "monthly budget exceeded"],
    ["owner", { maxMonthlyUSDPerOwner: 10 }, "monthly budget for owner exceeded"],
    ["org", { maxMonthlyUSDPerOrg: 10 }, "monthly budget for org exceeded"],
  ] as const)(
    "counts prior-month reservations against the %s monthly budget until cleanup completes",
    (_, limit, message) => {
      const now = new Date("2026-06-01T00:30:00Z");
      const existing = testLease({
        createdAt: "2026-05-31T23:30:00Z",
        expiresAt: "2026-06-01T23:30:00Z",
        maxEstimatedUSD: 9,
      });
      const candidate = testLease({
        id: "cbx_month_boundary_candidate",
        createdAt: now.toISOString(),
        expiresAt: "2026-06-01T01:30:00Z",
        maxEstimatedUSD: 2,
      });

      const limits = { ...costLimits({} as never), ...limit };
      const admit = () => enforceCostLimits([existing], candidate, limits, now);
      expect(admit()).toContain(message);

      existing.state = "released";
      existing.releaseDeletesServer = true;
      existing.cleanupStartedAt = now.toISOString();
      existing.cleanupClaimExpiresAt = existing.cleanupStartedAt;
      expect(admit()).toContain(message);

      delete existing.cleanupStartedAt;
      delete existing.cleanupClaimExpiresAt;
      existing.cleanupCompletedAt = now.toISOString();
      expect(admit()).toBe("");
    },
  );

  it("does not carry terminal prior-month reservations into the current budget", () => {
    const now = new Date("2026-06-01T00:30:00Z");
    const released = testLease({
      createdAt: "2026-05-31T22:00:00Z",
      endedAt: "2026-05-31T23:00:00Z",
      state: "released",
      maxEstimatedUSD: 9,
    });
    const candidate = testLease({
      id: "cbx_month_boundary_released_candidate",
      createdAt: now.toISOString(),
      maxEstimatedUSD: 2,
    });

    expect(
      enforceCostLimits(
        [released],
        candidate,
        { ...costLimits({} as never), maxMonthlyUSD: 10 },
        now,
      ),
    ).toBe("");
  });

  it.each([
    { legacy: " Legacy@Example.com , preserved@example.com ", deployment: "", deployedLimit: 10 },
    { legacy: "", deployment: " Deployed@Example.com ", deployedLimit: 50 },
    {
      legacy: "Legacy@Example.com, preserved@example.com",
      deployment: "Deployed@Example.com, LEGACY@example.com",
      deployedLimit: 50,
    },
  ])(
    "combines capacity membership from legacy '$legacy' and deployment '$deployment'",
    ({ legacy, deployment, deployedLimit }) => {
      const limits = costLimits({
        CRABBOX_CAPACITY_ADMIN_OWNERS: legacy,
        CRABBOX_DEPLOYMENT_CAPACITY_ADMIN_OWNERS: deployment,
        CRABBOX_MAX_ACTIVE_LEASES_PER_OWNER: "10",
        CRABBOX_MAX_ACTIVE_LEASES_PER_CAPACITY_ADMIN: "50",
      } as Env);

      expect(activeLeaseLimitsForOwner(limits, "DEPLOYED@example.com").owner).toBe(deployedLimit);
      expect(activeLeaseLimitsForOwner(limits, "legacy@example.com").owner).toBe(legacy ? 50 : 10);
      expect(activeLeaseLimitsForOwner(limits, "preserved@example.com").owner).toBe(
        legacy ? 50 : 10,
      );
      expect(activeLeaseLimitsForOwner(limits, "ordinary@example.com").owner).toBe(10);
    },
  );

  it("applies exact owner caps without granting shared exemptions or changing other owners", () => {
    const limits = costLimits({
      CRABBOX_MAX_ACTIVE_LEASES: "50",
      CRABBOX_MAX_ACTIVE_LEASES_PER_ORG: "50",
      CRABBOX_MAX_ACTIVE_LEASES_PER_OWNER: "10",
      CRABBOX_CAPACITY_ADMIN_OWNERS: "github:1002",
      CRABBOX_MAX_ACTIVE_LEASES_PER_CAPACITY_ADMIN: "50",
      CRABBOX_LEASE_POLICY_OVERRIDES: JSON.stringify({
        owners: {
          "github:1001": { maxActiveLeases: 20, maxTTLSeconds: 43200 },
          "github:1002": { maxActiveLeases: 5 },
        },
      }),
    } as Env);
    expect(activeLeaseLimitsForOwner(limits, "github:1001")).toEqual({
      fleet: 50,
      owner: 20,
      org: 50,
    });
    expect(activeLeaseLimitsForOwner(limits, "github:1002").owner).toBe(5);
    expect(activeLeaseLimitsForOwner(limits, "github:1003").owner).toBe(10);
    expect(activeLeaseLimitsForOwner(limits, "toString").owner).toBe(10);
    const now = new Date("2026-05-01T02:00:00Z");
    const candidate = testLease({ owner: "github:1001", org: "example-org" });
    const usage = { ...createCostLimitUsage(candidate, now), ownerActiveLeases: 19 };
    expect(enforceCostLimitUsage(usage, candidate, limits)).toBe("");
    expect(enforceCostLimitUsage({ ...usage, ownerActiveLeases: 20 }, candidate, limits)).toContain(
      "21/20",
    );
    expect(enforceCostLimitUsage({ ...usage, activeLeases: 50 }, candidate, limits)).toContain(
      "fleet active lease limit exceeded",
    );
    expect(enforceCostLimitUsage({ ...usage, orgActiveLeases: 50 }, candidate, limits)).toContain(
      "active lease limit for org exceeded",
    );
    expect(
      enforceCostLimitUsage(usage, candidate, { ...limits, maxMonthlyUSDPerOwner: 1 }),
    ).not.toBe("");
  });

  it("allows configured capacity admins to use the admin owner active cap", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const activeLeases = Array.from({ length: 4 }, (_, index) =>
      testLease({
        id: `cbx_admin_${index}`,
        owner: "Admin@Example.com",
        org: "example-org",
        expiresAt: "2026-05-01T03:00:00Z",
      }),
    );
    const candidate = testLease({
      id: "cbx_admin_next",
      owner: "Admin@Example.com",
      org: "example-org",
      createdAt: "2026-05-01T02:00:00Z",
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const limits = {
      ...costLimits({
        CRABBOX_MAX_ACTIVE_LEASES_PER_OWNER: "4",
        CRABBOX_CAPACITY_ADMIN_OWNERS: "admin@example.com",
        CRABBOX_MAX_ACTIVE_LEASES_PER_CAPACITY_ADMIN: "8",
      } as never),
      maxActiveLeases: 8,
      maxActiveLeasesPerOrg: 8,
    };

    const error = enforceCostLimits(activeLeases, candidate, limits, now);

    expect(error).toBe("");
    expect(
      enforceCostLimits(
        activeLeases,
        candidate,
        { ...limits, maxActiveLeasesPerCapacityAdmin: 0 },
        now,
      ),
    ).toBe("active lease limit for owner exceeded: 5/4");
  });

  it("keeps the regular owner active cap for non-admin owners", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const activeLeases = Array.from({ length: 4 }, (_, index) =>
      testLease({
        id: `cbx_user_${index}`,
        owner: "user@example.com",
        org: "openclaw",
        expiresAt: "2026-05-01T03:00:00Z",
      }),
    );
    const candidate = testLease({
      id: "cbx_user_next",
      owner: "user@example.com",
      org: "openclaw",
      createdAt: "2026-05-01T02:00:00Z",
      expiresAt: "2026-05-01T03:00:00Z",
    });

    const limits = {
      ...costLimits({
        CRABBOX_MAX_ACTIVE_LEASES_PER_OWNER: "4",
        CRABBOX_CAPACITY_ADMIN_OWNERS: "admin@example.com",
        CRABBOX_MAX_ACTIVE_LEASES_PER_CAPACITY_ADMIN: "8",
      } as never),
      maxActiveLeases: 8,
      maxActiveLeasesPerOrg: 8,
    };

    const error = enforceCostLimits(activeLeases, candidate, limits, now);

    expect(error).toContain("active lease limit for owner exceeded: 5/4");
  });

  it("excludes registered inventory from managed usage and active limits", () => {
    const now = new Date("2026-05-01T02:00:00Z");
    const registered = testLease({
      id: "cbx_registered",
      lifecycle: "registered",
      owner: "alice@example.com",
      org: "example-org",
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const candidate = testLease({
      id: "cbx_managed",
      owner: "alice@example.com",
      org: "example-org",
      expiresAt: "2026-05-01T03:00:00Z",
    });
    const limits = {
      ...costLimits({} as never),
      maxActiveLeases: 1,
      maxActiveLeasesPerOwner: 1,
      maxActiveLeasesPerOrg: 1,
    };

    expect(enforceCostLimits([registered], candidate, limits, now)).toBe("");
    expect(usageSummary([registered], { scope: "all", month: "2026-05" }, now)).toMatchObject({
      leases: 0,
      activeLeases: 0,
      estimatedUSD: 0,
      reservedUSD: 0,
    });
  });

  it.each([
    [0.0112, 60, 0.01],
    [0.75, 60, 0.02],
    [0.75, 3600, 0.75],
    [0.07, 3600, 0.07],
    [1.1, 3600, 1.1],
    [0.070001, 3600, 0.08],
    [0.07000000000000002, 3600, 0.08],
    [Number.MIN_VALUE, 60, 0.01],
    [100_000_000_000_000, 3600, 100_000_000_000_000],
  ])("reserves upward to cents at $%s/hour for %s seconds", (hourlyUSD, ttl, expected) => {
    expect(leaseCost({}, "aws", "test", ttl, hourlyUSD).maxUSD).toBe(expected);
    expect(
      leaseExtensionReservationUSD({ estimatedHourlyUSD: hourlyUSD, maxEstimatedUSD: 0 }, ttl),
    ).toBe(expected);
  });

  it.each(["maxMonthlyUSD", "maxMonthlyUSDPerOwner", "maxMonthlyUSDPerOrg"] as const)(
    "admits a replacement that fills %s exactly",
    (limit) => {
      const now = new Date("2026-05-01T00:00:00Z");
      const committed = testLease({ maxEstimatedUSD: 0.1 });
      const candidate = testLease({ id: "replacement", maxEstimatedUSD: 0.2 });
      const limits = { ...costLimits({}), [limit]: 0.3 };
      expect(enforceCostLimits([committed], candidate, limits, now)).toBe("");
    },
  );

  it.each([0.07, 1.1])("admits an exact-cent reservation at its $%s budget", (hourlyUSD) => {
    const now = new Date("2026-05-01T00:00:00Z");
    const cost = leaseCost({}, "aws", "test", 3600, hourlyUSD);
    const candidate = testLease({ estimatedHourlyUSD: hourlyUSD, maxEstimatedUSD: cost.maxUSD });
    const limits = { ...costLimits({}), maxMonthlyUSD: hourlyUSD };
    expect(enforceCostLimits([], candidate, limits, now)).toBe("");
    candidate.maxEstimatedUSD = leaseExtensionReservationUSD(
      { estimatedHourlyUSD: hourlyUSD, maxEstimatedUSD: 0.01 },
      3600,
    );
    expect(enforceCostLimits([], candidate, limits, now)).toBe("");
  });

  it.each(["maxMonthlyUSD", "maxMonthlyUSDPerOwner", "maxMonthlyUSDPerOrg"] as const)(
    "exhausts %s with repeated short lease reservations",
    (limit) => {
      const now = new Date("2026-05-01T00:00:00Z");
      const cost = leaseCost({}, "aws", "test", 60, 0.0112);
      const candidate = testLease({
        ttlSeconds: 60,
        estimatedHourlyUSD: cost.hourlyUSD,
        maxEstimatedUSD: cost.maxUSD,
      });
      const limits = { ...costLimits({}), [limit]: 0.02 };
      const leases: LeaseRecord[] = [];
      for (let i = 0; i < 2; i++) {
        expect(enforceCostLimits(leases, candidate, limits, now)).toBe("");
        leases.push({ ...candidate, id: `short-lease-${i}` });
      }
      expect(enforceCostLimits(leases, candidate, limits, now)).toContain("monthly budget");
      expect(usageSummary(leases, { scope: "all", month: "2026-05" }, now)).toMatchObject({
        estimatedUSD: 0,
        reservedUSD: 0.02,
        committedUSD: 0.02,
      });
    },
  );

  it("uses a c7a.2xlarge rate when AWS returns no quote", async () => {
    const cost = await quotedLeaseCost({}, "aws", "c7a.2xlarge", 1800, async () => undefined);
    expect(cost).toEqual({ hourlyUSD: 0.9, maxUSD: 0.45 });
  });

  it("supports cost rate overrides", () => {
    const cost = leaseCost(
      { CRABBOX_COST_RATES_JSON: '{"aws:c7a.48xlarge":12}' },
      "aws",
      "c7a.48xlarge",
      1800,
    );
    expect(cost.hourlyUSD).toBe(12);
    expect(cost.maxUSD).toBe(6);
  });

  it("uses provider-fetched hourly prices when no override is configured", () => {
    const cost = leaseCost({}, "aws", "c7a.48xlarge", 1800, 4);
    expect(cost.hourlyUSD).toBe(4);
    expect(cost.maxUSD).toBe(2);
  });

  it("keeps explicit rate overrides above provider-fetched prices", () => {
    const cost = leaseCost(
      { CRABBOX_COST_RATES_JSON: '{"aws:c7a.48xlarge":12}' },
      "aws",
      "c7a.48xlarge",
      1800,
      4,
    );
    expect(cost.hourlyUSD).toBe(12);
  });
});

function testLease(overrides: Partial<LeaseRecord>): LeaseRecord {
  return {
    id: "cbx_000000000001",
    provider: "aws",
    cloudID: "i-123",
    region: "eu-west-1",
    owner: "owner@example.com",
    org: orgKeyForLabel("example.com"),
    profile: "project-check",
    class: "beast",
    serverType: "c7a.48xlarge",
    serverID: 0,
    serverName: "crabbox-cbx-000000000001",
    providerKey: "crabbox-cbx-000000000001",
    host: "203.0.113.10",
    sshUser: "crabbox",
    sshPort: "2222",
    sshFallbackPorts: ["22"],
    workRoot: "/work/crabbox",
    keep: false,
    ttlSeconds: 5400,
    estimatedHourlyUSD: 9,
    maxEstimatedUSD: 13.5,
    state: "active",
    createdAt: "2026-05-01T00:00:00Z",
    updatedAt: "2026-05-01T00:00:00Z",
    expiresAt: "2026-05-01T01:30:00Z",
    ...overrides,
  };
}

describe("failed quote budget guard", () => {
  const now = new Date("2026-11-13T12:00:00Z");
  const fallback = {
    reason: "permission_denied" as const,
    message: "provider pricing permission denied",
  };
  it.each([
    "CRABBOX_MAX_MONTHLY_USD",
    "CRABBOX_MAX_MONTHLY_USD_PER_OWNER",
    "CRABBOX_MAX_MONTHLY_USD_PER_ORG",
  ] as const)("rejects uncertain candidate and committed cost for %s", (limit) => {
    const candidate = testLease({
      createdAt: now.toISOString(),
      owner: "alice@example.com",
      org: "example-org",
      maxEstimatedUSD: 0.1,
    });
    const limits = costLimits({ [limit]: "100" } as Env);
    expect(
      enforceCostLimits([], { ...candidate, pricingFallback: fallback }, limits, now),
    ).toContain("monthly budget cannot be verified");
    const existing = { ...candidate, id: "cbx_111111111111", pricingFallback: fallback };
    expect(enforceCostLimits([existing], candidate, limits, now)).toContain(
      "existing committed cost uses a fallback",
    );
    expect(
      enforceCostLimits(
        [],
        { ...candidate, pricingFallback: fallback },
        costLimits({} as Env),
        now,
      ),
    ).toBe("");
    expect(enforceCostLimits([], candidate, limits, now)).toBe("");
  });
  it("does not block unrelated owner and org budgets", () => {
    const candidate = testLease({
      createdAt: now.toISOString(),
      owner: "alice@example.com",
      org: "example-org",
      maxEstimatedUSD: 0.1,
    });
    const existing = {
      ...candidate,
      owner: "bob@example.com",
      org: "other-org",
      pricingFallback: fallback,
    };
    expect(
      enforceCostLimits(
        [existing],
        candidate,
        costLimits({
          CRABBOX_MAX_MONTHLY_USD_PER_OWNER: "100",
          CRABBOX_MAX_MONTHLY_USD_PER_ORG: "100",
        } as Env),
        now,
      ),
    ).toBe("");
  });
});

describe("Durable Object admission history", () => {
  const may = new Date("2026-05-12T00:00Z");
  const settled = testLease({ state: "expired", endedAt: "2026-05-01T01:00Z" });
  function fixture() {
    const storage = new ProvisioningTestStorage();
    const runtime = new CloudflareCoordinatorRuntime({ storage } as unknown as DurableObjectState);
    const read = async (
      now = may,
      view: CoordinatorStorageView = runtime.storage,
      overrides = new Set<string>(),
      candidate: Pick<LeaseRecord, "owner" | "org"> = settled,
    ) => {
      const usage = createCostLimitUsage(candidate, now);
      await runtime.admissionHistory.visit(
        view,
        usage,
        overrides,
        () => false,
        (lease) =>
          overrides.has(lease.id) ? undefined : addLeaseToCostLimitUsage(usage, lease, now),
      );
      return usage;
    };
    return { storage, runtime, read };
  }

  it.each([
    ["POST", "/v1/leases"],
    ["PUT", "/v1/leases/private"],
    ["PUT", "/v1/leases/private/resource-constrained"],
  ])(
    "reports bounded scan and refresh counts without request or lease data for %s %s",
    async (method, path) => {
      const { storage, runtime, read } = fixture();
      storage.values.set("lease:private", { ...settled, id: "private" });
      storage.values.set("lease:live", testLease({ id: "live" }));
      const log = vi.spyOn(console, "log").mockImplementation(() => {});
      try {
        await withHistoryDiagnostics(
          new Request("https://example.test" + path + "?owner=private", { method }),
          async () => {
            await runtime.storage.transaction((tx) => read(may, tx));
            await read();
            return new Response();
          },
        );
        expect(log).toHaveBeenCalledTimes(1);
        expect(JSON.parse(log.mock.calls[0]![0] as string)).toEqual({
          event: "coordinator.history",
          route: "admission",
          hits: 1,
          scans: 1,
          pages: 1,
          rows: 2,
          pointReads: 1,
          eligible: 2,
          published: 2,
          settled: 2,
          chargeBufferBytes: 2 * 1024 * 20,
          chargeStrings: 2 * 3,
          chargeStringCharacters:
            2 * ("private".length + settled.owner.length + settled.org.length),
          rereads: 2,
          changed: 0,
          overrides: 0,
          reasons: { cold: 1 },
        });
      } finally {
        log.mockRestore();
      }
    },
  );

  // Generate only the requested storage page, so the boundary tests exercise
  // large histories without sorting a six-figure collection for every page.
  function generatedHistory(
    size: number,
    owner: (i: number) => string = () => settled.owner,
    org: (i: number) => string = () => "example.com",
  ) {
    const f = fixture();
    let scans = 0;
    f.storage.list = async <T>(
      options: NonNullable<Parameters<CoordinatorStorageView["list"]>[0]> = {},
    ) => {
      if (!options.startAfter) scans++;
      const start = options.startAfter ? Number.parseInt(options.startAfter.slice(-12), 16) + 1 : 0;
      const page = new Map<string, T>();
      for (let i = start; i < Math.min(size, start + options.limit!); i++) {
        const id = "cbx_" + i.toString(16).padStart(12, "0");
        page.set("lease:" + id, { ...settled, id, owner: owner(i), org: org(i) } as T);
      }
      return page;
    };
    return { ...f, scans: () => scans };
  }

  it("reuses a full 2.5 MiB charge index and preserves owner and legacy org budgets", async () => {
    const n = 131072;
    const { read, scans, runtime } = generatedHistory(n, (i) =>
      i % 2 === 0 ? settled.owner : "other@example.com",
    );
    const cold = await read();
    expect(cold).toMatchObject({
      committedUSD: n * 9,
      ownerCommittedUSD: (n / 2) * 9,
      orgCommittedUSD: n * 9,
    });
    expect(await read()).toEqual(cold);
    const unrelated = await read(may, runtime.storage, new Set(), {
      owner: "other@example.com",
      org: orgKeyForLabel("other"),
    });
    expect(unrelated).toMatchObject({
      committedUSD: n * 9,
      ownerCommittedUSD: (n / 2) * 9,
      orgCommittedUSD: 0,
    });
    expect(scans()).toBe(1);
  });

  it("keeps rereading a new charge that exceeds a committed index until it is removed", async () => {
    const n = 131072;
    const { read, runtime, scans } = generatedHistory(n);
    const cold = await read();
    const id = "cbx_ffffffffffff";
    await runtime.storage.put("lease:" + id, { ...settled, id });
    expect((await read()).committedUSD).toBe(cold.committedUSD + 9);
    expect((await read()).committedUSD).toBe(cold.committedUSD + 9);
    await runtime.storage.delete("lease:" + id);
    expect(await read()).toEqual(cold);
    expect(scans()).toBe(1);
  });

  it.each([3100, 16384])("keeps %i distinct long organization keys warm", async (n) => {
    const owner = (i: number) => String(i).padStart(320, "u");
    const org = (i: number) => orgKeyForLabel(String(i).padStart(63, "g"));
    const { read, scans, runtime } = generatedHistory(n, owner, org);
    const candidate = { owner: owner(n - 1), org: org(0) };
    const visit = () => read(may, runtime.storage, new Set(), candidate);
    const cold = await visit();
    expect(cold).toMatchObject({ committedUSD: n * 9, ownerCommittedUSD: 9, orgCommittedUSD: 9 });
    expect(await visit()).toEqual(cold);
    expect(scans()).toBe(1);
  });

  it.each([
    ["chargeLimit", 131074, () => settled.owner],
    ["stringLimit", 16385, (i: number) => "owner-" + (i % 8200)],
    ["stringLimit", 16385, (i: number) => String(i % 1000).padStart(320, "u")],
    ["stringLimit", 24576, (i: number) => "owner-" + Math.max(0, i - 16384)],
    ["stringLimit", 17204, (i: number) => String(Math.max(0, i - 16384)).padStart(320, "u")],
    ["stringLimit", 9000, (i: number) => "x".repeat(1024) + i],
  ] as const)(
    "falls back at %s and counts all %i settled charges without publishing a partial index",
    async (reason, n, owner) => {
      const { read, scans } = generatedHistory(n, owner);
      const log = vi.spyOn(console, "log").mockImplementation(() => {});
      try {
        await withHistoryDiagnostics(
          new Request("https://example.test/v1/leases", { method: "POST" }),
          async () => {
            const cold = await read();
            expect(cold.committedUSD).toBe(n * 9);
            expect(await read()).toEqual(cold);
            return new Response();
          },
        );
        expect(scans()).toBe(2);
        const fields = JSON.parse(log.mock.calls[0]![0] as string);
        expect(fields).toMatchObject({
          settled: n * 2,
          scans: 2,
          hits: 0,
          published: 0,
          reasons: { [reason]: 2 },
        });
        expect(fields.chargeBufferBytes).toBeLessThanOrEqual(2 * 128 * 1024 * 20);
        expect(fields.chargeStrings).toBeLessThanOrEqual(2 * 3 * 16384);
        expect(fields.chargeStringCharacters).toBeLessThanOrEqual(2 * 8 * 1024 * 1024);
      } finally {
        log.mockRestore();
      }
    },
  );

  it("replays interleaved corrections across pages and the full ID range in storage order", async () => {
    const { storage, runtime, read } = fixture();
    const key = (i: number) => "cbx_" + i.toString(16).padStart(12, "0");
    const ids = [
      "before",
      ...Array.from({ length: 2050 }, (_, i) => key(i * 2)),
      "cbx_ffffffffffff",
      "legacy",
    ];
    for (const [i, id] of ids.entries()) {
      storage.values.set("lease:" + id, {
        ...settled,
        id,
        owner: i % 2 === 0 ? settled.owner : "other@example.com",
        org: i % 3 === 0 ? "example.com" : orgKeyForLabel("other"),
        accountingResolutions: [{ kind: "verified-cost", amountUSD: i % 2 === 0 ? 0.005 : 0.03 }],
      });
    }
    const original = await read();
    storage.listOptions.length = 0;
    expect(await read()).toEqual(original);
    await runtime.storage.transaction(async (tx) => {
      await tx.delete("lease:" + key(0));
      await tx.put("lease:" + key(1), { ...settled, id: key(1) });
      await tx.put("lease:" + key(2046), testLease({ id: key(2046) }));
      await tx.delete("lease:" + key(2048));
      await tx.put("lease:" + key(4095), { ...settled, id: key(4095) });
      await tx.put("lease:cbx_ffffffffffff", {
        ...settled,
        id: "cbx_ffffffffffff",
        estimatedHourlyUSD: 0.09,
      });
      await tx.delete("lease:legacy");
    });
    const cold = fixture();
    cold.storage.values = structuredClone(storage.values);
    const expected = await cold.read();
    expect(await runtime.storage.transaction((tx) => read(may, tx))).toEqual(expected);
    expect(await read()).toEqual(expected);
    expect(storage.listOptions).toEqual([]);
  });

  it("merges changed, added and deleted charges in order and retires committed rereads", async () => {
    const { storage, runtime, read } = fixture();
    for (const id of ["b", "d", "f", "g"]) storage.values.set("lease:" + id, { ...settled, id });
    await read();
    storage.listOptions.length = 0;
    await runtime.storage.transaction(async (tx) => {
      await tx.delete("lease:d");
      await Promise.all(
        ["a", "c", "f", "z"].map((id) =>
          tx.put("lease:" + id, { ...settled, id, estimatedHourlyUSD: 1.23 }),
        ),
      );
    });
    const cold = fixture();
    cold.storage.values = structuredClone(storage.values);
    const expected = await cold.read();
    expect(await runtime.storage.transaction((tx) => read(may, tx))).toEqual(expected);
    let reads = 0;
    storage.beforeGet = async () => {
      reads++;
    };
    expect(await read()).toEqual(expected);
    expect(reads).toBe(0);
    expect(storage.listOptions).toEqual([]);
  });

  it("decodes only live and unresolved records after the first 10,008-row admission", async () => {
    const { storage, read } = fixture();
    for (let i = 0; i < 10008; i++) {
      const id = `cbx_${i.toString(16).padStart(12, "0")}`;
      const lease =
        i < 10000
          ? { ...settled, id, createdAt: i % 5 === 0 ? settled.createdAt : "2026-04-01T00:00Z" }
          : testLease({
              id,
              createdAt: "2026-04-30T23:00Z",
              ...(i === 10000
                ? { state: "failed" as const, provisioningResourceMayExist: true }
                : {}),
            });
      storage.values.set(`lease:${id}`, lease);
    }
    const cold = await read();
    expect(cold).toMatchObject({ activeLeases: 7, committedUSD: 18108 });
    expect(storage.listOptions).toHaveLength(79);
    storage.listOptions.length = 0;
    let reads = 0;
    storage.beforeGet = async () => {
      reads++;
    };
    expect(await read()).toEqual(cold);
    expect(reads).toBe(8);
    expect(storage.listOptions).toHaveLength(0);
  });

  it("seeds history from committed admission, including reservations made after its scan", async () => {
    const { storage, runtime, read } = fixture();
    for (let i = 0; i < 1000; i++) {
      const id = String(i);
      storage.values.set("lease:" + id, i < 129 ? testLease({ id }) : { ...settled, id });
    }
    const before = await runtime.storage.transaction(async (tx) => {
      const usage = await read(may, tx);
      await tx.put("lease:new", testLease({ id: "new" }));
      await tx.delete("lease:999");
      return usage;
    });
    expect(before.activeLeases).toBe(129);
    expect(storage.listOptions).toHaveLength(8);
    storage.listOptions.length = 0;
    let gets = 0;
    storage.beforeGet = async () => {
      gets++;
    };
    const after = await runtime.storage.transaction((tx) => read(may, tx));
    expect(after.activeLeases).toBe(130);
    expect(after.committedUSD).toBe(before.committedUSD + 13.5 - 9);
    expect(storage.listOptions).toHaveLength(0);
    expect(gets).toBe(131);
    const cold = fixture();
    cold.storage.values = structuredClone(storage.values);
    expect(after).toEqual(await cold.read());
  });

  it("never publishes a failed transaction's provisional charges", async () => {
    const { storage, runtime, read } = fixture();
    storage.values.set("lease:" + settled.id, settled);
    await expect(
      runtime.storage.transaction(async (tx) => {
        await tx.put("lease:" + settled.id, { ...settled, estimatedHourlyUSD: 1 });
        expect((await read(may, tx)).committedUSD).toBe(1);
        throw new Error("abort");
      }),
    ).rejects.toThrow("abort");
    storage.listOptions.length = 0;
    expect((await read()).committedUSD).toBe(9);
    expect(storage.listOptions).toHaveLength(1);
  });

  it("discards the first scan when native storage retries the admission callback", async () => {
    const { storage, runtime, read } = fixture();
    const key = "lease:" + settled.id;
    storage.values.set(key, settled);
    const transaction = storage.transaction.bind(storage);
    storage.transaction = async (callback) => {
      await expect(
        transaction(async (tx) => {
          await tx.put(key, { ...settled, estimatedHourlyUSD: 1 });
          await callback(tx);
          throw new Error("retry");
        }),
      ).rejects.toThrow("retry");
      return transaction(callback);
    };
    const attempts: number[] = [];
    await runtime.storage.transaction(async (tx) => {
      attempts.push((await read(may, tx)).committedUSD);
    });
    expect(attempts).toEqual([1, 9]);
    storage.listOptions.length = 0;
    expect((await read()).committedUSD).toBe(9);
    expect(storage.listOptions).toEqual([]);
  });

  it("serializes concurrent reservations against the committed accounting snapshot", async () => {
    const { runtime, storage, read } = fixture();
    storage.values.set("lease:" + settled.id, settled);
    await runtime.storage.transaction((tx) => read(may, tx));
    storage.listOptions.length = 0;
    const attempts = await Promise.all(
      Array.from({ length: 8 }, (_, i) =>
        runtime.storage.transaction(async (tx) => {
          const usage = await read(may, tx);
          const id = "new" + i;
          await tx.put("lease:" + id, testLease({ id }));
          return usage.activeLeases;
        }),
      ),
    );
    expect(attempts).toEqual([0, 1, 2, 3, 4, 5, 6, 7]);
    expect((await read()).committedUSD).toBe(9 + 8 * 13.5);
    expect(storage.listOptions).toEqual([]);
  });

  it("keeps the exact accounting scan when unsettled records exceed the cache bound", async () => {
    const { storage, runtime, read } = fixture();
    for (let i = 0; i < 513; i++) storage.values.set("lease:" + i, testLease({ id: String(i) }));
    const log = vi.spyOn(console, "log").mockImplementation(() => {});
    try {
      await withHistoryDiagnostics(
        new Request("https://example.test/v1/leases", { method: "POST" }),
        async () => {
          const cold = await runtime.storage.transaction((tx) => read(may, tx));
          expect(cold.activeLeases).toBe(513);
          storage.listOptions.length = 0;
          expect(await read()).toEqual(cold);
          expect(storage.listOptions).toHaveLength(5);
          return new Response();
        },
      );
      expect(JSON.parse(log.mock.calls[0]![0] as string)).toMatchObject({
        scans: 2,
        pages: 10,
        rows: 1026,
        hits: 0,
        published: 0,
        reasons: { rereadLimit: 2 },
      });
    } finally {
      log.mockRestore();
    }
  });

  it("rereads changed charges, respects exclusions, rollback, deletion and UTC month rollover", async () => {
    const { runtime, read, storage } = fixture();
    const key = `lease:${settled.id}`;
    storage.values.set(key, settled);
    expect((await read()).committedUSD).toBe(9);
    expect((await read(may, runtime.storage, new Set([settled.id]))).committedUSD).toBe(0);
    await expect(
      runtime.storage.transaction(async (tx) => {
        await tx.put(key, { ...settled, estimatedHourlyUSD: 2 });
        expect((await read(may, tx)).committedUSD).toBe(2);
        throw new Error("rollback");
      }),
    ).rejects.toThrow("rollback");
    expect((await read()).committedUSD).toBe(9);
    await runtime.storage.transaction(async (tx) => {
      await tx.put(key, { ...settled, estimatedHourlyUSD: 3 });
    });
    expect((await read()).committedUSD).toBe(3);
    const june = new Date("2026-06-01T00:00Z");
    expect((await read(june)).committedUSD).toBe(0);
    await runtime.storage.put(key, { ...settled, provisioningResourceMayExist: true });
    expect((await read(june)).committedUSD).toBe(13.5);
    await runtime.storage.delete(key);
    expect((await read(june)).committedUSD).toBe(0);
  });

  it("preserves per-row rounding order for a verified sub-cent cost", async () => {
    const { storage, read, runtime } = fixture();
    storage.values.set("lease:a", {
      ...settled,
      id: "a",
      pricingFallback: { reason: "permission_denied", message: "no quote" },
      accountingResolutions: [{ kind: "verified-cost", amountUSD: 0.005 }],
    });
    storage.values.set("lease:b", { ...settled, id: "b", estimatedHourlyUSD: 0.03 });
    const cold = await read();
    expect(cold.committedUSD).toBe(0.04);
    await runtime.storage.put("lease:a", storage.values.get("lease:a"));
    expect(await read()).toEqual(cold);
  });

  it("retires resolved pricing fallbacks and reads later corrections exactly once", async () => {
    const { runtime, storage, read } = fixture();
    const resolved = {
      ...settled,
      pricingFallback: { reason: "permission_denied", message: "no quote" },
      accountingResolutions: [{ kind: "accept-estimate", amountUSD: 9 }],
    };
    for (let i = 0; i < 129; i++) storage.values.set(`lease:${i}`, { ...resolved, id: String(i) });
    expect((await read()).committedUSD).toBe(1161);
    storage.listOptions.length = 0;
    const reads: string[] = [];
    storage.beforeGet = async (key) => {
      reads.push(key);
    };
    expect((await read()).committedUSD).toBe(1161);
    expect(storage.listOptions).toHaveLength(0);
    expect(reads).toHaveLength(0);
    await runtime.storage.put("lease:1", {
      ...resolved,
      id: "1",
      accountingResolutions: [
        ...resolved.accountingResolutions,
        { kind: "verified-cost", amountUSD: 3 },
      ],
    });
    expect((await read()).committedUSD).toBe(1155);
    expect((await read()).committedUSD).toBe(1155);
    expect(reads).toEqual(["lease:1"]);
    expect(storage.listOptions).toHaveLength(0);
  });

  it("keeps charging capped Spot through delayed cleanup without a lease write", async () => {
    const { runtime, storage, read } = fixture();
    const capped: LeaseRecord = {
      ...settled,
      pricingFallback: { reason: "permission_denied", message: "no quote", maxHourlyUSD: 1 },
    };
    const key = `lease:${settled.id}`;
    storage.values.set(key, capped);
    expect((await read()).committedUSD).toBe(264);
    const later = new Date("2026-05-12T02:00Z");
    const growing = await read(later);
    expect(growing.committedUSD).toBe(266);
    expect(growing.pricingFallbacks).toBeUndefined();
    completeLeaseProviderCleanup(capped, later.toISOString());
    await runtime.storage.put(key, capped);
    const tomorrow = new Date("2026-05-13T00:00Z");
    expect((await read(tomorrow)).committedUSD).toBe(266);
    storage.listOptions.length = 0;
    storage.beforeGet = async () => {
      throw new Error("confirmed cleanup should not need a reread");
    };
    expect((await read(tomorrow)).committedUSD).toBe(266);
    expect(storage.listOptions).toHaveLength(0);
  });

  it("stops fetching deleted and newly settled leases once a committed read verifies them", async () => {
    const { runtime, storage, read } = fixture();
    storage.values.set("lease:a", testLease({ id: "a" }));
    storage.values.set("lease:b", testLease({ id: "b" }));
    expect((await read()).activeLeases).toBe(2);
    await runtime.storage.delete("lease:a");
    await runtime.storage.put("lease:b", { ...settled, id: "b" });
    expect((await read()).committedUSD).toBe(9);
    storage.beforeGet = async () => {
      throw new Error("unexpected reread");
    };
    storage.listOptions.length = 0;
    expect((await read()).committedUSD).toBe(9);
    expect(storage.listOptions).toHaveLength(0);
  });

  it("discards partial warm results when a new reservation arrives during hydration", async () => {
    const { runtime, storage, read } = fixture();
    storage.values.set(`lease:${settled.id}`, settled);
    storage.values.set("lease:live", testLease({ id: "live" }));
    expect((await read()).committedUSD).toBe(22.5);
    storage.beforeGet = async () => {
      storage.beforeGet = async () => {};
      await runtime.storage.put("lease:new", testLease({ id: "new" }));
    };
    expect((await read()).committedUSD).toBe(36);
  });
});

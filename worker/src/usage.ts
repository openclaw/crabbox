import { parsedPolicyOverrides } from "./config";
import { leaseCleanupRetryDelayMs, leaseProviderCleanupConfirmed } from "./lease-cleanup";
import { lifetimeOwnsCompute, lifetimeRuntimeMs } from "./lease-lifetime";
import { isRegisteredLease, leaseIsLive } from "./lease-state";
import { orgLabelForDisplay, orgMatchesForAccounting, orgMatchesForFilter } from "./org-identity";
import { providerRequestTimeoutMs } from "./provider-deadline";
import { pricingFallback, type PricingFallback } from "./provider-pricing";
import type { Env, LeaseRecord, Provider } from "./types";

export { requestOrg, requestOrgKey, requestOrgLabel } from "./org-identity";

export interface LeaseRate {
  hourlyUSD: number;
  pricingFallback?: PricingFallback;
}

export interface LeaseCost extends LeaseRate {
  maxUSD: number;
}

export async function quotedLeaseCost(
  env: Pick<Env, "CRABBOX_COST_RATES_JSON">,
  provider: Provider,
  serverType: string,
  ttlSeconds: number,
  quote: () => Promise<number | undefined>,
): Promise<LeaseCost> {
  const rate = await quotedLeaseRate(env, provider, serverType, quote);
  return { ...rate, maxUSD: leaseReservationUSD(ttlSeconds, rate.hourlyUSD) };
}

export async function quotedLeaseRate(
  env: Pick<Env, "CRABBOX_COST_RATES_JSON">,
  provider: Provider,
  serverType: string,
  quote: () => Promise<number | undefined>,
): Promise<LeaseRate> {
  let failure: PricingFallback | undefined;
  let hourlyUSD: number | undefined;
  try {
    hourlyUSD = await quote();
  } catch (error) {
    failure = pricingFallback(error);
  }
  const rate: LeaseRate = { hourlyUSD: hourlyRateUSD(env, provider, serverType, hourlyUSD) };
  if (failure && rateOverrides(env)[`${provider}:${serverType}`] === undefined) {
    rate.pricingFallback = failure;
    console.warn(
      JSON.stringify({
        event: "pricing_fallback",
        provider,
        serverType,
        hourlyUSD: rate.hourlyUSD,
        ...failure,
      }),
    );
  }
  return rate;
}

export interface CostLimits {
  maxActiveLeases: number;
  maxActiveLeasesPerOwner: number;
  ownerActiveLeaseOverrides?: Record<string, number>;
  maxActiveLeasesPerOrg: number;
  capacityAdminOwners: string[];
  sharedCapacityOverrideOwners: string[];
  maxActiveLeasesPerCapacityAdmin: number;
  maxMonthlyUSD: number;
  maxMonthlyUSDPerOwner: number;
  maxMonthlyUSDPerOrg: number;
}

export interface CostLimitUsage {
  owner: string;
  org: string;
  month: string;
  activeLeases: number;
  ownerActiveLeases: number;
  orgActiveLeases: number;
  committedUSD: number;
  ownerCommittedUSD: number;
  orgCommittedUSD: number;
  pricingFallbacks?: { fleet: number; owner: number; org: number };
  pricingFallbackLeaseIDs?: { fleet: string[]; owner: string[]; org: string[] };
}

export interface OwnerCapacity {
  owner: string;
  activeLeases: number;
  effectiveLimit: number;
  observedAt: string;
  fleet: { activeLeases: number; limit: number | null };
  org: { key: string; activeLeases: number; limit: number | null };
  admissible: boolean;
  blockedBy: "fleet" | "owner" | "org" | null;
}

export interface UsageFilter {
  scope: "user" | "org" | "all";
  owner?: string;
  org?: string;
  month: string;
}

export interface UsageSummary {
  month: string;
  scope: "user" | "org" | "all";
  owner?: string;
  org?: string;
  leases: number;
  activeLeases: number;
  runtimeSeconds: number;
  estimatedUSD: number;
  reservedUSD: number;
  committedUSD: number;
  byOwner: UsageGroup[];
  byOrg: UsageGroup[];
  byProvider: UsageGroup[];
  byServerType: UsageGroup[];
  byMachine: UsageGroup[];
  pricingFallbacks?: (PricingFallback & {
    provider: string;
    serverType: string;
    leases: number;
  })[];
}

export interface UsageGroup {
  key: string;
  label?: string;
  cpuSeconds?: number;
  leases: number;
  activeLeases: number;
  runtimeSeconds: number;
  estimatedUSD: number;
  reservedUSD: number;
  committedUSD: number;
}

interface UsageAccumulator {
  leases: number;
  activeLeases: number;
  runtimeSeconds: number;
  estimatedUSD: number;
  reservedUSD: number;
  committedUSD: number;
}

const defaultHourlyUSD: Record<string, number> = {
  "hetzner:cx53": 0.08,
  "hetzner:cpx62": 0.18,
  "hetzner:ccx33": 0.36,
  "hetzner:ccx43": 0.54,
  "hetzner:ccx53": 0.72,
  "hetzner:ccx63": 1.08,
  "aws:c7a.2xlarge": 0.9,
  "aws:c7a.4xlarge": 0.75,
  "aws:c7a.8xlarge": 1.5,
  "aws:c7a.12xlarge": 2.25,
  "aws:c7a.16xlarge": 3.0,
  "aws:c7a.24xlarge": 4.5,
  "aws:c7a.32xlarge": 6.0,
  "aws:c7a.48xlarge": 9.0,
};

export function leaseCost(
  env: Pick<Env, "CRABBOX_COST_RATES_JSON">,
  provider: Provider,
  serverType: string,
  ttlSeconds: number,
  providerHourlyUSD?: number,
): LeaseCost {
  const hourlyUSD = hourlyRateUSD(env, provider, serverType, providerHourlyUSD);
  return { hourlyUSD, maxUSD: leaseReservationUSD(ttlSeconds, hourlyUSD) };
}

export function leaseReservationUSD(ttlSeconds: number, hourlyUSD: number): number {
  const [seconds, secondsScale] = decimalRatio(Math.max(1, ttlSeconds));
  const [rate, rateScale] = decimalRatio(hourlyUSD);
  // USD/hour * seconds / 36 gives cents. Keep the ceiling exact even at cent boundaries.
  const divisor = secondsScale * rateScale * 36n;
  const cents = (seconds * rate + divisor - 1n) / divisor;
  return Number(`${cents}e-2`);
}

function decimalRatio(value: number): [bigint, bigint] {
  const [mantissa, exponent = "0"] = value.toString().split("e");
  const [whole, fraction = ""] = mantissa!.split(".");
  const digits = BigInt(`${whole}${fraction}`);
  const scale = fraction.length - Number(exponent);
  return scale >= 0 ? [digits, 10n ** BigInt(scale)] : [digits * 10n ** BigInt(-scale), 1n];
}

export function cappedReservationUSD(ttlSeconds: number, hourlyUSD: number): number {
  // Allow one request window for each attempt as well as the delay between them.
  // Cleanup can span multiple requests, so keep accounting through confirmation.
  const cleanupSeconds = (2 * providerRequestTimeoutMs + leaseCleanupRetryDelayMs) / 1000;
  return leaseReservationUSD(ttlSeconds + cleanupSeconds, hourlyUSD);
}

export function leaseExtensionReservationUSD(
  lease: Pick<LeaseRecord, "estimatedHourlyUSD" | "maxEstimatedUSD" | "pricingFallback">,
  ttlSeconds: number,
): number {
  const cap = fallbackLimit(lease.pricingFallback);
  const cost = cap
    ? cappedReservationUSD(ttlSeconds, cap)
    : leaseReservationUSD(ttlSeconds, lease.estimatedHourlyUSD);
  // Policy tightening must not release an existing reservation during extension.
  return Math.max(lease.maxEstimatedUSD, cost);
}

export function costLimits(env: Env): CostLimits {
  return {
    maxActiveLeases: envInt(env.CRABBOX_MAX_ACTIVE_LEASES),
    maxActiveLeasesPerOwner: envInt(env.CRABBOX_MAX_ACTIVE_LEASES_PER_OWNER),
    ownerActiveLeaseOverrides: Object.fromEntries(
      Object.entries(parsedPolicyOverrides(env)?.owners ?? {})
        .filter(([, policy]) => policy.maxActiveLeases !== undefined)
        .map(([owner, policy]) => [owner, policy.maxActiveLeases!]),
    ),
    maxActiveLeasesPerOrg: envInt(env.CRABBOX_MAX_ACTIVE_LEASES_PER_ORG),
    capacityAdminOwners: [
      ...envList(env.CRABBOX_CAPACITY_ADMIN_OWNERS),
      ...envList(env.CRABBOX_DEPLOYMENT_CAPACITY_ADMIN_OWNERS),
    ].map((owner) => owner.toLowerCase()),
    sharedCapacityOverrideOwners: envList(env.CRABBOX_SHARED_CAPACITY_OVERRIDE_OWNERS).map(
      (owner) => owner.toLowerCase(),
    ),
    maxActiveLeasesPerCapacityAdmin: envInt(env.CRABBOX_MAX_ACTIVE_LEASES_PER_CAPACITY_ADMIN),
    maxMonthlyUSD: envFloat(env.CRABBOX_MAX_MONTHLY_USD),
    maxMonthlyUSDPerOwner: envFloat(env.CRABBOX_MAX_MONTHLY_USD_PER_OWNER),
    maxMonthlyUSDPerOrg: envFloat(env.CRABBOX_MAX_MONTHLY_USD_PER_ORG),
  };
}

export function createCostLimitUsage(
  candidate: Pick<LeaseRecord, "owner" | "org">,
  now: Date,
): CostLimitUsage {
  return {
    owner: candidate.owner,
    org: candidate.org,
    month: monthKey(now),
    activeLeases: 0,
    ownerActiveLeases: 0,
    orgActiveLeases: 0,
    committedUSD: 0,
    ownerCommittedUSD: 0,
    orgCommittedUSD: 0,
  };
}

export function addLeaseToActiveLimitUsage(usage: CostLimitUsage, lease: LeaseRecord): void {
  if (isRegisteredLease(lease)) {
    return;
  }
  // A live record still owns provider capacity after its heartbeat deadline
  // until cleanup commits a terminal state.
  if (leaseIsLive(lease) || lifetimeOwnsCompute(lease)) {
    usage.activeLeases += 1;
    if (lease.owner === usage.owner) {
      usage.ownerActiveLeases += 1;
    }
    if (orgMatchesForAccounting(lease.org, usage.org)) {
      usage.orgActiveLeases += 1;
    }
  }
}

function fallbackLimit(fallback: PricingFallback | undefined): number | undefined {
  const rate = fallback?.maxHourlyUSD;
  return rate !== undefined && Number.isFinite(rate) && rate > 0 ? rate : undefined;
}

export function hasUnboundedPricingFallback(lease: LeaseRecord): boolean {
  return Boolean(
    lease.pricingFallback &&
    !fallbackLimit(lease.pricingFallback) &&
    !finalAccountingResolution(lease),
  );
}

export function addLeaseToCostLimitUsage(
  usage: CostLimitUsage,
  lease: LeaseRecord,
  now: Date,
): number {
  if (isRegisteredLease(lease)) {
    return 0;
  }
  addLeaseToActiveLimitUsage(usage, lease);
  // A live lease still reserves provider spend in the active budget window,
  // even when its creation month has rolled over.
  const reserved = leaseReservesBudget(lease);
  if (!reserved && monthKey(new Date(lease.createdAt)) !== usage.month) return 0;
  const committedUSD = leaseUsage(lease, now).committedUSD;
  if (hasUnboundedPricingFallback(lease) && (reserved || committedUSD > 0)) {
    const fallbacks = (usage.pricingFallbacks ??= { fleet: 0, owner: 0, org: 0 });
    const ids = (usage.pricingFallbackLeaseIDs ??= { fleet: [], owner: [], org: [] });
    const add = (scope: "fleet" | "owner" | "org") => {
      fallbacks[scope]++;
      if (ids[scope].length < 5) ids[scope].push(lease.id);
    };
    add("fleet");
    if (lease.owner === usage.owner) add("owner");
    if (orgMatchesForAccounting(lease.org, usage.org)) add("org");
  }
  addCommittedCost(
    usage,
    committedUSD,
    lease.owner === usage.owner,
    orgMatchesForAccounting(lease.org, usage.org),
  );
  return committedUSD;
}

export function addCommittedCost(
  usage: CostLimitUsage,
  committedUSD: number,
  matchesOwner: boolean,
  matchesOrg: boolean,
): void {
  usage.committedUSD = roundUSD(usage.committedUSD + committedUSD);
  if (matchesOwner) {
    usage.ownerCommittedUSD = roundUSD(usage.ownerCommittedUSD + committedUSD);
  }
  if (matchesOrg) {
    usage.orgCommittedUSD = roundUSD(usage.orgCommittedUSD + committedUSD);
  }
}

export function activeLeaseLimitBlocker(
  usage: CostLimitUsage,
  limits: ReturnType<typeof activeLeaseLimitsForOwner>,
): OwnerCapacity["blockedBy"] {
  if (limits.fleet > 0 && usage.activeLeases + 1 > limits.fleet) {
    return "fleet";
  }
  if (limits.owner > 0 && usage.ownerActiveLeases + 1 > limits.owner) {
    return "owner";
  }
  if (limits.org > 0 && usage.orgActiveLeases + 1 > limits.org) {
    return "org";
  }
  return null;
}

export interface CostLimitRejection {
  reason: "active_lease_limit" | "monthly_budget" | "price_unverifiable";
  message: string;
}

export function enforceCostLimitUsage(
  usage: CostLimitUsage,
  candidate: LeaseRecord,
  limits: CostLimits,
): string {
  return costLimitRejection(usage, candidate, limits)?.message ?? "";
}

export function costLimitRejection(
  usage: CostLimitUsage,
  candidate: LeaseRecord,
  limits: CostLimits,
): CostLimitRejection | undefined {
  const activeLimits = activeLeaseLimitsForOwner(limits, candidate.owner);
  switch (activeLeaseLimitBlocker(usage, activeLimits)) {
    case "fleet":
      return {
        reason: "active_lease_limit",
        message: `fleet active lease limit exceeded: ${usage.activeLeases + 1}/${activeLimits.fleet}`,
      };
    case "owner":
      return {
        reason: "active_lease_limit",
        message: `active lease limit for owner exceeded: ${usage.ownerActiveLeases + 1}/${activeLimits.owner}`,
      };
    case "org":
      return {
        reason: "active_lease_limit",
        message: `active lease limit for org exceeded: ${usage.orgActiveLeases + 1}/${activeLimits.org}`,
      };
  }

  return budgetLimitRejection(usage, candidate, limits);
}

export function enforceBudgetLimitUsage(
  usage: CostLimitUsage,
  candidate: Pick<LeaseRecord, "maxEstimatedUSD" | "pricingFallback">,
  limits: CostLimits,
  existingReservationUSD?: number,
): string {
  return budgetLimitRejection(usage, candidate, limits, existingReservationUSD)?.message ?? "";
}

function budgetLimitRejection(
  usage: CostLimitUsage,
  candidate: Pick<LeaseRecord, "maxEstimatedUSD" | "pricingFallback">,
  limits: CostLimits,
  existingReservationUSD?: number,
): CostLimitRejection | undefined {
  const unbounded = fallbackLimit(candidate.pricingFallback)
    ? undefined
    : candidate.pricingFallback;
  if (
    (limits.maxMonthlyUSD > 0 && (unbounded || usage.pricingFallbacks?.fleet)) ||
    (limits.maxMonthlyUSDPerOwner > 0 && (unbounded || usage.pricingFallbacks?.owner)) ||
    (limits.maxMonthlyUSDPerOrg > 0 && (unbounded || usage.pricingFallbacks?.org))
  ) {
    if (unbounded) {
      return {
        reason: "price_unverifiable",
        message: `monthly budget cannot be verified: ${unbounded.message}; restore provider pricing or configure an explicit CRABBOX_COST_RATES_JSON rate`,
      };
    }
    const scope =
      limits.maxMonthlyUSD > 0 && usage.pricingFallbacks?.fleet
        ? "fleet"
        : limits.maxMonthlyUSDPerOwner > 0 && usage.pricingFallbacks?.owner
          ? "owner"
          : "org";
    const ids = usage.pricingFallbackLeaseIDs?.[scope] ?? [];
    const remaining = (usage.pricingFallbacks?.[scope] ?? 0) - ids.length;
    const commands = ids
      .map((id) => `crabbox usage resolve ${id} --cost <usd> --reason "<reason>"`)
      .join("; ");
    return {
      reason: "price_unverifiable",
      message: `monthly budget cannot be verified: existing committed cost uses a fallback after a failed provider quote; blocking leases: ${ids.join(", ")}${remaining > 0 ? ` and ${remaining} more` : ""}; running leases must end before resolving; an admin must resolve each lease: ${commands || 'crabbox usage resolve <lease-id> --cost <usd> --reason "<reason>"'} (or use --accept-estimate --reason "<reason>" instead of --cost <usd> --reason "<reason>")`,
    };
  }
  const headroom = (used: number, limit: number): string =>
    existingReservationUSD === undefined
      ? ""
      : `; remaining headroom ${formatUSD(Math.max(0, limit - used - existingReservationUSD))}`;

  if (overBudget(usage.committedUSD, candidate.maxEstimatedUSD, limits.maxMonthlyUSD)) {
    return {
      reason: "monthly_budget",
      message: `monthly budget exceeded: ${formatUSD(usage.committedUSD + candidate.maxEstimatedUSD)}/${formatUSD(limits.maxMonthlyUSD)}${headroom(usage.committedUSD, limits.maxMonthlyUSD)}`,
    };
  }
  if (
    overBudget(usage.ownerCommittedUSD, candidate.maxEstimatedUSD, limits.maxMonthlyUSDPerOwner)
  ) {
    return {
      reason: "monthly_budget",
      message: `monthly budget for owner exceeded: ${formatUSD(usage.ownerCommittedUSD + candidate.maxEstimatedUSD)}/${formatUSD(limits.maxMonthlyUSDPerOwner)}${headroom(usage.ownerCommittedUSD, limits.maxMonthlyUSDPerOwner)}`,
    };
  }
  if (overBudget(usage.orgCommittedUSD, candidate.maxEstimatedUSD, limits.maxMonthlyUSDPerOrg)) {
    return {
      reason: "monthly_budget",
      message: `monthly budget for org exceeded: ${formatUSD(usage.orgCommittedUSD + candidate.maxEstimatedUSD)}/${formatUSD(limits.maxMonthlyUSDPerOrg)}${headroom(usage.orgCommittedUSD, limits.maxMonthlyUSDPerOrg)}`,
    };
  }
  return undefined;
}

export function usageSummary(
  leases: Iterable<LeaseRecord>,
  filter: UsageFilter,
  now: Date,
): UsageSummary {
  const accumulator = createUsageSummary(filter, now);
  for (const lease of leases) accumulator.add(lease);
  return accumulator.finish();
}

export function createUsageSummary(filter: UsageFilter, now: Date) {
  const total = newAccumulator();
  const byOwner = new Map<string, UsageAccumulator>();
  const byOrg = new Map<string, UsageAccumulator>();
  const byProvider = new Map<string, UsageAccumulator>();
  const byServerType = new Map<string, UsageAccumulator>();
  const byMachine = new Map<string, UsageAccumulator>();
  const machineCPUSeconds = new Map<string, number>();
  const pricingFallbacks = new Map<string, NonNullable<UsageSummary["pricingFallbacks"]>[number]>();
  const add = (lease: LeaseRecord) => {
    if (isRegisteredLease(lease) || !leaseMatchesUsageFilter(lease, filter)) return;
    if (lease.pricingFallback && !finalAccountingResolution(lease)) {
      const key = JSON.stringify([lease.provider, lease.serverType, lease.pricingFallback.reason]);
      const entry = pricingFallbacks.get(key) ?? {
        reason: lease.pricingFallback.reason,
        message: lease.pricingFallback.message,
        provider: lease.provider,
        serverType: lease.serverType,
        leases: 0,
      };
      entry.leases++;
      pricingFallbacks.set(key, entry);
    }
    const item = leaseUsage(lease, now);
    addUsage(total, item);
    addUsage(mapAccumulator(byOwner, lease.owner || "unknown"), item);
    addUsage(mapAccumulator(byOrg, lease.org || "unknown"), item);
    addUsage(mapAccumulator(byProvider, lease.provider), item);
    addUsage(mapAccumulator(byServerType, lease.serverType || "unknown"), item);
    if (lease.provider === "serve") {
      const machineID =
        lease.serve?.machineID ||
        (lease.cloudID?.includes("/") ? lease.cloudID.split("/")[0] : "") ||
        "unknown";
      addUsage(mapAccumulator(byMachine, machineID), item);
      const cpus = lease.serve?.cpus ?? 0;
      machineCPUSeconds.set(
        machineID,
        (machineCPUSeconds.get(machineID) ?? 0) +
          item.runtimeSeconds * (Number.isFinite(cpus) && cpus > 0 ? cpus : 0),
      );
    }
  };
  const finish = (): UsageSummary => {
    const summary: UsageSummary = {
      month: filter.month,
      scope: filter.scope,
      ...finalize(total),
      byOwner: finalizeGroups(byOwner),
      byOrg: finalizeGroups(byOrg).map((group) => ({
        ...group,
        key: orgLabelForDisplay(group.key),
      })),
      byProvider: finalizeGroups(byProvider),
      byServerType: finalizeGroups(byServerType),
      byMachine: finalizeGroups(byMachine).map((group) => ({
        ...group,
        cpuSeconds: machineCPUSeconds.get(group.key) ?? 0,
      })),
    };
    if (filter.owner) {
      summary.owner = filter.owner;
    }
    if (filter.org) {
      summary.org = orgLabelForDisplay(filter.org);
    }
    if (pricingFallbacks.size) summary.pricingFallbacks = [...pricingFallbacks.values()];
    return summary;
  };
  return { add, finish };
}

function hourlyRateUSD(
  env: Pick<Env, "CRABBOX_COST_RATES_JSON">,
  provider: Provider,
  serverType: string,
  providerHourlyUSD?: number,
): number {
  const key = `${provider}:${serverType}`;
  const override = rateOverrides(env)[key];
  if (override !== undefined && Number.isFinite(override) && override > 0) {
    return override;
  }
  if (
    providerHourlyUSD !== undefined &&
    Number.isFinite(providerHourlyUSD) &&
    providerHourlyUSD > 0
  ) {
    return providerHourlyUSD;
  }
  return defaultHourlyUSD[key] ?? (provider === "aws" ? 3 : 0.5);
}

function rateOverrides(env: Pick<Env, "CRABBOX_COST_RATES_JSON">): Record<string, number> {
  if (!env.CRABBOX_COST_RATES_JSON) {
    return {};
  }
  try {
    const parsed = JSON.parse(env.CRABBOX_COST_RATES_JSON) as Record<string, unknown>;
    return Object.fromEntries(
      Object.entries(parsed)
        .map(([key, value]) => [key, typeof value === "number" ? value : Number(value)] as const)
        .filter(([, value]) => Number.isFinite(value) && value > 0),
    );
  } catch {
    return {};
  }
}

function leaseMatchesUsageFilter(lease: LeaseRecord, filter: UsageFilter): boolean {
  if (monthKey(new Date(lease.createdAt)) !== filter.month) {
    return false;
  }
  if (filter.scope === "user") {
    return (
      (!filter.owner || lease.owner === filter.owner) &&
      (!filter.org || orgMatchesForFilter(lease.org, filter.org))
    );
  }
  if (filter.scope === "org") {
    return !filter.org || orgMatchesForFilter(lease.org, filter.org);
  }
  return true;
}

export function leaseReservesBudget(lease: LeaseRecord): boolean {
  if (leaseIsLive(lease) || lifetimeOwnsCompute(lease)) return true;
  // Failed or canceled provisioning can still own an unresolved provider resource.
  if (lease.provisioningResourceMayExist && !lease.cleanupCompletedAt) return true;
  // Releasing access queues deletion. The resource can still run through cleanup retries.
  const pendingDeletion = lease.state === "released" && lease.releaseDeletesServer === true;
  const stopped = lease.lifetimePolicy?.compute
    ? lease.lifetimePolicy.compute.state === "stopped"
    : Boolean(lease.lifetimePolicy?.stoppedAt);
  return Boolean(
    (lease.releaseDeletesServer === false || pendingDeletion) &&
    !lease.cleanupCompletedAt &&
    (lease.cloudID || lease.serverID || lease.providerResourceID) &&
    !stopped,
  );
}

export function leaseCostCanSettle(lease: LeaseRecord): boolean {
  if (leaseReservesBudget(lease)) return false;
  // A queued deletion does not prove that a capped machine has stopped billing.
  return (
    !fallbackLimit(lease.pricingFallback) ||
    !provisionedCompute(lease) ||
    leaseProviderCleanupConfirmed(lease)
  );
}

function finalAccountingResolution(lease: LeaseRecord) {
  return lease.accountingResolutions?.length && leaseCostCanSettle(lease)
    ? lease.accountingResolutions.at(-1)
    : undefined;
}

function provisionedCompute(lease: LeaseRecord): boolean {
  return Boolean(
    lease.cloudID || lease.serverID || lease.providerResourceID || lease.lifetimePolicy?.compute,
  );
}

export function leaseUsage(lease: LeaseRecord, now: Date): UsageAccumulator {
  const live = leaseIsLive(lease) || lifetimeOwnsCompute(lease);
  const created = parseTime(lease.createdAt, now);
  // Legacy terminal rows may lack endedAt. Their last persisted observation,
  // rather than query time, bounds runtime until lifecycle evidence is available.
  const ended = parseTime(
    lease.endedAt || lease.releasedAt || lease.cleanupCompletedAt || lease.updatedAt,
    created,
  );
  const stopped = parseTime(lease.lifetimePolicy?.stoppedAt ?? "", ended);
  const stop = live ? now : stopped;
  const neverAllocated = !live && !lease.cloudID && lease.provisioningResourceMayExist === false;
  const runtimeSeconds = Math.max(
    0,
    Math.trunc(
      (lifetimeRuntimeMs(lease, stop.getTime()) ??
        (neverAllocated ? 0 : stop.getTime() - created.getTime())) / 1000,
    ),
  );
  const estimatedUSD = roundUSD((runtimeSeconds / 3600) * (lease.estimatedHourlyUSD || 0));
  const reservedUSD = roundUSD(lease.maxEstimatedUSD ?? estimatedUSD);
  // Failed admissions have timestamps and a reservation but no billable resource.
  let committedUSD = finalAccountingResolution(lease)?.amountUSD;
  if (committedUSD === undefined) {
    const reserved = leaseReservesBudget(lease);
    const cap = fallbackLimit(lease.pricingFallback);
    if (cap && (reserved || provisionedCompute(lease))) {
      // A delayed cleanup can outlast the reserved term. Charge through confirmation.
      const through = parseTime(lease.cleanupCompletedAt ?? "", now);
      const seconds = Math.ceil((through.getTime() - created.getTime()) / 1000);
      committedUSD = Math.max(reservedUSD, leaseReservationUSD(seconds, cap));
    } else {
      committedUSD = reserved
        ? reservedUSD
        : provisionedCompute(lease)
          ? Math.min(reservedUSD, estimatedUSD)
          : 0;
    }
  }
  return {
    leases: 1,
    activeLeases: live ? 1 : 0,
    runtimeSeconds,
    estimatedUSD,
    reservedUSD,
    committedUSD,
  };
}

function mapAccumulator(map: Map<string, UsageAccumulator>, key: string): UsageAccumulator {
  const existing = map.get(key);
  if (existing) {
    return existing;
  }
  const next = newAccumulator();
  map.set(key, next);
  return next;
}

function newAccumulator(): UsageAccumulator {
  return {
    leases: 0,
    activeLeases: 0,
    runtimeSeconds: 0,
    estimatedUSD: 0,
    reservedUSD: 0,
    committedUSD: 0,
  };
}

function addUsage(total: UsageAccumulator, item: UsageAccumulator): void {
  total.leases += item.leases;
  total.activeLeases += item.activeLeases;
  total.runtimeSeconds += item.runtimeSeconds;
  total.estimatedUSD = roundUSD(total.estimatedUSD + item.estimatedUSD);
  total.reservedUSD = roundUSD(total.reservedUSD + item.reservedUSD);
  total.committedUSD = roundUSD(total.committedUSD + item.committedUSD);
}

function finalize(group: UsageAccumulator): UsageAccumulator {
  return {
    leases: group.leases,
    activeLeases: group.activeLeases,
    runtimeSeconds: group.runtimeSeconds,
    estimatedUSD: roundUSD(group.estimatedUSD),
    reservedUSD: roundUSD(group.reservedUSD),
    committedUSD: roundUSD(group.committedUSD),
  };
}

function finalizeGroups(groups: Map<string, UsageAccumulator>): UsageGroup[] {
  return [...groups.entries()]
    .map(([key, value]) => ({ key, ...finalize(value) }))
    .toSorted((a, b) => b.reservedUSD - a.reservedUSD || a.key.localeCompare(b.key));
}

function envInt(value: string | undefined): number {
  const parsed = Number.parseInt(value ?? "", 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

function envFloat(value: string | undefined): number {
  const parsed = Number.parseFloat(value ?? "");
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

function envList(value: string | undefined): string[] {
  return (value ?? "")
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean);
}

export function activeLeaseLimitsForOwner(limits: CostLimits, owner: string) {
  const capacityAdmin =
    limits.maxActiveLeasesPerCapacityAdmin > 0 &&
    limits.capacityAdminOwners.includes(owner.toLowerCase());
  const sharedOverride =
    capacityAdmin && limits.sharedCapacityOverrideOwners.includes(owner.toLowerCase());
  return {
    fleet: sharedOverride ? 0 : limits.maxActiveLeases,
    owner:
      (Object.hasOwn(limits.ownerActiveLeaseOverrides ?? {}, owner)
        ? limits.ownerActiveLeaseOverrides?.[owner]
        : undefined) ??
      (capacityAdmin
        ? Math.max(limits.maxActiveLeasesPerOwner, limits.maxActiveLeasesPerCapacityAdmin)
        : limits.maxActiveLeasesPerOwner),
    org: sharedOverride ? 0 : limits.maxActiveLeasesPerOrg,
  };
}

function overBudget(committed: number, reservation: number, limit: number): boolean {
  if (!(limit > 0) || !Number.isFinite(limit)) return false;
  if (!Number.isFinite(committed) || !Number.isFinite(reservation)) return true;
  // Compare the decimal amounts without rounding a fractional cap or adding binary floats.
  const [used, usedScale] = decimalRatio(committed);
  const [cost, costScale] = decimalRatio(reservation);
  const [cap, capScale] = decimalRatio(limit);
  return (used * costScale + cost * usedScale) * capScale > cap * usedScale * costScale;
}

function parseTime(value: string, fallback: Date): Date {
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) ? new Date(parsed) : fallback;
}

export function monthKey(date: Date): string {
  return date.toISOString().slice(0, 7);
}

function roundUSD(value: number): number {
  return Math.round(value * 100) / 100;
}

function formatUSD(value: number): string {
  return `$${value.toFixed(2)}`;
}

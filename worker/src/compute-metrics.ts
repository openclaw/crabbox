import type { OwnerCapacity } from "./usage";

// Names are constants. Neither adapter input nor user identities become labels.
export function gauges(values: Record<string, number>): Response {
  const lines = Object.entries(values).flatMap(([name, value]) => [
    `# TYPE crabbox_${name} gauge`,
    `crabbox_${name} ${value}`,
  ]);
  return new Response(lines.join("\n") + "\n", {
    headers: {
      "content-type": "text/plain; version=0.0.4; charset=utf-8",
      "cache-control": "private, no-store",
    },
  });
}

export function ownerMetrics(capacity: OwnerCapacity): Response {
  return gauges({
    owner_active_leases: capacity.activeLeases,
    owner_lease_limit: capacity.effectiveLimit,
    owner_admissible: Number(capacity.admissible),
    owner_observed_timestamp_seconds: Date.parse(capacity.observedAt) / 1000,
  });
}

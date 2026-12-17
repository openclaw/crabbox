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

const capacityKeys = [
  "workers",
  "fresh",
  "paused",
  "slots",
  "assigned",
  "cores",
  "memoryBytes",
] as const;
type Capacity = Record<(typeof capacityKeys)[number], number>;
type Sample = { sequence: number; observedAt: number; receivedAt: number; capacity: Capacity };

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function count(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

// A socket is a reporting generation. No queue, history or state writes on the lease path.
export class PoolSamples {
  private readonly latest = new WeakMap<object, Sample>();

  accept(socket: object, input: unknown, now: number): boolean {
    if (
      !record(input) ||
      Object.keys(input).length !== 5 ||
      input["type"] !== "telemetry.snapshot" ||
      input["version"] !== 1
    )
      return false;
    const { sequence, observedAt, capacity } = input;
    if (
      !count(sequence) ||
      !sequence ||
      !count(observedAt) ||
      observedAt > now + 5 ||
      now - observedAt > 90 ||
      !record(capacity)
    )
      return false;
    if (
      Object.keys(capacity).length !== capacityKeys.length ||
      !capacityKeys.every((key) => count(capacity[key]))
    )
      return false;
    const values = capacity as Capacity;
    if (values.fresh > values.workers || values.paused > values.workers) return false;
    const prior = this.latest.get(socket);
    if (prior && (sequence <= prior.sequence || observedAt <= prior.observedAt)) return false;
    this.latest.set(socket, { sequence, observedAt, receivedAt: now, capacity: values });
    return true;
  }

  render(socket: object | undefined, now: number): Response {
    const sample = socket && this.latest.get(socket);
    const fresh = sample && now - sample.observedAt <= 90 && now - sample.receivedAt <= 90;
    const values: Record<string, number> = {
      adapter_connected: Number(Boolean(socket)),
      pool_snapshot_fresh: Number(Boolean(fresh)),
    };
    if (sample) values["pool_snapshot_timestamp_seconds"] = sample.observedAt;
    if (sample && fresh) {
      const c = sample.capacity;
      Object.assign(values, {
        pool_workers: c.workers,
        pool_workers_fresh: c.fresh,
        pool_workers_paused: c.paused,
        pool_slots: c.slots,
        pool_assigned_vms: c.assigned,
        pool_cpu_cores: c.cores,
        pool_memory_bytes: c.memoryBytes,
      });
    }
    return gauges(values);
  }
}

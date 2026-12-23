import { expect, it } from "vitest";

import { PoolSamples } from "../src/compute-metrics";

const message = {
  type: "telemetry.snapshot",
  version: 1,
  sequence: 1,
  observedAt: 1000,
  capacity: {
    workers: 4,
    fresh: 3,
    paused: 1,
    slots: 8,
    assigned: 0,
    cores: 32,
    memoryBytes: 65536,
  },
};

it("expires readings independently of connection health and socket replacement", async () => {
  const pool = new PoolSamples(),
    socket = {};
  expect(pool.accept(socket, message, 1000)).toBe(true);
  expect(await pool.render(socket, 1090).text()).toContain("crabbox_pool_assigned_vms 0");
  expect(await pool.render(socket, 1091).text()).not.toContain("assigned_vms");
  expect(await pool.render({}, 1001).text()).not.toContain("pool_workers");
  expect(await pool.render(undefined, 1001).text()).toContain("crabbox_adapter_connected 0");
  expect(pool.accept(socket, { ...message, observedAt: 1001 }, 1001)).toBe(false);
  expect(pool.accept(socket, { ...message, sequence: 2 }, 1001)).toBe(false);
  expect(pool.accept(socket, { ...message, sequence: 2, observedAt: 1001 }, 1001)).toBe(true);
});

it("rejects mixed RPCs, unknown fields, malformed counts, stale and future data", () => {
  const pool = new PoolSamples();
  for (const change of [
    { id: "rpc" },
    { version: 2 },
    { observedAt: 909 },
    { observedAt: 1006 },
    { sequence: 0 },
    ...[
      { fresh: 5 },
      { assigned: -1 },
      { cores: 0.1 },
      { memoryBytes: Infinity },
      { identity: "untrusted" },
      { paused: "0" },
    ].map((fields) => ({ capacity: { ...message.capacity, ...fields } })),
  ]) {
    expect(pool.accept({}, { ...message, ...change }, 1000)).toBe(false);
  }
});

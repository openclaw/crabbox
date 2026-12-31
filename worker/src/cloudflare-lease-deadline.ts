export type LeaseDeadline = { at: number; reason: "ttl_expired" | "idle_timeout" };

type LeaseDeadlineSource = {
  createdAt: string;
  lastTouchedAt: string;
  ttlSeconds?: number;
  idleTimeoutSeconds?: number;
  activeExecutions?: number;
};

export function leaseDeadline(meta: LeaseDeadlineSource): LeaseDeadline | undefined {
  const createdAt = Date.parse(meta.createdAt);
  const lastTouchedAt = Date.parse(meta.lastTouchedAt);
  let deadline: LeaseDeadline | undefined;
  if (Number.isFinite(createdAt) && meta.ttlSeconds !== undefined) {
    deadline = { at: createdAt + meta.ttlSeconds * 1000, reason: "ttl_expired" };
  }
  if (
    (meta.activeExecutions ?? 0) === 0 &&
    Number.isFinite(lastTouchedAt) &&
    meta.idleTimeoutSeconds !== undefined
  ) {
    const at = lastTouchedAt + meta.idleTimeoutSeconds * 1000;
    if (!deadline || at < deadline.at) return { at, reason: "idle_timeout" };
  }
  return deadline;
}

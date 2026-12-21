export type CoordinatorFailureKind = "overloaded" | "unavailable" | "internal_error";

function failureKind(
  message: string,
  overloaded: boolean,
  retryable: boolean,
): CoordinatorFailureKind {
  if (overloaded || /Durable Object is overloaded/i.test(message)) {
    return "overloaded";
  }
  if (
    retryable ||
    /Durable Object.*\b(reset|exceeded)\b/i.test(message) ||
    /Internal error in Durable Object storage/i.test(message) ||
    /Network connection lost/i.test(message) ||
    /Durable Object storage operation exceeded timeout/i.test(message)
  ) {
    return "unavailable";
  }
  return "internal_error";
}

export function coordinatorFailureMetadata(error: unknown) {
  try {
    const details = error !== null && typeof error === "object" ? error : {};
    const message = "message" in details ? details.message : error;
    const retryable = "retryable" in details && details.retryable === true;
    const overloaded = "overloaded" in details && details.overloaded === true;
    const remote = "remote" in details && details.remote === true;
    return {
      kind: failureKind(typeof message === "string" ? message : "", overloaded, retryable),
      retryable,
      overloaded,
      remote,
    };
  } catch {
    return { kind: "internal_error" as const, retryable: false, overloaded: false, remote: false };
  }
}

import { coordinatorFailureMetadata, type CoordinatorFailureKind } from "./coordinator-failure";
import { json } from "./http";

const requestMethods = new Set(["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"]);

const storageFailures = new WeakSet<object>();

export function recordDurableObjectStorageFailure(error: unknown): void {
  if (error !== null && typeof error === "object") storageFailures.add(error);
}

export function isDurableObjectStorageFailure(error: unknown): boolean {
  return error !== null && typeof error === "object" && storageFailures.has(error);
}

export function logDurableObjectFailure(
  error: unknown,
  context: "dispatch" | "scheduled" | "storage" | "run_event_buffer",
  method: string,
): CoordinatorFailureKind {
  const metadata = coordinatorFailureMetadata(error);
  if (context === "storage" && metadata.kind === "internal_error") return metadata.kind;
  console.error(
    JSON.stringify({
      event: "coordinator.durable_object_failure",
      context,
      method: requestMethods.has(method) ? method : "OTHER",
      ...metadata,
    }),
  );
  return metadata.kind;
}

export function durableObjectFailureResponse(kind: CoordinatorFailureKind): Response {
  const headers = new Headers({ "cache-control": "no-store" });
  if (kind === "internal_error") {
    return json({ error: "coordinator_internal_error" }, { status: 500, headers });
  }
  const overloaded = kind === "overloaded";
  headers.set("retry-after", overloaded ? "5" : "2");
  return json(
    {
      error: overloaded ? "coordinator_overloaded" : "coordinator_unavailable",
      message: overloaded
        ? "The coordinator is overloaded. Please retry shortly."
        : "The coordinator is temporarily unavailable. Please retry shortly.",
      retryable: true,
    },
    { status: 503, headers },
  );
}

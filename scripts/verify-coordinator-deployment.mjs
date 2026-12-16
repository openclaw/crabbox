import { setTimeout as sleepFor } from "node:timers/promises";
import { policyDigest, readCoordinatorPolicySnapshot } from "./verify-coordinator-lease-policy.mjs";

// Only the anonymous health poll retries these errors. Never include a
// transport error's raw message or a response body in workflow output.
class TransientRequestError extends Error {}

const runtimeAdapterCredentialBindings = [
  "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
  "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN",
  "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID",
];

function requestFailure(label, signal, error, fallback) {
  if (signal.aborted || error?.name === "TimeoutError")
    return new TransientRequestError(`${label} request timed out.`);
  if (
    ["ECONNRESET", "ETIMEDOUT", "EAI_AGAIN", "UND_ERR_SOCKET", "UND_ERR_CONNECT_TIMEOUT"].includes(
      error?.cause?.code ?? error?.code,
    )
  )
    return new TransientRequestError(`${label} connection interrupted.`);
  return new Error(`${label} ${fallback}`);
}

// Keep the API token on Cloudflare's API origin; the public health request is anonymous.
export async function verifyCoordinatorDeployment({
  accountId,
  apiToken,
  sha,
  expectedPolicySHA256,
  expectRuntimeAdapterCleared = false,
  fetchImpl = fetch,
  // A busy Fleet can stay on the previous code for five minutes.
  timeoutMs = 420_000,
  pollIntervalMs = 5_000,
  now = () => performance.now(),
  sleep = sleepFor,
}) {
  if (!/^[a-f0-9]{32}$/.test(accountId ?? "") || !apiToken) {
    throw new Error("Set CLOUDFLARE_ACCOUNT_ID and CLOUDFLARE_API_TOKEN before verification.");
  }
  if (!/^[a-f0-9]{40}$/.test(sha ?? "")) {
    throw new Error("GITHUB_SHA must be the full commit SHA deployed to the coordinator.");
  }
  if (expectedPolicySHA256 !== undefined && !/^[a-f0-9]{64}$/.test(expectedPolicySHA256))
    throw new Error("Expected lease policy digest is missing or invalid; verification stopped.");
  if (
    !Number.isFinite(timeoutMs) ||
    timeoutMs < 0 ||
    !Number.isFinite(pollIntervalMs) ||
    pollIntervalMs <= 0
  ) {
    throw new Error("Health timeout must be non-negative and poll interval must be positive.");
  }
  const deploymentsURL = `https://api.cloudflare.com/client/v4/accounts/${accountId}/workers/scripts/crabbox-coordinator/deployments`;
  async function readJSON(url, label, headers = {}, requestTimeoutMs = 10_000) {
    const signal = AbortSignal.timeout(requestTimeoutMs);
    let response;
    try {
      response = await fetchImpl(url, {
        headers,
        redirect: "error",
        cache: "no-store",
        signal,
      });
    } catch (error) {
      throw requestFailure(
        label,
        signal,
        error,
        "request failed; check connectivity and retry verification.",
      );
    }
    if (!response.ok) {
      const Failure = [408, 502, 503, 504].includes(response.status)
        ? TransientRequestError
        : Error;
      throw new Failure(`${label} request failed (HTTP ${response.status}).`);
    }
    try {
      return await response.json();
    } catch (error) {
      throw requestFailure(label, signal, error, "returned invalid JSON.");
    }
  }
  async function activeDeployment() {
    const data = await readJSON(deploymentsURL, "Cloudflare deployments", {
      authorization: `Bearer ${apiToken}`,
    });
    // The deployments API returns the latest deployment actively serving traffic first.
    const deployment = data?.success === true ? data.result?.deployments?.[0] : undefined;
    const versions = deployment?.versions;
    if (
      typeof deployment?.id !== "string" ||
      !deployment.id ||
      !Array.isArray(versions) ||
      versions.length !== 1 ||
      versions[0]?.percentage !== 100 ||
      typeof versions[0]?.version_id !== "string" ||
      !versions[0].version_id
    ) {
      throw new Error(
        "Expected one active coordinator version at 100%; inspect Cloudflare deployments.",
      );
    }
    return { deploymentId: deployment.id, versionId: versions[0].version_id };
  }

  const before = await activeDeployment();
  const deadline = now() + timeoutMs;
  let health;
  let lastFailure;
  let confirmed = false;
  function lastVersion() {
    const redact = (value) =>
      typeof value === "string" ? value.replaceAll(apiToken, "[redacted]") : null;
    const describe = (version) => ({ id: redact(version?.id), tag: redact(version?.tag) });
    return JSON.stringify({
      worker: describe(health?.version),
      fleet: describe(health?.fleetVersion),
    });
  }
  while (true) {
    try {
      // oxlint-disable-next-line eslint/no-await-in-loop -- each health poll observes the current serving version.
      health = await readJSON(
        `https://crabbox.openclaw.ai/v1/health?deployment=${sha}`,
        "Coordinator health",
        {},
        Math.max(1, Math.min(10_000, Math.ceil(deadline - now()))),
      );
      lastFailure = undefined;
    } catch (error) {
      if (!(error instanceof TransientRequestError)) {
        throw new Error(`${error.message} Last reported version: ${lastVersion()}.`, {
          cause: error,
        });
      }
      lastFailure = error;
    }
    confirmed =
      !lastFailure &&
      health?.ok === true &&
      health.service === "crabbox-coordinator" &&
      health.version?.id === before.versionId &&
      health.version?.tag === sha &&
      health.fleetVersion?.id === before.versionId &&
      health.fleetVersion?.tag === sha;
    if (confirmed) break;
    const remaining = deadline - now();
    if (remaining <= 0) break;
    // oxlint-disable-next-line eslint/no-await-in-loop -- bound sequential polling by the remaining deadline.
    await sleep(Math.min(pollIntervalMs, remaining));
    if (now() >= deadline) break;
  }
  if (!confirmed) {
    throw new Error(
      (lastFailure ? lastFailure.message + " " : "") +
        `Coordinator health did not confirm the active version and requested commit on both Worker and Fleet within ${timeoutMs}ms; last reported version: ${lastVersion()}; inspect the route and deployment.`,
    );
  }
  if (expectedPolicySHA256 !== undefined || expectRuntimeAdapterCleared) {
    const policy = await readCoordinatorPolicySnapshot(
      { accountId, apiToken, fetchImpl },
      expectRuntimeAdapterCleared ? runtimeAdapterCredentialBindings : [],
    );
    if (
      policy.deploymentId !== before.deploymentId ||
      policy.versionId !== before.versionId ||
      (expectedPolicySHA256 !== undefined && policyDigest(policy.document) !== expectedPolicySHA256)
    )
      throw new Error(
        "Deployed lease policy or serving version changed; investigate production before retrying.",
      );
  }
  // Reject a concurrent rollout instead of reporting success for a superseded version.
  const after = await activeDeployment();
  if (after.deploymentId !== before.deploymentId || after.versionId !== before.versionId) {
    throw new Error(
      "Coordinator deployment changed during verification; verify the current deployment again.",
    );
  }
  return { sha, ...after };
}

if (import.meta.main) {
  try {
    const proof = await verifyCoordinatorDeployment({
      accountId: process.env.CLOUDFLARE_ACCOUNT_ID,
      apiToken: process.env.CLOUDFLARE_API_TOKEN,
      sha: process.env.GITHUB_SHA,
      expectedPolicySHA256: process.env.CRABBOX_EXPECTED_LEASE_POLICY_SHA256,
      expectRuntimeAdapterCleared: process.env.CRABBOX_EXPECT_RUNTIME_ADAPTER_CLEARED === "true",
    });
    console.log(`Verified coordinator deployment: ${JSON.stringify(proof)}`);
  } catch (error) {
    console.error(`::error::${error.message}`);
    process.exitCode = 1;
  }
}

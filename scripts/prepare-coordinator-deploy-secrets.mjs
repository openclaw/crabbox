import fs from "node:fs";
import { policyReplacementOptions } from "./deploy-coordinator.mjs";

function fail(message) {
  console.error(`::error::${message}`);
  process.exit(1);
}

const snapshot = process.env.CRABBOX_DAYTONA_SNAPSHOT;
if (process.env.CLEAR_DAYTONA_SNAPSHOT === "true" && snapshot) {
  fail(
    "Remove CRABBOX_DAYTONA_SNAPSHOT from the coordinator GitHub environment before clearing the Worker binding.",
  );
}

const secrets = {};
for (const binding of ["CRABBOX_AWS_SHARED_IMAGE_ADMISSION", "CRABBOX_AZURE_SHARED_IMAGE_ADMISSION"]) {
  const raw = process.env[binding];
  if (!raw) continue;
  try {
    const { admissionPolicy } = await import("../worker/src/shared-image-attestation.ts");
    const policy = admissionPolicy(raw);
    if (!policy.records && !/^[0-9a-f]{32}$/.test(process.env.CRABBOX_SHARED_IMAGE_NAMESPACE_ID ?? ""))
      fail("Select the private namespace before enabling the shared image reader.");
    secrets[binding] = JSON.stringify(policy);
  } catch {
    fail("Shared image admission requires a valid private reader policy.");
  }
}
const bundle = process.env.CRABBOX_ARTIFACTS_CREDENTIALS_JSON;
if (bundle) {
  const invalidBundle =
    "CRABBOX_ARTIFACTS_CREDENTIALS_JSON must be a JSON object containing exactly CRABBOX_ARTIFACTS_ACCESS_KEY_ID and CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY as nonempty strings.";
  let credentials;
  try {
    credentials = JSON.parse(bundle);
  } catch {
    fail(invalidBundle);
  }
  const keys = ["CRABBOX_ARTIFACTS_ACCESS_KEY_ID", "CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY"];
  if (
    credentials === null ||
    typeof credentials !== "object" ||
    Array.isArray(credentials) ||
    Object.keys(credentials).length !== keys.length ||
    !keys.every((key) => typeof credentials[key] === "string" && credentials[key].trim().length > 0)
  ) {
    fail(invalidBundle);
  }
  for (const key of keys) secrets[key] = credentials[key];
}

const adapterBundle = process.env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON;
if (process.env.DISABLE_SCOPED_RUNTIME_ADAPTER === "true") {
  if (adapterBundle) {
    fail(
      "Remove CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON from the coordinator GitHub environment before disabling the scoped adapter.",
    );
  }
  try {
    const replacement = policyReplacementOptions();
    if (
      replacement.acknowledgeReplacement ||
      replacement.replacementOverrides ||
      replacement.expectedLivePolicySHA256 ||
      process.env.CLEAR_DAYTONA_SNAPSHOT === "true"
    ) {
      fail("Dispatch runtime adapter revocation separately from other production changes.");
    }
  } catch (error) {
    fail(error.message);
  }
}
if (adapterBundle) {
  const invalidAdapter =
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_JSON requires the connector token, adapter ID, runtime owner and runtime organization, with only an optional distinct lifecycle token, in their supported formats.";
  let adapter;
  try {
    adapter = JSON.parse(adapterBundle);
  } catch {
    fail(invalidAdapter);
  }
  const requiredKeys = [
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN",
    "CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID",
    "CRABBOX_RUNTIME_ADAPTER_OWNER",
    "CRABBOX_RUNTIME_ADAPTER_ORG",
  ];
  const lifecycleKey = "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN";
  const allowedKeys = [...requiredKeys, lifecycleKey];
  if (
    adapter === null ||
    typeof adapter !== "object" ||
    Array.isArray(adapter) ||
    Object.keys(adapter).some((key) => !allowedKeys.includes(key)) ||
    !requiredKeys.every((key) => typeof adapter[key] === "string") ||
    !/^[a-f0-9]{64}$/.test(adapter.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN) ||
    !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(adapter.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID) ||
    !validIdentity(adapter.CRABBOX_RUNTIME_ADAPTER_OWNER, 254) ||
    !validIdentity(adapter.CRABBOX_RUNTIME_ADAPTER_ORG, 63) ||
    (Object.hasOwn(adapter, lifecycleKey) &&
      (typeof adapter[lifecycleKey] !== "string" ||
        !/^[a-f0-9]{64}$/.test(adapter[lifecycleKey]) ||
        adapter[lifecycleKey] === adapter.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN))
  ) {
    fail(invalidAdapter);
  }
  for (const key of Object.keys(adapter)) secrets[key] = adapter[key];
}
const requesterBinding = "CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON";
const requesterInput = process.env[requesterBinding];
if (requesterInput) {
  const invalidRequester =
    "CRABBOX_RUNTIME_ADAPTER_REQUESTER_JSON requires exactly adapterID, githubAccountID and githubOrg in their supported formats.";
  let requester;
  try {
    requester = JSON.parse(requesterInput);
  } catch {
    fail(invalidRequester);
  }
  if (
    !requester ||
    typeof requester !== "object" ||
    Array.isArray(requester) ||
    Object.keys(requester).length !== 3 ||
    typeof requester.adapterID !== "string" ||
    !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(requester.adapterID) ||
    !Number.isSafeInteger(requester.githubAccountID) ||
    requester.githubAccountID <= 0 ||
    typeof requester.githubOrg !== "string" ||
    !/^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?$/.test(requester.githubOrg)
  ) {
    fail(invalidRequester);
  }
  if (
    adapterBundle &&
    (requester.adapterID !== secrets.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID ||
      !Object.hasOwn(secrets, "CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN"))
  ) {
    fail("The requester adapter must match the scoped connector and have a scoped lifecycle credential.");
  }
  secrets[requesterBinding] = JSON.stringify({
    adapterID: requester.adapterID,
    githubAccountID: requester.githubAccountID,
    githubOrg: requester.githubOrg,
  });
}
const metricsBinding = "CRABBOX_POOL_METRICS_ACCESS_JSON";
const metricsGrant = process.env[metricsBinding];
if (metricsGrant === "disabled" || (metricsGrant && process.env.DISABLE_SCOPED_RUNTIME_ADAPTER === "true")) {
  secrets[metricsBinding] = "disabled";
} else if (metricsGrant) {
  const invalid = "Pool metrics require a dedicated Access app and an exact scoped connector binding.";
  let grant;
  try {
    grant = JSON.parse(metricsGrant);
  } catch {
    fail(invalid);
  }
  if (!grant || typeof grant !== "object" || Array.isArray(grant)) fail(invalid);
  const { teamDomain, audience, clientID, adapterID } = grant;
  const owner = secrets.CRABBOX_RUNTIME_ADAPTER_OWNER;
  const org = secrets.CRABBOX_RUNTIME_ADAPTER_ORG;
  const managed = grant.bindToConnector === true;
  if (
    Object.keys(grant).length !== (managed ? 5 : 6) ||
    typeof teamDomain !== "string" || !/^[a-z0-9-]+[.]cloudflareaccess[.]com$/.test(teamDomain) ||
    ![audience, clientID].every((v) => typeof v === "string" && /^[a-zA-Z0-9._-]{1,256}$/.test(v)) ||
    !adapterBundle ||
    adapterID !== secrets.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_ID ||
    (!managed && (grant.owner !== owner || grant.org !== org))
  ) fail(invalid);
  // The Worker always verifies a complete identity, including for managed grants.
  secrets[metricsBinding] = JSON.stringify({ teamDomain, audience, clientID, adapterID, owner, org });
}
if (["true", "false"].includes(process.env.CRABBOX_OWNER_METRICS)) {
  secrets.CRABBOX_OWNER_METRICS = process.env.CRABBOX_OWNER_METRICS;
}
if (snapshot) secrets.CRABBOX_DAYTONA_SNAPSHOT = snapshot;

if (Object.keys(secrets).length > 0) {
  try {
    // The deploy owner precreates this file and owns cleanup on every exit path.
    const fd = fs.openSync(process.env.SECRETS_FILE, "r+");
    try {
      fs.fchmodSync(fd, 0o600);
      fs.writeFileSync(fd, JSON.stringify(secrets));
    } finally {
      fs.closeSync(fd);
    }
  } catch {
    fail("Unable to prepare coordinator deploy secrets file.");
  }
}

// Match the runtime's explicit service owner and organization domain. Do not
// trim or normalize identity: changing it can move workspace/adapter ownership.
function validIdentity(value, maximum) {
  return (
    value.length > 0 &&
    value.length <= maximum &&
    value === value.trim() &&
    !/[^\x20-\x7e]/.test(value)
  );
}

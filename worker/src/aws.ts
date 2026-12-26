import { XMLParser, XMLValidator } from "fast-xml-parser";

import {
  lookupAWSLegacyAllocation,
  lookupAWSOriginalRootDisk,
  type AWSOriginalRootEvidence,
  type AWSLegacyAllocationEvidence,
} from "./aws-cleanup-recovery";
import {
  FixedAWSFetchClient,
  RefreshingAWSFetchClient,
  resolvedAWSCredentials,
  type AWSFetchClient,
  type ResolvedAWSCredentials,
} from "./aws-fetch-client";
import {
  createAWSProvisioningDiagnostics,
  type AWSProvisioningDiagnostics,
} from "./aws-provisioning-diagnostics";
import type {
  AWSQualificationRequest,
  AWSQualificationService,
  AWSQualificationTransportBinding,
} from "./aws-qualification-contract";
import { requireAWSRegion, sanitizeAWSRegion } from "./aws-region";
import type { AWSVPCCache } from "./aws-vpc-cache";
import { awsRunInstancesUserData } from "./bootstrap";
import {
  awsPromotedAMIConfigKey,
  awsInstanceTypeCandidatesForTargetClass,
  awsInstanceTypeIsBareMetal,
  awsInstanceTypeProvidesLinuxKVM,
  awsNestedVirtualizationFallbackInstanceType,
  concreteStoredServerType,
  isCanonicalProviderClass,
  uniqueProviderMachineCandidates,
  sshPorts,
  validatedAWSInstanceTypes,
  validatedCIDRs,
  workspaceProviderKeyPrefix,
  type LeaseConfig,
} from "./config";
import { creationEvent, observedRunning, measureCreationStep } from "./creation-events";
import { sha256Hex } from "./encoding";
import { hasImageRequirements } from "./image-capabilities";
import { osImageSpec } from "./os-image";
import {
  providerRequestSignal,
  providerRequestTimeoutMs,
  providerSleep,
  waitForProviderSignal,
  withProviderOperationDeadline,
} from "./provider-deadline";
import {
  leaseIDForProviderKey,
  providerKeyForLease,
  providerKeyOwnedByLease,
  sshPublicKeyIdentity,
} from "./provider-key";
import { leaseProviderLabels } from "./provider-labels";
import { withPricingDeadline } from "./provider-pricing";
import { ProvisioningAttemptHistory, type ReserveCandidate } from "./provisioning-attempts";
import { defaultRootGB } from "./root-disk";
import { leaseProviderName } from "./slug";
import type {
  AWSCredentialProvider,
  Env,
  ProviderFastSnapshotRestore,
  ProviderImage,
  ProviderCheckpointOwnership,
  LeaseImageIdentity,
  LeaseRecord,
  ProviderMachine,
  ProviderAccessTimingObserver,
  ProvisioningAttempt,
} from "./types";
import { cappedReservationUSD } from "./usage";

const awsUbuntuOwner = "099720109477";
const ec2Version = "2016-11-15";
const awsDescribeInstancesMaxPages = 100;
export const awsExactInstanceBatchSize = 200;
const stsVersion = "2011-06-15";
const awsSpotQuotaCode = "L-34B43A08";
const awsOnDemandQuotaCode = "L-1216C47A";
const awsSSHIngressDescription = "Crabbox SSH";
const awsRunInstancesOutcomeUncertain = "crabbox_aws_run_instances_outcome_uncertain";
type AWSInstanceLookup = { kind: "absent" } | { kind: "present"; server: ProviderMachine };
type AWSInstanceTypeInfo = {
  vcpus: number;
  memoryMiB: number;
  architectures: string[];
};
type AWSDescribeInstancesResult = {
  root: Record<string, unknown>;
  reservations: Record<string, unknown>[];
};

function malformedAWSDescribeInstances(detail: string): never {
  throw new AWSLeaseObservationError(`malformed AWS DescribeInstances response: ${detail}`);
}

export class AWSLeaseAuthorityError extends Error {
  override name = "AWSLeaseAuthorityError";
}

export class AWSLeaseObservationError extends Error {
  override name = "AWSLeaseObservationError";
}

const awsCapacityErrorMaxBytes = 64 * 1024;
const awsCapacityErrorReadTimeoutMs = 1_000;
const awsMacHostQuotaSpecs: Record<string, { quotaCode: string; quotaName: string }> = {
  mac1: { quotaCode: "L-A8448DC5", quotaName: "Running Dedicated mac1 Hosts" },
  mac2: { quotaCode: "L-5D8DADF5", quotaName: "Running Dedicated mac2 Hosts" },
  "mac2-m1ultra": {
    quotaCode: "L-AE4D744C",
    quotaName: "Running Dedicated mac2-m1ultra Hosts",
  },
  "mac2-m2": { quotaCode: "L-B90B5B66", quotaName: "Running Dedicated mac2-m2 Hosts" },
  "mac2-m2pro": {
    quotaCode: "L-14F120D1",
    quotaName: "Running Dedicated mac2-m2pro Hosts",
  },
  "mac-m3ultra": {
    quotaCode: "L-7108A7B5",
    quotaName: "Running Dedicated mac-m3ultra Hosts",
  },
  "mac-m4": { quotaCode: "L-2CBA8B92", quotaName: "Running Dedicated mac-m4 Hosts" },
  "mac-m4max": {
    quotaCode: "L-D82CB68A",
    quotaName: "Running Dedicated mac-m4max Hosts",
  },
  "mac-m4pro": {
    quotaCode: "L-6919FC30",
    quotaName: "Running Dedicated mac-m4pro Hosts",
  },
};
const snapshotDeleteBackoffMs = [1_000, 2_000, 4_000, 8_000, 15_000, 30_000];
const securityGroupVisibilityBackoffMs = [100, 200, 400, 800, 1_600, 3_200];
const awsInstanceVisibilityBackoffMs = [1_000, 2_000, 4_000, 8_000, 15_000, 30_000];
// Leave room below Workers' six-connection limit for concurrent quota discovery.
const awsIngressBatchSize = 4;

export class AWSQueryError extends Error {
  retryAfter?: string | undefined;
  constructor(
    readonly action: string,
    readonly status: number,
    readonly code: string,
    detail: string,
  ) {
    super(`aws ${action}: http ${status}: ${detail}`);
  }
}

class AWSImageNotFoundError extends Error {
  override name = "AWSImageNotFoundError";
}

async function readAWSCapacityErrorBody(response: Response): Promise<string | undefined> {
  const reader = response.clone().body?.getReader();
  if (!reader) return undefined;
  const decoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: false });
  let text = "";
  let bytes = 0;
  const deadline = Date.now() + awsCapacityErrorReadTimeoutMs;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const expired = new Promise<undefined>((resolve) => {
    timer = setTimeout(() => resolve(undefined), awsCapacityErrorReadTimeoutMs);
  });
  try {
    for (;;) {
      // One deadline covers the whole body, including streams that keep dripping chunks.
      if (Date.now() >= deadline) return undefined;
      // oxlint-disable-next-line eslint/no-await-in-loop -- Bound each sequential read before buffering it.
      const chunk = await Promise.race([reader.read(), expired]);
      if (!chunk) return undefined;
      if (chunk.done) return text + decoder.decode();
      bytes += chunk.value.byteLength;
      if (bytes > awsCapacityErrorMaxBytes) return undefined;
      text += decoder.decode(chunk.value, { stream: true });
    }
  } finally {
    if (timer !== undefined) clearTimeout(timer);
    // Cancel only the probe branch. Awaiting tee cancellation can wait for the untouched original.
    void reader.cancel().catch(() => undefined);
  }
}

export interface AWSPrivateWorkspaceConfig {
  accountID: string;
  region: string;
  instanceTypes: string[];
  maxVCPUs: number;
  maxMemoryMiB: number;
  rootGB: number;
  subnetID: string;
  securityGroupID: string;
  controllerSecurityGroupID: string;
  instanceProfile: string;
  market: "spot" | "on-demand";
  ssmLogGroup: string;
}

export function awsPrivateWorkspaceModeEnabled(
  env: Pick<Env, "CRABBOX_WORKSPACE_AWS_PRIVATE">,
): boolean {
  const enabled = env.CRABBOX_WORKSPACE_AWS_PRIVATE?.trim() ?? "";
  if (!enabled || enabled === "0") return false;
  if (enabled !== "1") {
    throw new Error("CRABBOX_WORKSPACE_AWS_PRIVATE must be 0 or 1");
  }
  return true;
}

export function awsPrivateWorkspaceConfig(
  env: Pick<
    Env,
    | "CRABBOX_WORKSPACE_AWS_PRIVATE"
    | "CRABBOX_WORKSPACE_AWS_INSTANCE_TYPES"
    | "CRABBOX_WORKSPACE_AWS_MAX_VCPUS"
    | "CRABBOX_WORKSPACE_AWS_MAX_MEMORY_MIB"
    | "CRABBOX_WORKSPACE_AWS_ROOT_GB"
    | "CRABBOX_WORKSPACE_AWS_SUBNET_ID"
    | "CRABBOX_WORKSPACE_AWS_SECURITY_GROUP_ID"
    | "CRABBOX_WORKSPACE_AWS_CONTROLLER_SECURITY_GROUP_ID"
    | "CRABBOX_WORKSPACE_AWS_INSTANCE_PROFILE"
    | "CRABBOX_WORKSPACE_AWS_MARKET"
    | "CRABBOX_WORKSPACE_AWS_SSM_LOG_GROUP"
    | "CRABBOX_AWS_EXPECTED_ACCOUNT_ID"
    | "CRABBOX_AWS_EXPECTED_REGION"
  >,
): AWSPrivateWorkspaceConfig | undefined {
  if (!awsPrivateWorkspaceModeEnabled(env)) return undefined;
  const expected = awsExpectedIdentityConfig(env);
  if (!expected) {
    throw new Error(
      "private AWS workspaces require CRABBOX_AWS_EXPECTED_ACCOUNT_ID and CRABBOX_AWS_EXPECTED_REGION",
    );
  }
  const instanceTypes = validatedAWSInstanceTypes(
    (env.CRABBOX_WORKSPACE_AWS_INSTANCE_TYPES ?? "").split(","),
  );
  if (instanceTypes.length === 0) {
    throw new Error("CRABBOX_WORKSPACE_AWS_INSTANCE_TYPES is required");
  }
  const maxVCPUs = privateWorkspaceInt(
    env.CRABBOX_WORKSPACE_AWS_MAX_VCPUS,
    2,
    1,
    64,
    "CRABBOX_WORKSPACE_AWS_MAX_VCPUS",
  );
  const maxMemoryMiB = privateWorkspaceInt(
    env.CRABBOX_WORKSPACE_AWS_MAX_MEMORY_MIB,
    4096,
    512,
    262_144,
    "CRABBOX_WORKSPACE_AWS_MAX_MEMORY_MIB",
  );
  const rootGB = privateWorkspaceInt(
    env.CRABBOX_WORKSPACE_AWS_ROOT_GB,
    20,
    8,
    100,
    "CRABBOX_WORKSPACE_AWS_ROOT_GB",
  );
  const subnetID = requiredPrivateWorkspaceID(
    env.CRABBOX_WORKSPACE_AWS_SUBNET_ID,
    /^subnet-[a-z0-9]+$/,
    "CRABBOX_WORKSPACE_AWS_SUBNET_ID",
  );
  const securityGroupID = requiredPrivateWorkspaceID(
    env.CRABBOX_WORKSPACE_AWS_SECURITY_GROUP_ID,
    /^sg-[a-z0-9]+$/,
    "CRABBOX_WORKSPACE_AWS_SECURITY_GROUP_ID",
  );
  const controllerSecurityGroupID = requiredPrivateWorkspaceID(
    env.CRABBOX_WORKSPACE_AWS_CONTROLLER_SECURITY_GROUP_ID,
    /^sg-[a-z0-9]+$/,
    "CRABBOX_WORKSPACE_AWS_CONTROLLER_SECURITY_GROUP_ID",
  );
  const instanceProfile = requiredPrivateWorkspaceID(
    env.CRABBOX_WORKSPACE_AWS_INSTANCE_PROFILE,
    /^[\w+=,.@-]{1,128}$/,
    "CRABBOX_WORKSPACE_AWS_INSTANCE_PROFILE",
  );
  const marketValue = env.CRABBOX_WORKSPACE_AWS_MARKET?.trim() || "on-demand";
  if (marketValue !== "on-demand" && marketValue !== "spot") {
    throw new Error("CRABBOX_WORKSPACE_AWS_MARKET must be on-demand or spot");
  }
  const ssmLogGroup = requiredPrivateWorkspaceID(
    env.CRABBOX_WORKSPACE_AWS_SSM_LOG_GROUP,
    /^[A-Za-z0-9_./#-]{1,512}$/,
    "CRABBOX_WORKSPACE_AWS_SSM_LOG_GROUP",
  );
  return {
    accountID: expected.accountID,
    region: expected.region,
    instanceTypes,
    maxVCPUs,
    maxMemoryMiB,
    rootGB,
    subnetID,
    securityGroupID,
    controllerSecurityGroupID,
    instanceProfile,
    market: marketValue,
    ssmLogGroup,
  };
}

function privateWorkspaceInt(
  value: string | undefined,
  fallback: number,
  minimum: number,
  maximum: number,
  name: string,
): number {
  if (!value?.trim()) return fallback;
  const parsed = Number(value);
  if (!Number.isInteger(parsed) || parsed < minimum || parsed > maximum) {
    throw new Error(`${name} must be an integer from ${minimum} through ${maximum}`);
  }
  return parsed;
}

function requiredPrivateWorkspaceID(
  value: string | undefined,
  pattern: RegExp,
  name: string,
): string {
  const normalized = value?.trim() ?? "";
  if (!pattern.test(normalized)) {
    throw new Error(`${name} is required and malformed`);
  }
  return normalized;
}

function assertPrivateWorkspaceSecurityGroupShape(group: Record<string, unknown>): void {
  if (items(record(group["ipPermissions"])["item"]).length > 0) {
    throw new Error("AWS private workspace security group must have no ingress rules");
  }
  const egress = items(record(group["ipPermissionsEgress"])["item"]).map(record);
  const httpsRanges =
    egress.length === 1
      ? items(record(egress[0]!["ipRanges"])["item"])
          .map(record)
          .map((range) => asString(range["cidrIp"]))
      : [];
  if (
    egress.length !== 1 ||
    asString(egress[0]!["ipProtocol"]) !== "tcp" ||
    asString(egress[0]!["fromPort"]) !== "443" ||
    asString(egress[0]!["toPort"]) !== "443" ||
    httpsRanges.length !== 1 ||
    httpsRanges[0] !== "0.0.0.0/0" ||
    items(record(egress[0]!["ipv6Ranges"])["item"]).length > 0 ||
    items(record(egress[0]!["groups"])["item"]).length > 0 ||
    items(record(egress[0]!["prefixListIds"])["item"]).length > 0
  ) {
    throw new Error(
      "AWS private workspace security group must have exactly one IPv4 TCP 443 egress rule",
    );
  }
}

type CapacityHandoff = (signal: AbortSignal) => Promise<boolean>;

interface AWSQueryOptions {
  exactResponseEnvelope?: boolean;
  capacityHandoff?: CapacityHandoff | undefined;
  client?: AWSFetchClient;
  expectedAccount?: string;
  skipExpectedIdentity?: boolean;
}

export interface AWSLeaseOperation {
  credentialFingerprint(): Promise<string>;
  findServers(instanceIDs: string[]): Promise<Map<string, ProviderMachine>>;
  findServersByIDFilter(instanceIDs: string[]): Promise<Map<string, ProviderMachine>>;
  sshKeyAbsent(name: string, leaseID: string): Promise<boolean>;
  readonly region: string;
  readonly client: EC2SpotClient;
  verifiedIdentity(): Promise<AWSIdentity>;
  findServer(instanceID: string): Promise<ProviderMachine | undefined>;
  waitForServerVisibility(instanceID: string): Promise<ProviderMachine>;
  findCrabboxServerByLease(
    leaseID: string,
    includeTerminal?: boolean,
  ): Promise<ProviderMachine | undefined>;
  findWorkspaceServerByLease(
    leaseID: string,
    includeTerminal?: boolean,
  ): Promise<ProviderMachine | undefined>;
  stopRetainedServer(
    instanceID: string,
    leaseID: string,
    identity: string,
    assertOwner: () => Promise<void>,
  ): Promise<void>;
  retainedServerIdentity(instanceID: string, leaseID: string): Promise<string>;
  checkRetainedStopPermission(instanceID: string, leaseID: string): Promise<string>;
  retainedVolumePresent(identity: string, leaseID: string): Promise<boolean>;
  confirmRetainedVolumeDeleted(identity: string): Promise<void>;
  deleteReleasedRootVolume(
    identity: string,
    leaseID: string,
    assertOwner: () => Promise<void>,
  ): Promise<void>;
  terminateServerAndWait(instanceID: string): Promise<void>;
  deleteSSHKey(name: string, leaseID: string): Promise<void>;
}

class QualificationAWSFetchClient implements AWSFetchClient {
  constructor(
    private readonly binding: AWSQualificationTransportBinding,
    private readonly service: AWSQualificationService,
    private readonly region: string,
  ) {}

  async fetch(_input: string, init?: RequestInit): Promise<Response> {
    init?.signal?.throwIfAborted();
    const request = qualificationRequest(this.service, this.region, init);
    let result;
    try {
      result = await this.binding.execute(request);
    } catch {
      // The authority keeps opId receipts and pending intents. A same-op retry is safe
      // after a lost RPC response and never falls back to candidate-held credentials.
      init?.signal?.throwIfAborted();
      result = await this.binding.execute(request);
    }
    return new Response(result.body, { status: result.status });
  }
}

class RejectedQualificationFetchClient implements AWSFetchClient {
  async fetch(): Promise<Response> {
    throw new Error("AWS qualification transport does not allow SSM actions");
  }
}

function qualificationRequest(
  service: AWSQualificationService,
  region: string,
  init?: RequestInit,
): AWSQualificationRequest {
  if (init?.method !== "POST" || typeof init.body !== "string") {
    throw new Error("AWS qualification transport requires a bounded POST body");
  }
  const opId = crypto.randomUUID();
  if (service === "ec2" || service === "sts") {
    const body = new URLSearchParams(init.body);
    const action = body.get("Action") ?? "";
    body.delete("Action");
    body.delete("Version");
    if (!action) throw new Error("AWS qualification transport request is missing an action");
    return { opId, region, service, action, parameters: Object.fromEntries(body) };
  }
  const target = new Headers(init.headers).get("x-amz-target") ?? "";
  const action = target.split(".").at(-1) ?? "";
  if (!action) throw new Error("AWS qualification transport request is missing a target");
  const parsed = JSON.parse(init.body) as unknown;
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("AWS qualification transport request body must be an object");
  }
  return {
    opId,
    region,
    service,
    action,
    parameters: parsed as Record<string, unknown>,
  };
}

export function awsCredentialsConfigured(
  env: Pick<
    Env,
    | "CRABBOX_AWS_QUALIFICATION_TRANSPORT"
    | "awsCredentialProvider"
    | "AWS_ACCESS_KEY_ID"
    | "AWS_SECRET_ACCESS_KEY"
  >,
): boolean {
  return Boolean(
    env.CRABBOX_AWS_QUALIFICATION_TRANSPORT ||
    env.awsCredentialProvider ||
    (env.AWS_ACCESS_KEY_ID?.trim() && env.AWS_SECRET_ACCESS_KEY?.trim()),
  );
}

export function awsAutomaticProbesConfigured(
  env: Pick<
    Env,
    | "awsCredentialProvider"
    | "AWS_ACCESS_KEY_ID"
    | "AWS_SECRET_ACCESS_KEY"
    | "AWS_PROFILE"
    | "AWS_CONFIG_FILE"
    | "AWS_SHARED_CREDENTIALS_FILE"
    | "AWS_ROLE_ARN"
    | "AWS_WEB_IDENTITY_TOKEN_FILE"
    | "AWS_REGION"
    | "AWS_DEFAULT_REGION"
    | "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"
    | "AWS_CONTAINER_CREDENTIALS_FULL_URI"
    | "CRABBOX_AWS_REGION"
    | "CRABBOX_AWS_EXPECTED_ACCOUNT_ID"
    | "CRABBOX_AWS_EXPECTED_REGION"
    | "CRABBOX_WORKSPACE_PROVIDER"
  >,
): boolean {
  if (env.AWS_ACCESS_KEY_ID?.trim() && env.AWS_SECRET_ACCESS_KEY?.trim()) {
    return true;
  }
  if (!env.awsCredentialProvider) {
    return false;
  }
  const expectedIdentity = Boolean(
    env.CRABBOX_AWS_EXPECTED_ACCOUNT_ID?.trim() && env.CRABBOX_AWS_EXPECTED_REGION?.trim(),
  );
  const explicitDefaultChain = Boolean(
    env.AWS_PROFILE?.trim() ||
    env.AWS_CONFIG_FILE?.trim() ||
    env.AWS_SHARED_CREDENTIALS_FILE?.trim() ||
    env.AWS_REGION?.trim() ||
    env.AWS_DEFAULT_REGION?.trim() ||
    env.AWS_CONTAINER_CREDENTIALS_RELATIVE_URI?.trim() ||
    env.AWS_CONTAINER_CREDENTIALS_FULL_URI?.trim() ||
    env.CRABBOX_AWS_REGION?.trim(),
  );
  const webIdentity = Boolean(env.AWS_ROLE_ARN?.trim() && env.AWS_WEB_IDENTITY_TOKEN_FILE?.trim());
  return (
    expectedIdentity ||
    explicitDefaultChain ||
    webIdentity ||
    env.CRABBOX_WORKSPACE_PROVIDER?.trim() === "aws"
  );
}

export function awsOrphanSweepCredentialsConfigured(
  env: Pick<
    Env,
    | "awsCredentialProvider"
    | "AWS_ACCESS_KEY_ID"
    | "AWS_SECRET_ACCESS_KEY"
    | "CRABBOX_AWS_ORPHAN_SWEEP_ENABLED"
    | "CRABBOX_WORKSPACE_PROVIDER"
  >,
): boolean {
  if (env.AWS_ACCESS_KEY_ID?.trim() && env.AWS_SECRET_ACCESS_KEY?.trim()) {
    return true;
  }
  if (!env.awsCredentialProvider) {
    return false;
  }
  const sweepEnabled = ["1", "true", "yes", "on"].includes(
    (env.CRABBOX_AWS_ORPHAN_SWEEP_ENABLED ?? "").trim().toLowerCase(),
  );
  return sweepEnabled || env.CRABBOX_WORKSPACE_PROVIDER?.trim() === "aws";
}

export interface AWSExpectedIdentityConfig {
  accountID: string;
  region: string;
  taskRoleName?: string;
}

export function awsExpectedIdentityConfig(
  env: Pick<
    Env,
    | "CRABBOX_AWS_EXPECTED_ACCOUNT_ID"
    | "CRABBOX_AWS_EXPECTED_REGION"
    | "CRABBOX_AWS_EXPECTED_TASK_ROLE_NAME"
  >,
): AWSExpectedIdentityConfig | undefined {
  const accountID = env.CRABBOX_AWS_EXPECTED_ACCOUNT_ID?.trim() ?? "";
  const regionValue = env.CRABBOX_AWS_EXPECTED_REGION?.trim() ?? "";
  if (!accountID && !regionValue) return undefined;
  if (!accountID || !regionValue) {
    throw new Error(
      "CRABBOX_AWS_EXPECTED_ACCOUNT_ID and CRABBOX_AWS_EXPECTED_REGION must be configured together",
    );
  }
  if (!/^\d{12}$/.test(accountID)) {
    throw new Error("CRABBOX_AWS_EXPECTED_ACCOUNT_ID must be a 12-digit AWS account ID");
  }
  const taskRoleName = env.CRABBOX_AWS_EXPECTED_TASK_ROLE_NAME?.trim() ?? "";
  if (taskRoleName && !/^[\w+=,.@-]{1,64}$/.test(taskRoleName)) {
    throw new Error("CRABBOX_AWS_EXPECTED_TASK_ROLE_NAME is malformed");
  }
  return {
    accountID,
    region: requireAWSRegion(regionValue, "CRABBOX_AWS_EXPECTED_REGION"),
    ...(taskRoleName ? { taskRoleName } : {}),
  };
}

function awsCredentialProvider(
  env: Pick<
    Env,
    "awsCredentialProvider" | "AWS_ACCESS_KEY_ID" | "AWS_SECRET_ACCESS_KEY" | "AWS_SESSION_TOKEN"
  >,
): AWSCredentialProvider {
  if (env.awsCredentialProvider) {
    return env.awsCredentialProvider;
  }
  const accessKeyId = env.AWS_ACCESS_KEY_ID?.trim();
  const secretAccessKey = env.AWS_SECRET_ACCESS_KEY?.trim();
  if (!accessKeyId || !secretAccessKey) {
    throw new Error("AWS credentials are required");
  }
  const sessionToken = env.AWS_SESSION_TOKEN?.trim();
  return async () => ({
    accessKeyId,
    secretAccessKey,
    ...(sessionToken ? { sessionToken } : {}),
  });
}

export function awsManagedSecurityGroupName(
  config: Pick<LeaseConfig, "providerKey"> & Partial<Pick<LeaseConfig, "awsSGName">>,
): string {
  if (config.awsSGName) {
    return config.awsSGName;
  }
  return config.providerKey.startsWith(workspaceProviderKeyPrefix)
    ? "crabbox-workspaces"
    : "crabbox-runners";
}

export function awsConfiguredSecurityGroupID(
  config: Pick<LeaseConfig, "awsSGID" | "providerKey">,
  env: Pick<Env, "CRABBOX_AWS_SECURITY_GROUP_ID">,
): string {
  return (
    config.awsSGID ||
    (config.providerKey.startsWith(workspaceProviderKeyPrefix)
      ? ""
      : env.CRABBOX_AWS_SECURITY_GROUP_ID || "")
  );
}

export interface AWSMacHost {
  id: string;
  state: string;
  region: string;
  availabilityZone: string;
  instanceType: string;
  autoPlacement: string;
  availableCapacity?: number;
  availableVCpus?: number;
  allocationTime?: string;
  releaseTime?: string;
  tags: Record<string, string>;
}

export interface AWSMacHostOffering {
  region: string;
  availabilityZone: string;
  instanceType: string;
}

export interface AWSMacHostAllocationDryRun {
  region: string;
  availabilityZone: string;
  instanceType: string;
  ok: boolean;
  message: string;
}

export interface AWSReleaseHostFailure {
  resourceID: string;
  code: string;
  message: string;
}

export interface AWSReleaseHostsResult {
  successful: string[];
  unsuccessful: AWSReleaseHostFailure[];
}

export interface AWSServiceQuota {
  serviceCode?: string;
  quotaCode: string;
  quotaName: string;
  value?: number;
  adjustable?: boolean;
  globalQuota?: boolean;
  unit?: string;
}

export interface AWSCapacityReadinessCheck {
  status: "ok" | "skip" | "warning";
  check: "capacity";
  message: string;
  details: Record<string, string>;
}

export interface AWSIdentity {
  account: string;
  arn: string;
  userId: string;
  region: string;
  policyTarget?: AWSPolicyTarget;
}

export interface AWSPolicyTarget {
  type: "role" | "user";
  name: string;
  source: "iam-role" | "iam-user" | "assumed-role";
}

export function awsPolicyTargetFromArn(arn: string): AWSPolicyTarget | undefined {
  const parts = arn.split(":");
  if (parts.length < 6 || parts[0] !== "arn" || !parts[1]) {
    return undefined;
  }
  const service = parts[2];
  const resource = parts.slice(5).join(":");
  const segments = resource.split("/").filter(Boolean);
  const leafName = segments[segments.length - 1];
  if (service === "iam" && segments[0] === "user" && leafName) {
    return { type: "user", name: leafName, source: "iam-user" };
  }
  if (service === "iam" && segments[0] === "role" && leafName) {
    return { type: "role", name: leafName, source: "iam-role" };
  }
  const assumedRoleName = segments[1];
  if (service === "sts" && segments[0] === "assumed-role" && assumedRoleName) {
    return { type: "role", name: assumedRoleName, source: "assumed-role" };
  }
  return undefined;
}

export function createSecurityGroupParams(name: string, vpcID: string): Record<string, string> {
  return {
    GroupDescription: "Crabbox ephemeral test runners",
    GroupName: name,
    VpcId: vpcID,
    "TagSpecification.1.ResourceType": "security-group",
    "TagSpecification.1.Tag.1.Key": "Name",
    "TagSpecification.1.Tag.1.Value": name,
    "TagSpecification.1.Tag.2.Key": "crabbox",
    "TagSpecification.1.Tag.2.Value": "true",
    "TagSpecification.1.Tag.3.Key": "created_by",
    "TagSpecification.1.Tag.3.Value": "crabbox",
  };
}

type SSHIngressRule = {
  cidr: string;
  family: "ipv4" | "ipv6";
  port: string;
};

type DescribedSSHIngressRule = SSHIngressRule & { description: string };

export type AWSIngressConfig = Pick<
  LeaseConfig,
  | "awsPrivate"
  | "awsRegion"
  | "awsSGID"
  | "awsSGName"
  | "awsSubnetID"
  | "awsSSHCIDRs"
  | "providerKey"
  | "sshPort"
  | "sshFallbackPorts"
>;

export interface AWSTransientAMIRegistration {
  name: string;
  snapshotID: string;
  nonce: string;
}

export interface AWSTransientAMILifecycle {
  reserve(registration: AWSTransientAMIRegistration): Promise<void>;
  capture(registration: AWSTransientAMIRegistration, imageID: string): Promise<void>;
  complete(registration: AWSTransientAMIRegistration, imageID: string): Promise<void>;
}

interface AWSIngressOptions {
  canAffordAny?: (candidates: LeaseConfig[], signal: AbortSignal) => Promise<boolean>;
  reserveCandidate?: ReserveCandidate;
  vpcCache?: AWSVPCCache;
  reconcile?: "authoritative" | "additive";
  allowEmpty?: boolean;
  onOwnedKeyCleanupRequired?: (existingKey: boolean) => Promise<void>;
  transientAMIs?: AWSTransientAMILifecycle;
  withIngress?: (
    apply: (cidrs: string[]) => Promise<string>,
    observe: ProviderAccessTimingObserver,
  ) => Promise<string>;
  diagnostics?: AWSProvisioningDiagnostics;
}

type AWSReadinessCheck = () => Promise<void>;

const sshIngressRangeFamilies = [
  {
    cidrField: "cidrIp",
    descriptionParam: "IpPermissions.1.IpRanges.1.Description",
    family: "ipv4",
    param: "IpPermissions.1.IpRanges.1.CidrIp",
    rangesField: "ipRanges",
  },
  {
    cidrField: "cidrIpv6",
    descriptionParam: "IpPermissions.1.Ipv6Ranges.1.Description",
    family: "ipv6",
    param: "IpPermissions.1.Ipv6Ranges.1.CidrIpv6",
    rangesField: "ipv6Ranges",
  },
] as const;

export function limitSpotFallback(config: LeaseConfig, hourlyUSD: number) {
  // A Spot bid cannot limit surplus CPU credit charges on burstable T instances.
  if (
    config.target !== "linux" ||
    config.capacityMarket !== "spot" ||
    /^t\d/i.test(config.serverType) ||
    !awsLaunchCandidates(config).includes(config.serverType)
  )
    return undefined;
  // Keep this authorization on the selected Spot offer. Other markets cannot honor the bid.
  return {
    config: {
      ...config,
      awsSpotMaxPriceUSD: hourlyUSD,
      awsInstanceTypes: [config.serverType],
      capacityFallback: "none",
    },
    maxUSD: cappedReservationUSD(config.ttlSeconds, hourlyUSD),
  };
}

export class EC2SpotClient {
  private readonly aws: AWSFetchClient;
  private readonly serviceQuotas: AWSFetchClient;
  private readonly stsClient: AWSFetchClient;
  private readonly ssmClient: AWSFetchClient;
  private readonly endpoint: string;
  private readonly serviceQuotasEndpoint: string;
  private readonly stsEndpoint: string;
  private readonly ssmEndpoint: string;
  private readonly region: string;
  private readonly parser = new XMLParser({
    ignoreAttributes: false,
    // AWS account IDs are decimal-looking identifiers. Undefined preserves their lexical form.
    tagValueProcessor: (_tagName, _value, jPath) =>
      jPath === "GetCallerIdentityResponse.GetCallerIdentityResult.Account" ||
      jPath === "DescribeInstancesResponse.reservationSet.item.ownerId" ||
      jPath === "DescribeImagesResponse.imagesSet.item.imageOwnerId" ||
      jPath === "DescribeImagesResponse.imagesSet.item.ownerId"
        ? undefined
        : _value,
  });
  private readonly credentialProvider?: AWSCredentialProvider;
  private expectedIdentity?: Promise<AWSIdentity>;

  constructor(
    private readonly env: Env,
    region: string,
    private readonly credentialSnapshot?: ResolvedAWSCredentials,
    private readonly requestSignal?: AbortSignal,
  ) {
    this.region = requireAWSRegion(region || env.CRABBOX_AWS_REGION || "eu-west-1");
    const expected = awsExpectedIdentityConfig(env);
    if (expected && expected.region !== this.region) {
      throw new AWSLeaseAuthorityError(
        `AWS region mismatch: expected ${expected.region}, configured ${this.region}`,
      );
    }
    this.endpoint = `https://ec2.${this.region}.amazonaws.com/`;
    this.serviceQuotasEndpoint = `https://servicequotas.${this.region}.amazonaws.com/`;
    this.stsEndpoint = `https://sts.${this.region}.amazonaws.com/`;
    this.ssmEndpoint = `https://ssm.${this.region}.amazonaws.com/`;
    const qualification = env.CRABBOX_AWS_QUALIFICATION_TRANSPORT;
    if (qualification) {
      this.aws = new QualificationAWSFetchClient(qualification, "ec2", this.region);
      this.serviceQuotas = new QualificationAWSFetchClient(
        qualification,
        "servicequotas",
        this.region,
      );
      this.stsClient = new QualificationAWSFetchClient(qualification, "sts", this.region);
      this.ssmClient = new RejectedQualificationFetchClient();
    } else if (credentialSnapshot) {
      this.aws = new FixedAWSFetchClient(credentialSnapshot, "ec2", this.region);
      this.serviceQuotas = new FixedAWSFetchClient(
        credentialSnapshot,
        "servicequotas",
        this.region,
      );
      this.stsClient = new FixedAWSFetchClient(credentialSnapshot, "sts", this.region);
      this.ssmClient = new FixedAWSFetchClient(credentialSnapshot, "ssm", this.region);
    } else {
      const credentials = awsCredentialProvider(env);
      this.credentialProvider = credentials;
      this.aws = new RefreshingAWSFetchClient(credentials, "ec2", this.region);
      this.serviceQuotas = new RefreshingAWSFetchClient(credentials, "servicequotas", this.region);
      this.stsClient = new RefreshingAWSFetchClient(credentials, "sts", this.region);
      this.ssmClient = new RefreshingAWSFetchClient(credentials, "ssm", this.region);
    }
  }

  async legacyAllocationEvidence(
    lease: LeaseRecord,
    account: string,
    archive?: unknown,
  ): Promise<AWSLegacyAllocationEvidence> {
    if (!this.credentialSnapshot || this.env.CRABBOX_AWS_QUALIFICATION_TRANSPORT) {
      throw new AWSLeaseAuthorityError(
        "AWS scope recovery requires a fixed direct-provider credential snapshot",
      );
    }
    const cloudtrail = new FixedAWSFetchClient(this.credentialSnapshot, "cloudtrail", this.region);
    return lookupAWSLegacyAllocation(
      lease,
      account,
      (input, init) => cloudtrail.fetch(input, init),
      archive === undefined
        ? undefined
        : {
            proof: archive,
            approvedSHA256: this.env.CRABBOX_AWS_ARCHIVED_CLEANUP_PROOF_SHA256,
          },
    );
  }

  async originalRootDiskEvidence(
    lease: LeaseRecord,
    account: string,
  ): Promise<AWSOriginalRootEvidence> {
    if (
      !this.credentialSnapshot ||
      this.env.CRABBOX_AWS_QUALIFICATION_TRANSPORT ||
      this.region !== lease.region
    ) {
      throw new AWSLeaseAuthorityError(
        "original root recovery requires a fixed direct-provider credential snapshot in the original Region",
      );
    }
    const identity = await this.verifiedIdentity();
    if (identity.account !== account) {
      throw new AWSLeaseAuthorityError(
        "original root recovery account does not match authenticated identity",
      );
    }
    const cloudtrail = new FixedAWSFetchClient(this.credentialSnapshot, "cloudtrail", this.region);
    return lookupAWSOriginalRootDisk(lease, account, (input, init) =>
      cloudtrail.fetch(input, init),
    );
  }

  async withLeaseOperation<T>(
    operation: (session: AWSLeaseOperation) => Promise<T>,
    signal = this.requestSignal,
  ): Promise<T> {
    // One snapshot owns the full regional operation, including quota and SSM calls.
    const snapshot = this.credentialProvider
      ? resolvedAWSCredentials(
          await waitForProviderSignal(
            providerRequestSignal(providerRequestTimeoutMs, signal, "aws", "credential snapshot"),
            () => this.credentialProvider!(),
          ),
        )
      : this.credentialSnapshot;
    const client = new EC2SpotClient(this.env, this.region, snapshot, signal);
    const ec2 = client.aws;
    const sts = client.stsClient;
    let identity: Promise<AWSIdentity> | undefined;
    const verifiedIdentity = (): Promise<AWSIdentity> => {
      identity ??= client.identityWith(sts).then((value) => client.verifyExpectedIdentity(value));
      return identity;
    };
    const withAccount = async <R>(run: (account: string) => Promise<R>): Promise<R> => {
      const account = (await verifiedIdentity()).account;
      if (!/^\d{12}$/.test(account)) {
        throw new Error("authenticated AWS identity did not return a 12-digit account ID");
      }
      return await run(account);
    };
    const query = (account: string): AWSQueryOptions => ({
      client: ec2,
      expectedAccount: account,
      skipExpectedIdentity: true,
    });
    return await operation({
      region: this.region,
      client,
      credentialFingerprint: () => {
        const credentials = snapshot ?? this.credentialSnapshot;
        if (!credentials)
          throw new AWSLeaseAuthorityError(
            "retained reconciliation requires a fixed credential snapshot",
          );
        return sha256Hex(
          JSON.stringify([
            credentials.accessKeyId,
            credentials.secretAccessKey,
            credentials.sessionToken,
          ]),
        );
      },
      findServers: (ids) => withAccount((account) => client.findServersWith(ids, query(account))),
      findServersByIDFilter: (ids) =>
        withAccount((account) => client.findServersWith(ids, query(account), true)),
      sshKeyAbsent: (name, leaseID) =>
        withAccount((account) => client.sshKeyAbsentWith(name, leaseID, query(account))),
      verifiedIdentity,
      findServer: (instanceID) =>
        withAccount((account) => client.findServerWith(instanceID, query(account))),
      waitForServerVisibility: (instanceID) =>
        withAccount((account) => client.waitForServerVisibilityWith(instanceID, query(account))),
      findCrabboxServerByLease: (leaseID, includeTerminal) =>
        withAccount((account) =>
          client.findLeaseServer(leaseID, false, query(account), includeTerminal),
        ),
      findWorkspaceServerByLease: (leaseID, includeTerminal) =>
        withAccount((account) =>
          client.findLeaseServer(leaseID, true, query(account), includeTerminal),
        ),
      stopRetainedServer: (instanceID, leaseID, retainedIdentity, assertOwner) =>
        withAccount((account) =>
          client.stopRetainedServerWith(
            instanceID,
            leaseID,
            retainedIdentity,
            assertOwner,
            query(account),
          ),
        ),
      confirmRetainedVolumeDeleted: (retainedIdentity) =>
        withAccount((account) =>
          client.confirmRetainedVolumeDeletedWith(retainedIdentity, query(account)),
        ),
      retainedServerIdentity: (instanceID, leaseID) =>
        withAccount((account) =>
          client.retainedServerIdentityWith(instanceID, leaseID, query(account)),
        ),
      checkRetainedStopPermission: (instanceID, leaseID) =>
        withAccount((account) =>
          client.checkRetainedStopPermissionWith(instanceID, leaseID, query(account)),
        ),
      retainedVolumePresent: (diskIdentity, leaseID) =>
        withAccount((account) =>
          client.retainedVolumePresentWith(diskIdentity, leaseID, query(account)),
        ),
      deleteReleasedRootVolume: (diskIdentity, leaseID, assertOwner) =>
        withAccount((account) =>
          client.deleteReleasedRootVolumeWith(diskIdentity, leaseID, assertOwner, query(account)),
        ),
      terminateServerAndWait: (instanceID) =>
        withAccount((account) => client.terminateServerAndWaitWith(instanceID, query(account))),
      deleteSSHKey: (name, leaseID) =>
        withAccount((account) => client.deleteSSHKeyWith(name, leaseID, query(account))),
    });
  }

  async capacityReadinessChecks(config: LeaseConfig): Promise<AWSCapacityReadinessCheck[]> {
    if (config.target === "macos") {
      return [];
    }
    const vcpus = await this.instanceTypeVCPUs([
      config.serverType,
      ...awsCapacityRecommendationCandidates(config).map((candidate) => candidate.serverType),
    ]);
    return await Promise.all(
      awsCapacityReadinessMarkets(config).map(async (market) => {
        const code = awsQuotaCodeForMarket(market);
        const quota = await this.appliedServiceQuota(code);
        return awsCapacityReadinessCheckForQuota(config, market, this.region, quota, vcpus);
      }),
    );
  }

  async identity(): Promise<AWSIdentity> {
    return await this.identityWith(this.stsClient);
  }

  private async identityWith(client: AWSFetchClient): Promise<AWSIdentity> {
    const root = await this.sts("GetCallerIdentity", {}, client);
    const result = record(root["GetCallerIdentityResult"] ?? root);
    const arn = asString(result["Arn"]);
    const identity: AWSIdentity = {
      account: asString(result["Account"]),
      arn,
      userId: asString(result["UserId"]),
      region: this.region,
    };
    const policyTarget = awsPolicyTargetFromArn(arn);
    if (policyTarget) {
      identity.policyTarget = policyTarget;
    }
    return identity;
  }

  private verifyExpectedIdentity(identity: AWSIdentity): AWSIdentity {
    const expected = awsExpectedIdentityConfig(this.env);
    if (!expected) return identity;
    if (identity.account !== expected.accountID) {
      throw new AWSLeaseAuthorityError(
        `AWS account mismatch: expected ${expected.accountID}, authenticated ${identity.account || "unknown"}`,
      );
    }
    if (
      expected.taskRoleName &&
      (identity.policyTarget?.source !== "assumed-role" ||
        identity.policyTarget.name !== expected.taskRoleName)
    ) {
      throw new AWSLeaseAuthorityError("AWS task role mismatch");
    }
    return identity;
  }

  async freshVerifiedIdentity(): Promise<AWSIdentity> {
    return this.verifyExpectedIdentity(await this.identity());
  }

  async verifiedIdentity(): Promise<AWSIdentity> {
    const expected = awsExpectedIdentityConfig(this.env);
    if (!expected) return await this.identity();
    const verification = this.expectedIdentity ?? this.freshVerifiedIdentity();
    this.expectedIdentity = verification;
    try {
      return await verification;
    } catch (error) {
      if (this.expectedIdentity === verification) {
        delete this.expectedIdentity;
      }
      throw error;
    }
  }

  async privateWorkspacePreflight(
    config: LeaseConfig,
    policy: AWSPrivateWorkspaceConfig,
  ): Promise<AWSIdentity> {
    const identity = await this.verifiedIdentity();
    if (!config.awsPrivate || config.awsRegion !== policy.region) {
      throw new Error("private AWS workspace preflight received a mismatched lease policy");
    }
    await this.assertPrivateWorkspaceInstanceTypes(policy);
    const vpcID = await this.assertPrivateWorkspaceSubnet(policy.subnetID);
    await this.assertPrivateWorkspaceSecurityGroups(policy, vpcID);
    const imageID = await this.resolveAMI(config);
    const { rootDevice } = await this.amiRootDisk(imageID);
    const labels = leaseProviderLabels(
      config,
      "cbx_000000000000",
      "preflight",
      "deployment-preflight",
      "aws",
      new Date(0),
      { market: config.capacityMarket, crabbox_workspace: "true", access_mode: "ssm" },
    );
    for (const instanceType of policy.instanceTypes) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- each allowed launch shape needs proof.
      const params = await awsRunInstancesParams({
        config: { ...config, serverType: instanceType },
        leaseID: "cbx-private-workspace-preflight",
        imageID,
        securityGroupID: policy.securityGroupID,
        rootGB: policy.rootGB,
        rootDevice,
        instanceProfile: policy.instanceProfile,
        subnetID: policy.subnetID,
        labels: {
          ...labels,
          server_type: instanceType,
          Name: "crabbox-private-workspace-preflight",
        },
      });
      // oxlint-disable-next-line eslint/no-await-in-loop -- fail closed before checking next shape.
      await this.expectDryRun("RunInstances", { ...params, DryRun: "true" });
    }
    await this.ssm("DescribeInstanceInformation", { MaxResults: 5 });
    return identity;
  }

  private async describeInstanceTypes(
    instanceTypes: string[],
  ): Promise<Map<string, AWSInstanceTypeInfo>> {
    const requested = uniqueStrings(instanceTypes);
    if (requested.length === 0) return new Map();
    const params = Object.fromEntries(
      requested.map((instanceType, index) => [`InstanceType.${index + 1}`, instanceType]),
    );
    const root = await this.ec2("DescribeInstanceTypes", params);
    const described = new Map<string, AWSInstanceTypeInfo>();
    for (const item of items(record(root["instanceTypeSet"])["item"]).map(record)) {
      const instanceType = asString(item["instanceType"]);
      if (!requested.includes(instanceType)) continue;
      const vcpus = Number(asString(record(item["vCpuInfo"])["defaultVCpus"]));
      const memoryMiB = Number(asString(record(item["memoryInfo"])["sizeInMiB"]));
      described.set(instanceType, {
        vcpus: Number.isSafeInteger(vcpus) && vcpus > 0 ? vcpus : 0,
        memoryMiB: Number.isSafeInteger(memoryMiB) && memoryMiB > 0 ? memoryMiB : 0,
        architectures: items(
          record(record(item["processorInfo"])["supportedArchitectures"])["item"],
        ).map(asString),
      });
    }
    return described;
  }

  private async instanceTypeVCPUs(instanceTypes: string[]): Promise<Map<string, number>> {
    await this.ensureExpectedIdentity();
    try {
      const described = await this.describeInstanceTypes(instanceTypes);
      return new Map(
        [...described]
          .filter(([, info]) => info.vcpus > 0)
          .map(([name, info]) => [name, info.vcpus]),
      );
    } catch (error) {
      if (error instanceof AWSLeaseAuthorityError) throw error;
      // Metadata is advisory for ordinary launches; private workspace caps remain strict.
      return new Map();
    }
  }

  private async resourceQualifiedCandidates(config: LeaseConfig): Promise<{
    candidates: string[];
    vcpus: Map<string, number>;
  }> {
    const requirements = config.capacityRequirements!;
    const candidates = awsLaunchCandidates(config);
    let described: Map<string, AWSInstanceTypeInfo>;
    try {
      described = await this.describeInstanceTypes(candidates);
    } catch (error) {
      if (error instanceof AWSLeaseAuthorityError) throw error;
      throw new Error(
        "AWS capacity unavailable: cannot verify requested resource minimums from DescribeInstanceTypes",
        { cause: error },
      );
    }
    const eligible = candidates.filter((candidate) => {
      const info = described.get(candidate);
      return (
        info !== undefined &&
        (!requirements.minVCPUs || info.vcpus >= requirements.minVCPUs) &&
        (!requirements.minMemoryMiB || info.memoryMiB >= requirements.minMemoryMiB)
      );
    });
    if (!eligible.length) {
      throw new Error(
        `AWS capacity unavailable: no candidate has verified capacity for minVCPUs=${requirements.minVCPUs ?? 0} minMemoryMiB=${requirements.minMemoryMiB ?? 0}`,
      );
    }
    return {
      candidates: eligible,
      vcpus: new Map(
        eligible.flatMap((name) => {
          const count = described.get(name)!.vcpus;
          return count > 0 ? [[name, count] as const] : [];
        }),
      ),
    };
  }

  private async assertPrivateWorkspaceInstanceTypes(
    policy: AWSPrivateWorkspaceConfig,
  ): Promise<void> {
    const described = await this.describeInstanceTypes(policy.instanceTypes);
    for (const instanceType of policy.instanceTypes) {
      const info = described.get(instanceType);
      if (!info) {
        throw new Error(`AWS instance type is unavailable in ${this.region}: ${instanceType}`);
      }
      if (!info.architectures.includes("x86_64")) {
        throw new Error(`AWS private workspace instance type must support x86_64: ${instanceType}`);
      }
      if (!info.vcpus || info.vcpus > policy.maxVCPUs) {
        throw new Error(
          `AWS private workspace instance type ${instanceType} exceeds ${policy.maxVCPUs} vCPUs`,
        );
      }
      if (!info.memoryMiB || info.memoryMiB > policy.maxMemoryMiB) {
        throw new Error(
          `AWS private workspace instance type ${instanceType} exceeds ${policy.maxMemoryMiB} MiB`,
        );
      }
    }
  }

  private async assertPrivateWorkspaceSubnet(subnetID: string): Promise<string> {
    const root = await this.ec2("DescribeSubnets", { "SubnetId.1": subnetID });
    const subnet = record(items(record(root["subnetSet"])["item"])[0]);
    const vpcID = asString(subnet["vpcId"]);
    if (
      asString(subnet["subnetId"]) !== subnetID ||
      asString(subnet["state"]) !== "available" ||
      !vpcID
    ) {
      throw new Error(`AWS private workspace subnet is unavailable: ${subnetID}`);
    }
    if (asString(subnet["mapPublicIpOnLaunch"]) === "true") {
      throw new Error(`AWS private workspace subnet maps public IPs on launch: ${subnetID}`);
    }
    if (asString(subnet["assignIpv6AddressOnCreation"]) === "true") {
      throw new Error(`AWS private workspace subnet auto-assigns IPv6 addresses: ${subnetID}`);
    }
    let routes = await this.ec2("DescribeRouteTables", {
      "Filter.1.Name": "association.subnet-id",
      "Filter.1.Value.1": subnetID,
    });
    let tables = items(record(routes["routeTableSet"])["item"]).map(record);
    if (tables.length === 0) {
      routes = await this.ec2("DescribeRouteTables", {
        "Filter.1.Name": "vpc-id",
        "Filter.1.Value.1": vpcID,
        "Filter.2.Name": "association.main",
        "Filter.2.Value.1": "true",
      });
      tables = items(record(routes["routeTableSet"])["item"]).map(record);
    }
    if (tables.length !== 1) {
      throw new Error(`AWS private workspace subnet route table is ambiguous: ${subnetID}`);
    }
    const publicDefault = items(record(tables[0]!["routeSet"])["item"])
      .map(record)
      .some(
        (route) =>
          asString(route["state"]) !== "blackhole" &&
          (asString(route["destinationCidrBlock"]) === "0.0.0.0/0" ||
            asString(route["destinationIpv6CidrBlock"]) === "::/0") &&
          asString(route["gatewayId"]).startsWith("igw-"),
      );
    if (publicDefault) {
      throw new Error(
        `AWS private workspace subnet has an internet-gateway default route: ${subnetID}`,
      );
    }
    return vpcID;
  }

  private async assertPrivateWorkspaceSecurityGroups(
    policy: AWSPrivateWorkspaceConfig,
    vpcID: string,
  ): Promise<void> {
    if (policy.securityGroupID === policy.controllerSecurityGroupID) {
      throw new Error("AWS controller and workspace security groups must be distinct");
    }
    const root = await this.ec2("DescribeSecurityGroups", {
      "GroupId.1": policy.securityGroupID,
      "GroupId.2": policy.controllerSecurityGroupID,
    });
    const groups = items(record(root["securityGroupInfo"])["item"]).map(record);
    const workspace = groups.find((group) => asString(group["groupId"]) === policy.securityGroupID);
    const controller = groups.find(
      (group) => asString(group["groupId"]) === policy.controllerSecurityGroupID,
    );
    if (!workspace || !controller) {
      throw new Error("AWS private workspace security groups could not be read");
    }
    if (asString(workspace["vpcId"]) !== vpcID || asString(controller["vpcId"]) !== vpcID) {
      throw new Error(
        "AWS private workspace and controller security groups must share the subnet VPC",
      );
    }
    assertPrivateWorkspaceSecurityGroupShape(workspace);
  }

  private async expectDryRun(action: string, params: Record<string, string>): Promise<void> {
    try {
      await this.ec2(action, params);
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (message.includes("DryRunOperation")) return;
      throw error;
    }
    throw new Error(`AWS ${action} permission preflight did not return DryRunOperation`);
  }

  private async ensureExpectedIdentity(): Promise<void> {
    if (!awsExpectedIdentityConfig(this.env)) return;
    await this.verifiedIdentity();
  }

  async listCrabboxServers(): Promise<ProviderMachine[]> {
    return this.describeAllInstances({
      "Filter.1.Name": "tag:crabbox",
      "Filter.1.Value.1": "true",
      "Filter.2.Name": "instance-state-name",
      "Filter.2.Value.1": "pending",
      "Filter.2.Value.2": "running",
      "Filter.2.Value.3": "stopping",
      "Filter.2.Value.4": "stopped",
    });
  }

  async findCrabboxServerByLease(leaseID: string): Promise<ProviderMachine | undefined> {
    return await this.findLeaseServer(leaseID, false, {});
  }

  async findWorkspaceServerByLease(leaseID: string): Promise<ProviderMachine | undefined> {
    return await this.findLeaseServer(leaseID, true, {});
  }

  private async findLeaseServer(
    leaseID: string,
    privateWorkspace: boolean,
    options: AWSQueryOptions,
    includeTerminal = false,
  ): Promise<ProviderMachine | undefined> {
    const matches = await this.describeAllInstances(
      privateWorkspace
        ? {
            "Filter.1.Name": "tag:crabbox",
            "Filter.1.Value.1": "true",
            "Filter.2.Name": "tag:created_by",
            "Filter.2.Value.1": "crabbox",
            "Filter.3.Name": "tag:crabbox_workspace",
            "Filter.3.Value.1": "true",
            "Filter.4.Name": "tag:access_mode",
            "Filter.4.Value.1": "ssm",
            "Filter.5.Name": "tag:lease",
            "Filter.5.Value.1": leaseID,
            "Filter.6.Name": "instance-state-name",
            "Filter.6.Value.1": "pending",
            "Filter.6.Value.2": "running",
            "Filter.6.Value.3": "stopping",
            "Filter.6.Value.4": "stopped",
            ...(includeTerminal
              ? { "Filter.6.Value.5": "shutting-down", "Filter.6.Value.6": "terminated" }
              : {}),
          }
        : {
            "Filter.1.Name": "tag:crabbox",
            "Filter.1.Value.1": "true",
            "Filter.2.Name": "tag:created_by",
            "Filter.2.Value.1": "crabbox",
            "Filter.3.Name": "tag:lease",
            "Filter.3.Value.1": leaseID,
            "Filter.4.Name": "instance-state-name",
            "Filter.4.Value.1": "pending",
            "Filter.4.Value.2": "running",
            "Filter.4.Value.3": "stopping",
            "Filter.4.Value.4": "stopped",
            ...(includeTerminal
              ? { "Filter.4.Value.5": "shutting-down", "Filter.4.Value.6": "terminated" }
              : {}),
          },
      options,
    );
    if (matches.length > 1) {
      const kind = privateWorkspace ? "private workspace " : "";
      throw new AWSLeaseAuthorityError(`AWS ${kind}recovery is ambiguous for lease ${leaseID}`);
    }
    return matches[0];
  }

  private async describeAllInstances(
    params: Record<string, string>,
    options: AWSQueryOptions = {},
  ): Promise<ProviderMachine[]> {
    const machines: ProviderMachine[] = [];
    const seenTokens = new Set<string>();
    let nextToken = "";
    const incomplete = `aws DescribeInstances inventory incomplete in ${this.region}`;
    for (let page = 0; page < awsDescribeInstancesMaxPages; page++) {
      let described: AWSDescribeInstancesResult;
      try {
        // oxlint-disable-next-line eslint/no-await-in-loop -- EC2 pagination depends on the previous token.
        described = await this.describeInstances(
          {
            ...params,
            ...(nextToken ? { NextToken: nextToken } : {}),
          },
          options,
        );
      } catch (error) {
        if (page === 0) throw error;
        throw new AWSLeaseObservationError(`${incomplete}: page ${page + 1} request failed`);
      }
      machines.push(
        ...described.reservations.flatMap((reservation) =>
          items(record(reservation["instancesSet"])["item"]).map((instance) =>
            this.withRegion(instanceToMachine(instance)),
          ),
        ),
      );
      nextToken = asString(described.root["nextToken"]);
      if (!nextToken) return machines;
      if (seenTokens.has(nextToken)) {
        throw new AWSLeaseObservationError(`${incomplete}: repeated pagination token`);
      }
      seenTokens.add(nextToken);
    }
    throw new AWSLeaseObservationError(
      `${incomplete}: pagination exceeded ${awsDescribeInstancesMaxPages} pages`,
    );
  }

  async refreshSSHIngress(
    config: AWSIngressConfig,
    options: AWSIngressOptions = {},
  ): Promise<void> {
    await this.ensureSecurityGroup(config, options);
  }

  async createServerWithFallback(
    config: LeaseConfig,
    leaseID: string,
    slug: string,
    owner: string,
    options: AWSIngressOptions = {},
  ): Promise<{
    server: ProviderMachine;
    serverType: string;
    market?: string;
    attempts?: ProvisioningAttempt[];
    imageID: string;
  }> {
    const diagnostics = createAWSProvisioningDiagnostics(leaseID, this.region);
    options = { ...options, diagnostics };
    let succeeded = false;
    let transientImageID = "";
    let transientRegistration: AWSTransientAMIRegistration | undefined;
    try {
      // Hard minimums must be verified before creating keys, images or ingress.
      // Ordinary requests retain their advisory metadata and candidate behavior.
      const qualified = config.capacityRequirements
        ? await diagnostics.measure("instance_types", () =>
            this.resourceQualifiedCandidates(config),
          )
        : undefined;
      if (!config.awsPrivate) {
        await diagnostics.measure("key_pair", () =>
          this.ensureSSHKey(
            config.providerKey,
            config.sshPublicKey,
            leaseID,
            options.onOwnedKeyCleanupRequired,
          ),
        );
      }
      const capabilityImageRequired = hasImageRequirements(config.imageRequirements);
      const automaticImageSelection =
        config.selectedImage?.source === "promoted" ||
        Object.keys(config.awsPromotedAMIs).length > 0;
      const quotaCache = new Map<string, Promise<number | undefined>>();
      const quotaForMarket = (market: LeaseConfig["capacityMarket"]) => {
        const code = awsQuotaCodeForMarket(market);
        let quota = quotaCache.get(code);
        if (!quota) {
          quota = diagnostics.measure("quota", () => this.appliedServiceQuota(code));
          quotaCache.set(code, quota);
        }
        return quota;
      };
      // Image preparation does not own ingress. Join every branch even on
      // failure so late image registration settles before transient cleanup.
      const [image, securityGroup, initialQuota] = await Promise.allSettled([
        diagnostics.measure("image", async () =>
          config.awsSnapshot
            ? await (async () => {
                const nonce = crypto.randomUUID();
                const registration = {
                  name: `crabbox-${leaseID.replaceAll("_", "-")}-${nonce}`,
                  snapshotID: config.awsSnapshot,
                  nonce,
                };
                const metadata = await this.snapshotBootMetadata(registration.snapshotID);
                // A read failure leaves no AMI to reconcile or snapshot to hold.
                await options.transientAMIs?.reserve(registration);
                transientRegistration = registration;
                transientImageID = await this.registerSnapshotImage(registration, metadata);
                await options.transientAMIs?.capture(registration, transientImageID);
                return this.waitForImageAvailable(transientImageID);
              })()
            : config.target === "macos" || capabilityImageRequired || automaticImageSelection
              ? ""
              : await this.resolveAMI(config),
        ),
        (async () =>
          options.withIngress
            ? options.withIngress(
                (cidrs) =>
                  diagnostics.measure("security_group", () =>
                    this.ensureSecurityGroup({ ...config, awsSSHCIDRs: cidrs }, options),
                  ),
                diagnostics.record,
              )
            : diagnostics.measure("security_group", () =>
                this.ensureSecurityGroup(config, options),
              ))(),
        quotaForMarket(config.capacityMarket),
      ]);
      if (image.status === "rejected") throw image.reason;
      if (securityGroup.status === "rejected") throw securityGroup.reason;
      if (initialQuota.status === "rejected") throw initialQuota.reason;
      const defaultImageID = image.value;
      const securityGroupID = securityGroup.value;
      const pinnedMacHostID = config.target === "macos" ? config.hostID || config.awsMacHostID : "";
      // An explicit Mac host is tied to one hardware family. Resolve that family once so a
      // defaulted --type cannot send an incompatible instance type to the pinned host.
      const pinnedMacHostType = pinnedMacHostID
        ? await this.macHostInstanceType(pinnedMacHostID)
        : "";
      if (
        pinnedMacHostType &&
        config.serverTypeExplicit &&
        pinnedMacHostType !== config.serverType
      ) {
        throw new Error(
          `EC2 Mac Dedicated Host ${pinnedMacHostID} requires ${pinnedMacHostType}, not requested ${config.serverType}`,
        );
      }
      const candidates =
        qualified?.candidates ??
        (pinnedMacHostType ? [pinnedMacHostType] : awsLaunchCandidates(config));
      const vcpus =
        qualified?.vcpus ??
        (config.target === "macos"
          ? new Map<string, number>()
          : await diagnostics.measure("instance_types", () => this.instanceTypeVCPUs(candidates)));
      const allowCapacityHandoff = !config.awsPrivate && config.target !== "macos";
      const preflightFor = (
        type: string,
        market: LeaseConfig["capacityMarket"],
        quota: number | undefined,
      ) => awsQuotaPreflightAttempt(type, market, this.region, quota, vcpus.get(type));
      const initialPreflight = (type: string) =>
        preflightFor(type, config.capacityMarket, initialQuota.value);
      const hasEligibleCandidate = async (
        signal: AbortSignal,
        serverTypes: string[],
        market: LeaseConfig["capacityMarket"],
        quota: number | undefined,
      ) => {
        const eligible = serverTypes.filter((type) => !preflightFor(type, market, quota));
        if (!eligible.length || !options.canAffordAny) return eligible.length > 0;
        return options.canAffordAny(
          eligible.map((serverType) => ({ ...config, serverType, capacityMarket: market })),
          signal,
        );
      };
      const history = new ProvisioningAttemptHistory();
      const imageCache = new Map<string, string>();
      const missingPromotedImages = new Set<string>();
      const marketFallbackCandidates: string[] = [];
      const pinnedMacOSImageID =
        config.target === "macos" ? config.awsAMI || this.env.CRABBOX_AWS_AMI || "" : "";
      const resolveCandidateImageID = async (candidateConfig: LeaseConfig): Promise<string> => {
        if (defaultImageID) {
          return defaultImageID;
        }
        const promotedImageID =
          config.awsPromotedAMIs[
            awsPromotedAMIConfigKey(this.region, candidateConfig.serverType)
          ] ??
          (!capabilityImageRequired &&
          config.selectedImage?.source === "promoted" &&
          config.selectedImage.region === this.region &&
          candidateConfig.serverType === config.serverType
            ? config.selectedImage.id
            : "");
        if (promotedImageID && !missingPromotedImages.has(promotedImageID)) {
          return promotedImageID;
        }
        if (capabilityImageRequired) {
          throw new Error(
            `no AWS AMI found in ${this.region} for ${candidateConfig.serverType} satisfying the requested image capabilities`,
          );
        }
        if (
          pinnedMacOSImageID &&
          candidateConfig.serverType === config.serverType &&
          !missingPromotedImages.has(pinnedMacOSImageID)
        ) {
          return pinnedMacOSImageID;
        }
        const query =
          candidateConfig.target === "macos"
            ? awsMacOSAMIQuery(candidateConfig.serverType)
            : undefined;
        const cacheKey = query
          ? `${query.name}\0${query.architecture}`
          : `${candidateConfig.os}\0${candidateConfig.architecture}`;
        const cached = imageCache.get(cacheKey);
        if (cached) {
          return cached;
        }
        const imageID = await this.resolveAMI({
          ...candidateConfig,
          awsUseStockImage:
            candidateConfig.awsUseStockImage ||
            automaticImageSelection ||
            Boolean(pinnedMacOSImageID),
        });
        imageCache.set(cacheKey, imageID);
        return imageID;
      };
      const createCandidate = async (
        candidateConfig: LeaseConfig,
        capacityHandoff?: CapacityHandoff,
      ) => {
        let imageID = await diagnostics.measure("image", () =>
          resolveCandidateImageID(candidateConfig),
        );
        if (options.reserveCandidate && !(await options.reserveCandidate(candidateConfig, history)))
          return;
        // Consult alternatives only on a capacity rejection, once per candidate's retry sequence.
        let handoff: Promise<boolean> | undefined;
        const launch = () =>
          diagnostics.measure("instance_create", () =>
            this.createServer(
              candidateConfig,
              leaseID,
              slug,
              owner,
              imageID,
              securityGroupID,
              capacityHandoff ? (signal) => (handoff ??= capacityHandoff(signal)) : undefined,
            ),
          );
        let server: ProviderMachine;
        try {
          server = await launch();
        } catch (error) {
          // Only a definite missing automatic image may change the launch image.
          // Explicit images, snapshots and capability requirements retain their contract.
          if (
            !(
              (error instanceof AWSQueryError && error.code === "InvalidAMIID.NotFound") ||
              error instanceof AWSImageNotFoundError
            ) ||
            capabilityImageRequired ||
            config.awsSnapshot ||
            missingPromotedImages.has(imageID) ||
            awsLeaseImageIdentity(candidateConfig, imageID, this.region).source !== "promoted"
          ) {
            throw error;
          }
          missingPromotedImages.add(imageID);
          history.record(
            {
              region: this.region,
              serverType: candidateConfig.serverType,
              market: candidateConfig.capacityMarket,
              category: "image",
              message: error.message,
            },
            `${candidateConfig.serverType}: ${error.message}`,
          );
          imageID = await diagnostics.measure("image", () =>
            resolveCandidateImageID(candidateConfig),
          );
          server = await launch();
        }
        return { server, imageID };
      };
      for (const [candidateIndex, serverType] of candidates.entries()) {
        const preflight = initialPreflight(serverType);
        if (preflight) {
          history.record(preflight, `${serverType}: ${preflight.message}`);
          if (config.capacityMarket === "spot") {
            marketFallbackCandidates.push(serverType);
          }
          continue;
        }
        const laterCandidates = candidates.slice(candidateIndex + 1);
        const canHandoffWithinMarket = !config.serverTypeExplicit && laterCandidates.length > 0;
        const canCheckFallbackMarket =
          config.capacityMarket === "spot" && config.capacityFallback.startsWith("on-demand");
        const capacityHandoff =
          allowCapacityHandoff && (canHandoffWithinMarket || canCheckFallbackMarket)
            ? async (signal: AbortSignal) => {
                if (
                  canHandoffWithinMarket &&
                  (await hasEligibleCandidate(
                    signal,
                    laterCandidates,
                    config.capacityMarket,
                    initialQuota.value,
                  ))
                )
                  return true;
                if (!canCheckFallbackMarket || signal.aborted) return false;
                // Only quota-blocked later types join the market fallback without a Spot attempt.
                const quota = await quotaForMarket("on-demand");
                return hasEligibleCandidate(
                  signal,
                  config.serverTypeExplicit
                    ? [serverType]
                    : [
                        ...marketFallbackCandidates,
                        serverType,
                        ...laterCandidates.filter(initialPreflight),
                      ],
                  "on-demand",
                  quota,
                );
              }
            : undefined;
        try {
          // oxlint-disable-next-line eslint/no-await-in-loop -- instance-type fallback may need an architecture-specific AMI.
          const created = await createCandidate({ ...config, serverType }, capacityHandoff);
          if (!created) continue;
          const { server, imageID } = created;
          const result: {
            server: ProviderMachine;
            serverType: string;
            market?: string;
            attempts?: ProvisioningAttempt[];
            imageID: string;
          } = { server, serverType, market: config.capacityMarket, imageID };
          succeeded = true;
          return { ...result, ...history.result() };
        } catch (error) {
          const message = error instanceof Error ? error.message : String(error);
          history.record(
            {
              region: this.region,
              serverType,
              market: config.capacityMarket,
              category: awsProvisioningErrorCategory(message) || "fatal",
              message: conciseAWSProvisioningMessage(message),
            },
            `${serverType}: ${message}`,
          );
          if (!isRetryableAWSProvisioningError(message)) {
            marketFallbackCandidates.length = 0;
            break;
          }
          if (config.capacityMarket === "spot" && isAWSMarketFallbackError(message)) {
            marketFallbackCandidates.push(serverType);
          }
        }
      }
      // Retry only candidates whose Spot failure can be recovered by On-Demand.
      if (marketFallbackCandidates.length > 0 && config.capacityFallback.startsWith("on-demand")) {
        for (const [candidateIndex, serverType] of marketFallbackCandidates.entries()) {
          // oxlint-disable-next-line eslint/no-await-in-loop -- on-demand fallback follows its admitted candidate order.
          const quota = await quotaForMarket("on-demand");
          const preflight = preflightFor(serverType, "on-demand", quota);
          if (preflight) {
            history.record(preflight, `on-demand ${serverType}: ${preflight.message}`);
            continue;
          }
          try {
            // oxlint-disable-next-line eslint/no-await-in-loop -- on-demand fallback may need an architecture-specific AMI.
            const created = await createCandidate(
              { ...config, capacityMarket: "on-demand", serverType },
              allowCapacityHandoff &&
                !config.serverTypeExplicit &&
                candidateIndex + 1 < marketFallbackCandidates.length
                ? (signal) =>
                    hasEligibleCandidate(
                      signal,
                      marketFallbackCandidates.slice(candidateIndex + 1),
                      "on-demand",
                      quota,
                    )
                : undefined,
            );
            if (!created) continue;
            const { server, imageID } = created;
            const result: {
              server: ProviderMachine;
              serverType: string;
              market?: string;
              attempts?: ProvisioningAttempt[];
              imageID: string;
            } = { server, serverType, market: "on-demand", imageID };
            succeeded = true;
            return { ...result, ...history.result() };
          } catch (error) {
            const message = error instanceof Error ? error.message : String(error);
            history.record(
              {
                region: this.region,
                serverType,
                market: "on-demand",
                category: awsProvisioningErrorCategory(message) || "fatal",
                message: conciseAWSProvisioningMessage(message),
              },
              `on-demand ${serverType}: ${message}`,
            );
            if (!isRetryableAWSProvisioningError(message)) {
              break;
            }
          }
        }
      }
      if (config.serverTypeExplicit) {
        throw history.error(
          `requested exact AWS instance type ${config.serverType} failed; remove --type to allow class fallback (regional quota limits still apply): `,
        );
      }
      throw history.error();
    } finally {
      if (transientRegistration && transientImageID) {
        const registration = transientRegistration;
        await diagnostics
          .measure("image_cleanup", async () => {
            await this.deregisterTransientAMI(transientImageID);
            await options.transientAMIs?.complete(registration, transientImageID);
          })
          // The reservation remains recoverable if deregistration or readback fails.
          .catch(() => undefined);
      }
      diagnostics.finish(succeeded ? "success" : "failure");
    }
  }

  private async describeInstances(
    params: Record<string, string>,
    options: AWSQueryOptions = {},
  ): Promise<AWSDescribeInstancesResult> {
    const root = await this.ec2("DescribeInstances", params, {
      ...options,
      exactResponseEnvelope: true,
    });
    if (!asString(root["requestId"]).trim()) {
      malformedAWSDescribeInstances("requestId is missing");
    }
    if (!Object.hasOwn(root, "reservationSet")) {
      malformedAWSDescribeInstances("reservationSet is missing");
    }
    const reservationSetValue = root["reservationSet"];
    if (reservationSetValue === "") {
      return { root, reservations: [] };
    }
    if (
      !reservationSetValue ||
      typeof reservationSetValue !== "object" ||
      Array.isArray(reservationSetValue)
    ) {
      malformedAWSDescribeInstances("reservationSet is invalid");
    }
    const reservationSet = reservationSetValue as Record<string, unknown>;
    if (!Object.hasOwn(reservationSet, "item")) {
      malformedAWSDescribeInstances("reservationSet items are missing");
    }
    const reservationValues = items(reservationSet["item"]);
    if (reservationValues.length === 0) {
      malformedAWSDescribeInstances("reservationSet items are empty");
    }
    const validatedReservations: Record<string, unknown>[] = [];
    for (const reservationValue of reservationValues) {
      if (
        !reservationValue ||
        typeof reservationValue !== "object" ||
        Array.isArray(reservationValue)
      ) {
        malformedAWSDescribeInstances("reservation item is invalid");
      }
      const reservation = reservationValue as Record<string, unknown>;
      if (Object.hasOwn(reservation, "ownerId")) {
        const ownerID = asString(reservation["ownerId"]).trim();
        if (!/^\d{12}$/.test(ownerID)) {
          malformedAWSDescribeInstances("ownerId is invalid");
        }
        if (options.expectedAccount && ownerID !== options.expectedAccount) {
          throw new AWSLeaseAuthorityError(
            `ownerId ${ownerID} does not match authenticated account ${options.expectedAccount}`,
          );
        }
      }
      if (!Object.hasOwn(reservation, "instancesSet")) {
        malformedAWSDescribeInstances("instancesSet is missing");
      }
      const instancesSetValue = reservation["instancesSet"];
      if (
        !instancesSetValue ||
        typeof instancesSetValue !== "object" ||
        Array.isArray(instancesSetValue)
      ) {
        malformedAWSDescribeInstances("instancesSet is invalid");
      }
      const instancesSet = instancesSetValue as Record<string, unknown>;
      if (!Object.hasOwn(instancesSet, "item")) {
        malformedAWSDescribeInstances("instance items are missing");
      }
      const instanceValues = items(instancesSet["item"]);
      if (instanceValues.length === 0) {
        malformedAWSDescribeInstances("instance items are empty");
      }
      for (const instanceValue of instanceValues) {
        if (!instanceValue || typeof instanceValue !== "object" || Array.isArray(instanceValue)) {
          malformedAWSDescribeInstances("instance item is invalid");
        }
        const instance = instanceValue as Record<string, unknown>;
        if (!asString(instance["instanceId"]).trim()) {
          malformedAWSDescribeInstances("instanceId is missing");
        }
      }
      validatedReservations.push(reservation);
    }
    return { root, reservations: validatedReservations };
  }

  private async describeServer(
    instanceID: string,
    options: AWSQueryOptions = {},
  ): Promise<AWSInstanceLookup> {
    const described = await this.describeInstances({ "InstanceId.1": instanceID }, options);
    if (described.reservations.length === 0) {
      return { kind: "absent" };
    }
    const instances: ProviderMachine[] = [];
    for (const reservation of described.reservations) {
      for (const instanceValue of items(record(reservation["instancesSet"])["item"])) {
        const instance = record(instanceValue);
        const returnedID = asString(instance["instanceId"]).trim();
        if (returnedID !== instanceID) {
          throw new AWSLeaseAuthorityError(
            `AWS DescribeInstances returned instance ${returnedID} for ${instanceID}`,
          );
        }
        instances.push(this.withRegion(instanceToMachine(instance)));
      }
    }
    if (instances.length !== 1) {
      throw new AWSLeaseAuthorityError(
        `AWS DescribeInstances returned ${instances.length} instances for ${instanceID}`,
      );
    }
    return { kind: "present", server: instances[0]! };
  }

  private async findServersWith(
    ids: string[],
    options: AWSQueryOptions,
    filterByID = false,
  ): Promise<Map<string, ProviderMachine>> {
    if (
      !ids.length ||
      ids.length > awsExactInstanceBatchSize ||
      ids.some((id) => !/^i-[a-f0-9]{8,17}$/.test(id))
    )
      throw new AWSLeaseAuthorityError("invalid exact instance batch");
    const params = filterByID
      ? {
          "Filter.1.Name": "instance-id",
          ...Object.fromEntries(ids.map((id, index) => [`Filter.1.Value.${index + 1}`, id])),
        }
      : Object.fromEntries(ids.map((id, index) => [`InstanceId.${index + 1}`, id]));
    const described = await this.describeInstances(params, options);
    if (Object.hasOwn(described.root, "nextToken") && described.root["nextToken"] !== "")
      throw new AWSLeaseObservationError("unexpected pagination in exact instance batch");
    const result = new Map<string, ProviderMachine>();
    for (const reservation of described.reservations) {
      for (const value of items(record(reservation["instancesSet"])["item"])) {
        const instance = record(value);
        const id = asString(instance["instanceId"]);
        if (!ids.includes(id) || result.has(id))
          throw new AWSLeaseAuthorityError("unexpected or duplicate exact instance identity");
        result.set(id, this.withRegion(instanceToMachine(instance)));
      }
    }
    return result;
  }

  private async sshKeyAbsentWith(
    name: string,
    leaseID: string,
    options: AWSQueryOptions,
  ): Promise<boolean> {
    if (name !== providerKeyForLease(leaseID))
      throw new AWSLeaseAuthorityError("invalid owned key identity");
    try {
      await this.ec2("DescribeKeyPairs", { "KeyName.1": name }, options);
      return false;
    } catch (error) {
      if (error instanceof AWSQueryError && error.code === "InvalidKeyPair.NotFound") return true;
      throw error;
    }
  }

  async getServer(instanceID: string): Promise<ProviderMachine> {
    const lookup = await this.describeServer(instanceID);
    if (lookup.kind === "present") return lookup.server;
    throw new AWSLeaseObservationError(`aws instance not found: ${instanceID}`);
  }

  async findServer(instanceID: string): Promise<ProviderMachine | undefined> {
    return await this.findServerWith(instanceID, {});
  }

  private async findServerWith(
    instanceID: string,
    options: AWSQueryOptions,
  ): Promise<ProviderMachine | undefined> {
    try {
      const lookup = await this.describeServer(instanceID, options);
      return lookup.kind === "present" ? lookup.server : undefined;
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (isAWSInstanceNotFoundError(message)) return undefined;
      throw error;
    }
  }

  async waitForServerVisibility(instanceID: string): Promise<ProviderMachine> {
    return await this.waitForServerVisibilityWith(instanceID, {});
  }

  private async waitForServerVisibilityWith(
    instanceID: string,
    options: AWSQueryOptions,
  ): Promise<ProviderMachine> {
    for (const delay of awsInstanceVisibilityBackoffMs) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- newly allocated IDs propagate through EC2 reads.
      const server = await this.findServerWith(instanceID, options);
      if (server) return server;
      // oxlint-disable-next-line eslint/no-await-in-loop -- reuse the existing bounded EC2 observation schedule.
      await sleep(delay);
    }
    const server = await this.findServerWith(instanceID, options);
    if (server) return server;
    throw new AWSLeaseObservationError(`aws instance not found: ${instanceID}`);
  }

  async waitForServerIP(
    instanceID: string,
    allowPrivateAddress = false,
    checkReadiness?: AWSReadinessCheck,
  ): Promise<ProviderMachine> {
    const deadline = Date.now() + 600_000;
    let rootDeadline = deadline;
    let addressedServer: ProviderMachine | undefined;
    let interval = 250;
    /* oxlint-disable eslint/no-await-in-loop -- Polling serially revalidates lease authority around each provider read. */
    while (Date.now() < rootDeadline) {
      await checkReadiness?.();
      const server = await this.findServer(instanceID);
      if (server) await this.assertAcquireState(server);
      await checkReadiness?.();
      if (Date.now() >= deadline) break;
      const address = server?.host || (allowPrivateAddress ? server?.privateHost : "");
      if (server && address) {
        addressedServer = {
          ...server,
          host: address,
          creationEvents: observedRunning(server.status),
        };
        if (server.awsRootVolumeID && server.awsRootDeviceName) return addressedServer;
        // Root metadata can lag the address, but remains optional for acquisition.
        rootDeadline = Math.min(rootDeadline, Date.now() + 60_000);
      }
      // Request-layer retries and throttle errors remain authoritative.
      await sleep(Math.min(interval, Math.max(0, rootDeadline - Date.now())));
      interval = Math.min(interval * 2, 5_000);
    }
    /* oxlint-enable eslint/no-await-in-loop */
    await checkReadiness?.();
    if (addressedServer) {
      console.warn(
        `aws acquisition instance=${instanceID}: original root disk mapping unavailable after bounded wait; continuing without original root identity`,
      );
      return addressedServer;
    }
    throw new Error(`timed out waiting for AWS instance network address: ${instanceID}`);
  }

  async waitForSSMOnline(instanceID: string, checkReadiness?: AWSReadinessCheck): Promise<void> {
    const deadline = Date.now() + 10 * 60_000;
    const checkInstance = this.acquireStatePoll(instanceID);
    /* oxlint-disable eslint/no-await-in-loop -- Polling serially revalidates lease authority around each provider read. */
    while (Date.now() < deadline) {
      await checkReadiness?.();
      await checkInstance();
      let result: Record<string, unknown>;
      try {
        result = await this.ssm("DescribeInstanceInformation", {
          Filters: [{ Key: "InstanceIds", Values: [instanceID] }],
          MaxResults: 5,
        });
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        if (!isAWSManagedNodePendingError(message)) {
          throw error;
        }
        result = {};
      }
      await checkReadiness?.();
      const instances = items(result["InstanceInformationList"]).map(record);
      if (
        instances.some(
          (instance) =>
            asString(instance["InstanceId"]) === instanceID &&
            asString(instance["PingStatus"]) === "Online",
        )
      ) {
        return;
      }
      await sleep(5_000);
    }
    /* oxlint-enable eslint/no-await-in-loop */
    throw new Error(`timed out waiting for AWS SSM managed-node readiness: ${instanceID}`);
  }

  private acquireStatePoll(instanceID: string): AWSReadinessCheck {
    let nextCheck = Date.now() + 15_000;
    return async () => {
      if (Date.now() < nextCheck) return;
      const server = await this.findServer(instanceID);
      if (server) await this.assertAcquireState(server);
      nextCheck = Date.now() + 15_000;
    };
  }

  private async assertAcquireState(server: ProviderMachine): Promise<void> {
    let terminal = server.status === "shutting-down" || server.status === "terminated";
    let reason = server.awsStateReasonCode ?? "";
    let message = server.awsStateReasonMessage ?? "";
    if (server.awsSpotInstanceRequestID) {
      // Preserve terminal evidence even when an older IAM policy cannot read Spot diagnostics.
      const root = await this.ec2("DescribeSpotInstanceRequests", {
        "SpotInstanceRequestId.1": server.awsSpotInstanceRequestID,
      }).catch(() => undefined);
      for (const value of items(record(root?.["spotInstanceRequestSet"])["item"])) {
        const request = record(value);
        const status = record(request["status"]);
        const code = asString(status["code"]);
        if (
          asString(request["spotInstanceRequestId"]) === server.awsSpotInstanceRequestID &&
          asString(request["instanceId"]) === server.cloudID &&
          asString(request["state"]) === "closed" &&
          code.startsWith("instance-terminated-")
        ) {
          terminal = true;
          reason = code;
          message = asString(status["message"]);
        }
      }
    }
    if (terminal) {
      throw new Error(
        `AWS instance ${server.cloudID} cannot finish acquiring: state=${server.status}; ${reason} ${message}`.trim(),
      );
    }
  }

  async assertPrivateWorkspaceRootVolume(
    server: ProviderMachine,
    leaseID: string,
    expectedRootGB: number,
  ): Promise<void> {
    if (!server.awsRootVolumeID || server.awsRootDeleteOnTermination !== true) {
      throw new Error("AWS private workspace root volume mapping is outside deployment policy");
    }
    const root = await this.ec2("DescribeVolumes", { "VolumeId.1": server.awsRootVolumeID });
    const volume = record(items(record(root["volumeSet"])["item"])[0]);
    const labels = tagMap(volume["tagSet"]);
    if (
      asString(volume["volumeId"]) !== server.awsRootVolumeID ||
      asString(volume["volumeType"]) !== "gp3" ||
      positiveInt(asString(volume["size"])) !== expectedRootGB ||
      asString(volume["encrypted"]) !== "true" ||
      labels["lease"] !== leaseID ||
      labels["crabbox"] !== "true" ||
      labels["created_by"] !== "crabbox" ||
      labels["crabbox_workspace"] !== "true" ||
      labels["access_mode"] !== "ssm"
    ) {
      throw new Error("AWS private workspace root volume is outside deployment policy");
    }
  }

  async runSSMBootstrap(
    instanceID: string,
    leaseID: string,
    command: string,
    logGroup: string,
    checkReadiness?: AWSReadinessCheck,
  ): Promise<{ commandID: string; status: string }> {
    const bootstrapScript = [
      "set -euo pipefail",
      "cloud-init status --wait",
      "/usr/local/bin/crabbox-ready",
      command,
    ].join("\n");
    const guardedCommand = `/bin/bash -lc ${shellQuote(bootstrapScript)}`;
    if (!command.trim() || new TextEncoder().encode(guardedCommand).byteLength > 24 * 1024) {
      throw new Error("AWS SSM workspace bootstrap command is empty or too large");
    }
    await checkReadiness?.();
    const sent = await this.ssm("SendCommand", {
      CloudWatchOutputConfig: {
        CloudWatchLogGroupName: logGroup,
        CloudWatchOutputEnabled: true,
      },
      Comment: `Crabbox workspace ${leaseID}`,
      DocumentName: "AWS-RunShellScript",
      InstanceIds: [instanceID],
      Parameters: {
        commands: [guardedCommand],
        executionTimeout: ["900"],
      },
      TimeoutSeconds: 900,
    });
    await checkReadiness?.();
    const commandID = asString(record(sent["Command"])["CommandId"]);
    if (!commandID) {
      throw new Error("AWS SSM SendCommand returned no command ID");
    }
    const deadline = Date.now() + 17 * 60_000;
    const checkInstance = this.acquireStatePoll(instanceID);
    /* oxlint-disable eslint/no-await-in-loop -- Polling serially revalidates lease authority around each provider read. */
    while (Date.now() < deadline) {
      await checkReadiness?.();
      await checkInstance();
      try {
        const invocation = await this.ssm("GetCommandInvocation", {
          CommandId: commandID,
          InstanceId: instanceID,
        });
        await checkReadiness?.();
        const status = asString(invocation["Status"]);
        if (status === "Success") {
          return { commandID, status };
        }
        if (["Cancelled", "Failed", "TimedOut", "Cancelling"].includes(status)) {
          const detail = asString(invocation["StatusDetails"]) || status || "unknown";
          throw new Error(`AWS SSM workspace bootstrap failed: ${detail}`);
        }
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        if (!message.includes("InvocationDoesNotExist")) throw error;
      }
      await sleep(2_000);
    }
    /* oxlint-enable eslint/no-await-in-loop */
    throw new Error(`timed out waiting for AWS SSM workspace bootstrap: ${commandID}`);
  }

  // The portable-pool adapter owns binding, generation and script validation.
  async runPoolAccessCommand(instanceID: string, command: string): Promise<string> {
    const sent = await this.ssm("SendCommand", {
      DocumentName: "AWS-RunShellScript",
      InstanceIds: [instanceID],
      TimeoutSeconds: 30,
      Parameters: { commands: [`/bin/bash -c ${shellQuote(command)}`], executionTimeout: ["30"] },
    });
    const commandID = asString(record(sent["Command"])["CommandId"]);
    if (!commandID) throw new Error("pool SSM command outcome unknown");
    const deadline = Date.now() + 30_000;
    /* oxlint-disable eslint/no-await-in-loop -- bounded SSM completion observation. */
    while (Date.now() < deadline) {
      try {
        const invocation = await this.ssm("GetCommandInvocation", {
          CommandId: commandID,
          InstanceId: instanceID,
        });
        if (invocation["Status"] === "Success")
          return asString(invocation["StandardOutputContent"]).trim();
        if (["Failed", "Cancelled", "TimedOut"].includes(asString(invocation["Status"])))
          throw new Error("pool SSM command failed");
      } catch (error) {
        if (!(error instanceof Error) || !error.message.includes("InvocationDoesNotExist"))
          throw error;
      }
      await sleep(1_000);
    }
    /* oxlint-enable eslint/no-await-in-loop */
    throw new Error("pool SSM command completion uncertain");
  }

  async hourlySpotPriceUSD(instanceType: string): Promise<number | undefined> {
    return withPricingDeadline(async (signal) => {
      // Keep the quote's identity check separate from cached lifecycle verification.
      const client = new EC2SpotClient(this.env, this.region, this.credentialSnapshot, signal);
      const root = await client.ec2("DescribeSpotPriceHistory", {
        "InstanceType.1": instanceType,
        MaxResults: "1",
        "ProductDescription.1": "Linux/UNIX",
        StartTime: new Date().toISOString(),
      });
      const item = items(record(root["spotPriceHistorySet"])["item"])[0];
      return positiveFloat(asString(record(item)["spotPrice"]));
    });
  }

  async deleteServer(instanceID: string): Promise<void> {
    if (this.env.CRABBOX_AWS_QUALIFICATION_TRANSPORT) {
      await this.terminateServerAndWait(instanceID);
      return;
    }
    await this.ec2("TerminateInstances", { "InstanceId.1": instanceID });
  }

  private async retainedServerIdentityWith(
    instanceID: string,
    leaseID: string,
    options: AWSQueryOptions,
  ): Promise<string> {
    const root = await this.ec2("DescribeInstances", { "InstanceId.1": instanceID }, options);
    const instances = items(record(root["reservationSet"])["item"]).flatMap((reservation) =>
      items(record(record(reservation)["instancesSet"])["item"]).map(record),
    );
    if (instances.length !== 1)
      throw new AWSLeaseObservationError("retained AWS instance is not uniquely visible");
    const instance = instances[0]!;
    const mappings = items(record(instance["blockDeviceMapping"])["item"]).map(record);
    const rootName = asString(instance["rootDeviceName"]);
    const rootMapping = mappings[0];
    const ebs = record(rootMapping?.["ebs"]);
    const volumeID = asString(ebs["volumeId"]);
    const instanceType = asString(instance["instanceType"]);
    if (
      asString(instance["instanceId"]) !== instanceID ||
      tagMap(instance["tagSet"])["lease"] !== leaseID ||
      asString(instance["rootDeviceType"]) !== "ebs" ||
      asString(instance["instanceLifecycle"]) ||
      asString(instance["spotInstanceRequestId"]) ||
      asString(record(instance["placement"])["hostId"]) ||
      instanceType.startsWith("mac") ||
      mappings.length !== 1 ||
      asString(rootMapping?.["deviceName"]) !== rootName ||
      !rootName ||
      !/^vol-[a-f0-9]+$/.test(volumeID) ||
      asString(ebs["deleteOnTermination"]) !== "true"
    ) {
      throw new AWSLeaseAuthorityError(
        "lifetime retention requires an on-demand EBS-only instance with one owned root disk; Mac, Spot, and extra disks are unsupported",
      );
    }
    const types = await this.ec2(
      "DescribeInstanceTypes",
      { "InstanceType.1": instanceType },
      options,
    );
    const typeItems = items(record(types["instanceTypeSet"])["item"]).map(record);
    if (
      typeItems.length !== 1 ||
      asString(typeItems[0]!["instanceType"]) !== instanceType ||
      asString(typeItems[0]!["instanceStorageSupported"]) !== "false"
    ) {
      throw new AWSLeaseAuthorityError(
        "lifetime retention cannot stop instances with local instance-store data",
      );
    }
    const volumes = await this.ec2("DescribeVolumes", { "VolumeId.1": volumeID }, options);
    const volumeItems = items(record(volumes["volumeSet"])["item"]).map(record);
    const volume = volumeItems[0];
    const attachments = items(record(volume?.["attachmentSet"])["item"]).map(record);
    if (
      volumeItems.length !== 1 ||
      asString(volume?.["volumeId"]) !== volumeID ||
      tagMap(volume?.["tagSet"])["lease"] !== leaseID ||
      attachments.length !== 1 ||
      asString(attachments[0]!["instanceId"]) !== instanceID ||
      asString(attachments[0]!["device"]) !== rootName ||
      asString(attachments[0]!["status"]) !== "attached"
    ) {
      throw new AWSLeaseAuthorityError("retained root disk ownership or attachment changed");
    }
    return `${instanceID}:${volumeID}:${rootName}`;
  }

  private async confirmRetainedVolumeDeletedWith(
    identity: string,
    options: AWSQueryOptions,
  ): Promise<void> {
    const match = /^i-[a-f0-9]+:(vol-[a-f0-9]+):\/dev\/[a-z0-9]+$/.exec(identity);
    if (!match) throw new AWSLeaseAuthorityError("invalid retained AWS disk identity");
    try {
      await this.ec2("DescribeVolumes", { "VolumeId.1": match[1]! }, options);
    } catch (error) {
      if (error instanceof AWSQueryError && error.code === "InvalidVolume.NotFound") return;
      throw error;
    }
    throw new AWSLeaseObservationError("retained root volume deletion has not been confirmed");
  }

  private async retainedVolumePresentWith(
    identity: string,
    leaseID: string,
    options: AWSQueryOptions,
  ): Promise<boolean> {
    return (await this.originalRootVolumeWith(identity, leaseID, options)) !== undefined;
  }

  private async deleteReleasedRootVolumeWith(
    identity: string,
    leaseID: string,
    assertOwner: () => Promise<void>,
    options: AWSQueryOptions,
  ): Promise<void> {
    await withProviderOperationDeadline(5 * 60_000, async () => {
      let volume = await this.originalRootVolumeWith(identity, leaseID, options);
      if (!volume) return;
      const state = asString(volume["status"]);
      if (
        !["available", "deleting"].includes(state) ||
        items(record(volume["attachmentSet"])["item"]).length !== 0
      )
        throw new AWSLeaseObservationError(
          "original AWS root volume is not detached and available",
        );
      if (state === "available") {
        await assertOwner();
        await this.ec2("DeleteVolume", { VolumeId: asString(volume["volumeId"]) }, options);
      }
      // Accepted deletion is asynchronous. Resume observation without another
      // mutation if an earlier cleanup already left this exact disk deleting.
      for (;;) {
        // oxlint-disable-next-line eslint/no-await-in-loop -- observe the same owned volume until deletion or the operation deadline.
        volume = await this.originalRootVolumeWith(identity, leaseID, options);
        if (!volume) return;
        if (items(record(volume["attachmentSet"])["item"]).length !== 0)
          throw new AWSLeaseAuthorityError("original AWS root volume attachment changed");
        // oxlint-disable-next-line eslint/no-await-in-loop -- cancellation and the inherited operation deadline bound each wait.
        await providerSleep(
          2_000,
          providerRequestSignal(3_000, this.requestSignal, "aws", "root volume deletion"),
        );
      }
    });
  }

  private async originalRootVolumeWith(
    identity: string,
    leaseID: string,
    options: AWSQueryOptions,
  ): Promise<Record<string, unknown> | undefined> {
    const match = /^(i-[a-f0-9]+):(vol-[a-f0-9]+):(\/dev\/[a-z0-9]+)$/.exec(identity);
    if (!match) throw new AWSLeaseAuthorityError("invalid retained AWS disk identity");
    try {
      const result = await this.ec2("DescribeVolumes", { "VolumeId.1": match[2]! }, options);
      const volumes = items(record(result["volumeSet"])["item"]).map(record);
      if (
        volumes.length !== 1 ||
        asString(volumes[0]!["volumeId"]) !== match[2] ||
        tagMap(volumes[0]!["tagSet"])["lease"] !== leaseID
      )
        throw new AWSLeaseAuthorityError("retained AWS root volume readback ownership mismatch");
      const attachments = items(record(volumes[0]!["attachmentSet"])["item"]).map(record);
      if (
        attachments.length > 1 ||
        attachments.some(
          (attachment) =>
            asString(attachment["instanceId"]) !== match[1] ||
            asString(attachment["device"]) !== match[3],
        )
      )
        throw new AWSLeaseAuthorityError("original AWS root volume attachment changed");
      return volumes[0]!;
    } catch (error) {
      if (error instanceof AWSQueryError && error.code === "InvalidVolume.NotFound")
        return undefined;
      throw error;
    }
  }

  private async checkRetainedStopPermissionWith(
    instanceID: string,
    leaseID: string,
    options: AWSQueryOptions,
  ): Promise<string> {
    const identity = await this.retainedServerIdentityWith(instanceID, leaseID, options);
    try {
      await this.ec2("StopInstances", { "InstanceId.1": instanceID, DryRun: "true" }, options);
    } catch (error) {
      if (error instanceof AWSQueryError && error.code === "DryRunOperation") return identity;
      throw error;
    }
    throw new AWSLeaseAuthorityError(
      "AWS StopInstances permission check did not return DryRunOperation",
    );
  }

  private async stopRetainedServerWith(
    instanceID: string,
    leaseID: string,
    identity: string,
    assertOwner: () => Promise<void>,
    options: AWSQueryOptions,
  ): Promise<void> {
    if ((await this.retainedServerIdentityWith(instanceID, leaseID, options)) !== identity) {
      throw new AWSLeaseAuthorityError("retained root disk changed before stop dispatch");
    }
    await assertOwner();
    const stopped = await this.ec2("StopInstances", { "InstanceId.1": instanceID }, options);
    const ids = items(record(stopped["instancesSet"])["item"]).map((item) =>
      asString(record(item)["instanceId"]),
    );
    if (ids.length !== 1 || ids[0] !== instanceID) {
      throw new AWSLeaseObservationError(
        `AWS StopInstances did not confirm instance ${instanceID}`,
      );
    }
  }

  async terminateServerAndWait(instanceID: string): Promise<void> {
    await this.terminateServerAndWaitWith(instanceID, {});
  }

  private async terminateServerAndWaitWith(
    instanceID: string,
    options: AWSQueryOptions,
  ): Promise<void> {
    // NotFound before acknowledgement can be creation propagation, not termination.
    let terminated: Record<string, unknown>;
    try {
      terminated = await this.ec2("TerminateInstances", { "InstanceId.1": instanceID }, options);
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (isAWSInstanceNotFoundError(message)) {
        throw new AWSLeaseObservationError(message, { cause: error });
      }
      throw error;
    }
    const returnedIDs = items(record(terminated["instancesSet"])["item"])
      .map((item) => asString(record(item)["instanceId"]))
      .filter(Boolean);
    if (!returnedIDs.includes(instanceID)) {
      throw new AWSLeaseObservationError(
        `AWS TerminateInstances did not confirm instance ${instanceID}`,
      );
    }
    for (const delay of awsInstanceVisibilityBackoffMs) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- termination confirmation is ordered.
      const server = await this.findServerWith(instanceID, options);
      if (!server || server.status === "terminated") return;
      // oxlint-disable-next-line eslint/no-await-in-loop -- wait between termination reads.
      await sleep(delay);
    }
    const server = await this.findServerWith(instanceID, options);
    if (!server || server.status === "terminated") return;
    throw new AWSLeaseObservationError(
      `timed out confirming AWS instance termination: ${instanceID}`,
    );
  }

  async createDiskSnapshot(
    instanceID: string,
    name: string,
    ownership?: ProviderCheckpointOwnership,
  ): Promise<ProviderImage> {
    const source = await this.instanceRootVolumeMetadata(instanceID);
    const params: Record<string, string> = {
      VolumeId: source.volumeID,
      Description: `Crabbox checkpoint from ${instanceID}`,
      "TagSpecification.1.ResourceType": "snapshot",
      "TagSpecification.1.Tag.1.Key": "crabbox",
      "TagSpecification.1.Tag.1.Value": "true",
      "TagSpecification.1.Tag.2.Key": "created_by",
      "TagSpecification.1.Tag.2.Value": "crabbox",
      "TagSpecification.1.Tag.3.Key": "Name",
      "TagSpecification.1.Tag.3.Value": name,
      "TagSpecification.1.Tag.4.Key": "crabbox_root_device_name",
      "TagSpecification.1.Tag.4.Value": source.rootDeviceName,
      "TagSpecification.1.Tag.5.Key": "crabbox_architecture",
      "TagSpecification.1.Tag.5.Value": source.architecture,
    };
    if (ownership) {
      params["TagSpecification.1.Tag.6.Key"] = "crabbox_checkpoint_id";
      params["TagSpecification.1.Tag.6.Value"] = ownership.checkpointID;
      params["TagSpecification.1.Tag.7.Key"] = "crabbox_checkpoint_token";
      params["TagSpecification.1.Tag.7.Value"] = ownership.tokenHash;
      params["TagSpecification.1.Tag.8.Key"] = "crabbox_checkpoint_lease";
      params["TagSpecification.1.Tag.8.Value"] = ownership.sourceLeaseID;
    }
    const root = await this.ec2("CreateSnapshot", params);
    const snapshotID = asString(root["snapshotId"]);
    if (!snapshotID) {
      throw new Error("aws returned no snapshot id");
    }
    return {
      id: snapshotID,
      name,
      state: asString(root["status"]) || "pending",
      provider: "aws",
      kind: "aws-ebs-snapshot",
      region: this.region,
      resourceID: snapshotID,
      immutableID: snapshotID,
      ...(ownership
        ? {
            checkpointOwnershipHash: ownership.tokenHash,
            checkpointSourceLeaseID: ownership.sourceLeaseID,
          }
        : {}),
      snapshots: [snapshotID],
    };
  }

  async createImage(
    instanceID: string,
    name: string,
    noReboot: boolean,
    ownership?: ProviderCheckpointOwnership,
  ): Promise<ProviderImage> {
    const params: Record<string, string> = {
      InstanceId: instanceID,
      Name: name,
      NoReboot: noReboot ? "true" : "false",
      "TagSpecification.1.ResourceType": "image",
      "TagSpecification.1.Tag.1.Key": "crabbox",
      "TagSpecification.1.Tag.1.Value": "true",
      "TagSpecification.1.Tag.2.Key": "created_by",
      "TagSpecification.1.Tag.2.Value": "crabbox",
      "TagSpecification.1.Tag.3.Key": "Name",
      "TagSpecification.1.Tag.3.Value": name,
    };
    if (ownership) {
      params["TagSpecification.1.Tag.4.Key"] = "crabbox_checkpoint_id";
      params["TagSpecification.1.Tag.4.Value"] = ownership.checkpointID;
      params["TagSpecification.1.Tag.5.Key"] = "crabbox_checkpoint_token";
      params["TagSpecification.1.Tag.5.Value"] = ownership.tokenHash;
      params["TagSpecification.1.Tag.6.Key"] = "crabbox_checkpoint_lease";
      params["TagSpecification.1.Tag.6.Value"] = ownership.sourceLeaseID;
      params["TagSpecification.2.ResourceType"] = "snapshot";
      params["TagSpecification.2.Tag.1.Key"] = "crabbox";
      params["TagSpecification.2.Tag.1.Value"] = "true";
      params["TagSpecification.2.Tag.2.Key"] = "created_by";
      params["TagSpecification.2.Tag.2.Value"] = "crabbox";
      params["TagSpecification.2.Tag.3.Key"] = "crabbox_checkpoint_id";
      params["TagSpecification.2.Tag.3.Value"] = ownership.checkpointID;
      params["TagSpecification.2.Tag.4.Key"] = "crabbox_checkpoint_token";
      params["TagSpecification.2.Tag.4.Value"] = ownership.tokenHash;
      params["TagSpecification.2.Tag.5.Key"] = "crabbox_checkpoint_lease";
      params["TagSpecification.2.Tag.5.Value"] = ownership.sourceLeaseID;
    }
    const root = await this.ec2("CreateImage", params);
    const imageID = asString(root["imageId"]);
    if (!imageID) {
      throw new Error("aws returned no image id");
    }
    return {
      id: imageID,
      name,
      state: "pending",
      provider: "aws",
      kind: "aws-ami",
      region: this.region,
      resourceID: imageID,
      immutableID: imageID,
      ...(ownership
        ? {
            checkpointOwnershipHash: ownership.tokenHash,
            checkpointSourceLeaseID: ownership.sourceLeaseID,
          }
        : {}),
    };
  }

  async getImage(imageID: string): Promise<ProviderImage> {
    if (imageID.startsWith("snap-")) {
      return await this.getSnapshot(imageID);
    }
    const root = await this.ec2("DescribeImages", {
      "ImageId.1": imageID,
    });
    const matches = items(record(root["imagesSet"])["item"]);
    if (matches.length > 1) throw new Error("AWS returned ambiguous image identity");
    const image = record(matches[0]);
    const id = asString(image["imageId"]);
    if (!id) {
      throw new Error(`aws image not found: ${imageID}`);
    }
    if (id !== imageID) throw new Error("AWS returned a different image identity");
    return {
      id,
      name: asString(image["name"]),
      state: asString(image["imageState"]),
      provider: "aws",
      kind: "aws-ami",
      region: this.region,
      resourceID: id,
      immutableID: id,
      ...(asString(image["imageOwnerId"]) || asString(image["ownerId"])
        ? { accountID: asString(image["imageOwnerId"]) || asString(image["ownerId"]) }
        : {}),
      ...(tagValue(image, "crabbox_checkpoint_token")
        ? { checkpointOwnershipHash: tagValue(image, "crabbox_checkpoint_token") }
        : {}),
      ...(tagValue(image, "crabbox_checkpoint_lease")
        ? { checkpointSourceLeaseID: tagValue(image, "crabbox_checkpoint_lease") }
        : {}),
      architecture: asString(image["architecture"]),
      snapshots: imageSnapshotIDs(image),
    };
  }

  async deleteImage(imageID: string, knownSnapshotIDs?: string[]): Promise<void> {
    if (imageID.startsWith("snap-")) {
      await this.deleteSnapshotWithRetry(imageID);
      return;
    }
    const snapshotIDs =
      knownSnapshotIDs === undefined
        ? ((await this.getImage(imageID)).snapshots ?? [])
        : uniqueStrings(knownSnapshotIDs);
    await this.ec2("DeregisterImage", { ImageId: imageID }).catch((error: unknown) => {
      const message = error instanceof Error ? error.message : String(error);
      if (!message.includes("InvalidAMIID.NotFound")) {
        throw error;
      }
    });
    for (const snapshotID of snapshotIDs) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- EBS snapshot deletes are independent cleanup calls.
      await this.deleteSnapshotWithRetry(snapshotID);
    }
  }

  async findCheckpointImage(
    name: string,
    strategy: "image" | "disk-snapshot",
    ownership: ProviderCheckpointOwnership,
  ): Promise<ProviderImage | undefined> {
    const filters: Record<string, string> = {
      "Filter.1.Name": "tag:crabbox_checkpoint_id",
      "Filter.1.Value.1": ownership.checkpointID,
      "Filter.2.Name": "tag:crabbox_checkpoint_token",
      "Filter.2.Value.1": ownership.tokenHash,
      "Filter.3.Name": "tag:crabbox_checkpoint_lease",
      "Filter.3.Value.1": ownership.sourceLeaseID,
      "Filter.4.Name": strategy === "image" ? "name" : "tag:Name",
      "Filter.4.Value.1": name,
    };
    const root = await this.ec2(strategy === "image" ? "DescribeImages" : "DescribeSnapshots", {
      ...filters,
      ...(strategy === "image" ? { "Owner.1": "self" } : { "Owner.1": "self" }),
    });
    const entries = items(record(root[strategy === "image" ? "imagesSet" : "snapshotSet"])["item"]);
    if (entries.length !== 1) {
      if (entries.length > 1)
        throw new Error("multiple resources match the checkpoint ownership reservation");
      return undefined;
    }
    const entry = record(entries[0]);
    const id = asString(entry[strategy === "image" ? "imageId" : "snapshotId"]);
    return id ? await this.getImage(id) : undefined;
  }

  async enableFastSnapshotRestore(
    snapshotIDs: string[],
    availabilityZones: string[],
  ): Promise<ProviderFastSnapshotRestore[]> {
    const snapshots = uniqueStrings(snapshotIDs);
    const zones = uniqueStrings(availabilityZones);
    if (snapshots.length === 0 || zones.length === 0) {
      return [];
    }
    const params: Record<string, string> = {};
    snapshots.forEach((snapshotID, index) => {
      params[`SourceSnapshotId.${index + 1}`] = snapshotID;
    });
    zones.forEach((zone, index) => {
      params[`AvailabilityZone.${index + 1}`] = zone;
    });
    const root = await this.ec2("EnableFastSnapshotRestores", params);
    const successes = fastSnapshotRestoreItems(root, "enableFastSnapshotRestoreSuccessSet");
    const errors = fastSnapshotRestoreItems(root, "enableFastSnapshotRestoreErrorSet");
    if (errors.length > 0) {
      const message = errors
        .map((error) =>
          [
            error.snapshotID,
            error.availabilityZone,
            error.stateTransitionReason || error.state || "failed",
          ]
            .filter(Boolean)
            .join(":"),
        )
        .join(", ");
      throw new Error(`aws fast snapshot restore failed: ${message}`);
    }
    return successes.length > 0
      ? successes
      : snapshots.flatMap((snapshotID) =>
          zones.map((availabilityZone) => ({
            snapshotID,
            availabilityZone,
            state: "enabling",
          })),
        );
  }

  async fastSnapshotRestoreStatus(
    snapshotIDs: string[],
    availabilityZones: string[] = [],
  ): Promise<ProviderFastSnapshotRestore[]> {
    if (this.env.CRABBOX_AWS_QUALIFICATION_TRANSPORT) {
      return [];
    }
    const snapshots = uniqueStrings(snapshotIDs);
    const zones = uniqueStrings(availabilityZones);
    if (snapshots.length === 0) {
      return [];
    }
    const params: Record<string, string> = {
      "Filter.1.Name": "snapshot-id",
    };
    snapshots.forEach((snapshotID, index) => {
      params[`Filter.1.Value.${index + 1}`] = snapshotID;
    });
    if (zones.length > 0) {
      params["Filter.2.Name"] = "availability-zone";
      zones.forEach((zone, index) => {
        params[`Filter.2.Value.${index + 1}`] = zone;
      });
    }
    const statuses: ProviderFastSnapshotRestore[] = [];
    let nextToken = "";
    for (let page = 0; page < 100; page++) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- EC2 pagination depends on the previous token.
      const root = await this.ec2("DescribeFastSnapshotRestores", {
        ...params,
        ...(nextToken ? { NextToken: nextToken } : {}),
      });
      statuses.push(...fastSnapshotRestoreItems(root, "fastSnapshotRestoreSet"));
      nextToken = asString(root["nextToken"]);
      if (!nextToken) {
        return statuses;
      }
    }
    throw new Error("aws fast snapshot restore status pagination exceeded 100 pages");
  }

  async listMacHosts(serverType = "", state = ""): Promise<AWSMacHost[]> {
    const params: Record<string, string> = {};
    let filter = 1;
    if (serverType) {
      params[`Filter.${filter}.Name`] = "instance-type";
      params[`Filter.${filter}.Value.1`] = serverType;
      filter++;
    }
    if (state) {
      params[`Filter.${filter}.Name`] = "state";
      params[`Filter.${filter}.Value.1`] = state;
    }
    const root = await this.ec2("DescribeHosts", params);
    return items(record(root["hostSet"])["item"])
      .map((host) => this.macHostFromDescribeHost(host))
      .filter((host) => host.instanceType.startsWith("mac"));
  }

  async listMacHostOfferings(serverType = "mac2.metal"): Promise<AWSMacHostOffering[]> {
    const root = await this.ec2("DescribeInstanceTypeOfferings", {
      LocationType: "availability-zone",
      "Filter.1.Name": "instance-type",
      "Filter.1.Value.1": serverType,
    });
    return awsMacHostOfferingsFromDescribeInstanceTypeOfferings(root, this.region);
  }

  async allocateMacHost(
    serverType: string,
    availabilityZone: string,
    clientToken: string,
  ): Promise<AWSMacHost[]> {
    const params = this.allocateMacHostParams(serverType, availabilityZone, clientToken);
    const root = await this.ec2("AllocateHosts", params);
    const hostIDs = awsHostIDsFromSet(root["hostIdSet"]);
    if (hostIDs.length === 0) {
      return [];
    }
    const fallbackHosts = this.macHostsFromAllocatedIDs(hostIDs, availabilityZone, serverType);
    let hosts: AWSMacHost[];
    try {
      hosts = await this.describeMacHostsByID(hostIDs);
    } catch {
      return fallbackHosts;
    }
    return hosts.length > 0 ? hosts : fallbackHosts;
  }

  async dryRunAllocateMacHost(
    serverType: string,
    availabilityZone: string,
    clientToken: string,
  ): Promise<AWSMacHostAllocationDryRun> {
    try {
      await this.ec2("AllocateHosts", {
        ...this.allocateMacHostParams(serverType, availabilityZone, clientToken),
        DryRun: "true",
      });
      return {
        region: this.region,
        availabilityZone,
        instanceType: serverType,
        ok: true,
        message: "dry run accepted",
      };
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      return {
        region: this.region,
        availabilityZone,
        instanceType: serverType,
        ok: message.includes("DryRunOperation"),
        message: conciseAWSMacHostDryRunMessage(message),
      };
    }
  }

  async listMacHostQuotas(serverType = "mac2.metal"): Promise<AWSServiceQuota[]> {
    const family = awsMacHostFamily(serverType);
    const direct = await this.macHostQuotasByFamily(family);
    if (direct) {
      return direct;
    }
    const all = await this.listEC2ServiceQuotas();
    const macHostQuotas = all.filter((quota) => {
      const name = quota.quotaName.toLowerCase();
      return name.includes("running dedicated") && name.includes("mac") && name.includes("hosts");
    });
    const exactName = `running dedicated ${family} hosts`;
    const exact = macHostQuotas.filter((quota) => quota.quotaName.toLowerCase() === exactName);
    return (exact.length > 0 ? exact : macHostQuotas).toSorted((left, right) => {
      const leftName = left.quotaName.toLowerCase();
      const rightName = right.quotaName.toLowerCase();
      const leftFamily = family && leftName.includes(family) ? 0 : 1;
      const rightFamily = family && rightName.includes(family) ? 0 : 1;
      return leftFamily - rightFamily || left.quotaName.localeCompare(right.quotaName);
    });
  }

  private async macHostQuotasByFamily(family: string): Promise<AWSServiceQuota[] | undefined> {
    const spec = awsMacHostQuotaSpecs[family];
    if (!spec) {
      return undefined;
    }
    const quota = await this.getEC2ServiceQuota(spec.quotaCode);
    if (!quota) {
      return [];
    }
    return [
      {
        ...quota,
        quotaCode: quota.quotaCode || spec.quotaCode,
        quotaName: quota.quotaName || spec.quotaName,
        serviceCode: quota.serviceCode || "ec2",
      },
    ];
  }

  async releaseMacHost(hostID: string): Promise<string[]> {
    const root = await this.ec2("ReleaseHosts", { "HostId.1": hostID });
    const result = awsReleaseHostsResult(root);
    if (result.unsuccessful.length > 0) {
      const details = result.unsuccessful.map((failure) =>
        [failure.resourceID || hostID, failure.code, failure.message].filter(Boolean).join(": "),
      );
      throw new Error(`aws ReleaseHosts failed: ${details.join("; ")}`);
    }
    if (!result.successful.includes(hostID)) {
      throw new Error(`aws ReleaseHosts did not confirm release for ${hostID}`);
    }
    return result.successful;
  }

  private allocateMacHostParams(
    serverType: string,
    availabilityZone: string,
    clientToken: string,
  ): Record<string, string> {
    const params: Record<string, string> = {
      AutoPlacement: "off",
      ClientToken: clientToken,
      InstanceType: serverType,
      Quantity: "1",
      "TagSpecification.1.ResourceType": "dedicated-host",
      "TagSpecification.1.Tag.1.Key": "crabbox",
      "TagSpecification.1.Tag.1.Value": "true",
      "TagSpecification.1.Tag.2.Key": "created_by",
      "TagSpecification.1.Tag.2.Value": "crabbox",
    };
    if (availabilityZone) {
      params["AvailabilityZone"] = availabilityZone;
    }
    return params;
  }

  private async getSnapshot(snapshotID: string): Promise<ProviderImage> {
    const root = await this.ec2("DescribeSnapshots", {
      "SnapshotId.1": snapshotID,
    });
    const snapshot = record(items(record(root["snapshotSet"])["item"])[0]);
    const id = asString(snapshot["snapshotId"]);
    if (!id) {
      throw new Error(`aws snapshot not found: ${snapshotID}`);
    }
    return {
      id,
      name: tagValue(snapshot, "Name") || id,
      state: asString(snapshot["status"]),
      provider: "aws",
      kind: "aws-ebs-snapshot",
      region: this.region,
      resourceID: id,
      immutableID: id,
      ...(asString(snapshot["ownerId"]) ? { accountID: asString(snapshot["ownerId"]) } : {}),
      ...(tagValue(snapshot, "crabbox_checkpoint_token")
        ? { checkpointOwnershipHash: tagValue(snapshot, "crabbox_checkpoint_token") }
        : {}),
      ...(tagValue(snapshot, "crabbox_checkpoint_lease")
        ? { checkpointSourceLeaseID: tagValue(snapshot, "crabbox_checkpoint_lease") }
        : {}),
      snapshots: [id],
    };
  }

  private async instanceRootVolumeMetadata(instanceID: string): Promise<{
    volumeID: string;
    rootDeviceName: string;
    architecture: string;
  }> {
    const described = await this.describeInstances({
      "InstanceId.1": instanceID,
    });
    for (const reservation of described.reservations) {
      for (const instance of items(record(record(reservation)["instancesSet"])["item"])) {
        const inst = record(instance);
        const rootDevice = asString(inst["rootDeviceName"]) || "/dev/sda1";
        for (const mapping of items(record(inst["blockDeviceMapping"])["item"])) {
          const map = record(mapping);
          if (asString(map["deviceName"]) !== rootDevice) continue;
          const volumeID = asString(record(map["ebs"])["volumeId"]);
          if (volumeID) {
            return {
              volumeID,
              rootDeviceName: rootDevice,
              architecture: asString(inst["architecture"]) || "x86_64",
            };
          }
        }
      }
    }
    throw new Error(`aws root volume not found for instance ${instanceID}`);
  }

  private async registerSnapshotImage(
    registration: AWSTransientAMIRegistration,
    metadata: Awaited<ReturnType<EC2SpotClient["snapshotBootMetadata"]>>,
  ): Promise<string> {
    const { name, snapshotID, nonce } = registration;
    const root = await this.ec2("RegisterImage", {
      Name: name,
      Architecture: metadata.architecture,
      RootDeviceName: metadata.rootDeviceName,
      VirtualizationType: "hvm",
      EnaSupport: "true",
      "BlockDeviceMapping.1.DeviceName": metadata.rootDeviceName,
      "BlockDeviceMapping.1.Ebs.SnapshotId": snapshotID,
      "BlockDeviceMapping.1.Ebs.DeleteOnTermination": "true",
      "BlockDeviceMapping.1.Ebs.VolumeType": "gp3",
      "TagSpecification.1.ResourceType": "image",
      "TagSpecification.1.Tag.1.Key": "crabbox",
      "TagSpecification.1.Tag.1.Value": "true",
      "TagSpecification.1.Tag.2.Key": "created_by",
      "TagSpecification.1.Tag.2.Value": "crabbox",
      "TagSpecification.1.Tag.3.Key": "transient_checkpoint_snapshot",
      "TagSpecification.1.Tag.3.Value": snapshotID,
      "TagSpecification.1.Tag.4.Key": "crabbox_transient_ami_registration",
      "TagSpecification.1.Tag.4.Value": nonce,
    });
    const imageID = asString(root["imageId"]);
    if (!imageID) {
      throw new Error("aws returned no transient image id");
    }
    return imageID;
  }

  async findTransientAMI(
    registration: AWSTransientAMIRegistration,
    accountID: string,
    imageID?: string,
  ): Promise<{ id: string; deregistered: boolean } | undefined> {
    const root = await this.ec2(
      "DescribeImages",
      {
        "Owner.1": "self",
        IncludeDeprecated: "true",
        IncludeDisabled: "true",
        ...(imageID
          ? { "ImageId.1": imageID }
          : { "Filter.1.Name": "name", "Filter.1.Value.1": registration.name }),
      },
      { exactResponseEnvelope: true },
    ).catch((error: unknown) => {
      if (imageID && error instanceof AWSQueryError && error.code === "InvalidAMIID.NotFound") {
        return undefined;
      }
      throw error;
    });
    if (!root) return undefined;
    const imageSet = root["imagesSet"];
    if (
      !asString(root["requestId"]) ||
      (imageSet !== "" && !Object.hasOwn(record(imageSet), "item")) ||
      root["nextToken"]
    ) {
      throw new AWSLeaseObservationError("incomplete AWS transient AMI lookup");
    }
    const images = items(record(imageSet)["item"]).map(record);
    if (images.length === 0) return undefined;
    const [image] = images;
    const id = asString(image?.["imageId"]);
    if (
      images.length !== 1 ||
      !image ||
      !id ||
      (imageID && id !== imageID) ||
      asString(image["imageOwnerId"] ?? image["ownerId"]) !== accountID ||
      asString(image["name"]) !== registration.name ||
      tagValue(image, "crabbox") !== "true" ||
      tagValue(image, "created_by") !== "crabbox" ||
      tagValue(image, "crabbox_transient_ami_registration") !== registration.nonce ||
      tagValue(image, "transient_checkpoint_snapshot") !== registration.snapshotID ||
      !asString(image["rootDeviceName"]) ||
      !items(record(image["blockDeviceMapping"])["item"]).some((item) => {
        const mapping = record(item);
        return (
          asString(mapping["deviceName"]) === asString(image["rootDeviceName"]) &&
          asString(record(mapping["ebs"])["snapshotId"]) === registration.snapshotID
        );
      })
    ) {
      throw new AWSLeaseObservationError("AWS transient AMI registration identity does not match");
    }
    // An exact deregistered AMI can still appear briefly in DescribeImages.
    return { id, deregistered: asString(image["imageState"]) === "deregistered" };
  }

  async deregisterTransientAMI(imageID: string): Promise<void> {
    try {
      // The snapshot is a checkpoint resource and has its own deletion lifecycle.
      const result = await this.ec2(
        "DeregisterImage",
        { ImageId: imageID, DeleteAssociatedSnapshots: "false" },
        { exactResponseEnvelope: true },
      );
      if (!asString(result["requestId"]) || asString(result["return"]) !== "true") {
        throw new AWSLeaseObservationError("AWS did not confirm transient AMI deregistration");
      }
    } catch (error) {
      if (!(error instanceof AWSQueryError) || error.code !== "InvalidAMIID.NotFound") {
        throw error;
      }
    }
  }

  private async snapshotBootMetadata(snapshotID: string): Promise<{
    rootDeviceName: string;
    architecture: string;
  }> {
    const root = await this.ec2("DescribeSnapshots", {
      "SnapshotId.1": snapshotID,
    });
    const snapshot = record(items(record(root["snapshotSet"])["item"])[0]);
    return {
      rootDeviceName: tagValue(snapshot, "crabbox_root_device_name") || "/dev/sda1",
      architecture: tagValue(snapshot, "crabbox_architecture") || "x86_64",
    };
  }

  private async waitForImageAvailable(imageID: string): Promise<string> {
    const deadline = Date.now() + 600_000;
    let interval = 250;
    for (;;) {
      if (Date.now() >= deadline) {
        throw new Error(`timed out waiting for AWS transient image ${imageID}`);
      }
      // oxlint-disable-next-line eslint/no-await-in-loop -- EC2 AMI availability is eventually consistent.
      const image = await this.getImage(imageID);
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new Error(`timed out waiting for AWS transient image ${imageID}`);
      }
      if (image.state === "available") return imageID;
      if (image.state === "failed" || image.state === "invalid") {
        throw new Error(`aws transient image ${imageID} is ${image.state}`);
      }
      // oxlint-disable-next-line eslint/no-await-in-loop -- polling interval.
      await sleep(Math.min(interval, remaining));
      interval = Math.min(interval * 2, 5_000);
    }
  }

  private async deleteSnapshotWithRetry(snapshotID: string): Promise<void> {
    let lastError: unknown;
    for (let attempt = 0; attempt < snapshotDeleteBackoffMs.length + 1; attempt++) {
      try {
        // oxlint-disable-next-line eslint/no-await-in-loop -- retry preserves snapshot IDs after AMI deregistration.
        await this.ec2("DeleteSnapshot", { SnapshotId: snapshotID });
        return;
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        if (message.includes("InvalidSnapshot.NotFound")) {
          return;
        }
        if (!isRetryableSnapshotDeleteError(message)) {
          throw error;
        }
        lastError = error;
        const backoffMs = snapshotDeleteBackoffMs[attempt];
        if (backoffMs === undefined) {
          break;
        }
        // oxlint-disable-next-line eslint/no-await-in-loop -- AWS can keep just-deregistered AMI snapshots locked briefly.
        await sleep(backoffMs);
      }
    }
    throw lastError;
  }

  async deleteSSHKey(name: string, leaseID: string): Promise<void> {
    await this.deleteSSHKeyWith(name, leaseID, {});
  }

  private async deleteSSHKeyWith(
    name: string,
    leaseID: string,
    options: AWSQueryOptions,
  ): Promise<void> {
    if (name !== providerKeyForLease(leaseID)) {
      return;
    }
    let described: Record<string, unknown>;
    try {
      described = await this.ec2("DescribeKeyPairs", { "KeyName.1": name }, options);
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (message.includes("InvalidKeyPair.NotFound")) {
        return;
      }
      throw error;
    }
    const existing = items(record(described["keySet"])["item"]).map(record)[0];
    if (!existing || !providerKeyOwnedByLease(tagMap(existing["tagSet"]), leaseID)) {
      throw new AWSLeaseAuthorityError(
        `AWS SSH key ${name} ownership does not match lease ${leaseID}`,
      );
    }
    const keyPairID = asString(existing["keyPairId"]);
    if (!keyPairID) {
      throw new AWSLeaseAuthorityError(`AWS SSH key ${name} is missing its immutable key pair ID`);
    }
    await this.ec2("DeleteKeyPair", { KeyPairId: keyPairID }, options).catch((error: unknown) => {
      const message = error instanceof Error ? error.message : String(error);
      if (!message.includes("InvalidKeyPair.NotFound")) {
        throw error;
      }
    });
  }

  async setTags(instanceID: string, labels: Record<string, string>): Promise<void> {
    const params: Record<string, string> = { "ResourceId.1": instanceID };
    addTags(params, "Tag", labels);
    await this.ec2("CreateTags", params);
  }

  private async ensureSSHKey(
    name: string,
    publicKey: string,
    leaseID: string,
    onOwnedKeyCleanupRequired?: (existingKey: boolean) => Promise<void>,
  ): Promise<void> {
    const keyLeaseID = leaseIDForProviderKey(name);
    if (keyLeaseID && keyLeaseID !== leaseID) {
      throw new Error(`aws ssh key ${name} is reserved for lease ${keyLeaseID}`);
    }
    const leaseOwned = keyLeaseID === leaseID;
    let described: Record<string, unknown> | undefined;
    try {
      described = await this.ec2("DescribeKeyPairs", {
        IncludePublicKey: "true",
        "KeyName.1": name,
      });
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (!message.includes("InvalidKeyPair.NotFound")) {
        throw error;
      }
    }
    if (described) {
      const existing = items(record(described["keySet"])["item"]).map(record)[0];
      if (!existing) {
        throw new Error(`aws ssh key ${name} could not be read`);
      }
      const existingPublicKey = asString(existing["publicKey"]);
      if (
        !existingPublicKey ||
        sshPublicKeyIdentity(existingPublicKey) !== sshPublicKeyIdentity(publicKey)
      ) {
        throw new Error(`aws ssh key ${name} exists with different public key`);
      }
      if (leaseOwned && !providerKeyOwnedByLease(tagMap(existing["tagSet"]), leaseID)) {
        throw new Error(`aws ssh key ${name} is not owned by lease ${leaseID}`);
      }
      if (leaseOwned) {
        await onOwnedKeyCleanupRequired?.(true);
      }
      return;
    }
    const params: Record<string, string> = {
      KeyName: name,
      PublicKeyMaterial: btoa(publicKey),
      "TagSpecification.1.ResourceType": "key-pair",
      "TagSpecification.1.Tag.1.Key": "crabbox",
      "TagSpecification.1.Tag.1.Value": "true",
      "TagSpecification.1.Tag.2.Key": "created_by",
      "TagSpecification.1.Tag.2.Value": "crabbox",
    };
    if (leaseOwned) {
      params["TagSpecification.1.Tag.3.Key"] = "lease";
      params["TagSpecification.1.Tag.3.Value"] = leaseID;
      await onOwnedKeyCleanupRequired?.(false);
    }
    await this.ec2("ImportKeyPair", params);
  }

  private async amiRootDisk(imageID: string): Promise<{ rootDevice: string; minimum: number }> {
    const imageHint = "select an accessible EBS-backed AMI; no instance was launched";
    let root: Record<string, unknown>;
    try {
      root = await this.ec2("DescribeImages", { "ImageId.1": imageID });
    } catch (error) {
      const code = error instanceof AWSQueryError ? error.code : undefined;
      let hint = "no instance was launched";
      if (code === "InvalidAMIID.NotFound") hint = imageHint;
      if (code === "UnauthorizedOperation") {
        hint = `ask your AWS operator to verify or grant ec2:DescribeImages; ${hint}`;
      }
      // Preserve typed AWS errors used by image fallback and retry decisions.
      const detail = error instanceof Error ? error.message : String(error);
      const message = `resolve AWS root disk for AMI ${imageID}: ${detail}; ${hint}`;
      if (error instanceof AWSQueryError) {
        error.message = message;
        throw error;
      }
      throw new Error(message, { cause: error });
    }
    const images = items(record(root["imagesSet"])["item"]).map(record);
    if (images.length === 0 && Object.hasOwn(root, "imagesSet")) {
      throw new AWSImageNotFoundError(
        `resolve AWS root disk: AMI ${imageID} not found in ${this.region}; ${imageHint}`,
      );
    }
    if (images.length !== 1) {
      throw new Error(`resolve AWS root disk: expected one AMI ${imageID}; ${imageHint}`);
    }
    const image = images[0]!;
    const rootDevice = asString(image["rootDeviceName"]);
    const mapping = items(record(image["blockDeviceMapping"])["item"])
      .map(record)
      .find((item) => asString(item["deviceName"]) === rootDevice);
    const minimum = Number(asString(record(mapping?.["ebs"])["volumeSize"]));
    if (!rootDevice || !Number.isSafeInteger(minimum) || minimum <= 0) {
      throw new Error(
        `resolve AWS root disk: AMI ${imageID} has no root EBS volume size; ${imageHint}`,
      );
    }
    return { rootDevice, minimum };
  }

  private async createServer(
    config: LeaseConfig,
    leaseID: string,
    slug: string,
    owner: string,
    imageID: string,
    securityGroupID: string,
    capacityHandoff?: CapacityHandoff,
  ): Promise<ProviderMachine> {
    const now = new Date();
    const name = leaseProviderName(leaseID, slug);
    // The resolver also accepts an environment AMI; preserve that provenance in tags and bootstrap.
    const launchConfig: LeaseConfig = {
      ...config,
      selectedImage: awsLeaseImageIdentity(
        { ...config, awsAMI: config.awsAMI || this.env.CRABBOX_AWS_AMI || "" },
        imageID,
        this.region,
      ),
    };
    const labels = leaseProviderLabels(launchConfig, leaseID, slug, owner, "aws", now, {
      market: config.capacityMarket,
    });
    const { rootDevice, minimum } = await this.amiRootDisk(imageID);
    const rootGB =
      config.awsRootGB ||
      positiveInt(this.env.CRABBOX_AWS_ROOT_GB) ||
      Math.max(defaultRootGB(config.class), minimum);
    const instanceProfile = config.awsProfile || this.env.CRABBOX_AWS_INSTANCE_PROFILE || "";
    const subnetID = config.awsSubnetID || this.env.CRABBOX_AWS_SUBNET_ID || "";
    const configuredMacHostID =
      config.hostID ||
      config.awsMacHostID ||
      this.env.CRABBOX_HOST_ID ||
      this.env.CRABBOX_AWS_MAC_HOST_ID ||
      "";
    const macHostAvailabilityZone =
      config.target === "macos"
        ? await this.macHostAvailabilityZoneForLaunch(config, subnetID)
        : "";
    let lastMacHostID = "";
    const run = async (macHostID: string): Promise<ProviderMachine> => {
      const params = await measureCreationStep("aws.user_data_render", () =>
        awsRunInstancesParams({
          config: launchConfig,
          leaseID,
          imageID,
          securityGroupID,
          rootGB,
          rootDevice,
          instanceProfile,
          subnetID,
          labels: {
            ...labels,
            ...(config.awsPrivate ? { crabbox_workspace: "true", access_mode: "ssm" } : {}),
            Name: name,
          },
        }),
      );
      applyAWSRunInstanceTargetOptions(params, config);
      if (config.target === "macos") {
        const hostID =
          macHostID ||
          (await this.discoverMacHostID(config.serverType, "", macHostAvailabilityZone));
        lastMacHostID = hostID;
        params["Placement.HostId"] = hostID;
        params["Placement.Tenancy"] = "host";
      } else if (!subnetID) {
        const availabilityZone = awsAvailabilityZoneForRegion(config, this.env, this.region);
        if (availabilityZone) {
          params["Placement.AvailabilityZone"] = availabilityZone;
        }
      }
      let root: Record<string, unknown>;
      const requested = creationEvent("provider_create_request");
      try {
        root = await this.ec2("RunInstances", params, { capacityHandoff });
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        if (
          error instanceof AWSQueryError &&
          ((error.status >= 400 && error.status < 500) ||
            error.code === "InsufficientInstanceCapacity")
        ) {
          throw error;
        }
        throw new Error(`${awsRunInstancesOutcomeUncertain}: ${message}`, { cause: error });
      }
      const responded = creationEvent("provider_create_response");
      const instance = items(record(root["instancesSet"])["item"])[0];
      if (!instance) {
        throw new Error(`${awsRunInstancesOutcomeUncertain}: aws returned no instances`);
      }
      const machine = this.withRegion(instanceToMachine(instance));
      if (!machine.cloudID.trim()) {
        throw new Error(`${awsRunInstancesOutcomeUncertain}: aws returned no instance id`);
      }
      if (config.capacityRequirements && machine.serverType !== config.serverType) {
        throw new Error(
          `${awsRunInstancesOutcomeUncertain}: returned instance type does not match the resource-qualified request`,
        );
      }
      return {
        ...machine,
        creationEvents: [requested, responded, ...observedRunning(machine.status)],
      };
    };
    try {
      return await run(configuredMacHostID);
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (
        config.target === "macos" &&
        ((configuredMacHostID && isAWSInvalidHostIDError(message)) ||
          (!configuredMacHostID && isAWSInsufficientCapacityOnHostError(message)))
      ) {
        const discovered = await this.discoverMacHostID(
          config.serverType,
          configuredMacHostID || lastMacHostID,
          macHostAvailabilityZone,
        );
        return run(discovered);
      }
      throw error;
    }
  }

  private async resolveAMI(config: LeaseConfig): Promise<string> {
    if (!config.awsUseStockImage && (config.awsAMI || this.env.CRABBOX_AWS_AMI)) {
      return config.awsAMI || this.env.CRABBOX_AWS_AMI || "";
    }
    if (config.target === "windows") {
      const os = osImageSpec(config.os);
      const windows = os.target === "windows" ? os : osImageSpec("windows-server:2025");
      return this.resolveLatestAmazonAMI(windows.awsName, "x86_64");
    }
    if (config.target === "macos") {
      const query = awsMacOSAMIQuery(config.serverType);
      return this.resolveLatestAmazonAMI(query.name, query.architecture);
    }
    const os = osImageSpec(config.os);
    const architecture = config.architecture === "arm64" ? "arm64" : "x86_64";
    const name = config.architecture === "arm64" ? os.awsArm64Name : os.awsName;
    return this.resolveLatestAMI(
      awsUbuntuOwner,
      name,
      architecture,
      `no AWS AMI found in ${this.region} for ${os.awsLabel} architecture=${architecture}`,
    );
  }

  private async resolveLatestAmazonAMI(name: string, architecture: string): Promise<string> {
    return this.resolveLatestAMI(
      "amazon",
      name,
      architecture,
      `no AWS AMI found in ${this.region} for name=${name} architecture=${architecture}`,
    );
  }

  private async resolveLatestAMI(
    owner: string,
    name: string,
    architecture: string,
    emptyMessage: string,
  ): Promise<string> {
    const root = await this.ec2("DescribeImages", {
      "Owner.1": owner,
      "Filter.1.Name": "architecture",
      "Filter.1.Value.1": architecture,
      "Filter.2.Name": "name",
      "Filter.2.Value.1": name,
      "Filter.3.Name": "root-device-type",
      "Filter.3.Value.1": "ebs",
      "Filter.4.Name": "virtualization-type",
      "Filter.4.Value.1": "hvm",
    });
    const images = items(record(root["imagesSet"])["item"]).toSorted((left, right) =>
      asString(record(right)["creationDate"]).localeCompare(asString(record(left)["creationDate"])),
    );
    const imageID = asString(record(images[0])["imageId"]);
    if (!imageID) {
      throw new Error(emptyMessage);
    }
    return imageID;
  }

  private async ensureSecurityGroup(
    config: AWSIngressConfig,
    options: AWSIngressOptions = {},
  ): Promise<string> {
    try {
      return await this.reconcileSecurityGroup(config, options);
    } catch (error) {
      if (
        error instanceof AWSQueryError &&
        ["InvalidVpcID.NotFound", "InvalidGroup.NotFound", "InvalidSubnetID.NotFound"].includes(
          error.code,
        )
      ) {
        await options.vpcCache?.invalidate(
          config.awsSubnetID || this.env.CRABBOX_AWS_SUBNET_ID || "",
        );
      }
      throw error;
    }
  }

  private async reconcileSecurityGroup(
    config: AWSIngressConfig,
    options: AWSIngressOptions,
  ): Promise<string> {
    const measure = <T>(
      name: Parameters<AWSProvisioningDiagnostics["measure"]>[0],
      operation: () => Promise<T>,
    ) => (options.diagnostics ? options.diagnostics.measure(name, operation) : operation());
    const configuredGroupID = awsConfiguredSecurityGroupID(config, this.env);
    if (config.awsPrivate) {
      if (!configuredGroupID) {
        throw new Error("AWS private workspace security group is required");
      }
      const existing = await measure("security_group_lookup", () =>
        this.ec2("DescribeSecurityGroups", {
          "GroupId.1": configuredGroupID,
        }),
      );
      const groups = items(record(existing["securityGroupInfo"])["item"]).map(record);
      const group = groups.find(
        (candidate) => asString(candidate["groupId"]) === configuredGroupID,
      );
      if (!group) {
        throw new Error(
          `AWS private workspace security group is unavailable: ${configuredGroupID}`,
        );
      }
      assertPrivateWorkspaceSecurityGroupShape(group);
      return configuredGroupID;
    }
    let group: unknown;
    let groupID = configuredGroupID;
    if (groupID) {
      const existing = await measure("security_group_lookup", () =>
        this.ec2("DescribeSecurityGroups", {
          "GroupId.1": groupID,
        }),
      );
      group = items(record(existing["securityGroupInfo"])["item"])[0];
      if (this.env.CRABBOX_AWS_QUALIFICATION_TRANSPORT) {
        if (asString(record(group)["groupId"]) !== groupID) {
          throw new Error(`AWS qualification security group is unavailable: ${groupID}`);
        }
        return groupID;
      }
    } else {
      const name = awsManagedSecurityGroupName(config);
      const scopedLookup = Boolean(
        config.awsSubnetID ||
        this.env.CRABBOX_AWS_SUBNET_ID ||
        this.env.CRABBOX_AWS_QUALIFICATION_TRANSPORT,
      );
      const subnetID = config.awsSubnetID || this.env.CRABBOX_AWS_SUBNET_ID || "";
      const vpc = measure("security_group_vpc", () =>
        options.vpcCache
          ? options.vpcCache.resolve(subnetID, () => this.securityGroupVPC(config))
          : this.securityGroupVPC(config),
      );
      const lookup = (params: Record<string, string>) =>
        measure("security_group_lookup", () => this.ec2("DescribeSecurityGroups", params));
      // EC2 GroupName selects only the default VPC. Subnet-scoped queries still
      // depend on VPC discovery; every mutation waits for both reads and scope validation.
      const existing = scopedLookup
        ? vpc.then((vpcID) =>
            lookup({
              "Filter.1.Name": "group-name",
              "Filter.1.Value.1": name,
              "Filter.2.Name": "vpc-id",
              "Filter.2.Value.1": vpcID,
            }),
          )
        : lookup({ "GroupName.1": name }).catch((error: unknown): Record<string, unknown> => {
            if (
              !(error instanceof AWSQueryError) ||
              error.action !== "DescribeSecurityGroups" ||
              error.status !== 400 ||
              error.code !== "InvalidGroup.NotFound"
            ) {
              throw error;
            }
            return {};
          });
      // Retain the ingress owner until both reads settle, including either failure.
      // VPC errors keep their existing precedence over security-group lookup errors.
      const [vpcResult, groupResult] = await Promise.allSettled([vpc, existing]);
      if (vpcResult.status === "rejected") throw vpcResult.reason;
      if (groupResult.status === "rejected") throw groupResult.reason;
      const vpcID = vpcResult.value;
      const groups = items(record(groupResult.value["securityGroupInfo"])["item"]);
      group = groups[0];
      groupID = asString(record(group)["groupId"]);
      if (
        !scopedLookup &&
        groups.length > 0 &&
        (groups.length !== 1 ||
          !groupID ||
          asString(record(group)["groupName"]) !== name ||
          asString(record(group)["vpcId"]) !== vpcID)
      ) {
        await options.vpcCache?.invalidate(subnetID);
        throw new Error("AWS default VPC security group lookup returned an unexpected group");
      }
      if (!groupID) {
        await options.vpcCache?.invalidate(subnetID);
        try {
          const created = await measure("security_group_create", () =>
            this.ec2("CreateSecurityGroup", createSecurityGroupParams(name, vpcID)),
          );
          groupID = asString(record(created)["groupId"]);
        } catch (error) {
          const message = error instanceof Error ? error.message : String(error);
          if (!message.includes("InvalidGroup.Duplicate")) {
            throw error;
          }
          group = await this.waitForSecurityGroup(name, vpcID, error);
          groupID = asString(record(group)["groupId"]);
        }
      }
    }
    if (!groupID) {
      throw new Error("aws security group id is empty");
    }
    const cidrs = awsSSHCIDRs(config, this.env, options.allowEmpty);
    const ports = sshPorts(config);
    for (let attempt = 0; ; attempt += 1) {
      try {
        if (options.reconcile !== "additive") {
          // oxlint-disable-next-line eslint/no-await-in-loop -- the whole ingress pass retries only on group propagation.
          await measure("prune_ingress", () =>
            this.pruneStaleSSHIngress(groupID, group, ports, cidrs),
          );
        }
        // Authoritative pruning has already removed stale labelled rules.
        const existingRules = sshIngressRules(group, ports).filter(
          (rule) =>
            options.reconcile === "additive" ||
            rule.description !== awsSSHIngressDescription ||
            cidrs.includes(rule.cidr),
        );
        let compactedAfterRuleLimit = false;
        for (const port of ports) {
          const worldRules = existingRules.filter(
            (rule) =>
              rule.port === port &&
              (rule.cidr === "0.0.0.0/0" || rule.cidr === "::/0") &&
              !cidrs.includes(rule.cidr),
          );
          for (const rule of worldRules) {
            // oxlint-disable-next-line eslint/no-await-in-loop -- cleanup is per port.
            await measure("revoke_world", () => this.revokeTCP(groupID, rule)).catch(
              (error: unknown) => {
                const message = error instanceof Error ? error.message : String(error);
                if (!message.includes("InvalidPermission.NotFound")) {
                  throw error;
                }
                options.diagnostics?.record("revoke_world_absent", 0);
              },
            );
          }
          const missing = cidrs.filter(
            (cidr) => !existingRules.some((rule) => rule.port === port && rule.cidr === cidr),
          );
          for (let offset = 0; offset < missing.length; offset += awsIngressBatchSize) {
            const batch = missing.slice(offset, offset + awsIngressBatchSize);
            const canCompact = options.reconcile !== "additive" && !compactedAfterRuleLimit;
            // Join every request before compaction, propagation retry or releasing
            // the ingress owner. One failed request must not leave writes running.
            // oxlint-disable-next-line eslint/no-await-in-loop -- bound each batch before starting more requests.
            const results = await Promise.allSettled(
              batch.map((cidr) =>
                measure("authorize_ingress", () => this.allowTCP(groupID, port, cidr)),
              ),
            );
            for (const [index, result] of results.entries()) {
              if (result.status === "rejected") {
                const error: unknown = result.reason;
                const cidr = batch[index]!;
                const message = error instanceof Error ? error.message : String(error);
                if (message.includes("InvalidPermission.Duplicate")) {
                  options.diagnostics?.record("authorize_duplicate", 0);
                  continue;
                }
                if (canCompact && isAWSSecurityGroupRuleLimitError(message)) {
                  if (!compactedAfterRuleLimit) {
                    compactedAfterRuleLimit = true;
                    // oxlint-disable-next-line eslint/no-await-in-loop -- compact once after the entire batch has settled.
                    const compacted = await measure("compact_ingress", () =>
                      this.compactSSHIngressForRuleLimit(groupID, ports, cidrs),
                    );
                    if (!compacted) {
                      throw error;
                    }
                  }
                  // Every rule rejected before this batch's compaction gets one retry.
                  // oxlint-disable-next-line eslint/no-await-in-loop -- recovery retries remain ordered after all initial writes finish.
                  await measure("authorize_ingress", () =>
                    this.allowTCP(groupID, port, cidr),
                  ).catch((retryError: unknown) => {
                    const retryMessage =
                      retryError instanceof Error ? retryError.message : String(retryError);
                    if (!retryMessage.includes("InvalidPermission.Duplicate")) {
                      throw retryError;
                    }
                    options.diagnostics?.record("authorize_duplicate", 0);
                  });
                  continue;
                }
                throw error;
              }
            }
          }
        }
        return groupID;
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        const delay = securityGroupVisibilityBackoffMs[attempt];
        if (delay === undefined || !message.includes("InvalidGroup.NotFound")) {
          throw error;
        }
        // oxlint-disable-next-line eslint/no-await-in-loop -- discard routing hints before retrying propagation.
        await options.vpcCache?.invalidate(
          config.awsSubnetID || this.env.CRABBOX_AWS_SUBNET_ID || "",
        );
        // oxlint-disable-next-line eslint/no-await-in-loop -- EC2 group propagation is eventually consistent.
        await sleep(delay);
        group = undefined;
      }
    }
  }

  private async waitForSecurityGroup(
    name: string,
    vpcID: string,
    duplicateError: unknown,
  ): Promise<unknown> {
    for (const delay of [0, ...securityGroupVisibilityBackoffMs]) {
      if (delay > 0) {
        // oxlint-disable-next-line eslint/no-await-in-loop -- EC2 group discovery is eventually consistent.
        await sleep(delay);
      }
      try {
        // oxlint-disable-next-line eslint/no-await-in-loop -- each lookup follows the bounded backoff.
        const raced = await this.ec2("DescribeSecurityGroups", {
          "Filter.1.Name": "group-name",
          "Filter.1.Value.1": name,
          "Filter.2.Name": "vpc-id",
          "Filter.2.Value.1": vpcID,
        });
        const group = items(record(raced["securityGroupInfo"])["item"])[0];
        if (asString(record(group)["groupId"])) {
          return group;
        }
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        if (!message.includes("InvalidGroup.NotFound")) {
          throw error;
        }
      }
    }
    throw duplicateError;
  }

  private async discoverMacHostID(
    serverType: string,
    excludedHostID = "",
    availabilityZone = "",
  ): Promise<string> {
    const params: Record<string, string> = {
      "Filter.1.Name": "instance-type",
      "Filter.1.Value.1": serverType,
      "Filter.2.Name": "state",
      "Filter.2.Value.1": "available",
      "Filter.3.Name": "tag:crabbox",
      "Filter.3.Value.1": "true",
    };
    if (availabilityZone) {
      params["Filter.4.Name"] = "availability-zone";
      params["Filter.4.Value.1"] = availabilityZone;
    }
    const root = await this.ec2("DescribeHosts", params);
    const hostID = awsMacHostIDFromDescribeHosts(root, excludedHostID, serverType);
    if (!hostID) {
      const zoneHint = availabilityZone ? ` in ${availabilityZone}` : "";
      throw new Error(
        `no available EC2 Mac Dedicated Host found in ${this.region}${zoneHint} for ${serverType}; allocate a host or set CRABBOX_HOST_ID`,
      );
    }
    return hostID;
  }

  private async macHostAvailabilityZoneForLaunch(
    config: LeaseConfig,
    subnetID: string,
  ): Promise<string> {
    if (subnetID) {
      return this.subnetAvailabilityZone(subnetID);
    }
    return awsAvailabilityZoneForRegion(config, this.env, this.region);
  }

  private async subnetAvailabilityZone(subnetID: string): Promise<string> {
    const root = await this.ec2("DescribeSubnets", { "SubnetId.1": subnetID });
    const subnet = record(items(record(root["subnetSet"])["item"])[0]);
    const availabilityZone = asString(subnet["availabilityZone"]);
    if (!availabilityZone) {
      throw new Error(`AWS subnet not found: ${subnetID}`);
    }
    return availabilityZone;
  }

  private async describeMacHostsByID(hostIDs: string[]): Promise<AWSMacHost[]> {
    const params: Record<string, string> = {};
    hostIDs.forEach((hostID, index) => {
      params[`HostId.${index + 1}`] = hostID;
    });
    const root = await this.ec2("DescribeHosts", params);
    return items(record(root["hostSet"])["item"]).map((host) => this.macHostFromDescribeHost(host));
  }

  private async macHostInstanceType(hostID: string): Promise<string> {
    const host = (await this.describeMacHostsByID([hostID]))[0];
    if (!host) {
      throw new Error(`AWS EC2 Mac Dedicated Host not found: ${hostID}`);
    }
    if (!host.instanceType.startsWith("mac")) {
      throw new Error(`AWS Dedicated Host ${hostID} is not an EC2 Mac host`);
    }
    return host.instanceType;
  }

  private macHostsFromAllocatedIDs(
    hostIDs: string[],
    availabilityZone: string,
    serverType: string,
  ): AWSMacHost[] {
    return hostIDs.map((id) => ({
      id,
      state: "available",
      region: this.region,
      availabilityZone,
      instanceType: serverType,
      autoPlacement: "off",
      tags: {},
    }));
  }

  private macHostFromDescribeHost(input: unknown): AWSMacHost {
    const host = record(input);
    const properties = record(host["hostProperties"]);
    const instanceType = asString(properties["instanceType"] ?? host["instanceType"]);
    const macHost: AWSMacHost = {
      id: asString(host["hostId"]),
      state: asString(host["hostState"] ?? host["state"]),
      region: this.region,
      availabilityZone: asString(host["availabilityZone"]),
      instanceType,
      autoPlacement: asString(host["autoPlacement"]),
      tags: tagMap(host["tagSet"]),
    };
    const availableCapacity = awsMacHostAvailableCapacity(host, instanceType);
    if (availableCapacity !== undefined) {
      macHost.availableCapacity = availableCapacity;
    }
    const availableVCpus = finiteNumber(record(host["availableCapacity"])["availableVCpus"]);
    if (availableVCpus !== undefined) {
      macHost.availableVCpus = availableVCpus;
    }
    const allocationTime = asString(host["allocationTime"]);
    if (allocationTime) {
      macHost.allocationTime = allocationTime;
    }
    const releaseTime = asString(host["releaseTime"]);
    if (releaseTime) {
      macHost.releaseTime = releaseTime;
    }
    return macHost;
  }

  private async pruneStaleSSHIngress(
    groupID: string,
    group: unknown,
    ports: string[],
    cidrs: string[],
  ): Promise<void> {
    for (const rule of staleCrabboxSSHIngressRules(group, ports, cidrs)) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- revoke calls are per exact rule.
      await this.revokeTCP(groupID, rule).catch((error: unknown) => {
        const message = error instanceof Error ? error.message : String(error);
        if (!message.includes("InvalidPermission.NotFound")) {
          throw error;
        }
      });
    }
  }

  private async compactSSHIngressForRuleLimit(
    groupID: string,
    ports: string[],
    cidrs: string[],
  ): Promise<boolean> {
    const existing = await this.ec2("DescribeSecurityGroups", {
      "GroupId.1": groupID,
    });
    const group = items(record(existing["securityGroupInfo"])["item"])[0];
    const rules = reclaimableCrabboxSSHIngressRules(group, ports, cidrs);
    for (const rule of rules) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- revoke calls are per exact rule.
      await this.revokeTCP(groupID, rule).catch((error: unknown) => {
        const message = error instanceof Error ? error.message : String(error);
        if (!message.includes("InvalidPermission.NotFound")) {
          throw error;
        }
      });
    }
    return rules.length > 0;
  }

  private async securityGroupVPC(config: Pick<LeaseConfig, "awsSubnetID">): Promise<string> {
    const subnetID = config.awsSubnetID || this.env.CRABBOX_AWS_SUBNET_ID || "";
    if (!subnetID) {
      const root = await this.ec2("DescribeVpcs", {
        "Filter.1.Name": "is-default",
        "Filter.1.Value.1": "true",
      });
      const vpcID = asString(record(items(record(root["vpcSet"])["item"])[0])["vpcId"]);
      if (!vpcID) {
        throw new Error("no default VPC found; set awsSubnetID and awsSGID");
      }
      return vpcID;
    }
    const root = await this.ec2("DescribeSubnets", { "SubnetId.1": subnetID });
    const vpcID = asString(record(items(record(root["subnetSet"])["item"])[0])["vpcId"]);
    if (!vpcID) {
      throw new Error(`AWS subnet not found: ${subnetID}`);
    }
    return vpcID;
  }

  private async allowTCP(groupID: string, port: string, cidr: string): Promise<void> {
    if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65_535) {
      throw new Error(`invalid SSH port: ${port}`);
    }
    const params: Record<string, string> = {
      GroupId: groupID,
      "IpPermissions.1.FromPort": port,
      "IpPermissions.1.IpProtocol": "tcp",
      "IpPermissions.1.ToPort": port,
    };
    assignSSHIngressRange(params, cidr, true);
    await this.ec2("AuthorizeSecurityGroupIngress", params);
  }

  private async revokeTCP(groupID: string, rule: SSHIngressRule): Promise<void> {
    const params: Record<string, string> = {
      GroupId: groupID,
      "IpPermissions.1.FromPort": rule.port,
      "IpPermissions.1.IpProtocol": "tcp",
      "IpPermissions.1.ToPort": rule.port,
    };
    assignSSHIngressRule(params, rule);
    await this.ec2("RevokeSecurityGroupIngress", params);
  }

  private async ec2(
    action: string,
    params: Record<string, string>,
    options: AWSQueryOptions = {},
  ): Promise<Record<string, unknown>> {
    if (!options.skipExpectedIdentity) {
      await this.ensureExpectedIdentity();
    }
    const body = new URLSearchParams({ Action: action, Version: ec2Version, ...params });
    const { capacityHandoff } = options;
    const response = await (options.client ?? this.aws).fetch(
      this.endpoint,
      {
        ...(this.requestSignal ? { signal: this.requestSignal } : {}),
        method: "POST",
        headers: { "content-type": "application/x-www-form-urlencoded; charset=utf-8" },
        body: body.toString(),
      },
      capacityHandoff && action === "RunInstances"
        ? async (candidate) => {
            if (candidate.status < 500) return false;
            try {
              const text = await readAWSCapacityErrorBody(candidate);
              if (
                text === undefined ||
                XMLValidator.validate(text) !== true ||
                this.awsQueryError(action, candidate.status, text).code !==
                  "InsufficientInstanceCapacity"
              )
                return false;
              return { response: new Response(text, candidate), canHandoff: capacityHandoff };
            } catch {
              // Incomplete or unreadable responses retain normal retries.
              return false;
            }
          }
        : undefined,
    );
    const text = await response.text();
    if (!response.ok) {
      const error = this.awsQueryError(action, response.status, text);
      error.retryAfter = response.headers.get("Retry-After") ?? undefined;
      throw error;
    }
    let parsed: unknown;
    try {
      parsed = options.exactResponseEnvelope
        ? (this.parser.parse(text, true) as unknown)
        : (this.parser.parse(text) as unknown);
    } catch (error) {
      if (options.exactResponseEnvelope) {
        throw new AWSLeaseObservationError(`malformed AWS ${action} response: invalid XML`, {
          cause: error,
        });
      }
      throw error;
    }
    const parsedRecord = record(parsed);
    if (options.exactResponseEnvelope) {
      const envelope = `${action}Response`;
      const payloadRoots = Object.keys(parsedRecord).filter((key) => key !== "?xml");
      if (payloadRoots.length !== 1 || payloadRoots[0] !== envelope) {
        throw new AWSLeaseObservationError(
          `malformed AWS ${action} response: ${envelope} envelope is missing`,
        );
      }
      const root = parsedRecord[envelope];
      if (!root || typeof root !== "object" || Array.isArray(root)) {
        throw new AWSLeaseObservationError(
          `malformed AWS ${action} response: ${envelope} envelope is invalid`,
        );
      }
      return root as Record<string, unknown>;
    }
    const root = parsedRecord[`${action}Response`] ?? parsedRecord["Response"] ?? parsedRecord;
    return record(root);
  }

  private async sts(
    action: string,
    params: Record<string, string>,
    client = this.stsClient,
  ): Promise<Record<string, unknown>> {
    const body = new URLSearchParams({ Action: action, Version: stsVersion, ...params });
    const response = await client.fetch(this.stsEndpoint, {
      ...(this.requestSignal ? { signal: this.requestSignal } : {}),
      method: "POST",
      headers: { "content-type": "application/x-www-form-urlencoded; charset=utf-8" },
      body: body.toString(),
    });
    const text = await response.text();
    if (!response.ok) {
      const error = this.awsQueryError(action, response.status, text);
      error.retryAfter = response.headers.get("Retry-After") ?? undefined;
      throw error;
    }
    const parsed = this.parser.parse(text) as unknown;
    const parsedRecord = record(parsed);
    const root = parsedRecord[`${action}Response`] ?? parsedRecord["Response"] ?? parsedRecord;
    return record(root);
  }

  private async ssm(
    action: string,
    body: Record<string, unknown>,
  ): Promise<Record<string, unknown>> {
    await this.ensureExpectedIdentity();
    const response = await this.ssmClient.fetch(this.ssmEndpoint, {
      method: "POST",
      headers: {
        "content-type": "application/x-amz-json-1.1",
        "x-amz-target": `AmazonSSM.${action}`,
      },
      body: JSON.stringify(body),
    });
    const text = await response.text();
    if (!response.ok) {
      let detail = trimBody(text);
      try {
        const parsed = record(JSON.parse(text));
        const code = asString(parsed["__type"] ?? parsed["Code"]);
        const message = asString(parsed["message"] ?? parsed["Message"]);
        detail = code && message ? `${code}: ${message}` : code || message || detail;
      } catch {
        // Preserve bounded response text when AWS did not return JSON.
      }
      throw new Error(`aws ${action}: http ${response.status}: ${detail}`);
    }
    return record(text ? JSON.parse(text) : {});
  }

  private awsQueryError(action: string, status: number, text: string): AWSQueryError {
    let detail = "";
    let code = "";
    try {
      const parsed = this.parser.parse(text) as unknown;
      const parsedRecord = record(parsed);
      const root = record(
        parsedRecord["ErrorResponse"] ?? parsedRecord["Response"] ?? parsedRecord,
      );
      const error = record(
        items(
          root["Error"] ??
            root["error"] ??
            record(root["Errors"])["Error"] ??
            record(root["Errors"])["error"],
        )[0],
      );
      code = asString(error["Code"] ?? error["code"]);
      const message = asString(error["Message"] ?? error["message"]);
      detail = code && message ? `${code}: ${message}` : code || message;
    } catch {
      detail = "";
      code = "";
    }
    return new AWSQueryError(
      action,
      status,
      XMLValidator.validate(text) === true ? code : "",
      detail || trimBody(text).replace(/\s+/g, " "),
    );
  }

  private async appliedServiceQuota(quotaCode: string): Promise<number | undefined> {
    await this.ensureExpectedIdentity();
    try {
      const response = await this.serviceQuotas.fetch(this.serviceQuotasEndpoint, {
        method: "POST",
        headers: {
          "content-type": "application/x-amz-json-1.1",
          "x-amz-target": "ServiceQuotasV20190624.GetServiceQuota",
        },
        body: JSON.stringify({ ServiceCode: "ec2", QuotaCode: quotaCode }),
      });
      if (!response.ok) {
        return undefined;
      }
      const parsed = record(await response.json());
      const quota = record(parsed["Quota"]);
      return positiveNumber(quota["Value"]);
    } catch {
      return undefined;
    }
  }

  private async listEC2ServiceQuotas(): Promise<AWSServiceQuota[]> {
    await this.ensureExpectedIdentity();
    const quotas: AWSServiceQuota[] = [];
    let nextToken = "";
    do {
      const body: Record<string, string | number> = { ServiceCode: "ec2", MaxResults: 100 };
      if (nextToken) {
        body["NextToken"] = nextToken;
      }
      // oxlint-disable-next-line eslint/no-await-in-loop -- Service Quotas pagination is token-ordered.
      const response = await this.serviceQuotas.fetch(this.serviceQuotasEndpoint, {
        method: "POST",
        headers: {
          "content-type": "application/x-amz-json-1.1",
          "x-amz-target": "ServiceQuotasV20190624.ListServiceQuotas",
        },
        body: JSON.stringify(body),
      });
      // oxlint-disable-next-line eslint/no-await-in-loop -- response body belongs to the current page.
      const text = await response.text();
      if (!response.ok) {
        throw new Error(`aws ListServiceQuotas: http ${response.status}: ${trimBody(text)}`);
      }
      const parsed = record(JSON.parse(text));
      for (const quota of items(parsed["Quotas"]).map(record)) {
        const out = awsServiceQuotaFromRecord(quota);
        if (out) {
          quotas.push(out);
        }
      }
      nextToken = asString(parsed["NextToken"]);
    } while (nextToken);
    return quotas;
  }

  private async getEC2ServiceQuota(quotaCode: string): Promise<AWSServiceQuota | undefined> {
    await this.ensureExpectedIdentity();
    const response = await this.serviceQuotas.fetch(this.serviceQuotasEndpoint, {
      method: "POST",
      headers: {
        "content-type": "application/x-amz-json-1.1",
        "x-amz-target": "ServiceQuotasV20190624.GetServiceQuota",
      },
      body: JSON.stringify({ ServiceCode: "ec2", QuotaCode: quotaCode }),
    });
    const text = await response.text();
    if (!response.ok) {
      if (text.includes("NoSuchResourceException")) {
        return undefined;
      }
      throw new Error(`aws GetServiceQuota: http ${response.status}: ${trimBody(text)}`);
    }
    const quota = awsServiceQuotaFromRecord(record(JSON.parse(text))["Quota"]);
    if (!quota) {
      throw new Error(`aws GetServiceQuota: missing quota ${quotaCode}`);
    }
    return quota;
  }

  private withRegion(server: ProviderMachine): ProviderMachine {
    return { ...server, region: this.region };
  }
}

export function awsLeaseImageIdentity(
  config: LeaseConfig,
  imageID: string,
  region: string,
): LeaseImageIdentity {
  if (config.awsUseStockImage) {
    return { id: imageID, source: "stock", provider: "aws", kind: "aws-ami", region };
  }
  if (config.awsSnapshot) {
    return {
      id: imageID,
      source: "snapshot",
      provider: "aws",
      kind: "aws-ami",
      region,
      sourceID: config.awsSnapshot,
    };
  }
  if (config.selectedImage?.id === imageID && config.selectedImage.region === region) {
    const { revision, ...selected } = config.selectedImage;
    return {
      ...selected,
      region,
      ...(selected.region === region && revision ? { revision } : {}),
    };
  }
  if (config.awsPromotedAMIs[awsPromotedAMIConfigKey(region, config.serverType)] === imageID) {
    return { id: imageID, source: "promoted", provider: "aws", kind: "aws-ami", region };
  }
  const explicitImageID = config.awsAMI;
  if (
    explicitImageID &&
    !config.awsUseStockImage &&
    explicitImageID === imageID &&
    config.selectedImage?.source !== "promoted"
  ) {
    return { id: imageID, source: "explicit", provider: "aws", kind: "aws-ami", region };
  }
  return { id: imageID, source: "stock", provider: "aws", kind: "aws-ami", region };
}

function awsSSHCIDRs(
  config: Pick<LeaseConfig, "awsSSHCIDRs">,
  env: Env,
  allowEmpty = false,
): string[] {
  const configured = [...config.awsSSHCIDRs, ...(env.CRABBOX_AWS_SSH_CIDRS ?? "").split(",")];
  const cidrs = validatedCIDRs(configured, "CRABBOX_AWS_SSH_CIDRS");
  if (cidrs.length === 0 && !allowEmpty) {
    throw new Error(
      "AWS SSH source CIDR is required; set CRABBOX_AWS_SSH_CIDRS or use Cloudflare request IP forwarding",
    );
  }
  return uniqueStrings(cidrs); // Access snapshots can already contain global CIDRs.
}

function instanceToMachine(input: unknown): ProviderMachine {
  const instance = record(input);
  const metadataOptions = record(instance["metadataOptions"]);
  const metadataHopLimit = finiteNumber(metadataOptions["httpPutResponseHopLimit"]);
  const ipv6Addresses = uniqueStrings([
    asString(instance["ipv6Address"]),
    ...items(record(instance["networkInterfaceSet"])["item"]).flatMap((networkInterface) =>
      items(record(record(networkInterface)["ipv6AddressesSet"])["item"]).map((address) =>
        asString(record(address)["ipv6Address"]),
      ),
    ),
  ]).filter(Boolean);
  const rootDeviceName = asString(instance["rootDeviceName"]) || "/dev/sda1";
  const rootMappings = items(record(instance["blockDeviceMapping"])["item"])
    .map(record)
    .filter((mapping) => asString(mapping["deviceName"]) === rootDeviceName);
  const rootMapping = rootMappings.length === 1 ? rootMappings[0] : undefined;
  const rootEBS = record(rootMapping?.["ebs"]);
  const tags = tagMap(instance["tagSet"]);
  const cloudID = asString(instance["instanceId"]);
  const securityGroupIDs = items(record(instance["groupSet"])["item"])
    .map((group) => asString(record(group)["groupId"]))
    .filter(Boolean)
    .toSorted();
  return {
    provider: "aws",
    id: 0,
    cloudID,
    name: tags["Name"] || cloudID,
    status: asString(record(instance["instanceState"])["name"]),
    ...(asString(instance["spotInstanceRequestId"])
      ? { awsSpotInstanceRequestID: asString(instance["spotInstanceRequestId"]) }
      : {}),
    ...(asString(record(instance["stateReason"])["code"])
      ? { awsStateReasonCode: asString(record(instance["stateReason"])["code"]) }
      : {}),
    ...(asString(record(instance["stateReason"])["message"])
      ? { awsStateReasonMessage: asString(record(instance["stateReason"])["message"]) }
      : {}),
    serverType: asString(instance["instanceType"]),
    hostID: asString(record(instance["placement"])["hostId"]),
    host: asString(instance["ipAddress"]),
    ...(asString(instance["privateIpAddress"])
      ? { privateHost: asString(instance["privateIpAddress"]) }
      : {}),
    ...(ipv6Addresses.length > 0 ? { awsIPv6Addresses: ipv6Addresses } : {}),
    ...(asString(instance["keyName"]) ? { awsKeyName: asString(instance["keyName"]) } : {}),
    ...(asString(instance["subnetId"]) ? { awsSubnetID: asString(instance["subnetId"]) } : {}),
    ...(securityGroupIDs.length > 0 ? { awsSecurityGroupIDs: securityGroupIDs } : {}),
    awsInstanceProfileAttached:
      Object.hasOwn(instance, "iamInstanceProfile") && instance["iamInstanceProfile"] != null,
    ...(asString(record(instance["iamInstanceProfile"])["arn"])
      ? { awsInstanceProfileARN: asString(record(instance["iamInstanceProfile"])["arn"]) }
      : {}),
    ...(asString(metadataOptions["httpEndpoint"])
      ? { awsMetadataHttpEndpoint: asString(metadataOptions["httpEndpoint"]) }
      : {}),
    ...(asString(metadataOptions["httpTokens"])
      ? { awsMetadataHttpTokens: asString(metadataOptions["httpTokens"]) }
      : {}),
    ...(metadataHopLimit !== undefined
      ? { awsMetadataHttpPutResponseHopLimit: metadataHopLimit }
      : {}),
    ...(asString(metadataOptions["instanceMetadataTags"])
      ? { awsMetadataInstanceTags: asString(metadataOptions["instanceMetadataTags"]) }
      : {}),
    ...(rootMapping && asString(instance["rootDeviceName"])
      ? { awsRootDeviceName: asString(instance["rootDeviceName"]) }
      : {}),
    ...(asString(rootEBS["volumeId"]) ? { awsRootVolumeID: asString(rootEBS["volumeId"]) } : {}),
    ...(asString(rootEBS["deleteOnTermination"])
      ? { awsRootDeleteOnTermination: asString(rootEBS["deleteOnTermination"]) === "true" }
      : {}),
    labels: tags,
  };
}

export function awsMacHostIDFromDescribeHosts(
  root: Record<string, unknown>,
  excludedHostID = "",
  serverType = "",
): string {
  const selectedHost = items(record(root["hostSet"])["item"])
    .map(record)
    .find((host) => {
      const hostID = asString(host["hostId"]);
      return (
        hostID &&
        hostID !== excludedHostID &&
        asString(host["hostState"] ?? host["state"]) === "available" &&
        awsMacHostHasLaunchCapacity(host, serverType)
      );
    });
  return asString(selectedHost?.["hostId"]);
}

function awsMacHostHasLaunchCapacity(host: Record<string, unknown>, serverType: string): boolean {
  const availableCapacity = awsMacHostAvailableCapacity(host, serverType);
  if (availableCapacity !== undefined) {
    return availableCapacity > 0;
  }
  const availableVCpus = finiteNumber(record(host["availableCapacity"])["availableVCpus"]);
  return availableVCpus === undefined || availableVCpus > 0;
}

function awsMacHostAvailableCapacity(
  host: Record<string, unknown>,
  serverType: string,
): number | undefined {
  if (!serverType) {
    return undefined;
  }
  const capacity = record(host["availableCapacity"]);
  const itemsSet = record(capacity["availableInstanceCapacity"]);
  for (const item of items(itemsSet["item"]).map(record)) {
    if (asString(item["instanceType"]) !== serverType) {
      continue;
    }
    return finiteNumber(item["availableCapacity"]);
  }
  return undefined;
}

export function awsHostIDsFromSet(input: unknown): string[] {
  return items(record(input)["item"])
    .map((item) => asString(record(item)["hostId"]) || asString(item))
    .filter(Boolean);
}

export function awsReleaseHostsResult(root: Record<string, unknown>): AWSReleaseHostsResult {
  const unsuccessful = items(record(root["unsuccessful"])["item"])
    .map((item) => {
      const failure = record(item);
      const error = record(failure["error"]);
      return {
        resourceID: asString(failure["resourceId"]),
        code: asString(error["code"]),
        message: asString(error["message"]),
      };
    })
    .filter((failure) => failure.resourceID || failure.code || failure.message);
  return {
    successful: awsHostIDsFromSet(root["successful"]),
    unsuccessful,
  };
}

export function awsMacHostOfferingsFromDescribeInstanceTypeOfferings(
  root: Record<string, unknown>,
  region: string,
): AWSMacHostOffering[] {
  const seen = new Set<string>();
  return items(record(root["instanceTypeOfferingSet"])["item"])
    .map(record)
    .map((item) => ({
      region,
      availabilityZone: asString(item["location"]),
      instanceType: asString(item["instanceType"]),
    }))
    .filter((offering) => {
      if (
        !offering.availabilityZone.startsWith(region) ||
        !offering.instanceType.startsWith("mac") ||
        !offering.instanceType.endsWith(".metal")
      ) {
        return false;
      }
      const key = `${offering.availabilityZone}\0${offering.instanceType}`;
      if (seen.has(key)) {
        return false;
      }
      seen.add(key);
      return true;
    })
    .toSorted((left, right) => {
      const azCompare = left.availabilityZone.localeCompare(right.availabilityZone);
      return azCompare || left.instanceType.localeCompare(right.instanceType);
    });
}

function tagMap(input: unknown): Record<string, string> {
  const out: Record<string, string> = {};
  for (const item of items(record(input)["item"])) {
    const tag = record(item);
    const key = asString(tag["key"]);
    if (key) {
      out[key] = asString(tag["value"]);
    }
  }
  return out;
}

function addTags(
  params: Record<string, string>,
  prefix: string,
  labels: Record<string, string>,
): void {
  Object.entries(labels)
    .toSorted(([left], [right]) => left.localeCompare(right))
    .forEach(([key, value], index) => {
      const tag = index + 1;
      params[`${prefix}.${tag}.Key`] = key;
      params[`${prefix}.${tag}.Value`] = value;
    });
}

export function addRunInstancesTagSpecifications(
  params: Record<string, string>,
  labels: Record<string, string>,
  market: string,
): void {
  params["TagSpecification.1.ResourceType"] = "instance";
  params["TagSpecification.2.ResourceType"] = "volume";
  addTags(params, "TagSpecification.1.Tag", labels);
  addTags(params, "TagSpecification.2.Tag", labels);
  if (market !== "on-demand") {
    params["TagSpecification.3.ResourceType"] = "spot-instances-request";
    addTags(params, "TagSpecification.3.Tag", labels);
  }
}

export async function awsRunInstancesParams(input: {
  config: LeaseConfig;
  leaseID: string;
  imageID: string;
  securityGroupID: string;
  rootGB: number;
  rootDevice: string;
  instanceProfile: string;
  subnetID: string;
  labels: Record<string, string>;
}): Promise<Record<string, string>> {
  const { config } = input;
  const params: Record<string, string> = {
    ClientToken: input.leaseID,
    ImageId: input.imageID,
    InstanceType: config.serverType,
    MaxCount: "1",
    MinCount: "1",
    UserData: await awsRunInstancesUserData(config),
    "BlockDeviceMapping.1.DeviceName": input.rootDevice,
    "BlockDeviceMapping.1.Ebs.DeleteOnTermination": "true",
    "BlockDeviceMapping.1.Ebs.Encrypted": "true",
    "BlockDeviceMapping.1.Ebs.VolumeSize": String(Math.max(1, input.rootGB)),
    "BlockDeviceMapping.1.Ebs.VolumeType": "gp3",
  };
  if (config.awsPrivate) {
    params["MetadataOptions.HttpEndpoint"] = "enabled";
    params["MetadataOptions.HttpPutResponseHopLimit"] = "1";
    params["MetadataOptions.HttpTokens"] = "required";
    params["MetadataOptions.InstanceMetadataTags"] = "disabled";
  } else {
    params["KeyName"] = config.providerKey;
  }
  if (config.capacityMarket !== "on-demand") {
    params["InstanceMarketOptions.MarketType"] = "spot";
    if (config.awsSpotMaxPriceUSD !== undefined)
      params["InstanceMarketOptions.SpotOptions.MaxPrice"] = String(config.awsSpotMaxPriceUSD);
    params["InstanceMarketOptions.SpotOptions.InstanceInterruptionBehavior"] = "terminate";
    params["InstanceMarketOptions.SpotOptions.SpotInstanceType"] = "one-time";
  }
  if (input.instanceProfile) {
    params["IamInstanceProfile.Name"] = input.instanceProfile;
  }
  if (input.subnetID) {
    params["NetworkInterface.1.AssociatePublicIpAddress"] = config.awsPrivate ? "false" : "true";
    params["NetworkInterface.1.DeleteOnTermination"] = "true";
    params["NetworkInterface.1.DeviceIndex"] = "0";
    params["NetworkInterface.1.SecurityGroupId.1"] = input.securityGroupID;
    params["NetworkInterface.1.SubnetId"] = input.subnetID;
  } else {
    params["SecurityGroupId.1"] = input.securityGroupID;
  }
  addRunInstancesTagSpecifications(params, input.labels, config.capacityMarket);
  return params;
}

function record(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}

function items(value: unknown): unknown[] {
  if (Array.isArray(value)) {
    return value;
  }
  return value === undefined ? [] : [value];
}

function imageSnapshotIDs(image: Record<string, unknown>): string[] {
  const mappings = items(record(image["blockDeviceMapping"])["item"]);
  const snapshots = mappings
    .map((mapping) => asString(record(record(mapping)["ebs"])["snapshotId"]))
    .filter((snapshotID) => snapshotID !== "");
  return [...new Set(snapshots)];
}

function fastSnapshotRestoreItems(
  root: Record<string, unknown>,
  field: string,
): ProviderFastSnapshotRestore[] {
  return items(record(root[field])["item"]).map((entry) => {
    const item = record(entry);
    const error = record(item["error"]);
    const state = asString(item["state"] ?? error["code"]);
    const stateTransitionReason = asString(item["stateTransitionReason"] ?? error["message"]);
    return {
      snapshotID: asString(item["snapshotId"] ?? item["sourceSnapshotId"]),
      availabilityZone: asString(item["availabilityZone"]),
      ...(state ? { state } : {}),
      ...(stateTransitionReason ? { stateTransitionReason } : {}),
    };
  });
}

function tagValue(resource: Record<string, unknown>, key: string): string {
  for (const tag of items(record(resource["tagSet"])["item"])) {
    const item = record(tag);
    if (asString(item["key"]) === key) return asString(item["value"]);
  }
  return "";
}

function isRetryableSnapshotDeleteError(message: string): boolean {
  return (
    message.includes("InvalidSnapshot.InUse") ||
    message.includes("RequestLimitExceeded") ||
    message.includes("Throttl") ||
    message.includes("ServiceUnavailable") ||
    message.includes("InternalError") ||
    message.includes("http 5") ||
    message.toLowerCase().includes("currently in use")
  );
}

function asString(value: unknown): string {
  if (typeof value === "string") {
    return value;
  }
  if (typeof value === "number" || typeof value === "boolean") {
    return String(value);
  }
  return "";
}

function assignSSHIngressRange(
  params: Record<string, string>,
  cidr: string,
  describe: boolean,
): void {
  const family = sshIngressRangeFamily(ingressFamily(cidr));
  params[family.param] = cidr;
  if (describe) {
    params[family.descriptionParam] = awsSSHIngressDescription;
  }
}

function assignSSHIngressRule(params: Record<string, string>, rule: SSHIngressRule): void {
  params[sshIngressRangeFamily(rule.family).param] = rule.cidr;
}

function ingressFamily(cidr: string): SSHIngressRule["family"] {
  return cidr.includes(":") ? "ipv6" : "ipv4";
}

function sshIngressRangeFamily(family: SSHIngressRule["family"]) {
  return family === "ipv6" ? sshIngressRangeFamilies[1] : sshIngressRangeFamilies[0];
}

export function crabboxSSHIngressRules(group: unknown, ports: string[]): SSHIngressRule[] {
  return sshIngressRules(group, ports)
    .filter((rule) => rule.description === awsSSHIngressDescription)
    .map(stripSSHIngressRuleDescription);
}

export function reclaimableCrabboxSSHIngressRules(
  group: unknown,
  ports: string[],
  cidrs: string[],
): SSHIngressRule[] {
  const desired = new Set(cidrs.map((cidr) => cidr.trim()).filter(Boolean));
  const includeLegacyUnlabeled = isCrabboxManagedSecurityGroup(group);
  return sshIngressRules(group, ports)
    .filter((rule) => {
      if (desired.has(rule.cidr)) {
        return false;
      }
      return (
        rule.description === awsSSHIngressDescription ||
        (includeLegacyUnlabeled && rule.description === "")
      );
    })
    .map(stripSSHIngressRuleDescription);
}

function sshIngressRules(group: unknown, ports: string[]): DescribedSSHIngressRule[] {
  const wantedPorts = new Set(ports);
  const rules: DescribedSSHIngressRule[] = [];
  for (const permission of items(record(record(group)["ipPermissions"])["item"])) {
    const entry = record(permission);
    const protocol = asString(entry["ipProtocol"]);
    const fromPort = asString(entry["fromPort"]);
    const toPort = asString(entry["toPort"]);
    if (protocol !== "tcp" || fromPort !== toPort || !wantedPorts.has(fromPort)) {
      continue;
    }
    for (const family of sshIngressRangeFamilies) {
      for (const range of items(record(entry[family.rangesField])["item"])) {
        const value = record(range);
        rules.push({
          cidr: asString(value[family.cidrField]),
          description: asString(value["description"]),
          family: family.family,
          port: fromPort,
        });
      }
    }
  }
  return rules.filter((rule) => rule.cidr);
}

function stripSSHIngressRuleDescription(rule: DescribedSSHIngressRule): SSHIngressRule {
  return {
    cidr: rule.cidr,
    family: rule.family,
    port: rule.port,
  };
}

export function staleCrabboxSSHIngressRules(
  group: unknown,
  ports: string[],
  cidrs: string[],
): SSHIngressRule[] {
  const desired = new Set(cidrs.map((cidr) => cidr.trim()).filter(Boolean));
  return crabboxSSHIngressRules(group, ports).filter((rule) => !desired.has(rule.cidr));
}

function isCrabboxManagedSecurityGroup(group: unknown): boolean {
  const entry = record(group);
  const tags = tagMap(entry["tagSet"]);
  return (
    asString(entry["groupName"]) === "crabbox-runners" ||
    tags["crabbox"] === "true" ||
    tags["created_by"] === "crabbox"
  );
}

export function isAWSSecurityGroupRuleLimitError(message: string): boolean {
  return message.includes("RulesPerSecurityGroupLimitExceeded");
}

function isAWSInsufficientCapacityOnHostError(message: string): boolean {
  return message.includes("InsufficientCapacityOnHost");
}

export function awsLaunchCandidates(
  config: Pick<
    LeaseConfig,
    "serverType" | "serverTypeExplicit" | "class" | "target" | "windowsMode" | "architecture"
  > &
    Partial<Pick<LeaseConfig, "awsInstanceTypes" | "awsNestedVirtualization">>,
): string[] {
  const nested = awsLinuxNestedVirtualization(config);
  const configuredInstanceTypes = config.awsInstanceTypes ?? [];
  if (configuredInstanceTypes.length > 0) {
    return uniqueStrings(configuredInstanceTypes);
  }
  if (config.serverTypeExplicit) {
    return [config.serverType];
  }
  let profileCandidates = awsInstanceTypeCandidatesForTargetClass(
    config.target,
    config.class,
    config.windowsMode,
    config.architecture,
    nested,
  );
  if (nested) {
    const storedType = concreteStoredServerType(config.serverType, config.class);
    const fallback = isCanonicalProviderClass(config.class)
      ? []
      : [awsNestedVirtualizationFallbackInstanceType];
    return uniqueProviderMachineCandidates(
      [storedType, ...profileCandidates, ...fallback].filter(awsInstanceTypeProvidesLinuxKVM),
    );
  }
  if (config.target === "macos" && !isCanonicalProviderClass(config.class)) {
    profileCandidates = uniqueProviderMachineCandidates([config.class, ...profileCandidates]);
  }
  if (profileCandidates.length === 0 && isCanonicalProviderClass(config.class)) {
    const storedType = concreteStoredServerType(config.serverType, config.class);
    return storedType ? [storedType] : [];
  }
  const storedType = concreteStoredServerType(config.serverType, config.class);
  if (config.target === "macos") {
    return uniqueProviderMachineCandidates([storedType, ...profileCandidates]);
  }
  const policyFallback =
    config.target === "windows"
      ? config.windowsMode === "wsl2"
        ? "m8i.large"
        : "t3.large"
      : config.architecture === "arm64"
        ? "t4g.small"
        : "t3.small";
  return uniqueProviderMachineCandidates([storedType, ...profileCandidates, policyFallback]);
}

export function awsRegionCandidates(
  config: Pick<LeaseConfig, "awsRegion" | "capacityRegions"> &
    Partial<
      Pick<
        LeaseConfig,
        | "awsPrivate"
        | "awsRegionOnly"
        | "target"
        | "hostID"
        | "awsMacHostID"
        | "awsAMI"
        | "awsSnapshot"
      >
    >,
  env: Pick<Env, "CRABBOX_AWS_REGION" | "CRABBOX_CAPACITY_REGIONS">,
  preferredRegion = "eu-west-1",
): string[] {
  if (config.awsPrivate || config.awsRegionOnly) {
    return [requireAWSRegion(config.awsRegion, "awsRegion")];
  }
  if (
    config.target === "macos" &&
    (config.hostID || config.awsMacHostID || config.awsAMI || config.awsSnapshot)
  ) {
    return validAWSRegionCandidates([
      config.awsRegion || preferredRegion || env.CRABBOX_AWS_REGION || "",
    ]);
  }
  return validAWSRegionCandidates([
    config.awsRegion,
    preferredRegion,
    env.CRABBOX_AWS_REGION ?? "",
    ...splitCommaList(env.CRABBOX_CAPACITY_REGIONS ?? ""),
    ...config.capacityRegions,
  ]);
}

function validAWSRegionCandidates(values: string[]): string[] {
  return uniqueStrings(values.map(sanitizeAWSRegion).filter(Boolean));
}

export function awsAvailabilityZoneForRegion(
  config: Pick<LeaseConfig, "capacityAvailabilityZones">,
  env: Pick<Env, "CRABBOX_CAPACITY_AVAILABILITY_ZONES">,
  region: string,
): string {
  return (
    uniqueStrings([
      ...config.capacityAvailabilityZones,
      ...splitCommaList(env.CRABBOX_CAPACITY_AVAILABILITY_ZONES ?? ""),
    ]).find((zone) => zone.startsWith(region)) ?? ""
  );
}

export function applyAWSRunInstanceTargetOptions(
  params: Record<string, string>,
  config: Pick<LeaseConfig, "target" | "windowsMode"> &
    Partial<Pick<LeaseConfig, "serverType" | "awsNestedVirtualization">>,
): void {
  const wsl2 = config.target === "windows" && config.windowsMode === "wsl2";
  // Bare-metal sizes already expose /dev/kvm and do not take the CPU option.
  const linuxNested =
    awsLinuxNestedVirtualization(config) && !awsInstanceTypeIsBareMetal(config.serverType ?? "");
  if (wsl2 || linuxNested) {
    params["CpuOptions.NestedVirtualization"] = "enabled";
  }
}

function awsLinuxNestedVirtualization(
  config: Pick<LeaseConfig, "target"> & Partial<Pick<LeaseConfig, "awsNestedVirtualization">>,
): boolean {
  return config.awsNestedVirtualization === true && config.target === "linux";
}

export function awsQuotaCodeForMarket(market: string): string {
  return market === "on-demand" ? awsOnDemandQuotaCode : awsSpotQuotaCode;
}

function awsMacHostFamily(serverType: string): string {
  return serverType.split(".")[0]?.toLowerCase() ?? "";
}

function awsMacOSAMIQuery(serverType: string): {
  name: string;
  architecture: "arm64_mac" | "x86_64_mac";
} {
  if (serverType.startsWith("mac1.")) {
    return { name: "amzn-ec2-macos-14.*", architecture: "x86_64_mac" };
  }
  if (serverType.startsWith("mac-m")) {
    return { name: "amzn-ec2-macos-15.*-arm64", architecture: "arm64_mac" };
  }
  return { name: "amzn-ec2-macos-14.*-arm64", architecture: "arm64_mac" };
}

function awsServiceQuotaFromRecord(value: unknown): AWSServiceQuota | undefined {
  const quota = record(value);
  const quotaCode = asString(quota["QuotaCode"]);
  const quotaName = asString(quota["QuotaName"]);
  if (!quotaCode || !quotaName) {
    return undefined;
  }
  const out: AWSServiceQuota = { quotaCode, quotaName };
  const serviceCode = asString(quota["ServiceCode"]);
  const valueNumber = finiteNumber(quota["Value"]);
  const unit = asString(quota["Unit"]);
  if (serviceCode) {
    out.serviceCode = serviceCode;
  }
  if (valueNumber !== undefined) {
    out.value = valueNumber;
  }
  if (typeof quota["Adjustable"] === "boolean") {
    out.adjustable = quota["Adjustable"];
  }
  if (typeof quota["GlobalQuota"] === "boolean") {
    out.globalQuota = quota["GlobalQuota"];
  }
  if (unit) {
    out.unit = unit;
  }
  return out;
}

function awsUsesStandardVCPUQuota(serverType: string): boolean {
  // Accelerators, HPC, and high-memory families have separate quota buckets.
  return /^(?:[acdhimrtz]|im|is)[0-9]/.test(serverType);
}

export function awsQuotaPreflightAttempt(
  serverType: string,
  market: string,
  region: string,
  quotaValue: number | undefined,
  needed: number | undefined,
): ProvisioningAttempt | undefined {
  if (
    !awsUsesStandardVCPUQuota(serverType) ||
    !needed ||
    quotaValue === undefined ||
    quotaValue >= needed
  ) {
    return undefined;
  }
  const quotaCode = awsQuotaCodeForMarket(market);
  return {
    region,
    serverType,
    market,
    category: "quota",
    message: `quota ${quotaCode} in ${region} is ${quotaValue} vCPUs; ${serverType} needs ${needed} vCPUs`,
  };
}

type AWSCapacityReadinessConfig = Pick<
  LeaseConfig,
  | "target"
  | "windowsMode"
  | "architecture"
  | "class"
  | "serverType"
  | "capacityMarket"
  | "capacityFallback"
>;

export function awsCapacityReadinessCheckForQuota(
  config: AWSCapacityReadinessConfig,
  market: string,
  region: string,
  quotaValue: number | undefined,
  vcpus: ReadonlyMap<string, number>,
): AWSCapacityReadinessCheck {
  const quotaCode = awsQuotaCodeForMarket(market);
  const needed = vcpus.get(config.serverType);
  const details: Record<string, string> = {
    provider: "aws",
    market,
    region,
    quota_code: quotaCode,
    default_class: config.class,
    default_type: config.serverType,
    default_needed_vcpus: needed === undefined ? "unknown" : String(needed),
  };
  if (!awsUsesStandardVCPUQuota(config.serverType)) {
    delete details["quota_code"];
    details["hint"] = "unsupported_instance_quota";
    return {
      status: "skip",
      check: "capacity",
      message: awsCapacityReadinessMessage("provider=aws capacity=unknown", details),
      details,
    };
  }
  if (quotaValue === undefined) {
    details["hint"] = "servicequotas_unavailable_or_forbidden";
    return {
      status: "skip",
      check: "capacity",
      message: awsCapacityReadinessMessage("provider=aws capacity=unknown", details),
      details,
    };
  }
  details["limit_vcpus"] = String(Math.trunc(quotaValue));
  if (!needed) {
    details["hint"] = "unknown_instance_vcpus";
    return {
      status: "skip",
      check: "capacity",
      message: awsCapacityReadinessMessage("provider=aws capacity=unknown", details),
      details,
    };
  }
  if (quotaValue < needed) {
    const recommendation = awsRecommendedClassForQuota(config, Math.trunc(quotaValue), vcpus);
    if (recommendation) {
      details["recommended_class"] = recommendation.machineClass;
      details["recommended_type"] = recommendation.serverType;
    }
    details["hint"] = "lower_class_or_request_quota";
    return {
      status: "warning",
      check: "capacity",
      message: awsCapacityReadinessMessage("provider=aws capacity=quota_pressure", details),
      details,
    };
  }
  details["capacity"] = "unknown";
  details["quota_limit"] = "sufficient";
  details["usage"] = "unchecked";
  details["hint"] = "check_regional_quota_usage";
  return {
    status: "ok",
    check: "capacity",
    message: awsCapacityReadinessMessage("provider=aws", details),
    details,
  };
}

function awsCapacityReadinessMarkets(config: AWSCapacityReadinessConfig): string[] {
  const markets = [config.capacityMarket || "spot"];
  if (config.capacityMarket === "spot" && config.capacityFallback.startsWith("on-demand")) {
    markets.push("on-demand");
  }
  return uniqueStrings(markets);
}

function awsCapacityReadinessMessage(prefix: string, details: Record<string, string>): string {
  const suffix = Object.entries(details)
    .filter(([key, value]) => key !== "provider" && value)
    .toSorted(([left], [right]) => left.localeCompare(right))
    .map(([key, value]) => `${key}=${value.replaceAll(" ", "_")}`)
    .join(" ");
  return suffix ? `${prefix} ${suffix}` : prefix;
}

function awsCapacityRecommendationCandidates(
  config: Pick<LeaseConfig, "target" | "windowsMode" | "architecture"> &
    Partial<Pick<LeaseConfig, "awsNestedVirtualization">>,
): { machineClass: string; serverType: string }[] {
  const nested = awsLinuxNestedVirtualization(config);
  const candidates: { machineClass: string; serverType: string }[] = [];
  for (const machineClass of ["beast", "large", "fast", "standard", "small", "tiny"]) {
    const [serverType] = awsInstanceTypeCandidatesForTargetClass(
      config.target,
      machineClass,
      config.windowsMode,
      config.architecture,
      nested,
    );
    if (serverType) candidates.push({ machineClass, serverType });
  }
  for (const serverType of awsInstanceTypeCandidatesForTargetClass(
    config.target,
    "standard",
    config.windowsMode,
    config.architecture,
    nested,
  )) {
    candidates.push({ machineClass: "standard", serverType });
  }
  return candidates;
}

function awsRecommendedClassForQuota(
  config: Pick<LeaseConfig, "target" | "windowsMode" | "architecture"> &
    Partial<Pick<LeaseConfig, "awsNestedVirtualization">>,
  limitVCPUs: number,
  vcpus: ReadonlyMap<string, number>,
): { machineClass: string; serverType: string } | undefined {
  if (limitVCPUs <= 0) return undefined;
  return awsCapacityRecommendationCandidates(config).find(({ serverType }) => {
    const needed = vcpus.get(serverType);
    return needed !== undefined && needed > 0 && needed <= limitVCPUs;
  });
}

function uniqueStrings(values: string[]): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const value of values) {
    const normalized = value.trim();
    if (normalized && !seen.has(normalized)) {
      seen.add(normalized);
      out.push(normalized);
    }
  }
  return out;
}

function splitCommaList(value: string): string[] {
  return value
    .split(",")
    .map((item) => item.trim())
    .filter(Boolean);
}

function shellQuote(value: string): string {
  return `'${value.replaceAll("'", `'"'"'`)}'`;
}

function positiveInt(value: string | undefined): number {
  if (!value) {
    return 0;
  }
  const parsed = Number.parseInt(value, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

function positiveFloat(value: string): number | undefined {
  const parsed = Number.parseFloat(value);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : undefined;
}

function positiveNumber(value: unknown): number | undefined {
  const parsed = typeof value === "number" ? value : Number.parseFloat(String(value));
  return Number.isFinite(parsed) && parsed > 0 ? parsed : undefined;
}

function finiteNumber(value: unknown): number | undefined {
  const parsed = typeof value === "number" ? value : Number.parseFloat(String(value));
  return Number.isFinite(parsed) ? parsed : undefined;
}

const opaqueAWSHTTP400XMLDeclaration = '<?xml version="1.0" encoding="UTF-8"?>';

export function awsProvisioningErrorCategory(message: string): string {
  if (isAWSRunInstancesOutcomeUncertain(message)) return "";
  if (message.includes("no available EC2 Mac Dedicated Host")) {
    return "capacity";
  }
  if (message.includes("no AWS AMI found")) {
    return "region";
  }
  if (
    message.includes("InsufficientInstanceCapacity") ||
    message.includes("UnfulfillableCapacity") ||
    isAWSInsufficientCapacityOnHostError(message)
  ) {
    return "capacity";
  }
  if (message.includes("MaxSpotInstanceCountExceeded") || message.includes("VcpuLimitExceeded")) {
    return "quota";
  }
  if (message.includes("Unsupported") || message.includes("InvalidParameterValue")) {
    return "unsupported";
  }
  if (
    message.includes("InvalidParameterCombination") &&
    (message.includes("Free Tier") ||
      message.includes("eligible") ||
      message.includes("InstanceType") ||
      message.includes("instance type"))
  ) {
    return "policy";
  }
  if (isOpaqueAWSHTTP400XMLOnlyError(message)) {
    return "capacity";
  }
  return "";
}

export function isAWSMarketFallbackError(message: string): boolean {
  if (
    message.includes("InsufficientInstanceCapacity") ||
    message.includes("UnfulfillableCapacity") ||
    message.includes("MaxSpotInstanceCountExceeded") ||
    message.includes("VcpuLimitExceeded")
  ) {
    return true;
  }
  const category = awsProvisioningErrorCategory(message);
  return /\bspot\b/i.test(message) && (category === "unsupported" || category === "policy");
}

function isOpaqueAWSHTTP400XMLOnlyError(message: string): boolean {
  const entries = message
    .split(";")
    .map((entry) => entry.trim())
    .filter(Boolean);
  return entries.length > 0 && entries.every(isOpaqueAWSHTTP400XMLEntry);
}

function isOpaqueAWSHTTP400XMLEntry(entry: string): boolean {
  const awsIndex = entry.indexOf("aws ");
  if (awsIndex < 0) {
    return false;
  }
  if (awsIndex > 0 && !entry.slice(0, awsIndex).trimEnd().endsWith(":")) {
    return false;
  }

  const payload = entry.slice(awsIndex);
  const separator = ": http 400: ";
  const separatorIndex = payload.indexOf(separator);
  if (separatorIndex <= "aws ".length) {
    return false;
  }
  const operation = payload.slice("aws ".length, separatorIndex);
  if (!isAWSOperationName(operation)) {
    return false;
  }
  return payload.slice(separatorIndex + separator.length).trim() === opaqueAWSHTTP400XMLDeclaration;
}

function isAWSOperationName(value: string): boolean {
  if (!value) {
    return false;
  }
  for (const char of value) {
    const code = char.charCodeAt(0);
    const isUpper = code >= 65 && code <= 90;
    const isLower = code >= 97 && code <= 122;
    if (!isUpper && !isLower) {
      return false;
    }
  }
  return true;
}

export function isRetryableAWSProvisioningError(message: string): boolean {
  return awsProvisioningErrorCategory(message) !== "";
}

export function isAWSInstanceNotFoundError(message: string): boolean {
  return message.includes("InvalidInstanceID.NotFound");
}

export function isAWSManagedNodePendingError(message: string): boolean {
  return message.includes("InvalidInstanceId");
}

export function isAWSRunInstancesOutcomeUncertain(message: string): boolean {
  return message.includes(awsRunInstancesOutcomeUncertain);
}

export function isAWSInvalidHostIDError(message: string): boolean {
  return message.includes("InvalidHostID.NotFound");
}

function trimBody(text: string): string {
  return text.length > 500 ? `${text.slice(0, 500)}...` : text;
}

function conciseAWSProvisioningMessage(message: string): string {
  const code = /<Code>([^<]+)<\/Code>/.exec(message)?.[1] ?? "";
  const detail = /<Message>([^<]+)<\/Message>/.exec(message)?.[1] ?? "";
  if (code && detail) {
    return `${code}: ${detail}`;
  }
  return trimBody(message).replace(/\s+/g, " ");
}

function conciseAWSMacHostDryRunMessage(message: string): string {
  const code = /<Code>([^<]+)<\/Code>/.exec(message)?.[1] ?? "";
  if (code === "DryRunOperation" || message.includes("DryRunOperation")) {
    return "DryRunOperation: request would have succeeded";
  }
  if (code === "UnauthorizedOperation" || message.includes("UnauthorizedOperation")) {
    return "UnauthorizedOperation: coordinator AWS identity needs EC2 Mac host lifecycle permissions, including ec2:AllocateHosts and ec2:CreateTags";
  }
  if (code) {
    return code;
  }
  if (message.includes("Encoded authorization failure") || message.includes("arn:aws:iam::")) {
    return "AWS authorization failure: details omitted";
  }
  return trimBody(message).replace(/\s+/g, " ");
}

function sleep(ms: number): Promise<void> {
  return providerSleep(ms, providerRequestSignal(ms + 1_000, undefined, "aws", "poll wait"));
}

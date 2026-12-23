import { AzureSKUAvailability } from "./azure-skus";
import { azureWindowsBootstrapPowerShell, cloudInit } from "./bootstrap";
import {
  azureFullCachingSeriesEligible,
  normalizeAzureOSDiskMode,
  azureSupportsEphemeralFullCaching,
  azureSupportsEphemeralOS,
  azureVMSizeCandidatesForTargetClass,
  concreteStoredServerType,
  isCanonicalProviderClass,
  uniqueProviderMachineCandidates,
  sshPorts,
  validatedCIDRs,
  type LeaseConfig,
} from "./config";
import { measureCreationStep, recordCreationStep } from "./creation-events";
import { sha256Hex } from "./encoding";
import { ExpiringTokenCache, type ExpiringToken } from "./expiring-token-cache";
import {
  ProviderRequestTimeoutError,
  providerFetch,
  providerRequestSignal,
  providerRequestTimeoutMs,
  providerSleep,
  waitForProviderSignal,
} from "./provider-deadline";
import { leaseProviderLabels, providerLabelsOwnedByLease } from "./provider-labels";
import {
  ProviderProvisioningCleanupError,
  ProviderResourceUnresolvedError,
  ProviderCleanupRefusedError,
  providerProvisioningCleanupClaim,
} from "./provider-provisioning";
import {
  ProvisioningAttemptHistory,
  ProvisioningAttemptsError,
  type ReserveCandidate,
} from "./provisioning-attempts";
import { leaseProviderName } from "./slug";
import type {
  Env,
  LeaseRecord,
  ProviderCheckpointOwnership,
  ProviderImage,
  ProviderMachine,
  ProvisioningAttempt,
} from "./types";

export { azureSupportsEphemeralFullCaching, azureSupportsEphemeralOS } from "./config";

const ADDRESS_SPACE = "10.42.0.0/16";
const SUBNET_CIDR = "10.42.0.0/24";
const API_VERSIONS = {
  resources: "2021-04-01",
  network: "2024-05-01",
  compute: "2024-07-01",
  disks: "2024-03-02",
};
const COMPUTE_FULL_CACHING_API_VERSION = "2026-04-01";
const DELETE_RETRY_ATTEMPTS = 13;
const DELETE_RETRY_DELAY_MS = 15_000;
const MIN_LRO_POLL_INTERVAL_MS = 15_000;
const DEFAULT_AZURE_NETWORK_LRO_TIMEOUT_MS = 60_000;
const DEFAULT_AZURE_VM_CREATE_TIMEOUT_MS = 180_000;
const AZURE_CREATE_BUDGET_MS = 25 * 60_000;
const DEFAULT_AZURE_SPOT_FALLBACK_MS = 120_000;
const DEFAULT_AZURE_LINUX_IMAGE = "Canonical:ubuntu-26_04-lts:server:latest";
const DEFAULT_AZURE_LINUX_ARM64_IMAGE = "Canonical:ubuntu-26_04-lts:server-arm64:latest";
const AZURE_NOBLE_LINUX_IMAGE = "Canonical:ubuntu-24_04-lts:server:latest";
const AZURE_NOBLE_LINUX_ARM64_IMAGE = "Canonical:ubuntu-24_04-lts:server-arm64:latest";
const LEGACY_AZURE_JAMMY_IMAGE = "Canonical:0001-com-ubuntu-server-jammy:22_04-lts-gen2:latest";
const LEGACY_AZURE_NOBLE_GEN2_IMAGE =
  "Canonical:0001-com-ubuntu-server-noble:24_04-lts-gen2:latest";
const DEFAULT_AZURE_WINDOWS_IMAGE =
  "MicrosoftWindowsServer:windowsserver2022:2022-datacenter-smalldisk-g2:latest";
const AZURE_TRUFFLEHOG_VERSION = "3.100.1";
const AZURE_TRUFFLEHOG_AMD64_SHA256 =
  "b2460688116f29ce33f1afe16d14fef3fa3db928e74ba55a6c9fed392c60ad69";
const AZURE_TRUFFLEHOG_ARM64_SHA256 =
  "017b4f2124199c164579caff85c07839be1c79f6e5908b0f1dd3bccc775c6452";

export function azureLinuxCloudInit(config: LeaseConfig): string {
  return cloudInit(config, azureLinuxTruffleHogBootstrap());
}

function azureLinuxTruffleHogBootstrap(): string {
  const versionPattern = AZURE_TRUFFLEHOG_VERSION.replaceAll(".", "[.]");
  return `    if ! command -v trufflehog >/dev/null 2>&1 || ! trufflehog --no-update --version | grep -Eq '(^|[[:space:]])${versionPattern}($|[[:space:]])'; then
      trufflehog_version=${AZURE_TRUFFLEHOG_VERSION}
      trufflehog_arch="$(dpkg --print-architecture)"
      case "$trufflehog_arch" in
        amd64) trufflehog_sha256=${AZURE_TRUFFLEHOG_AMD64_SHA256} ;;
        arm64) trufflehog_sha256=${AZURE_TRUFFLEHOG_ARM64_SHA256} ;;
        *) echo "unsupported TruffleHog architecture: $trufflehog_arch" >&2; exit 1 ;;
      esac
      trufflehog_archive="trufflehog_\${trufflehog_version}_linux_\${trufflehog_arch}.tar.gz"
      trufflehog_url="https://github.com/trufflesecurity/trufflehog/releases/download/v\${trufflehog_version}/\${trufflehog_archive}"
      trufflehog_tmp="$(mktemp -d)"
      retry curl -fsSL --output "$trufflehog_tmp/$trufflehog_archive" "$trufflehog_url"
      (
        cd "$trufflehog_tmp"
        printf '%s  %s\\n' "$trufflehog_sha256" "$trufflehog_archive" | sha256sum -c -
      )
      tar --no-same-owner -xzf "$trufflehog_tmp/$trufflehog_archive" -C "$trufflehog_tmp" trufflehog
      trufflehog_candidate="$(mktemp /usr/local/bin/trufflehog.tmp.XXXXXX)"
      install -m 0755 "$trufflehog_tmp/trufflehog" "$trufflehog_candidate"
      if ! "$trufflehog_candidate" --no-update --version | grep -Eq '(^|[[:space:]])${versionPattern}($|[[:space:]])'; then
        rm -f "$trufflehog_candidate"
        rm -rf "$trufflehog_tmp"
        exit 1
      fi
      mv -f "$trufflehog_candidate" /usr/local/bin/trufflehog
      rm -rf "$trufflehog_tmp"
    fi
    trufflehog --no-update --version`;
}

export function azureOwnedDeleteClaimKey(
  providerScope: string,
  cloudID: string,
  leaseID: string,
): string {
  return ["provider:azure:delete-claim", providerScope, cloudID, leaseID]
    .map((part) => encodeURIComponent(part))
    .join(":");
}

export function azureDeferredCleanupKey(
  request: Pick<
    AzureDeferredCleanupRequest,
    "subscription" | "resourceGroup" | "location" | "name"
  >,
): string {
  return `azure-cleanup:${encodeURIComponent(request.subscription)}:${encodeURIComponent(request.resourceGroup)}:${encodeURIComponent(request.location)}:${encodeURIComponent(request.name)}`;
}

export async function azureHasOutstandingCleanup(
  storage: Pick<AzureOwnedDeleteClaimStorage, "get"> | undefined,
  request: Pick<
    AzureDeferredCleanupRequest,
    "subscription" | "resourceGroup" | "location" | "name" | "leaseID"
  > & { providerScope: string },
): Promise<boolean> {
  if (!storage) return false;
  const [deferred, deletion] = await Promise.all([
    storage.get(azureDeferredCleanupKey(request)),
    storage.get(azureOwnedDeleteClaimKey(request.providerScope, request.name, request.leaseID)),
  ]);
  return deferred !== undefined || deletion !== undefined;
}

export function azureCleanupRecoveryAuditKey(
  providerScope: string,
  cloudID: string,
  leaseID: string,
): string {
  return ["provider:azure:cleanup-recovery", providerScope, cloudID, leaseID]
    .map((part) => encodeURIComponent(part))
    .join(":");
}

export interface AzureVM {
  id?: string;
  name?: string;
  location?: string;
  tags?: Record<string, string>;
  properties?: {
    vmId?: string;
    provisioningState?: string;
    hardwareProfile?: { vmSize?: string };
    storageProfile?: {
      osDisk?: {
        managedDisk?: { id?: string };
        osType?: string;
        deleteOption?: string;
        diffDiskSettings?: { option?: string; placement?: string; enableFullCaching?: boolean };
      };
      dataDisks?: {
        name?: string;
        lun?: number;
        deleteOption?: string;
        managedDisk?: { id?: string };
      }[];
    };
    networkProfile?: {
      networkInterfaces?: {
        id?: string;
        deleteOption?: string;
        properties?: { deleteOption?: string };
      }[];
    };
  };
}

interface AzureManagedImage {
  id?: string;
  name?: string;
  location?: string;
  properties?: { provisioningState?: string };
}

interface AzureSnapshot {
  id?: string;
  name?: string;
  location?: string;
  tags?: Record<string, string>;
  properties?: { provisioningState?: string; completionPercent?: number; uniqueId?: string };
}

export interface AzurePublicIP {
  id?: string;
  name?: string;
  location?: string;
  tags?: Record<string, string>;
  properties?: {
    ipAddress?: string;
    resourceGuid?: string;
    ipConfiguration?: { id?: string } | null;
    natGateway?: { id?: string } | null;
    linkedPublicIPAddress?: { id?: string } | null;
    servicePublicIPAddress?: { id?: string } | null;
  };
}

interface AzureResourceReference {
  id?: string;
  deleteOption?: string;
}

interface AzureNICIPConfiguration {
  id?: string;
  properties?: {
    publicIPAddress?: AzureResourceReference;
    loadBalancerBackendAddressPools?: AzureResourceReference[];
    applicationGatewayBackendAddressPools?: AzureResourceReference[];
    applicationSecurityGroups?: AzureResourceReference[];
    loadBalancerInboundNatRules?: AzureResourceReference[];
    privateLinkConnectionProperties?: Record<string, unknown> | null;
    virtualNetworkTaps?: AzureResourceReference[];
    gatewayLoadBalancer?: AzureResourceReference | null;
  };
}

export interface AzureNIC {
  id?: string;
  name?: string;
  location?: string;
  tags?: Record<string, string>;
  properties?: {
    resourceGuid?: string;
    virtualMachine?: AzureResourceReference;
    privateEndpoint?: AzureResourceReference | null;
    privateLinkService?: AzureResourceReference | null;
    hostedWorkloads?: string[];
    tapConfigurations?: AzureResourceReference[];
    ipConfigurations?: AzureNICIPConfiguration[];
  };
}

export interface AzureDisk {
  id?: string;
  name?: string;
  location?: string;
  managedBy?: string;
  managedByExtended?: string[];
  tags?: Record<string, string>;
  properties?: { uniqueId?: string };
}

interface AzureLeaseResourceInventory {
  vms: AzureVM[];
  nics: AzureNIC[];
  pips: AzurePublicIP[];
  disks: AzureDisk[];
}

interface AzureReconciliationResourceSet {
  cloudID: string;
  canonicalVMID: string;
  canonicalNICID: string;
  canonicalPIPID: string;
  vm?: AzureVM;
  nic?: AzureNIC;
  pip?: AzurePublicIP;
  disk?: AzureDisk;
}

interface AzureReconciliationCanonicalIDs {
  vmID: string;
  nicID: string;
  pipID: string;
}

type AzureLeaseResource =
  | { kind: "virtualMachines"; resource: AzureVM }
  | { kind: "networkInterfaces"; resource: AzureNIC }
  | { kind: "publicIPAddresses"; resource: AzurePublicIP }
  | { kind: "disks"; resource: AzureDisk };

interface AzureOwnedDeleteResources {
  vm: boolean;
  nic: boolean;
  pip: boolean;
  disk: boolean;
}

interface AzureOwnedDeleteInspection extends AzureOwnedDeleteResources {
  resourceIdentity: string;
  diskResource?: AzureDisk;
  stableResourceIdentity: string;
  ephemeralOSDisk: boolean;
}

type OwnedDeleteLease = Pick<
  LeaseRecord,
  "id" | "slug" | "provider" | "cloudID" | "owner" | "providerScope"
>;
type AzureResourceRequest = <T>(
  method: string,
  path: string,
  api: string,
  body?: unknown,
) => Promise<T>;

export interface AzureOwnedDeleteTransport {
  request(
    method: string,
    path: string,
    api: string,
    body?: unknown,
    operation?: boolean,
  ): Promise<{
    status: number;
    resource: unknown;
    operationURL?: string;
  }>;
}

interface AzureOwnedDeleteClaim {
  version: 1 | 2 | 3;
  provider: "azure";
  leaseID: string;
  slug: string;
  owner: string;
  cloudID: string;
  providerScope: string;
  preparing?: true;
  completed?: true;
  pendingDeletion?: {
    kind: keyof AzureOwnedDeleteResources;
    stableResourceIdentity: string;
    operationURL: string;
    deadline: number;
  };
  canonicalVMID?: string;
  canonicalNICID?: string;
  resourceIdentity?: string;
  stableResourceIdentity?: string;
  partialStableResourceIdentity?: string;
  deletedStableResourceIdentity?: string;
  recovery?: AzureCleanupRecoveryAudit;
  disk?: {
    resourceID: string;
    uniqueID: string;
  };
}

export interface AzureOwnedDeleteReleaseContext {
  resourceIdentity: string;
}

export interface AzureCleanupRecoveryAudit {
  version: 1;
  basis: "operator-confirmed-public-ip-absence";
  leaseID: string;
  slug: string;
  owner: string;
  cloudID: string;
  providerScope: string;
  actor: string;
  confirmedAt: string;
  claimFingerprint: string;
  originalStableResourceIdentity: AzureReconciliationIdentityEntry[];
  previousDeletedStableResourceIdentity: AzureReconciliationIdentityEntry[];
  acknowledgedMissingResourceIdentity: AzureReconciliationIdentityEntry;
  remainingDiskIdentity: AzureReconciliationIdentityEntry;
}

export interface AzureCleanupInspection {
  providerScope: string;
  observedAt: string;
  claimUnchanged: boolean;
  claimFingerprint?: string;
  recoveryAudit?: AzureCleanupRecoveryAudit;
  claim?: {
    version: 1 | 2 | 3;
    preparing?: true;
    completed?: true;
    stableResourceIdentity?: AzureReconciliationIdentityEntry[];
    deletedStableResourceIdentity?: AzureReconciliationIdentityEntry[];
    partialStableResourceIdentity?: AzureReconciliationIdentityEntry[];
    pendingDeletion?: { kind: keyof AzureOwnedDeleteResources; deadline: number };
  };
  resources: Array<
    AzureReconciliationIdentityEntry & { ownership: "matched" | "unclaimed" | "mismatched" }
  >;
  identityMatches: boolean | null;
}

interface AzureResourceList<T> {
  value?: T[];
  nextLink?: string;
}

export interface AzureOwnedDeleteClaimStorage {
  get<T>(key: string): Promise<T | undefined>;
  put<T>(key: string, value: T): Promise<void>;
  delete(key: string): Promise<unknown>;
  transaction?<T>(
    callback: (transaction: AzureOwnedDeleteClaimTransaction) => Promise<T>,
  ): Promise<T>;
}

interface AzureOwnedDeleteClaimTransaction {
  get<T>(key: string): Promise<T | undefined>;
  put<T>(key: string, value: T): Promise<void>;
  delete(key: string): Promise<unknown>;
}

interface AzureSecurityRule {
  name?: string;
  properties?: Record<string, unknown>;
}

interface AzureSKU {
  name?: string;
  resourceType?: string;
  capabilities?: { name?: string; value?: string }[];
}

interface AzureSharedInfraNames {
  vnet: string;
  nsg: string;
}

interface AzureARMOptions {
  lroTimeoutMs?: number;
  pollIntervalMs?: number;
  terminalResourceState?: { path: string; apiVersion: string };
  headers?: Record<string, string>;
}

export class AzureHTTPError extends Error {
  readonly code?: string;
  readonly detail?: string;
  constructor(
    readonly method: string,
    readonly path: string,
    readonly status: number,
    readonly body: string,
  ) {
    super(`azure ${method} ${path}: http ${status}: ${summarizeAzureErrorBody(body)}`);
    try {
      const error = (JSON.parse(body) as { error?: { code?: unknown; message?: unknown } }).error;
      if (typeof error?.code === "string") this.code = error.code;
      if (typeof error?.message === "string") this.detail = error.message;
    } catch {
      // Only structured ARM responses can establish rejection evidence.
    }
  }
}

export function azureDefiniteAllocationRejection(
  status: number,
  code: string | undefined,
  message = "",
): boolean {
  if (![400, 403, 409].includes(status)) return false;
  return (
    [
      "SkuNotAvailable",
      "AllocationFailed",
      "OverconstrainedAllocationRequest",
      "ZonalAllocationFailed",
      "InvalidParameter",
      "QuotaExceeded",
      "InvalidTemplate",
    ].includes(code ?? "") ||
    (code === "OperationNotAllowed" && /\bquota\b/i.test(message))
  );
}

// Every attempted VM was definitively rejected and its owned fragments were deleted.
export class AzureProvisioningRejectedError extends ProvisioningAttemptsError {
  constructor(error: Error) {
    super(error.message, error instanceof ProvisioningAttemptsError ? error.attempts : [], {
      cause: error,
    });
    this.name = "AzureProvisioningRejectedError";
  }
}

export interface AzureDeferredCleanupRequest {
  name: string;
  location: string;
  subscription: string;
  resourceGroup: string;
  leaseID: string;
  slug: string;
  owner: string;
  createdAt: string;
}

export class AzureClient {
  private readonly env: Env;
  private readonly tenant: string;
  private readonly clientID: string;
  private readonly secret: string;
  readonly subscription: string;
  readonly resourceGroup: string;
  readonly vnet: string;
  readonly subnet: string;
  readonly nsg: string;
  readonly image: string;
  readonly sshCIDRs: string[];
  readonly defaultLocation: string;
  private tokenCache = new ExpiringTokenCache();
  private ephemeralOSSupport?: Map<string, boolean>;
  private skuAvailability = new AzureSKUAvailability();
  private createDeadline: number | undefined;
  private readonly deferredCleanup:
    | ((request: AzureDeferredCleanupRequest) => Promise<void>)
    | undefined;
  private readonly ownedDeleteClaimStorage: AzureOwnedDeleteClaimStorage | undefined;
  fetcher: typeof fetch = (input, init) =>
    providerFetch(
      input,
      init,
      this.requestSignal(
        "request",
        init?.signal ?? (input instanceof Request ? input.signal : undefined),
      ),
    );

  private requestSignal(operation: string, callerSignal?: AbortSignal | null): AbortSignal {
    if (this.createDeadline !== undefined) {
      const remaining = this.createDeadline - Date.now();
      const budget = new AbortController();
      const expire = () =>
        budget.abort(new Error("Azure provisioning deadline exceeded after 25m"));
      if (remaining <= 0) expire();
      else AbortSignal.timeout(remaining).addEventListener("abort", expire, { once: true });
      callerSignal = callerSignal ? AbortSignal.any([callerSignal, budget.signal]) : budget.signal;
    }
    return providerRequestSignal(providerRequestTimeoutMs, callerSignal, "azure", operation);
  }

  constructor(
    env: Env,
    options: {
      location?: string;
      vnet?: string;
      nsg?: string;
      subscription?: string;
      resourceGroup?: string;
      deferredCleanup?: (request: AzureDeferredCleanupRequest) => Promise<void>;
      ownedDeleteClaimStorage?: AzureOwnedDeleteClaimStorage;
    } = {},
  ) {
    this.env = env;
    if (!env.AZURE_TENANT_ID) throw new Error("AZURE_TENANT_ID secret is required");
    if (!env.AZURE_CLIENT_ID) throw new Error("AZURE_CLIENT_ID secret is required");
    if (!env.AZURE_CLIENT_SECRET) throw new Error("AZURE_CLIENT_SECRET secret is required");
    const subscription = options.subscription?.trim() || env.AZURE_SUBSCRIPTION_ID?.trim();
    if (!subscription) throw new Error("AZURE_SUBSCRIPTION_ID secret is required");
    this.tenant = env.AZURE_TENANT_ID;
    this.clientID = env.AZURE_CLIENT_ID;
    this.secret = env.AZURE_CLIENT_SECRET;
    this.subscription = subscription;
    this.resourceGroup =
      options.resourceGroup?.trim() || env.CRABBOX_AZURE_RESOURCE_GROUP?.trim() || "crabbox-leases";
    this.vnet = options.vnet || env.CRABBOX_AZURE_VNET?.trim() || "crabbox-vnet";
    this.subnet = env.CRABBOX_AZURE_SUBNET?.trim() || "crabbox-subnet";
    this.nsg = options.nsg || env.CRABBOX_AZURE_NSG?.trim() || "crabbox-nsg";
    this.image = env.CRABBOX_AZURE_IMAGE?.trim() || DEFAULT_AZURE_LINUX_IMAGE;
    this.sshCIDRs = validatedCIDRs(
      (env.CRABBOX_AZURE_SSH_CIDRS ?? "").split(","),
      "CRABBOX_AZURE_SSH_CIDRS",
    );
    if (this.sshCIDRs.length === 0) this.sshCIDRs.push("0.0.0.0/0");
    this.defaultLocation = options.location || env.CRABBOX_AZURE_LOCATION?.trim() || "eastus";
    this.deferredCleanup = options.deferredCleanup;
    this.ownedDeleteClaimStorage = options.ownedDeleteClaimStorage;
  }

  async listCrabboxServers(): Promise<ProviderMachine[]> {
    const response = await this.arm<{ value: AzureVM[] }>(
      "GET",
      `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/virtualMachines`,
      API_VERSIONS.compute,
    ).catch((error) => {
      if (isNotFound(error)) return { value: [] as AzureVM[] };
      throw error;
    });
    const tagged = (response.value ?? []).filter((vm) => vm.tags?.["crabbox"] === "true");
    const ips = await Promise.all(
      tagged.map((vm) =>
        vm.name ? this.publicIP(`${vm.name}-pip`).catch(() => "") : Promise.resolve(""),
      ),
    );
    return tagged.map((vm, index) => toMachine(vm, ips[index] ?? ""));
  }

  async listReconciliationResources(): Promise<ProviderMachine[]> {
    return azureReconciliationMachines(await this.listLeaseResourceInventory(), (cloudID) => ({
      vmID: this.resourceID(vmPath(this.resourceGroup, cloudID)),
      nicID: this.resourceID(
        networkPath(this.resourceGroup, "networkInterfaces", `${cloudID}-nic`),
      ),
      pipID: this.resourceID(
        networkPath(this.resourceGroup, "publicIPAddresses", `${cloudID}-pip`),
      ),
    }));
  }

  private async listLeaseResourceInventory(): Promise<AzureLeaseResourceInventory> {
    const [vms, nics, pips, disks] = await Promise.all([
      this.listResources<AzureVM>(
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/virtualMachines`,
        API_VERSIONS.compute,
      ),
      this.listResources<AzureNIC>(
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Network/networkInterfaces`,
        API_VERSIONS.network,
      ),
      this.listResources<AzurePublicIP>(
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Network/publicIPAddresses`,
        API_VERSIONS.network,
      ),
      this.listResources<AzureDisk>(
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks`,
        API_VERSIONS.disks,
      ),
    ]);
    return { vms, nics, pips, disks };
  }

  async getServer(name: string): Promise<ProviderMachine> {
    return toMachine(
      await this.arm<AzureVM>("GET", vmPath(this.resourceGroup, name), API_VERSIONS.compute),
      "",
    );
  }

  async findServer(name: string): Promise<ProviderMachine | undefined> {
    try {
      return await this.getServer(name);
    } catch (error) {
      if (azureVMNotFound(error, name)) return undefined;
      throw error;
    }
  }

  async recoverServerForLease(
    lease: Pick<
      LeaseRecord,
      | "id"
      | "slug"
      | "provider"
      | "owner"
      | "providerOwner"
      | "workspaceID"
      | "serverType"
      | "region"
    >,
  ): Promise<ProviderMachine | undefined> {
    const { vms, nics, pips, disks } = await this.listLeaseResourceInventory();
    const resources = azureLeaseResources({ vms, nics, pips, disks });
    const ownedCloudIDs = new Set<string>();
    for (const candidate of resources) {
      const labels = azureLabelsFromTags(candidate.resource.tags ?? {});
      if (labels["lease"] !== lease.id) continue;
      if (!providerLabelsOwnedByLease(labels, lease, "azure")) {
        throw new Error(
          `refusing to recover Azure lease ${lease.id}: ${candidate.kind} ownership does not match`,
        );
      }
      ownedCloudIDs.add(azureRecoveryCloudID(candidate.kind, candidate.resource.name, lease.id));
    }
    if (ownedCloudIDs.size === 0) return undefined;
    if (ownedCloudIDs.size > 1) {
      throw new Error(
        `ambiguous Azure recovery for ${lease.id}: ${ownedCloudIDs.size} resource sets`,
      );
    }

    const cloudID = [...ownedCloudIDs][0]!;
    const vm = vms.find((resource) => resource.name === cloudID);
    const nic = nics.find((resource) => resource.name === `${cloudID}-nic`);
    const pip = pips.find((resource) => resource.name === `${cloudID}-pip`);
    const disk = disks.find((resource) => resource.name === `${cloudID}-osdisk`);
    const exactResources = [
      {
        kind: "VM",
        resource: vm,
        path: vmPath(this.resourceGroup, cloudID),
      },
      {
        kind: "NIC",
        resource: nic,
        path: networkPath(this.resourceGroup, "networkInterfaces", `${cloudID}-nic`),
      },
      {
        kind: "public IP",
        resource: pip,
        path: networkPath(this.resourceGroup, "publicIPAddresses", `${cloudID}-pip`),
      },
    ];
    for (const candidate of exactResources) {
      if (candidate.resource) {
        this.requireOwnedResource(candidate.kind, candidate.resource, candidate.path, lease);
      }
    }

    const diskPath = `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${cloudID}-osdisk`;
    if (disk) {
      this.requireResourceIdentity("disk", disk, diskPath, lease.id);
      const diskLabels = azureLabelsFromTags(disk.tags ?? {});
      if (!providerLabelsOwnedByLease(diskLabels, lease, "azure")) {
        if (azureHasOwnershipClaims(diskLabels) || !vm) {
          throw new Error(
            `refusing to recover Azure lease ${lease.id}: disk ownership does not match`,
          );
        }
      }
    }

    const expectedNICID = this.resourceID(
      networkPath(this.resourceGroup, "networkInterfaces", `${cloudID}-nic`),
    );
    const expectedPIPID = this.resourceID(
      networkPath(this.resourceGroup, "publicIPAddresses", `${cloudID}-pip`),
    );
    const expectedVMID = this.resourceID(vmPath(this.resourceGroup, cloudID));
    if (
      vm &&
      !vm.properties?.networkProfile?.networkInterfaces?.some((item) =>
        azureResourceIDEqual(item.id, expectedNICID),
      )
    ) {
      throw new Error(`refusing to recover Azure lease ${lease.id}: VM ownership is incomplete`);
    }
    if (
      nic &&
      pip &&
      !nic.properties?.ipConfigurations?.some((config) =>
        azureResourceIDEqual(config.properties?.publicIPAddress?.id, expectedPIPID),
      )
    ) {
      throw new Error(`refusing to recover Azure lease ${lease.id}: NIC ownership is incomplete`);
    }
    if (disk && !azureDiskAttachmentsMatchVM(disk, expectedVMID, Boolean(vm))) {
      throw new Error(`refusing to recover Azure lease ${lease.id}: disk ownership is incomplete`);
    }

    if (vm) {
      return toMachine(vm, pip?.properties?.ipAddress ?? "");
    }
    const labeled = [nic, pip, disk].find((resource) =>
      providerLabelsOwnedByLease(azureLabelsFromTags(resource?.tags ?? {}), lease, "azure"),
    );
    const labels = azureLabelsFromTags(labeled?.tags ?? {});
    const locations = new Set(
      [nic?.location, pip?.location, disk?.location].filter((value): value is string =>
        Boolean(value?.trim()),
      ),
    );
    if (locations.size > 1) {
      throw new Error(`refusing to recover Azure lease ${lease.id}: resource locations differ`);
    }
    return {
      provider: "azure",
      id: 0,
      cloudID,
      name: cloudID,
      status: "provisioning",
      serverType: labels["server_type"] || lease.serverType,
      host: pip?.properties?.ipAddress ?? "",
      ...(locations.size === 1
        ? { region: [...locations][0] }
        : lease.region
          ? { region: lease.region }
          : {}),
      labels,
    };
  }

  async createServerWithFallback(
    config: LeaseConfig,
    leaseID: string,
    slug: string,
    owner: string,
    reserveCandidate?: ReserveCandidate,
  ): Promise<{
    server: ProviderMachine;
    serverType: string;
    market: string;
    attempts?: ProvisioningAttempt[];
  }> {
    const locations = azureRegionCandidates(config, this.env, this.defaultLocation);
    const multiRegion = locations.length > 1;
    const deadline = Date.now() + AZURE_CREATE_BUDGET_MS;
    const history = new ProvisioningAttemptHistory();
    let allRejected = true;
    for (const location of locations) {
      const client = this.clientForLocation(location, multiRegion, deadline);
      try {
        // oxlint-disable-next-line eslint/no-await-in-loop -- region fallback must preserve operator preference order.
        const result = await client.createServerWithFallbackInLocation(
          config,
          location,
          leaseID,
          slug,
          owner,
          multiRegion,
          reserveCandidate,
        );
        const server = {
          ...result.server,
          region: location,
          labels: { ...result.server.labels, region: location },
        };
        return { ...result, server, ...history.result(result.attempts) };
      } catch (error) {
        if (providerProvisioningCleanupClaim(error)) throw error;
        allRejected &&= error instanceof AzureProvisioningRejectedError;
        const message = error instanceof Error ? error.message : String(error);
        history.recordFailure(
          error,
          {
            region: location,
            serverType: config.serverType,
            market: config.capacityMarket,
            category: azureProvisioningErrorCategory(message) || "region",
            message: conciseAzureProvisioningMessage(message),
          },
          `${location}: ${message}`,
        );
        if (!isRetryableProvisioningError(message)) break;
      }
    }
    const failure = history.error();
    throw allRejected ? new AzureProvisioningRejectedError(failure) : failure;
  }

  private clientForLocation(
    location: string,
    multiRegion: boolean,
    deadline?: number,
  ): AzureClient {
    if (location === this.defaultLocation && !multiRegion && deadline === undefined) return this;
    const options: {
      location: string;
      vnet: string;
      nsg: string;
      subscription: string;
      resourceGroup: string;
      deferredCleanup?: (request: AzureDeferredCleanupRequest) => Promise<void>;
      ownedDeleteClaimStorage?: AzureOwnedDeleteClaimStorage;
    } = {
      location,
      subscription: this.subscription,
      resourceGroup: this.resourceGroup,
      vnet: multiRegion ? azureRegionalName(this.vnet, location) : this.vnet,
      nsg: multiRegion ? azureRegionalName(this.nsg, location) : this.nsg,
    };
    if (this.deferredCleanup) {
      options.deferredCleanup = this.deferredCleanup;
    }
    if (this.ownedDeleteClaimStorage) {
      options.ownedDeleteClaimStorage = this.ownedDeleteClaimStorage;
    }
    const client = new AzureClient(this.env, options);
    client.tokenCache = this.tokenCache;
    client.createDeadline = deadline;
    client.fetcher = (input, init) => {
      const signal = client.requestSignal(
        "request",
        init?.signal ?? (input instanceof Request ? input.signal : undefined),
      );
      signal.throwIfAborted();
      return this.fetcher(input, { ...init, signal });
    };
    client.skuAvailability = this.skuAvailability;
    return client;
  }

  private async createServerWithFallbackInLocation(
    config: LeaseConfig,
    location: string,
    leaseID: string,
    slug: string,
    owner: string,
    multiRegion: boolean,
    reserveCandidate?: ReserveCandidate,
  ): Promise<{
    server: ProviderMachine;
    serverType: string;
    market: string;
    attempts?: ProvisioningAttempt[];
  }> {
    if (!config.azureSnapshot) normalizeAzureOSDiskMode(config.azureOSDisk);
    const availability = await measureCreationStep("azure.sku_availability", () =>
      this.skuAvailability.get(this.subscription, location, () => this.token(), this.fetcher),
    );
    const rank = (size: string) => {
      const available = availability.get(size.toLowerCase());
      return available === true ? 0 : available === undefined ? 1 : 2;
    };
    const candidates = azureProvisioningCandidatesForConfig(config).toSorted(
      (a, b) => rank(a) - rank(b),
    );
    const markets = [config.capacityMarket];
    if (config.capacityMarket === "spot" && config.capacityFallback.startsWith("on-demand"))
      markets.push("on-demand");
    const history = new ProvisioningAttemptHistory();
    let allRejected = true;
    let infra: AzureSharedInfraNames | undefined;
    for (const market of markets) {
      for (let index = 0; index < candidates.length; index += 1) {
        const vmSize = candidates[index] ?? config.serverType;
        if (this.createDeadline !== undefined && Date.now() >= this.createDeadline) {
          // Preserve previous ambiguous failures; elapsed time is never rejection evidence.
          const failure = history.error("Azure provisioning deadline exceeded after 25m; ");
          throw allRejected ? new AzureProvisioningRejectedError(failure) : failure;
        }
        const nextConfig = { ...config, capacityMarket: market, serverType: vmSize };
        const cacheKey = `azure-capacity:${encodeURIComponent(this.providerScope().toLowerCase())}:${location.toLowerCase()}:${vmSize.toLowerCase()}:${market}`;
        // Capacity hints never establish allocation or cleanup facts for this request.
        // oxlint-disable-next-line eslint/no-await-in-loop -- persisted hints are read before each ordered attempt.
        const cachedUntil = await this.ownedDeleteClaimStorage
          ?.get<number>(cacheKey)
          .catch(() => undefined);
        if (typeof cachedUntil === "number" && cachedUntil > Date.now()) {
          history.record(
            {
              region: location,
              serverType: vmSize,
              market,
              category: "capacity-cache",
              message: "SkuNotAvailable: skipping recently rejected capacity",
            },
            `${vmSize}: cached SkuNotAvailable`,
          );
          continue;
        }
        if (!nextConfig.azureSnapshot) {
          // oxlint-disable-next-line eslint/no-await-in-loop -- validate before allocating network resources.
          await this.validateOSDiskMode(nextConfig, location);
        }
        const startedAt = Date.now();
        try {
          if (availability.get(vmSize.toLowerCase()) === false)
            throw new Error(`NotAvailableForSubscription: ${vmSize} is restricted in ${location}`);
          const candidate = { ...nextConfig, azureLocation: location };
          // oxlint-disable-next-line eslint/no-await-in-loop -- reserve only the next eligible size.
          if (reserveCandidate && !(await reserveCandidate(candidate, history))) continue;
          if (!infra) {
            // oxlint-disable-next-line eslint/no-await-in-loop -- shared infra is created once after validation.
            infra = await this.ensureSharedInfra(location, config);
          }
          // oxlint-disable-next-line eslint/no-await-in-loop -- no next attempt before this attempt settles.
          const server = await this.createVM(
            nextConfig,
            location,
            leaseID,
            slug,
            owner,
            infra,
            azureAttemptNameSeed(leaseID, location, market, index),
          );
          recordCreationStep("azure.attempt", Date.now() - startedAt);
          return { server, serverType: vmSize, market, ...history.result() };
        } catch (error) {
          const durationMs = Date.now() - startedAt;
          recordCreationStep("azure.attempt", durationMs, true);
          if (providerProvisioningCleanupClaim(error)) throw error;
          allRejected &&= error instanceof AzureProvisioningRejectedError;
          const message = error instanceof Error ? error.message : String(error);
          const category = azureProvisioningErrorCategory(message) || "fatal";
          history.record(
            {
              region: location,
              serverType: vmSize,
              market,
              category,
              message: conciseAzureProvisioningMessage(message),
              durationMs,
            },
            `${market} ${vmSize}: ${message}`,
          );
          if (category === "capacity" && error instanceof AzureProvisioningRejectedError) {
            // Only definite rejection plus verified cleanup can populate this hint.
            // oxlint-disable-next-line eslint/no-await-in-loop -- publish the hint before moving to another candidate.
            await this.ownedDeleteClaimStorage
              ?.put(cacheKey, Date.now() + 5 * 60_000)
              .catch(() => undefined);
          }
          if (!isRetryableProvisioningError(message) || (multiRegion && category === "capacity"))
            break;
        }
      }
    }
    const failure = history.error();
    throw allRejected ? new AzureProvisioningRejectedError(failure) : failure;
  }

  async deleteServer(name: string): Promise<void> {
    for (let attempt = 0; ; attempt += 1) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- delete retries must wait for Azure dependency locks.
      const result = await this.deleteServerOnce(name);
      if (result.errors.length === 0) return;
      if (!result.retry || attempt >= DELETE_RETRY_ATTEMPTS - 1) {
        throw new Error(result.errors.join("; "));
      }
      console.warn(
        `azure delete retry name=${name} attempt=${attempt + 1}/${DELETE_RETRY_ATTEMPTS}: ${result.errors.join("; ")}`,
      );
      // oxlint-disable-next-line eslint/no-await-in-loop -- the next delete attempt depends on this delay.
      await sleep(DELETE_RETRY_DELAY_MS);
    }
  }

  async inspectOwnedCleanup(lease: OwnedDeleteLease): Promise<AzureCleanupInspection> {
    if (lease.providerScope !== this.providerScope()) {
      throw new Error("Azure cleanup inspection requires the original provider scope");
    }
    if (!this.ownedDeleteClaimStorage) {
      throw new Error("Azure cleanup inspection requires cleanup claim storage");
    }
    if (!/^[a-z0-9][a-z0-9._-]{0,63}$/i.test(lease.cloudID)) {
      throw new Error("Azure cleanup inspection requires a canonical resource name");
    }
    const claimKey = azureOwnedDeleteClaimKey(this.providerScope(), lease.cloudID, lease.id);
    const claim = await this.ownedDeleteClaimStorage.get<AzureOwnedDeleteClaim>(claimKey);
    if (claim) this.requireOwnedDeleteClaim(lease, claim);
    const claimSnapshot = JSON.stringify(claim);
    const claimFingerprint =
      claimSnapshot === undefined ? undefined : await sha256Hex(claimSnapshot);
    const recoveryAudit = await this.cleanupRecoveryAudit(lease);
    const identityEntries = azureCleanupIdentityView;
    const name = lease.cloudID;
    const [vm, nic, pip, disk] = await Promise.all([
      this.ownedResource<AzureVM>(
        vmPath(this.resourceGroup, name),
        API_VERSIONS.compute,
        "virtualMachines",
        name,
      ),
      this.ownedResource<AzureNIC>(
        networkPath(this.resourceGroup, "networkInterfaces", `${name}-nic`),
        API_VERSIONS.network,
        "networkInterfaces",
        `${name}-nic`,
      ),
      this.ownedResource<AzurePublicIP>(
        networkPath(this.resourceGroup, "publicIPAddresses", `${name}-pip`),
        API_VERSIONS.network,
        "publicIPAddresses",
        `${name}-pip`,
      ),
      this.ownedResource<AzureDisk>(
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${name}-osdisk`,
        API_VERSIONS.disks,
        "disks",
        `${name}-osdisk`,
      ),
    ]);
    const resources: AzureLeaseResource[] = [
      ...(vm ? [{ kind: "virtualMachines" as const, resource: vm }] : []),
      ...(nic ? [{ kind: "networkInterfaces" as const, resource: nic }] : []),
      ...(pip ? [{ kind: "publicIPAddresses" as const, resource: pip }] : []),
      ...(disk ? [{ kind: "disks" as const, resource: disk }] : []),
    ];
    const currentIdentity = azureStableResourceIdentity(resources);
    const latestClaim = await this.ownedDeleteClaimStorage.get<AzureOwnedDeleteClaim>(claimKey);
    const claimUnchanged = claimSnapshot === JSON.stringify(latestClaim);
    // Observations never create/advance a claim or substitute for deletion authority.
    return {
      providerScope: this.providerScope(),
      observedAt: new Date().toISOString(),
      claimUnchanged,
      ...(claimFingerprint ? { claimFingerprint } : {}),
      ...(recoveryAudit ? { recoveryAudit } : {}),
      ...(claim
        ? {
            claim: {
              version: claim.version,
              ...(claim.preparing ? { preparing: claim.preparing } : {}),
              ...(claim.completed ? { completed: claim.completed } : {}),
              ...(claim.stableResourceIdentity !== undefined
                ? { stableResourceIdentity: identityEntries(claim.stableResourceIdentity) }
                : {}),
              ...(claim.deletedStableResourceIdentity !== undefined
                ? {
                    deletedStableResourceIdentity: identityEntries(
                      claim.deletedStableResourceIdentity,
                    ),
                  }
                : {}),
              ...(claim.partialStableResourceIdentity !== undefined
                ? {
                    partialStableResourceIdentity: identityEntries(
                      claim.partialStableResourceIdentity,
                    ),
                  }
                : {}),
              ...(claim.pendingDeletion
                ? {
                    pendingDeletion: {
                      kind: claim.pendingDeletion.kind,
                      deadline: claim.pendingDeletion.deadline,
                    },
                  }
                : {}),
            },
          }
        : {}),
      resources: azureReconciliationIdentityEntries(resources, false).map((entry, index) => {
        const labels = azureLabelsFromTags(resources[index]!.resource.tags ?? {});
        return {
          ...entry,
          ownership: providerLabelsOwnedByLease(labels, lease, "azure")
            ? "matched"
            : azureHasOwnershipClaims(labels)
              ? "mismatched"
              : "unclaimed",
        };
      }),
      identityMatches:
        claimUnchanged && claim?.stableResourceIdentity !== undefined
          ? azureStableResourceIdentityMatches(
              claim.stableResourceIdentity,
              currentIdentity,
              azureEffectiveCleanupProgress(claim),
            )
          : null,
    };
  }

  private async cleanupRecoveryAudit(
    lease: OwnedDeleteLease,
  ): Promise<AzureCleanupRecoveryAudit | undefined> {
    const audit = await this.ownedDeleteClaimStorage?.get<AzureCleanupRecoveryAudit>(
      azureCleanupRecoveryAuditKey(this.providerScope(), lease.cloudID, lease.id),
    );
    if (!audit) return undefined;
    if (!azureRecoveryAuditBoundToLease(audit, lease, this.providerScope())) {
      throw new ProviderResourceUnresolvedError("Azure cleanup recovery audit binding changed");
    }
    return azureCleanupRecoveryAuditView(audit);
  }

  async recoverMissingPublicIP(
    lease: OwnedDeleteLease,
    expectedClaimFingerprint: string,
    actor: string,
    commitGuard?: <T>(commit: () => Promise<T>) => Promise<T>,
  ): Promise<AzureCleanupRecoveryAudit> {
    const storage = this.ownedDeleteClaimStorage;
    if (
      !storage?.transaction ||
      lease.providerScope !== this.providerScope() ||
      !/^[a-f0-9]{64}$/.test(expectedClaimFingerprint) ||
      !actor.trim() ||
      actor.length > 256
    ) {
      throw new ProviderResourceUnresolvedError(
        "Azure cleanup recovery requires an exact claim fingerprint, actor, scope, and transactional storage",
      );
    }
    const claimKey = azureOwnedDeleteClaimKey(this.providerScope(), lease.cloudID, lease.id);
    const auditKey = azureCleanupRecoveryAuditKey(this.providerScope(), lease.cloudID, lease.id);
    const existing = await this.cleanupRecoveryAudit(lease);
    if (existing) {
      const current = await storage.get<AzureOwnedDeleteClaim>(claimKey);
      if (current) this.requireOwnedDeleteClaim(lease, current);
      if (
        existing.claimFingerprint === expectedClaimFingerprint &&
        (!current ||
          (current.version === 3 && JSON.stringify(current.recovery) === JSON.stringify(existing)))
      )
        return existing;
      throw new ProviderResourceUnresolvedError(
        "Azure cleanup recovery was already recorded for another claim",
      );
    }
    const inspection = await this.inspectOwnedCleanup(lease);
    const claim = await storage.get<AzureOwnedDeleteClaim>(claimKey);
    if (
      !claim ||
      !inspection.claimUnchanged ||
      inspection.claimFingerprint !== expectedClaimFingerprint ||
      (await sha256Hex(JSON.stringify(claim))) !== expectedClaimFingerprint
    ) {
      throw new ProviderResourceUnresolvedError(
        "Azure cleanup recovery claim changed; inspect again",
      );
    }
    this.requireOwnedDeleteClaim(lease, claim);
    if (
      claim.version !== 2 ||
      claim.preparing ||
      claim.completed ||
      claim.pendingDeletion ||
      claim.resourceIdentity ||
      claim.partialStableResourceIdentity ||
      !claim.stableResourceIdentity ||
      !claim.deletedStableResourceIdentity
    ) {
      throw new ProviderResourceUnresolvedError(
        "Azure cleanup recovery requires a complete version-2 ordinary cleanup baseline",
      );
    }
    const stable = azureCleanupIdentityView(claim.stableResourceIdentity);
    const deleted = azureCleanupIdentityView(claim.deletedStableResourceIdentity);
    const expectedIDs = [
      vmPath(this.resourceGroup, lease.cloudID),
      networkPath(this.resourceGroup, "networkInterfaces", `${lease.cloudID}-nic`),
      networkPath(this.resourceGroup, "publicIPAddresses", `${lease.cloudID}-pip`),
      `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${lease.cloudID}-osdisk`,
    ].map((path) => this.resourceID(path).toLowerCase());
    if (
      stable.length !== 4 ||
      stable.some(
        (entry, index) =>
          entry.kind !== Object.values(azureOwnedDeleteResourceKind)[index] ||
          entry.id !== expectedIDs[index] ||
          !entry.immutableID.trim() ||
          entry.location !== this.defaultLocation.trim().toLowerCase(),
      ) ||
      deleted.length !== 2 ||
      deleted[0]?.kind !== "virtualMachines" ||
      deleted[1]?.kind !== "networkInterfaces" ||
      inspection.resources.length !== 1 ||
      inspection.resources[0]?.kind !== "disks" ||
      inspection.resources[0].ownership !== "matched"
    ) {
      throw new ProviderResourceUnresolvedError(
        "Azure cleanup recovery requires recorded VM/NIC deletion and only the original owned disk remaining",
      );
    }
    const { ownership: _ownership, ...disk } = inspection.resources[0];
    const acknowledged = stable[2]!;
    if (
      !azureRecoveryDiskDetached(disk) ||
      !azureStableResourceIdentityMatches(
        claim.stableResourceIdentity,
        JSON.stringify([disk]),
        JSON.stringify([...deleted, acknowledged]),
      )
    ) {
      throw new ProviderResourceUnresolvedError(
        "Azure cleanup recovery disk identity, location, or attachment changed",
      );
    }
    const audit: AzureCleanupRecoveryAudit = {
      version: 1,
      basis: "operator-confirmed-public-ip-absence",
      leaseID: lease.id,
      slug: lease.slug ?? "",
      owner: lease.owner,
      cloudID: lease.cloudID,
      providerScope: this.providerScope(),
      actor,
      confirmedAt: new Date().toISOString(),
      claimFingerprint: expectedClaimFingerprint,
      originalStableResourceIdentity: stable,
      previousDeletedStableResourceIdentity: deleted,
      acknowledgedMissingResourceIdentity: acknowledged,
      remainingDiskIdentity: disk,
    };
    // Version 3 makes older workers fail closed; it does not invent a PIP DELETE receipt.
    const recovered: AzureOwnedDeleteClaim = { ...claim, version: 3, recovery: audit };
    this.requireOwnedDeleteClaim(lease, recovered);
    const transact = storage.transaction.bind(storage);
    const commit = () =>
      transact(async (transaction) => {
        const latest = await transaction.get<AzureOwnedDeleteClaim>(claimKey);
        const prior = await transaction.get<AzureCleanupRecoveryAudit>(auditKey);
        if (prior && latest) this.requireOwnedDeleteClaim(lease, latest);
        if (
          prior &&
          azureRecoveryAuditBoundToLease(prior, lease, this.providerScope()) &&
          prior.claimFingerprint === expectedClaimFingerprint &&
          (!latest ||
            (latest.version === 3 && JSON.stringify(latest.recovery) === JSON.stringify(prior)))
        )
          return azureCleanupRecoveryAuditView(prior);
        if (
          prior ||
          !latest ||
          (await sha256Hex(JSON.stringify(latest))) !== expectedClaimFingerprint
        ) {
          throw new ProviderResourceUnresolvedError(
            "Azure cleanup recovery claim changed before commit",
          );
        }
        await transaction.put(auditKey, audit);
        await transaction.put(claimKey, recovered);
        return audit;
      });
    return commitGuard ? await commitGuard(commit) : await commit();
  }

  async deleteOwnedServer(
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner" | "providerScope">,
    context?: AzureOwnedDeleteReleaseContext,
  ): Promise<void> {
    await this.deleteOwnedServerOperation(lease, context);
  }

  // Same claims and ownership policy as ordinary release; one bounded mutation/poll per tick.
  async advanceOwnedServerDeletion(
    lease: OwnedDeleteLease,
    transport: AzureOwnedDeleteTransport,
    context: AzureOwnedDeleteReleaseContext,
  ): Promise<boolean> {
    if (!this.ownedDeleteClaimStorage?.transaction) throw new Error("cleanup storage unavailable");
    return this.deleteOwnedServerOperation(lease, context, transport);
  }

  private async deleteOwnedServerOperation(
    lease: OwnedDeleteLease,
    context?: AzureOwnedDeleteReleaseContext,
    transport?: AzureOwnedDeleteTransport,
  ): Promise<boolean> {
    const request: AzureResourceRequest = transport
      ? async <T>(method: string, path: string, api: string, body?: unknown): Promise<T> => {
          const reply = await transport.request(method, path, api, body);
          if (reply.status < 200 || reply.status >= 300)
            throw new AzureHTTPError(method, path, reply.status, JSON.stringify(reply.resource));
          return reply.resource as T;
        }
      : this.arm.bind(this);
    if (this.ownedDeleteClaimStorage && !this.ownedDeleteClaimStorage.transaction) {
      throw new Error(
        `refusing to delete Azure lease ${lease.id}: transactional cleanup claim storage is required`,
      );
    }
    if (lease.providerScope !== this.providerScope()) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure lease ${lease.id}: stored provider scope does not match the cleanup client`,
      );
    }
    const claimKey = azureOwnedDeleteClaimKey(this.providerScope(), lease.cloudID, lease.id);
    const observedStableResourceIdentity = context
      ? azureStableResourceIdentityFromObserved(context.resourceIdentity)
      : undefined;
    let claim = await this.ownedDeleteClaimStorage?.get<AzureOwnedDeleteClaim>(claimKey);
    if (!claim) {
      claim = await this.persistOwnedDeleteClaimCreation(
        claimKey,
        lease,
        this.ownedDeleteClaimPreparation(lease),
      );
    }
    if (claim.preparing) {
      const inspection = await this.ownedDeleteResources(lease, {
        request,
        prepareClaim: true,
        ...(context?.resourceIdentity
          ? { expectedResourceIdentity: context.resourceIdentity }
          : {}),
        ...(observedStableResourceIdentity
          ? { expectedStableResourceIdentity: observedStableResourceIdentity }
          : {}),
      });
      const preparedClaim = this.ownedDeleteClaim(
        lease,
        inspection.diskResource,
        transport && inspection.stableResourceIdentity !== "[]"
          ? inspection.resourceIdentity
          : context?.resourceIdentity,
        observedStableResourceIdentity ?? inspection.stableResourceIdentity,
      );
      claim = await this.persistOwnedDeleteClaimTransition(claimKey, lease, claim, preparedClaim);
    }
    this.requireOwnedDeleteClaim(lease, claim);
    if (claim.version === 3) {
      if (context || transport)
        throw new Error("Audited Azure cleanup must resume through ordinary release");
      const audit = await this.cleanupRecoveryAudit(lease);
      if (!audit || JSON.stringify(audit) !== JSON.stringify(claim.recovery)) {
        throw new Error("Audited Azure cleanup requires its retained recovery record");
      }
    }
    if (claim.pendingDeletion) {
      if (!transport) throw new Error("Azure deletion continuation owns this cleanup claim");
      const pending = claim.pendingDeletion;
      if (Date.now() >= pending.deadline) throw new Error("Azure deletion outcome unresolved");
      const reply = await transport.request(
        "GET",
        pending.operationURL,
        API_VERSIONS.compute,
        undefined,
        true,
      );
      if (reply.status !== 200) throw new Error("Azure deletion operation unavailable");
      const operation = reply.resource as { status?: string };
      const status = operation.status?.toLowerCase();
      if (status === "succeeded") {
        const next = {
          ...claim,
          deletedStableResourceIdentity: azureStableResourceIdentityWithDeletedMember(
            claim.deletedStableResourceIdentity,
            pending.stableResourceIdentity,
            pending.kind,
          ),
        };
        delete next.pendingDeletion;
        await this.persistOwnedDeleteClaimTransition(claimKey, lease, claim, next);
        return false;
      }
      if (status === "failed" || status === "canceled") {
        const next = { ...claim };
        delete next.pendingDeletion;
        await this.persistOwnedDeleteClaimTransition(claimKey, lease, claim, next);
        throw new Error("Azure deletion operation failed; fresh ownership verification required");
      }
      return false;
    }
    if (
      !context &&
      !transport &&
      claim.version === 2 &&
      claim.stableResourceIdentity !== undefined &&
      !azureStableResourceIdentityEntries(claim.stableResourceIdentity).some(
        (entry) => entry.kind === "virtualMachines" || entry.kind === "disks",
      ) &&
      !claim.resourceIdentity &&
      !claim.partialStableResourceIdentity &&
      !claim.deletedStableResourceIdentity &&
      !claim.completed
    ) {
      // An interrupted create can finish its companions after cleanup first observes it.
      // Extend only an untouched claim; replacements and frozen candidates stay strict.
      const inspection = await this.ownedDeleteResources(lease, {
        request,
        claim,
        prepareClaim: true,
        expectedStableResourceIdentity: claim.stableResourceIdentity,
        allowResourceSetExpansion: true,
      });
      if (
        azureStableResourceIdentityCanExpand(
          claim.stableResourceIdentity,
          inspection.stableResourceIdentity,
        )
      ) {
        claim = await this.persistOwnedDeleteClaimTransition(
          claimKey,
          lease,
          claim,
          this.ownedDeleteClaim(
            lease,
            inspection.diskResource,
            undefined,
            inspection.stableResourceIdentity,
          ),
        );
      }
    }
    const canonicalVMID = this.resourceID(vmPath(this.resourceGroup, lease.cloudID));
    const canonicalNICID = this.resourceID(
      networkPath(this.resourceGroup, "networkInterfaces", `${lease.cloudID}-nic`),
    );
    if (!claim.stableResourceIdentity && (!claim.canonicalVMID || !claim.canonicalNICID)) {
      const previousClaim = claim;
      const canonicalClaim = {
        ...claim,
        canonicalVMID: claim.canonicalVMID ?? canonicalVMID,
        canonicalNICID: claim.canonicalNICID ?? canonicalNICID,
      };
      claim = await this.persistOwnedDeleteClaimTransition(
        claimKey,
        lease,
        previousClaim,
        canonicalClaim,
      );
    }
    if (
      observedStableResourceIdentity &&
      claim.stableResourceIdentity &&
      !azureStableResourceIdentityExactlyMatches(
        claim.stableResourceIdentity,
        observedStableResourceIdentity,
      )
    ) {
      if (transport) throw new Error("Azure deletion claim does not match the frozen candidate");
      const previousPartialStableResourceIdentity =
        claim.partialStableResourceIdentity ?? claim.stableResourceIdentity;
      const currentInspection = await this.ownedDeleteResources(lease, {
        request,
        claim,
        prepareClaim: true,
        ...(claim.resourceIdentity ? { expectedResourceIdentity: claim.resourceIdentity } : {}),
      });
      const verifiedPartial = Boolean(
        previousPartialStableResourceIdentity &&
        azureStableResourceIdentityMatches(
          previousPartialStableResourceIdentity,
          currentInspection.stableResourceIdentity,
          claim.deletedStableResourceIdentity,
        ),
      );
      const inspection = await this.ownedDeleteResources(lease, {
        request,
        claim,
        prepareClaim: true,
        ...(context?.resourceIdentity
          ? { expectedResourceIdentity: context.resourceIdentity }
          : {}),
        expectedStableResourceIdentity: observedStableResourceIdentity,
      });
      const replacementClaim = this.ownedDeleteClaim(
        lease,
        inspection.diskResource,
        context?.resourceIdentity,
        observedStableResourceIdentity,
      );
      const previousClaim = claim;
      const nextClaim = {
        ...replacementClaim,
        ...(claim.canonicalVMID ? { canonicalVMID: claim.canonicalVMID } : {}),
        ...(claim.canonicalNICID ? { canonicalNICID: claim.canonicalNICID } : {}),
        ...(verifiedPartial
          ? { partialStableResourceIdentity: previousPartialStableResourceIdentity }
          : {}),
        ...(claim.deletedStableResourceIdentity
          ? { deletedStableResourceIdentity: claim.deletedStableResourceIdentity }
          : {}),
      };
      claim = await this.persistOwnedDeleteClaimTransition(
        claimKey,
        lease,
        previousClaim,
        nextClaim,
      );
    }
    let expectedStableResourceIdentity =
      claim.stableResourceIdentity ?? observedStableResourceIdentity;
    const expectedResourceIdentity = transport
      ? claim.resourceIdentity
      : context?.resourceIdentity || claim.resourceIdentity;

    const order: (keyof AzureOwnedDeleteResources)[] = ["vm", "nic", "pip", "disk"];
    for (const kind of order) {
      for (let attempt = 0; ; attempt += 1) {
        // Re-read every surviving resource before each destructive operation so
        // a same-name replacement cannot inherit authorization from an older read.
        // oxlint-disable-next-line eslint/no-await-in-loop -- every delete requires fresh ownership proof.
        const resources = await this.ownedDeleteResources(lease, {
          request,
          claim,
          ...(expectedResourceIdentity ? { expectedResourceIdentity } : {}),
          ...(expectedStableResourceIdentity ? { expectedStableResourceIdentity } : {}),
        });
        if (!resources.vm && !resources.nic && !resources.pip && !resources.disk) {
          return this.completeOwnedDeletion(claimKey, lease, claim, Boolean(transport));
        }
        if (!claim.stableResourceIdentity) {
          if (
            !resources.vm ||
            !resources.nic ||
            !resources.pip ||
            (!resources.disk && !resources.ephemeralOSDisk)
          ) {
            throw new ProviderCleanupRefusedError(
              `refusing to delete Azure resources for ${lease.cloudID}: legacy cleanup claim cannot prove the complete original resource set`,
            );
          }
          const previousClaim = claim;
          const upgradedClaim = {
            ...claim,
            version: 2 as const,
            ...(context?.resourceIdentity ? { resourceIdentity: context.resourceIdentity } : {}),
            stableResourceIdentity:
              expectedStableResourceIdentity ?? resources.stableResourceIdentity,
          };
          // oxlint-disable-next-line eslint/no-await-in-loop -- the versioned legacy transition fences deletion before the loop can advance.
          claim = await this.persistOwnedDeleteClaimTransition(
            claimKey,
            lease,
            previousClaim,
            upgradedClaim,
          );
          expectedStableResourceIdentity = claim.stableResourceIdentity;
        }
        if (!resources[kind]) break;
        const selected: AzureOwnedDeleteResources = {
          vm: false,
          nic: false,
          pip: false,
          disk: false,
        };
        selected[kind] = true;
        if (transport)
          return this.dispatchOwnedDeletion(claimKey, lease, claim, resources, kind, transport);
        // oxlint-disable-next-line eslint/no-await-in-loop -- each delete uses the fresh ownership proof above.
        const result = await this.deleteServerOnce(lease.cloudID, selected, true);
        if (result.errors.length === 0) {
          const nextClaim = {
            ...claim,
            deletedStableResourceIdentity: azureStableResourceIdentityWithDeletedMember(
              claim.deletedStableResourceIdentity,
              resources.stableResourceIdentity,
              kind,
            ),
          };
          // Persist successful deletion progress before another member can be
          // considered absent on a retry. A failed write therefore stops cleanup.
          // oxlint-disable-next-line eslint/no-await-in-loop -- ordered cleanup is fenced by the durable progress write.
          claim = await this.persistOwnedDeleteProgress(claimKey, lease, nextClaim);
          break;
        }
        if (!result.retry || attempt >= DELETE_RETRY_ATTEMPTS - 1) {
          throw new Error(result.errors.join("; "));
        }
        console.warn(
          `azure owned delete retry name=${lease.cloudID} resource=${kind} attempt=${attempt + 1}/${DELETE_RETRY_ATTEMPTS}: ${result.errors.join("; ")}`,
        );
        // oxlint-disable-next-line eslint/no-await-in-loop -- the next ownership read follows this delay.
        await sleep(DELETE_RETRY_DELAY_MS);
      }
    }
    await this.clearOwnedDeleteClaim(claimKey, lease, claim);
    return true;
  }

  private async completeOwnedDeletion(
    claimKey: string,
    lease: OwnedDeleteLease,
    claim: AzureOwnedDeleteClaim,
    retainEvidence: boolean,
  ): Promise<true> {
    if (retainEvidence) {
      // Completion survives a lost provisioning-result commit; it is not inferred from intent.
      if (!claim.completed) {
        const deleted = azureStableResourceIdentityEntries(
          claim.deletedStableResourceIdentity ?? "[]",
        );
        const deletedKinds = new Set(deleted.map((entry) => entry.kind));
        await this.persistOwnedDeleteClaimTransition(claimKey, lease, claim, {
          ...claim,
          ...(claim.stableResourceIdentity
            ? {
                deletedStableResourceIdentity: JSON.stringify([
                  ...deleted,
                  ...azureStableResourceIdentityEntries(claim.stableResourceIdentity).filter(
                    (entry) => !deletedKinds.has(entry.kind),
                  ),
                ]),
              }
            : {}),
          completed: true,
        });
      }
    } else await this.clearOwnedDeleteClaim(claimKey, lease, claim);
    return true;
  }

  private async dispatchOwnedDeletion(
    claimKey: string,
    lease: OwnedDeleteLease,
    claim: AzureOwnedDeleteClaim,
    resources: AzureOwnedDeleteInspection,
    kind: keyof AzureOwnedDeleteResources,
    transport: AzureOwnedDeleteTransport,
  ): Promise<false> {
    const paths = {
      vm: vmPath(this.resourceGroup, lease.cloudID),
      nic: networkPath(this.resourceGroup, "networkInterfaces", `${lease.cloudID}-nic`),
      pip: networkPath(this.resourceGroup, "publicIPAddresses", `${lease.cloudID}-pip`),
      disk: `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${lease.cloudID}-osdisk`,
    };
    const api =
      kind === "vm"
        ? API_VERSIONS.compute
        : kind === "disk"
          ? API_VERSIONS.disks
          : API_VERSIONS.network;
    const reply = await transport.request("DELETE", paths[kind], api);
    if (reply.status === 202 || reply.status === 201) {
      if (!reply.operationURL)
        throw new Error("Azure deletion acknowledgement lacks operation evidence");
      // Accepted is not successful progress. Only an observed successful operation can advance it.
      await this.persistOwnedDeleteClaimTransition(claimKey, lease, claim, {
        ...claim,
        pendingDeletion: {
          kind,
          stableResourceIdentity: resources.stableResourceIdentity,
          operationURL: reply.operationURL,
          deadline: Date.now() + 20 * 60_000,
        },
      });
    } else if (reply.status === 200 || reply.status === 204) {
      await this.persistOwnedDeleteProgress(claimKey, lease, {
        ...claim,
        deletedStableResourceIdentity: azureStableResourceIdentityWithDeletedMember(
          claim.deletedStableResourceIdentity,
          resources.stableResourceIdentity,
          kind,
        ),
      });
    } else {
      const failure = new AzureHTTPError(
        "DELETE",
        paths[kind],
        reply.status,
        JSON.stringify(reply.resource),
      );
      if (!isRetryableDeleteError(failure)) throw failure;
      // Retry on the next tick, after re-reading every survivor with this same frozen claim.
    }
    return false;
  }

  private async clearOwnedDeleteClaim(
    claimKey: string,
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    claim: AzureOwnedDeleteClaim,
  ): Promise<void> {
    this.requireOwnedDeleteClaim(lease, claim);
    const storage = this.ownedDeleteClaimStorage;
    if (!storage) return;
    if (!storage.transaction) {
      throw new Error(
        `refusing to clear Azure lease ${lease.id}: transactional cleanup claim storage is required`,
      );
    }
    await storage.transaction(async (transaction) => {
      const latest = await transaction.get<AzureOwnedDeleteClaim>(claimKey);
      if (!latest) return;
      this.requireOwnedDeleteClaim(lease, latest);
      if (!azureOwnedDeleteClaimsShareSequence(latest, claim)) {
        throw new Error(`refusing to clear Azure lease ${lease.id}: durable cleanup claim changed`);
      }
      await transaction.delete(claimKey);
    });
  }

  private async persistOwnedDeleteClaimCreation(
    claimKey: string,
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    claim: AzureOwnedDeleteClaim,
  ): Promise<AzureOwnedDeleteClaim> {
    this.requireOwnedDeleteClaim(lease, claim);
    const storage = this.ownedDeleteClaimStorage;
    if (!storage) return claim;
    if (!storage.transaction) {
      throw new Error(
        `refusing to create Azure lease ${lease.id}: transactional cleanup claim storage is required`,
      );
    }
    return await storage.transaction(async (transaction) => {
      const latest = await transaction.get<AzureOwnedDeleteClaim>(claimKey);
      if (latest) {
        this.requireOwnedDeleteClaim(lease, latest);
        return latest;
      }
      await transaction.put(claimKey, claim);
      return claim;
    });
  }

  private async persistOwnedDeleteClaimTransition(
    claimKey: string,
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    previous: AzureOwnedDeleteClaim,
    next: AzureOwnedDeleteClaim,
  ): Promise<AzureOwnedDeleteClaim> {
    this.requireOwnedDeleteClaim(lease, previous);
    this.requireOwnedDeleteClaim(lease, next);
    const storage = this.ownedDeleteClaimStorage;
    if (!storage) return next;
    if (!storage.transaction) {
      throw new Error(
        `refusing to update Azure lease ${lease.id}: transactional cleanup claim storage is required`,
      );
    }
    return await storage.transaction(async (transaction) => {
      const latest = await transaction.get<AzureOwnedDeleteClaim>(claimKey);
      if (!latest) {
        throw new Error(
          `refusing to update Azure lease ${lease.id}: durable cleanup claim disappeared`,
        );
      }
      this.requireOwnedDeleteClaim(lease, latest);
      const latestAlreadyTransitioned = azureOwnedDeleteClaimsShareSequence(latest, next);
      if (!latestAlreadyTransitioned && !azureOwnedDeleteClaimsShareSequence(latest, previous)) {
        throw new Error(
          `refusing to update Azure lease ${lease.id}: durable cleanup claim changed`,
        );
      }
      const mergedProgress = azureMergeDeletedStableResourceIdentity(
        latest.deletedStableResourceIdentity,
        next.deletedStableResourceIdentity,
      );
      const transitioned: AzureOwnedDeleteClaim = {
        ...(latestAlreadyTransitioned ? latest : next),
        ...(mergedProgress ? { deletedStableResourceIdentity: mergedProgress } : {}),
      };
      this.requireOwnedDeleteClaim(lease, transitioned);
      await transaction.put(claimKey, transitioned);
      return transitioned;
    });
  }

  private async persistOwnedDeleteProgress(
    claimKey: string,
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    claim: AzureOwnedDeleteClaim,
  ): Promise<AzureOwnedDeleteClaim> {
    this.requireOwnedDeleteClaim(lease, claim);
    const storage = this.ownedDeleteClaimStorage;
    if (!storage) return claim;
    if (!storage.transaction) {
      throw new Error(
        `refusing to update Azure lease ${lease.id}: transactional cleanup claim storage is required`,
      );
    }
    return await storage.transaction(async (transaction) => {
      const latest = await transaction.get<AzureOwnedDeleteClaim>(claimKey);
      if (!latest) {
        throw new Error(
          `refusing to update Azure lease ${lease.id}: durable cleanup claim disappeared`,
        );
      }
      this.requireOwnedDeleteClaim(lease, latest);
      if (!azureOwnedDeleteClaimsShareSequence(latest, claim)) {
        throw new Error(
          `refusing to update Azure lease ${lease.id}: durable cleanup claim changed`,
        );
      }
      const mergedProgress = azureMergeDeletedStableResourceIdentity(
        latest.deletedStableResourceIdentity,
        claim.deletedStableResourceIdentity,
      );
      if (!mergedProgress) {
        throw new Error(`refusing to update Azure lease ${lease.id}: deletion progress is empty`);
      }
      const merged: AzureOwnedDeleteClaim = {
        ...latest,
        deletedStableResourceIdentity: mergedProgress,
      };
      this.requireOwnedDeleteClaim(lease, merged);
      await transaction.put(claimKey, merged);
      return merged;
    });
  }

  private async ownedDeleteResources(
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    options: {
      request?: AzureResourceRequest;
      claim?: AzureOwnedDeleteClaim;
      prepareClaim?: boolean;
      expectedResourceIdentity?: string;
      expectedStableResourceIdentity?: string;
      allowResourceSetExpansion?: boolean;
    } = {},
  ): Promise<AzureOwnedDeleteInspection> {
    const request = options.request ?? this.arm.bind(this);
    const name = lease.cloudID;
    const vmResourcePath = vmPath(this.resourceGroup, name);
    const nicResourcePath = networkPath(this.resourceGroup, "networkInterfaces", `${name}-nic`);
    const pipResourcePath = networkPath(this.resourceGroup, "publicIPAddresses", `${name}-pip`);
    const diskResourcePath = `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${name}-osdisk`;
    const [vm, nic, pip, initialDisk] = await Promise.all([
      this.ownedResource<AzureVM>(
        vmResourcePath,
        API_VERSIONS.compute,
        "virtualMachines",
        name,
        request,
      ),
      this.ownedResource<AzureNIC>(
        nicResourcePath,
        API_VERSIONS.network,
        "networkInterfaces",
        `${name}-nic`,
        request,
      ),
      this.ownedResource<AzurePublicIP>(
        pipResourcePath,
        API_VERSIONS.network,
        "publicIPAddresses",
        `${name}-pip`,
        request,
      ),
      this.ownedResource<AzureDisk>(
        diskResourcePath,
        API_VERSIONS.disks,
        "disks",
        `${name}-osdisk`,
        request,
      ),
    ]);

    if (!vm && !nic && !pip && !initialDisk) {
      // Only exact not-found responses become absent resources; no deletion remains to authorize.
      return {
        vm: false,
        nic: false,
        pip: false,
        disk: false,
        stableResourceIdentity: "[]",
        resourceIdentity: "[]",
        ephemeralOSDisk: false,
      };
    }

    if (vm) this.requireOwnedResource("VM", vm, vmResourcePath, lease);
    if (nic) this.requireOwnedResource("NIC", nic, nicResourcePath, lease);
    if (pip) this.requireOwnedResource("public IP", pip, pipResourcePath, lease);
    const initialClaimSetIncomplete =
      options.prepareClaim &&
      !options.claim &&
      Boolean(vm || nic || pip || initialDisk) &&
      (vm
        ? !nic || !pip || (!initialDisk && !azureVMUsesEphemeralOSDisk(vm))
        : initialDisk
          ? !nic || !pip
          : Boolean(nic && !pip));

    const expectedNICID = this.resourceID(nicResourcePath);
    const expectedPIPID = this.resourceID(pipResourcePath);
    const expectedDiskID = this.resourceID(diskResourcePath);
    const expectedVMID = this.resourceID(vmResourcePath);
    const currentResources: AzureLeaseResource[] = [
      ...(vm ? [{ kind: "virtualMachines" as const, resource: vm }] : []),
      ...(nic ? [{ kind: "networkInterfaces" as const, resource: nic }] : []),
      ...(pip ? [{ kind: "publicIPAddresses" as const, resource: pip }] : []),
      ...(initialDisk ? [{ kind: "disks" as const, resource: initialDisk }] : []),
    ];
    const currentStableResourceIdentity = azureStableResourceIdentity(currentResources);
    const currentResourceIdentity = azureReconciliationResourceIdentity(currentResources);
    if (
      options.expectedStableResourceIdentity &&
      !azureStableResourceIdentityMatches(
        options.expectedStableResourceIdentity,
        currentStableResourceIdentity,
        azureEffectiveCleanupProgress(options.claim),
      ) &&
      !(
        options.allowResourceSetExpansion &&
        azureStableResourceIdentityCanExpand(
          options.expectedStableResourceIdentity,
          currentStableResourceIdentity,
        )
      )
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: observed resource identity changed`,
      );
    }
    if (
      options.expectedResourceIdentity &&
      !azureResourceIdentityMatches(
        options.expectedResourceIdentity,
        currentResourceIdentity,
        azureEffectiveCleanupProgress(options.claim),
      )
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: observed resource labels changed`,
      );
    }
    const vmDiskID = vm?.properties?.storageProfile?.osDisk?.managedDisk?.id;
    if (vm && azureVMHasDataDisks(vm)) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: VM has unexpected data disks`,
      );
    }
    if (vm && azureVMHasCascadeDelete(vm)) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: VM has cascading delete options`,
      );
    }
    const nicVirtualMachine = nic?.properties?.virtualMachine;
    const staleCanonicalNICAttachmentAllowed =
      !vm &&
      azureStableResourceIdentityIncludesResourceID(
        azureEffectiveCleanupProgress(options.claim),
        "virtualMachines",
        expectedVMID,
      );
    if (
      nicVirtualMachine &&
      (!azureResourceIDEqual(nicVirtualMachine.id, expectedVMID) ||
        (!vm && !staleCanonicalNICAttachmentAllowed))
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: NIC is attached to an unexpected VM`,
      );
    }
    if (vm && !azureVMReferencesOnlyNIC(vm, expectedNICID)) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: VM references an unexpected NIC`,
      );
    }
    if (vm && !nic) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: canonical NIC is missing`,
      );
    }
    if (
      vm &&
      !vm.properties?.networkProfile?.networkInterfaces?.some((item) =>
        azureResourceIDEqual(item.id, expectedNICID),
      )
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: VM does not own ${name}-nic`,
      );
    }
    if (nic && azureNICHasDisqualifyingServiceAssociation(nic)) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: NIC has an unexpected service association`,
      );
    }
    if (nic && azureNICHasCascadeDelete(nic)) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: NIC has cascading delete options`,
      );
    }
    const missingCanonicalPIPAllowed =
      !pip &&
      azureStableResourceIdentityIncludesResourceID(
        azureEffectiveCleanupProgress(options.claim),
        "publicIPAddresses",
        expectedPIPID,
      );
    if (
      nic &&
      !azureNICReferencesOnlyPIP(nic, expectedPIPID, Boolean(pip) || missingCanonicalPIPAllowed)
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: NIC references an unexpected public IP`,
      );
    }
    if (
      nic &&
      pip &&
      !nic.properties?.ipConfigurations?.some((config) =>
        azureResourceIDEqual(config.properties?.publicIPAddress?.id, expectedPIPID),
      )
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: NIC does not own ${name}-pip`,
      );
    }
    if (
      pip &&
      !azurePublicIPAttachmentMatchesNIC(
        pip,
        nic,
        expectedPIPID,
        expectedNICID,
        !nic &&
          azureStableResourceIdentityIncludesResourceID(
            azureEffectiveCleanupProgress(options.claim),
            "networkInterfaces",
            expectedNICID,
          ),
      )
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: public IP is attached to an unexpected configuration`,
      );
    }
    if (options.prepareClaim && vmDiskID) {
      if (!azureResourceIDEqual(vmDiskID, expectedDiskID)) {
        throw new ProviderCleanupRefusedError(
          `refusing to delete Azure resources for ${name}: VM does not own ${name}-osdisk`,
        );
      }
      if (!initialDisk) {
        throw new ProviderCleanupRefusedError(
          `refusing to delete Azure resources for ${name}: managed OS disk identity is not yet available`,
        );
      }
    }

    let disk = initialDisk;
    let diskOwnedByLease = false;
    if (disk) {
      this.requireResourceIdentity("disk", disk, diskResourcePath, lease.id);
      diskOwnedByLease = providerLabelsOwnedByLease(
        azureLabelsFromTags(disk.tags ?? {}),
        lease,
        "azure",
      );
      if (vm && !azureResourceIDEqual(vmDiskID, expectedDiskID)) {
        throw new ProviderCleanupRefusedError(
          `refusing to delete Azure resources for ${name}: VM does not own ${name}-osdisk`,
        );
      }
      if (!diskOwnedByLease) {
        const diskLabels = azureLabelsFromTags(disk.tags ?? {});
        if (azureHasOwnershipClaims(diskLabels)) {
          throw new ProviderCleanupRefusedError(
            `refusing to delete Azure disk ${name}-osdisk: ownership does not match lease ${lease.id}`,
          );
        }
        if (
          !options.prepareClaim ||
          !vm ||
          !azureResourceIDEqual(vmDiskID, expectedDiskID) ||
          !azureDiskAttachmentsMatchVM(disk, this.resourceID(vmResourcePath), true)
        ) {
          throw new ProviderCleanupRefusedError(
            `refusing to delete Azure disk ${name}-osdisk: ownership does not match lease ${lease.id}`,
          );
        }
        const uniqueID = this.requireDiskUniqueID(disk, lease.id);
        const ownershipTags = azureOwnershipTags(vm.tags ?? {}, lease);
        // Azure-created OS disks do not inherit VM tags. Bind the disk while
        // the verified VM association is live. The immutable identity check
        // prevents a concurrent same-name replacement from receiving the claim.
        await request("PATCH", diskResourcePath, API_VERSIONS.disks, {
          tags: { ...disk.tags, ...ownershipTags },
        });
        const taggedDisk = await request<AzureDisk>("GET", diskResourcePath, API_VERSIONS.disks);
        this.requireOwnedResource("disk", taggedDisk, diskResourcePath, lease);
        if (
          this.requireDiskUniqueID(taggedDisk, lease.id) !== uniqueID ||
          !azureDiskAttachmentsMatchVM(taggedDisk, this.resourceID(vmResourcePath), true)
        ) {
          throw new ProviderCleanupRefusedError(
            `refusing to delete Azure disk ${name}-osdisk: live association changed while binding lease ${lease.id}`,
          );
        }
        disk = taggedDisk;
        diskOwnedByLease = true;
      } else {
        this.requireOwnedResource("disk", disk, diskResourcePath, lease);
      }

      const uniqueID = this.requireDiskUniqueID(disk, lease.id);
      if (options.prepareClaim) {
        if (vm) {
          if (
            !azureResourceIDEqual(vmDiskID, expectedDiskID) ||
            !azureDiskAttachmentsMatchVM(disk, this.resourceID(vmResourcePath), true)
          ) {
            throw new ProviderCleanupRefusedError(
              `refusing to delete Azure disk ${name}-osdisk: live association does not match lease ${lease.id}`,
            );
          }
        } else if (
          !diskOwnedByLease ||
          !azureDiskAttachmentsMatchVM(disk, this.resourceID(vmResourcePath), false)
        ) {
          throw new ProviderCleanupRefusedError(
            `refusing to delete Azure disk ${name}-osdisk: live association does not match lease ${lease.id}`,
          );
        }
      } else {
        const claimedDisk = options.claim?.disk;
        if (
          !claimedDisk ||
          !azureResourceIDEqual(claimedDisk.resourceID, expectedDiskID) ||
          claimedDisk.uniqueID !== uniqueID
        ) {
          throw new ProviderCleanupRefusedError(
            `refusing to delete Azure disk ${name}-osdisk: immutable identity does not match lease ${lease.id}`,
          );
        }
        if (!azureDiskAttachmentsMatchVM(disk, this.resourceID(vmResourcePath), Boolean(vm))) {
          throw new ProviderCleanupRefusedError(
            `refusing to delete Azure disk ${name}-osdisk: live association does not match lease ${lease.id}`,
          );
        }
      }
    }

    if (initialClaimSetIncomplete) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: canonical companion set is incomplete`,
      );
    }
    if (
      options.prepareClaim &&
      currentResources.some((resource) => !azureReconciliationMemberHasStableIdentity(resource))
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure resources for ${name}: stable resource identity is incomplete`,
      );
    }

    return {
      vm: Boolean(vm),
      nic: Boolean(nic),
      pip: Boolean(pip),
      disk: Boolean(disk),
      stableResourceIdentity: currentStableResourceIdentity,
      resourceIdentity: azureReconciliationResourceIdentity(
        currentResources.map((entry) =>
          entry.kind === "disks" && disk ? { kind: "disks", resource: disk } : entry,
        ),
      ),
      ephemeralOSDisk: azureVMUsesEphemeralOSDisk(vm),
      ...(disk ? { diskResource: disk } : {}),
    };
  }

  private ownedDeleteClaimPreparation(
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
  ): AzureOwnedDeleteClaim {
    return {
      version: 2,
      provider: "azure",
      leaseID: lease.id,
      slug: lease.slug ?? "",
      owner: lease.owner,
      cloudID: lease.cloudID,
      providerScope: this.providerScope(),
      preparing: true,
    };
  }

  private ownedDeleteClaim(
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    disk: AzureDisk | undefined,
    resourceIdentity: string | undefined,
    stableResourceIdentity: string,
  ): AzureOwnedDeleteClaim {
    const diskResourcePath = `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${lease.cloudID}-osdisk`;
    return {
      version: 2,
      provider: "azure",
      leaseID: lease.id,
      slug: lease.slug ?? "",
      owner: lease.owner,
      cloudID: lease.cloudID,
      providerScope: this.providerScope(),
      ...(resourceIdentity ? { resourceIdentity } : {}),
      stableResourceIdentity,
      ...(disk
        ? {
            disk: {
              resourceID: this.resourceID(diskResourcePath),
              uniqueID: this.requireDiskUniqueID(disk, lease.id),
            },
          }
        : {}),
    };
  }

  private requireOwnedDeleteClaim(
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "cloudID" | "owner">,
    claim: AzureOwnedDeleteClaim,
  ): void {
    const expectedDiskID = this.resourceID(
      `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${lease.cloudID}-osdisk`,
    );
    const expectedVMID = this.resourceID(vmPath(this.resourceGroup, lease.cloudID));
    const expectedNICID = this.resourceID(
      networkPath(this.resourceGroup, "networkInterfaces", `${lease.cloudID}-nic`),
    );
    try {
      if (!azureCleanupRecoveryValid(claim)) throw new Error("invalid cleanup recovery");
      const deletionProgress = azureEffectiveCleanupProgress(claim);
      if (claim.resourceIdentity !== undefined) {
        if (
          claim.stableResourceIdentity !==
          azureStableResourceIdentityFromObserved(claim.resourceIdentity)
        ) {
          throw new Error("resource identity mismatch");
        }
      }
      if (claim.stableResourceIdentity !== undefined) {
        azureStableResourceIdentityEntries(claim.stableResourceIdentity);
      }
      if (claim.partialStableResourceIdentity !== undefined) {
        azureStableResourceIdentityEntries(claim.partialStableResourceIdentity);
      }
      if (claim.completed !== undefined && claim.completed !== true)
        throw new Error("invalid completion");
      if (claim.pendingDeletion) {
        const pending = claim.pendingDeletion;
        if (
          claim.completed ||
          !["vm", "nic", "pip", "disk"].includes(pending.kind) ||
          typeof pending.operationURL !== "string" ||
          !Number.isFinite(pending.deadline) ||
          !claim.stableResourceIdentity ||
          !azureStableResourceIdentityMatches(
            claim.stableResourceIdentity,
            pending.stableResourceIdentity,
            deletionProgress,
          ) ||
          !azureStableResourceIdentityEntries(pending.stableResourceIdentity).some(
            (entry) => entry.kind === azureOwnedDeleteResourceKind[pending.kind],
          )
        ) {
          throw new Error("invalid pending deletion");
        }
      }
      if (
        claim.completed &&
        (!claim.stableResourceIdentity ||
          !azureStableResourceIdentityMatches(claim.stableResourceIdentity, "[]", deletionProgress))
      )
        throw new Error("incomplete deletion progress");
      if (
        !azureStableResourceIdentityDeletionProgressValid(
          claim.stableResourceIdentity,
          claim.partialStableResourceIdentity,
          deletionProgress,
        )
      ) {
        throw new Error("invalid deletion progress");
      }
    } catch {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure lease ${lease.id}: durable cleanup claim mismatch`,
      );
    }
    const preparingValid = claim.preparing
      ? claim.version === 2 &&
        claim.completed === undefined &&
        claim.pendingDeletion === undefined &&
        claim.resourceIdentity === undefined &&
        claim.stableResourceIdentity === undefined &&
        claim.partialStableResourceIdentity === undefined &&
        claim.deletedStableResourceIdentity === undefined &&
        claim.disk === undefined
      : claim.preparing === undefined &&
        (claim.version === 1 || claim.stableResourceIdentity !== undefined);
    if (
      (claim.version !== 1 && claim.version !== 2 && claim.version !== 3) ||
      !preparingValid ||
      claim.provider !== "azure" ||
      claim.leaseID !== lease.id ||
      claim.slug !== (lease.slug ?? "") ||
      claim.owner !== lease.owner ||
      claim.cloudID !== lease.cloudID ||
      claim.providerScope !== this.providerScope() ||
      (claim.canonicalVMID !== undefined &&
        !azureResourceIDEqual(claim.canonicalVMID, expectedVMID)) ||
      (claim.canonicalNICID !== undefined &&
        !azureResourceIDEqual(claim.canonicalNICID, expectedNICID)) ||
      (claim.disk &&
        (!azureResourceIDEqual(claim.disk.resourceID, expectedDiskID) ||
          !claim.disk.uniqueID.trim()))
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure lease ${lease.id}: durable cleanup claim mismatch`,
      );
    }
  }

  private requireDiskUniqueID(disk: AzureDisk, leaseID: string): string {
    const uniqueID = disk.properties?.uniqueId?.trim();
    if (!uniqueID) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure disk ${disk.name ?? "unknown"}: immutable identity is missing for lease ${leaseID}`,
      );
    }
    return uniqueID;
  }

  private async ownedResource<T>(
    path: string,
    apiVersion: string,
    kind: string,
    name: string,
    request: AzureResourceRequest = this.arm.bind(this),
  ): Promise<T | undefined> {
    try {
      const resource = await request<T>("GET", path, apiVersion);
      if (!resource) throw new Error(`Azure GET ${path}: resource response is empty`);
      return resource;
    } catch (error) {
      if (azureResourceNotFound(error, kind, name)) return undefined;
      throw error;
    }
  }

  private async listResources<T>(path: string, apiVersion: string): Promise<T[]> {
    let response = await this.arm<AzureResourceList<T>>("GET", path, apiVersion).catch(
      (error): AzureResourceList<T> => {
        if (isNotFound(error)) return { value: [] };
        throw error;
      },
    );
    const resources = [...(response.value ?? [])];
    const seen = new Set<string>();
    while (response.nextLink) {
      const nextLink = this.validatedNextLink(response.nextLink);
      if (seen.has(nextLink)) {
        throw new Error(`azure resource listing returned a pagination cycle for ${path}`);
      }
      seen.add(nextLink);
      // oxlint-disable-next-line eslint/no-await-in-loop -- every page is identified by the prior response.
      response = await this.fetchResourcePage<T>(nextLink);
      resources.push(...(response.value ?? []));
    }
    return resources;
  }

  private validatedNextLink(value: string): string {
    const url = new URL(value);
    const expectedPrefix = `/subscriptions/${this.subscription}/`.toLowerCase();
    if (
      url.origin !== "https://management.azure.com" ||
      url.username ||
      url.password ||
      !url.pathname.toLowerCase().startsWith(expectedPrefix)
    ) {
      throw new Error("azure resource listing returned an invalid nextLink");
    }
    return url.toString();
  }

  private async fetchResourcePage<T>(url: string): Promise<AzureResourceList<T>> {
    const response = await this.fetcher(url, {
      headers: { authorization: `Bearer ${await this.token()}` },
    });
    if (!response.ok) {
      throw new AzureHTTPError(
        "GET",
        new URL(url).pathname,
        response.status,
        await safeBody(response),
      );
    }
    return (await response.json()) as AzureResourceList<T>;
  }

  private requireOwnedResource(
    kind: string,
    resource: { id?: string; name?: string; tags?: Record<string, string> },
    path: string,
    lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "owner">,
  ): void {
    this.requireResourceIdentity(kind, resource, path, lease.id);
    if (!providerLabelsOwnedByLease(azureLabelsFromTags(resource.tags ?? {}), lease, "azure")) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure ${kind} ${azureResourceName(path)}: ownership does not match lease ${lease.id}`,
      );
    }
  }

  private requireResourceIdentity(
    kind: string,
    resource: { id?: string; name?: string },
    path: string,
    leaseID: string,
  ): void {
    if (
      resource.name !== azureResourceName(path) ||
      !azureResourceIDEqual(resource.id, this.resourceID(path))
    ) {
      throw new ProviderCleanupRefusedError(
        `refusing to delete Azure ${kind} ${azureResourceName(path)}: identity does not match lease ${leaseID}`,
      );
    }
  }

  private resourceID(path: string): string {
    return `/subscriptions/${this.subscription}${path}`;
  }

  providerScope(): string {
    return `/subscriptions/${this.subscription}/resourceGroups/${this.resourceGroup}`;
  }

  private async deleteServerOnce(
    name: string,
    resources: AzureOwnedDeleteResources = { vm: true, nic: true, pip: true, disk: true },
    exactNotFound = false,
  ): Promise<{ errors: string[]; retry: boolean }> {
    const result = { errors: [] as string[], retry: false };
    if (resources.vm) {
      await this.deleteResource(
        "vm",
        vmPath(this.resourceGroup, name),
        API_VERSIONS.compute,
        result,
        exactNotFound ? { kind: "virtualMachines", name } : undefined,
      );
    }
    if (resources.nic) {
      await this.deleteResource(
        "nic",
        networkPath(this.resourceGroup, "networkInterfaces", `${name}-nic`),
        API_VERSIONS.network,
        result,
        exactNotFound ? { kind: "networkInterfaces", name: `${name}-nic` } : undefined,
      );
    }
    if (resources.pip) {
      await this.deleteResource(
        "pip",
        networkPath(this.resourceGroup, "publicIPAddresses", `${name}-pip`),
        API_VERSIONS.network,
        result,
        exactNotFound ? { kind: "publicIPAddresses", name: `${name}-pip` } : undefined,
      );
    }
    if (resources.disk) {
      await this.deleteResource(
        "disk",
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${name}-osdisk`,
        API_VERSIONS.disks,
        result,
        exactNotFound ? { kind: "disks", name: `${name}-osdisk` } : undefined,
      );
    }
    return result;
  }

  private async deleteResource(
    kind: string,
    path: string,
    apiVersion: string,
    result: { errors: string[]; retry: boolean },
    exactNotFound?: { kind: string; name: string },
  ): Promise<void> {
    try {
      await this.arm("DELETE", path, apiVersion);
    } catch (error) {
      if (
        exactNotFound
          ? azureResourceNotFound(error, exactNotFound.kind, exactNotFound.name)
          : isNotFound(error)
      ) {
        return;
      }
      result.errors.push(`delete ${kind}: ${errorMessage(error)}`);
      result.retry ||= isRetryableDeleteError(error);
    }
  }

  async ensureSharedInfra(location: string, config: LeaseConfig): Promise<AzureSharedInfraNames> {
    const storage = this.ownedDeleteClaimStorage;
    if (!storage?.transaction) return this.ensureSharedInfraUnlocked(location, config);
    const key = `provisioning-lock:${this.providerScope().toLowerCase()}`;
    const owner = `legacy:${crypto.randomUUID()}`;
    const staleOwner = await storage.transaction(async (transaction) => {
      const held = await transaction.get<string>(key);
      if (held) {
        if (!held.startsWith("legacy:"))
          throw new Error("Azure shared infrastructure has an unresolved operation");
        return held;
      }
      await transaction.put(key, owner);
      return undefined;
    });
    if (staleOwner) {
      if (!(await this.sharedInfraSettled(location)))
        throw new Error("Azure shared infrastructure has an unresolved operation");
      await storage.transaction(async (transaction) => {
        if ((await transaction.get(key)) !== staleOwner)
          throw new Error("Azure shared infrastructure has an unresolved operation");
        await transaction.put(key, owner);
      });
    }
    // A failed legacy call retains the fence: no LRO journal proves its last write settled.
    const result = await this.ensureSharedInfraUnlocked(location, config);
    await storage.transaction(async (transaction) => {
      if ((await transaction.get(key)) === owner) await transaction.delete(key);
    });
    return result;
  }

  private async sharedInfraSettled(location: string): Promise<boolean> {
    try {
      const infra = await this.sharedInfraNamesForLocation(location);
      const resources = [
        [`/resourceGroups/${this.resourceGroup}`, API_VERSIONS.resources],
        [networkPath(this.resourceGroup, "virtualNetworks", infra.vnet), API_VERSIONS.network],
        [networkPath(this.resourceGroup, "networkSecurityGroups", infra.nsg), API_VERSIONS.network],
      ] as const;
      const settled = await Promise.all(
        resources.map(async ([path, apiVersion]) => {
          try {
            const resource = await this.arm<{ properties?: { provisioningState?: string } }>(
              "GET",
              path,
              apiVersion,
            );
            const state = resource?.properties?.provisioningState?.toLowerCase();
            return state === "succeeded" || state === "failed" || state === "canceled";
          } catch (error) {
            return error instanceof AzureHTTPError && error.status === 404;
          }
        }),
      );
      return settled.every(Boolean);
    } catch {
      return false;
    }
  }

  private async ensureSharedInfraUnlocked(
    location: string,
    config: LeaseConfig,
  ): Promise<AzureSharedInfraNames> {
    const tags = { crabbox: "true", managed_by: "crabbox" };
    const rg = await this.arm<{ tags?: Record<string, string> }>(
      "GET",
      `/resourceGroups/${this.resourceGroup}`,
      API_VERSIONS.resources,
    ).catch((error) => {
      if (isNotFound(error)) return undefined;
      throw error;
    });
    if (rg) {
      if (rg.tags?.["managed_by"] !== "crabbox") {
        throw new Error(`azure resource group ${this.resourceGroup} is not Crabbox-managed`);
      }
    } else {
      await this.arm(
        "PUT",
        `/resourceGroups/${this.resourceGroup}`,
        API_VERSIONS.resources,
        {
          location,
          tags,
        },
        { lroTimeoutMs: DEFAULT_AZURE_NETWORK_LRO_TIMEOUT_MS },
      );
    }
    const infra = await this.sharedInfraNamesForLocation(location);
    const vnet = await this.arm<{ tags?: Record<string, string>; location?: string }>(
      "GET",
      networkPath(this.resourceGroup, "virtualNetworks", infra.vnet),
      API_VERSIONS.network,
    ).catch((error) => {
      if (isNotFound(error)) return undefined;
      throw error;
    });
    if (vnet) {
      if (vnet.tags?.["managed_by"] !== "crabbox") {
        throw new Error(`azure vnet ${infra.vnet} is not Crabbox-managed`);
      }
      if (!azureSameLocation(vnet.location, location)) {
        throw new Error(
          `azure vnet ${infra.vnet} exists in location ${vnet.location ?? ""}, not ${location}`,
        );
      }
    } else {
      await this.arm(
        "PUT",
        networkPath(this.resourceGroup, "virtualNetworks", infra.vnet),
        API_VERSIONS.network,
        {
          location,
          tags,
          properties: {
            addressSpace: { addressPrefixes: [ADDRESS_SPACE] },
            subnets: [{ name: this.subnet, properties: { addressPrefix: SUBNET_CIDR } }],
          },
        },
        { lroTimeoutMs: DEFAULT_AZURE_NETWORK_LRO_TIMEOUT_MS },
      );
    }
    const nsg = await this.arm<{
      tags?: Record<string, string>;
      location?: string;
      properties?: { securityRules?: AzureSecurityRule[] };
    }>(
      "GET",
      networkPath(this.resourceGroup, "networkSecurityGroups", infra.nsg),
      API_VERSIONS.network,
    ).catch((error) => {
      if (isNotFound(error)) return undefined;
      throw error;
    });
    if (nsg && nsg.tags?.["managed_by"] !== "crabbox") {
      throw new Error(`azure nsg ${infra.nsg} is not Crabbox-managed`);
    }
    if (nsg && !azureSameLocation(nsg.location, location)) {
      throw new Error(
        `azure nsg ${infra.nsg} exists in location ${nsg.location ?? ""}, not ${location}`,
      );
    }
    const preserved = preserveNonCrabboxRules(nsg?.properties?.securityRules ?? []);
    const usedPriorities = usedNSGPriorities(preserved);
    const sshRules = this.buildSSHRules(config, usedPriorities);
    const rules = [...preserved, ...sshRules];
    if (nsg && azureCrabboxSSHRulesMatch(nsg.properties?.securityRules ?? [], sshRules)) {
      return infra;
    }
    await this.arm(
      "PUT",
      networkPath(this.resourceGroup, "networkSecurityGroups", infra.nsg),
      API_VERSIONS.network,
      {
        location,
        tags,
        properties: { securityRules: rules },
      },
      { lroTimeoutMs: DEFAULT_AZURE_NETWORK_LRO_TIMEOUT_MS, pollIntervalMs: 5_000 },
    );
    return infra;
  }

  private async sharedInfraNamesForLocation(location: string): Promise<AzureSharedInfraNames> {
    let mismatch = false;
    const vnet = await this.arm<{ tags?: Record<string, string>; location?: string }>(
      "GET",
      networkPath(this.resourceGroup, "virtualNetworks", this.vnet),
      API_VERSIONS.network,
    ).catch((error) => {
      if (isNotFound(error)) return undefined;
      throw error;
    });
    if (vnet) {
      if (vnet.tags?.["managed_by"] !== "crabbox") {
        throw new Error(`azure vnet ${this.vnet} is not Crabbox-managed`);
      }
      mismatch ||= !azureSameLocation(vnet.location, location);
    }
    const nsg = await this.arm<{ tags?: Record<string, string>; location?: string }>(
      "GET",
      networkPath(this.resourceGroup, "networkSecurityGroups", this.nsg),
      API_VERSIONS.network,
    ).catch((error) => {
      if (isNotFound(error)) return undefined;
      throw error;
    });
    if (nsg) {
      if (nsg.tags?.["managed_by"] !== "crabbox") {
        throw new Error(`azure nsg ${this.nsg} is not Crabbox-managed`);
      }
      mismatch ||= !azureSameLocation(nsg.location, location);
    }
    if (mismatch) {
      return {
        vnet: azureRegionalName(this.vnet, location),
        nsg: azureRegionalName(this.nsg, location),
      };
    }
    return { vnet: this.vnet, nsg: this.nsg };
  }

  private buildSSHRules(config: LeaseConfig, usedPriorities: Set<number>) {
    const ports = sshPorts(config);
    const rules = [];
    for (const port of ports) {
      for (let index = 0; index < this.sshCIDRs.length; index += 1) {
        const priority = nextNSGPriority(usedPriorities);
        rules.push({
          name: `crabbox-ssh-${port}-${index}`,
          properties: {
            priority,
            direction: "Inbound",
            access: "Allow",
            protocol: "Tcp",
            sourceAddressPrefix: this.sshCIDRs[index],
            sourcePortRange: "*",
            destinationAddressPrefix: "*",
            destinationPortRange: port,
          },
        });
      }
    }
    return rules;
  }

  private async createVM(
    config: LeaseConfig,
    location: string,
    leaseID: string,
    slug: string,
    owner: string,
    infra: AzureSharedInfraNames,
    nameSeed = leaseID,
  ): Promise<ProviderMachine> {
    const name = leaseProviderName(nameSeed, slug);
    const providerScope = this.providerScope();
    if (
      await azureHasOutstandingCleanup(this.ownedDeleteClaimStorage, {
        subscription: this.subscription,
        resourceGroup: this.resourceGroup,
        location,
        name,
        leaseID,
        providerScope,
      }).catch((error: unknown) => {
        // Unknown cleanup debt must also stop market and region fallback.
        throw new ProviderProvisioningCleanupError(
          `Azure outstanding cleanup check failed for ${name}: ${errorMessage(error)}; retry after coordinator storage recovers, or ask the coordinator operator to investigate`,
          { provider: "azure", cloudID: name, region: location, providerScope },
          error,
        );
      })
    ) {
      throw new ProviderProvisioningCleanupError(
        `Azure create refused: outstanding cleanup for ${name} in ${location} (${providerScope}); inspect with crabbox status --provider azure --id ${leaseID} --json, then retry cleanup with crabbox stop --provider azure --id ${leaseID}`,
        { provider: "azure", cloudID: name, region: location, providerScope },
        undefined,
      );
    }
    // A create admitted just before a claim is written can still recreate a resource.
    // Cleanup refuses that replacement and leaves it visible for operator resolution.
    try {
      return await this.createVMUnchecked(config, location, leaseID, slug, owner, name, infra);
    } catch (error) {
      if (isAzureVMCreateTimeout(error)) {
        await this.deferredCleanup?.({
          name,
          location,
          subscription: this.subscription,
          resourceGroup: this.resourceGroup,
          leaseID,
          slug,
          owner,
          createdAt: new Date().toISOString(),
        });
      } else {
        try {
          await this.deleteOwnedServer({
            id: leaseID,
            slug,
            provider: "azure",
            cloudID: name,
            owner,
            providerScope: this.providerScope(),
          });
        } catch (cleanupError) {
          throw new ProviderProvisioningCleanupError(
            `${errorMessage(error)}; Azure provisioning cleanup failed closed: ${errorMessage(cleanupError)}`,
            {
              provider: "azure",
              cloudID: name,
              region: location,
              providerScope: this.providerScope(),
            },
            cleanupError,
          );
        }
        if (
          error instanceof AzureHTTPError &&
          error.method === "PUT" &&
          error.path === vmPath(this.resourceGroup, name) &&
          azureDefiniteAllocationRejection(error.status, error.code, error.detail)
        ) {
          throw new AzureProvisioningRejectedError(error);
        }
      }
      throw error;
    }
  }

  private async createVMUnchecked(
    config: LeaseConfig,
    location: string,
    leaseID: string,
    slug: string,
    owner: string,
    name: string,
    infra: AzureSharedInfraNames,
  ): Promise<ProviderMachine> {
    const tags = azureTagsFromLabels(
      leaseProviderLabels(config, leaseID, slug, owner, "azure", new Date(), {
        market: config.capacityMarket,
      }),
    );
    await this.arm(
      "PUT",
      networkPath(this.resourceGroup, "publicIPAddresses", `${name}-pip`),
      API_VERSIONS.network,
      {
        location,
        tags,
        sku: { name: "Standard" },
        properties: { publicIPAllocationMethod: "Static" },
      },
      { lroTimeoutMs: DEFAULT_AZURE_NETWORK_LRO_TIMEOUT_MS, pollIntervalMs: 5_000 },
    );
    const subnetID = `/subscriptions/${this.subscription}/resourceGroups/${this.resourceGroup}/providers/Microsoft.Network/virtualNetworks/${infra.vnet}/subnets/${this.subnet}`;
    const nsgID = `/subscriptions/${this.subscription}/resourceGroups/${this.resourceGroup}/providers/Microsoft.Network/networkSecurityGroups/${infra.nsg}`;
    const pipID = `/subscriptions/${this.subscription}/resourceGroups/${this.resourceGroup}/providers/Microsoft.Network/publicIPAddresses/${name}-pip`;
    const nicID = `/subscriptions/${this.subscription}/resourceGroups/${this.resourceGroup}/providers/Microsoft.Network/networkInterfaces/${name}-nic`;
    await this.arm(
      "PUT",
      networkPath(this.resourceGroup, "networkInterfaces", `${name}-nic`),
      API_VERSIONS.network,
      {
        location,
        tags,
        properties: {
          ipConfigurations: [
            {
              name: "ipconfig",
              properties: {
                privateIPAllocationMethod: "Dynamic",
                subnet: { id: subnetID },
                publicIPAddress: { id: pipID },
              },
            },
          ],
          networkSecurityGroup: { id: nsgID },
        },
      },
      { lroTimeoutMs: DEFAULT_AZURE_NETWORK_LRO_TIMEOUT_MS, pollIntervalMs: 5_000 },
    );
    const customData = btoa(
      config.target === "windows"
        ? azureWindowsBootstrapPowerShell(config)
        : azureLinuxCloudInit(config),
    );
    const storageProfile: Record<string, unknown> = {};
    const vmProperties: Record<string, unknown> = {
      hardwareProfile: { vmSize: config.serverType },
      storageProfile,
      networkProfile: { networkInterfaces: [{ id: nicID }] },
    };
    if (config.azureSnapshot) {
      const diskID = await this.createDiskFromSnapshot(
        config.azureSnapshot,
        `${name}-osdisk`,
        location,
        tags,
      );
      storageProfile["osDisk"] = {
        createOption: "Attach",
        managedDisk: { id: diskID },
        osType: config.target === "windows" ? "Windows" : "Linux",
        caching: "ReadWrite",
      };
    } else {
      const image = azureImageReference(this.resolvedImageForConfig(config));
      const osDisk: Record<string, unknown> = {
        name: `${name}-osdisk`,
        createOption: "FromImage",
      };
      if (await this.validateOSDiskMode(config, location)) {
        osDisk["caching"] = "ReadOnly";
        osDisk["diffDiskSettings"] = { option: "Local", enableFullCaching: true };
      } else {
        osDisk["caching"] = "ReadWrite";
      }
      osDisk["managedDisk"] = { storageAccountType: "StandardSSD_LRS" };
      storageProfile["imageReference"] = image;
      storageProfile["osDisk"] = osDisk;
      vmProperties["osProfile"] = this.osProfile(config, name, leaseID, customData);
    }
    if (config.capacityMarket === "spot") {
      vmProperties["priority"] = "Spot";
      vmProperties["evictionPolicy"] = "Delete";
      vmProperties["billingProfile"] = { maxPrice: -1 };
    }
    const vmLROTimeoutMs = azureVMCreateTimeoutMs(config);
    await this.arm(
      "PUT",
      vmPath(this.resourceGroup, name),
      !config.azureSnapshot && config.azureOSDisk === "ephemeral"
        ? COMPUTE_FULL_CACHING_API_VERSION
        : API_VERSIONS.compute,
      {
        location,
        tags,
        properties: vmProperties,
      },
      { lroTimeoutMs: vmLROTimeoutMs, pollIntervalMs: 5_000 },
    );
    const configuredOSDisk = storageProfile["osDisk"] as
      | { diffDiskSettings?: { option?: string } }
      | undefined;
    if (!configuredOSDisk?.diffDiskSettings?.option) {
      await this.arm(
        "PATCH",
        `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${name}-osdisk`,
        API_VERSIONS.disks,
        { tags },
      );
    }
    if (config.azureSnapshot && config.target !== "windows") {
      await this.installLinuxSSHKeyExtension(location, name, tags, config);
    }
    if (config.target === "windows") {
      await this.installWindowsBootstrapExtension(location, name, tags);
    }
    const ip = await this.publicIP(`${name}-pip`);
    const vm = await this.arm<AzureVM>(
      "GET",
      vmPath(this.resourceGroup, name),
      API_VERSIONS.compute,
    );
    return toMachine(vm, ip);
  }

  resolvedImageForConfig(config: LeaseConfig): string {
    const image = config.azureImage || this.image;
    if (
      config.target === "linux" &&
      config.architecture === "arm64" &&
      isAzureDefaultLinuxImage(image)
    ) {
      return config.os === "ubuntu:24.04"
        ? AZURE_NOBLE_LINUX_ARM64_IMAGE
        : DEFAULT_AZURE_LINUX_ARM64_IMAGE;
    }
    if (config.target === "windows" && isAzureDefaultLinuxImage(image)) {
      return DEFAULT_AZURE_WINDOWS_IMAGE;
    }
    return image;
  }

  private osProfile(
    config: LeaseConfig,
    name: string,
    leaseID: string,
    customData: string,
  ): Record<string, unknown> {
    if (config.target !== "windows") {
      return {
        computerName: name,
        adminUsername: config.sshUser,
        customData,
        linuxConfiguration: {
          disablePasswordAuthentication: true,
          ssh: {
            publicKeys: [
              {
                path: `/home/${config.sshUser}/.ssh/authorized_keys`,
                keyData: config.sshPublicKey,
              },
            ],
          },
        },
      };
    }
    return {
      computerName: azureComputerName(name, leaseID, config.target),
      adminUsername: "crabadmin",
      adminPassword: azureRandomAdminPassword(),
      allowExtensionOperations: true,
      customData,
      windowsConfiguration: {
        provisionVMAgent: true,
        enableAutomaticUpdates: false,
      },
    };
  }

  private async installWindowsBootstrapExtension(
    location: string,
    vmName: string,
    tags: Record<string, string>,
  ): Promise<void> {
    await this.arm(
      "PUT",
      `${vmPath(this.resourceGroup, vmName)}/extensions/crabbox-bootstrap`,
      API_VERSIONS.compute,
      {
        location,
        tags,
        properties: {
          publisher: "Microsoft.Compute",
          type: "CustomScriptExtension",
          typeHandlerVersion: "1.10",
          autoUpgradeMinorVersion: true,
          settings: { timestamp: Math.trunc(Date.now() / 1000) },
          protectedSettings: {
            commandToExecute: azureWindowsBootstrapCommand(),
          },
        },
      },
      {
        terminalResourceState: {
          path: `${vmPath(this.resourceGroup, vmName)}/extensions/crabbox-bootstrap`,
          apiVersion: API_VERSIONS.compute,
        },
      },
    );
  }

  private async installLinuxSSHKeyExtension(
    location: string,
    vmName: string,
    tags: Record<string, string>,
    config: LeaseConfig,
  ): Promise<void> {
    const user = shellQuote(config.sshUser || "crabbox");
    const key = shellQuote(config.sshPublicKey);
    const command = [
      "set -eu",
      `user=${user}`,
      `key=${key}`,
      `if ! id "$user" >/dev/null 2>&1; then useradd -m -s /bin/bash "$user"; fi`,
      `home=$(getent passwd "$user" | cut -d: -f6)`,
      `install -d -m 700 -o "$user" -g "$user" "$home/.ssh"`,
      `printf '%s\\n' "$key" > "$home/.ssh/authorized_keys"`,
      `chown "$user:$user" "$home/.ssh/authorized_keys"`,
      `chmod 600 "$home/.ssh/authorized_keys"`,
      `if command -v cloud-init >/dev/null 2>&1; then cloud-init clean --logs || true; fi`,
    ].join("; ");
    await this.arm(
      "PUT",
      `${vmPath(this.resourceGroup, vmName)}/extensions/crabbox-bootstrap`,
      API_VERSIONS.compute,
      {
        location,
        tags,
        properties: {
          publisher: "Microsoft.Azure.Extensions",
          type: "CustomScript",
          typeHandlerVersion: "2.1",
          autoUpgradeMinorVersion: true,
          settings: { timestamp: Math.trunc(Date.now() / 1000) },
          protectedSettings: {
            commandToExecute: `/bin/sh -c ${shellQuote(command)}`,
          },
        },
      },
    );
  }

  async createDiskSnapshot(
    vmName: string,
    name: string,
    ownership?: ProviderCheckpointOwnership,
  ): Promise<ProviderImage> {
    const vm = await this.arm<AzureVM>(
      "GET",
      vmPath(this.resourceGroup, vmName),
      API_VERSIONS.compute,
    );
    const osDisk = vm.properties?.storageProfile?.osDisk;
    // Azure ARM accepts snapshot requests against the phantom managed-disk identity of
    // an ephemeral OS disk and reports Succeeded, but the resulting snapshot captures
    // the base image rather than live state - any fork silently loses the source workdir.
    // Azure documents "Local" as the only diffDiskSettings.option value; treat unknown
    // values as snapshottable so a schema addition does not break managed-disk leases.
    if (osDisk?.diffDiskSettings?.option === "Local") {
      throw new Error(
        `azure ephemeral OS disk on vm ${vmName} cannot be snapshotted; ` +
          `use --mode archive or relaunch the lease with a managed Azure OS disk`,
      );
    }
    const sourceDiskID = osDisk?.managedDisk?.id;
    if (!sourceDiskID) {
      throw new Error(`azure os disk not found for vm ${vmName}`);
    }
    const location = vm.location || this.defaultLocation;
    const snapshot = await this.arm<AzureSnapshot>(
      "PUT",
      azureSnapshotPath(this.resourceGroup, name),
      API_VERSIONS.disks,
      {
        location,
        tags: {
          crabbox: "true",
          managed_by: "crabbox",
          ...(ownership
            ? {
                crabbox_checkpoint_id: ownership.checkpointID,
                crabbox_checkpoint_token: ownership.tokenHash,
                crabbox_checkpoint_lease: ownership.sourceLeaseID,
              }
            : {}),
        },
        properties: {
          creationData: {
            createOption: "Copy",
            sourceResourceId: sourceDiskID,
          },
        },
      },
      ownership ? { headers: { "if-none-match": "*" } } : undefined,
    );
    return azureSnapshotProviderImage(snapshot, name, location);
  }

  async getImage(name: string, kind?: string): Promise<ProviderImage> {
    if (kind === "azure-os-disk-snapshot") {
      return await this.getDiskSnapshot(name);
    }
    const imageName = azureResourceName(name);
    if (kind === "azure-managed-image") {
      const image = await this.arm<AzureManagedImage>(
        "GET",
        azureImagePath(this.resourceGroup, imageName),
        API_VERSIONS.compute,
      );
      return azureProviderImage(image, imageName, image.location || this.defaultLocation);
    }
    const image = await this.arm<AzureManagedImage>(
      "GET",
      azureImagePath(this.resourceGroup, imageName),
      API_VERSIONS.compute,
    ).catch((error) => {
      if (isNotFound(error)) return undefined;
      throw error;
    });
    if (!image) return await this.getDiskSnapshot(name);
    return azureProviderImage(image, imageName, image.location || this.defaultLocation);
  }

  async deleteImage(name: string, kind?: string): Promise<void> {
    if (kind === "azure-os-disk-snapshot") {
      await this.deleteDiskSnapshot(name);
      return;
    }
    const imageName = azureResourceName(name);
    if (kind === "azure-managed-image") {
      await this.arm(
        "DELETE",
        azureImagePath(this.resourceGroup, imageName),
        API_VERSIONS.compute,
      ).catch((error) => {
        if (isNotFound(error)) return undefined;
        throw error;
      });
      return;
    }
    const image = await this.arm(
      "DELETE",
      azureImagePath(this.resourceGroup, imageName),
      API_VERSIONS.compute,
    ).catch((error) => {
      if (isNotFound(error)) return "not-found";
      throw error;
    });
    if (image !== "not-found") return;
    await this.deleteDiskSnapshot(name);
  }

  private async getDiskSnapshot(name: string): Promise<ProviderImage> {
    const snapshot = await this.arm<AzureSnapshot>(
      "GET",
      azureSnapshotPath(this.resourceGroup, azureResourceName(name)),
      API_VERSIONS.disks,
    );
    return {
      ...azureSnapshotProviderImage(snapshot, azureResourceName(name), snapshot.location ?? ""),
      state: snapshot.properties?.provisioningState?.toLowerCase() || "unknown",
    };
  }

  private async deleteDiskSnapshot(name: string): Promise<void> {
    const snapshotName = azureResourceName(name);
    await this.arm(
      "DELETE",
      azureSnapshotPath(this.resourceGroup, snapshotName),
      API_VERSIONS.disks,
    ).catch((error) => {
      if (azureResourceNotFound(error, "snapshots", snapshotName)) return undefined;
      throw error;
    });
  }

  private async createDiskFromSnapshot(
    snapshotID: string,
    diskName: string,
    location: string,
    tags: Record<string, string>,
  ): Promise<string> {
    const sourceResourceId = snapshotID.startsWith("/subscriptions/")
      ? snapshotID
      : `/subscriptions/${this.subscription}${azureSnapshotPath(this.resourceGroup, snapshotID)}`;
    const disk = await this.arm<{ id?: string }>(
      "PUT",
      `/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${diskName}`,
      API_VERSIONS.disks,
      {
        location,
        tags,
        properties: {
          creationData: {
            createOption: "Copy",
            sourceResourceId,
          },
        },
      },
    );
    return (
      disk.id ??
      `/subscriptions/${this.subscription}/resourceGroups/${this.resourceGroup}/providers/Microsoft.Compute/disks/${diskName}`
    );
  }

  private async publicIP(name: string): Promise<string> {
    const deadline = Date.now() + 60_000;
    while (Date.now() < deadline) {
      // oxlint-disable-next-line eslint/no-await-in-loop -- public IP polling must wait between Azure reads.
      const pip = await this.arm<AzurePublicIP>(
        "GET",
        networkPath(this.resourceGroup, "publicIPAddresses", name),
        API_VERSIONS.network,
      );
      if (pip.properties?.ipAddress) return pip.properties.ipAddress;
      // oxlint-disable-next-line eslint/no-await-in-loop -- this delay is the polling interval.
      await sleep(2_000);
    }
    throw new Error(`timed out waiting for public ip: ${name}`);
  }

  private async arm<T>(
    method: string,
    path: string,
    apiVersion: string,
    body?: unknown,
    opts?: AzureARMOptions,
  ): Promise<T> {
    const token = await this.token();
    const url = `https://management.azure.com/subscriptions/${this.subscription}${path}?api-version=${apiVersion}`;
    const init: RequestInit = {
      method,
      headers: {
        authorization: `Bearer ${token}`,
        "content-type": "application/json",
        ...opts?.headers,
      },
    };
    if (body !== undefined) init.body = JSON.stringify(body);
    const response = await this.fetcher(url, init);
    if (!response.ok && response.status !== 201 && response.status !== 202) {
      const failure = new AzureHTTPError(method, path, response.status, await response.text());
      if (opts?.headers?.["if-none-match"] === "*" && response.status === 412) {
        Object.defineProperty(failure, "checkpointResourceMayExist", { value: false });
      }
      throw failure;
    }
    const initialText = await response.text();
    if (response.status === 201 || response.status === 202) {
      await this.awaitLRO(response, token, opts);
      if (method === "DELETE") return undefined as T;
      // 201 typically returns the resource in the initial body; 202 returns nothing,
      // so re-GET the resource to read its post-provision state.
      if (initialText) return JSON.parse(initialText) as T;
      const refetch = await this.fetcher(url, {
        headers: { authorization: `Bearer ${token}` },
      });
      if (!refetch.ok) {
        throw new Error(
          `azure ${method} ${path}: refetch http ${refetch.status}: ${await safeBody(refetch)}`,
        );
      }
      const refetchText = await refetch.text();
      return refetchText ? (JSON.parse(refetchText) as T) : (undefined as T);
    }
    if (response.status === 204) return undefined as T;
    return initialText ? (JSON.parse(initialText) as T) : (undefined as T);
  }

  private async supportsEphemeralOS(vmSize: string, location: string): Promise<boolean> {
    if (!this.ephemeralOSSupport) {
      try {
        this.ephemeralOSSupport = await this.loadEphemeralOSSupport(location);
      } catch {
        return azureSupportsEphemeralOS(vmSize);
      }
    }
    return this.ephemeralOSSupport.get(vmSize) ?? azureSupportsEphemeralOS(vmSize);
  }

  private async validateOSDiskMode(config: LeaseConfig, location: string): Promise<boolean> {
    const mode = normalizeAzureOSDiskMode(config.azureOSDisk);
    if (mode !== "ephemeral") return false;
    const supported = await this.supportsEphemeralOS(config.serverType, location);
    if (!supported) {
      throw new Error(
        `azureOSDisk=${mode} requires ephemeral OS disk support and at least 8 vCPUs; ${config.serverType} is not supported; choose a supported --type or use --azure-os-disk managed`,
      );
    }
    if (!azureFullCachingSeriesEligible(config.serverType)) {
      throw new Error(
        `azureOSDisk=${mode} requires at least 8 vCPUs and a supported Azure VM series (N/L/M/H, D/DC/E/Eb/EC v5-v7, or F v6-v7); ${config.serverType} is not supported; choose a supported --type or use --azure-os-disk managed`,
      );
    }
    return supported;
  }

  private async loadEphemeralOSSupport(location: string): Promise<Map<string, boolean>> {
    const token = await this.token();
    const url = new URL(
      `https://management.azure.com/subscriptions/${this.subscription}/providers/Microsoft.Compute/skus`,
    );
    url.searchParams.set("api-version", API_VERSIONS.compute);
    url.searchParams.set("$filter", `location eq '${location}'`);
    const response = await this.fetcher(url.toString(), {
      headers: { authorization: `Bearer ${token}` },
    });
    if (!response.ok) {
      throw new Error(
        `azure GET resource skus: http ${response.status}: ${await safeBody(response)}`,
      );
    }
    const json = (await response.json()) as { value?: AzureSKU[] };
    const support = new Map<string, boolean>();
    for (const sku of json.value ?? []) {
      if (!sku.name || sku.resourceType !== "virtualMachines") continue;
      support.set(sku.name, azureSKUCapabilityTrue(sku.capabilities, "EphemeralOSDiskSupported"));
    }
    return support;
  }

  private async awaitLRO(response: Response, token: string, opts?: AzureARMOptions): Promise<void> {
    const asyncOperationURL = response.headers.get("azure-asyncoperation");
    const asyncURL = asyncOperationURL ?? response.headers.get("location");
    if (!asyncURL) return;
    const pollInterval = (reply: Response) =>
      azureLROPollIntervalMS(reply.headers.get("retry-after"), opts?.pollIntervalMs);
    let interval = pollInterval(response);
    const timeoutMs = opts?.lroTimeoutMs;
    const lroTimeoutMs = timeoutMs && timeoutMs > 0 ? timeoutMs : 20 * 60_000;
    const deadline = Math.min(Date.now() + lroTimeoutMs, this.createDeadline ?? Infinity);
    for (;;) {
      const remainingMs = deadline - Date.now();
      if (remainingMs <= 0) break;
      // oxlint-disable-next-line eslint/no-await-in-loop -- LRO must wait between status reads.
      await sleep(Math.min(interval, remainingMs));
      if (Date.now() >= deadline) break;
      // oxlint-disable-next-line eslint/no-await-in-loop -- LRO polling is sequential.
      const poll = await this.fetcher(asyncURL, {
        headers: { authorization: `Bearer ${token}` },
      });
      if (!poll.ok) {
        // oxlint-disable-next-line eslint/no-await-in-loop -- only reached on error to format diagnostic.
        const detail = await safeBody(poll);
        throw new Error(`azure LRO poll: http ${poll.status}: ${detail}`);
      }
      // oxlint-disable-next-line eslint/no-await-in-loop -- reading the LRO status payload is part of polling.
      const text = await poll.text();
      interval = pollInterval(poll);
      const body = text
        ? (JSON.parse(text) as {
            status?: string;
            provisioningState?: string;
            properties?: { provisioningState?: string };
          })
        : {};
      const states = [body.status, body.provisioningState, body.properties?.provisioningState].map(
        (state) => state?.toLowerCase() ?? "",
      );
      const failure = states.find((state) => state === "failed" || state === "canceled");
      if (failure) {
        throw new Error(`azure LRO ${failure}: ${text}`);
      }
      // AsyncOperation requires a status document; Location completes by HTTP status.
      // Explicit nonterminal body states override a seemingly complete response.
      const completed =
        asyncOperationURL !== null
          ? states[0] === "succeeded"
          : poll.status === 200 || poll.status === 204;
      if (completed && states.every((state) => !state || state === "succeeded")) return;
      if (opts?.terminalResourceState) {
        // Azure can leave the extension LRO pending after the resource itself is terminal.
        // Match the direct CLI by accepting the resource state as the completion signal.
        // oxlint-disable-next-line eslint/no-await-in-loop -- resource state follows each pending LRO poll.
        const resourceState = await this.resourceProvisioningState(
          token,
          opts.terminalResourceState,
        );
        if (resourceState === "succeeded") return;
        if (resourceState === "failed" || resourceState === "canceled") {
          throw new Error(`azure resource reached ${resourceState}`);
        }
      }
    }
    if (this.createDeadline !== undefined && Date.now() >= this.createDeadline) {
      throw new Error("Azure provisioning deadline exceeded after 25m");
    }
    throw new Error(
      timeoutMs && timeoutMs > 0
        ? `azure long-running operation timed out after ${Math.round(timeoutMs / 1000)}s`
        : "azure long-running operation timed out",
    );
  }

  private async resourceProvisioningState(
    token: string,
    resource: { path: string; apiVersion: string },
  ): Promise<string> {
    const url = `https://management.azure.com/subscriptions/${this.subscription}${resource.path}?api-version=${resource.apiVersion}`;
    const response = await this.fetcher(url, {
      headers: { authorization: `Bearer ${token}` },
    });
    if (!response.ok) return "";
    const body = (await response.json()) as { properties?: { provisioningState?: string } };
    return body.properties?.provisioningState?.toLowerCase() ?? "";
  }

  private async token(): Promise<string> {
    const signal = this.requestSignal("token acquisition");
    return waitForProviderSignal(signal, () =>
      this.tokenCache.get(Date.now() + 30_000, () => this.loadToken()),
    );
  }

  private async loadToken(): Promise<ExpiringToken> {
    const body = new URLSearchParams({
      grant_type: "client_credentials",
      client_id: this.clientID,
      client_secret: this.secret,
      scope: "https://management.azure.com/.default",
    });
    const response = await this.fetcher(
      `https://login.microsoftonline.com/${this.tenant}/oauth2/v2.0/token`,
      {
        method: "POST",
        headers: { "content-type": "application/x-www-form-urlencoded" },
        body: body.toString(),
      },
    );
    if (!response.ok) {
      throw new Error(`azure token: http ${response.status}: ${await safeBody(response)}`);
    }
    const json = (await response.json()) as { access_token?: string; expires_in?: number };
    if (!json.access_token) throw new Error("azure token response missing access_token");
    return {
      token: json.access_token,
      expiresAt: Date.now() + (json.expires_in ?? 3600) * 1000,
    };
  }
}

export function azureWindowsBootstrapCommand(): string {
  return `powershell.exe -NoProfile -ExecutionPolicy Bypass -Command "$p=Join-Path $env:SystemDrive 'AzureData\\CustomData.bin'; $d=Join-Path $env:SystemDrive 'AzureData\\crabbox-bootstrap.ps1'; Copy-Item -Force $p $d; & powershell.exe -NoProfile -ExecutionPolicy Bypass -File $d"`;
}

export function azureRandomAdminPassword(): string {
  const bytes = new Uint8Array(18);
  crypto.getRandomValues(bytes);
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return `Cb1!${btoa(binary).slice(0, 18)}`;
}

function azureComputerName(vmName: string, leaseID: string, target: string): string {
  if (target !== "windows") return vmName;
  const suffix = (leaseID || vmName)
    .toLowerCase()
    .replace(/[^a-z0-9]/g, "")
    .slice(0, 12);
  return `cbx${suffix || "windows"}`;
}

function vmPath(rg: string, name: string): string {
  return `/resourceGroups/${rg}/providers/Microsoft.Compute/virtualMachines/${name}`;
}

function networkPath(rg: string, kind: string, name: string): string {
  return `/resourceGroups/${rg}/providers/Microsoft.Network/${kind}/${name}`;
}

export function azureImageReference(value: string):
  | { id: string }
  | {
      publisher: string;
      offer: string;
      sku: string;
      version: string;
    } {
  if (value.startsWith("/subscriptions/")) {
    return { id: value };
  }
  return parseImageRef(value);
}

function parseImageRef(value: string): {
  publisher: string;
  offer: string;
  sku: string;
  version: string;
} {
  const parts = value.split(":");
  if (parts.length !== 4) {
    throw new Error(`azure image must be Publisher:Offer:SKU:Version, got ${value}`);
  }
  return { publisher: parts[0]!, offer: parts[1]!, sku: parts[2]!, version: parts[3]! };
}

function azureImagePath(rg: string, name: string): string {
  return `/resourceGroups/${rg}/providers/Microsoft.Compute/images/${name}`;
}

function azureSnapshotPath(rg: string, name: string): string {
  return `/resourceGroups/${rg}/providers/Microsoft.Compute/snapshots/${name}`;
}

function azureResourceName(value: string): string {
  return value.slice(value.lastIndexOf("/") + 1);
}

function azureResourceSetCloudID(
  kind: AzureLeaseResource["kind"],
  name: string | undefined,
): string | undefined {
  const suffix =
    kind === "networkInterfaces"
      ? "-nic"
      : kind === "publicIPAddresses"
        ? "-pip"
        : kind === "disks"
          ? "-osdisk"
          : "";
  const resourceName = name?.trim() ?? "";
  if (!resourceName) {
    return undefined;
  }
  if (!suffix) {
    return resourceName;
  }
  return resourceName.endsWith(suffix)
    ? resourceName.slice(0, -suffix.length) || undefined
    : undefined;
}

function azureRecoveryCloudID(
  kind: AzureLeaseResource["kind"],
  name: string | undefined,
  leaseID: string,
): string {
  const cloudID = azureResourceSetCloudID(kind, name);
  if (!cloudID) {
    throw new Error(
      `refusing to recover Azure lease ${leaseID}: invalid ${kind} resource identity`,
    );
  }
  return cloudID;
}

const azureReconciliationLabelKeys = [
  "crabbox",
  "created_by",
  "lease",
  "owner",
  "provider",
  "provider_key",
  "slug",
  "keep",
  "created_at",
  "expires_at",
] as const;

function azureLeaseResources(inventory: AzureLeaseResourceInventory): AzureLeaseResource[] {
  return [
    ...inventory.vms.map((resource) => ({ kind: "virtualMachines" as const, resource })),
    ...inventory.nics.map((resource) => ({ kind: "networkInterfaces" as const, resource })),
    ...inventory.pips.map((resource) => ({ kind: "publicIPAddresses" as const, resource })),
    ...inventory.disks.map((resource) => ({ kind: "disks" as const, resource })),
  ];
}

function azureReconciliationLabelIdentity(resource: AzureLeaseResource["resource"]): string {
  const labels = azureLabelsFromTags(resource.tags ?? {});
  return JSON.stringify(
    Object.fromEntries(azureReconciliationLabelKeys.map((key) => [key, labels[key] ?? ""])),
  );
}

function azureReconciliationImmutableIdentity(candidate: AzureLeaseResource): string {
  if (candidate.kind === "virtualMachines") {
    return candidate.resource.properties?.vmId ?? "";
  }
  if (candidate.kind === "networkInterfaces") {
    return candidate.resource.properties?.resourceGuid ?? "";
  }
  if (candidate.kind === "publicIPAddresses") {
    return candidate.resource.properties?.resourceGuid ?? "";
  }
  return candidate.resource.properties?.uniqueId ?? "";
}

function azureReconciliationMemberHasStableIdentity(candidate: AzureLeaseResource): boolean {
  const resourceID = candidate.resource.id?.trim();
  const resourceName = candidate.resource.name?.trim();
  const immutableIdentity = azureReconciliationImmutableIdentity(candidate).trim();
  const location = candidate.resource.location?.trim();
  return Boolean(
    resourceID &&
    resourceName &&
    azureResourceName(resourceID).toLowerCase() === resourceName.toLowerCase() &&
    immutableIdentity &&
    location,
  );
}

function azureResourceIDsEqual(left: string | undefined, right: string | undefined): boolean {
  const normalizedLeft = azureNormalizedResourceID(left);
  const normalizedRight = azureNormalizedResourceID(right);
  return Boolean(normalizedLeft && normalizedRight && normalizedLeft === normalizedRight);
}

function azureDiskAttachmentIDs(disk: AzureDisk): string[] {
  return [
    ...new Set(
      [...(disk.managedBy ? [disk.managedBy] : []), ...(disk.managedByExtended ?? [])].map(
        (attachment) => attachment.trim().toLowerCase(),
      ),
    ),
  ].toSorted();
}

export function azureDiskAttachmentsMatchVM(
  disk: AzureDisk,
  expectedVMID: string,
  requireAttachment = false,
): boolean {
  const attachments = [
    ...(disk.managedBy ? [disk.managedBy] : []),
    ...(disk.managedByExtended ?? []),
  ];
  return (
    (!requireAttachment || attachments.length > 0) &&
    attachments.every((attachment) => azureResourceIDsEqual(attachment, expectedVMID))
  );
}

export function azureVMReferencesOnlyNIC(vm: AzureVM, expectedNICID: string): boolean {
  return (vm.properties?.networkProfile?.networkInterfaces ?? []).every((networkInterface) =>
    azureResourceIDsEqual(networkInterface.id, expectedNICID),
  );
}

export function azureVMHasDataDisks(vm: AzureVM): boolean {
  return (vm.properties?.storageProfile?.dataDisks ?? []).length > 0;
}

function azureVMUsesEphemeralOSDisk(vm: AzureVM | undefined): boolean {
  return (
    vm?.properties?.storageProfile?.osDisk?.diffDiskSettings?.option?.trim().toLowerCase() ===
    "local"
  );
}

function azureDeleteOptionIsSafe(value: string | undefined): boolean {
  const normalized = value?.trim().toLowerCase();
  return !normalized || normalized === "detach";
}

export function azureVMHasCascadeDelete(vm: AzureVM): boolean {
  const osDisk = vm.properties?.storageProfile?.osDisk;
  if (!azureVMUsesEphemeralOSDisk(vm) && !azureDeleteOptionIsSafe(osDisk?.deleteOption)) {
    return true;
  }
  return (vm.properties?.networkProfile?.networkInterfaces ?? []).some(
    (networkInterface) =>
      !azureDeleteOptionIsSafe(
        networkInterface.deleteOption ?? networkInterface.properties?.deleteOption,
      ),
  );
}

export function azureNICHasCascadeDelete(nic: AzureNIC): boolean {
  return (nic.properties?.ipConfigurations ?? []).some(
    (configuration) =>
      !azureDeleteOptionIsSafe(configuration.properties?.publicIPAddress?.deleteOption),
  );
}

function azureResourceReferenceIdentity(
  reference: AzureResourceReference | null | undefined,
  label: string,
): string {
  return azureNormalizedResourceID(reference?.id) || `${label}:attached`;
}

function azureResourceReferenceListIdentity(
  references: AzureResourceReference[] | undefined,
  label: string,
): string[] {
  return (references ?? [])
    .map((reference, index) => azureResourceReferenceIdentity(reference, `${label}:${index}`))
    .toSorted();
}

function azureNICServiceAssociationTopology(nic: AzureNIC): Record<string, string[]> {
  const properties = nic.properties;
  const ipConfigurations = properties?.ipConfigurations ?? [];
  return {
    privateEndpointIDs: properties?.privateEndpoint
      ? [azureResourceReferenceIdentity(properties.privateEndpoint, "privateEndpoint")]
      : [],
    privateLinkServiceIDs: properties?.privateLinkService
      ? [azureResourceReferenceIdentity(properties.privateLinkService, "privateLinkService")]
      : [],
    hostedWorkloadIDs: (properties?.hostedWorkloads ?? [])
      .map((workload, index) => workload.trim().toLowerCase() || `hostedWorkload:${index}`)
      .toSorted(),
    tapConfigurationIDs: azureResourceReferenceListIdentity(
      properties?.tapConfigurations,
      "tapConfiguration",
    ),
    loadBalancerBackendAddressPoolIDs: ipConfigurations
      .flatMap((configuration) =>
        azureResourceReferenceListIdentity(
          configuration.properties?.loadBalancerBackendAddressPools,
          "loadBalancerBackendAddressPool",
        ),
      )
      .toSorted(),
    applicationGatewayBackendAddressPoolIDs: ipConfigurations
      .flatMap((configuration) =>
        azureResourceReferenceListIdentity(
          configuration.properties?.applicationGatewayBackendAddressPools,
          "applicationGatewayBackendAddressPool",
        ),
      )
      .toSorted(),
    applicationSecurityGroupIDs: ipConfigurations
      .flatMap((configuration) =>
        azureResourceReferenceListIdentity(
          configuration.properties?.applicationSecurityGroups,
          "applicationSecurityGroup",
        ),
      )
      .toSorted(),
    loadBalancerInboundNatRuleIDs: ipConfigurations
      .flatMap((configuration) =>
        azureResourceReferenceListIdentity(
          configuration.properties?.loadBalancerInboundNatRules,
          "loadBalancerInboundNatRule",
        ),
      )
      .toSorted(),
    privateLinkConnectionIDs: ipConfigurations
      .flatMap((configuration, index) =>
        configuration.properties?.privateLinkConnectionProperties
          ? [`privateLinkConnection:${index}:attached`]
          : [],
      )
      .toSorted(),
    virtualNetworkTapIDs: ipConfigurations
      .flatMap((configuration) =>
        azureResourceReferenceListIdentity(
          configuration.properties?.virtualNetworkTaps,
          "virtualNetworkTap",
        ),
      )
      .toSorted(),
    gatewayLoadBalancerIDs: ipConfigurations
      .flatMap((configuration, index) =>
        configuration.properties?.gatewayLoadBalancer
          ? [
              azureResourceReferenceIdentity(
                configuration.properties.gatewayLoadBalancer,
                `gatewayLoadBalancer:${index}`,
              ),
            ]
          : [],
      )
      .toSorted(),
  };
}

export function azureNICHasDisqualifyingServiceAssociation(nic: AzureNIC): boolean {
  return Object.values(azureNICServiceAssociationTopology(nic)).some(
    (associations) => associations.length > 0,
  );
}

export function azureNICReferencesOnlyPIP(
  nic: AzureNIC,
  expectedPIPID: string,
  canonicalPIPPresent: boolean,
): boolean {
  if (azureNICHasDisqualifyingServiceAssociation(nic)) return false;
  const publicIPReferences = (nic.properties?.ipConfigurations ?? []).flatMap((configuration) => {
    const publicIPAddress = configuration.properties?.publicIPAddress;
    return publicIPAddress ? [publicIPAddress.id] : [];
  });
  return (
    (canonicalPIPPresent || publicIPReferences.length === 0) &&
    publicIPReferences.every((id) => azureResourceIDsEqual(id, expectedPIPID))
  );
}

export function azurePublicIPAttachmentMatchesNIC(
  pip: AzurePublicIP,
  nic: AzureNIC | undefined,
  expectedPIPID: string | undefined,
  expectedNICID?: string,
  allowMissingNIC = false,
): boolean {
  if (
    pip.properties?.natGateway ||
    pip.properties?.linkedPublicIPAddress ||
    pip.properties?.servicePublicIPAddress
  ) {
    return false;
  }
  const ipConfiguration = pip.properties?.ipConfiguration;
  if (!ipConfiguration) {
    return true;
  }
  if (!nic && allowMissingNIC) {
    const normalizedIPConfigurationID = azureNormalizedResourceID(ipConfiguration.id);
    const normalizedNICID = azureNormalizedResourceID(expectedNICID);
    return Boolean(
      normalizedIPConfigurationID &&
      normalizedNICID &&
      normalizedIPConfigurationID.startsWith(`${normalizedNICID}/`),
    );
  }
  return Boolean(
    nic &&
    expectedPIPID &&
    (nic.properties?.ipConfigurations ?? []).some(
      (configuration) =>
        azureResourceIDsEqual(configuration.id, ipConfiguration.id) &&
        azureResourceIDsEqual(configuration.properties?.publicIPAddress?.id, expectedPIPID),
    ),
  );
}

function azureReconciliationTopologyConsistent(set: AzureReconciliationResourceSet): boolean {
  if (!set.nic || !set.pip || !set.disk) {
    return false;
  }
  const nicVirtualMachine = set.nic?.properties?.virtualMachine;
  if (
    nicVirtualMachine &&
    (!set.vm || !azureResourceIDsEqual(nicVirtualMachine.id, set.canonicalVMID))
  ) {
    return false;
  }
  if (set.vm && !azureResourceIDsEqual(set.vm.id, set.canonicalVMID)) {
    return false;
  }
  if (set.vm && azureVMHasDataDisks(set.vm)) {
    return false;
  }
  if (set.vm && azureVMHasCascadeDelete(set.vm)) {
    return false;
  }
  if (set.nic && azureNICHasCascadeDelete(set.nic)) {
    return false;
  }
  if (set.vm && !azureVMReferencesOnlyNIC(set.vm, set.canonicalNICID)) {
    return false;
  }
  if (set.vm && !set.nic) {
    return false;
  }
  if (
    set.vm &&
    set.nic &&
    !(set.vm.properties?.networkProfile?.networkInterfaces ?? []).some((networkInterface) =>
      azureResourceIDsEqual(networkInterface.id, set.canonicalNICID),
    )
  ) {
    return false;
  }
  if (set.nic && !azureNICReferencesOnlyPIP(set.nic, set.canonicalPIPID, Boolean(set.pip))) {
    return false;
  }
  if (
    set.nic &&
    set.pip &&
    !(set.nic.properties?.ipConfigurations ?? []).some((configuration) =>
      azureResourceIDsEqual(configuration.properties?.publicIPAddress?.id, set.canonicalPIPID),
    )
  ) {
    return false;
  }
  if (set.pip && !azurePublicIPAttachmentMatchesNIC(set.pip, set.nic, set.canonicalPIPID)) {
    return false;
  }
  if (set.disk && !azureDiskAttachmentsMatchVM(set.disk, set.canonicalVMID, Boolean(set.vm))) {
    return false;
  }
  if (
    set.vm &&
    set.disk &&
    (!azureResourceIDsEqual(
      set.vm.properties?.storageProfile?.osDisk?.managedDisk?.id,
      set.disk.id,
    ) ||
      !azureDiskAttachmentsMatchVM(set.disk, set.canonicalVMID, true))
  ) {
    return false;
  }
  return true;
}

function azureReconciliationTopologyIdentity(
  candidate: AzureLeaseResource,
): Record<string, string | string[]> {
  if (candidate.kind === "virtualMachines") {
    return {
      managedDiskID:
        candidate.resource.properties?.storageProfile?.osDisk?.managedDisk?.id?.toLowerCase() ?? "",
      osDiskDiffOption:
        candidate.resource.properties?.storageProfile?.osDisk?.diffDiskSettings?.option
          ?.trim()
          .toLowerCase() ?? "",
      osDiskDeleteOption:
        candidate.resource.properties?.storageProfile?.osDisk?.deleteOption?.trim().toLowerCase() ??
        "",
      dataDiskIDs: (candidate.resource.properties?.storageProfile?.dataDisks ?? [])
        .map(
          (disk, index) =>
            azureNormalizedResourceID(disk.managedDisk?.id) || `dataDisk:${index}:attached`,
        )
        .toSorted(),
      dataDiskDeleteOptions: (candidate.resource.properties?.storageProfile?.dataDisks ?? [])
        .map((disk, index) => `${index}:${disk.deleteOption?.trim().toLowerCase() || "default"}`)
        .toSorted(),
      networkInterfaceIDs: (candidate.resource.properties?.networkProfile?.networkInterfaces ?? [])
        .flatMap((networkInterface) =>
          networkInterface.id ? [networkInterface.id.toLowerCase()] : [],
        )
        .toSorted(),
      networkInterfaceDeleteOptions: (
        candidate.resource.properties?.networkProfile?.networkInterfaces ?? []
      )
        .flatMap((networkInterface, index) => {
          const value = (networkInterface.deleteOption ?? networkInterface.properties?.deleteOption)
            ?.trim()
            .toLowerCase();
          return value ? [`${index}:${value}`] : [];
        })
        .toSorted(),
    };
  }
  if (candidate.kind === "networkInterfaces") {
    return {
      virtualMachineID: candidate.resource.properties?.virtualMachine?.id?.toLowerCase() ?? "",
      publicIPIDs: (candidate.resource.properties?.ipConfigurations ?? [])
        .flatMap((configuration) => {
          const id = configuration.properties?.publicIPAddress?.id;
          return id ? [id.toLowerCase()] : [];
        })
        .toSorted(),
      publicIPDeleteOptions: (candidate.resource.properties?.ipConfigurations ?? [])
        .flatMap((configuration, index) => {
          const value = configuration.properties?.publicIPAddress?.deleteOption
            ?.trim()
            .toLowerCase();
          return value ? [`${index}:${value}`] : [];
        })
        .toSorted(),
      ...azureNICServiceAssociationTopology(candidate.resource),
    };
  }
  if (candidate.kind === "publicIPAddresses") {
    return {
      ipConfigurationID: candidate.resource.properties?.ipConfiguration?.id?.toLowerCase() ?? "",
      natGatewayID: candidate.resource.properties?.natGateway?.id?.toLowerCase() ?? "",
      linkedPublicIPAddressID:
        candidate.resource.properties?.linkedPublicIPAddress?.id?.toLowerCase() ?? "",
      servicePublicIPAddressID:
        candidate.resource.properties?.servicePublicIPAddress?.id?.toLowerCase() ?? "",
    };
  }
  if (candidate.kind === "disks") {
    return {
      managedBy: candidate.resource.managedBy?.toLowerCase() ?? "",
      managedByExtended: azureDiskAttachmentIDs(candidate.resource),
    };
  }
  return {};
}

interface AzureReconciliationIdentityEntry {
  kind: AzureLeaseResource["kind"];
  id: string;
  immutableID: string;
  location: string;
  topology: Record<string, string | string[]>;
  labels?: string;
}

function azureReconciliationIdentityEntries(
  resources: AzureLeaseResource[],
  includeLabels: boolean,
): AzureReconciliationIdentityEntry[] {
  return resources.map((candidate) => {
    const entry: AzureReconciliationIdentityEntry = {
      kind: candidate.kind,
      id: (candidate.resource.id ?? candidate.resource.name ?? "").toLowerCase(),
      immutableID: azureReconciliationImmutableIdentity(candidate),
      location: candidate.resource.location?.trim().toLowerCase() ?? "",
      topology: azureReconciliationTopologyIdentity(candidate),
    };
    if (includeLabels) {
      entry.labels = azureReconciliationLabelIdentity(candidate.resource);
    }
    return entry;
  });
}

export function azureReconciliationResourceIdentity(resources: AzureLeaseResource[]): string {
  return JSON.stringify(azureReconciliationIdentityEntries(resources, true));
}

function azureStableResourceIdentity(resources: AzureLeaseResource[]): string {
  return JSON.stringify(azureReconciliationIdentityEntries(resources, false));
}

function azureStableResourceIdentityEntries(value: string): AzureReconciliationIdentityEntry[] {
  const parsed: unknown = JSON.parse(value);
  if (!Array.isArray(parsed)) {
    throw new Error("Azure reconciliation resource identity must be an array");
  }
  const kinds = new Set<AzureLeaseResource["kind"]>();
  return parsed.map((entry): AzureReconciliationIdentityEntry => {
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) {
      throw new Error("Azure reconciliation resource identity member is invalid");
    }
    const member = entry as Record<string, unknown>;
    const kind = member["kind"];
    if (
      kind !== "virtualMachines" &&
      kind !== "networkInterfaces" &&
      kind !== "publicIPAddresses" &&
      kind !== "disks"
    ) {
      throw new Error("Azure reconciliation resource identity kind is invalid");
    }
    if (kinds.has(kind)) {
      throw new Error("Azure reconciliation resource identity has duplicate members");
    }
    const id = member["id"];
    const immutableID = member["immutableID"];
    const location = member["location"];
    const topology = member["topology"];
    const labels = member["labels"];
    if (
      typeof id !== "string" ||
      typeof immutableID !== "string" ||
      typeof location !== "string" ||
      (labels !== undefined && typeof labels !== "string") ||
      !topology ||
      typeof topology !== "object" ||
      Array.isArray(topology) ||
      !Object.values(topology).every(
        (topologyValue) =>
          typeof topologyValue === "string" ||
          (Array.isArray(topologyValue) && topologyValue.every((item) => typeof item === "string")),
      )
    ) {
      throw new Error("Azure reconciliation resource identity member is incomplete");
    }
    kinds.add(kind);
    return {
      kind,
      id,
      immutableID,
      location,
      topology: topology as Record<string, string | string[]>,
      ...(typeof labels === "string" ? { labels } : {}),
    };
  });
}

function azureStableResourceIdentityFromObserved(resourceIdentity: string): string {
  const entries = azureStableResourceIdentityEntries(resourceIdentity);
  if (
    entries.some((entry) => !entry.id.trim() || !entry.immutableID.trim() || !entry.location.trim())
  ) {
    throw new Error("Azure reconciliation resource identity is not stable");
  }
  return JSON.stringify(entries.map(({ labels: _labels, ...entry }) => entry));
}

function azureStableTopologyReferenceEntry(
  reference: string,
  entries: AzureReconciliationIdentityEntry[],
): AzureReconciliationIdentityEntry | undefined {
  const normalizedReference = azureNormalizedResourceID(reference);
  if (!normalizedReference) return undefined;
  return entries.find((entry) => {
    const normalizedID = azureNormalizedResourceID(entry.id);
    return Boolean(
      normalizedID &&
      (normalizedReference === normalizedID || normalizedReference.startsWith(`${normalizedID}/`)),
    );
  });
}

function azureStableTopologyMatches(
  expected: AzureReconciliationIdentityEntry,
  current: AzureReconciliationIdentityEntry,
  expectedEntries: AzureReconciliationIdentityEntry[],
  currentKinds: Set<AzureLeaseResource["kind"]>,
): boolean {
  const keys = new Set([...Object.keys(expected.topology), ...Object.keys(current.topology)]);
  for (const key of keys) {
    const expectedValue = expected.topology[key];
    const currentValue = current.topology[key];
    if (
      (expectedValue === undefined &&
        (currentValue === "" || (Array.isArray(currentValue) && currentValue.length === 0))) ||
      (currentValue === undefined &&
        (expectedValue === "" || (Array.isArray(expectedValue) && expectedValue.length === 0)))
    ) {
      continue;
    }
    if (Array.isArray(expectedValue) && Array.isArray(currentValue)) {
      const observedExpectedReferences = expectedValue.map(azureNormalizedResourceID);
      const expectedReferences = observedExpectedReferences
        .filter((reference) => {
          const entry = azureStableTopologyReferenceEntry(reference, expectedEntries);
          return !entry || currentKinds.has(entry.kind);
        })
        .toSorted();
      const expectedReferenceSet = new Set(observedExpectedReferences);
      const currentReferences = currentValue
        .map(azureNormalizedResourceID)
        .filter((reference) => {
          const entry = azureStableTopologyReferenceEntry(reference, expectedEntries);
          return !entry || currentKinds.has(entry.kind) || !expectedReferenceSet.has(reference);
        })
        .toSorted();
      if (JSON.stringify(expectedReferences) !== JSON.stringify(currentReferences)) {
        return false;
      }
      continue;
    }
    if (typeof expectedValue !== "string" || typeof currentValue !== "string") {
      return false;
    }
    const expectedReference = azureNormalizedResourceID(expectedValue);
    const currentReference = azureNormalizedResourceID(currentValue);
    if (expectedReference === currentReference) continue;
    const expectedEntry = azureStableTopologyReferenceEntry(expectedReference, expectedEntries);
    if (
      currentReference ||
      !expectedReference ||
      !expectedEntry ||
      currentKinds.has(expectedEntry.kind)
    ) {
      return false;
    }
  }
  return true;
}

function azureStableNormalizedTopology(
  topology: Record<string, string | string[]>,
): Record<string, string | string[]> {
  return Object.fromEntries(
    Object.entries(topology)
      .filter(([, value]) => value !== "" && (!Array.isArray(value) || value.length > 0))
      .toSorted(([leftKey], [rightKey]) => leftKey.localeCompare(rightKey)),
  );
}

function azureStableIdentityEntryExactlyMatches(
  left: AzureReconciliationIdentityEntry,
  right: AzureReconciliationIdentityEntry,
): boolean {
  return (
    left.kind === right.kind &&
    left.id === right.id &&
    left.immutableID === right.immutableID &&
    left.location === right.location &&
    JSON.stringify(azureStableNormalizedTopology(left.topology)) ===
      JSON.stringify(azureStableNormalizedTopology(right.topology))
  );
}

function azureStableIdentityEntryMatchesDeletedResource(
  expected: AzureReconciliationIdentityEntry,
  deleted: AzureReconciliationIdentityEntry,
  expectedEntries: AzureReconciliationIdentityEntry[],
  survivingKinds: Set<AzureLeaseResource["kind"]>,
): boolean {
  return (
    expected.kind === deleted.kind &&
    expected.id === deleted.id &&
    expected.immutableID === deleted.immutableID &&
    expected.location === deleted.location &&
    azureStableTopologyMatches(expected, deleted, expectedEntries, survivingKinds)
  );
}

const azureOwnedDeleteResourceKind: Record<
  keyof AzureOwnedDeleteResources,
  AzureLeaseResource["kind"]
> = {
  vm: "virtualMachines",
  nic: "networkInterfaces",
  pip: "publicIPAddresses",
  disk: "disks",
};

function azureCleanupIdentityView(value: string): AzureReconciliationIdentityEntry[] {
  return azureStableResourceIdentityEntries(value).map(({ labels: _labels, ...entry }) => entry);
}

function azureRecoveryAuditBoundToLease(
  audit: AzureCleanupRecoveryAudit,
  lease: OwnedDeleteLease,
  scope: string,
): boolean {
  return (
    audit.version === 1 &&
    audit.basis === "operator-confirmed-public-ip-absence" &&
    audit.leaseID === lease.id &&
    audit.slug === (lease.slug ?? "") &&
    audit.owner === lease.owner &&
    audit.cloudID === lease.cloudID &&
    audit.providerScope === scope &&
    typeof audit.actor === "string" &&
    Boolean(audit.actor.trim()) &&
    audit.actor.length <= 256 &&
    typeof audit.confirmedAt === "string" &&
    Number.isFinite(Date.parse(audit.confirmedAt)) &&
    typeof audit.claimFingerprint === "string" &&
    /^[a-f0-9]{64}$/.test(audit.claimFingerprint)
  );
}

function azureCleanupRecoveryAuditView(
  audit: AzureCleanupRecoveryAudit,
): AzureCleanupRecoveryAudit {
  return {
    version: audit.version,
    basis: audit.basis,
    leaseID: audit.leaseID,
    slug: audit.slug,
    owner: audit.owner,
    cloudID: audit.cloudID,
    providerScope: audit.providerScope,
    actor: audit.actor,
    confirmedAt: audit.confirmedAt,
    claimFingerprint: audit.claimFingerprint,
    originalStableResourceIdentity: azureCleanupIdentityView(
      JSON.stringify(audit.originalStableResourceIdentity),
    ),
    previousDeletedStableResourceIdentity: azureCleanupIdentityView(
      JSON.stringify(audit.previousDeletedStableResourceIdentity),
    ),
    acknowledgedMissingResourceIdentity: azureCleanupIdentityView(
      JSON.stringify([audit.acknowledgedMissingResourceIdentity]),
    )[0]!,
    remainingDiskIdentity: azureCleanupIdentityView(
      JSON.stringify([audit.remainingDiskIdentity]),
    )[0]!,
  };
}

function azureRecoveryDiskDetached(entry: AzureReconciliationIdentityEntry): boolean {
  return (
    entry.kind === "disks" &&
    (entry.topology["managedBy"] === undefined || entry.topology["managedBy"] === "") &&
    (entry.topology["managedByExtended"] === undefined ||
      (Array.isArray(entry.topology["managedByExtended"]) &&
        entry.topology["managedByExtended"].length === 0))
  );
}

// Keep operator-acknowledged absence separate from successful DELETE receipts.
function azureEffectiveCleanupProgress(claim?: AzureOwnedDeleteClaim): string | undefined {
  if (!claim?.recovery) return claim?.deletedStableResourceIdentity;
  const deleted = azureStableResourceIdentityEntries(claim.deletedStableResourceIdentity ?? "[]");
  const acknowledged = claim.recovery.acknowledgedMissingResourceIdentity;
  if (deleted.some((entry) => entry.kind === acknowledged.kind)) {
    throw new Error("Azure cleanup recovery duplicates deletion evidence");
  }
  const order = Object.values(azureOwnedDeleteResourceKind);
  return JSON.stringify(
    [...deleted, acknowledged].toSorted(
      (left, right) => order.indexOf(left.kind) - order.indexOf(right.kind),
    ),
  );
}

function azureCleanupRecoveryValid(claim: AzureOwnedDeleteClaim): boolean {
  if (claim.version !== 3) return claim.recovery === undefined;
  try {
    const audit = claim.recovery;
    if (
      !audit ||
      audit.version !== 1 ||
      audit.basis !== "operator-confirmed-public-ip-absence" ||
      audit.leaseID !== claim.leaseID ||
      audit.slug !== claim.slug ||
      audit.owner !== claim.owner ||
      audit.cloudID !== claim.cloudID ||
      audit.providerScope !== claim.providerScope ||
      typeof audit.actor !== "string" ||
      !audit.actor.trim() ||
      audit.actor.length > 256 ||
      !Number.isFinite(Date.parse(audit.confirmedAt)) ||
      !/^[a-f0-9]{64}$/.test(audit.claimFingerprint) ||
      claim.preparing ||
      claim.pendingDeletion ||
      claim.partialStableResourceIdentity ||
      claim.resourceIdentity ||
      !claim.stableResourceIdentity ||
      !claim.deletedStableResourceIdentity
    )
      return false;
    const stable = azureCleanupIdentityView(claim.stableResourceIdentity);
    const deleted = azureStableResourceIdentityEntries(claim.deletedStableResourceIdentity);
    const before = azureStableResourceIdentityEntries(
      JSON.stringify(audit.previousDeletedStableResourceIdentity),
    );
    if (
      stable.length !== 4 ||
      stable.some(
        (entry, index) =>
          entry.kind !== Object.values(azureOwnedDeleteResourceKind)[index] ||
          !entry.id ||
          !entry.immutableID ||
          !entry.location,
      ) ||
      JSON.stringify(stable) !==
        JSON.stringify(
          azureCleanupIdentityView(JSON.stringify(audit.originalStableResourceIdentity)),
        ) ||
      before.length !== 2 ||
      before[0]?.kind !== "virtualMachines" ||
      before[1]?.kind !== "networkInterfaces" ||
      deleted.length < 2 ||
      deleted.length > 3 ||
      !before.every((entry, index) =>
        azureStableIdentityEntryExactlyMatches(entry, deleted[index]!),
      ) ||
      (deleted.length === 3 && deleted[2]?.kind !== "disks") ||
      !azureStableResourceIdentityDeletionProgressValid(
        claim.stableResourceIdentity,
        undefined,
        JSON.stringify(before),
      ) ||
      !azureStableIdentityEntryExactlyMatches(
        stable[2]!,
        audit.acknowledgedMissingResourceIdentity,
      ) ||
      !azureRecoveryDiskDetached(audit.remainingDiskIdentity)
    )
      return false;
    const initialProgress = JSON.stringify([...before, audit.acknowledgedMissingResourceIdentity]);
    return (
      azureStableResourceIdentityMatches(
        claim.stableResourceIdentity,
        JSON.stringify([audit.remainingDiskIdentity]),
        initialProgress,
      ) &&
      azureStableResourceIdentityDeletionProgressValid(
        claim.stableResourceIdentity,
        undefined,
        azureEffectiveCleanupProgress(claim),
      )
    );
  } catch {
    return false;
  }
}

function azureOwnedDeleteClaimsShareSequence(
  left: AzureOwnedDeleteClaim,
  right: AzureOwnedDeleteClaim,
): boolean {
  return (
    left.version === right.version &&
    left.provider === right.provider &&
    left.leaseID === right.leaseID &&
    left.slug === right.slug &&
    left.owner === right.owner &&
    left.cloudID === right.cloudID &&
    left.providerScope === right.providerScope &&
    left.preparing === right.preparing &&
    left.completed === right.completed &&
    JSON.stringify(left.pendingDeletion) === JSON.stringify(right.pendingDeletion) &&
    left.canonicalVMID === right.canonicalVMID &&
    left.canonicalNICID === right.canonicalNICID &&
    left.resourceIdentity === right.resourceIdentity &&
    left.stableResourceIdentity === right.stableResourceIdentity &&
    left.partialStableResourceIdentity === right.partialStableResourceIdentity &&
    JSON.stringify(left.disk) === JSON.stringify(right.disk) &&
    JSON.stringify(left.recovery) === JSON.stringify(right.recovery)
  );
}

function azureMergeDeletedStableResourceIdentity(
  left: string | undefined,
  right: string | undefined,
): string | undefined {
  if (!left) return right;
  if (!right) return left;
  const leftEntries = azureStableResourceIdentityEntries(left);
  const rightEntries = azureStableResourceIdentityEntries(right);
  const [shorter, longer] =
    leftEntries.length <= rightEntries.length
      ? [leftEntries, rightEntries]
      : [rightEntries, leftEntries];
  if (
    !shorter.every((entry, index) => azureStableIdentityEntryExactlyMatches(entry, longer[index]!))
  ) {
    throw new Error("Azure cleanup progress branches conflict");
  }
  return JSON.stringify(longer);
}

function azureStableResourceIdentityWithDeletedMember(
  deleted: string | undefined,
  current: string,
  kind: keyof AzureOwnedDeleteResources,
): string {
  const resourceKind = azureOwnedDeleteResourceKind[kind];
  const currentEntry = azureStableResourceIdentityEntries(current).find(
    (entry) => entry.kind === resourceKind,
  );
  if (!currentEntry) {
    throw new Error(`Azure cleanup progress is missing the deleted ${resourceKind} identity`);
  }
  const deletedEntries = deleted ? azureStableResourceIdentityEntries(deleted) : [];
  const previous = deletedEntries.find((entry) => entry.kind === resourceKind);
  if (previous) {
    if (!azureStableIdentityEntryExactlyMatches(previous, currentEntry)) {
      throw new Error(`Azure cleanup progress changed the deleted ${resourceKind} identity`);
    }
    return JSON.stringify(deletedEntries);
  }
  return JSON.stringify([...deletedEntries, currentEntry]);
}

function azureStableResourceIdentityDeletionProgressValid(
  stable: string | undefined,
  partial: string | undefined,
  deleted: string | undefined,
): boolean {
  if (!deleted) return true;
  if (!stable && !partial) return false;
  try {
    const stableEntries = stable ? azureStableResourceIdentityEntries(stable) : [];
    const partialEntries = partial ? azureStableResourceIdentityEntries(partial) : [];
    const deletedEntries = azureStableResourceIdentityEntries(deleted);
    const expectedEntries = [...stableEntries, ...partialEntries];
    const expectedKinds = Object.values(azureOwnedDeleteResourceKind).filter((kind) =>
      expectedEntries.some((entry) => entry.kind === kind),
    );
    if (deletedEntries.length > expectedKinds.length) return false;
    return deletedEntries.every((entry, index) => {
      if (entry.kind !== expectedKinds[index]) return false;
      const survivingKinds = new Set(expectedKinds.slice(index));
      return expectedEntries.some((expected) =>
        azureStableIdentityEntryMatchesDeletedResource(
          expected,
          entry,
          expectedEntries,
          survivingKinds,
        ),
      );
    });
  } catch {
    return false;
  }
}

function azureStableResourceIdentityMatches(
  expected: string,
  current: string,
  deleted?: string,
): boolean {
  try {
    const expectedEntries = azureStableResourceIdentityEntries(expected);
    const currentEntries = azureStableResourceIdentityEntries(current);
    const deletedEntries = deleted ? azureStableResourceIdentityEntries(deleted) : [];
    const expectedByKind = new Map(expectedEntries.map((entry) => [entry.kind, entry]));
    const currentByKind = new Map(currentEntries.map((entry) => [entry.kind, entry]));
    const deletedByKind = new Map(deletedEntries.map((entry) => [entry.kind, entry]));
    const currentKinds = new Set(currentEntries.map((entry) => entry.kind));
    return (
      currentEntries.every((entry) => {
        if (deletedByKind.has(entry.kind)) return false;
        const expectedEntry = expectedByKind.get(entry.kind);
        return Boolean(
          expectedEntry &&
          expectedEntry.id === entry.id &&
          expectedEntry.immutableID === entry.immutableID &&
          expectedEntry.location === entry.location &&
          azureStableTopologyMatches(expectedEntry, entry, expectedEntries, currentKinds),
        );
      }) &&
      expectedEntries.every((entry) => {
        const currentEntry = currentByKind.get(entry.kind);
        if (currentEntry) return true;
        const deletedEntry = deletedByKind.get(entry.kind);
        return Boolean(
          deletedEntry &&
          azureStableIdentityEntryMatchesDeletedResource(
            entry,
            deletedEntry,
            expectedEntries,
            currentKinds,
          ),
        );
      })
    );
  } catch {
    return false;
  }
}

function azureStableResourceIdentityCanExpand(expected: string, current: string): boolean {
  const expectedEntries = azureStableResourceIdentityEntries(expected);
  if (expectedEntries.some((entry) => entry.kind === "virtualMachines" || entry.kind === "disks"))
    return false;
  const expectedKinds = new Set(expectedEntries.map((entry) => entry.kind));
  const added = azureStableResourceIdentityEntries(current).filter(
    (entry) => !expectedKinds.has(entry.kind),
  );
  // Project the larger set back onto the original: only attachments to new members may differ.
  // This is a comparison, never deletion evidence persisted to the claim.
  return (
    added.length > 0 && azureStableResourceIdentityMatches(current, expected, JSON.stringify(added))
  );
}

function azureResourceIdentityMatches(
  expected: string,
  current: string,
  deleted?: string,
): boolean {
  try {
    if (!azureStableResourceIdentityMatches(expected, current, deleted)) return false;
    const expectedByKind = new Map(
      azureStableResourceIdentityEntries(expected).map((entry) => [entry.kind, entry]),
    );
    return azureStableResourceIdentityEntries(current).every((entry) => {
      const expectedEntry = expectedByKind.get(entry.kind);
      return Boolean(
        expectedEntry &&
        (expectedEntry.labels === undefined || expectedEntry.labels === entry.labels),
      );
    });
  } catch {
    return false;
  }
}

function azureStableResourceIdentityExactlyMatches(left: string, right: string): boolean {
  return (
    azureStableResourceIdentityMatches(left, right) &&
    azureStableResourceIdentityMatches(right, left)
  );
}

function azureStableResourceIdentityIncludesResourceID(
  value: string | undefined,
  kind: AzureLeaseResource["kind"],
  expectedID: string,
): boolean {
  if (!value) return false;
  try {
    return azureStableResourceIdentityEntries(value).some(
      (entry) => entry.kind === kind && azureResourceIDEqual(entry.id, expectedID),
    );
  } catch {
    return false;
  }
}

function azureReconciliationMachine(
  set: AzureReconciliationResourceSet,
): ProviderMachine | undefined {
  const resources: AzureLeaseResource[] = [
    ...(set.vm ? [{ kind: "virtualMachines" as const, resource: set.vm }] : []),
    ...(set.nic ? [{ kind: "networkInterfaces" as const, resource: set.nic }] : []),
    ...(set.pip ? [{ kind: "publicIPAddresses" as const, resource: set.pip }] : []),
    ...(set.disk ? [{ kind: "disks" as const, resource: set.disk }] : []),
  ];
  const tagged = resources.filter((candidate) => candidate.resource.tags?.["crabbox"] === "true");
  const representative = tagged[0];
  if (!representative) {
    return undefined;
  }
  const labels = azureLabelsFromTags(representative.resource.tags ?? {});
  const ownershipIdentities = new Set(
    tagged.map(({ resource }) => azureReconciliationLabelIdentity(resource)),
  );
  const locations = new Set(
    resources.map(({ resource }) => azureLocationKey(resource.location ?? "")),
  );
  if (
    tagged.length !== resources.length ||
    !resources.every(azureReconciliationMemberHasStableIdentity) ||
    !azureReconciliationTopologyConsistent(set) ||
    ownershipIdentities.size > 1 ||
    locations.size !== 1
  ) {
    labels["lease"] = "";
  }
  if (tagged.some(({ resource }) => azureLabelsFromTags(resource.tags ?? {})["keep"] === "true")) {
    labels["keep"] = "true";
  }
  return {
    provider: "azure",
    id: 0,
    cloudID: set.cloudID,
    ...(locations.size === 1 ? { region: [...locations][0] } : {}),
    name: set.cloudID,
    status: set.vm?.properties?.provisioningState ?? "provisioning",
    serverType: set.vm?.properties?.hardwareProfile?.vmSize ?? labels["server_type"] ?? "",
    host: set.pip?.properties?.ipAddress ?? "",
    labels,
    resourceIdentity: azureReconciliationResourceIdentity(resources),
  };
}

function azureReconciliationMachines(
  inventory: AzureLeaseResourceInventory,
  canonicalIDsForCloudID: (cloudID: string) => AzureReconciliationCanonicalIDs,
): ProviderMachine[] {
  const sets = new Map<string, AzureReconciliationResourceSet>();
  for (const candidate of azureLeaseResources(inventory)) {
    const cloudID = azureResourceSetCloudID(candidate.kind, candidate.resource.name);
    if (!cloudID) {
      continue;
    }
    const canonicalIDs = canonicalIDsForCloudID(cloudID);
    const set = sets.get(cloudID) ?? {
      cloudID,
      canonicalVMID: canonicalIDs.vmID,
      canonicalNICID: canonicalIDs.nicID,
      canonicalPIPID: canonicalIDs.pipID,
    };
    if (candidate.kind === "virtualMachines") {
      set.vm = candidate.resource;
    } else if (candidate.kind === "networkInterfaces") {
      set.nic = candidate.resource;
    } else if (candidate.kind === "publicIPAddresses") {
      set.pip = candidate.resource;
    } else {
      set.disk = candidate.resource;
    }
    sets.set(cloudID, set);
  }
  return [...sets.values()]
    .toSorted((left, right) => left.cloudID.localeCompare(right.cloudID))
    .map(azureReconciliationMachine)
    .filter((machine): machine is ProviderMachine => Boolean(machine));
}

function shellQuote(value: string): string {
  return `'${value.replaceAll("'", "'\"'\"'")}'`;
}

function azureProviderImage(
  image: AzureManagedImage,
  fallbackName: string,
  location: string,
): ProviderImage {
  const out: ProviderImage = {
    id: image.name ?? fallbackName,
    name: image.name ?? fallbackName,
    state: image.properties?.provisioningState?.toLowerCase() || "succeeded",
    provider: "azure",
    kind: "azure-managed-image",
    region: location,
  };
  if (image.id) out.resourceID = image.id;
  return out;
}

function azureSnapshotProviderImage(
  snapshot: AzureSnapshot,
  fallbackName: string,
  location: string,
): ProviderImage {
  const out: ProviderImage = {
    id: snapshot.name ?? fallbackName,
    name: snapshot.name ?? fallbackName,
    state: snapshot.properties?.provisioningState?.toLowerCase() || "succeeded",
    provider: "azure",
    kind: "azure-os-disk-snapshot",
    region: location,
  };
  if (snapshot.id) {
    out.resourceID = snapshot.id;
    out.snapshots = [snapshot.id];
  }
  if (snapshot.properties?.uniqueId) out.immutableID = snapshot.properties.uniqueId;
  if (snapshot.tags?.["crabbox_checkpoint_token"]) {
    out.checkpointOwnershipHash = snapshot.tags["crabbox_checkpoint_token"];
  }
  if (snapshot.tags?.["crabbox_checkpoint_lease"]) {
    out.checkpointSourceLeaseID = snapshot.tags["crabbox_checkpoint_lease"];
  }
  return out;
}

function toMachine(vm: AzureVM, ip: string): ProviderMachine {
  return {
    provider: "azure",
    id: 0,
    cloudID: vm.name ?? "",
    ...(vm.location ? { region: vm.location } : {}),
    name: vm.name ?? "",
    status: vm.properties?.provisioningState ?? "",
    serverType: vm.properties?.hardwareProfile?.vmSize ?? "",
    host: ip,
    labels: azureLabelsFromTags(vm.tags ?? {}),
  };
}

export function azureTagsFromLabels(labels: Record<string, string>): Record<string, string> {
  return Object.fromEntries(
    Object.entries(labels).map(([key, value]) => [azureLabelToTagKey(key), value]),
  );
}

export function azureLabelsFromTags(tags: Record<string, string>): Record<string, string> {
  const labels = Object.fromEntries(
    Object.entries(tags).map(([key, value]) => [azureTagToLabelKey(key), value]),
  );
  if (!labels["windows_mode"] && labels["crabbox_windows_mode"]) {
    labels["windows_mode"] = labels["crabbox_windows_mode"];
  }
  return labels;
}

function azureLabelToTagKey(key: string): string {
  return key.toLowerCase().startsWith("windows") ? `crabbox_${key}` : key;
}

function azureTagToLabelKey(key: string): string {
  return key.startsWith("crabbox_windows") ? key.replace(/^crabbox_/, "") : key;
}

function isNotFound(error: unknown): boolean {
  const message = errorMessage(error);
  return message.includes("http 404") || message.includes("ResourceNotFound");
}

function azureVMNotFound(error: unknown, name: string): boolean {
  return azureResourceNotFound(error, "virtualMachines", name);
}

export function azureSnapshotNotFound(error: unknown, canonicalResourceID: string): boolean {
  if (!(error instanceof AzureHTTPError) || error.status !== 404) return false;
  const body = error.body.toLowerCase();
  if (!body.includes("resourcenotfound")) return false;
  const expected = canonicalResourceID.toLowerCase();
  if (body.includes(expected)) return true;
  const scope = expected.match(
    /^\/subscriptions\/([^/]+)\/resourcegroups\/([^/]+)\/providers\/(microsoft\.compute\/snapshots\/[^/]+)$/,
  );
  if (!scope || !body.includes(scope[3]!)) return false;
  const mentionedSubscription = body.match(/\/subscriptions\/([^/\s'"]+)/);
  const mentionedGroup = body.match(/\/resourcegroups\/([^/\s'"]+)/);
  return (
    (!mentionedSubscription || mentionedSubscription[1] === scope[1]) &&
    (!mentionedGroup || mentionedGroup[1] === scope[2])
  );
}

function azureResourceNotFound(error: unknown, kind: string, name: string): boolean {
  if (!(error instanceof AzureHTTPError) || error.status !== 404) return false;
  const namespace = ["virtualMachines", "disks", "snapshots", "images"].includes(kind)
    ? "compute"
    : "network";
  const body = error.body.toLowerCase();
  return (
    body.includes("resourcenotfound") &&
    body.includes(`microsoft.${namespace}/${kind.toLowerCase()}/${name.toLowerCase()}`)
  );
}

function azureNormalizedResourceID(value: string | undefined): string {
  return value?.trim().replace(/^\/+/, "").toLowerCase() ?? "";
}

function azureResourceIDEqual(actual: string | undefined, expected: string): boolean {
  return azureNormalizedResourceID(actual) === azureNormalizedResourceID(expected);
}

function azureHasOwnershipClaims(labels: Record<string, string>): boolean {
  return ["crabbox", "created_by", "lease", "owner", "provider", "slug"].some(
    (key) => (labels[key] ?? "").trim().length > 0,
  );
}

function azureOwnershipTags(
  tags: Record<string, string>,
  lease: Pick<LeaseRecord, "id" | "slug" | "provider" | "owner">,
): Record<string, string> {
  const labels = azureLabelsFromTags(tags);
  if (!providerLabelsOwnedByLease(labels, lease, "azure")) {
    throw new Error(`Azure VM ownership does not match lease ${lease.id}`);
  }
  return azureTagsFromLabels({
    crabbox: labels["crabbox"]!,
    created_by: labels["created_by"]!,
    lease: labels["lease"]!,
    owner: labels["owner"]!,
    provider: labels["provider"]!,
    slug: labels["slug"]!,
  });
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function isRetryableDeleteError(error: unknown): boolean {
  if (error instanceof ProviderRequestTimeoutError) return true;
  const message = errorMessage(error);
  return (
    message.includes("NicReservedForAnotherVm") ||
    message.includes("PublicIPAddressCannotBeDeleted") ||
    message.includes("DiskInUse") ||
    message.includes("DiskIsAttachedToVM") ||
    message.includes("DiskAttached") ||
    message.includes("CannotDeleteDisk") ||
    message.includes("InUse") ||
    message.includes("AnotherOperationInProgress") ||
    (message.includes("OperationNotAllowed") && message.includes("retry after"))
  );
}

export function preserveNonCrabboxRules(rules: AzureSecurityRule[]): AzureSecurityRule[] {
  return rules.filter((rule) => !rule.name?.startsWith("crabbox-ssh-"));
}

export function azureCrabboxSSHRulesMatch(
  existing: AzureSecurityRule[],
  desired: AzureSecurityRule[],
) {
  const existingCrabbox = existing.filter((rule) => rule.name?.startsWith("crabbox-ssh-"));
  if (existingCrabbox.length !== desired.length) return false;
  const existingKeys = new Set(existingCrabbox.map(azureSecurityRuleKey));
  return desired.every((rule) => existingKeys.has(azureSecurityRuleKey(rule)));
}

function azureSecurityRuleKey(rule: AzureSecurityRule): string {
  const properties = rule.properties ?? {};
  return JSON.stringify({
    name: rule.name ?? "",
    priority: properties["priority"] ?? null,
    direction: properties["direction"] ?? "",
    access: properties["access"] ?? "",
    protocol: properties["protocol"] ?? "",
    sourceAddressPrefix: properties["sourceAddressPrefix"] ?? "",
    sourcePortRange: properties["sourcePortRange"] ?? "",
    destinationAddressPrefix: properties["destinationAddressPrefix"] ?? "",
    destinationPortRange: properties["destinationPortRange"] ?? "",
  });
}

function usedNSGPriorities(rules: AzureSecurityRule[]): Set<number> {
  const used = new Set<number>();
  for (const rule of rules) {
    const priority = rule.properties?.["priority"];
    if (typeof priority === "number") used.add(priority);
  }
  return used;
}

function nextNSGPriority(used: Set<number>): number {
  for (let priority = 100; priority <= 4096; priority += 1) {
    if (!used.has(priority)) {
      used.add(priority);
      return priority;
    }
  }
  throw new Error("azure nsg: no available security rule priorities");
}

export function azureLROPollIntervalMS(
  retryAfter: string | null,
  minimumMS = MIN_LRO_POLL_INTERVAL_MS,
): number {
  if (!retryAfter?.trim()) return minimumMS;
  const value = retryAfter.trim();
  const delay = /^\d+$/.test(value) ? Number(value) * 1000 : Date.parse(value) - Date.now();
  return Number.isFinite(delay) ? Math.max(delay, minimumMS) : minimumMS;
}

export function azureProvisioningCandidatesForConfig(
  config: Pick<
    LeaseConfig,
    | "serverType"
    | "serverTypeExplicit"
    | "class"
    | "target"
    | "windowsMode"
    | "architecture"
    | "azureSnapshot"
    | "azureOSDisk"
  >,
): string[] {
  if (config.serverTypeExplicit && config.serverType) {
    return [config.serverType];
  }
  const azureOSDisk = config.azureSnapshot ? "managed" : config.azureOSDisk;
  const candidates = azureVMSizeCandidatesForTargetClass(
    config.target,
    config.class,
    config.windowsMode,
    config.architecture,
    azureOSDisk,
  );
  if (candidates.length === 0 && isCanonicalProviderClass(config.class)) {
    const storedType = concreteStoredServerType(config.serverType, config.class);
    if (!storedType) return [];
    return azureOSDisk === "ephemeral" && !azureSupportsEphemeralFullCaching(storedType)
      ? []
      : [storedType];
  }
  const storedType = concreteStoredServerType(config.serverType, config.class);
  if (!storedType || storedType === candidates[0]) {
    return candidates;
  }
  if (azureOSDisk === "ephemeral") {
    return azureSupportsEphemeralFullCaching(storedType)
      ? uniqueProviderMachineCandidates([storedType, ...candidates])
      : candidates;
  }
  return uniqueProviderMachineCandidates([storedType, ...candidates]);
}

function azureSKUCapabilityTrue(
  capabilities: { name?: string; value?: string }[] | undefined,
  name: string,
): boolean {
  return (
    capabilities?.some(
      (capability) => capability.name === name && capability.value?.toLowerCase() === "true",
    ) ?? false
  );
}

export function isRetryableProvisioningError(message: string): boolean {
  return (
    message.includes("SkuNotAvailable") ||
    message.includes("long-running operation timed out") ||
    message.includes("QuotaExceeded") ||
    message.includes("AllocationFailed") ||
    message.includes("ZonalAllocationFailed") ||
    message.includes("OverconstrainedAllocationRequest") ||
    message.includes("OperationNotAllowed") ||
    message.includes("NotAvailableForSubscription")
  );
}

export function azureRegionCandidates(
  config: Pick<LeaseConfig, "azureLocation" | "capacityRegions">,
  env: Pick<Env, "CRABBOX_AZURE_LOCATION" | "CRABBOX_AZURE_REGIONS">,
  preferredLocation = "eastus",
): string[] {
  return uniqueStrings(
    [
      config.azureLocation,
      env.CRABBOX_AZURE_LOCATION ?? "",
      preferredLocation,
      ...splitCommaList(env.CRABBOX_AZURE_REGIONS ?? ""),
      ...config.capacityRegions,
    ].filter(Boolean),
  );
}

export function azureRegionalName(base: string, location: string): string {
  if (!base) return base;
  const suffix = azureLocationKey(location);
  if (!suffix || base.toLowerCase().endsWith(`-${suffix}`)) return base;
  return `${base}-${suffix}`;
}

function azureLocationKey(location: string): string {
  return location
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9-]/g, "-")
    .replace(/^-+|-+$/g, "");
}

function azureSameLocation(existing: string | undefined, desired: string): boolean {
  if (!existing || !desired.trim()) return true;
  return azureLocationKey(existing) === azureLocationKey(desired);
}

export function azureProvisioningErrorCategory(message: string): string | undefined {
  if (message.includes("long-running operation timed out")) return "capacity";
  if (message.includes("QuotaExceeded")) return "quota";
  if (
    message.includes("SkuNotAvailable") ||
    message.includes("AllocationFailed") ||
    message.includes("ZonalAllocationFailed") ||
    message.includes("OverconstrainedAllocationRequest")
  ) {
    return "capacity";
  }
  if (message.includes("NotAvailableForSubscription") || message.includes("OperationNotAllowed")) {
    return "policy";
  }
  return undefined;
}

export function azureSpotFallbackTimeoutMs(
  config: Pick<LeaseConfig, "capacityMarket" | "capacityFallback">,
): number | undefined {
  if (config.capacityMarket !== "spot") return undefined;
  const fallback = config.capacityFallback.trim().toLowerCase();
  if (fallback === "" || fallback === "none" || fallback === "spot-only") {
    return DEFAULT_AZURE_SPOT_FALLBACK_MS;
  }
  if (!fallback.startsWith("on-demand-after-")) return undefined;
  const duration = fallback.slice("on-demand-after-".length);
  const match = /^(\d+)(ms|s|m)?$/.exec(duration);
  if (!match?.[1]) return DEFAULT_AZURE_SPOT_FALLBACK_MS;
  const value = Number(match[1]);
  if (!Number.isFinite(value) || value <= 0) return DEFAULT_AZURE_SPOT_FALLBACK_MS;
  const unit = match[2] ?? "s";
  if (unit === "ms") return value;
  if (unit === "m") return value * 60_000;
  return value * 1000;
}

function azureVMCreateTimeoutMs(
  config: Pick<LeaseConfig, "capacityMarket" | "capacityFallback">,
): number {
  return azureSpotFallbackTimeoutMs(config) ?? DEFAULT_AZURE_VM_CREATE_TIMEOUT_MS;
}

export function azureAttemptNameSeed(
  leaseID: string,
  location: string,
  market: "spot" | "on-demand",
  index: number,
): string {
  return `${leaseID}-${azureLocationKey(location)}-${market}-${index}`;
}

function isAzureVMCreateTimeout(error: unknown): boolean {
  const message = error instanceof Error ? error.message : String(error);
  return message.includes("azure long-running operation timed out after");
}

export function conciseAzureProvisioningMessage(message: string): string {
  const parsed = parseAzureStatusMessage(message);
  const raw = parsed || message;
  return raw.split(/\n|\. /, 1)[0]?.trim() || raw.trim();
}

function splitCommaList(value: string): string[] {
  return value
    .split(",")
    .map((entry) => entry.trim())
    .filter(Boolean);
}

function uniqueStrings(values: string[]): string[] {
  return [...new Set(values.filter(Boolean))];
}

function parseAzureStatusMessage(message: string): string {
  const match = message.match(/"message"\s*:\s*"((?:\\.|[^"\\])*)"/);
  if (!match) return "";
  try {
    return JSON.parse(`"${match[1]}"`) as string;
  } catch {
    return match[1] ?? "";
  }
}

function isAzureDefaultLinuxImage(image: string): boolean {
  return (
    image.trim() === DEFAULT_AZURE_LINUX_IMAGE ||
    image.trim() === DEFAULT_AZURE_LINUX_ARM64_IMAGE ||
    image.trim() === AZURE_NOBLE_LINUX_IMAGE ||
    image.trim() === AZURE_NOBLE_LINUX_ARM64_IMAGE ||
    image.trim() === LEGACY_AZURE_JAMMY_IMAGE ||
    image.trim() === LEGACY_AZURE_NOBLE_GEN2_IMAGE
  );
}

async function safeBody(response: Response): Promise<string> {
  const text = await response.text();
  return summarizeAzureErrorBody(text);
}

export function summarizeAzureErrorBody(text: string): string {
  const raw = text.trim();
  if (!raw) return raw;
  try {
    const parsed = JSON.parse(raw) as {
      error?: { code?: string; message?: string; details?: { code?: string; message?: string }[] };
    };
    const error = parsed.error;
    if (error?.message) {
      const details =
        error.details
          ?.map((detail) => [detail.code, detail.message].filter(Boolean).join(": "))
          .filter(Boolean)
          .join("; ") ?? "";
      return truncateAzureBody(
        [
          error.code,
          normalizeAzureBodyWhitespace(error.message),
          normalizeAzureBodyWhitespace(details),
        ]
          .filter(Boolean)
          .join(": "),
      );
    }
  } catch {
    // Fall back to the raw response body below.
  }
  return truncateAzureBody(normalizeAzureBodyWhitespace(raw));
}

function normalizeAzureBodyWhitespace(text: string): string {
  return text.replace(/\s+/g, " ").trim();
}

function truncateAzureBody(text: string): string {
  return text.length > 1000 ? `${text.slice(0, 1000)}...` : text;
}

function sleep(ms: number): Promise<void> {
  return providerSleep(ms, providerRequestSignal(ms + 1_000, undefined, "azure", "poll wait"));
}

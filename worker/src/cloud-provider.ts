import type { CheckpointDeletionHold } from "./checkpoints";
import type { LeaseConfig, leaseConfig } from "./config";
import type { CoordinatorStorage, CoordinatorStorageView } from "./coordinator-runtime";
import type { ImageDefaultState, WorkspaceRecord } from "./fleet";
import type {
  ProviderProvisioningCleanupClaim,
  ProviderResumableProvisioning,
} from "./provider-provisioning";
import type { ReserveCandidate } from "./provisioning-attempts";
import type { ProviderPoolAccess } from "./ready-pool-access";
import type {
  CoordinatorCheckpointRecord,
  CoordinatorCheckpointScope,
  LeaseImageIdentity,
  LeaseProvisioningTiming,
  LeaseRecord,
  LeaseRequest,
  ProviderAccessTimingObserver,
  ProviderCheckpointOwnership,
  ProviderCleanupEvidence,
  ProviderFastSnapshotRestore,
  ProviderImage,
  ProviderMachine,
  ProvisioningAttempt,
  ReadyPoolImageIdentity,
} from "./types";

export interface ProviderReadinessCheck {
  status: string;
  check: string;
  message?: string;
  details?: Record<string, string>;
}

export interface ProviderProvisioningFailureContext {
  lease: Readonly<LeaseRecord>;
  config: Readonly<LeaseConfig>;
  error: unknown;
  message: string;
}

export interface ProviderProvisioningFailureEvidence {
  allocationUncertain?: boolean;
  resourceMayExist?: boolean;
  retryable?: boolean;
  allocationRejected?: boolean;
  resource?: { cloudID: string; serverID: number };
  providerKeyCleanupID?: string;
  ownedKeyCleanupPending?: boolean;
}

export interface ProviderRecoveryIdentity {
  leaseID: string;
  leaseCreatedAt: string;
  dispatchStartedAt: string;
  coordinatorGeneration: string;
}

export interface ProviderRecoveryContext {
  hasOwner(
    identity: ProviderRecoveryIdentity,
    transaction?: CoordinatorStorageView,
  ): Promise<boolean>;
  commitWake(
    dueAt: number | undefined,
    write: (transaction: CoordinatorStorageView) => Promise<boolean>,
  ): Promise<boolean>;
}

export interface CloudProvider {
  blocksRetainedRelease?(lease: LeaseRecord): boolean;
  // No I/O or state mutation.
  provisioningFailureEvidence?(
    context: ProviderProvisioningFailureContext,
  ): ProviderProvisioningFailureEvidence;
  poolAccess?(): ProviderPoolAccess;
  requiresPortablePoolAccess?: boolean;
  supportsReadyPoolTarget?(lease: LeaseRecord): boolean;
  resumableProvisioning?(): ProviderResumableProvisioning;
  readyPoolImageIdentity?(lease: LeaseRecord): ReadyPoolImageIdentity | undefined;
  observeReadyPoolImageIdentity?(lease: LeaseRecord): Promise<LeaseImageIdentity | undefined>;
  supportsReadyPoolImageIdentity?(identity: ReadyPoolImageIdentity): boolean;
  listCrabboxServers(): Promise<ProviderMachine[]>;
  listReconciliationResources?(): Promise<ProviderMachine[]>;
  workspaceCapability?(
    lease?: LeaseRecord,
    purpose?: "operate" | "observe",
  ): ProviderWorkspaceCapability | undefined;
  supportsSSHHostKeyInjection(config: ReturnType<typeof leaseConfig>): boolean;
  restrictedLeaseRequestFields?(input: LeaseRequest): string[];
  authorizeHostPin?(config: LeaseConfig, org: string): Promise<boolean>;
  ownershipLabelValue?(value: string): string;
  recoveryIsAuthoritative?: true;
  recoverUnboundProvisioningResource?(lease: LeaseRecord): Promise<ProviderMachine | undefined>;
  observeLegacyCleanupIdentity?(
    lease: LeaseRecord,
    context?: ProviderReleaseContext,
  ): Promise<{ providerResourceID: string } | undefined>;
  recoverServer?(lease: LeaseRecord): Promise<ProviderMachine | undefined>;
  resumeRecoveredServer?(
    config: ReturnType<typeof leaseConfig>,
    lease: LeaseRecord,
    server: ProviderMachine,
  ): Promise<ProviderMachine>;
  findServerByLease?(leaseID: string): Promise<ProviderMachine | undefined>;
  getServer?(id: string): Promise<ProviderMachine>;
  // A missing result requires a complete exact lookup in the lease's recorded provider scope.
  inspectLeaseServer?(lease: LeaseRecord): Promise<ProviderMachine | undefined>;
  // Classify only a successful exact observation; lookup errors are never absence.
  leaseServerLost?(server: ProviderMachine | undefined): boolean;
  prepareLeaseConfig?(
    config: ReturnType<typeof leaseConfig>,
  ): Promise<ReturnType<typeof leaseConfig>>;
  prepareLeaseCreate?(
    config: ReturnType<typeof leaseConfig>,
    lease: LeaseRecord,
    context: ProviderAccessContext,
  ): Promise<ProviderLeaseCreatePreparation>;
  refreshLeaseAccess?(
    lease: LeaseRecord,
    context: ProviderAccessContext,
  ): Promise<LeaseRecord | void>;
  leaseAccessRefreshUnchanged?(lease: LeaseRecord, incomingCIDRs: string[]): boolean;
  refreshLeaseAccessForResolution?(lease: LeaseRecord): Promise<LeaseRecord | void>;
  reconcileLeaseAccess?(lease: LeaseRecord, context: ProviderAccessContext): Promise<void>;
  createServerWithFallback(
    config: ReturnType<typeof leaseConfig>,
    leaseID: string,
    slug: string,
    owner: string,
    provisioning?: ProviderProvisioningContext,
  ): Promise<{
    server: ProviderMachine;
    serverType: string;
    market?: string;
    attempts?: ProvisioningAttempt[];
    image?: LeaseImageIdentity;
    provisioningTiming?: LeaseProvisioningTiming;
  }>;
  finalizeLeaseCreate?(
    config: ReturnType<typeof leaseConfig>,
    lease: LeaseRecord,
    server: ProviderMachine,
    attempts: ProvisioningAttempt[],
  ): Promise<ProviderLeaseCreateFinalization>;
  retainLease?(
    lease: LeaseRecord,
    context: {
      assertOwner: () => Promise<void>;
      saveIdentity: (identity: string) => Promise<void>;
      observeCompute: (stopped: boolean) => Promise<void>;
    },
  ): Promise<{ stopped: boolean; identity: string }>;
  checkLifetimeReadiness?(lease: LeaseRecord): Promise<string>;
  lifetimeReadback?(lease: LeaseRecord): Promise<{
    instanceId: string;
    instanceState: string;
    rootVolumeId: string;
    rootVolumePresent?: boolean;
    rootIdentityEvidence?: { eventID: string; eventTime: string };
  }>;
  releaseLease(lease: LeaseRecord, context?: ProviderReleaseContext): Promise<void>;
  needsCleanupVerification?(lease: LeaseRecord): boolean;
  deleteServer(id: string): Promise<void>;
  deleteOwnedServer?(lease: LeaseRecord): Promise<void>;
  inspectCleanup?(lease: LeaseRecord, archive?: unknown): Promise<unknown>;
  // Scope repair requires admin authorization and its own lifecycle commit capability.
  supportsCleanupScopeRecovery?: true;
  // Revalidate the lease after provider reads, before committing any recovery writes.
  recoverCleanup?(
    lease: LeaseRecord,
    expectedClaimFingerprint: string,
    actor: string,
    commitGuard: <T>(commit: () => Promise<T>) => Promise<T>,
    commitScopeRecovery?: ProviderScopeRecoveryCommit,
    archive?: unknown,
  ): Promise<unknown>;
  supportsNativeImages(): boolean;
  nativeImagesUnsupportedMessage(): string;
  defaultImageStrategy(lease: LeaseRecord): "image" | "disk-snapshot";
  validateLeaseImageStrategy(
    lease: LeaseRecord,
    strategy: "image" | "disk-snapshot",
  ): string | undefined;
  createLeaseImage(
    lease: LeaseRecord,
    name: string,
    noReboot: boolean,
    strategy: "image" | "disk-snapshot",
  ): Promise<ProviderImage>;
  checkpointScope?(lease: LeaseRecord): Promise<CoordinatorCheckpointScope>;
  validateCheckpointLeaseScope?(checkpoint: CoordinatorCheckpointRecord): Promise<void>;
  validateCheckpointImage?(checkpoint: CoordinatorCheckpointRecord): Promise<void>;
  createCheckpointImage?(
    lease: LeaseRecord,
    name: string,
    noReboot: boolean,
    strategy: "image" | "disk-snapshot",
    ownership: ProviderCheckpointOwnership,
    scope: CoordinatorCheckpointScope,
  ): Promise<ProviderImage>;
  recoverCheckpointImage?(
    checkpoint: CoordinatorCheckpointRecord,
  ): Promise<ProviderImage | undefined>;
  checkpointDeletionHold?: CheckpointDeletionHold;
  recoverCheckpointForks?(context: ProviderRecoveryContext): Promise<void>;
  visitCheckpointForkWakes?(
    visit: (dueAt: number, source: string, key: string) => void,
  ): Promise<void>;
  deleteCheckpointImage?(checkpoint: CoordinatorCheckpointRecord): Promise<void>;
  checkpointImageNeedsRefresh?(image: Pick<ProviderImage, "kind" | "state">): boolean;
  getImage(imageID: string, kind?: string): Promise<ProviderImage>;
  deleteImage(imageID: string, kind?: string, metadata?: ProviderImage): Promise<void>;
  retireCatalogImage?(imageID: string, region?: string): Promise<number>;
  retirePromotedImage?(imageID: string, region?: string): Promise<number>;
  storedImageMetadata(imageID: string): Promise<ProviderImage | undefined>;
  storedImageDeleteMetadata?(imageID: string): Promise<ProviderImage | undefined>;
  decorateImage(image: ProviderImage, metadata?: Partial<ProviderImage>): ProviderImage;
  validateDeleteImage(
    imageID: string,
    metadata?: Partial<ProviderImage>,
  ): Promise<{ status: number; body: Record<string, unknown> } | undefined>;
  promoteImage?(
    imageID: string,
    metadata: ProviderImage | undefined,
    request: Request,
    url: URL,
    checkpoint?: Pick<CoordinatorCheckpointRecord, "id" | "generation">,
  ): Promise<Response | { image: ProviderImage; previous?: ImageDefaultState }>;
  fastSnapshotRestoreForImage?(
    imageID: string,
    metadata: ProviderImage | undefined,
    url: URL,
  ): Promise<
    Response | { image: ProviderImage; fastSnapshotRestores: ProviderFastSnapshotRestore[] }
  >;
  enableFastSnapshotRestore?(
    snapshotIDs: string[],
    availabilityZones: string[],
  ): Promise<ProviderFastSnapshotRestore[]>;
  fastSnapshotRestoreStatus?(
    snapshotIDs: string[],
    availabilityZones?: string[],
  ): Promise<ProviderFastSnapshotRestore[]>;
  deleteSSHKey(name: string, leaseID: string): Promise<void>;
  limitFallbackPrice?(
    config: LeaseConfig,
    hourlyUSD: number,
  ): { config: LeaseConfig; maxUSD: number } | undefined;
  hourlyPriceUSD(
    serverType: string,
    config: ReturnType<typeof leaseConfig>,
    signal?: AbortSignal,
  ): Promise<number | undefined>;
}

export type ProviderWorkspaceLifecycleEvent =
  | "create_accepted"
  | "ready"
  | "recovered_ready"
  | "delete_requested"
  | "terminated";

export interface ProviderWorkspaceCapability {
  requiresCommand: boolean;
  supportsDesktop: boolean;
  supportsPrewarm: boolean;
  leaseRequestFields(workspace: WorkspaceRecord): Partial<LeaseRequest>;
  recoveryLeaseRequestFields(
    workspace: WorkspaceRecord,
    server: ProviderMachine,
  ): Partial<LeaseRequest>;
  recoveredReady(server: ProviderMachine): boolean;
  recoveredHost(server: ProviderMachine): string;
  applyRecoveredEvidence(
    lease: LeaseRecord,
    config: ReturnType<typeof leaseConfig>,
    server: ProviderMachine,
  ): void;
  bootstrapEvidence(lease: LeaseRecord | undefined, status: string): Record<string, unknown>;
  log(event: ProviderWorkspaceLifecycleEvent, fields: Record<string, string | undefined>): void;
}

export type ProviderStateStorage = CoordinatorStorage;
export type ProviderStateStorageView = CoordinatorStorageView;

// The lifecycle owner accepts a proved scope binding, never an arbitrary lease patch.
export type ProviderScopeRecoveryCommit = <T>(
  observation: { providerScope: string; resourceAbsent: true },
  prepareAudit: (transaction: CoordinatorStorageView) => Promise<() => Promise<T>>,
) => Promise<T>;

export interface ProviderAccessContext {
  requestSourceCIDRs: string[];
  activeLeases: LeaseRecord[];
}

export interface ProviderReleaseContext {
  signal?: AbortSignal;
  credentialFingerprint?: string;
  resourceIdentity?: string;
  assertCleanupOwner?: () => Promise<void>;
  saveCleanupEvidence?: (evidence: ProviderCleanupEvidence) => Promise<void>;
}

export interface ProviderLeaseCreatePreparation {
  config: ReturnType<typeof leaseConfig>;
  lease: LeaseRecord;
  provisioning?: ProviderProvisioningContext;
}

export class LeaseCreateAccessError extends Error {}

export interface ProviderLeaseCreateFinalization {
  config: ReturnType<typeof leaseConfig>;
  lease: LeaseRecord;
}

export interface ProviderProvisioningContext {
  dispatchIdentity?: Pick<
    LeaseRecord,
    "createdAt" | "provisioningRequestStartedAt" | "provisioningCoordinatorVersion"
  >;
  commitProviderWake?: (
    dueAt: number,
    callback: (transaction: CoordinatorStorageView) => Promise<void>,
  ) => Promise<void>;
  canAffordAny?: (candidates: LeaseConfig[], signal: AbortSignal) => Promise<boolean>;
  reserveCandidate?: ReserveCandidate;
  providerScope?: string;
  sshIngressReconcile?: "authoritative" | "additive";
  allowEmptySSHIngress?: boolean;
  publishAccessBeforeProvisioning?: boolean;
  onTargetAttempt?: (target: ProviderProvisioningTarget) => Promise<void>;
  onProviderKeyCleanupPending?: (existingKey: boolean) => Promise<void>;
  onProviderKeyCleanupComplete?: (target: ProviderProvisioningTarget) => Promise<void>;
  onResourceCreated?: (claim: ProviderProvisioningCleanupClaim) => Promise<boolean>;
  withLeaseAccess?: <T>(
    target: ProviderProvisioningTarget,
    operation: (lease: LeaseRecord, context: ProviderAccessContext) => Promise<T>,
    observe?: ProviderAccessTimingObserver,
  ) => Promise<T>;
}

export interface ProviderProvisioningTarget {
  region?: string;
}

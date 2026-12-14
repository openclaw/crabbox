import { requireAWSRegion } from "./aws-region";
import { hasImageRequirements, normalizeImageRequirements } from "./image-capabilities";
import {
  isLeasePolicyOverrides,
  type LeasePolicy,
  type PolicyOverrides,
} from "./lease-policy-overrides.mjs";
import { MISSING_ORG_KEY, orgLabelFromKey } from "./org-identity";
import { normalizeOSImage, osImageSpec } from "./os-image";
import type {
  Env,
  CapacityRequirements,
  ImageRequirements,
  LeaseImageIdentity,
  LeaseRequest,
  Provider,
  TargetOS,
  WindowsMode,
} from "./types";

export type { LeasePolicy } from "./lease-policy-overrides.mjs";

export const awsMacOSInstanceTypeCandidates = [
  "mac2.metal",
  "mac2-m2.metal",
  "mac2-m2pro.metal",
  "mac-m4.metal",
  "mac-m4pro.metal",
  "mac-m4max.metal",
  "mac2-m1ultra.metal",
  "mac-m3ultra.metal",
  "mac1.metal",
];

export const workspaceProviderKeyPrefix = "crabbox-workspace-";

export interface LeaseConfig {
  keepSuppressed?: true;
  lifetimePolicy?: LeaseRequest["lifetimePolicy"];
  policyNotice?: string;
  leasePolicy?: LeasePolicy;
  provider: Provider;
  target: TargetOS;
  architecture: Architecture;
  os: string;
  windowsMode: WindowsMode;
  desktop: boolean;
  desktopEnv: "xfce" | "wayland" | "gnome";
  browser: boolean;
  imageRequirements: ImageRequirements;
  code: boolean;
  tailscale: boolean;
  tailscaleTags: string[];
  tailscaleHostname: string;
  tailscaleAuthKey: string;
  tailscaleInstallMode?: "package" | "pinned";
  tailscaleVersion?: string;
  tailscaleSHA256?: {
    amd64: string;
    arm64: string;
  };
  tailscaleExitNode: string;
  tailscaleExitNodeAllowLanAccess: boolean;
  profile: string;
  class: string;
  serverType: string;
  serverTypeExplicit: boolean;
  hostID: string;
  location: string;
  image: string;
  selectedImage?: LeaseImageIdentity;
  awsRegion: string;
  awsRegionOnly?: true;
  awsPreservePromotedRoot?: true;
  awsSpotMaxPriceUSD?: number;
  awsAMI: string;
  awsUseStockImage?: boolean;
  /** AWS Linux: launch with CpuOptions.NestedVirtualization so the guest has /dev/kvm. */
  awsNestedVirtualization?: boolean;
  awsPromotedAMIs: Record<string, string>;
  awsSnapshot: string;
  awsSGID: string;
  awsSGName: string;
  awsSubnetID: string;
  awsProfile: string;
  awsRootGB: number;
  awsInstanceTypes: string[];
  awsPrivate: boolean;
  awsRequireSSM: boolean;
  awsSSMBootstrapCommand: string;
  awsSSMLogGroup: string;
  awsSSHCIDRs: string[];
  awsSSHCIDRsPinned: boolean;
  awsMacHostID: string;
  azureLocation: string;
  azureImage: string;
  azureImageExplicit?: boolean;
  azureSnapshot: string;
  azureOSDisk: AzureOSDiskMode;
  gcpProject: string;
  gcpZone: string;
  // Present only on OVH configs: fixed-create intents hash the whole normalized config.
  ovhRegion?: string;
  ovhInstanceName?: string;
  gcpImage: string;
  gcpMachineImage: string;
  gcpSnapshot: string;
  gcpNetwork: string;
  gcpSubnet: string;
  gcpTags: string[];
  gcpSSHCIDRs: string[];
  gcpRootGB: number;
  gcpServiceAccount: string;
  capacityMarket: "spot" | "on-demand";
  capacityRequirements?: CapacityRequirements;
  capacityStrategy:
    | "most-available"
    | "price-capacity-optimized"
    | "capacity-optimized"
    | "sequential";
  capacityFallback: string;
  capacityRegions: string[];
  capacityAvailabilityZones: string[];
  capacityHints: boolean;
  sshUser: string;
  sshPort: string;
  sshFallbackPorts: string[];
  providerKey: string;
  workRoot: string;
  ttlSeconds: number;
  idleTimeoutSeconds: number;
  keep: boolean;
  sshPublicKey: string;
  sshHostPrivateKey: string;
  sshHostPublicKey: string;
  pond: string;
  exposedPorts: string[];
}

export type AzureOSDiskMode = "managed" | "ephemeral";
export type Architecture = "amd64" | "arm64";

export class InvalidCapacityRequirementsError extends Error {}

export function normalizeCapacityRequirements(
  input: CapacityRequirements | undefined,
): CapacityRequirements | undefined {
  const normalized: CapacityRequirements = {};
  for (const name of ["minVCPUs", "minMemoryMiB"] as const) {
    const value = input?.[name];
    if (value === undefined) continue;
    if (!Number.isInteger(value) || value < 0 || value > 2147483647) {
      throw new InvalidCapacityRequirementsError(
        `capacity.${name} must be an integer from 0 to 2147483647`,
      );
    }
    if (value > 0) normalized[name] = value;
  }
  return Object.keys(normalized).length ? normalized : undefined;
}

export interface LeaseConfigDefaults {
  leasePolicy?: LeasePolicy;
  azureOSDisk?: string;
  azureImage?: string;
  azureWindowsARM64Image?: string;
  allowAzurePromotedImage?: boolean;
}

const maxRequestedPondNameLength = 41;
// Every class uses one flavor, matching the CLI provider profile.
const ovhDefaultFlavor = "b3-8";
export const ovhDefaultOS = "ubuntu:24.04";
const maxExposedPort = 65_535;
const maxExposedPortsPerLease = 10;

export class InvalidAWSImageSourceError extends Error {}

export function leaseConfig(input: LeaseRequest, defaults: LeaseConfigDefaults = {}): LeaseConfig {
  const provider = input.provider ?? "hetzner";
  if (
    provider !== "hetzner" &&
    provider !== "aws" &&
    provider !== "azure" &&
    provider !== "gcp" &&
    provider !== "daytona" &&
    provider !== "ovh"
  ) {
    throw new Error(`unsupported provider: ${String(provider)}`);
  }
  if (input.awsUseStockImage !== undefined && typeof input.awsUseStockImage !== "boolean") {
    throw new InvalidAWSImageSourceError("awsUseStockImage must be a boolean");
  }
  const awsUseStockImage = input.awsUseStockImage ?? false;
  const imageRequirements = normalizeImageRequirements(input.imageRequirements);
  if (awsUseStockImage) {
    if (provider !== "aws") {
      throw new InvalidAWSImageSourceError("awsUseStockImage requires provider=aws");
    }
    if (input.awsAMI || input.awsSnapshot) {
      throw new InvalidAWSImageSourceError(
        "awsUseStockImage cannot be combined with awsAMI or awsSnapshot",
      );
    }
    if (hasImageRequirements(imageRequirements)) {
      throw new InvalidAWSImageSourceError(
        "awsUseStockImage cannot be combined with image capability requirements",
      );
    }
  }
  const target = normalizeTarget(input.target ?? input.targetOS ?? "linux");
  const requestedArchitecture = normalizeArchitecture(input.architecture);
  const architectureExplicit = Boolean(input.architecture?.trim());
  const osExplicit = Boolean(input.os?.trim());
  const os = normalizeOSImage(provider === "ovh" && !osExplicit ? ovhDefaultOS : input.os);
  const selectedOS = osImageSpec(os);
  if (selectedOS.provider && (provider !== selectedOS.provider || target !== selectedOS.target)) {
    throw new Error(
      `os ${os} requires provider=${selectedOS.provider} target=${selectedOS.target}`,
    );
  }
  const linuxOSImage = target === "linux" ? osImageSpec(os) : undefined;
  const windowsMode = normalizeWindowsMode(input.windowsMode ?? "normal");
  const architecture = architectureExplicit
    ? requestedArchitecture
    : inferArchitectureForServerType(provider, target, input.serverType, requestedArchitecture);
  const defaultAzureImage =
    provider === "azure" && target === "windows" && architecture === "arm64"
      ? defaults.azureWindowsARM64Image
      : undefined;
  const operatorAzureImage =
    provider === "azure" && target === "windows" && architecture === "arm64"
      ? undefined
      : defaults.azureImage?.trim();
  const selectedOperatorAzureImage =
    target === "linux" && osExplicit ? undefined : operatorAzureImage;
  const inputAzureImage = input.azureImage?.trim() || undefined;
  const azureImageExplicit = Boolean(inputAzureImage || selectedOperatorAzureImage);
  const azureImage =
    inputAzureImage ??
    defaultAzureImage ??
    (target === "linux" && osExplicit
      ? architecture === "arm64"
        ? (linuxOSImage?.azureArm64Image ?? "")
        : (linuxOSImage?.azureImage ?? "")
      : (selectedOperatorAzureImage ?? ""));
  if (
    target !== "linux" &&
    !(provider === "aws" && target === "windows") &&
    !(provider === "aws" && target === "macos") &&
    !(provider === "azure" && target === "windows")
  ) {
    if (
      provider === "hetzner" ||
      provider === "azure" ||
      provider === "gcp" ||
      provider === "daytona" ||
      provider === "ovh"
    ) {
      throw new Error(unsupportedManagedTargetMessage(provider, target));
    }
    throw new Error(`unsupported target for brokered ${provider}: ${target}`);
  }
  if (architecture === "arm64") {
    if (provider !== "azure" && provider !== "aws") {
      throw new Error("architecture=arm64 currently supports provider=azure or provider=aws");
    }
    if (target !== "linux" && !(provider === "azure" && target === "windows")) {
      throw new Error(
        "architecture=arm64 currently supports target=linux or provider=azure target=windows only",
      );
    }
    if (provider === "azure" && target === "windows" && windowsMode === "wsl2") {
      throw new Error(
        "brokered provider=azure target=windows architecture=arm64 supports windowsMode=normal only; windowsMode=wsl2 requires nested virtualization, which Azure Cobalt ARM64 VM sizes do not support",
      );
    }
    if (!defaults.allowAzurePromotedImage) {
      assertAzureWindowsARM64Image({ provider, target, architecture, azureImage });
    }
  }
  if (provider === "daytona" && architectureExplicit) {
    throw new Error(
      "brokered provider=daytona takes architecture from the configured Daytona snapshot",
    );
  }
  if (provider === "daytona" && (input.desktop || input.browser || input.code || input.tailscale)) {
    throw new Error(
      "brokered provider=daytona currently supports SSH, sync, and run only; desktop/browser/code/tailscale are unavailable",
    );
  }
  if (provider === "ovh" && (input.desktop || input.browser || input.code)) {
    throw new Error("provider=ovh does not support desktop, browser, or code leases");
  }
  if (provider === "daytona" && input.serverTypeExplicit) {
    throw new Error(
      "brokered provider=daytona takes CPU, memory, and disk from the configured Daytona snapshot",
    );
  }
  if (
    provider === "azure" &&
    target === "windows" &&
    (input.browser || input.code || input.tailscale)
  ) {
    throw new Error(
      "brokered azure target=windows currently supports SSH, sync, run, and desktop/VNC; browser/code/tailscale require Linux or AWS Windows where supported",
    );
  }
  if (target === "windows" && windowsMode === "wsl2" && input.desktop) {
    throw new Error(
      "brokered target=windows windowsMode=wsl2 does not support desktop/VNC; use windowsMode=normal for desktop/VNC or omit desktop for WSL2",
    );
  }
  const desktopEnv = normalizeDesktopEnv(input.desktopEnv);
  if ((desktopEnv === "wayland" || desktopEnv === "gnome") && input.desktop && target !== "linux") {
    throw new Error(`desktopEnv=${desktopEnv} requires target=linux`);
  }
  if (target === "macos") {
    if (provider !== "aws") {
      throw new Error(`unsupported target for brokered ${provider}: ${target}`);
    }
    if ((input.capacity?.market ?? "spot") !== "on-demand") {
      throw new Error("brokered aws target=macos requires capacity.market=on-demand");
    }
  }
  const machineClass = input.class ?? "beast";
  const awsNestedVirtualization = validatedAWSNestedVirtualization(input, {
    provider,
    target,
    windowsMode,
    architecture,
    machineClass,
  });
  const azureOSDisk = normalizeAzureOSDiskMode(input.azureOSDisk ?? defaults.azureOSDisk);
  const azureSnapshot = input.azureSnapshot ?? "";
  const serverTypeAzureOSDisk = azureSnapshot ? "managed" : azureOSDisk;
  const defaultServerType = awsNestedVirtualization
    ? (awsNestedVirtualizationInstanceTypeCandidatesForClass(machineClass)[0] ?? machineClass)
    : serverTypeForConfig(
        provider,
        target,
        windowsMode,
        machineClass,
        architecture,
        serverTypeAzureOSDisk,
      );
  // A class-selected serverType from a client that resolved it without nested
  // virtualization is replaced, so the lease stays inside supported families.
  const requestedServerType =
    awsNestedVirtualization &&
    !input.serverTypeExplicit &&
    input.serverType &&
    !awsInstanceTypeProvidesLinuxKVM(input.serverType)
      ? undefined
      : input.serverType;
  const serverType =
    provider === "daytona" ? "snapshot" : (requestedServerType ?? defaultServerType);
  if (input.serverType && provider !== "daytona") {
    validateArchitectureServerType(
      provider,
      target,
      architecture,
      architectureExplicit,
      serverType,
    );
  }
  const policy = defaults.leasePolicy ?? resolveLeasePolicy({});
  const { ttlSeconds, idleTimeoutSeconds, policyNotice } = clampLeaseDurations(input, policy);
  const awsSSHCIDRs =
    provider === "aws"
      ? validatedCIDRs(input.awsSSHCIDRs ?? [], "awsSSHCIDRs")
      : validCIDRs(input.awsSSHCIDRs ?? []);
  const awsInstanceTypes = validatedAWSInstanceTypes(input.awsInstanceTypes ?? []);
  if (awsNestedVirtualization) {
    const unsupported = awsInstanceTypes.filter((value) => !awsInstanceTypeProvidesLinuxKVM(value));
    if (unsupported.length > 0) {
      throw new InvalidAWSNestedVirtualizationError(
        `awsNestedVirtualization requires awsInstanceTypes with AWS nested virtualization or *.metal* sizes; ${unsupported.join(", ")} not supported`,
      );
    }
  }
  const capacityRequirements = normalizeCapacityRequirements(input.capacity);
  if (capacityRequirements && (provider !== "aws" || target !== "linux")) {
    throw new InvalidCapacityRequirementsError(
      "capacity minimums currently require provider=aws and target=linux",
    );
  }
  const awsPrivate = input.awsPrivate ?? false;
  const awsRequireSSM = input.awsRequireSSM ?? false;
  if ((awsPrivate || awsRequireSSM || awsInstanceTypes.length > 0) && provider !== "aws") {
    throw new Error("private AWS workspace settings require provider=aws");
  }
  if (awsPrivate && target !== "linux") {
    throw new Error("private AWS workspaces currently require target=linux");
  }
  if (awsPrivate && !awsRequireSSM) {
    throw new Error("private AWS workspaces require SSM management");
  }
  const gcpSSHCIDRs =
    provider === "gcp"
      ? validatedCIDRs(input.gcpSSHCIDRs ?? [], "gcpSSHCIDRs")
      : validCIDRs(input.gcpSSHCIDRs ?? []);
  const sshPublicKey = input.sshPublicKey?.trim() ?? "";
  if (!sshPublicKey && !awsPrivate) {
    throw new Error("sshPublicKey is required");
  }
  const sshUser = input.sshUser ?? defaultSSHUser(provider, target, windowsMode);
  const tailscaleExitNode = input.tailscaleExitNode?.trim() ?? "";
  const tailscaleExitNodeAllowLanAccess = input.tailscaleExitNodeAllowLanAccess ?? false;
  if (tailscaleExitNodeAllowLanAccess && !tailscaleExitNode) {
    throw new Error("tailscaleExitNodeAllowLanAccess requires tailscaleExitNode");
  }
  const requestedAWSRegion =
    typeof input.awsRegion === "string" ? input.awsRegion.trim() : input.awsRegion;
  const awsRegion = requireAWSRegion(requestedAWSRegion || "eu-west-1", "awsRegion");
  const capacityRegions =
    provider === "aws"
      ? uniqueStrings(
          (input.capacity?.regions ?? [])
            .filter((region) => typeof region !== "string" || region.trim() !== "")
            .map((region) => requireAWSRegion(region, "capacity.regions entry")),
        )
      : (input.capacity?.regions ?? []);
  return {
    ...(input.lifetimePolicy ? { lifetimePolicy: input.lifetimePolicy } : {}),
    provider,
    target,
    architecture,
    os,
    windowsMode,
    desktop: input.desktop ?? false,
    desktopEnv,
    browser: input.browser ?? false,
    imageRequirements,
    code: input.code ?? false,
    tailscale: input.tailscale ?? false,
    tailscaleTags: normalizeTailscaleTags(input.tailscaleTags ?? ["tag:crabbox"]),
    tailscaleHostname: input.tailscaleHostname ?? "",
    tailscaleAuthKey: "",
    tailscaleInstallMode: "package",
    tailscaleVersion: "",
    tailscaleSHA256: { amd64: "", arm64: "" },
    tailscaleExitNode,
    tailscaleExitNodeAllowLanAccess,
    profile: input.profile ?? "default",
    class: machineClass,
    serverType,
    serverTypeExplicit: input.serverTypeExplicit ?? false,
    hostID: input.hostId ?? input.hostID ?? "",
    location: input.location ?? "fsn1",
    image: input.image ?? linuxOSImage?.hetznerImage ?? "ubuntu-24.04",
    awsRegion,
    ...(input.awsRegionOnly === true ? { awsRegionOnly: true } : {}),
    ...(input.awsPreservePromotedRoot === true ? { awsPreservePromotedRoot: true } : {}),
    awsAMI: input.awsAMI ?? "",
    awsUseStockImage,
    ...(awsNestedVirtualization ? { awsNestedVirtualization } : {}),
    awsPromotedAMIs: {},
    awsSnapshot: input.awsSnapshot ?? "",
    awsSGID: input.awsSGID ?? "",
    awsSGName: "",
    awsSubnetID: input.awsSubnetID ?? "",
    awsProfile: input.awsProfile ?? "",
    awsRootGB: input.awsRootGB ?? 0,
    awsInstanceTypes,
    awsPrivate,
    awsRequireSSM,
    awsSSMBootstrapCommand: input.awsSSMBootstrapCommand ?? "",
    awsSSMLogGroup: input.awsSSMLogGroup ?? "",
    awsSSHCIDRs,
    awsSSHCIDRsPinned: input.awsSSHCIDRsPinned ?? (input.awsSSHCIDRs?.length ?? 0) > 0,
    awsMacHostID: input.awsMacHostID ?? "",
    azureLocation: input.azureLocation ?? "",
    azureImage,
    azureImageExplicit,
    azureSnapshot,
    azureOSDisk,
    gcpProject: input.gcpProject ?? "",
    gcpZone: input.gcpZone ?? "",
    ...(provider === "ovh" ? { ovhRegion: input.ovhRegion?.trim() ?? "" } : {}),
    gcpImage: input.gcpImage ?? (osExplicit ? (linuxOSImage?.gcpImage ?? "") : ""),
    gcpMachineImage: input.gcpMachineImage ?? "",
    gcpSnapshot: input.gcpSnapshot ?? "",
    gcpNetwork: input.gcpNetwork ?? "",
    gcpSubnet: input.gcpSubnet ?? "",
    gcpTags: uniqueStrings(input.gcpTags ?? []),
    gcpSSHCIDRs,
    gcpRootGB: input.gcpRootGB ?? 0,
    gcpServiceAccount: input.gcpServiceAccount ?? "",
    capacityMarket: input.capacity?.market ?? "spot",
    ...(capacityRequirements ? { capacityRequirements } : {}),
    capacityStrategy: input.capacity?.strategy ?? "most-available",
    capacityFallback: input.capacity?.fallback ?? "on-demand-after-120s",
    capacityRegions,
    capacityAvailabilityZones: input.capacity?.availabilityZones ?? [],
    capacityHints: input.capacity?.hints ?? true,
    sshUser,
    sshPort: provider === "daytona" ? "22" : (input.sshPort ?? "2222"),
    sshFallbackPorts: provider === "daytona" ? [] : validPorts(input.sshFallbackPorts ?? ["22"]),
    providerKey: input.providerKey?.trim() ?? "",
    workRoot:
      input.workRoot ??
      (provider === "daytona"
        ? "/home/daytona/crabbox"
        : defaultWorkRoot(target, windowsMode, sshUser)),
    ttlSeconds,
    idleTimeoutSeconds,
    leasePolicy: policy,
    ...(policyNotice ? { policyNotice } : {}),
    keep: input.keep ?? false,
    sshPublicKey,
    sshHostPrivateKey: "",
    sshHostPublicKey: "",
    pond: requestedPondName(input.pond ?? ""),
    exposedPorts: normalizeExposedPorts(input.exposedPorts ?? []),
  };
}

// normalizePondName mirrors the Go-side helper in internal/cli/pond.go. The
// `pond` label is a reserved provider-label key that groups leases for
// peer discovery and lifecycle commands.
export function normalizePondName(value: string): string {
  const normalized = value.toLowerCase().trim();
  const output: string[] = [];
  let lastDash = false;
  for (const char of normalized) {
    const code = char.charCodeAt(0);
    const isLetter = code >= 97 && code <= 122;
    const isDigit = code >= 48 && code <= 57;
    if (isLetter || isDigit) {
      output.push(char);
      lastDash = false;
      continue;
    }
    if (!lastDash) {
      output.push("-");
      lastDash = true;
    }
  }
  let start = 0;
  let end = output.length;
  while (output[start] === "-") {
    start += 1;
  }
  while (end > start && output[end - 1] === "-") {
    end -= 1;
  }
  return output.slice(start, end).join("");
}

function requestedPondName(value: string): string {
  if (value.trim() === "") {
    return "";
  }
  const name = normalizePondName(value);
  if (!name) {
    throw new Error("pond must contain at least one letter or digit");
  }
  if (name.length > maxRequestedPondNameLength) {
    throw new Error(
      `pond must be ${maxRequestedPondNameLength} characters or fewer after normalization`,
    );
  }
  return name;
}

export function normalizeDesktopEnv(value: string | undefined): "xfce" | "wayland" | "gnome" {
  const normalized = (value ?? "").trim().toLowerCase();
  switch (normalized) {
    case "":
    case "xfce":
      return "xfce";
    case "wayland":
      return "wayland";
    case "gnome":
      return "gnome";
    default:
      throw new Error("desktopEnv must be xfce, wayland, or gnome");
  }
}

export function normalizeArchitecture(value: string | undefined): Architecture {
  const normalized = (value ?? "").trim().toLowerCase();
  switch (normalized) {
    case "":
    case "amd64":
    case "x86_64":
    case "x64":
      return "amd64";
    case "arm64":
    case "aarch64":
      return "arm64";
    default:
      throw new Error("architecture must be amd64 or arm64");
  }
}

function inferArchitectureForServerType(
  provider: Provider,
  target: TargetOS,
  serverType: string | undefined,
  fallback: Architecture,
): Architecture {
  if (!serverType) {
    return fallback;
  }
  if (
    provider === "azure" &&
    (target === "linux" || target === "windows") &&
    azureVMSizeIsARM64(serverType)
  ) {
    return "arm64";
  }
  if (provider === "aws" && target === "linux" && awsInstanceTypeIsARM64(serverType)) {
    return "arm64";
  }
  return fallback;
}

function validateArchitectureServerType(
  provider: Provider,
  target: TargetOS,
  architecture: Architecture,
  architectureExplicit: boolean,
  serverType: string,
): void {
  if (target !== "linux" && !(provider === "azure" && target === "windows")) {
    return;
  }
  const serverTypeARM64 =
    (provider === "azure" && azureVMSizeIsARM64(serverType)) ||
    (provider === "aws" && awsInstanceTypeIsARM64(serverType));
  if (architecture === "arm64" && !serverTypeARM64) {
    throw new Error(
      `architecture=arm64 requires an ARM64 ${providerServerTypeName(provider)}; ${serverType} is not ARM64`,
    );
  }
  if (architectureExplicit && architecture === "amd64" && serverTypeARM64) {
    throw new Error(
      `architecture=amd64 requires an amd64 ${providerServerTypeName(provider)}; ${serverType} is ARM64`,
    );
  }
}

function providerServerTypeName(provider: Provider): string {
  if (provider === "azure") {
    return "Azure VM size";
  }
  if (provider === "aws") {
    return "AWS instance type";
  }
  return "server type";
}

export function assertAzureWindowsARM64Image(
  config: Pick<LeaseConfig, "provider" | "target" | "architecture" | "azureImage">,
): void {
  if (
    config.provider === "azure" &&
    config.target === "windows" &&
    config.architecture === "arm64" &&
    !azureWindowsARM64HasExplicitImage(config.azureImage)
  ) {
    throw new Error(
      "brokered provider=azure target=windows architecture=arm64 requires azureImage with an ARM64 Windows image; the built-in Windows default is x64",
    );
  }
}

function azureWindowsARM64HasExplicitImage(image: string | undefined): boolean {
  const normalized = image?.trim() ?? "";
  if (!normalized) return false;
  const defaultImages = new Set([
    "MicrosoftWindowsServer:windowsserver2022:2022-datacenter-smalldisk-g2:latest",
    "Canonical:0001-com-ubuntu-server-jammy:22_04-lts-gen2:latest",
    "Canonical:0001-com-ubuntu-server-noble:24_04-lts-gen2:latest",
    osImageSpec("ubuntu:24.04").azureImage,
    osImageSpec("ubuntu:24.04").azureArm64Image,
    osImageSpec("ubuntu:26.04").azureImage,
    osImageSpec("ubuntu:26.04").azureArm64Image,
  ]);
  return !defaultImages.has(normalized);
}

export function awsPromotedAMIConfigKey(region: string, serverType: string): string {
  return `${region.trim().toLowerCase()}\0${serverType.trim().toLowerCase()}`;
}

export class InvalidAzureOSDiskModeError extends Error {}

export function normalizeAzureOSDiskMode(value: string | undefined): AzureOSDiskMode {
  const normalized = (value ?? "").trim().toLowerCase();
  switch (normalized) {
    case "":
    case "managed":
      return "managed";
    case "auto":
      return "managed";
    case "ephemeral":
      return "ephemeral";
    case "ephemeral-preview":
      throw new InvalidAzureOSDiskModeError(
        "azureOSDisk=ephemeral-preview has been removed; use ephemeral (--azure-os-disk ephemeral)",
      );
    default:
      throw new InvalidAzureOSDiskModeError("azureOSDisk must be auto, managed, or ephemeral");
  }
}

function defaultWorkRoot(target: TargetOS, windowsMode: WindowsMode, sshUser: string): string {
  if (target === "macos") {
    return `/Users/${sshUser || "ec2-user"}/crabbox`;
  }
  if (target === "windows" && windowsMode === "normal") {
    return "C:\\crabbox";
  }
  return "/work/crabbox";
}

function defaultSSHUser(provider: Provider, target: TargetOS, windowsMode: WindowsMode): string {
  if (provider === "daytona") {
    return "daytona";
  }
  if (provider === "aws" && target === "macos") {
    return "ec2-user";
  }
  if (provider === "aws" && target === "windows" && windowsMode === "wsl2") {
    return "Administrator";
  }
  return "crabbox";
}

function unsupportedManagedTargetMessage(provider: Provider, target: TargetOS): string {
  if (provider === "azure") {
    if (target === "macos") {
      return "brokered azure managed provisioning supports target=linux and Windows only; use brokered aws with an EC2 Mac Dedicated Host or provider=ssh for existing macOS hosts";
    }
    return "brokered azure managed provisioning supports target=linux and Windows only";
  }
  if (provider === "gcp") {
    if (target === "macos") {
      return "brokered gcp managed provisioning supports target=linux only; use brokered aws with an EC2 Mac Dedicated Host or provider=ssh for existing macOS hosts";
    }
    return "brokered gcp managed provisioning supports target=linux only";
  }
  if (target === "windows") {
    return `brokered ${provider} managed provisioning supports target=linux only; use brokered aws for managed Windows or provider=ssh for existing Windows hosts`;
  }
  if (target === "macos") {
    return `brokered ${provider} managed provisioning supports target=linux only; use brokered aws with an EC2 Mac Dedicated Host or provider=ssh for existing macOS hosts`;
  }
  return `brokered ${provider} managed provisioning supports target=linux only`;
}

export function azureLocationFor(
  env: { CRABBOX_AZURE_LOCATION?: string },
  override: string,
): string {
  return override.trim() || env.CRABBOX_AZURE_LOCATION?.trim() || "eastus";
}

export function normalizeTailscaleTags(values: string[]): string[] {
  return uniqueStrings(
    values
      .map((value) => value.trim().toLowerCase())
      .filter((value) => /^tag:[a-z0-9_-]{1,63}$/.test(value)),
  );
}

function normalizeTarget(value: string): TargetOS {
  const target = parseTarget(value);
  if (target) return target;
  throw new Error(`target must be linux, macos, or windows`);
}

export function parseTarget(value: string): TargetOS | undefined {
  const normalized = value.trim().toLowerCase();
  if (normalized === "" || normalized === "linux" || normalized === "ubuntu") {
    return "linux";
  }
  if (
    normalized === "mac" ||
    normalized === "macos" ||
    normalized === "darwin" ||
    normalized === "osx"
  ) {
    return "macos";
  }
  if (normalized === "win" || normalized === "windows") {
    return "windows";
  }
  return undefined;
}

function normalizeWindowsMode(value: string): WindowsMode {
  const normalized = value.trim().toLowerCase();
  if (
    normalized === "" ||
    normalized === "normal" ||
    normalized === "native" ||
    normalized === "powershell"
  ) {
    return "normal";
  }
  if (normalized === "wsl" || normalized === "wsl2") {
    return "wsl2";
  }
  throw new Error(`windowsMode must be normal or wsl2`);
}

export function sshPorts(config: Pick<LeaseConfig, "sshPort" | "sshFallbackPorts">): string[] {
  return uniqueStrings([config.sshPort, ...config.sshFallbackPorts]);
}

export function validCIDRs(values: string[]): string[] {
  const cidrs = values.map((value) => value.trim()).filter(Boolean);
  return cidrs.filter(isValidCIDR);
}

export function validatedCIDRs(values: string[], fieldName: string): string[] {
  const cidrs = values.map((value) => value.trim()).filter(Boolean);
  const valid = cidrs.filter(isValidCIDR);
  if (valid.length !== cidrs.length) {
    throw new Error(`${fieldName} entries must be valid IPv4 or IPv6 CIDR ranges`);
  }
  return valid;
}

export function validatedAWSInstanceTypes(values: string[]): string[] {
  const normalized = uniqueStrings(values.map((value) => value.trim()).filter(Boolean));
  if (
    normalized.length > 8 ||
    normalized.some(
      (value) => value.length > 64 || !/^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$/i.test(value),
    )
  ) {
    throw new Error("awsInstanceTypes must contain at most 8 valid EC2 instance types");
  }
  return normalized;
}

function isValidCIDR(cidr: string): boolean {
  const firstSlash = cidr.indexOf("/");
  if (firstSlash <= 0 || firstSlash !== cidr.lastIndexOf("/")) {
    return false;
  }
  const address = cidr.slice(0, firstSlash);
  const prefixText = cidr.slice(firstSlash + 1);
  if (!/^[0-9]+$/.test(prefixText)) {
    return false;
  }
  const prefix = Number(prefixText);
  if (address.includes(":")) {
    return prefix >= 0 && prefix <= 128 && isValidIPv6Address(address);
  }
  return prefix >= 0 && prefix <= 32 && isValidIPv4Address(address);
}

function isValidIPv4Address(address: string): boolean {
  const parts = address.split(".");
  return (
    parts.length === 4 &&
    parts.every((part) => {
      if (!/^[0-9]{1,3}$/.test(part)) {
        return false;
      }
      const octet = Number(part);
      return Number.isInteger(octet) && octet >= 0 && octet <= 255;
    })
  );
}

function isValidIPv6Address(address: string): boolean {
  if (!/^[0-9A-Fa-f:.]+$/.test(address)) {
    return false;
  }
  if (["[", "]", "@", "/", "?", "#"].some((delimiter) => address.includes(delimiter))) {
    return false;
  }
  try {
    const parsed = new URL(`http://[${address}]/`);
    return (
      parsed.hostname !== "" &&
      parsed.username === "" &&
      parsed.password === "" &&
      parsed.search === "" &&
      parsed.hash === "" &&
      parsed.pathname === "/"
    );
  } catch {
    return false;
  }
}

function validPorts(values: string[]): string[] {
  return uniqueStrings(
    values
      .map((value) => value.trim())
      .filter((value) => /^[1-9][0-9]{0,4}$/.test(value) && Number(value) <= 65_535),
  );
}

function normalizeExposedPorts(values: string[]): string[] {
  const seen = new Set<number>();
  for (const raw of values) {
    if (raw.trim() === "") {
      throw new Error("exposedPorts values must not be empty");
    }
    const parts = raw
      .split(",")
      .map((part) => part.trim())
      .filter(Boolean);
    if (parts.length === 0) {
      throw new Error("exposedPorts values must not be empty");
    }
    for (const part of parts) {
      if (!/^[1-9][0-9]*$/.test(part)) {
        throw new Error(`exposedPorts value ${part} must be a TCP port in 1..${maxExposedPort}`);
      }
      const port = Number(part);
      if (!Number.isSafeInteger(port) || port <= 0 || port > maxExposedPort) {
        throw new Error(`exposedPorts value ${part} must be a TCP port in 1..${maxExposedPort}`);
      }
      seen.add(port);
    }
  }
  if (seen.size > maxExposedPortsPerLease) {
    throw new Error(`exposedPorts accepts at most ${maxExposedPortsPerLease} distinct ports`);
  }
  return [...seen].toSorted((left, right) => left - right).map((port) => String(port));
}

function uniqueStrings(values: string[]): string[] {
  return [...new Set(values.filter(Boolean))];
}

export function serverTypeForClass(machineClass: string): string {
  return serverTypeCandidatesForClass(machineClass)[0] ?? machineClass;
}

export function serverTypeForProviderClass(provider: Provider, machineClass: string): string {
  if (provider === "daytona") {
    return "snapshot";
  }
  if (provider === "ovh") {
    return ovhDefaultFlavor;
  }
  if (provider === "aws") {
    return awsInstanceTypeCandidatesForClass(machineClass)[0] ?? machineClass;
  }
  if (provider === "azure") {
    return azureVMSizeCandidatesForClass(machineClass)[0] ?? machineClass;
  }
  if (provider === "gcp") {
    return gcpMachineTypeCandidatesForClass(machineClass)[0] ?? machineClass;
  }
  return serverTypeForClass(machineClass);
}

export function serverTypeForConfig(
  provider: Provider,
  target: TargetOS,
  windowsMode: WindowsMode,
  machineClass: string,
  architecture: Architecture = "amd64",
  azureOSDisk: AzureOSDiskMode = "managed",
): string {
  if (provider === "daytona") {
    return "snapshot";
  }
  if (provider === "ovh") {
    return ovhDefaultFlavor;
  }
  if (provider === "aws") {
    return (
      awsInstanceTypeCandidatesForTargetClass(target, machineClass, windowsMode, architecture)[0] ??
      machineClass
    );
  }
  if (provider === "azure") {
    return (
      azureVMSizeCandidatesForTargetClass(
        target,
        machineClass,
        windowsMode,
        architecture,
        azureOSDisk,
      )[0] ?? machineClass
    );
  }
  if (provider === "gcp") {
    return gcpMachineTypeCandidatesForClass(machineClass)[0] ?? machineClass;
  }
  return serverTypeForClass(machineClass);
}

function candidatesForClass(
  table: Readonly<Record<string, readonly string[]>>,
  machineClass: string,
): string[] {
  if (typeof machineClass !== "string" || !Object.hasOwn(table, machineClass)) {
    return [machineClass];
  }
  return [...(table[machineClass] ?? [])];
}

// Mirror internal/cli/gcp.go; config.test.ts checks the canonical family set.
export const gcpHyperdiskOnlyFamilies: ReadonlySet<string> = new Set([
  "a3-ultragpu",
  "a4",
  "a4x",
  "c4",
  "c4a",
  "c4d",
  "c4n",
  "g4",
  "h4d",
  "m4",
  "m4n",
  "n4",
  "n4a",
  "n4d",
  "x4",
  "x5",
  "z4d",
]);

export function gcpBootDiskTypeForMachineType(machineType: string): string {
  const name = machineType.slice(machineType.lastIndexOf("/") + 1);
  const [family = "", variant = ""] = name.toLowerCase().split("-", 2);
  return gcpHyperdiskOnlyFamilies.has(family) ||
    gcpHyperdiskOnlyFamilies.has(`${family}-${variant}`)
    ? "hyperdisk-balanced"
    : "pd-balanced";
}

const gcpMachineTypeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: ["c4-standard-4", "c3-standard-4", "n2-standard-4", "n2d-standard-4"],
  small: ["c4-standard-8", "c3-standard-8", "n2-standard-8", "n2d-standard-8", "c4-standard-4"],
  standard: ["c4-standard-32", "c3-standard-22", "n2-standard-32", "n2d-standard-32"],
  fast: ["c4-standard-64", "c3-standard-44", "n2-standard-64", "n2d-standard-64", "c4-standard-32"],
  large: [
    "c4-standard-96",
    "c3-standard-88",
    "n2-standard-80",
    "n2d-standard-96",
    "c4-standard-64",
  ],
  beast: [
    "c4-standard-192",
    "c4-standard-96",
    "c3-standard-176",
    "c3-standard-88",
    "n2d-standard-224",
    "n2-standard-128",
  ],
};

export function gcpMachineTypeCandidatesForClass(machineClass: string): string[] {
  return candidatesForClass(gcpMachineTypeCandidates, machineClass);
}

export function azureVMSizeCandidatesForTargetClass(
  target: TargetOS,
  machineClass: string,
  windowsMode: WindowsMode = "normal",
  architecture: Architecture = "amd64",
  azureOSDisk: AzureOSDiskMode = "managed",
): string[] {
  let candidates: string[];
  if (target === "linux") {
    candidates = azureVMSizeCandidatesForArchitectureClass(architecture, machineClass);
  } else if (target === "windows" && (windowsMode === "normal" || windowsMode === "wsl2")) {
    candidates =
      architecture === "arm64"
        ? windowsMode === "wsl2"
          ? providerClassLiteralCandidates(machineClass)
          : azureARM64VMSizeCandidatesForClass(machineClass)
        : azureWindowsVMSizeCandidatesForClass(machineClass);
  } else {
    candidates = providerClassLiteralCandidates(machineClass);
  }
  if (azureOSDisk === "ephemeral") {
    return azureEphemeralFullCachingCandidates(target, candidates, architecture, windowsMode);
  }
  return candidates;
}

export function azureVMSizeCandidatesForClass(machineClass: string): string[] {
  return azureVMSizeCandidatesForArchitectureClass("amd64", machineClass);
}

const azureVMSizeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: [
    "Standard_D2ads_v6",
    "Standard_D2ds_v6",
    "Standard_D2ads_v5",
    "Standard_D2ds_v5",
    "Standard_F2s_v2",
  ],
  small: [
    "Standard_D8ads_v6",
    "Standard_D8ds_v6",
    "Standard_F8s_v2",
    "Standard_D8ads_v5",
    "Standard_D8ds_v5",
    "Standard_D4ads_v6",
    "Standard_D4ds_v6",
    "Standard_F4s_v2",
  ],
  standard: [
    "Standard_D32ads_v6",
    "Standard_D32ds_v6",
    "Standard_F32s_v2",
    "Standard_D32ads_v5",
    "Standard_D32ds_v5",
    "Standard_D16ads_v6",
    "Standard_D16ds_v6",
    "Standard_F16s_v2",
  ],
  fast: [
    "Standard_D64ads_v6",
    "Standard_D64ds_v6",
    "Standard_F64s_v2",
    "Standard_D64ads_v5",
    "Standard_D64ds_v5",
    "Standard_D48ads_v6",
    "Standard_D48ds_v6",
    "Standard_F48s_v2",
    "Standard_D32ads_v6",
    "Standard_D32ds_v6",
    "Standard_F32s_v2",
  ],
  large: [
    "Standard_D96ads_v6",
    "Standard_D96ds_v6",
    "Standard_D96ads_v5",
    "Standard_D96ds_v5",
    "Standard_D64ads_v6",
    "Standard_D64ds_v6",
    "Standard_F64s_v2",
    "Standard_D48ads_v6",
    "Standard_D48ds_v6",
    "Standard_F48s_v2",
  ],
  beast: [
    "Standard_D192ds_v6",
    "Standard_D128ds_v6",
    "Standard_D96ads_v6",
    "Standard_D96ds_v6",
    "Standard_D96ads_v5",
    "Standard_D96ds_v5",
    "Standard_D64ads_v6",
    "Standard_D64ds_v6",
    "Standard_F64s_v2",
  ],
};

export function azureVMSizeCandidatesForArchitectureClass(
  architecture: Architecture,
  machineClass: string,
): string[] {
  if (architecture === "arm64") {
    return azureARM64VMSizeCandidatesForClass(machineClass);
  }
  return candidatesForClass(azureVMSizeCandidates, machineClass);
}

const azureARM64VMSizeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: ["Standard_D2pds_v6", "Standard_D2ps_v6"],
  small: ["Standard_D8pds_v6", "Standard_D8ps_v6", "Standard_D4pds_v6", "Standard_D4ps_v6"],
  standard: ["Standard_D32pds_v6", "Standard_D32ps_v6", "Standard_D16pds_v6", "Standard_D16ps_v6"],
  fast: [
    "Standard_D64pds_v6",
    "Standard_D64ps_v6",
    "Standard_D48pds_v6",
    "Standard_D48ps_v6",
    "Standard_D32pds_v6",
    "Standard_D32ps_v6",
  ],
  large: [
    "Standard_D96pds_v6",
    "Standard_D96ps_v6",
    "Standard_D64pds_v6",
    "Standard_D64ps_v6",
    "Standard_D48pds_v6",
    "Standard_D48ps_v6",
  ],
  beast: ["Standard_D96pds_v6", "Standard_D96ps_v6", "Standard_D64pds_v6", "Standard_D64ps_v6"],
};

export function azureARM64VMSizeCandidatesForClass(machineClass: string): string[] {
  return candidatesForClass(azureARM64VMSizeCandidates, machineClass);
}

export function azureVMSizeIsARM64(vmSize: string): boolean {
  const normalized = vmSize.trim().toLowerCase();
  return (
    normalized.includes("ps_v6") ||
    normalized.includes("pds_v6") ||
    normalized.includes("pls_v6") ||
    normalized.includes("plds_v6")
  );
}

export function azureSupportsEphemeralOS(vmSize: string): boolean {
  const normalized = vmSize.toLowerCase();
  if (normalized.startsWith("standard_f") && normalized.endsWith("s_v2")) {
    return true;
  }
  if (normalized.includes("pds_v6") || normalized.includes("plds_v6")) {
    return true;
  }
  if (
    (normalized.startsWith("standard_d") || normalized.startsWith("standard_e")) &&
    (normalized.includes("ds_v5") || normalized.includes("ds_v6"))
  ) {
    return true;
  }
  return false;
}

export function azureSupportsEphemeralFullCaching(vmSize: string): boolean {
  return azureSupportsEphemeralOS(vmSize) && azureFullCachingSeriesEligible(vmSize);
}

export function azureFullCachingSeriesEligible(vmSize: string): boolean {
  const cores = azureVMSizeVCPUCount(vmSize);
  return (
    cores !== undefined &&
    cores >= 8 &&
    /^standard_(?:[nlmh][a-z]*[0-9]+[^ ]*|[de][a-z]*[0-9]+[^ ]*_v[567]|f[a-z]*[0-9]+[^ ]*_v[67])$/.test(
      vmSize.trim().toLowerCase(),
    )
  );
}

function azureVMSizeVCPUCount(vmSize: string): number | undefined {
  const match = vmSize
    .trim()
    .toLowerCase()
    .match(/^standard_[a-z]+(\d+)(?:-(\d+))?/);
  if (!match?.[1]) return undefined;
  // Constrained sizes put the active vCPU count after the base count.
  return Number.parseInt(match[2] ?? match[1], 10);
}

function azureEphemeralFullCachingCandidates(
  target: TargetOS,
  candidates: string[],
  architecture: Architecture = "amd64",
  windowsMode: WindowsMode = "normal",
): string[] {
  const filtered = candidates.filter(azureSupportsEphemeralFullCaching);
  if (filtered.length > 0) return filtered;
  if (target === "windows") {
    return [
      ...azureVMSizeCandidatesForTargetClass(target, "large", windowsMode, architecture),
      ...azureVMSizeCandidatesForTargetClass(target, "beast", windowsMode, architecture),
    ]
      .filter((value, index, values) => values.indexOf(value) === index)
      .filter(azureSupportsEphemeralFullCaching);
  }
  return candidates;
}

const azureWindowsVMSizeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: [
    "Standard_D2ads_v6",
    "Standard_D2ds_v6",
    "Standard_D2ads_v5",
    "Standard_D2ds_v5",
    "Standard_D2as_v6",
  ],
  small: [
    "Standard_D8ads_v6",
    "Standard_D8ds_v6",
    "Standard_D8ads_v5",
    "Standard_D8ds_v5",
    "Standard_D8as_v6",
  ],
  standard: [
    "Standard_D2ads_v6",
    "Standard_D2ds_v6",
    "Standard_D2ads_v5",
    "Standard_D2ds_v5",
    "Standard_D2as_v6",
  ],
  fast: [
    "Standard_D4ads_v6",
    "Standard_D4ds_v6",
    "Standard_D4ads_v5",
    "Standard_D4ds_v5",
    "Standard_D4as_v6",
  ],
  large: [
    "Standard_D8ads_v6",
    "Standard_D8ds_v6",
    "Standard_D8ads_v5",
    "Standard_D8ds_v5",
    "Standard_D8as_v6",
  ],
  beast: [
    "Standard_D16ads_v6",
    "Standard_D16ds_v6",
    "Standard_D16ads_v5",
    "Standard_D16ds_v5",
    "Standard_D8ads_v6",
  ],
};

export function azureWindowsVMSizeCandidatesForClass(machineClass: string): string[] {
  return candidatesForClass(azureWindowsVMSizeCandidates, machineClass);
}

export function awsInstanceTypeCandidatesForTargetClass(
  target: TargetOS,
  machineClass: string,
  windowsMode: WindowsMode = "normal",
  architecture: Architecture = "amd64",
  nestedVirtualization = false,
): string[] {
  if (nestedVirtualization && target === "linux") {
    const candidates = awsNestedVirtualizationInstanceTypeCandidatesForClass(machineClass);
    if (candidates.length > 0) return candidates;
    return !isCanonicalProviderClass(machineClass) && awsInstanceTypeProvidesLinuxKVM(machineClass)
      ? [machineClass]
      : [];
  }
  if (target === "macos") {
    return awsMacOSInstanceTypeCandidates;
  }
  if (target === "windows") {
    if (architecture === "arm64") {
      return providerClassLiteralCandidates(machineClass);
    }
    if (windowsMode === "wsl2") {
      switch (machineClass) {
        case "tiny":
          return ["m8i.large", "m8i-flex.large", "c8i.xlarge", "r8i.large"];
        case "small":
          return [
            "c8i.2xlarge",
            "m8i.xlarge",
            "m8i-flex.xlarge",
            "r8i.large",
            "c8i.xlarge",
            "m8i.large",
          ];
        case "standard":
          return ["m8i.large", "m8i-flex.large", "c8i.large", "r8i.large"];
        case "fast":
          return ["m8i.xlarge", "m8i-flex.xlarge", "c8i.xlarge", "r8i.xlarge", "m8i.large"];
        case "large":
          return ["m8i.2xlarge", "m8i-flex.2xlarge", "c8i.2xlarge", "r8i.2xlarge", "m8i.large"];
        case "beast":
          return [
            "m8i.4xlarge",
            "m8i-flex.4xlarge",
            "c8i.4xlarge",
            "r8i.4xlarge",
            "m8i.2xlarge",
            "m8i.large",
          ];
        default:
          return [machineClass];
      }
    }
    switch (machineClass) {
      case "tiny":
        return ["m7a.large", "m7i.large", "t3.large"];
      case "small":
        return ["c7a.2xlarge", "c7i.2xlarge", "m7a.xlarge", "m7i.xlarge", "t3.xlarge", "t3.large"];
      case "standard":
        return ["m7i.large", "m7a.large", "t3.large"];
      case "fast":
        return ["m7i.xlarge", "m7a.xlarge", "t3.xlarge", "t3.large"];
      case "large":
        return ["m7i.2xlarge", "m7a.2xlarge", "t3.2xlarge", "t3.large"];
      case "beast":
        return ["m7i.4xlarge", "m7a.4xlarge", "m7i.2xlarge", "t3.large"];
      default:
        return [machineClass];
    }
  }
  return awsInstanceTypeCandidatesForArchitectureClass(architecture, machineClass);
}

const canonicalProviderClasses = new Set(["tiny", "small", "standard", "fast", "large", "beast"]);

export function isCanonicalProviderClass(machineClass: string): boolean {
  return canonicalProviderClasses.has(machineClass);
}

export function concreteStoredServerType(serverType: string, machineClass: string): string {
  return serverType !== machineClass && !isCanonicalProviderClass(serverType) && serverType.trim()
    ? serverType
    : "";
}

export function uniqueProviderMachineCandidates(values: string[]): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const value of values) {
    if (!value.trim() || seen.has(value)) continue;
    seen.add(value);
    out.push(value);
  }
  return out;
}

export function implicitProviderMachineCandidates(
  config: Pick<LeaseConfig, "class" | "serverType">,
  profileCandidates: string[],
): string[] {
  const storedType = concreteStoredServerType(config.serverType, config.class);
  if (profileCandidates.length === 0 && isCanonicalProviderClass(config.class)) {
    return storedType ? [storedType] : [];
  }
  const candidates = profileCandidates.length > 0 ? profileCandidates : [config.class];
  return storedType ? uniqueProviderMachineCandidates([storedType, ...candidates]) : candidates;
}

function providerClassLiteralCandidates(machineClass: string): string[] {
  return isCanonicalProviderClass(machineClass) ? [] : [machineClass];
}

const serverTypeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: ["ccx13", "cpx22", "cx23"],
  small: ["ccx23", "cpx32", "cx33"],
  standard: ["ccx33", "cpx62", "cx53"],
  fast: ["ccx43", "cpx62", "cx53"],
  large: ["ccx53", "ccx43", "cpx62", "cx53"],
  beast: ["ccx63", "ccx53", "ccx43", "cpx62", "cx53"],
};

export function serverTypeCandidatesForClass(machineClass: string): string[] {
  return candidatesForClass(serverTypeCandidates, machineClass);
}

export function awsInstanceTypeCandidatesForClass(machineClass: string): string[] {
  return awsInstanceTypeCandidatesForArchitectureClass("amd64", machineClass);
}

const awsInstanceTypeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: ["m7a.large", "m7i.large", "c7a.xlarge", "c7i.xlarge", "t3.small"],
  small: ["c7a.2xlarge", "c7i.2xlarge", "m7a.xlarge", "m7i.xlarge", "c7a.xlarge", "t3.small"],
  standard: ["c7a.8xlarge", "c7i.8xlarge", "m7a.8xlarge", "m7i.8xlarge", "c7a.4xlarge", "t3.small"],
  fast: [
    "c7a.16xlarge",
    "c7i.16xlarge",
    "m7a.16xlarge",
    "m7i.16xlarge",
    "c7a.12xlarge",
    "c7a.8xlarge",
    "t3.small",
  ],
  large: [
    "c7a.24xlarge",
    "c7i.24xlarge",
    "m7a.24xlarge",
    "m7i.24xlarge",
    "r7a.24xlarge",
    "c7a.16xlarge",
    "c7a.12xlarge",
    "t3.small",
  ],
  beast: [
    "c7a.48xlarge",
    "c7i.48xlarge",
    "m7a.48xlarge",
    "m7i.48xlarge",
    "r7a.48xlarge",
    "c7a.32xlarge",
    "m7a.32xlarge",
    "c7a.24xlarge",
    "c7a.16xlarge",
    "t3.small",
  ],
};

export function awsInstanceTypeCandidatesForArchitectureClass(
  architecture: Architecture,
  machineClass: string,
): string[] {
  if (architecture === "arm64") {
    return awsARM64InstanceTypeCandidatesForClass(machineClass);
  }
  return candidatesForClass(awsInstanceTypeCandidates, machineClass);
}

const awsARM64InstanceTypeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: ["m7g.large", "c7g.xlarge", "r7g.large", "t4g.small"],
  small: ["c7g.2xlarge", "m7g.xlarge", "r7g.large", "c7g.xlarge", "t4g.small"],
  standard: ["c7g.8xlarge", "m7g.8xlarge", "r7g.8xlarge", "c7g.4xlarge", "t4g.small"],
  fast: [
    "c7g.16xlarge",
    "m7g.16xlarge",
    "r7g.16xlarge",
    "c7g.12xlarge",
    "c7g.8xlarge",
    "t4g.small",
  ],
  large: ["c7g.16xlarge", "m7g.16xlarge", "r7g.16xlarge", "c7g.12xlarge", "t4g.small"],
  beast: ["c7g.16xlarge", "m7g.16xlarge", "r7g.16xlarge", "c7g.12xlarge", "t4g.small"],
};

export function awsARM64InstanceTypeCandidatesForClass(machineClass: string): string[] {
  return candidatesForClass(awsARM64InstanceTypeCandidates, machineClass);
}

export function awsInstanceTypeIsARM64(instanceType: string): boolean {
  const family = instanceType.trim().toLowerCase().split(".")[0] ?? "";
  if (["a1", "g5g", "hpc7g", "i4g", "im4gn", "is4gen", "t4g", "x2gd"].includes(family)) {
    return true;
  }
  return /^[cmr][0-9]+g[dn]?$/.test(family);
}

export function parsedPolicyOverrides(env: Partial<Env>): PolicyOverrides | undefined {
  if (!env.CRABBOX_LEASE_POLICY_OVERRIDES) return {};
  try {
    const value: unknown = JSON.parse(env.CRABBOX_LEASE_POLICY_OVERRIDES);
    return isLeasePolicyOverrides(value) ? value : undefined;
  } catch {
    return undefined;
  }
}

// Pure validation lets the coordinator log once at construction, without logging on every read.
export function leasePolicyOverridesInvalid(env: Partial<Env>): boolean {
  return parsedPolicyOverrides(env) === undefined;
}

export function resolveLeasePolicy(env: Partial<Env>, owner = "", org = ""): LeasePolicy {
  const seconds = (value: string | undefined, fallback: number): number => {
    const parsed = Number(value);
    return Number.isInteger(parsed) && parsed > 0 ? Math.min(parsed, 86_400) : fallback;
  };
  const global: LeasePolicy = {
    defaultTTLSeconds: seconds(env.CRABBOX_LEASE_DEFAULT_TTL_SECONDS, 1800),
    defaultIdleTimeoutSeconds: seconds(env.CRABBOX_LEASE_DEFAULT_IDLE_TIMEOUT_SECONDS, 1800),
    maxTTLSeconds: seconds(env.CRABBOX_LEASE_MAX_TTL_SECONDS, 14_400),
    extension: env.CRABBOX_LEASE_EXTENSION === "deny" ? "deny" : "allow",
    autoExtend: env.CRABBOX_LEASE_AUTO_EXTEND === "deny" ? "deny" : "allow",
  };
  const overrides = parsedPolicyOverrides(env);
  const { maxActiveLeases: _capacity, ...ownerPolicy } = overrides?.owners?.[owner] ?? {};
  const policy = {
    ...global,
    ...(org === MISSING_ORG_KEY ? undefined : overrides?.orgs?.[orgLabelFromKey(org) ?? org]),
    ...ownerPolicy,
  };
  policy.defaultTTLSeconds = Math.min(policy.defaultTTLSeconds, policy.maxTTLSeconds);
  policy.defaultIdleTimeoutSeconds = Math.min(
    policy.defaultIdleTimeoutSeconds,
    policy.maxTTLSeconds,
  );
  return policy;
}

export function clampLeaseDurations(
  input: { ttlSeconds?: number; idleTimeoutSeconds?: number },
  policy: LeasePolicy,
): { ttlSeconds: number; idleTimeoutSeconds: number; policyNotice?: string } {
  const positive = (value: number | undefined, fallback: number): number =>
    value !== undefined && Number.isFinite(value) && value > 0
      ? Math.max(1, Math.trunc(value))
      : fallback;
  const requestedTTL = positive(input.ttlSeconds, policy.defaultTTLSeconds);
  const ttlSeconds = Math.min(
    requestedTTL,
    policy.extension === "deny" ? policy.defaultTTLSeconds : policy.maxTTLSeconds,
  );
  const requestedIdle = positive(input.idleTimeoutSeconds, policy.defaultIdleTimeoutSeconds);
  const idleTimeoutSeconds = Math.min(requestedIdle, ttlSeconds, policy.maxTTLSeconds);
  const policyNotice =
    requestedTTL !== ttlSeconds || requestedIdle !== idleTimeoutSeconds
      ? `Lease policy clamped lifetime to ${ttlSeconds}s and idle timeout to ${idleTimeoutSeconds}s (maximum ${policy.maxTTLSeconds}s; extension ${policy.extension}).`
      : undefined;
  return { ttlSeconds, idleTimeoutSeconds, ...(policyNotice ? { policyNotice } : {}) };
}

// AWS virtual instance families that accept CpuOptions.NestedVirtualization=enabled:
// https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/amazon-ec2-nested-virtualization.html
// Keep in sync with awsNestedVirtualizationFamilies in internal/providers/aws/nested_virtualization.go.
export const awsNestedVirtualizationFamilies: readonly string[] = [
  "c7i",
  "c7i-flex",
  "c8i",
  "c8id",
  "c8i-flex",
  "i7i",
  "i7ie",
  "m7i",
  "m7i-flex",
  "m8i",
  "m8id",
  "m8i-flex",
  "r7i",
  "r7iz",
  "r8i",
  "r8id",
  "r8i-flex",
  "x8i",
];

const awsNestedVirtualizationFamilySet = new Set(awsNestedVirtualizationFamilies);

function awsInstanceTypeParts(instanceType: string): { family: string; size: string } {
  const normalized = instanceType.trim().toLowerCase();
  const dot = normalized.indexOf(".");
  return dot < 0
    ? { family: normalized, size: "" }
    : { family: normalized.slice(0, dot), size: normalized.slice(dot + 1) };
}

/** Bare-metal sizes expose hardware virtualization without the CPU option. */
export function awsInstanceTypeIsBareMetal(instanceType: string): boolean {
  return awsInstanceTypeParts(instanceType).size.startsWith("metal");
}

/** Virtual instance types that accept CpuOptions.NestedVirtualization=enabled. */
export function awsInstanceTypeSupportsNestedVirtualization(instanceType: string): boolean {
  const { family, size } = awsInstanceTypeParts(instanceType);
  return awsNestedVirtualizationFamilySet.has(family) && size !== "" && !size.startsWith("metal");
}

/** Instance types an awsNestedVirtualization Linux lease can use. */
export function awsInstanceTypeProvidesLinuxKVM(instanceType: string): boolean {
  return (
    awsInstanceTypeSupportsNestedVirtualization(instanceType) ||
    awsInstanceTypeIsBareMetal(instanceType)
  );
}

// Mirrors the default Linux amd64 class sizes using nested-virtualization families.
// Keep in sync with AWSNestedVirtualizationInstanceTypeCandidatesForClass in internal/cli/aws.go.
const awsNestedVirtualizationInstanceTypeCandidates: Readonly<Record<string, readonly string[]>> = {
  tiny: ["m8i.large", "m7i.large", "c8i.xlarge", "c7i.xlarge"],
  small: ["c8i.2xlarge", "c7i.2xlarge", "m8i.xlarge", "m7i.xlarge", "c8i.xlarge", "c7i.xlarge"],
  standard: [
    "c8i.8xlarge",
    "c7i.8xlarge",
    "m8i.8xlarge",
    "m7i.8xlarge",
    "c8i.4xlarge",
    "c7i.4xlarge",
  ],
  fast: [
    "c8i.16xlarge",
    "c7i.16xlarge",
    "m8i.16xlarge",
    "m7i.16xlarge",
    "c8i.12xlarge",
    "c7i.12xlarge",
    "c8i.8xlarge",
  ],
  large: [
    "c8i.24xlarge",
    "c7i.24xlarge",
    "m8i.24xlarge",
    "m7i.24xlarge",
    "r8i.24xlarge",
    "r7i.24xlarge",
    "c8i.16xlarge",
    "c7i.16xlarge",
  ],
  beast: [
    "c8i.48xlarge",
    "c7i.48xlarge",
    "m8i.48xlarge",
    "m7i.48xlarge",
    "r8i.48xlarge",
    "r7i.48xlarge",
    "c8i.32xlarge",
    "c8i.24xlarge",
    "c7i.24xlarge",
  ],
};

export function awsNestedVirtualizationInstanceTypeCandidatesForClass(
  machineClass: string,
): string[] {
  return [...(awsNestedVirtualizationInstanceTypeCandidates[machineClass] ?? [])];
}

/** Last-resort candidate for noncanonical selectors, like t3.small for ordinary Linux. */
export const awsNestedVirtualizationFallbackInstanceType = "m7i.large";

export class InvalidAWSNestedVirtualizationError extends Error {}

/**
 * Returns true only for AWS Linux leases that need CpuOptions-based nested
 * virtualization. Windows WSL2 already enables it and is accepted unchanged.
 */
function validatedAWSNestedVirtualization(
  input: LeaseRequest,
  config: {
    provider: Provider;
    target: TargetOS;
    windowsMode: WindowsMode;
    architecture: Architecture;
    machineClass: string;
  },
): boolean {
  const value: unknown = input.awsNestedVirtualization;
  if (value === undefined || value === false) return false;
  if (value !== true) {
    throw new InvalidAWSNestedVirtualizationError("awsNestedVirtualization must be a boolean");
  }
  if (config.provider !== "aws") {
    throw new InvalidAWSNestedVirtualizationError(
      `awsNestedVirtualization requires provider=aws; provider=${config.provider} is not supported`,
    );
  }
  if (config.target === "windows" && config.windowsMode === "wsl2") return false;
  if (config.target !== "linux") {
    throw new InvalidAWSNestedVirtualizationError(
      `awsNestedVirtualization requires target=linux; target=${config.target} windowsMode=${config.windowsMode} is not supported`,
    );
  }
  if (config.architecture !== "amd64") {
    throw new InvalidAWSNestedVirtualizationError(
      "awsNestedVirtualization requires architecture=amd64; AWS supports nested virtualization only on Intel instance families",
    );
  }
  const families = awsNestedVirtualizationFamilies.join(", ");
  if (input.serverTypeExplicit && input.serverType) {
    if (!awsInstanceTypeProvidesLinuxKVM(input.serverType)) {
      throw new InvalidAWSNestedVirtualizationError(
        `awsNestedVirtualization requires an instance type with AWS nested virtualization (${families}) or a *.metal* size; ${input.serverType} is not supported`,
      );
    }
  } else if (
    !isCanonicalProviderClass(config.machineClass) &&
    !awsInstanceTypeProvidesLinuxKVM(config.machineClass)
  ) {
    throw new InvalidAWSNestedVirtualizationError(
      `awsNestedVirtualization requires a canonical class or an instance type with AWS nested virtualization (${families}); class=${config.machineClass} is not supported`,
    );
  }
  return true;
}

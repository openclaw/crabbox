import { AwsClient } from "aws4fetch";

import { base64URL } from "./encoding";
import type { Env } from "./types";

export interface ArtifactUploadRequest {
  evidenceScope?: "unbound";
  files?: ArtifactUploadFile[];
  prefix?: string;
}

export interface ArtifactUploadFile {
  name?: string;
  size?: number;
  contentType?: string;
  sha256?: string;
}

export interface ArtifactUploadGrant {
  name: string;
  key: string;
  upload: {
    method: "PUT";
    url: string;
    headers: Record<string, string>;
    expiresAt: string;
  };
  url: string;
  accessPolicy: "signed-url" | "public";
}

export interface ArtifactUploadResponse {
  backend: string;
  bucket: string;
  prefix: string;
  expiresAt: string;
  accessPolicy: "signed-url" | "public";
  files: ArtifactUploadGrant[];
}

export interface ArtifactUploadScope {
  org: string;
  owner: string;
}

interface ArtifactConfig {
  backend: "s3" | "r2";
  bucket: string;
  prefix: string;
  baseURL: string;
  publicReads: boolean;
  endpointURL: string;
  region: string;
  accessKeyID: string;
  secretAccessKey: string;
  sessionToken: string;
  uploadExpiresSeconds: number;
  urlExpiresSeconds: number;
}

const defaultUploadExpiresSeconds = 15 * 60;
const defaultURLExpiresSeconds = 7 * 24 * 60 * 60;
const maxArtifactFiles = 100;
const maxArtifactFileBytes = 1024 * 1024 * 1024;
const maxArtifactBatchBytes = 5 * 1024 * 1024 * 1024;

export async function artifactUploadResponse(
  env: Env,
  request: ArtifactUploadRequest,
  scope: ArtifactUploadScope,
): Promise<ArtifactUploadResponse> {
  if (
    "runID" in request ||
    "runId" in request ||
    (request.evidenceScope !== undefined && request.evidenceScope !== "unbound") ||
    (request.evidenceScope !== "unbound" &&
      request.files?.some((file) => file?.name?.toLowerCase() === "metadata.json")) ||
    request.files?.some(
      (file) =>
        typeof file.name === "string" &&
        /(?:^|[\\/])(?:run\.json|logs\.txt|run-evidence-binding\.json)$/i.test(file.name),
    )
  ) {
    throw new Error("use authenticated run exports for run evidence");
  }
  const config = artifactConfig(env);
  const org = artifactIdentity(scope.org, "organization");
  const owner = artifactIdentity(scope.owner, "owner");
  const files = normalizeArtifactFiles(request.files ?? []);
  if (files.length === 0) {
    throw new Error("artifacts upload request requires at least one file");
  }
  const prefix = artifactPrefix(
    config.prefix,
    org,
    owner,
    request.prefix,
    config.publicReads ? randomArtifactCapability() : "",
  );
  const now = new Date();
  const uploadExpiresAt = new Date(
    now.getTime() + config.uploadExpiresSeconds * 1000,
  ).toISOString();
  const grants = await Promise.all(
    files.map(async (file) => {
      const key = artifactObjectKey(prefix, file.name);
      const headers = artifactUploadHeaders(file);
      return {
        name: file.name,
        key,
        upload: {
          method: "PUT" as const,
          url: await presignArtifactURL(config, "PUT", key, config.uploadExpiresSeconds, headers),
          headers,
          expiresAt: uploadExpiresAt,
        },
        url: await artifactReadURL(config, key),
        accessPolicy: config.publicReads ? ("public" as const) : ("signed-url" as const),
      };
    }),
  );
  return {
    backend: config.backend,
    bucket: config.bucket,
    prefix,
    expiresAt: uploadExpiresAt,
    accessPolicy: config.publicReads ? "public" : "signed-url",
    files: grants,
  };
}

function artifactConfig(env: Env): ArtifactConfig {
  const backend = normalizedBackend(env.CRABBOX_ARTIFACTS_BACKEND);
  const bucket = trimmed(env.CRABBOX_ARTIFACTS_BUCKET);
  const accessKeyID = trimmed(env.CRABBOX_ARTIFACTS_ACCESS_KEY_ID);
  const secretAccessKey = trimmed(env.CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY);
  if (!backend || !bucket || !accessKeyID || !secretAccessKey) {
    throw new Error(
      "artifact broker is not configured; set CRABBOX_ARTIFACTS_BACKEND, BUCKET, ACCESS_KEY_ID, and SECRET_ACCESS_KEY",
    );
  }
  const endpointURL = stripTrailingSlash(env.CRABBOX_ARTIFACTS_ENDPOINT_URL);
  if (backend === "r2" && !endpointURL) {
    throw new Error("artifact broker r2 backend requires CRABBOX_ARTIFACTS_ENDPOINT_URL");
  }
  const region = trimmed(env.CRABBOX_ARTIFACTS_REGION) || (backend === "r2" ? "auto" : "us-east-1");
  const baseURL = stripTrailingSlash(env.CRABBOX_ARTIFACTS_BASE_URL);
  const publicReads = enabled(env.CRABBOX_ARTIFACTS_PUBLIC_READS);
  if (publicReads && !baseURL) {
    throw new Error("artifact broker public reads require CRABBOX_ARTIFACTS_BASE_URL");
  }
  return {
    backend,
    bucket,
    prefix: trimmed(env.CRABBOX_ARTIFACTS_PREFIX) || "crabbox-artifacts",
    baseURL,
    publicReads,
    endpointURL,
    region,
    accessKeyID,
    secretAccessKey,
    sessionToken: trimmed(env.CRABBOX_ARTIFACTS_SESSION_TOKEN),
    uploadExpiresSeconds: positiveInt(
      env.CRABBOX_ARTIFACTS_UPLOAD_EXPIRES_SECONDS,
      defaultUploadExpiresSeconds,
    ),
    urlExpiresSeconds: positiveInt(
      env.CRABBOX_ARTIFACTS_URL_EXPIRES_SECONDS,
      defaultURLExpiresSeconds,
    ),
  };
}

function normalizedBackend(value: string | undefined): "s3" | "r2" | "" {
  switch (trimmed(value).toLowerCase()) {
    case "s3":
    case "aws":
    case "aws-s3":
      return "s3";
    case "r2":
    case "cloudflare-r2":
      return "r2";
    default:
      return "";
  }
}

function normalizeArtifactFiles(files: ArtifactUploadFile[]): Required<ArtifactUploadFile>[] {
  if (files.length > maxArtifactFiles) {
    throw new Error(`artifacts upload request supports at most ${maxArtifactFiles} files`);
  }
  let totalSize = 0;
  const normalized = files.map((file) => {
    const name = normalizeArtifactName(file.name);
    const size = Number(file.size ?? 0);
    if (!Number.isFinite(size) || size < 0 || size > maxArtifactFileBytes) {
      throw new Error(`invalid artifact size for ${name}`);
    }
    totalSize += size;
    return {
      name,
      size,
      contentType: normalizeContentType(file.contentType),
      sha256: normalizeHash(file.sha256, name),
    };
  });
  if (totalSize > maxArtifactBatchBytes) {
    throw new Error(`artifacts upload request supports at most ${maxArtifactBatchBytes} bytes`);
  }
  return normalized;
}

function normalizeArtifactName(value: string | undefined): string {
  const name = trimmed(value).replace(/\\/g, "/").replace(/^\/+/, "");
  const parts = name.split("/").filter(Boolean);
  if (parts.length === 0 || parts.some((part) => part === "." || part === "..")) {
    throw new Error(`invalid artifact name: ${value ?? ""}`);
  }
  return parts.join("/");
}

function normalizeContentType(value: string | undefined): string {
  return trimmed(value).slice(0, 200);
}

function normalizeHash(value: string | undefined, name: string): string {
  if (value === undefined || (typeof value === "string" && !value.trim())) {
    return "";
  }
  if (typeof value !== "string" || !/^[a-fA-F0-9]{64}$/.test(value)) {
    throw new Error(`invalid artifact sha256 for ${name}`);
  }
  return value.toLowerCase();
}

function artifactPrefix(
  configPrefix: string,
  org: string,
  owner: string,
  requestPrefix: string | undefined,
  publicCapability: string,
): string {
  const parts = [
    normalizePrefixPart(configPrefix),
    "v2",
    "org",
    opaqueArtifactIdentity(org),
    "owner",
    opaqueArtifactIdentity(owner),
    ...(publicCapability ? ["public", publicCapability] : []),
    normalizePrefixPart(requestPrefix),
  ].filter(Boolean);
  return parts.join("/");
}

function randomArtifactCapability(): string {
  return base64URL(crypto.getRandomValues(new Uint8Array(16)));
}

function opaqueArtifactIdentity(value: string): string {
  return base64URL(new TextEncoder().encode(value));
}

function artifactIdentity(value: string, label: string): string {
  if (!value.trim()) {
    throw new Error(`artifact upload ${label} identity is required`);
  }
  return value;
}

function normalizePrefixPart(value: string | undefined): string {
  return trimmed(value)
    .replace(/\\/g, "/")
    .split("/")
    .filter((part) => part && part !== "." && part !== "..")
    .join("/");
}

function artifactObjectKey(prefix: string, name: string): string {
  return [prefix, name].filter(Boolean).join("/");
}

function artifactUploadHeaders(file: Required<ArtifactUploadFile>): Record<string, string> {
  return {
    ...(file.contentType ? { "content-type": file.contentType } : {}),
    // Signed alongside content-length so the store rejects a body that does not match the
    // declared digest. Without this the caller-supplied sha256 would assure nothing.
    ...(file.sha256 ? { "x-amz-checksum-sha256": base64FromHex(file.sha256) } : {}),
    "content-length": String(file.size),
  };
}

/** normalizeHash guarantees 64 lowercase hex characters, so this always yields 32 bytes. */
function base64FromHex(value: string): string {
  let binary = "";
  for (let index = 0; index < value.length; index += 2) {
    binary += String.fromCharCode(Number.parseInt(value.slice(index, index + 2), 16));
  }
  return btoa(binary);
}

async function artifactReadURL(config: ArtifactConfig, key: string): Promise<string> {
  if (config.publicReads) {
    return joinURLPath(config.baseURL, pathEscapeSegments(key));
  }
  return presignArtifactURL(config, "GET", key, config.urlExpiresSeconds);
}

async function presignArtifactURL(
  config: ArtifactConfig,
  method: "GET" | "PUT",
  key: string,
  expiresSeconds: number,
  headers: Record<string, string> = {},
): Promise<string> {
  const client = new AwsClient({
    accessKeyId: config.accessKeyID,
    secretAccessKey: config.secretAccessKey,
    service: "s3",
    region: config.region,
    ...(config.sessionToken ? { sessionToken: config.sessionToken } : {}),
  });
  const url = new URL(artifactS3ObjectURL(config, key));
  url.searchParams.set("X-Amz-Expires", String(expiresSeconds));
  const signed = await client.sign(url.toString(), {
    method,
    headers,
    aws: { signQuery: true, allHeaders: true },
  });
  return signed.url;
}

function artifactS3ObjectURL(config: ArtifactConfig, key: string): string {
  const encodedKey = pathEscapeSegments(key);
  if (config.endpointURL) {
    return joinURLPath(config.endpointURL, `${config.bucket}/${encodedKey}`);
  }
  if (config.region === "us-east-1") {
    return `https://${config.bucket}.s3.amazonaws.com/${encodedKey}`;
  }
  return `https://${config.bucket}.s3.${config.region}.amazonaws.com/${encodedKey}`;
}

function joinURLPath(base: string, suffix: string): string {
  return `${stripTrailingSlash(base)}/${suffix.replace(/^\/+/, "")}`;
}

function pathEscapeSegments(value: string): string {
  return value.split("/").map(encodeURIComponent).join("/");
}

function stripTrailingSlash(value: string | undefined): string {
  return trimmed(value).replace(/\/+$/, "");
}

function positiveInt(value: string | undefined, fallback: number): number {
  const n = Number.parseInt(trimmed(value), 10);
  return Number.isFinite(n) && n > 0 ? n : fallback;
}

function trimmed(value: string | undefined): string {
  return (value ?? "").trim();
}

function enabled(value: string | undefined): boolean {
  return ["1", "true", "yes", "on"].includes(trimmed(value).toLowerCase());
}

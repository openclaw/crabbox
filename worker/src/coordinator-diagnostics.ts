import { errorMessage, redactDiagnosticSecrets } from "./http";
import { coordinatorProviderRegistry, type Env } from "./types";

export function coordinatorErrorMessage(env: Env, error: unknown): string {
  return errorMessage(error, coordinatorDiagnosticSecrets(env));
}

export function coordinatorDiagnosticText(env: Env, value: string, request?: Request): string {
  const secrets = coordinatorDiagnosticSecrets(env);
  if (request) {
    for (const header of ["cf-access-client-secret", "cf-access-token", "cf-access-jwt-assertion"])
      secrets.push(request.headers.get(header) ?? undefined);
    const authorization = request.headers.get("authorization");
    if (authorization) secrets.push(authorization, authorization.replace(/^\S+\s+/, ""));
    for (const cookie of request.headers.get("cookie")?.split(";") ?? []) {
      const equals = cookie.indexOf("=");
      if (equals >= 0) secrets.push(cookie.slice(equals + 1).trim());
    }
  }
  // Stream events can contain one complete line of a multiline credential.
  const lines = secrets.flatMap((secret) =>
    secret && /[\r\n]/.test(secret) ? secret.split(/[\r\n]+/) : [],
  );
  return redactDiagnosticSecrets(value, [...secrets, ...lines]);
}

function coordinatorDiagnosticSecrets(env: Env): Array<string | undefined> {
  return [
    ...coordinatorProviderRegistry.flatMap((provider) =>
      provider.requiredSecrets.map((name) => env[name]),
    ),
    env.AWS_SESSION_TOKEN,
    env.CRABBOX_RUNTIME_ADAPTER_TOKEN,
    env.CRABBOX_RUNTIME_ADAPTER_CONNECTOR_TOKEN,
    env.CRABBOX_RUNTIME_ADAPTER_LIFECYCLE_TOKEN,
    env.CRABBOX_SHARED_TOKEN,
    env.CRABBOX_ADMIN_TOKEN,
    env.CRABBOX_SESSION_SECRET,
    env.CRABBOX_GITHUB_CLIENT_SECRET,
    env.CRABBOX_WORKSPACE_SSH_PRIVATE_KEY,
    env.CRABBOX_TRUSTED_PROXY_SECRET,
    env.CRABBOX_TAILSCALE_CLIENT_SECRET,
    env.CRABBOX_ARTIFACTS_ACCESS_KEY_ID,
    env.CRABBOX_ARTIFACTS_SECRET_ACCESS_KEY,
    env.CRABBOX_ARTIFACTS_SESSION_TOKEN,
  ];
}

import { parseJSON } from "@cloudflare/workers-utils";
import { caseInsensitiveEnv, parseAndExpandDotEnv } from "@cloudflare/workers-utils/local-env";

export function parseWranglerSecrets(contents, env) {
  // Wrangler strips the BOM when reading the file, before either parser runs.
  const input = contents.replace(/^\uFEFF/, "");
  let secrets;
  try {
    secrets = parseJSON(input);
  } catch {
    let childEnv = env;
    if (process.platform === "win32") {
      // Node gives the child the first case-insensitive match in sorted order.
      childEnv = caseInsensitiveEnv();
      for (const key of Object.keys(env).toSorted()) {
        if (!Object.hasOwn(childEnv, key)) childEnv[key] = env[key];
      }
    }
    secrets = parseAndExpandDotEnv(input, childEnv);
  }
  if (!secrets || typeof secrets !== "object" || Array.isArray(secrets)) {
    throw new Error("Expected a JSON object or a dotenv secrets file.");
  }
  // Wrangler secret uploads omit JSON nulls.
  return Object.fromEntries(Object.entries(secrets).filter(([, value]) => value != null));
}

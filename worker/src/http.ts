export function json(data: unknown, init: ResponseInit = {}): Response {
  const headers = new Headers(init.headers);
  headers.set("content-type", "application/json; charset=utf-8");
  return new Response(JSON.stringify(redactStackTraceFields(data)), { ...init, headers });
}

export async function readJson<T>(request: Request): Promise<T> {
  const value = (await request.json()) as unknown;
  return value as T;
}

export async function readBoundedRequestText(
  request: Request,
  maxBytes: number,
  label: string,
): Promise<string | undefined> {
  if (!request.body) {
    return undefined;
  }
  const declared = Number(request.headers.get("content-length"));
  if (Number.isFinite(declared) && declared > maxBytes) {
    throw new RangeError(`${label} is too large`);
  }
  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let size = 0;
  while (true) {
    // eslint-disable-next-line no-await-in-loop -- a bounded stream must be consumed in order.
    const { done, value } = await reader.read();
    if (done) break;
    size += value.byteLength;
    if (size > maxBytes) {
      void reader.cancel();
      throw new RangeError(`${label} is too large`);
    }
    chunks.push(value);
  }
  const body = new Uint8Array(size);
  let offset = 0;
  for (const chunk of chunks) {
    body.set(chunk, offset);
    offset += chunk.byteLength;
  }
  try {
    return new TextDecoder("utf-8", { fatal: true, ignoreBOM: false }).decode(body);
  } catch {
    throw new TypeError(`${label} must be valid UTF-8`);
  }
}

export function bearerToken(request: Request): string {
  const header = request.headers.get("authorization") ?? "";
  const [scheme, token] = header.split(" ", 2);
  if (scheme?.toLowerCase() !== "bearer" || !token) {
    return "";
  }
  return token;
}

export function requestOwner(request: Request): string {
  return request.headers.get("x-crabbox-owner") ?? "unknown";
}

export function pathParts(request: Request): string[] {
  return new URL(request.url).pathname.split("/").filter(Boolean);
}

export function errorMessage(
  error: unknown,
  secrets: readonly (string | undefined)[] = [],
): string {
  const redacted = redactDiagnosticSecrets(
    error instanceof Error ? error.message : String(error),
    secrets,
  );
  return firstLine(redacted).slice(0, 2048);
}

const maxDiagnosticRedactionPasses = 64;
type DiagnosticRedactionRange = { start: number; end: number; preserve: boolean };

export function redactDiagnosticSecrets(
  value: string,
  secrets: readonly (string | undefined)[] = [],
): string {
  const exactSecrets = [
    ...new Set(
      secrets.flatMap((secret) => {
        const trimmed = secret?.trim();
        return trimmed ? [trimmed] : [];
      }),
    ),
  ].toSorted((left, right) => right.length - left.length);
  let redacted = value;
  for (let pass = 0; pass < maxDiagnosticRedactionPasses; pass++) {
    const next = redactDiagnosticPass(redacted, exactSecrets);
    if (next === redacted) return next;
    redacted = next;
  }
  return "[redacted]";
}

function diagnosticQuotedSegmentCloses(
  value: string,
  start: number,
  quote: string,
  allowNewlines = false,
): boolean {
  for (let index = start; index < value.length; index++) {
    const char = value[index]!;
    if (char === "\r" || char === "\n") {
      if (!allowNewlines) return false;
      continue;
    }
    if (char === "\\" && index + 1 < value.length) {
      if (!allowNewlines && (value[index + 1] === "\r" || value[index + 1] === "\n")) {
        return false;
      }
      index++;
      continue;
    }
    if (char === quote) return true;
  }
  return false;
}

function diagnosticEnvironmentNameIsSensitive(name: string): boolean {
  return (
    /(?:^|[-_]+)(?:tokens?|secrets?|keys?|password|passwd|credentials?|authkey|apikey)$/i.test(
      name,
    ) ||
    /(?:^|[-_]+)(?:secrets?|password|passwd|credentials?|authkey|apikey)(?:$|[-_]+)/i.test(name)
  );
}

function diagnosticEnclosingQuote(value: string, index: number): string {
  if (value[index - 1] === "'") return "'";
  let quote = "";
  for (let offset = 0; offset < index; offset++) {
    const char = value[offset]!;
    if (char === "\\" && offset + 1 < index) {
      offset++;
      continue;
    }
    if (char === '"') quote = quote ? "" : char;
  }
  return quote;
}

function diagnosticCredentialValueRange(
  value: string,
  start: number,
  conservativeUnterminatedQuotes: boolean,
  enclosingQuote = "",
  continueAfterSemicolon = false,
  stopAfterContainer = false,
): { end: number; preservedEnclosingQuote?: number } {
  let quote = enclosingQuote;
  let quoteClosesAcrossLines = enclosingQuote
    ? diagnosticQuotedSegmentCloses(value, start, enclosingQuote, true)
    : false;
  let preservedEnclosingQuote: number | undefined;
  const structuredClosers: string[] = [];
  let index = start;
  while (index < value.length) {
    const char = value[index]!;
    if (char === "\r" || char === "\n") {
      if ((!quote || !quoteClosesAcrossLines) && structuredClosers.length === 0) break;
      index++;
      continue;
    }
    if (char === "\\" && index + 1 < value.length) {
      if (value[index + 1] === "\r" || value[index + 1] === "\n") {
        // A shell continuation keeps an unquoted word (or a known-closing quote) together.
        if (!quote || quoteClosesAcrossLines || structuredClosers.length > 0) {
          index += value[index + 1] === "\r" && value[index + 2] === "\n" ? 3 : 2;
          continue;
        }
        index++;
        break;
      }
      index += 2;
      continue;
    }
    if (quote) {
      if (char === quote) {
        if (quote === enclosingQuote && preservedEnclosingQuote === undefined) {
          preservedEnclosingQuote = index;
        }
        quote = "";
        quoteClosesAcrossLines = false;
      }
      index++;
      continue;
    }
    if (
      preservedEnclosingQuote !== undefined &&
      index === preservedEnclosingQuote + 1 &&
      (char === "," || char === "}" || char === "]")
    ) {
      break;
    }
    if (char === "{" || char === "[") {
      structuredClosers.push(char === "{" ? "}" : "]");
      index++;
      continue;
    }
    if (char === structuredClosers.at(-1)) {
      structuredClosers.pop();
      index++;
      if (stopAfterContainer && structuredClosers.length === 0) break;
      continue;
    }
    if (char === '"' || char === "'") {
      if (
        index === start ||
        conservativeUnterminatedQuotes ||
        diagnosticQuotedSegmentCloses(value, index + 1, char)
      ) {
        quote = char;
        quoteClosesAcrossLines = diagnosticQuotedSegmentCloses(value, index + 1, char, true);
      }
      index++;
      continue;
    }
    if (/\s/.test(char)) {
      if (structuredClosers.length > 0) {
        index++;
        continue;
      }
      if (continueAfterSemicolon) {
        let next = index;
        while (value[next] === " " || value[next] === "\t") next++;
        if (value[index - 1] === ";") {
          index = next;
          continue;
        }
        if (value[next] === ";") {
          index = next + 1;
          while (value[index] === " " || value[index] === "\t") index++;
          continue;
        }
      }
      break;
    }
    index++;
  }
  return preservedEnclosingQuote === undefined
    ? { end: index }
    : { end: index, preservedEnclosingQuote };
}

function redactDiagnosticPass(value: string, secrets: readonly string[]): string {
  // Collect structural and exact spans from the same source text so one
  // rewrite cannot hide a still-unredacted part of another credential.
  const markerRanges = diagnosticMarkerRanges(value);
  const ranges = [...markerRanges];
  let added = false;
  const addRedaction = (start: number, end: number) => {
    if (start >= end || diagnosticRangeInsideMarker(start, end, markerRanges)) return;
    ranges.push({ start, end, preserve: false });
    added = true;
  };
  const addCredentialValueRedaction = (
    start: number,
    scanned: { end: number; preservedEnclosingQuote?: number },
  ) => {
    if (scanned.preservedEnclosingQuote === undefined) {
      addRedaction(start, scanned.end);
      return;
    }
    addRedaction(start, scanned.preservedEnclosingQuote);
    addRedaction(scanned.preservedEnclosingQuote + 1, scanned.end);
  };

  for (const match of value.matchAll(
    /(^|[^?&A-Za-z0-9_-])(authorization|proxy-authorization)[ \t]*[:=][ \t]*[!#$%&'*+.^_`|~0-9A-Za-z-]+(?:(?:\r?\n[ \t]+)|[^\r\n])*/gi,
  )) {
    const full = match[0];
    const keyEnd = (match[1]?.length ?? 0) + (match[2]?.length ?? 0);
    const separator = diagnosticSeparator(full, keyEnd);
    if (separator < 0) continue;
    const scheme = full
      .slice(separator + 1)
      .trim()
      .split(/\s+/, 1)[0]
      ?.replace(/:$/, "")
      .toLowerCase();
    if (scheme === "bearer" || scheme === "basic") continue;
    const fullStart = match.index;
    addRedaction(
      fullStart + diagnosticSkipHorizontalSpace(full, separator + 1, full.length),
      fullStart + full.length,
    );
  }
  // A quoted JSON key cannot match this header rule because its closing quote precedes the colon;
  // structured cookie fields are bounded by the JSON scalar and array rules below.
  for (const match of value.matchAll(
    /(^|[^?&A-Za-z0-9_-])(set-cookie|cookie|x-amz-security-token|x-goog-security-token)[ \t]*:[ \t]*(?:\r?\n[ \t]+|[^\r\n])*/gi,
  )) {
    const full = match[0];
    const keyEnd = (match[1]?.length ?? 0) + (match[2]?.length ?? 0);
    const separator = diagnosticSeparator(full, keyEnd);
    if (separator < 0) continue;
    const fullStart = match.index;
    const valueStart = fullStart + diagnosticSkipHorizontalSpace(full, separator + 1, full.length);
    const keyStart = fullStart + (match[1]?.length ?? 0);
    const enclosingQuote = diagnosticEnclosingQuote(value, keyStart);
    if (enclosingQuote) {
      addCredentialValueRedaction(
        valueStart,
        diagnosticCredentialValueRange(value, valueStart, true, enclosingQuote),
      );
    } else {
      addRedaction(valueStart, fullStart + full.length);
    }
  }
  for (const match of value.matchAll(
    /(^|[^?&A-Za-z0-9_-])(authorization|proxy-authorization|x-amz-security-token|x-goog-security-token|x-api-key|api[-_]?key|api[-_]?token|auth[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|client[-_]?secret|secret[-_]?access[-_]?key|api[-_]?secret|session[-_]?token|set-cookie|cookie|token|password)[ \t]*[:=][ \t]*(?:(?:bearer|basic)(?:[ \t]*:[ \t]*\r?\n[ \t]+|[ \t]*:[ \t]*|[ \t]*\r?\n[ \t]+|[ \t]+))?/gi,
  )) {
    const full = match[0];
    const keyEnd = (match[1]?.length ?? 0) + (match[2]?.length ?? 0);
    const separator = diagnosticSeparator(full, keyEnd);
    if (separator < 0) continue;
    const fullStart = match.index;
    const valueStart = fullStart + full.length;
    const redactionStart =
      fullStart + diagnosticSkipHorizontalSpace(full, separator + 1, full.length);
    const key = match[2]!.toLowerCase();
    const keyStart = fullStart + (match[1]?.length ?? 0);
    const enclosingQuote = diagnosticEnclosingQuote(value, keyStart);
    addCredentialValueRedaction(
      redactionStart,
      diagnosticCredentialValueRange(
        value,
        valueStart,
        key !== "authorization" && key !== "proxy-authorization",
        enclosingQuote,
        (key === "cookie" || key === "set-cookie") && full[separator] === "=",
      ),
    );
  }
  // A separate assignment rule recognizes the complete environment name without relaxing the
  // delimiter-sensitive field rule above, which would otherwise consume later URL parameters.
  for (const match of value.matchAll(
    /(?:^|(?<=[\s.:;=,(){}[\]'"`]))([A-Za-z_][A-Za-z0-9_-]*)[ \t]*=[ \t]*/g,
  )) {
    if (!diagnosticEnvironmentNameIsSensitive(match[1]!)) continue;
    const full = match[0];
    const keyEnd = match[1]!.length;
    const separator = diagnosticSeparator(full, keyEnd);
    if (separator < 0) continue;
    const valueStart = match.index + full.length;
    const enclosingQuote = diagnosticEnclosingQuote(value, match.index);
    addCredentialValueRedaction(
      valueStart,
      diagnosticCredentialValueRange(value, valueStart, true, enclosingQuote),
    );
  }
  for (const match of value.matchAll(
    /"(authorization|proxy-authorization|x-amz-security-token|x-goog-security-token|x-api-key|apiKey|api-key|api_key|apiToken|api-token|api_token|authKey|auth-key|auth_key|setCookie|set-cookie|cookie|accessToken|access-token|access_token|refreshToken|refresh-token|refresh_token|idToken|id-token|id_token|clientSecret|client-secret|client_secret|secretAccessKey|secret-access-key|secret_access_key|apiSecret|api-secret|api_secret|credential|credentials|privateKey|private-key|private_key|secret|sessionToken|session-token|session_token|token|password)"\s*:\s*"(?:\\(?:[\s\S]|$)|[^"\\])*(?:"|$)/gi,
  )) {
    const full = match[0];
    const separator = full.indexOf(":");
    const quote = full.indexOf('"', separator + 1);
    if (separator < 0 || quote < 0) continue;
    const fullStart = match.index;
    const secretEnd = full.endsWith('"') ? full.length - 1 : full.length;
    addRedaction(fullStart + quote + 1, fullStart + secretEnd);
  }
  // A credential may itself be structured. Collect the whole value span from the
  // original text so exact-secret and syntax-based redactions can overlap safely.
  const compoundField =
    /"(?:authorization|proxy-authorization|x-api-key|x-(?:amz|goog)-security-token|api[-_]?(?:key|token|secret)|auth[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|client[-_]?secret|secret[-_]?access[-_]?key|credentials?|private[-_]?key|secret|session[-_]?token|token|password)"\s*:\s*([[{]|-?\d+(?:\.\d+)?(?:e[+-]?\d+)?)/gi;
  let field: RegExpExecArray | null;
  while ((field = compoundField.exec(value))) {
    const token = field[1]!;
    const start = compoundField.lastIndex - token.length;
    const end =
      token === "{" || token === "["
        ? diagnosticCredentialValueRange(value, start, true, "", false, true).end
        : compoundField.lastIndex;
    addRedaction(start, end);
    compoundField.lastIndex = end;
  }
  for (const match of value.matchAll(/"(?:setCookie|set-cookie|cookie)"\s*:\s*\[/gi)) {
    let index = match.index + match[0].length;
    while (index < value.length) {
      while (/\s/.test(value[index] ?? "")) index++;
      if (value[index] === "]") break;
      if (value[index] !== '"') break;
      const itemStart = ++index;
      while (index < value.length && value[index] !== '"') {
        if (value[index] === "\\" && index + 1 < value.length) index++;
        index++;
      }
      addRedaction(itemStart, index);
      if (value[index] !== '"') break;
      index++;
      while (/\s/.test(value[index] ?? "")) index++;
      if (value[index] !== ",") break;
      index++;
    }
  }
  for (const match of value.matchAll(/([?&])([A-Za-z_][A-Za-z0-9_-]*)=([^&#\s]*)/g)) {
    if (!diagnosticEnvironmentNameIsSensitive(match[2]!)) continue;
    const valueStart = match.index + match[1]!.length + match[2]!.length + 1;
    addRedaction(valueStart, valueStart + match[3]!.length);
  }
  for (const match of value.matchAll(
    /([?&](?:authorization|proxy-authorization|x-api-key|api[_-]?key|api[_-]?token|auth[_-]?key|cookie|access[_-]?token|refresh[_-]?token|id[_-]?token|client[_-]?secret|secret[_-]?access[_-]?key|api[_-]?secret|session[_-]?token|password|token|signature|sig|x-amz-credential|x-amz-signature|x-amz-security-token|x-goog-credential|x-goog-signature|x-goog-security-token)=)[^&#\s]+/gi,
  )) {
    addRedaction(match.index + match[1]!.length, match.index + match[0].length);
  }
  for (const match of value.matchAll(/\b(https?:\/\/)([^/?#\s]+)@/gi)) {
    const userinfo = match[2]!;
    if (userinfo !== "[redacted]" && userinfo !== "<redacted>") {
      const start = match.index + match[1]!.length;
      addRedaction(start, start + userinfo.length);
    }
  }
  for (const match of value.matchAll(
    /\bbearer(?:[ \t]*:[ \t]*\r?\n[ \t]+|[ \t]*:[ \t]*|[ \t]*\r?\n[ \t]+|[ \t]+)((?:\\.|[^\s"])+)/gi,
  )) {
    const credential = match[1]!;
    const end = match.index + match[0].length;
    addRedaction(end - credential.length, end);
  }
  for (const match of value.matchAll(
    /-----BEGIN ([A-Z0-9 ]*PRIVATE KEY)-----[\s\S]*?(?:-----END \1-----|$)/gi,
  )) {
    addRedaction(match.index, match.index + match[0].length);
  }
  for (const secret of secrets) {
    for (let offset = 0; offset < value.length;) {
      const start = value.indexOf(secret, offset);
      if (start < 0) break;
      addRedaction(start, start + secret.length);
      offset = start + 1;
    }
  }
  return added ? applyDiagnosticRedactionRanges(value, ranges) : value;
}

function diagnosticMarkerRanges(value: string): DiagnosticRedactionRange[] {
  const ranges: DiagnosticRedactionRange[] = [];
  for (let offset = 0; offset < value.length;) {
    const squareStart = value.indexOf("[redacted]", offset);
    const angleStart = value.indexOf("<redacted>", offset);
    if (squareStart < 0 && angleStart < 0) break;
    const squareIsFirst = squareStart >= 0 && (angleStart < 0 || squareStart < angleStart);
    const start = squareIsFirst ? squareStart : angleStart;
    const markerLength = squareIsFirst ? "[redacted]".length : "<redacted>".length;
    ranges.push({ start, end: start + markerLength, preserve: true });
    offset = start + markerLength;
  }
  return ranges;
}

function diagnosticRangeInsideMarker(
  start: number,
  end: number,
  markers: readonly DiagnosticRedactionRange[],
): boolean {
  let low = 0;
  let high = markers.length;
  while (low < high) {
    const middle = (low + high) >>> 1;
    if (markers[middle]!.start <= start) low = middle + 1;
    else high = middle;
  }
  const marker = markers[low - 1];
  return marker !== undefined && end <= marker.end;
}

function diagnosticSeparator(value: string, start: number): number {
  const colon = value.indexOf(":", start);
  const equals = value.indexOf("=", start);
  return colon < 0 ? equals : equals < 0 ? colon : Math.min(colon, equals);
}

function diagnosticSkipHorizontalSpace(value: string, start: number, end: number): number {
  while (start < end && (value[start] === " " || value[start] === "\t")) start++;
  return start;
}

function applyDiagnosticRedactionRanges(value: string, ranges: DiagnosticRedactionRange[]): string {
  ranges.sort((left, right) => left.start - right.start || left.end - right.end);
  const merged: DiagnosticRedactionRange[] = [];
  for (const candidate of ranges) {
    const previous = merged.at(-1);
    if (!previous || candidate.start >= previous.end) {
      merged.push({ ...candidate });
    } else {
      previous.preserve = previous.preserve && candidate.preserve;
      if (candidate.end > previous.end) previous.end = candidate.end;
    }
  }
  let redacted = "";
  let offset = 0;
  for (const range of merged) {
    const replacement = range.preserve ? value.slice(range.start, range.end) : "[redacted]";
    redacted += value.slice(offset, range.start) + replacement;
    offset = range.end;
  }
  return redacted + value.slice(offset);
}

function redactStackTraceFields(value: unknown, seen = new WeakSet<object>()): unknown {
  if (value instanceof Error) {
    return { name: value.name, message: firstLine(value.message) };
  }
  if (!value || typeof value !== "object") {
    return value;
  }
  if (seen.has(value)) {
    return "[Circular]";
  }
  seen.add(value);
  const jsonValue = (value as { toJSON?: () => unknown }).toJSON;
  if (typeof jsonValue === "function") {
    const next = jsonValue.call(value);
    if (next !== value) {
      const output = redactStackTraceFields(next, seen);
      seen.delete(value);
      return output;
    }
  }
  if (Array.isArray(value)) {
    const output = value.map((item) => redactStackTraceFields(item, seen));
    seen.delete(value);
    return output;
  }
  const output: Record<string, unknown> = {};
  for (const [key, item] of Object.entries(value)) {
    if (key !== "stack" && typeof item !== "function") {
      output[key] = redactStackTraceFields(item, seen);
    }
  }
  seen.delete(value);
  return output;
}

function firstLine(value: string): string {
  const index = value.indexOf("\n");
  const bodyStart = value.indexOf("{");
  if (index >= 0 && bodyStart >= 0 && bodyStart < index) {
    try {
      // A formatted JSON body is diagnostic text, not a stack trace.
      JSON.parse(value.slice(bodyStart));
      return value.replace(/\r?\n\s*/g, " ");
    } catch {
      // Preserve first-line filtering for ordinary errors and stack traces.
    }
  }
  return index >= 0 ? value.slice(0, index) : value;
}

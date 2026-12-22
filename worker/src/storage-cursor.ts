import { base64ToBytes, bytesToBase64 } from "./encoding";

const encoder = new TextEncoder();

async function cursorKey(context: string, secret: string): Promise<CryptoKey> {
  const bytes = await crypto.subtle.digest("SHA-256", encoder.encode(`${context}\0${secret}`));
  return crypto.subtle.importKey("raw", bytes, "AES-GCM", false, ["encrypt", "decrypt"]);
}

// A scan may end on an invisible row. Never disclose its ID in a plaintext cursor.
export async function sealStorageCursor(
  context: string,
  key: string,
  secret: string,
): Promise<string> {
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const ciphertext = await crypto.subtle.encrypt(
    { name: "AES-GCM", iv, additionalData: encoder.encode(context) },
    await cursorKey(context, secret),
    encoder.encode(key),
  );
  return bytesToBase64(new Uint8Array([...iv, ...new Uint8Array(ciphertext)]));
}

export async function openStorageCursor(
  context: string,
  cursor: string,
  secret: string,
): Promise<string | undefined> {
  try {
    if (cursor.length > 512) return undefined;
    const bytes = base64ToBytes(cursor);
    const plaintext = await crypto.subtle.decrypt(
      { name: "AES-GCM", iv: bytes.slice(0, 12), additionalData: encoder.encode(context) },
      await cursorKey(context, secret),
      bytes.slice(12),
    );
    return new TextDecoder().decode(plaintext);
  } catch {
    return undefined;
  }
}

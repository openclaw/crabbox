import { readFileSync } from "node:fs";
import { verifyBakeStatement } from "../worker/src/shared-image-attestation.ts";

const [keyPath, envelopePath] = process.argv.slice(2);
if (process.argv.length !== 4)
  throw new Error("usage: shared-image-qualification.mjs APPROVED_PUBLIC_KEY_FILE SIGNED_BAKE_FILE");
const envelope = JSON.parse(readFileSync(envelopePath, "utf8"));
const { key } = await verifyBakeStatement(readFileSync(keyPath, "utf8").trim(), envelope);
process.stdout.write(JSON.stringify([{ key, value: JSON.stringify(envelope) }]) + "\n");

import { expect, it } from "vitest";

import { redactDiagnosticSecrets } from "../src/http";

it("scrubs nested credential values and numeric tokens while preserving adjacent fields", () => {
  const source =
    '{"credentials":{"inner":["private",{"deeper":"value"}]},"token":12345,"status":"ready"}';
  const output = redactDiagnosticSecrets(source);
  expect(output).not.toContain("private");
  expect(output).not.toContain("deeper");
  expect(output).not.toContain("12345");
  expect(output).toContain('"status":"ready"');
  expect(redactDiagnosticSecrets(output)).toBe(output);
});

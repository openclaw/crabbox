import { describe, expect, it } from "vitest";

import { isNonStandardOVHFlavor } from "../src/compute-policy";

describe("standard compute policy (OVH)", () => {
  it.each(["r3-64", "i1-90", "bm-1", "b3-256", "c3-512"])(
    "flags non-standard OVH flavor %s",
    (flavor) => {
      expect(isNonStandardOVHFlavor(flavor)).toBe(true);
    },
  );
  it.each(["b3-8", "b3-16", "b3-32", "c3-8", "d2-4"])("allows standard OVH flavor %s", (flavor) => {
    expect(isNonStandardOVHFlavor(flavor)).toBe(false);
  });
});

import { describe, expect, it } from "vitest";

import { isNonStandardHetznerServerType } from "../src/compute-policy";

describe("standard compute policy (Hetzner)", () => {
  it.each(["ccx53", "ccx63"])("flags non-standard Hetzner server type %s", (serverType) => {
    expect(isNonStandardHetznerServerType(serverType)).toBe(true);
  });
  it.each(["ccx13", "ccx23", "ccx33", "ccx43", "cpx22", "cpx32", "cpx62", "cx53"])(
    "allows standard Hetzner server type %s",
    (serverType) => {
      expect(isNonStandardHetznerServerType(serverType)).toBe(false);
    },
  );
});

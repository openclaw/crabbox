import { describe, expect, it } from "vitest";

import { isNonStandardAzureVMSize } from "../src/compute-policy";

describe("standard compute policy (Azure)", () => {
  it.each([
    "Standard_D96ads_v6",
    "Standard_D128ds_v6",
    "Standard_D192ds_v6",
    "Standard_M64s",
    "Standard_HB120rs_v3",
    "Standard_HC44rs",
    "Standard_HX176rs",
  ])("flags non-standard Azure SKU %s", (sku) => {
    expect(isNonStandardAzureVMSize(sku)).toBe(true);
  });
  it.each([
    "Standard_D2ads_v6",
    "Standard_D8ds_v6",
    "Standard_D32ads_v6",
    "Standard_D64ads_v6",
    "Standard_F64s_v2",
  ])("allows standard Azure SKU %s", (sku) => {
    expect(isNonStandardAzureVMSize(sku)).toBe(false);
  });
});

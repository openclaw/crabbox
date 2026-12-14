import { afterEach, describe, expect, it, vi } from "vitest";

import { EC2SpotClient } from "../src/aws";
import { withProviderOperationDeadline } from "../src/provider-deadline";
import type { Env } from "../src/types";

const instanceID = "i-0123456789abcdef0";
const leaseID = "cbx_abcdef123456";
const volumeID = "vol-0123456789abcdef0";
const identity = `${instanceID}:${volumeID}:/dev/sda1`;

function fixture(
  options: {
    spot?: boolean;
    extraDisk?: boolean;
    localDisk?: boolean;
    wrongVolumeOwner?: boolean;
    wrongResponseID?: boolean;
    dryRunDenied?: boolean;
    dryRunAcceptedNormally?: boolean;
    volumeMissing?: boolean;
    movedVolume?: boolean;
    detachedVolume?: boolean;
    volumeDenied?: boolean;
    deleteDenied?: boolean;
    deleteDelayed?: boolean;
    deletePendingReads?: number;
    initiallyDeleting?: boolean;
  } = {},
) {
  const actions: string[] = [];
  const requests: URLSearchParams[] = [];
  let deleted = false;
  let deletionStarted = options.initiallyDeleting ?? false;
  let pendingReads = options.deletePendingReads ?? 0;
  const xml = (text: string, status = 200) =>
    new Response(text, { status, headers: { "content-type": "text/xml" } });
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      const params = new URLSearchParams(await request.text());
      const action = params.get("Action")!;
      actions.push(action);
      requests.push(params);
      if (action === "GetCallerIdentity")
        return xml(
          "<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:user/test</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>",
        );
      if (action === "DescribeInstances")
        return xml(
          `<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>${instanceID}</instanceId><instanceType>m7i.large</instanceType><rootDeviceType>ebs</rootDeviceType><rootDeviceName>/dev/sda1</rootDeviceName>${options.spot ? "<instanceLifecycle>spot</instanceLifecycle>" : ""}<tagSet><item><key>lease</key><value>${leaseID}</value></item></tagSet><blockDeviceMapping><item><deviceName>/dev/sda1</deviceName><ebs><volumeId>${volumeID}</volumeId><deleteOnTermination>true</deleteOnTermination></ebs></item>${options.extraDisk ? "<item><deviceName>/dev/sdf</deviceName><ebs><volumeId>vol-abcdef</volumeId></ebs></item>" : ""}</blockDeviceMapping></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`,
        );
      if (action === "DescribeInstanceTypes")
        return xml(
          `<DescribeInstanceTypesResponse><instanceTypeSet><item><instanceType>m7i.large</instanceType><instanceStorageSupported>${options.localDisk ? "true" : "false"}</instanceStorageSupported></item></instanceTypeSet></DescribeInstanceTypesResponse>`,
        );
      if (action === "DescribeVolumes" && options.volumeDenied)
        return xml(
          "<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>private details</Message></Error></Errors></Response>",
          403,
        );
      if (
        action === "DescribeVolumes" &&
        deletionStarted &&
        !options.deleteDelayed &&
        pendingReads-- <= 0
      )
        deleted = true;
      if (action === "DescribeVolumes" && (options.volumeMissing || deleted))
        return xml(
          "<Response><Errors><Error><Code>InvalidVolume.NotFound</Code><Message>missing</Message></Error></Errors></Response>",
          400,
        );
      if (action === "DescribeVolumes")
        return xml(
          `<DescribeVolumesResponse><volumeSet><item><volumeId>${volumeID}</volumeId><status>${deletionStarted ? "deleting" : options.detachedVolume ? "available" : "in-use"}</status><tagSet><item><key>lease</key><value>${options.wrongVolumeOwner ? "another-lease" : leaseID}</value></item></tagSet><attachmentSet>${options.detachedVolume ? "" : "<item><instanceId>" + (options.movedVolume ? "i-fffffffffffffffff" : instanceID) + "</instanceId><device>/dev/sda1</device><status>attached</status></item>"}</attachmentSet></item></volumeSet></DescribeVolumesResponse>`,
        );
      if (action === "DeleteVolume") {
        if (options.deleteDenied)
          return xml(
            "<Response><Errors><Error><Code>UnauthorizedOperation</Code></Error></Errors></Response>",
            403,
          );
        deletionStarted = true;
        return xml("<DeleteVolumeResponse><return>true</return></DeleteVolumeResponse>");
      }
      if (
        action === "StopInstances" &&
        params.get("DryRun") === "true" &&
        !options.dryRunAcceptedNormally
      )
        return xml(
          `<Response><Errors><Error><Code>${options.dryRunDenied ? "UnauthorizedOperation" : "DryRunOperation"}</Code><Message>permission check</Message></Error></Errors></Response>`,
          412,
        );
      if (action === "StopInstances")
        return xml(
          `<StopInstancesResponse><instancesSet><item><instanceId>${options.wrongResponseID ? "i-abcdef" : instanceID}</instanceId></item></instancesSet></StopInstancesResponse>`,
        );
      throw new Error(`unexpected AWS operation ${action}`);
    }),
  );
  const client = new EC2SpotClient(
    { AWS_ACCESS_KEY_ID: "test-key", AWS_SECRET_ACCESS_KEY: "test-secret" } as Env,
    "eu-west-1",
  );
  return { client, actions, requests };
}

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("released original AWS root disk", () => {
  it("deletes exactly the detached owned original and verifies absence", async () => {
    const f = fixture({ detachedVolume: true });
    const guard = vi.fn<() => Promise<void>>(async () => {});
    await f.client.withLeaseOperation((session) =>
      session.deleteReleasedRootVolume(identity, leaseID, guard),
    );
    expect(guard).toHaveBeenCalledOnce();
    expect(
      f.requests.filter((p) => p.get("Action") === "DeleteVolume").map((p) => p.get("VolumeId")),
    ).toEqual([volumeID]);
    expect(f.actions.slice(-3)).toEqual(["DescribeVolumes", "DeleteVolume", "DescribeVolumes"]);
  });
  it.each([
    [{}, "not detached"],
    [{ movedVolume: true }, "attachment changed"],
    [{ detachedVolume: true, wrongVolumeOwner: true }, "ownership mismatch"],
    [{ detachedVolume: true, volumeDenied: true }, "UnauthorizedOperation"],
  ] as const)("refuses unsafe provider state %j", async (options, message) => {
    const f = fixture(options);
    await expect(
      f.client.withLeaseOperation((session) =>
        session.deleteReleasedRootVolume(identity, leaseID, async () => {}),
      ),
    ).rejects.toThrow(message);
    expect(f.actions).not.toContain("DeleteVolume");
  });
  it("honors the cleanup fence before deleting", async () => {
    const f = fixture({ detachedVolume: true });
    await expect(
      f.client.withLeaseOperation((session) =>
        session.deleteReleasedRootVolume(identity, leaseID, async () => {
          throw new Error("claim changed");
        }),
      ),
    ).rejects.toThrow("claim changed");
    expect(f.actions).not.toContain("DeleteVolume");
  });
  it.each([[{ detachedVolume: true, deleteDenied: true }, "UnauthorizedOperation"]] as const)(
    "does not mistake delete acceptance or failure for absence: %j",
    async (options, message) => {
      const f = fixture(options);
      await expect(
        f.client.withLeaseOperation((session) =>
          session.deleteReleasedRootVolume(identity, leaseID, async () => {}),
        ),
      ).rejects.toThrow(message);
      expect(f.actions.filter((action) => action === "DeleteVolume")).toHaveLength(1);
    },
  );
  it("accepts an already absent original without mutation", async () => {
    const f = fixture({ volumeMissing: true });
    await f.client.withLeaseOperation((session) =>
      session.deleteReleasedRootVolume(identity, leaseID, async () => {}),
    );
    expect(f.actions).not.toContain("DeleteVolume");
  });
  it.each([false, true])(
    "waits for asynchronous deletion without replay (already deleting=%s)",
    async (initiallyDeleting) => {
      const f = fixture({
        detachedVolume: true,
        deletePendingReads: initiallyDeleting ? 2 : 1,
        initiallyDeleting,
      });
      await f.client.withLeaseOperation((session) =>
        session.deleteReleasedRootVolume(identity, leaseID, async () => {}),
      );
      expect(f.actions.filter((action) => action === "DeleteVolume")).toHaveLength(
        initiallyDeleting ? 0 : 1,
      );
      expect(f.actions.filter((action) => action === "DescribeVolumes")).toHaveLength(3);
    },
  );
  it("bounds an unconfirmed deletion without repeating the mutation", async () => {
    const f = fixture({ detachedVolume: true, deleteDelayed: true });
    const start = Date.now();
    await expect(
      withProviderOperationDeadline(1_000, () =>
        f.client.withLeaseOperation((session) =>
          session.deleteReleasedRootVolume(identity, leaseID, async () => {}),
        ),
      ),
    ).rejects.toThrow("timed out");
    expect(Date.now() - start).toBeLessThan(4_000);
    expect(f.actions.filter((action) => action === "DeleteVolume")).toHaveLength(1);
  });
  it("honors caller cancellation during deletion observation", async () => {
    const f = fixture({ detachedVolume: true, deleteDelayed: true });
    const cancellation = new AbortController();
    await expect(
      f.client.withLeaseOperation(
        (session) =>
          session.deleteReleasedRootVolume(identity, leaseID, async () => {
            setTimeout(() => cancellation.abort(new Error("caller canceled cleanup")), 100);
          }),
        cancellation.signal,
      ),
    ).rejects.toThrow("caller canceled cleanup");
    expect(f.actions.filter((action) => action === "DeleteVolume")).toHaveLength(1);
  });
});

describe("AWS lifetime stop", () => {
  it("checks stop permission with a dry run against the exact owned instance", async () => {
    const f = fixture();
    await expect(
      f.client.withLeaseOperation((session) =>
        session.checkRetainedStopPermission(instanceID, leaseID),
      ),
    ).resolves.toBe(identity);
    expect(f.requests.at(-1)?.get("DryRun")).toBe("true");
    expect(f.requests.at(-1)?.get("InstanceId.1")).toBe(instanceID);
    expect(f.actions.filter((action) => action === "StopInstances")).toHaveLength(1);
  });
  it.each([{ dryRunDenied: true }, { dryRunAcceptedNormally: true }, { wrongVolumeOwner: true }])(
    "fails closed on unproved dry-run permission %j",
    async (options) => {
      const f = fixture(options);
      await expect(
        f.client.withLeaseOperation((session) =>
          session.checkRetainedStopPermission(instanceID, leaseID),
        ),
      ).rejects.toThrow(/permission check|DryRunOperation|retained root disk/);
      expect(
        f.requests
          .filter((params) => params.get("Action") === "StopInstances")
          .every((params) => params.get("DryRun") === "true"),
      ).toBe(true);
    },
  );
  it("reports exact root volume presence and requires explicit not-found for absence", async () => {
    let f = fixture();
    await expect(
      f.client.withLeaseOperation((session) => session.retainedVolumePresent(identity, leaseID)),
    ).resolves.toBe(true);
    f = fixture({ volumeMissing: true });
    await expect(
      f.client.withLeaseOperation((session) => session.retainedVolumePresent(identity, leaseID)),
    ).resolves.toBe(false);
    f = fixture({ wrongVolumeOwner: true });
    await expect(
      f.client.withLeaseOperation((session) => session.retainedVolumePresent(identity, leaseID)),
    ).rejects.toThrow("ownership mismatch");
  });
  it("uses one account-verified operation and validates the exact disk before StopInstances", async () => {
    const f = fixture();
    const assertOwner = vi.fn<() => Promise<void>>(async () => {});
    await f.client.withLeaseOperation(async (session) => {
      expect(await session.retainedServerIdentity(instanceID, leaseID)).toBe(identity);
      await session.stopRetainedServer(instanceID, leaseID, identity, assertOwner);
    });
    expect(assertOwner).toHaveBeenCalledOnce();
    expect(f.actions.filter((action) => action === "GetCallerIdentity")).toHaveLength(1);
    expect(f.actions.at(-1)).toBe("StopInstances");
    expect(f.actions).not.toContain("TerminateInstances");
  });
  it.each([{ spot: true }, { extraDisk: true }, { localDisk: true }, { wrongVolumeOwner: true }])(
    "refuses unsupported or foreign storage: %j",
    async (options) => {
      const f = fixture(options);
      await expect(
        f.client.withLeaseOperation((session) =>
          session.stopRetainedServer(instanceID, leaseID, identity, async () => {}),
        ),
      ).rejects.toThrow(/lifetime retention|retained root disk/);
      expect(f.actions).not.toContain("StopInstances");
    },
  );
  it("rechecks disk identity and cleanup ownership at the mutation boundary", async () => {
    const f = fixture();
    await expect(
      f.client.withLeaseOperation((session) =>
        session.stopRetainedServer(instanceID, leaseID, "another-disk", async () => {}),
      ),
    ).rejects.toThrow("changed");
    await expect(
      f.client.withLeaseOperation((session) =>
        session.stopRetainedServer(instanceID, leaseID, identity, async () => {
          throw new Error("claim changed");
        }),
      ),
    ).rejects.toThrow("claim changed");
    expect(f.actions).not.toContain("StopInstances");
  });
  it("does not treat an unrelated stop response as acceptance", async () => {
    const f = fixture({ wrongResponseID: true });
    await expect(
      f.client.withLeaseOperation((session) =>
        session.stopRetainedServer(instanceID, leaseID, identity, async () => {}),
      ),
    ).rejects.toThrow("did not confirm");
  });
  it("does not call instance termination complete while the retained disk still exists", async () => {
    const f = fixture();
    await expect(
      f.client.withLeaseOperation((session) => session.confirmRetainedVolumeDeleted(identity)),
    ).rejects.toThrow("not been confirmed");
  });
});

it.each([{ movedVolume: true }, { wrongVolumeOwner: true }, { volumeDenied: true }])(
  "refuses original disk presence after attachment, ownership or authority changes: %j",
  async (options) => {
    const f = fixture(options);
    await expect(
      f.client.withLeaseOperation((session) => session.retainedVolumePresent(identity, leaseID)),
    ).rejects.toThrow(/attachment changed|ownership mismatch|UnauthorizedOperation/);
    expect(f.actions).toEqual(["GetCallerIdentity", "DescribeVolumes"]);
    expect(f.requests[1]!.get("VolumeId.1")).toBe(volumeID);
  },
);
it("reports a detached original disk as present without modifying it", async () => {
  const f = fixture({ detachedVolume: true });
  await expect(
    f.client.withLeaseOperation((session) => session.retainedVolumePresent(identity, leaseID)),
  ).resolves.toBe(true);
  expect(f.actions).toEqual(["GetCallerIdentity", "DescribeVolumes"]);
  expect(f.requests[1]!.get("VolumeId.1")).toBe(volumeID);
});

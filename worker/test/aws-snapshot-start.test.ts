import { afterEach, expect, it, vi } from "vitest";

import { EC2SpotClient, type AWSTransientAMILifecycle } from "../src/aws";
import { leaseConfig } from "../src/config";

const credentials = { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" };

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

function snapshotClient() {
  const client = new EC2SpotClient(credentials as never, "eu-west-1");
  const internal = client as unknown as {
    ensureSSHKey: () => Promise<void>;
    snapshotBootMetadata: (
      snapshotID: string,
    ) => Promise<{ rootDeviceName: string; architecture: string }>;
    registerSnapshotImage: () => Promise<string>;
    waitForImageAvailable: (id: string) => Promise<string>;
    ensureSecurityGroup: () => Promise<string>;
    appliedServiceQuota: () => Promise<number>;
    ec2: (action: string, params: Record<string, string>) => Promise<unknown>;
  };
  internal.ensureSSHKey = vi.fn<() => Promise<void>>(async () => {});
  internal.snapshotBootMetadata = vi.fn<typeof internal.snapshotBootMetadata>(async () => ({
    rootDeviceName: "/dev/sda1",
    architecture: "x86_64",
  }));
  internal.registerSnapshotImage = vi.fn<() => Promise<string>>(async () => "ami-test");
  internal.waitForImageAvailable = vi.fn<(id: string) => Promise<string>>(async (id) => id);
  internal.ensureSecurityGroup = vi.fn<() => Promise<string>>(async () => "sg-test");
  internal.appliedServiceQuota = vi.fn<() => Promise<number>>(async () => 999);
  internal.ec2 = vi.fn<(action: string, params: Record<string, string>) => Promise<unknown>>(
    async (action, params) => {
      if (action === "DescribeImages" && params["ImageId.1"] === "ami-test") {
        return {
          imagesSet: {
            item: {
              imageId: "ami-test",
              rootDeviceName: "/dev/xvda",
              blockDeviceMapping: { item: { deviceName: "/dev/xvda", ebs: { volumeSize: 8 } } },
            },
          },
        };
      }
      if (action === "DescribeInstanceTypes") {
        return {
          instanceTypeSet: { item: { instanceType: "t3.small", vCpuInfo: { defaultVCpus: 2 } } },
        };
      }
      if (action === "RunInstances") {
        return {
          instancesSet: {
            item: {
              instanceId: "i-test",
              instanceType: "t3.small",
              instanceState: { name: "pending" },
            },
          },
        };
      }
      if (action === "DeregisterImage") {
        return { requestId: "test-deregistration", return: "true" };
      }
      return {};
    },
  );
  const start = (options: Parameters<EC2SpotClient["createServerWithFallback"]>[4] = {}) =>
    client.createServerWithFallback(
      leaseConfig({
        provider: "aws",
        awsRootGB: 150,
        awsSnapshot: "snap-test",
        serverType: "t3.small",
        serverTypeExplicit: true,
        sshPublicKey: "ssh-ed25519 fixture",
        capacity: { market: "on-demand" },
      }),
      "cbx_123456789abc",
      "test",
      "alice@example.com",
      options,
    );
  return { internal, start };
}

it("joins independent snapshot preparation before launching", async () => {
  const { internal, start } = snapshotClient();
  const gates = Array.from({ length: 3 }, () => Promise.withResolvers<void>());
  internal.registerSnapshotImage = vi.fn<() => Promise<string>>(async () => {
    await gates[0]!.promise;
    return "ami-test";
  });
  internal.ensureSecurityGroup = vi.fn<() => Promise<string>>(async () => {
    await gates[1]!.promise;
    return "sg-test";
  });
  internal.appliedServiceQuota = vi.fn<() => Promise<number>>(async () => {
    await gates[2]!.promise;
    return 999;
  });
  const pending = start();
  expect(internal.ensureSSHKey).toHaveBeenCalledOnce();
  await vi.waitFor(() => expect(internal.registerSnapshotImage).toHaveBeenCalledOnce());
  expect(internal.registerSnapshotImage).toHaveBeenCalledOnce();
  expect(internal.ensureSecurityGroup).toHaveBeenCalledOnce();
  expect(internal.appliedServiceQuota).toHaveBeenCalledOnce();
  gates[0]!.resolve();
  gates[1]!.resolve();
  await vi.waitFor(() => expect(internal.waitForImageAvailable).toHaveBeenCalledOnce());
  expect(internal.ec2).not.toHaveBeenCalled();
  gates[2]!.resolve();
  await pending;
  expect(internal.ec2).toHaveBeenCalledWith(
    "RunInstances",
    expect.objectContaining({ ImageId: "ami-test" }),
    expect.anything(),
  );
  expect(internal.ec2).toHaveBeenLastCalledWith(
    "DeregisterImage",
    { ImageId: "ami-test", DeleteAssociatedSnapshots: "false" },
    { exactResponseEnvelope: true },
  );
});

it("rejects a key conflict before image or ingress preparation", async () => {
  const { internal, start } = snapshotClient();
  internal.ensureSSHKey = async () => {
    throw new Error("key conflict");
  };
  await expect(start()).rejects.toThrow("key conflict");
  expect(internal.registerSnapshotImage).not.toHaveBeenCalled();
  expect(internal.ensureSecurityGroup).not.toHaveBeenCalled();
  expect(internal.ec2).not.toHaveBeenCalled();
});

it("leaves no transient AMI hold when reading snapshot metadata fails", async () => {
  const { internal, start } = snapshotClient();
  vi.mocked(internal.snapshotBootMetadata).mockRejectedValueOnce(new Error("snapshot read failed"));
  const transientAMIs = {
    reserve: vi.fn<AWSTransientAMILifecycle["reserve"]>(),
    capture: vi.fn<AWSTransientAMILifecycle["capture"]>(),
    complete: vi.fn<AWSTransientAMILifecycle["complete"]>(),
  };

  await expect(start({ transientAMIs })).rejects.toThrow("snapshot read failed");
  expect(internal.snapshotBootMetadata).toHaveBeenCalledExactlyOnceWith("snap-test");
  expect(transientAMIs.reserve).not.toHaveBeenCalled();
  expect(internal.registerSnapshotImage).not.toHaveBeenCalled();
  expect(internal.ec2).not.toHaveBeenCalled();
});

it.each(["ingress", "quota"])(
  "settles late image registration after %s failure before cleanup",
  async (failure) => {
    const { internal, start } = snapshotClient();
    const image = Promise.withResolvers<string>();
    internal.registerSnapshotImage = vi.fn<() => Promise<string>>(() => image.promise);
    const reject = async () => {
      throw new Error("preparation failed");
    };
    if (failure === "ingress") internal.ensureSecurityGroup = reject;
    if (failure === "quota") internal.appliedServiceQuota = reject;
    const pending = start().catch((error: unknown) => error);
    await Promise.resolve();
    expect(internal.ec2).not.toHaveBeenCalled();
    image.resolve("ami-late");
    expect(await pending).toMatchObject({ message: "preparation failed" });
    expect(internal.ec2).toHaveBeenCalledExactlyOnceWith(
      "DeregisterImage",
      { ImageId: "ami-late", DeleteAssociatedSnapshots: "false" },
      { exactResponseEnvelope: true },
    );
  },
);

it("joins late image registration when the ingress owner throws synchronously", async () => {
  const { internal, start } = snapshotClient();
  const image = Promise.withResolvers<string>();
  internal.registerSnapshotImage = () => image.promise;
  const pending = start({
    withIngress: () => {
      throw new Error("ingress owner failed");
    },
  }).catch((error: unknown) => error);
  await Promise.resolve();
  expect(internal.ec2).not.toHaveBeenCalled();
  image.resolve("ami-late");
  expect(await pending).toMatchObject({ message: "ingress owner failed" });
  expect(internal.ec2).toHaveBeenCalledExactlyOnceWith(
    "DeregisterImage",
    { ImageId: "ami-late", DeleteAssociatedSnapshots: "false" },
    { exactResponseEnvelope: true },
  );
});

it("observes an early available AMI without a five-second sleep", async () => {
  vi.useFakeTimers();
  const client = new EC2SpotClient(credentials as never, "eu-west-1") as unknown as {
    getImage: (id: string) => Promise<{ state: string }>;
    waitForImageAvailable: (id: string) => Promise<string>;
  };
  const started = Date.now();
  const observations: number[] = [];
  client.getImage = async () => {
    observations.push(Date.now() - started);
    return { state: Date.now() - started >= 400 ? "available" : "pending" };
  };
  const pending = client.waitForImageAvailable("ami-test");
  await vi.runAllTimersAsync();
  await expect(pending).resolves.toBe("ami-test");
  expect(observations).toEqual([0, 250, 750]);
});

it("bounds AMI polling by its original ten-minute deadline", async () => {
  vi.useFakeTimers();
  const client = new EC2SpotClient(credentials as never, "eu-west-1") as unknown as {
    getImage: () => Promise<{ state: string }>;
    waitForImageAvailable: (id: string) => Promise<string>;
  };
  client.getImage = vi.fn<() => Promise<{ state: string }>>(async () => ({ state: "pending" }));
  const started = Date.now();
  const pending = client.waitForImageAvailable("ami-test").catch((error: unknown) => error);
  await vi.runAllTimersAsync();
  expect(await pending).toMatchObject({ message: expect.stringContaining("timed out") });
  expect(Date.now() - started).toBe(600_000);
});

it("rejects an available AMI returned after the deadline", async () => {
  vi.useFakeTimers();
  const client = new EC2SpotClient(credentials as never, "eu-west-1") as unknown as {
    getImage: () => Promise<{ state: string }>;
    waitForImageAvailable: (id: string) => Promise<string>;
  };
  client.getImage = async () => {
    await new Promise((resolve) => setTimeout(resolve, 600_001));
    return { state: "available" };
  };
  const pending = client.waitForImageAvailable("ami-test").catch((error: unknown) => error);
  await vi.runAllTimersAsync();
  expect(await pending).toMatchObject({ message: expect.stringContaining("timed out") });
});

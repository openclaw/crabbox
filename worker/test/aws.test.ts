import { afterEach, describe, expect, it, vi } from "vitest";

import {
  type AWSTransientAMIRegistration,
  EC2SpotClient,
  addRunInstancesTagSpecifications,
  applyAWSRunInstanceTargetOptions,
  awsAvailabilityZoneForRegion,
  awsCapacityReadinessCheckForQuota,
  awsHostIDsFromSet,
  awsLeaseImageIdentity,
  awsLaunchCandidates,
  awsMacHostIDFromDescribeHosts,
  awsMacHostOfferingsFromDescribeInstanceTypeOfferings,
  awsManagedSecurityGroupName,
  awsProvisioningErrorCategory,
  awsQuotaCodeForMarket,
  awsQuotaPreflightAttempt,
  awsRegionCandidates,
  awsReleaseHostsResult,
  crabboxSSHIngressRules,
  createSecurityGroupParams,
  isAWSInvalidHostIDError,
  isAWSInstanceNotFoundError,
  isAWSMarketFallbackError,
  isRetryableAWSProvisioningError,
  staleCrabboxSSHIngressRules,
} from "../src/aws";
import { createAWSProvisioningDiagnostics } from "../src/aws-provisioning-diagnostics";
import {
  awsMacOSInstanceTypeCandidates,
  awsPromotedAMIConfigKey,
  leaseConfig,
  type LeaseConfig,
} from "../src/config";
import { appendCreationSteps, withCreationSteps } from "../src/creation-events";
import type { LeaseRecord, ProviderMachine } from "../src/types";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("aws provider", () => {
  it("projects existing AWS preparation measurements into coordinator steps", async () => {
    vi.spyOn(console, "info").mockImplementation(() => {});
    const { client, config } = awsMarketFallbackHarness("");
    await withCreationSteps(async () => {
      await client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "test",
        "alice@example.com",
      );
      const lease: Pick<LeaseRecord, "creationEvents"> = {};
      appendCreationSteps(lease);
      const steps = lease.creationEvents?.map((event) => event.step);
      expect(steps).toEqual(
        expect.arrayContaining([
          "aws.key_pair",
          "aws.image",
          "aws.security_group",
          "aws.quota",
          "aws.instance_types",
          "aws.user_data_render",
          "aws.instance_create",
        ]),
      );
      expect(
        lease.creationEvents?.every(
          (event) => event.source === "coordinator" && event.durationMs! >= 0,
        ),
      ).toBe(true);
    });
  });

  it("bounds repeated diagnostic buckets and records failures without error payloads", async () => {
    const log = vi.spyOn(console, "info").mockImplementation(() => {});
    const diagnostics = createAWSProvisioningDiagnostics("x".repeat(10_000), "r".repeat(10_000));
    for (let index = 0; index < 10_000; index += 1) diagnostics.record("authorize_duplicate", 0);
    const failure = new Error("private-error-canary");
    await expect(
      diagnostics.measure("instance_create", async () => {
        throw failure;
      }),
    ).rejects.toBe(failure);
    diagnostics.finish("failure");
    const encoded = String(log.mock.calls[0]![0]);
    const result = JSON.parse(encoded);
    expect(result).toMatchObject({
      outcome: "failure",
      leaseId: "x".repeat(64),
      region: "r".repeat(32),
    });
    expect(result.steps).toHaveLength(2);
    expect(result.steps).toEqual(
      expect.arrayContaining([
        { name: "authorize_duplicate", count: 10_000, totalMs: 0, errors: 0 },
        expect.objectContaining({ name: "instance_create", count: 1, errors: 1 }),
      ]),
    );
    expect(encoded).not.toContain("private-error-canary");
    expect(encoded.length).toBeLessThan(8192);
  });

  it("keeps overlapping creates on a shared client in separate diagnostic records", async () => {
    const log = vi.spyOn(console, "info").mockImplementation(() => {});
    const { client, config } = awsMarketFallbackHarness("");
    let release!: () => void;
    let entered!: () => void;
    const waiting = new Promise<void>((resolve) => {
      entered = resolve;
    });
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const first = client.createServerWithFallback(
      config,
      "cbx_000000000001",
      "first",
      "alice@example.com",
      {
        withIngress: async (apply) => {
          entered();
          await gate;
          return apply(["198.51.100.1/32"]);
        },
      },
    );
    try {
      await waiting;
      await client.createServerWithFallback(
        config,
        "cbx_000000000002",
        "second",
        "alice@example.com",
      );
      expect(log).toHaveBeenCalledTimes(1);
      expect(JSON.parse(String(log.mock.calls[0]![0])).leaseId).toBe("cbx_000000000002");
    } finally {
      release();
      await first;
    }
    const records = log.mock.calls.map(([value]) => JSON.parse(String(value)));
    expect(records.map((value) => value.leaseId)).toEqual(["cbx_000000000002", "cbx_000000000001"]);
    expect(
      records.map(
        (value) =>
          value.steps.find((step: { name: string }) => step.name === "authorize_ingress").count,
      ),
    ).toEqual([2, 4]);
  });

  it.each([
    { cidrs: [" 203.0.113.7/32 ", "2001:db8::1/128"] },
    { cidrs: ["203.0.113.7/32", "2001:db8::1/128", " 2001:db8::1/128 "] },
  ])(
    "reports request step costs and deduplicates desired ingress without logging payloads ($cidrs)",
    async ({ cidrs }) => {
      vi.useFakeTimers({ toFake: ["Date"] });
      vi.setSystemTime(new Date("2026-05-02T00:00:00Z"));
      const log = vi.spyOn(console, "info").mockImplementation(() => {});
      const { client, config } = awsMarketFallbackHarness("");
      const baseFetch = globalThis.fetch;
      const actions: string[] = [];
      const authorized: Array<[string | null, string | null]> = [];
      const authorizationGates = new Map<
        string,
        { arrived: number; gate: ReturnType<typeof Promise.withResolvers<void>> }
      >();
      vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        if (action === "AuthorizeSecurityGroupIngress") {
          authorized.push([
            params.get("IpPermissions.1.FromPort"),
            params.get("IpPermissions.1.IpRanges.1.CidrIp") ??
              params.get("IpPermissions.1.Ipv6Ranges.1.CidrIpv6"),
          ]);
        }
        if (action) actions.push(action);
        if (action === "DescribeSecurityGroups") {
          return ec2XMLResponse(
            `<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-fixture</groupId><ipPermissions>${["22", "443"].map((port) => `<item><ipProtocol>tcp</ipProtocol><fromPort>${port}</fromPort><toPort>${port}</toPort><ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges></item>`).join("")}</ipPermissions></item></securityGroupInfo></DescribeSecurityGroupsResponse>`,
          );
        }
        if (action === "AuthorizeSecurityGroupIngress" || action === "RevokeSecurityGroupIngress") {
          const authorize = action === "AuthorizeSecurityGroupIngress";
          if (authorize) {
            const port = params.get("IpPermissions.1.FromPort")!;
            const batch = authorizationGates.get(port) ?? {
              arrived: 0,
              gate: Promise.withResolvers<void>(),
            };
            authorizationGates.set(port, batch);
            if (++batch.arrived === 2) {
              vi.setSystemTime(Date.now() + 7);
              batch.gate.resolve();
            }
            await batch.gate.promise;
          } else {
            vi.setSystemTime(Date.now() + 3);
          }
          return ec2XMLResponse(
            `<Response><Errors><Error><Code>${authorize ? "InvalidPermission.Duplicate" : "InvalidPermission.NotFound"}</Code><Message>private-rule-canary</Message></Error></Errors></Response>`,
            400,
          );
        }
        return baseFetch(request);
      });
      const result = await client.createServerWithFallback(
        { ...config, sshPort: "22", sshFallbackPorts: ["443"] },
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
        { withIngress: (apply) => apply(cidrs) },
      );
      expect(result.server.id).toBeDefined();
      expect(actions.filter((action) => action === "AuthorizeSecurityGroupIngress")).toHaveLength(
        4,
      );
      expect(authorized.toSorted()).toEqual(
        [
          ["22", "203.0.113.7/32"],
          ["22", "2001:db8::1/128"],
          ["443", "203.0.113.7/32"],
          ["443", "2001:db8::1/128"],
        ].toSorted(),
      );
      expect(actions.filter((action) => action === "RevokeSecurityGroupIngress")).toHaveLength(2);
      expect(log).toHaveBeenCalledTimes(1);
      const encoded = String(log.mock.calls[0]![0]);
      const diagnostic = JSON.parse(encoded);
      expect(diagnostic).toMatchObject({
        component: "crabbox_aws_provisioning",
        leaseId: "cbx_abcdef123456",
        region: "eu-west-1",
        outcome: "success",
      });
      expect(diagnostic.steps).toEqual(
        expect.arrayContaining([
          expect.objectContaining({
            name: "authorize_ingress",
            count: 4,
            totalMs: 28,
            errors: 4,
            transport: expect.objectContaining({
              requests: 4,
              requestMs: 28,
              signInvocations: 4,
              signCompletions: 4,
              signFailures: 0,
              requestFailures: 0,
            }),
          }),
          { name: "authorize_duplicate", count: 4, totalMs: 0, errors: 0 },
          expect.objectContaining({
            name: "revoke_world",
            count: 2,
            totalMs: 6,
            errors: 2,
            transport: expect.objectContaining({
              requests: 2,
              requestMs: 6,
              signInvocations: 2,
              signCompletions: 2,
              signFailures: 0,
              requestFailures: 0,
            }),
          }),
          { name: "revoke_world_absent", count: 2, totalMs: 0, errors: 0 },
        ]),
      );
      for (const privateValue of [
        "private-rule-canary",
        "alice@example.com",
        "203.0.113.7",
        "2001:db8",
        "ssh-ed25519",
      ])
        expect(encoded).not.toContain(privateValue);
      expect(encoded.length).toBeLessThan(8192);
      log.mockRestore();
    },
  );

  it.each([
    { first: "quota", ingressFails: false },
    { first: "ingress", ingressFails: false },
    { first: "quota", ingressFails: true },
    { first: "ingress", ingressFails: true },
  ])(
    "overlaps quota and ingress, joining both before launch or failure ($first first, failure=$ingressFails)",
    async ({ first, ingressFails }) => {
      const log = vi.spyOn(console, "info").mockImplementation(() => {});
      const { client, config, markets } = awsMarketFallbackHarness("");
      const baseFetch = globalThis.fetch;
      const quotaGate = Promise.withResolvers<void>();
      const ingressGate = Promise.withResolvers<void>();
      const entered = new Set<string>();
      const completed = new Set<string>();
      let quotaReads = 0;
      vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          quotaReads += 1;
          entered.add("quota");
          await quotaGate.promise;
          const response = await baseFetch(request);
          completed.add("quota");
          return response;
        }
        return baseFetch(request);
      });
      const failure = new Error("ingress preparation failed");
      let settled = false;
      const creating = client
        .createServerWithFallback(config, "cbx_abcdef123456", "violet-prawn", "alice@example.com", {
          withIngress: async (apply) => {
            entered.add("ingress");
            await ingressGate.promise;
            try {
              if (ingressFails) throw failure;
              return await apply(["198.51.100.1/32"]);
            } finally {
              completed.add("ingress");
            }
          },
        })
        .then(
          (value) => {
            settled = true;
            return { value };
          },
          (error: unknown) => {
            settled = true;
            return { error };
          },
        );
      try {
        await vi.waitFor(() => expect(entered).toEqual(new Set(["quota", "ingress"])));
        expect(markets).toEqual([]);
        (first === "quota" ? quotaGate : ingressGate).resolve();
        await vi.waitFor(() => expect(completed.has(first)).toBe(true));
        await new Promise<void>((resolve) => setImmediate(resolve));
        expect(settled).toBe(false);
        expect(markets).toEqual([]);
        expect(log).not.toHaveBeenCalled();
        (first === "quota" ? ingressGate : quotaGate).resolve();
        const result = await creating;
        expect(result.error ?? result.value?.server.cloudID).toBe(
          ingressFails ? failure : "i-fallback",
        );
        expect(markets).toEqual(ingressFails ? [] : ["spot"]);
        expect(quotaReads).toBe(1);
        expect(log).toHaveBeenCalledTimes(1);
        const diagnostic = JSON.parse(String(log.mock.calls[0]![0]));
        expect(diagnostic.outcome).toBe(ingressFails ? "failure" : "success");
        expect(diagnostic.steps).toContainEqual(
          expect.objectContaining({ name: "quota", count: 1, errors: 0 }),
        );
      } finally {
        quotaGate.resolve();
        ingressGate.resolve();
        await creating;
      }
    },
  );

  it.each([
    {
      market: "spot" as const,
      quota: 32,
      types: ["c7a.48xlarge", "t3.small"],
      attempted: ["spot:t3.small"],
      reads: ["spot"],
    },
    {
      market: "spot" as const,
      quota: 1,
      types: ["t3.small"],
      attempted: ["on-demand:t3.small"],
      reads: ["spot", "on-demand"],
    },
    {
      market: "on-demand" as const,
      quota: 1,
      types: ["t3.small"],
      attempted: [],
      reads: ["on-demand"],
    },
    {
      market: "spot" as const,
      quota: undefined,
      types: ["t3.small"],
      attempted: ["spot:t3.small"],
      reads: ["spot"],
    },
    {
      market: "on-demand" as const,
      quota: 191,
      types: ["c7a.metal-48xl"],
      attempted: [],
      reads: ["on-demand"],
    },
    {
      market: "on-demand" as const,
      quota: 192,
      types: ["c7a.metal-48xl"],
      attempted: ["on-demand:c7a.metal-48xl"],
      reads: ["on-demand"],
    },
    {
      market: "on-demand" as const,
      quota: 32,
      types: ["g4dn.metal"],
      attempted: ["on-demand:g4dn.metal"],
      reads: ["on-demand"],
    },
  ])("keeps quota admission and market-scoped reuse ($market, quota=$quota)", async (scenario) => {
    const log = vi.spyOn(console, "info").mockImplementation(() => {});
    const { client, config, attempted, metadataReads } = awsMarketFallbackHarness(
      "",
      scenario.market,
      scenario.types,
    );
    const baseFetch = globalThis.fetch;
    const reads: string[] = [];
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (!new URL(request.url).hostname.startsWith("servicequotas.")) return baseFetch(request);
      const body = (await request.json()) as { QuotaCode: string };
      const market = body.QuotaCode === awsQuotaCodeForMarket("spot") ? "spot" : "on-demand";
      reads.push(market);
      return scenario.quota === undefined
        ? new Response("quota unavailable", { status: 403 })
        : Response.json({ Quota: { Value: market === scenario.market ? scenario.quota : 999 } });
    });
    const creating = client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );
    const outcome = await creating.then(
      () => "created",
      (error: unknown) => String(error),
    );
    expect(outcome).toMatch(scenario.attempted.length ? /^created$/ : /quota/);
    expect(attempted).toEqual(scenario.attempted);
    expect(reads).toEqual(scenario.reads);
    expect(metadataReads).toEqual([scenario.types]);
    const diagnostic = JSON.parse(String(log.mock.calls[0]![0]));
    expect(diagnostic.steps).toContainEqual(
      expect.objectContaining({ name: "quota", count: reads.length }),
    );
  });

  it.each([
    { name: "missing", metadata: {} },
    { name: "zero", metadata: { "c7a.metal-48xl": 0 } },
    { name: "malformed", metadata: { "c7a.metal-48xl": "invalid" } },
    { name: "denied", metadata: "denied" as const },
  ])(
    "keeps $name instance metadata unknown without blocking ordinary launches",
    async ({ metadata }) => {
      const { client, config, attempted } = awsMarketFallbackHarness(
        "",
        "on-demand",
        ["c7a.metal-48xl"],
        metadata,
      );
      const [readiness] = await client.capacityReadinessChecks(config);
      expect(readiness).toMatchObject({
        status: "skip",
        details: { default_needed_vcpus: "unknown", hint: "unknown_instance_vcpus" },
      });
      expect(readiness?.details).not.toHaveProperty("recommended_type");
      await client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      );
      expect(attempted).toEqual(["on-demand:c7a.metal-48xl"]);
    },
  );

  it("uses described vCPUs without claiming available capacity", async () => {
    const { client, config, metadataReads } = awsMarketFallbackHarness(
      "",
      "on-demand",
      ["c7a.metal-48xl"],
      { "c7a.metal-48xl": 192 },
    );
    const baseFetch = globalThis.fetch;
    let quota = 191;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      return new URL(request.url).hostname.startsWith("servicequotas.")
        ? Response.json({ Quota: { Value: quota } })
        : baseFetch(request);
    });
    const [warning] = await client.capacityReadinessChecks(config);
    expect(warning).toMatchObject({ status: "warning", details: { default_needed_vcpus: "192" } });
    expect(warning?.details).not.toHaveProperty("recommended_type");
    quota = 192;
    const [check] = await client.capacityReadinessChecks(config);
    const details = {
      capacity: "unknown",
      quota_limit: "sufficient",
      usage: "unchecked",
      hint: "check_regional_quota_usage",
    };
    expect(check).toMatchObject({ status: "ok", details });
    for (const [key, value] of Object.entries(details)) {
      expect(check?.message).toContain(`${key}=${value}`);
    }
    expect(metadataReads).toHaveLength(2);
  });

  it.each(["im4gn.16xlarge", "is4gen.8xlarge"])(
    "checks Standard-instance quotas for %s",
    async (serverType) => {
      const { client, config } = awsMarketFallbackHarness("", "on-demand", [serverType], {
        [serverType]: 96,
      });
      expect(await client.capacityReadinessChecks(config)).toMatchObject([
        { status: "ok", details: { default_needed_vcpus: "96", quota_code: "L-1216C47A" } },
      ]);
      expect(awsQuotaPreflightAttempt(serverType, "on-demand", "eu-west-1", 32, 96)).toMatchObject({
        category: "quota",
      });
    },
  );

  it.each(["g4dn.metal", "p5.48xlarge", "trn1.32xlarge", "inf2.48xlarge", "hpc7a.96xlarge"])(
    "does not compare %s against Standard-instance quotas",
    async (serverType) => {
      const { client, config } = awsMarketFallbackHarness("", "on-demand", [serverType], {
        [serverType]: 96,
      });
      expect(await client.capacityReadinessChecks(config)).toMatchObject([
        {
          status: "skip",
          details: { hint: "unsupported_instance_quota", default_needed_vcpus: "96" },
        },
      ]);
      expect(
        awsQuotaPreflightAttempt(serverType, "on-demand", "eu-west-1", 32, 96),
      ).toBeUndefined();
    },
  );

  it("tags every checkpoint AMI backing snapshot with its exact ownership claim", async () => {
    let submitted: URLSearchParams | undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        submitted = new URLSearchParams(await request.clone().text());
        return ec2XMLResponse(
          "<CreateImageResponse><imageId>ami-owned</imageId></CreateImageResponse>",
        );
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );
    await client.createImage("i-owned", "checkpoint-image", true, {
      checkpointID: "chk_owned_snapshots",
      tokenHash: "a".repeat(64),
      sourceLeaseID: "cbx_abcdef123456",
    });
    expect(submitted?.get("TagSpecification.2.ResourceType")).toBe("snapshot");
    expect(submitted?.get("TagSpecification.2.Tag.3.Value")).toBe("chk_owned_snapshots");
    expect(submitted?.get("TagSpecification.2.Tag.4.Value")).toBe("a".repeat(64));
    expect(submitted?.get("TagSpecification.2.Tag.5.Value")).toBe("cbx_abcdef123456");
  });

  it("records a stock AMI honestly even when stale promoted identity is present", () => {
    const config = leaseConfig({
      provider: "aws",
      awsUseStockImage: true,
      sshPublicKey: "ssh-ed25519 test",
    });
    config.selectedImage = {
      id: "ami-stock",
      source: "promoted",
      provider: "aws",
      kind: "aws-ami",
      region: "eu-west-1",
      revision: "stale",
    };
    config.awsPromotedAMIs.stale = "ami-stock";
    expect(awsLeaseImageIdentity(config, "ami-stock", "eu-west-1")).toEqual({
      id: "ami-stock",
      source: "stock",
      provider: "aws",
      kind: "aws-ami",
      region: "eu-west-1",
    });
  });

  it("uses the launched fallback AMI for provider image labels", () => {
    const config = leaseConfig({
      awsRootGB: 400,
      provider: "aws",
      sshPublicKey: "ssh-ed25519 test",
    });
    config.selectedImage = {
      id: "ami-primary",
      source: "promoted",
      provider: "aws",
      kind: "aws-ami",
      region: "eu-west-1",
      revision: "selected-revision",
    };
    config.awsPromotedAMIs[awsPromotedAMIConfigKey("us-east-1", config.serverType)] =
      "ami-fallback";

    expect(awsLeaseImageIdentity(config, "ami-fallback", "us-east-1")).toMatchObject({
      id: "ami-fallback",
      source: "promoted",
      region: "us-east-1",
    });
    expect(awsLeaseImageIdentity(config, "ami-fallback", "us-east-1")).not.toHaveProperty(
      "revision",
    );
    expect(awsLeaseImageIdentity(config, "ami-primary", "eu-west-1").revision).toBe(
      "selected-revision",
    );
    expect(awsLeaseImageIdentity(config, "ami-primary", "us-east-1")).not.toHaveProperty(
      "revision",
    );
  });

  it("rejects a canonical SSH key name reserved for another lease", async () => {
    const fetchMock = vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>();
    vi.stubGlobal("fetch", fetchMock);
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as {
      ensureSSHKey(name: string, publicKey: string, leaseID: string): Promise<void>;
    };

    await expect(
      client.ensureSSHKey(
        "crabbox-cbx-000000000001",
        "ssh-ed25519 requested-key",
        "cbx_abcdef123456",
      ),
    ).rejects.toThrow("is reserved for lease cbx_000000000001");
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("binds canonical SSH key reuse and deletion to lease ownership tags", async () => {
    const actions: string[] = [];
    let deleteParams: URLSearchParams | undefined;
    let owned = false;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        actions.push(action);
        if (action === "DeleteKeyPair") deleteParams = params;
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(`<DescribeKeyPairsResponse><keySet><item>
            <keyName>crabbox-cbx-abcdef123456</keyName>
            <publicKey>ssh-ed25519 requested-key old-comment</publicKey>
            <keyPairId>key-immutable-1</keyPairId>
            <tagSet><item><key>crabbox</key><value>true</value></item><item><key>created_by</key><value>crabbox</value></item><item><key>lease</key><value>${owned ? "cbx_abcdef123456" : "cbx_000000000001"}</value></item></tagSet>
          </item></keySet></DescribeKeyPairsResponse>`);
        }
        return ec2XMLResponse(`<${action}Response />`);
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );
    const keyClient = client as unknown as {
      ensureSSHKey(name: string, publicKey: string, leaseID: string): Promise<void>;
    };

    await expect(
      keyClient.ensureSSHKey(
        "crabbox-cbx-abcdef123456",
        "ssh-ed25519 requested-key new-comment",
        "cbx_abcdef123456",
      ),
    ).rejects.toThrow("is not owned by lease cbx_abcdef123456");
    owned = true;
    await expect(
      keyClient.ensureSSHKey(
        "crabbox-cbx-abcdef123456",
        "ssh-ed25519 requested-key new-comment",
        "cbx_abcdef123456",
      ),
    ).resolves.toBeUndefined();

    owned = false;
    await expect(
      client.deleteSSHKey("crabbox-cbx-abcdef123456", "cbx_abcdef123456"),
    ).rejects.toThrow("ownership does not match lease cbx_abcdef123456");
    owned = true;
    await client.deleteSSHKey("crabbox-cbx-abcdef123456", "cbx_abcdef123456");
    expect(actions).toEqual([
      "DescribeKeyPairs",
      "DescribeKeyPairs",
      "DescribeKeyPairs",
      "DescribeKeyPairs",
      "DeleteKeyPair",
    ]);
    expect(deleteParams?.get("KeyPairId")).toBe("key-immutable-1");
    expect(deleteParams?.get("KeyName")).toBeNull();
  });

  it("tags imported canonical SSH keys with their lease ID", async () => {
    let importParams: URLSearchParams | undefined;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<Response><Errors><Error><Code>InvalidKeyPair.NotFound</Code><Message>missing</Message></Error></Errors></Response>",
            400,
          );
        }
        importParams = params;
        return ec2XMLResponse("<ImportKeyPairResponse />");
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as {
      ensureSSHKey(name: string, publicKey: string, leaseID: string): Promise<void>;
    };

    await client.ensureSSHKey(
      "crabbox-cbx-abcdef123456",
      "ssh-ed25519 requested-key",
      "cbx_abcdef123456",
    );

    expect(importParams?.get("Action")).toBe("ImportKeyPair");
    expect(importParams?.get("TagSpecification.1.Tag.3.Key")).toBe("lease");
    expect(importParams?.get("TagSpecification.1.Tag.3.Value")).toBe("cbx_abcdef123456");
  });

  it("refuses to delete an owned AWS SSH key without an immutable key pair ID", async () => {
    const actions: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        actions.push(params.get("Action") ?? "");
        return ec2XMLResponse(`<DescribeKeyPairsResponse><keySet><item>
          <keyName>crabbox-cbx-abcdef123456</keyName>
          <tagSet><item><key>crabbox</key><value>true</value></item><item><key>created_by</key><value>crabbox</value></item><item><key>lease</key><value>cbx_abcdef123456</value></item></tagSet>
        </item></keySet></DescribeKeyPairsResponse>`);
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );

    await expect(
      client.deleteSSHKey("crabbox-cbx-abcdef123456", "cbx_abcdef123456"),
    ).rejects.toThrow("missing its immutable key pair ID");
    expect(actions).toEqual(["DescribeKeyPairs"]);
  });

  it("rejects an existing SSH key with different public key material", async () => {
    let describeParams: URLSearchParams | undefined;
    const actions: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        actions.push(action);
        if (action === "DescribeKeyPairs") {
          describeParams = params;
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx-abcdef123456</keyName><publicKey>ssh-ed25519 other-key</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        return ec2XMLResponse("<UnexpectedResponse />", 500);
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );

    await expect(
      client.createServerWithFallback(
        leaseConfig({
          awsRootGB: 400,
          provider: "aws",
          providerKey: "crabbox-cbx-abcdef123456",
          sshPublicKey: "ssh-ed25519 requested-key",
        }),
        "cbx_abcdef123456",
        "blue-lobster",
        "alice@example.com",
      ),
    ).rejects.toThrow("aws ssh key crabbox-cbx-abcdef123456 exists with different public key");
    expect(describeParams?.get("IncludePublicKey")).toBe("true");
    expect(actions).toEqual(["DescribeKeyPairs"]);
  });

  it("separates managed workspace and ordinary runner security groups", () => {
    expect(awsManagedSecurityGroupName({ providerKey: "crabbox-steipete" })).toBe(
      "crabbox-runners",
    );
    expect(awsManagedSecurityGroupName({ providerKey: "crabbox-workspace-0123456789ab" })).toBe(
      "crabbox-workspaces",
    );
  });

  it("uses the EC2 query parameter names for security group creation", () => {
    const params = createSecurityGroupParams("crabbox-runners", "vpc-123");

    expect(params).toMatchObject({
      GroupDescription: "Crabbox ephemeral test runners",
      GroupName: "crabbox-runners",
      VpcId: "vpc-123",
      "TagSpecification.1.ResourceType": "security-group",
      "TagSpecification.1.Tag.1.Key": "Name",
      "TagSpecification.1.Tag.1.Value": "crabbox-runners",
      "TagSpecification.1.Tag.2.Key": "crabbox",
      "TagSpecification.1.Tag.2.Value": "true",
      "TagSpecification.1.Tag.3.Key": "created_by",
      "TagSpecification.1.Tag.3.Value": "crabbox",
    });
    expect(params).not.toHaveProperty("Description");
  });

  it("keeps workspace ingress off the configured runner security group", async () => {
    let describedGroupID = "";
    let describedGroupName = "";
    let authorizedCIDR = "";
    let revokedWorld = false;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        if (action === "DescribeVpcs") {
          return ec2XMLResponse(
            "<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-default</vpcId></item></vpcSet></DescribeVpcsResponse>",
          );
        }
        if (action === "DescribeSecurityGroups") {
          describedGroupID = params.get("GroupId.1") ?? "";
          describedGroupName = params.get("GroupName.1") ?? "";
          return ec2XMLResponse(
            "<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-workspaces</groupId><groupName>crabbox-workspaces</groupName><vpcId>vpc-default</vpcId><ipPermissions /></item></securityGroupInfo></DescribeSecurityGroupsResponse>",
          );
        }
        if (action === "RevokeSecurityGroupIngress") {
          revokedWorld ||= params.get("IpPermissions.1.IpRanges.1.CidrIp") === "0.0.0.0/0";
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          authorizedCIDR =
            params.get("IpPermissions.1.IpRanges.1.CidrIp") ?? params.get("CidrIp") ?? "";
          return ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-runners",
      } as never,
      "eu-west-1",
    );

    await client.refreshSSHIngress(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        providerKey: "crabbox-workspace-0123456789ab",
        awsSSHCIDRs: ["0.0.0.0/0"],
        sshPublicKey: "ssh-ed25519 test",
      }),
    );

    expect(describedGroupID).toBe("");
    expect(describedGroupName).toBe("crabbox-workspaces");
    expect(authorizedCIDR).toBe("0.0.0.0/0");
    expect(revokedWorld).toBe(false);
  });

  it("recovers when another create wins the shared security group race", async () => {
    let describeSecurityGroups = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        if (action === "DescribeVpcs") {
          return ec2XMLResponse(
            "<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-default</vpcId></item></vpcSet></DescribeVpcsResponse>",
          );
        }
        if (action === "DescribeSecurityGroups") {
          describeSecurityGroups += 1;
          return ec2XMLResponse(
            describeSecurityGroups === 1
              ? "<Response><Errors><Error><Code>InvalidGroup.NotFound</Code><Message>not yet visible</Message></Error></Errors></Response>"
              : "<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-raced</groupId><ipPermissions /></item></securityGroupInfo></DescribeSecurityGroupsResponse>",
            describeSecurityGroups === 1 ? 400 : 200,
          );
        }
        if (action === "CreateSecurityGroup") {
          return ec2XMLResponse(
            "<Response><Errors><Error><Code>InvalidGroup.Duplicate</Code><Message>already exists</Message></Error></Errors></Response>",
            400,
          );
        }
        if (action === "RevokeSecurityGroupIngress") {
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          return ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );

    await client.refreshSSHIngress(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        awsSSHCIDRs: ["198.51.100.77/32"],
        sshPublicKey: "ssh-ed25519 test",
      }),
      { reconcile: "additive" },
    );

    expect(describeSecurityGroups).toBe(2);
  });

  it("retries raced security group discovery and initial ingress propagation", async () => {
    let describeSecurityGroups = 0;
    let authorizeIngress = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        if (action === "DescribeVpcs") {
          return ec2XMLResponse(
            "<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-default</vpcId></item></vpcSet></DescribeVpcsResponse>",
          );
        }
        if (action === "DescribeSecurityGroups") {
          describeSecurityGroups += 1;
          return ec2XMLResponse(
            describeSecurityGroups < 3
              ? "<DescribeSecurityGroupsResponse><securityGroupInfo /></DescribeSecurityGroupsResponse>"
              : "<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-raced</groupId><ipPermissions /></item></securityGroupInfo></DescribeSecurityGroupsResponse>",
          );
        }
        if (action === "CreateSecurityGroup") {
          return ec2XMLResponse(
            "<Response><Errors><Error><Code>InvalidGroup.Duplicate</Code><Message>already exists</Message></Error></Errors></Response>",
            400,
          );
        }
        if (action === "RevokeSecurityGroupIngress") {
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          authorizeIngress += 1;
          return authorizeIngress === 1
            ? ec2XMLResponse(
                "<Response><Errors><Error><Code>InvalidGroup.NotFound</Code><Message>not visible</Message></Error></Errors></Response>",
                400,
              )
            : ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );

    await client.refreshSSHIngress(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        awsSSHCIDRs: ["198.51.100.77/32"],
        sshPublicKey: "ssh-ed25519 test",
      }),
      { reconcile: "additive" },
    );

    expect(describeSecurityGroups).toBe(3);
    expect(authorizeIngress).toBe(3);
  });

  it("extracts only Crabbox-owned SSH ingress rules from AWS security groups", () => {
    expect(
      crabboxSSHIngressRules(
        {
          ipPermissions: {
            item: [
              {
                fromPort: 2222,
                ipProtocol: "tcp",
                ipRanges: {
                  item: [
                    { cidrIp: "203.0.113.10/32", description: "Crabbox SSH" },
                    { cidrIp: "198.51.100.20/32", description: "other" },
                  ],
                },
                ipv6Ranges: {
                  item: { cidrIpv6: "2001:db8::1/128", description: "Crabbox SSH" },
                },
                toPort: 2222,
              },
              {
                fromPort: 443,
                ipProtocol: "tcp",
                ipRanges: { item: { cidrIp: "203.0.113.30/32", description: "Crabbox SSH" } },
                toPort: 443,
              },
            ],
          },
        },
        ["2222"],
      ),
    ).toEqual([
      { cidr: "203.0.113.10/32", family: "ipv4", port: "2222" },
      { cidr: "2001:db8::1/128", family: "ipv6", port: "2222" },
    ]);
  });

  it("reports parsed AWS XML query errors instead of the XML declaration", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        return new Response(
          `<?xml version="1.0" encoding="UTF-8"?>
<Response>
  <Errors>
    <Error>
      <Code>AuthFailure</Code>
      <Message>AWS was not able to validate the provided access credentials</Message>
    </Error>
  </Errors>
  <RequestID>req-1</RequestID>
</Response>`,
          { status: 400 },
        );
      }),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.listCrabboxServers()).rejects.toThrow(
      "aws DescribeInstances: http 400: AuthFailure: AWS was not able to validate the provided access credentials",
    );
  });

  it("treats only EC2's exact missing-instance error as an absent server", async () => {
    let code = "InvalidInstanceID.NotFound";
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(
            `<Response><Errors><Error><Code>${code}</Code><Message>missing</Message></Error></Errors></Response>`,
            { status: 400 },
          ),
      ),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.findServer("i-abcdef123456")).resolves.toBeUndefined();
    code = "AuthFailure";
    await expect(client.findServer("i-abcdef123456")).rejects.toThrow("AuthFailure");
  });

  it("treats an empty successful DescribeInstances response as an absent optional lookup", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        ec2XMLResponse(
          "<DescribeInstancesResponse><requestId>req-empty</requestId><reservationSet /></DescribeInstancesResponse>",
        ),
      ),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.findServer("i-abcdef123456")).resolves.toBeUndefined();
    await expect(client.getServer("i-abcdef123456")).rejects.toThrow(
      "aws instance not found: i-abcdef123456",
    );
  });

  it("preserves a leading-zero AWS account ID", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        ec2XMLResponse(`<GetCallerIdentityResponse><GetCallerIdentityResult>
          <Account>001234567890</Account>
          <Arn>arn:aws:iam::001234567890:user/crabbox</Arn>
          <UserId>AIDAEXAMPLE</UserId>
        </GetCallerIdentityResult></GetCallerIdentityResponse>`),
      ),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.identity()).resolves.toMatchObject({ account: "001234567890" });
  });

  it.each([
    {
      name: "generic Response envelope",
      response: "<Response><requestId>req-generic</requestId><reservationSet /></Response>",
    },
    {
      name: "missing requestId",
      response: "<DescribeInstancesResponse><reservationSet /></DescribeInstancesResponse>",
    },
    {
      name: "empty requestId",
      response:
        "<DescribeInstancesResponse><requestId> </requestId><reservationSet /></DescribeInstancesResponse>",
    },
    {
      name: "sibling fallback root",
      response:
        "<DescribeInstancesResponse><requestId>req-extra</requestId><reservationSet /></DescribeInstancesResponse><Response />",
    },
    { name: "HTML", response: "<html><body>ok</body></html>" },
    { name: "empty body", response: "" },
    { name: "malformed XML", response: "<DescribeInstancesResponse>" },
    {
      name: "mismatched closing tag",
      response:
        "<DescribeInstancesResponse><requestId>req-mismatch</requestId><reservationSet /></Response>",
    },
  ])(
    "rejects a noncanonical successful DescribeInstances response: $name",
    async ({ response }) => {
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => ec2XMLResponse(response)),
      );
      const client = new EC2SpotClient(
        { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
        "us-east-1",
      );

      await expect(client.findServer("i-abcdef123456")).rejects.toThrow(
        "malformed AWS DescribeInstances response",
      );
    },
  );

  it("rejects a malformed optional DescribeInstances ownerId", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        ec2XMLResponse(`<DescribeInstancesResponse><requestId>req-owner</requestId>
          <reservationSet><item><ownerId>not-an-account</ownerId><instancesSet><item>
            <instanceId>i-abcdef123456</instanceId>
            <instanceState><name>running</name></instanceState>
          </item></instancesSet></item></reservationSet>
        </DescribeInstancesResponse>`),
      ),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.findServer("i-abcdef123456")).rejects.toThrow(
      "malformed AWS DescribeInstances response: ownerId is invalid",
    );
  });

  it.each([
    {
      name: "missing reservationSet",
      response:
        "<DescribeInstancesResponse><requestId>req-missing</requestId></DescribeInstancesResponse>",
    },
    {
      name: "reservationSet without items",
      response:
        "<DescribeInstancesResponse><requestId>req-items</requestId><reservationSet><nextToken>next</nextToken></reservationSet></DescribeInstancesResponse>",
    },
    {
      name: "empty reservation item",
      response:
        "<DescribeInstancesResponse><requestId>req-reservation</requestId><reservationSet><item /></reservationSet></DescribeInstancesResponse>",
    },
    {
      name: "reservation without instancesSet",
      response:
        "<DescribeInstancesResponse><requestId>req-instances</requestId><reservationSet><item><ownerId>123456789012</ownerId></item></reservationSet></DescribeInstancesResponse>",
    },
    {
      name: "empty instancesSet",
      response:
        "<DescribeInstancesResponse><requestId>req-empty-instances</requestId><reservationSet><item><instancesSet /></item></reservationSet></DescribeInstancesResponse>",
    },
    {
      name: "instancesSet without items",
      response:
        "<DescribeInstancesResponse><requestId>req-instance-items</requestId><reservationSet><item><instancesSet><nextToken>next</nextToken></instancesSet></item></reservationSet></DescribeInstancesResponse>",
    },
    {
      name: "empty instance item",
      response:
        "<DescribeInstancesResponse><requestId>req-instance</requestId><reservationSet><item><instancesSet><item /></instancesSet></item></reservationSet></DescribeInstancesResponse>",
    },
  ])("rejects malformed successful DescribeInstances XML: $name", async ({ response }) => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => ec2XMLResponse(response)),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.findServer("i-abcdef123456")).rejects.toThrow(
      "malformed AWS DescribeInstances response",
    );
  });

  it("rejects a successful DescribeInstances response for a different instance", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        ec2XMLResponse(`<DescribeInstancesResponse><requestId>req-wrong</requestId>
          <reservationSet><item><instancesSet><item>
          <instanceId>i-different123456</instanceId><instanceState><name>running</name></instanceState>
        </item></instancesSet></item></reservationSet></DescribeInstancesResponse>`),
      ),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.findServer("i-abcdef123456")).rejects.toThrow(
      "returned instance i-different123456 for i-abcdef123456",
    );
  });

  it.each([
    { attached: false, profileXML: "" },
    {
      attached: true,
      profileXML:
        "<iamInstanceProfile><arn>arn:aws:iam::123456789012:instance-profile/worker</arn></iamInstanceProfile>",
    },
  ])(
    "maps authoritative instance-profile presence: $attached",
    async ({ attached, profileXML }) => {
      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          ec2XMLResponse(`<DescribeInstancesResponse><requestId>req-profile</requestId>
          <reservationSet><item><instancesSet><item>
          <instanceId>i-abcdef123456</instanceId>
          <instanceState><name>running</name></instanceState>
          <instanceType>c7a.8xlarge</instanceType>
          ${profileXML}
        </item></instancesSet></item></reservationSet></DescribeInstancesResponse>`),
        ),
      );
      const client = new EC2SpotClient(
        { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
        "us-east-1",
      );

      await expect(client.getServer("i-abcdef123456")).resolves.toMatchObject({
        awsInstanceProfileAttached: attached,
      });
    },
  );

  it.each(["999.999.999.999/32", "2001:db8::1/129", " 203.0.113.7/32 ,203.0.113.7/32,invalid"])(
    "rejects invalid configured AWS SSH CIDRs before changing ingress: %s",
    async (cidrs) => {
      const calls: string[] = [];
      vi.stubGlobal(
        "fetch",
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          calls.push(typeof init?.body === "string" ? init.body : String(input));
          return new Response(
            `<DescribeSecurityGroupsResponse>
  <securityGroupInfo>
    <item>
      <groupId>sg-123</groupId>
      <ipPermissions/>
    </item>
  </securityGroupInfo>
</DescribeSecurityGroupsResponse>`,
          );
        }),
      );
      const client = new EC2SpotClient(
        {
          AWS_ACCESS_KEY_ID: "test",
          AWS_SECRET_ACCESS_KEY: "secret",
          CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
          CRABBOX_AWS_SSH_CIDRS: cidrs,
        } as never,
        "us-east-1",
      );

      await expect(
        client.refreshSSHIngress(
          leaseConfig({
            awsRootGB: 400,
            provider: "aws",
            sshPublicKey: "ssh-ed25519 test",
          }),
        ),
      ).rejects.toThrow("CRABBOX_AWS_SSH_CIDRS entries must be valid");
      expect(calls).toHaveLength(1);
    },
  );

  it("waits through transient EC2 instance visibility after RunInstances", async () => {
    vi.useFakeTimers();
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );
    const findServer = vi
      .spyOn(client, "findServer")
      .mockResolvedValueOnce(undefined)
      .mockResolvedValueOnce({
        id: "i-1",
        name: "blue-lobster",
        provider: "aws",
        cloudID: "i-1",
        host: "203.0.113.10",
        status: "running",
        serverType: "m7i.large",
        labels: {},
        awsRootVolumeID: "vol-0123456789abcdef0",
        awsRootDeviceName: "/dev/sda1",
      });

    const resultPromise = client.waitForServerIP("i-1");
    await vi.advanceTimersByTimeAsync(5_000);
    await expect(resultPromise).resolves.toMatchObject({ host: "203.0.113.10" });
    expect(findServer).toHaveBeenCalledTimes(2);
  });

  it.each([
    { privateAddress: false, missing: "awsRootVolumeID" },
    { privateAddress: false, missing: "awsRootDeviceName" },
    { privateAddress: true, missing: "awsRootVolumeID" },
    { privateAddress: true, missing: "awsRootDeviceName" },
  ] as const)(
    "waits for $missing before handing off an addressed instance (private=$privateAddress)",
    async ({ privateAddress, missing }) => {
      vi.useFakeTimers();
      const client = new EC2SpotClient(
        { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
        "us-east-1",
      );
      const ready: ProviderMachine = {
        id: "i-0123456789abcdef0",
        cloudID: "i-0123456789abcdef0",
        name: "blue-lobster",
        provider: "aws",
        host: privateAddress ? "" : "203.0.113.10",
        privateHost: "10.0.2.15",
        status: "running",
        serverType: "m7i.large",
        labels: {},
        awsRootVolumeID: "vol-0123456789abcdef0",
        awsRootDeviceName: "/dev/sda1",
      };
      const pending = { ...ready };
      delete pending[missing];
      const findServer = vi
        .spyOn(client, "findServer")
        .mockResolvedValueOnce(pending)
        .mockResolvedValueOnce(ready);
      const resolved = vi.fn<(value: ProviderMachine) => void>();
      const result = client.waitForServerIP(ready.cloudID, privateAddress);
      void result.then(resolved);

      await vi.advanceTimersByTimeAsync(0);
      expect(resolved).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(250);
      await expect(result).resolves.toMatchObject({
        host: privateAddress ? ready.privateHost : ready.host,
        awsRootVolumeID: ready.awsRootVolumeID,
        awsRootDeviceName: ready.awsRootDeviceName,
      });
      expect(findServer).toHaveBeenCalledTimes(2);
    },
  );

  it.each([false, true])(
    "acquires after 60 seconds without a root mapping (private=%s)",
    async (privateAddress) => {
      vi.useFakeTimers();
      vi.setSystemTime(0);
      const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
      const client = new EC2SpotClient(
        { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
        "us-east-1",
      );
      const reads: number[] = [];
      vi.spyOn(client, "findServer").mockImplementation(async () => {
        reads.push(Date.now());
        return {
          id: "i-0123456789abcdef0",
          cloudID: "i-0123456789abcdef0",
          name: "blue-lobster",
          provider: "aws",
          host: privateAddress ? "" : "203.0.113.10",
          privateHost: "10.0.2.15",
          status: "running",
          serverType: "m7i.large",
          labels: {},
        };
      });
      const resolved = vi.fn<(value: ProviderMachine) => void>();
      const result = client.waitForServerIP("i-0123456789abcdef0", privateAddress);
      void result.then(resolved);
      await vi.advanceTimersByTimeAsync(59_999);
      expect(resolved).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(1);
      await expect(result).resolves.toMatchObject({
        host: privateAddress ? "10.0.2.15" : "203.0.113.10",
      });
      expect((await result).awsRootVolumeID).toBeUndefined();
      expect(reads).toEqual([
        0, 250, 750, 1750, 3750, 7750, 12750, 17750, 22750, 27750, 32750, 37750, 42750, 47750,
        52750, 57750,
      ]);
      expect(warning).toHaveBeenCalledExactlyOnceWith(
        "aws acquisition instance=i-0123456789abcdef0: original root disk mapping unavailable after bounded wait; continuing without original root identity",
      );
    },
  );

  it("records a root mapping delayed until near the end of the extra window", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(0);
    const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );
    vi.spyOn(client, "findServer").mockImplementation(async () => ({
      id: "i-test",
      cloudID: "i-test",
      name: "test",
      provider: "aws",
      host: "203.0.113.10",
      status: "running",
      serverType: "m7i.large",
      labels: {},
      ...(Date.now() >= 55_000
        ? { awsRootVolumeID: "vol-0123456789abcdef0", awsRootDeviceName: "/dev/sda1" }
        : {}),
    }));
    const result = client.waitForServerIP("i-test");
    await vi.runAllTimersAsync();
    await expect(result).resolves.toMatchObject({
      awsRootVolumeID: "vol-0123456789abcdef0",
      awsRootDeviceName: "/dev/sda1",
    });
    expect(Date.now()).toBe(57_750);
    expect(warning).not.toHaveBeenCalled();
  });

  it("caps the root window at the existing deadline without failing acquisition", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(0);
    vi.spyOn(console, "warn").mockImplementation(() => {});
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );
    const reads: number[] = [];
    vi.spyOn(client, "findServer").mockImplementation(async () => {
      reads.push(Date.now());
      return {
        id: "i-test",
        cloudID: "i-test",
        name: "test",
        provider: "aws",
        host: Date.now() >= 590_000 ? "203.0.113.10" : "",
        status: "running",
        serverType: "m7i.large",
        labels: {},
      };
    });
    const result = client.waitForServerIP("i-test");
    await vi.runAllTimersAsync();
    await expect(result).resolves.toMatchObject({ host: "203.0.113.10" });
    expect(Date.now()).toBe(600_000);
    expect(reads.at(-1)).toBe(597_750);
  });

  it.each(["cancelled", "authority lost", "terminal", "cancelled at handoff"])(
    "preserves %s checks during the root window",
    async (failure) => {
      vi.useFakeTimers();
      vi.setSystemTime(0);
      const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
      const client = new EC2SpotClient(
        { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
        "us-east-1",
      );
      vi.spyOn(client, "findServer").mockImplementation(async () => ({
        id: "i-test",
        cloudID: "i-test",
        name: "test",
        provider: "aws",
        host: "203.0.113.10",
        status: failure === "terminal" && Date.now() >= 250 ? "terminated" : "running",
        serverType: "m7i.large",
        labels: {},
      }));
      const checkReadiness = async () => {
        if (
          failure !== "terminal" &&
          Date.now() >= (failure === "cancelled at handoff" ? 60_000 : 250)
        ) {
          throw new Error(failure);
        }
      };
      const result = client
        .waitForServerIP("i-test", false, checkReadiness)
        .catch((error: Error) => error);
      await vi.runAllTimersAsync();
      expect(await result).toBeInstanceOf(Error);
      expect(((await result) as Error).message).toContain(
        failure === "terminal" ? "terminated" : failure,
      );
      expect(warning).not.toHaveBeenCalled();
    },
  );

  it("keeps empty visibility reads bounded and fails closed", async () => {
    const delays: number[] = [];
    const fetchMock = vi.fn<() => Promise<Response>>(async () =>
      ec2XMLResponse(
        "<DescribeInstancesResponse><requestId>req-visibility</requestId><reservationSet /></DescribeInstancesResponse>",
      ),
    );
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("setTimeout", ((callback: () => void, delay?: number) => {
      delays.push(delay ?? 0);
      queueMicrotask(callback);
      return 0;
    }) as typeof setTimeout);
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-east-1",
    );

    await expect(client.waitForServerVisibility("i-abcdef123456")).rejects.toThrow(
      "aws instance not found: i-abcdef123456",
    );
    expect(fetchMock).toHaveBeenCalledTimes(7);
    expect(delays).toEqual([1_000, 2_000, 4_000, 8_000, 15_000, 30_000]);
  });

  it("turns low AWS vCPU quota into a doctor readiness warning", () => {
    const check = awsCapacityReadinessCheckForQuota(
      {
        target: "linux",
        architecture: "amd64",
        windowsMode: "normal",
        class: "beast",
        serverType: "c7a.48xlarge",
        capacityMarket: "spot",
        capacityFallback: "on-demand-after-120s",
      },
      "spot",
      "eu-west-1",
      32,
      new Map([
        ["c7a.48xlarge", 192],
        ["c7a.8xlarge", 32],
        ["c7a.2xlarge", 8],
        ["m7a.large", 2],
      ]),
    );

    expect(check).toMatchObject({
      status: "warning",
      check: "capacity",
      details: {
        provider: "aws",
        market: "spot",
        quota_code: "L-34B43A08",
        default_needed_vcpus: "192",
        recommended_class: "standard",
        recommended_type: "c7a.8xlarge",
        hint: "lower_class_or_request_quota",
      },
    });
    expect(check.message).toContain("capacity=quota_pressure");
  });

  it("recommends tiny and small classes for low quotas", () => {
    for (const [limit, machineClass, serverType] of [
      [2, "tiny", "m7a.large"],
      [8, "small", "c7a.2xlarge"],
    ] as const) {
      const check = awsCapacityReadinessCheckForQuota(
        {
          target: "linux",
          architecture: "amd64",
          windowsMode: "normal",
          class: "beast",
          serverType: "c7a.48xlarge",
          capacityMarket: "spot",
          capacityFallback: "on-demand-after-120s",
        },
        "spot",
        "eu-west-1",
        limit,
        new Map([
          ["c7a.48xlarge", 192],
          ["c7a.8xlarge", 32],
          ["c7a.2xlarge", 8],
          ["m7a.large", 2],
        ]),
      );

      expect(check).toMatchObject({
        status: "warning",
        details: {
          recommended_class: machineClass,
          recommended_type: serverType,
        },
      });
    }
  });

  it("does not launch a canonical class as a literal type for an unsupported selector", () => {
    expect(
      awsLaunchCandidates({
        serverType: "fast",
        serverTypeExplicit: false,
        class: "fast",
        target: "windows",
        windowsMode: "normal",
        architecture: "arm64",
      }),
    ).toEqual([]);
  });

  it("skips AWS vCPU quota readiness when quota cannot be inspected", () => {
    const check = awsCapacityReadinessCheckForQuota(
      {
        target: "linux",
        architecture: "amd64",
        windowsMode: "normal",
        class: "beast",
        serverType: "c7a.48xlarge",
        capacityMarket: "spot",
        capacityFallback: "on-demand-after-120s",
      },
      "spot",
      "eu-west-1",
      undefined,
      new Map([
        ["c7a.48xlarge", 192],
        ["c7a.8xlarge", 32],
        ["c7a.2xlarge", 8],
        ["m7a.large", 2],
      ]),
    );

    expect(check).toMatchObject({
      status: "skip",
      check: "capacity",
      details: {
        provider: "aws",
        market: "spot",
        quota_code: "L-34B43A08",
        default_needed_vcpus: "192",
        hint: "servicequotas_unavailable_or_forbidden",
      },
    });
    expect(check.message).toContain("capacity=unknown");
  });

  it("selects stale Crabbox SSH ingress rules before adding the current source CIDR", () => {
    expect(
      staleCrabboxSSHIngressRules(
        {
          ipPermissions: {
            item: {
              fromPort: 2222,
              ipProtocol: "tcp",
              ipRanges: {
                item: [
                  { cidrIp: "203.0.113.10/32", description: "Crabbox SSH" },
                  { cidrIp: "198.51.100.20/32", description: "Crabbox SSH" },
                ],
              },
              toPort: 2222,
            },
          },
        },
        ["2222"],
        ["198.51.100.20/32"],
      ),
    ).toEqual([{ cidr: "203.0.113.10/32", family: "ipv4", port: "2222" }]);
  });

  it("refreshes configured AWS security groups with current SSH ingress", async () => {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        calls.push(
          [
            action,
            params.get("GroupId") ?? params.get("GroupId.1") ?? "",
            params.get("IpPermissions.1.FromPort") ?? "",
            params.get("IpPermissions.1.IpRanges.1.CidrIp") ?? "",
          ].join(":"),
        );
        if (action === "DescribeSecurityGroups") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSecurityGroupsResponse>
  <securityGroupInfo>
    <item>
      <groupId>sg-fixed</groupId>
      <ipPermissions>
        <item>
          <ipProtocol>tcp</ipProtocol>
          <fromPort>2222</fromPort>
          <toPort>2222</toPort>
          <ipRanges>
            <item>
              <cidrIp>203.0.113.10/32</cidrIp>
              <description>Crabbox SSH</description>
            </item>
          </ipRanges>
        </item>
      </ipPermissions>
    </item>
  </securityGroupInfo>
</DescribeSecurityGroupsResponse>`);
        }
        if (action === "RevokeSecurityGroupIngress") {
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          return ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-fixed",
      } as never,
      "eu-west-1",
    );

    await client.refreshSSHIngress(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "windows",
        awsSSHCIDRs: ["198.51.100.77/32"],
        sshPublicKey: "ssh-ed25519 test",
      }),
    );

    expect(calls).toContain("DescribeSecurityGroups:sg-fixed::");
    expect(calls).toContain("AuthorizeSecurityGroupIngress:sg-fixed:2222:198.51.100.77/32");
    expect(calls).toContain("AuthorizeSecurityGroupIngress:sg-fixed:22:198.51.100.77/32");
    expect(calls).not.toContain("DescribeVpcs:::");
  });

  it("can refresh AWS security groups additively without pruning unknown lease CIDRs", async () => {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        calls.push(
          [
            action,
            params.get("GroupId") ?? params.get("GroupId.1") ?? "",
            params.get("IpPermissions.1.FromPort") ?? "",
            params.get("IpPermissions.1.IpRanges.1.CidrIp") ?? "",
          ].join(":"),
        );
        if (action === "DescribeSecurityGroups") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSecurityGroupsResponse>
  <securityGroupInfo>
    <item>
      <groupId>sg-fixed</groupId>
      <ipPermissions>
        <item>
          <ipProtocol>tcp</ipProtocol>
          <fromPort>2222</fromPort>
          <toPort>2222</toPort>
          <ipRanges>
            <item>
              <cidrIp>203.0.113.10/32</cidrIp>
              <description>Crabbox SSH</description>
            </item>
          </ipRanges>
        </item>
      </ipPermissions>
    </item>
  </securityGroupInfo>
</DescribeSecurityGroupsResponse>`);
        }
        if (action === "RevokeSecurityGroupIngress") {
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          return ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-fixed",
      } as never,
      "eu-west-1",
    );

    await client.refreshSSHIngress(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "windows",
        awsSSHCIDRs: ["198.51.100.77/32"],
        sshPublicKey: "ssh-ed25519 test",
      }),
      { reconcile: "additive" },
    );

    expect(calls).toContain("AuthorizeSecurityGroupIngress:sg-fixed:2222:198.51.100.77/32");
    expect(calls).not.toContain("RevokeSecurityGroupIngress:sg-fixed:2222:203.0.113.10/32");
  });

  it("compacts legacy managed AWS SSH ingress when security group rules are exhausted", async () => {
    const calls: string[] = [];
    let authorizeAttempts = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        calls.push(
          [
            action,
            params.get("GroupId") ?? params.get("GroupId.1") ?? "",
            params.get("IpPermissions.1.FromPort") ?? "",
            params.get("IpPermissions.1.IpRanges.1.CidrIp") ?? "",
          ].join(":"),
        );
        if (action === "DescribeSecurityGroups") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSecurityGroupsResponse>
  <securityGroupInfo>
    <item>
      <groupId>sg-fixed</groupId>
      <groupName>crabbox-runners</groupName>
      <tagSet><item><key>crabbox</key><value>true</value></item></tagSet>
      <ipPermissions>
        <item>
          <ipProtocol>tcp</ipProtocol>
          <fromPort>22</fromPort>
          <toPort>22</toPort>
          <ipRanges><item><cidrIp>203.0.113.10/32</cidrIp></item></ipRanges>
        </item>
      </ipPermissions>
    </item>
  </securityGroupInfo>
</DescribeSecurityGroupsResponse>`);
        }
        if (action === "RevokeSecurityGroupIngress") {
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          authorizeAttempts += 1;
          if (authorizeAttempts === 1) {
            return ec2XMLResponse(
              `<Response><Errors><Error><Code>RulesPerSecurityGroupLimitExceeded</Code><Message>The maximum number of rules per security group has been reached.</Message></Error></Errors></Response>`,
              400,
            );
          }
          return ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-fixed",
      } as never,
      "eu-west-1",
    );

    await client.refreshSSHIngress(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "linux",
        awsSSHCIDRs: ["198.51.100.77/32"],
        sshFallbackPorts: [],
        sshPort: "22",
        sshPublicKey: "ssh-ed25519 test",
      }),
    );

    expect(calls).toContain("RevokeSecurityGroupIngress:sg-fixed:22:203.0.113.10/32");
    expect(
      calls.filter((call) => call === "AuthorizeSecurityGroupIngress:sg-fixed:22:198.51.100.77/32"),
    ).toHaveLength(2);
  });

  it("does not compact AWS SSH ingress after a rule-limit error in additive mode", async () => {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        calls.push(
          [
            action,
            params.get("GroupId") ?? params.get("GroupId.1") ?? "",
            params.get("IpPermissions.1.FromPort") ?? "",
            params.get("IpPermissions.1.IpRanges.1.CidrIp") ?? "",
          ].join(":"),
        );
        if (action === "DescribeSecurityGroups") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSecurityGroupsResponse>
  <securityGroupInfo>
    <item>
      <groupId>sg-fixed</groupId>
      <groupName>crabbox-runners</groupName>
      <tagSet><item><key>crabbox</key><value>true</value></item></tagSet>
      <ipPermissions>
        <item>
          <ipProtocol>tcp</ipProtocol>
          <fromPort>22</fromPort>
          <toPort>22</toPort>
          <ipRanges><item><cidrIp>203.0.113.10/32</cidrIp></item></ipRanges>
        </item>
      </ipPermissions>
    </item>
  </securityGroupInfo>
</DescribeSecurityGroupsResponse>`);
        }
        if (action === "RevokeSecurityGroupIngress") {
          return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
        }
        if (action === "AuthorizeSecurityGroupIngress") {
          return ec2XMLResponse(
            `<Response><Errors><Error><Code>RulesPerSecurityGroupLimitExceeded</Code><Message>The maximum number of rules per security group has been reached.</Message></Error></Errors></Response>`,
            400,
          );
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-fixed",
      } as never,
      "eu-west-1",
    );

    await expect(
      client.refreshSSHIngress(
        leaseConfig({
          awsRootGB: 400,
          provider: "aws",
          target: "linux",
          awsSSHCIDRs: ["198.51.100.77/32"],
          sshFallbackPorts: [],
          sshPort: "22",
          sshPublicKey: "ssh-ed25519 test",
        }),
        { reconcile: "additive" },
      ),
    ).rejects.toThrow("RulesPerSecurityGroupLimitExceeded");

    expect(calls).not.toContain("RevokeSecurityGroupIngress:sg-fixed:22:203.0.113.10/32");
  });

  it("enables Fast Snapshot Restore for AMI snapshots in selected zones", async () => {
    const calls: Array<Record<string, string>> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const params = Object.fromEntries(new URLSearchParams(await request.clone().text()));
        calls.push(params);
        if (params.Action === "EnableFastSnapshotRestores") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<EnableFastSnapshotRestoresResponse>
  <enableFastSnapshotRestoreSuccessSet>
    <item>
      <snapshotId>snap-root</snapshotId>
      <availabilityZone>us-west-2a</availabilityZone>
      <state>enabling</state>
    </item>
    <item>
      <snapshotId>snap-root</snapshotId>
      <availabilityZone>us-west-2b</availabilityZone>
      <state>enabled</state>
    </item>
  </enableFastSnapshotRestoreSuccessSet>
</EnableFastSnapshotRestoresResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${params.Action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
      } as never,
      "us-west-2",
    );

    const records = await client.enableFastSnapshotRestore(
      ["snap-root", "snap-root"],
      ["us-west-2a", "us-west-2b"],
    );

    expect(calls[0]).toMatchObject({
      Action: "EnableFastSnapshotRestores",
      "SourceSnapshotId.1": "snap-root",
      "AvailabilityZone.1": "us-west-2a",
      "AvailabilityZone.2": "us-west-2b",
    });
    expect(calls[0]).not.toHaveProperty("SourceSnapshotId.2");
    expect(records).toEqual([
      { snapshotID: "snap-root", availabilityZone: "us-west-2a", state: "enabling" },
      { snapshotID: "snap-root", availabilityZone: "us-west-2b", state: "enabled" },
    ]);
  });

  it("does not tag Spot request resources for On-Demand launches", () => {
    const spotParams: Record<string, string> = {};
    addRunInstancesTagSpecifications(spotParams, { crabbox: "true", Name: "crabbox-cbx" }, "spot");
    expect(spotParams["TagSpecification.3.ResourceType"]).toBe("spot-instances-request");

    const onDemandParams: Record<string, string> = {};
    addRunInstancesTagSpecifications(
      onDemandParams,
      { crabbox: "true", Name: "crabbox-cbx" },
      "on-demand",
    );
    expect(onDemandParams["TagSpecification.1.ResourceType"]).toBe("instance");
    expect(onDemandParams["TagSpecification.2.ResourceType"]).toBe("volume");
    expect(onDemandParams).not.toHaveProperty("TagSpecification.3.ResourceType");
    expect(onDemandParams).not.toHaveProperty("TagSpecification.3.Tag.1.Key");
  });

  it("enables nested virtualization only for Windows WSL2 launches", () => {
    const wsl2Params: Record<string, string> = {};
    applyAWSRunInstanceTargetOptions(wsl2Params, { target: "windows", windowsMode: "wsl2" });
    expect(wsl2Params["CpuOptions.NestedVirtualization"]).toBe("enabled");

    const nativeParams: Record<string, string> = {};
    applyAWSRunInstanceTargetOptions(nativeParams, { target: "windows", windowsMode: "normal" });
    expect(nativeParams).not.toHaveProperty("CpuOptions.NestedVirtualization");
  });

  it("classifies account policy launch failures as fallback candidates", () => {
    expect(
      awsProvisioningErrorCategory(
        "aws RunInstances: http 400: InvalidParameterCombination: The instance type c7a.48xlarge is not eligible for Free Tier",
      ),
    ).toBe("policy");
    expect(
      awsProvisioningErrorCategory(
        'aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>',
      ),
    ).toBe("capacity");
    expect(
      isRetryableAWSProvisioningError(
        'aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>',
      ),
    ).toBe(true);
    expect(
      awsProvisioningErrorCategory(
        'c7a.48xlarge: aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>',
      ),
    ).toBe("capacity");
    expect(
      isRetryableAWSProvisioningError(
        'c7a.48xlarge: aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>; c7i.48xlarge: aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>',
      ),
    ).toBe(true);
    expect(
      awsProvisioningErrorCategory(
        `${" ".repeat(10_000)}aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>`,
      ),
    ).toBe("capacity");
    expect(
      awsProvisioningErrorCategory(
        'c7a.48xlarge: aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?>; c7i.48xlarge: aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>InvalidGroup.NotFound</Code><Message>missing</Message></Error></Errors></Response>',
      ),
    ).toBe("");
    expect(
      awsProvisioningErrorCategory(
        'aws AuthorizeSecurityGroupIngress: http 400: <?xml version="1.0" encoding="UTF-8"?>',
      ),
    ).toBe("capacity");
    expect(
      isRetryableAWSProvisioningError(
        'aws AuthorizeSecurityGroupIngress: http 400: <?xml version="1.0" encoding="UTF-8"?>',
      ),
    ).toBe(true);
    expect(
      awsProvisioningErrorCategory(
        'aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>VcpuLimitExceeded</Code><Message>quota</Message></Error></Errors></Response>',
      ),
    ).toBe("quota");
    expect(
      awsProvisioningErrorCategory(
        'aws RunInstances: http 400: <?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>InvalidGroup.NotFound</Code><Message>missing</Message></Error></Errors></Response>',
      ),
    ).toBe("");
    expect(awsProvisioningErrorCategory("InsufficientInstanceCapacity: nope")).toBe("capacity");
    expect(awsProvisioningErrorCategory("UnfulfillableCapacity: nope")).toBe("capacity");
    expect(awsProvisioningErrorCategory("VcpuLimitExceeded: nope")).toBe("quota");
    expect(awsProvisioningErrorCategory("InvalidBlockDeviceMapping: nope")).toBe("");
    expect(isRetryableAWSProvisioningError("InvalidBlockDeviceMapping: nope")).toBe(false);
    expect(isAWSMarketFallbackError("UnfulfillableCapacity: nope")).toBe(true);
    expect(isAWSMarketFallbackError("InvalidParameterValue: nope")).toBe(false);
    expect(isAWSMarketFallbackError("UnsupportedOperation: Spot is not supported")).toBe(true);
    expect(isAWSMarketFallbackError("UnsupportedOperation: architecture is not supported")).toBe(
      false,
    );
  });

  it("does not retry fatal spot launch requests as on-demand", async () => {
    const { client, config, markets } = awsMarketFallbackHarness("InvalidBlockDeviceMapping");

    await expect(
      client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      ),
    ).rejects.toThrow("InvalidBlockDeviceMapping");
    expect(markets).toEqual(["spot"]);
  });

  it("does not retry opaque spot launch failures as on-demand", async () => {
    const { client, config, markets } = awsMarketFallbackHarness("__opaque__");

    await expect(
      client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      ),
    ).rejects.toThrow("http 400");
    expect(markets).toEqual(["spot"]);
  });

  it("does not retry market-independent parameter errors as on-demand", async () => {
    const { client, config, markets } = awsMarketFallbackHarness("InvalidParameterValue");

    await expect(
      client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      ),
    ).rejects.toThrow("InvalidParameterValue");
    expect(markets).toEqual(["spot"]);
  });

  it("falls back only the market-recoverable candidate from a mixed spot chain", async () => {
    const { client, config, attempted } = awsMarketFallbackHarness(
      ["InvalidParameterValue", "UnfulfillableCapacity"],
      "spot",
      ["t3.small", "t3.medium"],
    );

    const result = await client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(attempted).toEqual(["spot:t3.small", "spot:t3.medium", "on-demand:t3.medium"]);
    expect(result.serverType).toBe("t3.medium");
    expect(result.market).toBe("on-demand");
  });

  it("falls back from unfulfillable spot capacity to on-demand", async () => {
    const log = vi.spyOn(console, "info").mockImplementation(() => {});
    const { client, config, markets } = awsMarketFallbackHarness("UnfulfillableCapacity");

    const result = await client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(JSON.parse(String(log.mock.calls[0]![0])).steps).toEqual(
      expect.arrayContaining([expect.objectContaining({ name: "image", count: 3, errors: 0 })]),
    );
    expect(markets).toEqual(["spot", "on-demand"]);
    expect(result.market).toBe("on-demand");
    expect(result.attempts?.[0]).toMatchObject({ market: "spot", category: "capacity" });
  });

  it("does not enter a second market pass for an on-demand request", async () => {
    const { client, config, markets } = awsMarketFallbackHarness(
      "UnfulfillableCapacity",
      "on-demand",
    );

    await expect(
      client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      ),
    ).rejects.toThrow("UnfulfillableCapacity");
    expect(markets).toEqual(["on-demand"]);
  });

  it("falls back from spot capacity failure to on-demand", async () => {
    const { client, config, markets } = awsMarketFallbackHarness("InsufficientInstanceCapacity");

    const result = await client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(markets).toEqual(["spot", "on-demand"]);
    expect(result.market).toBe("on-demand");
    expect(result.attempts?.[0]).toMatchObject({ market: "spot", category: "capacity" });
  });

  it("classifies stale AWS instance ID errors", () => {
    expect(
      isAWSInstanceNotFoundError("InvalidInstanceID.NotFound: The instance ID does not exist"),
    ).toBe(true);
    expect(
      isAWSInstanceNotFoundError(
        "<Error><Code>InvalidInstanceID.NotFound</Code><Message>missing</Message></Error>",
      ),
    ).toBe(true);
    expect(isAWSInstanceNotFoundError("UnauthorizedOperation: nope")).toBe(false);
  });

  it("classifies stale EC2 Mac host ID errors", () => {
    expect(
      isAWSInvalidHostIDError(
        "<Code>InvalidHostID.NotFound</Code><Message>The specified Dedicated host IDs do not exist.</Message>",
      ),
    ).toBe(true);
    expect(isAWSInvalidHostIDError("InvalidInstanceID.NotFound")).toBe(false);
  });

  it("selects an available EC2 Mac Dedicated Host from DescribeHosts", () => {
    expect(
      awsMacHostIDFromDescribeHosts({
        hostSet: {
          item: [
            { hostId: "h-stale", hostState: "available" },
            { hostId: "h-usable", hostState: "available" },
          ],
        },
      }),
    ).toBe("h-stale");
    expect(
      awsMacHostIDFromDescribeHosts(
        {
          hostSet: {
            item: [
              { hostId: "h-stale", hostState: "available" },
              { hostId: "h-usable", hostState: "available" },
            ],
          },
        },
        "h-stale",
      ),
    ).toBe("h-usable");
    expect(
      awsMacHostIDFromDescribeHosts({
        hostSet: {
          item: [
            { hostId: "h-stale", state: "released" },
            { hostId: "h-live", state: "available" },
          ],
        },
      }),
    ).toBe("h-live");
    expect(
      awsMacHostIDFromDescribeHosts(
        {
          hostSet: {
            item: [
              {
                hostId: "h-occupied",
                hostState: "available",
                availableCapacity: {
                  availableInstanceCapacity: {
                    item: { instanceType: "mac2.metal", availableCapacity: 0 },
                  },
                  availableVCpus: 0,
                },
              },
              {
                hostId: "h-capacity",
                hostState: "available",
                availableCapacity: {
                  availableInstanceCapacity: {
                    item: { instanceType: "mac2.metal", availableCapacity: 1 },
                  },
                  availableVCpus: 12,
                },
              },
            ],
          },
        },
        "",
        "mac2.metal",
      ),
    ).toBe("h-capacity");
  });

  it("parses EC2 host id sets from AllocateHosts responses", () => {
    expect(awsHostIDsFromSet({ item: "h-000000000001" })).toEqual(["h-000000000001"]);
    expect(
      awsHostIDsFromSet({
        item: [{ hostId: "h-000000000001" }, { hostId: "h-000000000002" }],
      }),
    ).toEqual(["h-000000000001", "h-000000000002"]);
  });

  it("parses EC2 ReleaseHosts successful and unsuccessful sets", () => {
    expect(
      awsReleaseHostsResult({
        successful: { item: "h-000000000001" },
        unsuccessful: "",
      }),
    ).toEqual({
      successful: ["h-000000000001"],
      unsuccessful: [],
    });
    expect(
      awsReleaseHostsResult({
        successful: "",
        unsuccessful: {
          item: {
            resourceId: "h-000000000001",
            error: {
              code: "Client.InvalidHost.Occupied",
              message: "Dedicated host cannot be released as it is occupied",
            },
          },
        },
      }),
    ).toEqual({
      successful: [],
      unsuccessful: [
        {
          resourceID: "h-000000000001",
          code: "Client.InvalidHost.Occupied",
          message: "Dedicated host cannot be released as it is occupied",
        },
      ],
    });
  });

  it("parses EC2 Mac instance type offerings by availability zone", () => {
    expect(
      awsMacHostOfferingsFromDescribeInstanceTypeOfferings(
        {
          instanceTypeOfferingSet: {
            item: [
              {
                instanceType: "mac2.metal",
                location: "eu-west-1b",
                locationType: "availability-zone",
              },
              {
                instanceType: "mac2.metal",
                location: "eu-west-1a",
                locationType: "availability-zone",
              },
              {
                instanceType: "m7i.large",
                location: "eu-west-1a",
                locationType: "availability-zone",
              },
              {
                instanceType: "mac2.metal",
                location: "us-east-1a",
                locationType: "availability-zone",
              },
            ],
          },
        },
        "eu-west-1",
      ),
    ).toEqual([
      { region: "eu-west-1", availabilityZone: "eu-west-1a", instanceType: "mac2.metal" },
      { region: "eu-west-1", availabilityZone: "eu-west-1b", instanceType: "mac2.metal" },
    ]);
  });

  it.each([
    { minimum: undefined, failures: 5, expected: "t3.small", attempts: 6 },
    {
      minimum: { minVCPUs: 4, minMemoryMiB: 15360 },
      failures: 4,
      expected: "c7a.4xlarge",
      attempts: 5,
    },
    {
      minimum: { minVCPUs: 4, minMemoryMiB: 15360 },
      failures: 5,
      expected: undefined,
      attempts: 5,
    },
  ])(
    "enforces opt-in minimums through standard class fallback ($expected)",
    async ({ minimum, failures, expected, attempts }) => {
      const types = [
        "c7a.8xlarge",
        "c7i.8xlarge",
        "m7a.8xlarge",
        "m7i.8xlarge",
        "c7a.4xlarge",
        "t3.small",
      ];
      const { client, attempted } = awsMarketFallbackHarness(
        Array(failures).fill("VcpuLimitExceeded"),
        "on-demand",
        types,
        Object.fromEntries(
          types.map((type, index) => [type, index < 4 ? 32 : index === 4 ? 16 : 2]),
        ),
        Object.fromEntries(
          types.map((type, index) => [type, index < 4 ? 65536 : index === 4 ? 32768 : 2048]),
        ),
      );
      const config = leaseConfig({
        provider: "aws",
        target: "linux",
        class: "standard",
        awsRootGB: 400,
        sshPublicKey: "ssh-ed25519 test",
        providerKey: "test-key",
        capacity: { market: "on-demand", ...minimum },
      });
      const creating = client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "capacity-test",
        "alice@example.com",
      );
      const outcome = await creating.then(
        (result) => `${result.serverType}:${result.server.serverType}`,
        (error: unknown) => String(error),
      );
      expect(outcome).toMatch(
        expected ? new RegExp(`^${expected}:${expected}$`) : /VcpuLimitExceeded/,
      );
      expect(attempted).toEqual(types.slice(0, attempts).map((type) => `on-demand:${type}`));
    },
  );

  it("keeps invalid types out of constrained beast metadata batches", async () => {
    const { client, attempted } = awsMarketFallbackHarness(
      "InsufficientInstanceCapacity",
      "on-demand",
      [],
      { "c7a.48xlarge": 192, "c7i.48xlarge": 192, "t3.small": 2 },
      { "c7a.48xlarge": 393216, "c7i.48xlarge": 393216, "t3.small": 2048 },
    );
    const providerFetch = globalThis.fetch;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      const params = new URLSearchParams(await request.clone().text());
      // AWS's type contract has c7i.48xlarge, not c7i.32xlarge (checked 2026-12-08):
      // https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeInstanceTypes.html
      // Model a rejected batch; this is not a receipt of a live AWS error code.
      if (
        params.get("Action") === "DescribeInstanceTypes" &&
        [...params].some(
          ([key, value]) => key.startsWith("InstanceType.") && value === "c7i.32xlarge",
        )
      ) {
        return ec2XMLResponse(
          "<Response><Errors><Error><Code>InvalidParameterValue</Code><Message>unsupported instance type</Message></Error></Errors></Response>",
          400,
        );
      }
      return providerFetch(input, init);
    });
    const config = leaseConfig({
      provider: "aws",
      target: "linux",
      class: "beast",
      awsRootGB: 400,
      sshPublicKey: "ssh-ed25519 test",
      providerKey: "test-key",
      capacity: { market: "on-demand", minVCPUs: 8, minMemoryMiB: 32768 },
    });
    await expect(
      client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "capacity-test",
        "alice@example.com",
      ),
    ).resolves.toMatchObject({ serverType: "c7i.48xlarge", market: "on-demand" });
    expect(attempted).toEqual(["on-demand:c7a.48xlarge", "on-demand:c7i.48xlarge"]);
  });

  it.each([
    { name: "missing", cpu: {}, memory: {}, minimum: { minVCPUs: 4 }, succeeds: false },
    { name: "denied", cpu: "denied", memory: {}, minimum: { minVCPUs: 4 }, succeeds: false },
    {
      name: "unknown memory",
      cpu: { "c7a.4xlarge": 16 },
      memory: {},
      minimum: { minMemoryMiB: 15360 },
      succeeds: false,
    },
    {
      name: "invalid memory",
      cpu: { "c7a.4xlarge": 16 },
      memory: { "c7a.4xlarge": "32768.5" },
      minimum: { minMemoryMiB: 15360 },
      succeeds: false,
    },
    {
      name: "CPU only",
      cpu: { "c7a.4xlarge": 16 },
      memory: {},
      minimum: { minVCPUs: 4 },
      succeeds: true,
    },
    {
      name: "memory only",
      cpu: { "c7a.4xlarge": "unknown" },
      memory: { "c7a.4xlarge": 32768 },
      minimum: { minMemoryMiB: 15360 },
      succeeds: true,
    },
  ])(
    "verifies requested dimensions before provisioning: $name",
    async ({ cpu, memory, minimum, succeeds }) => {
      const { client, config, attempted } = awsMarketFallbackHarness(
        "",
        "on-demand",
        ["c7a.4xlarge"],
        cpu as Record<string, number | string> | "denied",
        memory,
      );
      config.capacityRequirements = minimum;
      const creating = client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "capacity-test",
        "alice@example.com",
      );
      const outcome = await creating.then(
        (result) => result.serverType,
        (error: unknown) => String(error),
      );
      expect(outcome).toMatch(succeeds ? /^c7a\.4xlarge$/ : /AWS capacity unavailable/);
      const requests = vi
        .mocked(fetch)
        .mock.calls.map(([input, init]) =>
          input instanceof Request ? input : new Request(input, init),
        );
      const actions = await Promise.all(
        requests.map(async (request) =>
          new URLSearchParams(await request.clone().text()).get("Action"),
        ),
      );
      // A failed capacity check must precede every resource mutation.
      expect(!succeeds && actions.some((action) => action !== "DescribeInstanceTypes")).toBe(false);
      expect(attempted).toHaveLength(succeeds ? 1 : 0);
    },
  );

  it("keeps constrained market fallback within eligible candidates", async () => {
    const { client, config, attempted } = awsMarketFallbackHarness(
      "InsufficientInstanceCapacity",
      "spot",
      ["c7a.4xlarge", "t3.small"],
      { "c7a.4xlarge": 16, "t3.small": 2 },
    );
    config.capacityRequirements = { minVCPUs: 4 };
    await expect(
      client.createServerWithFallback(
        config,
        "cbx_abcdef123456",
        "capacity-test",
        "alice@example.com",
      ),
    ).resolves.toMatchObject({ serverType: "c7a.4xlarge", market: "on-demand" });
    expect(attempted).toEqual(["spot:c7a.4xlarge", "on-demand:c7a.4xlarge"]);
  });

  it("adds a small policy fallback for class requests but not exact types", () => {
    expect(
      awsLaunchCandidates({
        class: "beast",
        target: "linux",
        windowsMode: "normal",
        serverType: "c7a.48xlarge",
        serverTypeExplicit: false,
      }),
    ).toContain("t3.small");
    expect(
      awsLaunchCandidates({
        class: "beast",
        target: "linux",
        windowsMode: "normal",
        serverType: "t3.small",
        serverTypeExplicit: true,
      }),
    ).toEqual(["t3.small"]);
    expect(
      awsLaunchCandidates({
        class: "standard",
        target: "windows",
        architecture: "amd64",
        windowsMode: "wsl2",
        serverType: "m8i.large",
        serverTypeExplicit: false,
      }),
    ).not.toContain("t3.large");
    expect(
      awsLaunchCandidates({
        class: "beast",
        target: "linux",
        architecture: "arm64",
        windowsMode: "normal",
        serverType: "c7g.16xlarge",
        serverTypeExplicit: false,
      }),
    ).toContain("t4g.small");
  });

  it("builds ordered AWS region and availability-zone candidates", () => {
    expect(
      awsRegionCandidates(
        { awsRegion: "eu-west-1", capacityRegions: ["us-east-1", "eu-west-1"] },
        { CRABBOX_AWS_REGION: "eu-central-1", CRABBOX_CAPACITY_REGIONS: "us-west-2, us-east-1" },
        "eu-west-2",
      ),
    ).toEqual(["eu-west-1", "eu-west-2", "eu-central-1", "us-west-2", "us-east-1"]);
    for (const awsRegion of ["", "eu-west-1"]) {
      expect(
        awsRegionCandidates(
          { awsRegion, capacityRegions: ["us-east-1", "eu-west-1"] },
          { CRABBOX_AWS_REGION: "eu-west-1", CRABBOX_CAPACITY_REGIONS: "us-west-2" },
          "eu-west-1",
        ),
      ).toEqual(["eu-west-1", "us-west-2", "us-east-1"]);
    }
    expect(
      awsRegionCandidates(
        { awsPrivate: true, awsRegion: "us-west-1", capacityRegions: ["us-east-1"] },
        { CRABBOX_AWS_REGION: "eu-west-1", CRABBOX_CAPACITY_REGIONS: "us-west-2" },
        "eu-central-1",
      ),
    ).toEqual(["us-west-1"]);
    expect(
      awsAvailabilityZoneForRegion(
        { capacityAvailabilityZones: ["us-east-1a", "eu-west-1b"] },
        { CRABBOX_CAPACITY_AVAILABILITY_ZONES: "eu-west-2a,eu-west-1c" },
        "eu-west-1",
      ),
    ).toBe("eu-west-1b");
    expect(
      awsRegionCandidates(
        {
          target: "macos",
          hostID: "h-123",
          awsRegion: "us-east-1",
          capacityRegions: ["eu-west-1"],
        },
        { CRABBOX_AWS_REGION: "eu-west-1", CRABBOX_CAPACITY_REGIONS: "us-west-2" },
        "us-east-1",
      ),
    ).toEqual(["us-east-1"]);
    expect(
      awsRegionCandidates(
        {
          target: "macos",
          awsAMI: "ami-123",
          awsRegion: "us-east-1",
          capacityRegions: ["eu-west-1"],
        },
        { CRABBOX_AWS_REGION: "eu-west-1", CRABBOX_CAPACITY_REGIONS: "us-west-2" },
        "us-east-1",
      ),
    ).toEqual(["us-east-1"]);
    expect(
      awsRegionCandidates(
        { awsRegion: "evil.example/", capacityRegions: ["us-east-1", "bad/"] },
        { CRABBOX_AWS_REGION: "also.bad/", CRABBOX_CAPACITY_REGIONS: "eu-west-1,evil/" },
        "eu-central-1",
      ),
    ).toEqual(["eu-central-1", "eu-west-1", "us-east-1"]);
  });

  it("keeps a region-bound AWS launch in the explicit region", () => {
    const env = {
      CRABBOX_AWS_REGION: "eu-central-1",
      CRABBOX_CAPACITY_REGIONS: "us-west-2,us-east-1",
    };
    const config = {
      awsRegionOnly: true as const,
      awsRegion: "eu-west-1",
      capacityRegions: ["us-east-2", "eu-west-2"],
    };
    expect(awsRegionCandidates(config, env, "eu-west-3")).toEqual(["eu-west-1"]);
    expect(() => awsRegionCandidates({ ...config, awsRegion: "" }, env)).toThrow(
      "awsRegion must be an AWS region name",
    );
  });

  it("rejects invalid regions before constructing signed endpoints", () => {
    expect(
      () =>
        new EC2SpotClient(
          {
            AWS_ACCESS_KEY_ID: "test",
            AWS_SECRET_ACCESS_KEY: "secret",
          } as never,
          "evil.example/",
        ),
    ).toThrow("region must be an AWS region name");
  });

  it("treats macOS host and image misses as retryable regional AWS failures", () => {
    const hostMiss =
      "no available EC2 Mac Dedicated Host found in eu-west-1 for mac2.metal; allocate a host or set CRABBOX_HOST_ID";
    const imageMiss =
      "no AWS AMI found in eu-west-2 for name=amzn-ec2-macos-14.*-arm64 architecture=arm64_mac";

    expect(awsProvisioningErrorCategory(hostMiss)).toBe("capacity");
    expect(isRetryableAWSProvisioningError(hostMiss)).toBe(true);
    expect(awsProvisioningErrorCategory(imageMiss)).toBe("region");
    expect(isRetryableAWSProvisioningError(imageMiss)).toBe(true);
  });

  it.each<[string, Partial<LeaseConfig>, string, string, string, boolean]>([
    ["stock", {}, "", "ami-linux", "stock", true],
    ["forced stock", { awsUseStockImage: true }, "ami-env", "ami-linux", "stock", true],
    ["environment AMI", {}, "ami-env", "ami-env", "explicit", false],
    ["request AMI", { awsAMI: "ami-request" }, "", "ami-request", "explicit", false],
    [
      "request before environment AMI",
      { awsAMI: "ami-request" },
      "ami-env",
      "ami-request",
      "explicit",
      false,
    ],
    ["explicit stock AMI", { awsAMI: "ami-linux" }, "", "ami-linux", "explicit", false],
    [
      "promoted AMI",
      {
        awsAMI: "ami-promoted",
        selectedImage: {
          id: "ami-promoted",
          source: "promoted",
          provider: "aws",
          kind: "aws-ami",
          region: "us-east-1",
        },
      },
      "",
      "ami-promoted",
      "promoted",
      false,
    ],
    [
      "ARM stock",
      { architecture: "arm64", serverType: "c7g.8xlarge" },
      "",
      "ami-linux",
      "stock",
      false,
    ],
    ["Ubuntu 24.04 stock", { os: "ubuntu:24.04" }, "", "ami-linux", "stock", false],
  ])(
    "sends image-owned Linux cloud-init for %s",
    async (_name, overrides, envAMI, imageID, source, aptOverride) => {
      let userData = "";
      let runImage = "";
      let runLabels: Record<string, string> = {};
      vi.stubGlobal(
        "fetch",
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = input instanceof Request ? input : new Request(input, init);
          if (new URL(request.url).hostname.startsWith("servicequotas.")) {
            return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
              headers: { "content-type": "application/json" },
            });
          }
          const params = new URLSearchParams(await request.clone().text());
          const action = params.get("Action") ?? "";
          const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
          if (prerequisiteResponse) {
            return prerequisiteResponse;
          }
          if (action === "DescribeKeyPairs") {
            return ec2XMLResponse(
              `<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-rsa ${"a".repeat(724)}</publicKey></item></keySet></DescribeKeyPairsResponse>`,
            );
          }
          if (action === "DescribeInstanceTypes") {
            return ec2InstanceTypesResponse(params, {
              "c7a.8xlarge": 32,
              "c7i.8xlarge": 32,
              "m7a.8xlarge": 32,
              "m7i.8xlarge": 32,
              "c7g.8xlarge": 32,
              "m7g.8xlarge": 32,
              "r7g.8xlarge": 32,
              "c7a.4xlarge": 16,
              "c7g.4xlarge": 16,
              "t3.small": 2,
              "t4g.small": 2,
            });
          }
          if (action === "DescribeImages") {
            return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-linux</imageId>
      <name>ubuntu</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
          }
          if (action === "RunInstances") {
            userData = params.get("UserData") ?? "";
            runImage = params.get("ImageId") ?? "";
            runLabels = Object.fromEntries(
              [...params.entries()]
                .filter(([key]) => /^TagSpecification\.1\.Tag\.\d+\.Key$/.test(key))
                .map(([key, value]) => [value, params.get(key.replace(/\.Key$/, ".Value")) ?? ""]),
            );
            return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-linux</instanceId>
      <instanceType>c7a.8xlarge</instanceType>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
          }
          return ec2XMLResponse(
            `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
            500,
          );
        }),
      );

      const client = new EC2SpotClient(
        {
          AWS_ACCESS_KEY_ID: "test",
          AWS_SECRET_ACCESS_KEY: "secret",
          CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
          CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
          CRABBOX_AWS_AMI: envAMI,
        } as never,
        "us-east-1",
      );
      await client.createServerWithFallback(
        {
          ...leaseConfig({
            awsRootGB: 400,
            provider: "aws",
            target: "linux",
            class: "standard",
            desktop: true,
            browser: true,
            sshPublicKey: `ssh-rsa ${"a".repeat(724)}`,
          }),
          ...overrides,
        },
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      );

      expect(runImage).toBe(imageID);
      expect(runLabels["image_id"]).toBe(imageID);
      expect(runLabels["image_source"]).toBe(source);
      expect(atob(userData).length).toBeLessThan(16 * 1024);
      const decoded = await gunzipBase64(userData);
      expect(decoded).toContain("crabbox-configure-desktop-theme");
      expect(decoded).toContain("/etc/profile.d/crabbox-workload-tmp.sh");
      const sandbox = decoded.indexOf("--unshare-user --unshare-net --ro-bind / / -- /bin/true");
      const install = decoded.indexOf("crabbox_install_packages bubblewrap");
      expect(install >= 0 || sandbox >= 0).toBe(aptOverride);
      expect(
        install >= 0 &&
          sandbox > install &&
          decoded.indexOf("touch /var/lib/crabbox/bootstrapped") > sandbox,
      ).toBe(aptOverride);
      expect(decoded.includes("\napt:\n")).toBe(aptOverride);
      expect(
        decoded.includes(
          "primary:\n    - arches: [amd64]\n      uri: https://archive.ubuntu.com/ubuntu/",
        ),
      ).toBe(aptOverride);
      expect(
        decoded.includes(
          "security:\n    - arches: [amd64]\n      uri: http://security.ubuntu.com/ubuntu/",
        ),
      ).toBe(aptOverride);
      expect(decoded).not.toContain("preserve_sources_list:");
    },
  );

  it("uses the capability-selected AMI for a Linux region", async () => {
    let discoveryQueries = 0;
    const rootDevices: (string | null)[] = [];
    let runImage = "";
    let userData = "";
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) return prerequisiteResponse;
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeInstanceTypes") {
          return ec2InstanceTypesResponse(params, { "t3.small": 2 });
        }
        if (action === "DescribeImages") {
          discoveryQueries += 1;
          return ec2XMLResponse("<DescribeImagesResponse><imagesSet /></DescribeImagesResponse>");
        }
        if (action === "RunInstances") {
          rootDevices.push(params.get("BlockDeviceMapping.1.DeviceName"));
          runImage = params.get("ImageId") ?? "";
          userData = params.get("UserData") ?? "";
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse><instancesSet><item>
  <instanceId>i-linux</instanceId><instanceType>t3.small</instanceType>
  <ipAddress>203.0.113.44</ipAddress><instanceState><name>pending</name></instanceState>
</item></instancesSet></RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );
    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    const config = leaseConfig({
      awsRootGB: 400,
      provider: "aws",
      target: "linux",
      serverType: "t3.small",
      serverTypeExplicit: true,
      sshPublicKey: "ssh-ed25519 test",
      imageRequirements: { runtimes: { node: "24" } },
    });
    config.awsPromotedAMIs[awsPromotedAMIConfigKey("eu-west-1", "t3.small")] = "ami-capable";

    await client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(rootDevices).toEqual(["/dev/xvda"]);
    expect(runImage).toBe("ami-capable");
    expect(discoveryQueries).toBe(0);
    expect(await gunzipBase64(userData)).not.toContain("\napt:\n");
  });

  it.each([false, true])("times macOS fallback AMI discovery (failure: %s)", async (failImage) => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-05-02T00:00:00Z"));
    const log = vi.spyOn(console, "info").mockImplementation(() => {});
    const discoveryQueries: string[] = [];
    const hostTypes: string[] = [];
    const runImages: string[] = [];
    const runTypes: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const body = await request.clone().text();
        const params = new URLSearchParams(body);
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeImages") {
          vi.setSystemTime(Date.now() + 37);
          if (failImage) {
            return ec2XMLResponse(
              "<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>private-image-canary</Message></Error></Errors></Response>",
              403,
            );
          }
          const architecture = params.get("Filter.1.Value.1") ?? "";
          const name = params.get("Filter.2.Value.1") ?? "";
          discoveryQueries.push(`${name}:${architecture}`);
          const imageID =
            architecture === "x86_64_mac"
              ? "ami-x86-mac"
              : name === "amzn-ec2-macos-15.*-arm64"
                ? "ami-m4-mac"
                : "ami-arm-mac";
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>${imageID}</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DescribeHosts") {
          const serverType = params.get("Filter.1.Value.1") ?? "";
          hostTypes.push(serverType);
          if (serverType === "mac1.metal") {
            return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-mac1</hostId>
      <hostState>available</hostState>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
          }
          return ec2XMLResponse("<DescribeHostsResponse><hostSet /></DescribeHostsResponse>");
        }
        if (action === "RunInstances") {
          runImages.push(params.get("ImageId") ?? "");
          runTypes.push(params.get("InstanceType") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-mac1</instanceId>
      <instanceType>mac1.metal</instanceType>
      <placement><hostId>h-mac1</hostId></placement>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
      <tagSet><item><key>Name</key><value>crabbox-violet-prawn</value></item></tagSet>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    const creating = client.createServerWithFallback(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "macos",
        capacity: { market: "on-demand" },
        sshPublicKey: "ssh-ed25519 test",
      }),
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    const outcome = await creating.then(
      (result) => ({ result, error: "" }),
      (error: unknown) => ({ result: undefined, error: String(error) }),
    );
    expect(outcome.error).toMatch(failImage ? /UnauthorizedOperation/ : /^$/);
    const encoded = String(log.mock.calls[0]![0]);
    expect(JSON.parse(encoded)).toMatchObject({
      outcome: failImage ? "failure" : "success",
      steps: expect.arrayContaining([
        expect.objectContaining({
          name: "image",
          count: failImage ? 2 : 1 + awsMacOSInstanceTypeCandidates.length,
          totalMs: failImage ? 37 : 111,
          errors: failImage ? 1 : 0,
          transport: expect.objectContaining({
            requests: failImage ? 1 : 3,
            requestMs: failImage ? 37 : 111,
            signInvocations: failImage ? 1 : 3,
            signCompletions: failImage ? 1 : 3,
            signFailures: 0,
            requestFailures: 0,
          }),
        }),
      ]),
    });
    expect(encoded).not.toContain("private-image-canary");
    expect(discoveryQueries).toEqual(
      failImage
        ? []
        : [
            "amzn-ec2-macos-14.*-arm64:arm64_mac",
            "amzn-ec2-macos-15.*-arm64:arm64_mac",
            "amzn-ec2-macos-14.*:x86_64_mac",
          ],
    );
    expect(hostTypes).toEqual(failImage ? [] : awsMacOSInstanceTypeCandidates);
    expect(runTypes).toEqual(failImage ? [] : ["mac1.metal"]);
    expect(runImages).toEqual(failImage ? [] : ["ami-x86-mac"]);
    expect(outcome.result?.serverType).toBe(failImage ? undefined : "mac1.metal");
    expect(outcome.result?.server.hostID).toBe(failImage ? undefined : "h-mac1");
  });

  it("retries macOS launch on another discovered host after host capacity is exhausted", async () => {
    const runHosts: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeImages") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-arm-mac</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DescribeHosts") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-occupied</hostId>
      <hostState>available</hostState>
      <availabilityZone>eu-west-1a</availabilityZone>
      <hostProperties><instanceType>mac2.metal</instanceType></hostProperties>
    </item>
    <item>
      <hostId>h-spare</hostId>
      <hostState>available</hostState>
      <availabilityZone>eu-west-1a</availabilityZone>
      <hostProperties><instanceType>mac2.metal</instanceType></hostProperties>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
        }
        if (action === "RunInstances") {
          const hostID = params.get("Placement.HostId") ?? "";
          runHosts.push(hostID);
          if (hostID === "h-occupied") {
            return ec2XMLResponse(
              `<Response><Errors><Error><Code>InsufficientCapacityOnHost</Code><Message>Dedicated host h-occupied has insufficient capacity.</Message></Error></Errors></Response>`,
              400,
            );
          }
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-mac2</instanceId>
      <instanceType>mac2.metal</instanceType>
      <placement><hostId>${hostID}</hostId></placement>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
      <tagSet><item><key>Name</key><value>crabbox-violet-prawn</value></item></tagSet>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    const result = await client.createServerWithFallback(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "macos",
        capacity: { market: "on-demand" },
        serverType: "mac2.metal",
        sshPublicKey: "ssh-ed25519 test",
      }),
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(runHosts).toEqual(["h-occupied", "h-spare"]);
    expect(result.server.hostID).toBe("h-spare");
  });

  it("fails an occupied explicit macOS host pin without retrying or failing over", async () => {
    const runHosts: string[] = [];
    const describedHostIDs: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeImages") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-arm-mac</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DescribeHosts") {
          describedHostIDs.push(params.get("HostId.1") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-occupied</hostId>
      <hostState>available</hostState>
      <hostProperties><instanceType>mac2.metal</instanceType></hostProperties>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
        }
        if (action === "RunInstances") {
          runHosts.push(params.get("Placement.HostId") ?? "");
          return ec2XMLResponse(
            `<Response><Errors><Error><Code>InsufficientCapacityOnHost</Code><Message>Dedicated host h-occupied has insufficient capacity.</Message></Error></Errors></Response>`,
            400,
          );
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    await expect(
      client.createServerWithFallback(
        leaseConfig({
          awsRootGB: 400,
          provider: "aws",
          target: "macos",
          capacity: { market: "on-demand" },
          hostID: "h-occupied",
          serverType: "mac2.metal",
          sshPublicKey: "ssh-ed25519 test",
        }),
        "cbx_abcdef123456",
        "violet-prawn",
        "alice@example.com",
      ),
    ).rejects.toThrow("InsufficientCapacityOnHost");
    expect(describedHostIDs).toEqual(["h-occupied"]);
    expect(runHosts).toEqual(["h-occupied"]);
  });

  it("uses the pinned macOS host family when the server type was defaulted", async () => {
    const runTypes: string[] = [];
    const describedHostIDs: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) return prerequisiteResponse;
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeHosts") {
          describedHostIDs.push(params.get("HostId.1") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-m4</hostId>
      <hostState>available</hostState>
      <hostProperties><instanceType>mac-m4.metal</instanceType></hostProperties>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
        }
        if (action === "DescribeImages") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-m4</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "RunInstances") {
          runTypes.push(params.get("InstanceType") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-m4</instanceId>
      <instanceType>mac-m4.metal</instanceType>
      <placement><hostId>h-m4</hostId></placement>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    const result = await client.createServerWithFallback(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "macos",
        capacity: { market: "on-demand" },
        hostID: "h-m4",
        sshPublicKey: "ssh-ed25519 test",
      }),
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(describedHostIDs).toEqual(["h-m4"]);
    expect(runTypes).toEqual(["mac-m4.metal"]);
    expect(result.serverType).toBe("mac-m4.metal");
    expect(result.server.hostID).toBe("h-m4");
  });

  it("does not reuse a pinned macOS AMI after changing fallback host families", async () => {
    const runImages: string[] = [];
    const discoveryQueries: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const body = await request.clone().text();
        const params = new URLSearchParams(body);
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeImages") {
          const architecture = params.get("Filter.1.Value.1") ?? "";
          const name = params.get("Filter.2.Value.1") ?? "";
          discoveryQueries.push(`${name}:${architecture}`);
          const imageID = architecture === "x86_64_mac" ? "ami-x86-mac" : "ami-arm-mac";
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>${imageID}</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DescribeHosts") {
          const serverType = params.get("Filter.1.Value.1") ?? "";
          if (serverType === "mac1.metal") {
            return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-mac1</hostId>
      <hostState>available</hostState>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
          }
          return ec2XMLResponse("<DescribeHostsResponse><hostSet /></DescribeHostsResponse>");
        }
        if (action === "RunInstances") {
          runImages.push(params.get("ImageId") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-mac1</instanceId>
      <instanceType>mac1.metal</instanceType>
      <placement><hostId>h-mac1</hostId></placement>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    const result = await client.createServerWithFallback(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "macos",
        capacity: { market: "on-demand" },
        awsAMI: "ami-promoted-mac2",
        serverType: "mac2.metal",
        sshPublicKey: "ssh-ed25519 test",
      }),
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(discoveryQueries).toContain("amzn-ec2-macos-14.*:x86_64_mac");
    expect(runImages).toEqual(["ami-x86-mac"]);
    expect(result.serverType).toBe("mac1.metal");
  });

  it("uses scoped promoted macOS AMIs for fallback host families", async () => {
    const runImages: string[] = [];
    let discoveryQueries = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const body = await request.clone().text();
        const params = new URLSearchParams(body);
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeImages") {
          discoveryQueries += 1;
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-stock-mac</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DescribeHosts") {
          const serverType = params.get("Filter.1.Value.1") ?? "";
          if (serverType === "mac1.metal") {
            return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-mac1</hostId>
      <hostState>available</hostState>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
          }
          return ec2XMLResponse("<DescribeHostsResponse><hostSet /></DescribeHostsResponse>");
        }
        if (action === "RunInstances") {
          runImages.push(params.get("ImageId") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-mac1</instanceId>
      <instanceType>mac1.metal</instanceType>
      <placement><hostId>h-mac1</hostId></placement>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "eu-west-1",
    );
    const config = leaseConfig({
      awsRootGB: 400,
      provider: "aws",
      target: "macos",
      capacity: { market: "on-demand" },
      serverType: "mac2.metal",
      sshPublicKey: "ssh-ed25519 test",
      imageRequirements: { desktop: true },
    });
    config.awsPromotedAMIs[awsPromotedAMIConfigKey("eu-west-1", "mac1.metal")] =
      "ami-promoted-mac1";
    const result = await client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(runImages).toEqual(["ami-promoted-mac1"]);
    expect(discoveryQueries).toBe(0);
    expect(result.serverType).toBe("mac1.metal");
    expect(result.imageID).toBe("ami-promoted-mac1");
  });

  it("prefers region-scoped promoted macOS AMIs over a pinned AMI", async () => {
    const runImages: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const params = new URLSearchParams(await request.clone().text());
        const action = params.get("Action") ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeHosts") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-mac2</hostId>
      <hostState>available</hostState>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
        }
        if (action === "RunInstances") {
          runImages.push(params.get("ImageId") ?? "");
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-mac2</instanceId>
      <instanceType>mac2.metal</instanceType>
      <placement><hostId>h-mac2</hostId></placement>
      <ipAddress>203.0.113.44</ipAddress>
      <instanceState><name>pending</name></instanceState>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
      } as never,
      "us-west-2",
    );
    const config = leaseConfig({
      awsRootGB: 400,
      provider: "aws",
      target: "macos",
      capacity: { market: "on-demand" },
      awsAMI: "ami-eu-mac2",
      serverType: "mac2.metal",
      serverTypeExplicit: true,
      sshPublicKey: "ssh-ed25519 test",
    });
    config.awsPromotedAMIs[awsPromotedAMIConfigKey("us-west-2", "mac2.metal")] = "ami-us-mac2";

    await client.createServerWithFallback(
      config,
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(runImages).toEqual(["ami-us-mac2"]);
  });

  it("discovers brokered macOS hosts in the configured subnet availability zone", async () => {
    const describeSubnetParams: Record<string, string>[] = [];
    const describeHostFilters: Record<string, string>[] = [];
    const runParams: Record<string, string>[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        if (new URL(request.url).hostname.startsWith("servicequotas.")) {
          return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
            headers: { "content-type": "application/json" },
          });
        }
        const body = await request.clone().text();
        const params = Object.fromEntries(new URLSearchParams(body));
        const action = params.Action ?? "";
        const prerequisiteResponse = ec2LaunchPrerequisiteResponse(
          action,
          new URLSearchParams(body),
        );
        if (prerequisiteResponse) {
          return prerequisiteResponse;
        }
        if (action === "DescribeKeyPairs") {
          return ec2XMLResponse(
            "<DescribeKeyPairsResponse><keySet><item><keyName>crabbox-cbx</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
          );
        }
        if (action === "DescribeSubnets") {
          describeSubnetParams.push(params);
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSubnetsResponse>
  <subnetSet>
    <item>
      <subnetId>subnet-123</subnetId>
      <vpcId>vpc-123</vpcId>
      <availabilityZone>eu-west-1b</availabilityZone>
    </item>
  </subnetSet>
</DescribeSubnetsResponse>`);
        }
        if (action === "DescribeImages") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-arm-mac</imageId>
      <name>macos</name>
      <imageState>available</imageState>
      <creationDate>2026-05-01T00:00:00.000Z</creationDate>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DescribeHosts") {
          describeHostFilters.push(params);
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeHostsResponse>
  <hostSet>
    <item>
      <hostId>h-mac2-b</hostId>
      <hostState>available</hostState>
      <availabilityZone>eu-west-1b</availabilityZone>
    </item>
  </hostSet>
</DescribeHostsResponse>`);
        }
        if (action === "RunInstances") {
          runParams.push(params);
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse>
  <instancesSet>
    <item>
      <instanceId>i-mac2</instanceId>
      <instanceType>mac2.metal</instanceType>
      <placement><hostId>h-mac2-b</hostId></placement>
      <ipAddress>203.0.113.45</ipAddress>
      <instanceState><name>pending</name></instanceState>
    </item>
  </instancesSet>
</RunInstancesResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
        CRABBOX_AWS_SUBNET_ID: "subnet-123",
      } as never,
      "eu-west-1",
    );
    const result = await client.createServerWithFallback(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        target: "macos",
        capacity: { market: "on-demand" },
        serverType: "mac2.metal",
        serverTypeExplicit: true,
        sshPublicKey: "ssh-ed25519 test",
      }),
      "cbx_abcdef123456",
      "violet-prawn",
      "alice@example.com",
    );

    expect(describeSubnetParams[0]).toMatchObject({ "SubnetId.1": "subnet-123" });
    expect(describeHostFilters[0]).toMatchObject({
      "Filter.1.Name": "instance-type",
      "Filter.1.Value.1": "mac2.metal",
      "Filter.2.Name": "state",
      "Filter.2.Value.1": "available",
      "Filter.3.Name": "tag:crabbox",
      "Filter.3.Value.1": "true",
      "Filter.4.Name": "availability-zone",
      "Filter.4.Value.1": "eu-west-1b",
    });
    expect(runParams[0]).toMatchObject({
      "NetworkInterface.1.SubnetId": "subnet-123",
      "Placement.HostId": "h-mac2-b",
      "Placement.Tenancy": "host",
    });
    expect(result.server.hostID).toBe("h-mac2-b");
  });

  it.each([true, false])("settles the transient AMI record (%s)", async (deregistered) => {
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      expect(new URL(request.url).hostname).toBe("servicequotas.eu-west-1.amazonaws.com");
      return Response.json({ Quota: { Value: 999 } });
    });
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as EC2SpotClient & {
      ensureSSHKey: () => Promise<void>;
      registerSnapshotImage: () => Promise<string>;
      waitForImageAvailable: (imageID: string) => Promise<string>;
      ensureSecurityGroup: () => Promise<string>;
      ec2: (action: string, params?: Record<string, string>) => Promise<unknown>;
    };
    const calls: string[] = [];
    let userData = "";
    client.ensureSSHKey = async () => {
      calls.push("ensure-key");
    };
    client.registerSnapshotImage = async () => {
      calls.push("register-snapshot");
      return "ami-transient";
    };
    client.waitForImageAvailable = async (imageID: string) => {
      calls.push(`wait:${imageID}`);
      return imageID;
    };
    client.ensureSecurityGroup = async () => {
      calls.push("security-group");
      return "sg-123";
    };
    client.ec2 = async (action, params) => {
      calls.push(`${action}:${params?.ImageId ?? params?.["ImageId.1"] ?? ""}`);
      if (action === "DeregisterImage") {
        if (!deregistered) throw new Error("provider busy");
        return { requestId: "req-deregister", return: true };
      }
      if (action === "DescribeInstanceTypes") {
        return {
          instanceTypeSet: {
            item: { instanceType: "t3.small", vCpuInfo: { defaultVCpus: 2 } },
          },
        };
      }
      if (action === "DescribeImages") {
        return {
          imagesSet: {
            item: {
              imageId: params?.["ImageId.1"],
              rootDeviceName: "/dev/xvda",
              blockDeviceMapping: { item: { deviceName: "/dev/xvda", ebs: { volumeSize: "8" } } },
            },
          },
        };
      }
      if (action === "RunInstances") {
        userData = params?.UserData ?? "";
        return {
          instancesSet: {
            item: {
              instanceId: "i-123",
              instanceType: "t3.small",
              instanceState: { name: "running" },
            },
          },
        };
      }
      return {};
    };

    await client.createServerWithFallback(
      leaseConfig({
        awsRootGB: 400,
        provider: "aws",
        serverType: "t3.small",
        serverTypeExplicit: true,
        awsSnapshot: "snap-000000000001",
        sshPublicKey: "ssh-ed25519 test",
        capacity: { market: "on-demand" },
      }),
      "cbx_123456789abc",
      "blue-lobster",
      "owner",
      {
        transientAMIs: {
          reserve: async () => {
            calls.push("reserve-image");
          },
          capture: async (_registration, id) => {
            calls.push(`capture:${id}`);
          },
          complete: async () => {
            calls.push("complete-image");
          },
        },
      },
    );

    expect(calls).toEqual([
      "ensure-key",
      "DescribeSnapshots:",
      "security-group",
      "reserve-image",
      "register-snapshot",
      "capture:ami-transient",
      "wait:ami-transient",
      "DescribeInstanceTypes:",
      "DescribeImages:ami-transient",
      "RunInstances:ami-transient",
      "DeregisterImage:ami-transient",
      ...(deregistered ? ["complete-image"] : []),
    ]);
    expect(await gunzipBase64(userData)).not.toContain("\napt:\n");
  });

  it("deregisters transient AMIs when snapshot image waiting fails", async () => {
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as EC2SpotClient & {
      ensureSSHKey: () => Promise<void>;
      registerSnapshotImage: () => Promise<string>;
      waitForImageAvailable: (imageID: string) => Promise<string>;
      ec2: (action: string, params?: Record<string, string>) => Promise<unknown>;
    };
    const calls: string[] = [];
    client.ensureSSHKey = async () => {
      calls.push("ensure-key");
    };
    client.registerSnapshotImage = async () => {
      calls.push("register-snapshot");
      return "ami-transient";
    };
    client.waitForImageAvailable = async (imageID: string) => {
      calls.push(`wait:${imageID}`);
      throw new Error("timed out waiting");
    };
    client.ensureSecurityGroup = async () => "sg-123";
    (client as unknown as { appliedServiceQuota: () => Promise<number> }).appliedServiceQuota =
      async () => 999;
    client.ec2 = async (action, params) => {
      calls.push(`${action}:${params?.ImageId ?? ""}`);
      return {};
    };

    await expect(
      client.createServerWithFallback(
        leaseConfig({
          awsRootGB: 400,
          provider: "aws",
          serverType: "t3.small",
          serverTypeExplicit: true,
          awsSnapshot: "snap-000000000001",
          sshPublicKey: "ssh-ed25519 test",
          capacity: { market: "on-demand" },
        }),
        "cbx_123456789abc",
        "blue-lobster",
        "owner",
      ),
    ).rejects.toThrow("timed out waiting");

    expect(calls).toEqual([
      "ensure-key",
      "DescribeSnapshots:",
      "register-snapshot",
      "wait:ami-transient",
      "DeregisterImage:ami-transient",
    ]);
  });

  it("registers snapshot AMIs with stored boot metadata", async () => {
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as EC2SpotClient & {
      snapshotBootMetadata: (
        snapshotID: string,
      ) => Promise<{ rootDeviceName: string; architecture: string }>;
      registerSnapshotImage: (
        registration: AWSTransientAMIRegistration,
        metadata: { rootDeviceName: string; architecture: string },
      ) => Promise<string>;
      ec2: (action: string, params?: Record<string, string>) => Promise<Record<string, unknown>>;
    };
    const registerParams: Record<string, string>[] = [];
    client.ec2 = async (action, params = {}) => {
      if (action === "DescribeSnapshots") {
        return {
          snapshotSet: {
            item: {
              snapshotId: "snap-000000000001",
              tagSet: {
                item: [
                  { key: "crabbox_root_device_name", value: "/dev/xvda" },
                  { key: "crabbox_architecture", value: "arm64" },
                ],
              },
            },
          },
        };
      }
      if (action === "RegisterImage") {
        registerParams.push(params);
        return { imageId: "ami-transient" };
      }
      throw new Error(`unexpected ${action}`);
    };

    const registration = {
      name: "crabbox-fork",
      snapshotID: "snap-000000000001",
      nonce: "registration",
    };
    const metadata = await client.snapshotBootMetadata(registration.snapshotID);
    const imageID = await client.registerSnapshotImage(registration, metadata);

    expect(imageID).toBe("ami-transient");
    expect(registerParams[0]).toMatchObject({
      Architecture: "arm64",
      RootDeviceName: "/dev/xvda",
      "BlockDeviceMapping.1.DeviceName": "/dev/xvda",
      "TagSpecification.1.Tag.4.Key": "crabbox_transient_ami_registration",
      "TagSpecification.1.Tag.4.Value": "registration",
    });
  });

  it("recovers only one self-owned AMI with the reserved name, nonce and root snapshot", async () => {
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as EC2SpotClient & {
      ec2: (action: string, params?: Record<string, string>) => Promise<Record<string, unknown>>;
    };
    const registration = {
      name: "crabbox-cbx-123456789abc-registration",
      snapshotID: "snap-000000000001",
      nonce: "registration",
    };
    const account = "123456789012";
    const image = {
      imageId: "ami-000000000001",
      imageOwnerId: account,
      name: registration.name,
      rootDeviceName: "/dev/sda1",
      blockDeviceMapping: {
        item: { deviceName: "/dev/sda1", ebs: { snapshotId: registration.snapshotID } },
      },
      tagSet: {
        item: [
          { key: "crabbox", value: "true" },
          { key: "created_by", value: "crabbox" },
          { key: "crabbox_transient_ami_registration", value: registration.nonce },
          { key: "transient_checkpoint_snapshot", value: registration.snapshotID },
        ],
      },
    };
    const api = vi.fn<typeof client.ec2>(async () => ({
      requestId: "req-lookup",
      imagesSet: { item: image },
    }));
    client.ec2 = api;

    await expect(client.findTransientAMI(registration, account)).resolves.toEqual({
      id: image.imageId,
      deregistered: false,
    });
    expect(api).toHaveBeenCalledWith(
      "DescribeImages",
      expect.objectContaining({
        "Owner.1": "self",
        "Filter.1.Name": "name",
        "Filter.1.Value.1": registration.name,
      }),
      { exactResponseEnvelope: true },
    );

    api.mockResolvedValueOnce({ requestId: "req-lookup", imagesSet: "" });
    await expect(client.findTransientAMI(registration, account)).resolves.toBeUndefined();

    const mismatchedImages = [
      [image, { ...image, imageId: "ami-000000000002" }],
      { ...image, imageState: "deregistered", imageOwnerId: "234567890123" },
      {
        ...image,
        tagSet: { item: image.tagSet.item.filter((tag) => tag.value !== registration.nonce) },
      },
      { ...image, rootDeviceName: "/dev/sdb" },
    ];
    await Promise.all(
      mismatchedImages.map((item) => {
        api.mockResolvedValueOnce({ requestId: "req-lookup", imagesSet: { item } });
        return expect(client.findTransientAMI(registration, account)).rejects.toThrow("identity");
      }),
    );

    api.mockResolvedValueOnce({ requestId: "req-lookup" });
    await expect(client.findTransientAMI(registration, account)).rejects.toThrow("incomplete");

    api.mockResolvedValueOnce({ requestId: "req-deregister", return: true });
    await client.deregisterTransientAMI(image.imageId);
    expect(api).toHaveBeenLastCalledWith(
      "DeregisterImage",
      { ImageId: image.imageId, DeleteAssociatedSnapshots: "false" },
      { exactResponseEnvelope: true },
    );
  });

  it.each([["ami-00000002"], ["ami-00000001", "ami-00000002"]])(
    "refuses an inexact DescribeImages response during image lookup (%s)",
    async (...ids) => {
      const entries = ids.map((id) => `<item><imageId>${id}</imageId></item>`).join("");
      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          ec2XMLResponse(
            `<DescribeImagesResponse><imagesSet>${entries}</imagesSet></DescribeImagesResponse>`,
          ),
        ),
      );
      const client = new EC2SpotClient(
        { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "test" } as never,
        "eu-west-1",
      );
      await expect(client.getImage("ami-00000001")).rejects.toThrow(/image identity/);
    },
  );

  it("validates transient AMI ownership and deregistration through the EC2 XML parser", async () => {
    const accountID = "012345678901";
    const imageID = "ami-000000000001";
    const registration = {
      name: "crabbox-cbx-123456789abc-registration",
      snapshotID: "snap-000000000001",
      nonce: "registration",
    };
    const responses = [
      `<DescribeImagesResponse><requestId>req-describe</requestId><imagesSet><item>
        <imageId>${imageID}</imageId><imageOwnerId>${accountID}</imageOwnerId><name>${registration.name}</name>
        <imageState>deregistered</imageState>
        <rootDeviceName>/dev/sda1</rootDeviceName>
        <blockDeviceMapping><item><deviceName>/dev/sda1</deviceName><ebs><snapshotId>${registration.snapshotID}</snapshotId></ebs></item></blockDeviceMapping>
        <tagSet>
          <item><key>crabbox</key><value>true</value></item>
          <item><key>created_by</key><value>crabbox</value></item>
          <item><key>crabbox_transient_ami_registration</key><value>${registration.nonce}</value></item>
          <item><key>transient_checkpoint_snapshot</key><value>${registration.snapshotID}</value></item>
        </tagSet></item></imagesSet></DescribeImagesResponse>`,
      "<OtherResponse><requestId>req-other</requestId><return>true</return></OtherResponse>",
      "<DeregisterImageResponse><requestId>req-empty</requestId></DeregisterImageResponse>",
      "<DeregisterImageResponse><requestId>req-false</requestId><return>false</return></DeregisterImageResponse>",
      "<DeregisterImageResponse><requestId>req-done</requestId><return>true</return></DeregisterImageResponse>",
    ];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async () => ec2XMLResponse(responses.shift() ?? "")),
    );
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );
    await expect(client.findTransientAMI(registration, accountID, imageID)).resolves.toEqual({
      id: imageID,
      deregistered: true,
    });
    await expect(client.deregisterTransientAMI(imageID)).rejects.toThrow("envelope");
    await expect(client.deregisterTransientAMI(imageID)).rejects.toThrow("did not confirm");
    await expect(client.deregisterTransientAMI(imageID)).rejects.toThrow("did not confirm");
    await expect(client.deregisterTransientAMI(imageID)).resolves.toBeUndefined();
  });

  it("stores source boot metadata on EBS snapshot checkpoints", async () => {
    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    ) as unknown as EC2SpotClient & {
      createDiskSnapshot: (instanceID: string, name: string) => Promise<unknown>;
      ec2: (action: string, params?: Record<string, string>) => Promise<Record<string, unknown>>;
    };
    const snapshotParams: Record<string, string>[] = [];
    client.ec2 = async (action, params = {}) => {
      if (action === "DescribeInstances") {
        return {
          requestId: "req-snapshot-source",
          reservationSet: {
            item: {
              instancesSet: {
                item: {
                  instanceId: "i-000000000001",
                  rootDeviceName: "/dev/xvda",
                  architecture: "arm64",
                  blockDeviceMapping: {
                    item: {
                      deviceName: "/dev/xvda",
                      ebs: { volumeId: "vol-000000000001" },
                    },
                  },
                },
              },
            },
          },
        };
      }
      if (action === "CreateSnapshot") {
        snapshotParams.push(params);
        return { snapshotId: "snap-000000000001", status: "pending" };
      }
      throw new Error(`unexpected ${action}`);
    };

    await client.createDiskSnapshot("i-000000000001", "checkpoint");

    expect(snapshotParams[0]).toMatchObject({
      VolumeId: "vol-000000000001",
      "TagSpecification.1.Tag.4.Key": "crabbox_root_device_name",
      "TagSpecification.1.Tag.4.Value": "/dev/xvda",
      "TagSpecification.1.Tag.5.Key": "crabbox_architecture",
      "TagSpecification.1.Tag.5.Value": "arm64",
    });
  });

  it("builds quota preflight attempts when applied quota is too low", () => {
    expect(awsQuotaCodeForMarket("spot")).toBe("L-34B43A08");
    expect(awsQuotaCodeForMarket("on-demand")).toBe("L-1216C47A");
    expect(awsQuotaPreflightAttempt("c7a.48xlarge", "on-demand", "eu-west-1", 32, 192)).toEqual({
      region: "eu-west-1",
      serverType: "c7a.48xlarge",
      market: "on-demand",
      category: "quota",
      message: "quota L-1216C47A in eu-west-1 is 32 vCPUs; c7a.48xlarge needs 192 vCPUs",
    });
    expect(awsQuotaPreflightAttempt("t3.small", "on-demand", "eu-west-1", 32, 2)).toBeUndefined();
    expect(
      awsQuotaPreflightAttempt("c7gn.metal", "spot", "eu-west-1", 32, undefined),
    ).toBeUndefined();
  });

  it("retries snapshot deletion after deregistering an image", async () => {
    vi.useFakeTimers();
    const actions: string[] = [];
    let deleteSnapshotCalls = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const body = await request.clone().text();
        const action = new URLSearchParams(body).get("Action") ?? "";
        actions.push(action);
        if (action === "DescribeImages") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeImagesResponse>
  <imagesSet>
    <item>
      <imageId>ami-000000000001</imageId>
      <name>checkpoint</name>
      <imageState>available</imageState>
      <blockDeviceMapping>
        <item><ebs><snapshotId>snap-000000000001</snapshotId></ebs></item>
      </blockDeviceMapping>
    </item>
  </imagesSet>
</DescribeImagesResponse>`);
        }
        if (action === "DeregisterImage") {
          return ec2XMLResponse("<DeregisterImageResponse />");
        }
        if (action === "DeleteSnapshot") {
          deleteSnapshotCalls++;
          if (deleteSnapshotCalls === 1) {
            return ec2XMLResponse(
              "<Response><Errors><Error><Code>InvalidSnapshot.InUse</Code><Message>snapshot is currently in use</Message></Error></Errors></Response>",
              400,
            );
          }
          return ec2XMLResponse("<DeleteSnapshotResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );
    const deletion = client.deleteImage("ami-000000000001");
    await vi.waitFor(() => expect(deleteSnapshotCalls).toBe(1));
    expect(actions).toEqual(["DescribeImages", "DeregisterImage", "DeleteSnapshot"]);
    await vi.advanceTimersByTimeAsync(1_000);
    await deletion;

    expect(actions).toEqual([
      "DescribeImages",
      "DeregisterImage",
      "DeleteSnapshot",
      "DeleteSnapshot",
    ]);
  });

  it("resumes image deletion from known snapshots after the AMI is missing", async () => {
    const actions: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const body = await request.clone().text();
        const params = new URLSearchParams(body);
        const action = params.get("Action") ?? "";
        actions.push(action);
        if (action === "DeregisterImage") {
          return ec2XMLResponse(
            "<Response><Errors><Error><Code>InvalidAMIID.NotFound</Code><Message>AMI is already gone</Message></Error></Errors></Response>",
            400,
          );
        }
        if (action === "DeleteSnapshot" && params.get("SnapshotId") === "snap-missing") {
          return ec2XMLResponse(
            "<Response><Errors><Error><Code>InvalidSnapshot.NotFound</Code><Message>snapshot is already gone</Message></Error></Errors></Response>",
            400,
          );
        }
        if (action === "DeleteSnapshot") {
          return ec2XMLResponse("<DeleteSnapshotResponse />");
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "eu-west-1",
    );
    await client.deleteImage("ami-000000000001", ["snap-present", "snap-missing"]);

    expect(actions).toEqual(["DeregisterImage", "DeleteSnapshot", "DeleteSnapshot"]);

    actions.length = 0;
    await client.deleteImage("snap-direct", ["snap-ignored"]);
    expect(actions).toEqual(["DeleteSnapshot"]);
  });

  it("describes Fast Snapshot Restore status for selected snapshots and zones", async () => {
    const actions: string[] = [];
    const queries: URLSearchParams[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = input instanceof Request ? input : new Request(input, init);
        const body = await request.clone().text();
        const params = new URLSearchParams(body);
        const action = params.get("Action") ?? "";
        actions.push(action);
        queries.push(params);
        if (action === "DescribeFastSnapshotRestores") {
          return ec2XMLResponse(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeFastSnapshotRestoresResponse>
  <fastSnapshotRestoreSet>
    <item>
      <snapshotId>snap-root</snapshotId>
      <availabilityZone>us-west-2a</availabilityZone>
      <state>enabled</state>
    </item>
    <item>
      <snapshotId>snap-tools</snapshotId>
      <availabilityZone>us-west-2a</availabilityZone>
      <state>enabling</state>
      <stateTransitionReason>Client.UserInitiated</stateTransitionReason>
    </item>
  </fastSnapshotRestoreSet>
</DescribeFastSnapshotRestoresResponse>`);
        }
        return ec2XMLResponse(
          `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
          500,
        );
      }),
    );

    const client = new EC2SpotClient(
      { AWS_ACCESS_KEY_ID: "test", AWS_SECRET_ACCESS_KEY: "secret" } as never,
      "us-west-2",
    );
    const statuses = await client.fastSnapshotRestoreStatus(
      ["snap-root", "snap-tools", "snap-root"],
      ["us-west-2a", "us-west-2a"],
    );

    expect(actions).toEqual(["DescribeFastSnapshotRestores"]);
    expect(queries[0].get("Filter.1.Name")).toBe("snapshot-id");
    expect(queries[0].get("Filter.1.Value.1")).toBe("snap-root");
    expect(queries[0].get("Filter.1.Value.2")).toBe("snap-tools");
    expect(queries[0].get("Filter.2.Name")).toBe("availability-zone");
    expect(queries[0].get("Filter.2.Value.1")).toBe("us-west-2a");
    expect(statuses).toEqual([
      { snapshotID: "snap-root", availabilityZone: "us-west-2a", state: "enabled" },
      {
        snapshotID: "snap-tools",
        availabilityZone: "us-west-2a",
        state: "enabling",
        stateTransitionReason: "Client.UserInitiated",
      },
    ]);
  });
});

function ec2LaunchPrerequisiteResponse(
  action: string,
  params: URLSearchParams,
): Response | undefined {
  const imageID = params.get("ImageId.1");
  if (action === "DescribeImages" && imageID) {
    return ec2XMLResponse(`<DescribeImagesResponse><imagesSet><item>
      <imageId>${imageID}</imageId><rootDeviceName>/dev/xvda</rootDeviceName>
      <blockDeviceMapping><item><deviceName>/dev/xvda</deviceName><ebs><volumeSize>8</volumeSize></ebs></item></blockDeviceMapping>
    </item></imagesSet></DescribeImagesResponse>`);
  }
  if (action === "DescribeSecurityGroups") {
    const groupID = params.get("GroupId.1") ?? params.get("GroupId") ?? "sg-123";
    return ec2XMLResponse(
      `<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>${groupID}</groupId></item></securityGroupInfo></DescribeSecurityGroupsResponse>`,
    );
  }
  if (action === "RevokeSecurityGroupIngress") {
    return ec2XMLResponse("<RevokeSecurityGroupIngressResponse />");
  }
  if (action === "AuthorizeSecurityGroupIngress") {
    return ec2XMLResponse("<AuthorizeSecurityGroupIngressResponse />");
  }
  return undefined;
}

function ec2XMLResponse(body: string, status = 200): Response {
  return new Response(body, { status, headers: { "content-type": "application/xml" } });
}

function ec2InstanceTypesResponse(
  params: URLSearchParams,
  metadata: Record<string, number | string>,
  memory: Record<string, number | string> = {},
): Response {
  const requested = [...params]
    .filter(([key]) => key.startsWith("InstanceType."))
    .map(([, value]) => value);
  return ec2XMLResponse(
    `<DescribeInstanceTypesResponse><instanceTypeSet>${requested
      .flatMap((name) =>
        metadata[name] === undefined
          ? []
          : [
              `<item><instanceType>${name}</instanceType><vCpuInfo><defaultVCpus>${metadata[name]}</defaultVCpus></vCpuInfo>${memory[name] === undefined ? "" : `<memoryInfo><sizeInMiB>${memory[name]}</sizeInMiB></memoryInfo>`}</item>`,
            ],
      )
      .join("")}</instanceTypeSet></DescribeInstanceTypesResponse>`,
  );
}

function awsMarketFallbackHarness(
  failureCode: string | string[],
  capacityMarket: "spot" | "on-demand" = "spot",
  instanceTypes: string[] = ["t3.small"],
  metadata: Record<string, number | string> | "denied" = {
    "t3.small": 2,
    "c7a.48xlarge": 192,
    "c7a.metal-48xl": 192,
    "g4dn.metal": 96,
  },
  memory: Record<string, number | string> = {},
) {
  const metadataReads: string[][] = [];
  const markets: string[] = [];
  const attempted: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (new URL(request.url).hostname.startsWith("servicequotas.")) {
        return new Response(JSON.stringify({ Quota: { Value: 999 } }), {
          headers: { "content-type": "application/json" },
        });
      }
      const params = new URLSearchParams(await request.clone().text());
      const action = params.get("Action") ?? "";
      const prerequisiteResponse = ec2LaunchPrerequisiteResponse(action, params);
      if (prerequisiteResponse) return prerequisiteResponse;
      if (action === "DescribeKeyPairs") {
        return ec2XMLResponse(
          "<DescribeKeyPairsResponse><keySet><item><keyName>test-key</keyName><publicKey>ssh-ed25519 test</publicKey></item></keySet></DescribeKeyPairsResponse>",
        );
      }
      if (action === "DescribeInstanceTypes") {
        const requested = [...params]
          .filter(([key]) => key.startsWith("InstanceType."))
          .map(([, value]) => value);
        metadataReads.push(requested);
        if (metadata === "denied") return ec2XMLResponse("<Response />", 403);
        return ec2InstanceTypesResponse(params, metadata, memory);
      }
      if (action === "RunInstances") {
        const market = params.has("InstanceMarketOptions.MarketType") ? "spot" : "on-demand";
        const instanceType = params.get("InstanceType") ?? "";
        markets.push(market);
        attempted.push(`${market}:${instanceType}`);
        const failureCodes = Array.isArray(failureCode) ? failureCode : [failureCode];
        const currentFailure = failureCodes[markets.length - 1];
        if (currentFailure) {
          if (currentFailure === "__opaque__") {
            return ec2XMLResponse('<?xml version="1.0" encoding="UTF-8"?>', 400);
          }
          return ec2XMLResponse(
            `<Response><Errors><Error><Code>${currentFailure}</Code><Message>launch failed</Message></Error></Errors></Response>`,
            400,
          );
        }
        return ec2XMLResponse(
          `<RunInstancesResponse><instancesSet><item><instanceId>i-fallback</instanceId><instanceType>${instanceType}</instanceType><ipAddress>203.0.113.44</ipAddress><instanceState><name>pending</name></instanceState></item></instancesSet></RunInstancesResponse>`,
        );
      }
      return ec2XMLResponse(
        `<Response><Errors><Error><Code>Unexpected</Code><Message>${action}</Message></Error></Errors></Response>`,
        500,
      );
    }),
  );
  return {
    client: new EC2SpotClient(
      {
        AWS_ACCESS_KEY_ID: "test",
        AWS_SECRET_ACCESS_KEY: "secret",
        CRABBOX_AWS_SECURITY_GROUP_ID: "sg-123",
        CRABBOX_AWS_SSH_CIDRS: "203.0.113.7/32",
        CRABBOX_AWS_AMI: "ami-test",
      } as never,
      "eu-west-1",
    ),
    config: leaseConfig({
      awsRootGB: 400,
      provider: "aws",
      serverType: instanceTypes[0] ?? "t3.small",
      serverTypeExplicit: instanceTypes.length === 1,
      awsInstanceTypes: instanceTypes,
      capacity: { market: capacityMarket, fallback: "on-demand-after-120s" },
      providerKey: "test-key",
      sshPublicKey: "ssh-ed25519 test",
    }),
    markets,
    attempted,
    metadataReads,
  };
}

async function gunzipBase64(value: string): Promise<string> {
  const bytes = Uint8Array.from(atob(value), (char) => char.charCodeAt(0));
  const stream = new Blob([bytes]).stream().pipeThrough(new DecompressionStream("gzip"));
  return await new Response(stream).text();
}

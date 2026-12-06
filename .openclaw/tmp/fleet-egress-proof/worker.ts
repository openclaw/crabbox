import production, { FleetDurableObject } from "../../../worker/src/index";
import { orgKeyForLabel } from "../../../worker/src/org-identity";

const owner = "fixture@example.test";
const org = orgKeyForLabel("example-org");
const liveID = "cbx_ffffffffffff";
const marker = (event: string, attrs = {}) => console.log("FLEET_PROBE " + JSON.stringify({event, wall: Date.now(), ...attrs}));
const decode = new TextDecoder();

export class ProbeFleet extends FleetDurableObject {
  private readonly native: DurableObjectState;
  private readonly probeEnv: any;
  private usageRows = 0;
  private usageRunning = false;
  constructor(state: DurableObjectState, env: any) {
    super(state, env);
    this.native = state;
    this.probeEnv = env;
    // Observe real method boundaries without replacing or delaying any native operation.
    const fleet = this as any;
    const originalUsage = fleet.usage.bind(fleet);
    fleet.usage = async (request: Request) => {
      const name = new URL(request.url).searchParams.get("proof") ?? "unspecified";
      this.usageRows = 0;
      this.usageRunning = true;
      marker("usage-lock-enter", {name});
      try { return await originalUsage(request); }
      finally { this.usageRunning = false; marker("usage-lock-leave", {name, rows: this.usageRows}); }
    };
    const originalVisit = fleet.visitStorageRecords.bind(fleet);
    fleet.visitStorageRecords = (prefix: string, visit: any, options: any) => originalVisit(prefix, (lease: any, key: string) => {
      if (prefix === "lease:" && this.usageRunning && ++this.usageRows === 1) marker("first-native-usage-row", {allowConcurrency: options?.allowConcurrency ?? false});
      return visit(lease, key);
    }, options);
  }

  override async webSocketMessage(socket: WebSocket, data: string | ArrayBuffer) {
    const body = typeof data === "string" ? data : decode.decode(data);
    marker("ws-enter", {body});
    await super.webSocketMessage(socket, data);
    marker("ws-exit", {body});
  }

  override async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname === "/__proof/seed") {
      const {start, end, padding, now} = await request.json<any>();
      const monthDate = new Date(now);
      const earlier = new Date(now - 60_000).toISOString();
      const expiry = new Date(now + 3_600_000).toISOString();
      const make = (i: number) => {
        const active = i < 0;
        const id = active ? liveID : "cbx_" + ((BigInt(i) * 0x9e3779b97f4bn) & 0xffffffffffffn).toString(16).padStart(12, "0");
        const base = {id, slug: active ? "fixture-live" : "fixture-" + id.slice(4), owner, org, provider: "aws", cloudID: "fixture-cloud", serverID: id, serverName: "fixture-" + id, serverType: "c7a.4xlarge", region: "us-east-1", providerKey: "fixture-key", host: "192.0.2.1", sshUser: "fixture", sshPort: "22", workRoot: "/work/fixture", profile: "default", class: "standard", keep: false, ttlSeconds: 3600, estimatedHourlyUSD: 0.75, maxEstimatedUSD: 0.75, state: active ? "active" : "released", createdAt: earlier, updatedAt: monthDate.toISOString(), expiresAt: expiry};
        if (active) return base;
        return {...base, releasedAt: monthDate.toISOString(), telemetryHistory: [{message: "x".repeat(padding)}]};
      };
      for (let offset = start; offset < end; offset += 128) {
        const batch: Record<string, unknown> = {};
        for (let i = offset; i < Math.min(offset + 128, end); i++) {
          const row = make(i);
          batch["lease:" + row.id] = row;
        }
        await this.native.storage.put(batch);
      }
      return Response.json({rows: end-start, exampleJsonRowBytes: new TextEncoder().encode(JSON.stringify(make(0))).length});
    }
    if (url.pathname === "/__proof/slow" || url.pathname === "/__proof/gate") {
      const name = url.searchParams.get("name")!;
      const upstreamOperation = async () => {
        marker("control-enter", {name});
        const response = await this.probeEnv.UPSTREAM.fetch("https://fixture.invalid/" + name);
        const body = await response.text();
        marker("control-leave", {name});
        return new Response(body);
      };
      return url.pathname.endsWith("/gate") ? this.native.blockConcurrencyWhile(upstreamOperation) : (this as any).runtime.runExclusive(upstreamOperation);
    }
    return super.fetch(request);
  }
}

export default {
  fetch(request: Request, env: any) {
    if (new URL(request.url).pathname.startsWith("/__proof/")) {
      return env.FLEET.get(env.FLEET.idFromName("default")).fetch(request);
    }
    return production.fetch(request, env);
  }
};

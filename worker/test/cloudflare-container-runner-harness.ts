export const { default: worker, CrabboxSandbox } =
  await import("../src/cloudflare-container-runner");

export class MemoryStorage {
  readonly values = new Map<string, unknown>();
  alarm: number | null = null;

  async get<T>(key: string): Promise<T | undefined> {
    return this.values.get(key) as T | undefined;
  }

  async put<T>(key: string, value: T): Promise<void> {
    this.values.set(key, value);
  }

  async setAlarm(when: number | Date): Promise<void> {
    this.alarm = typeof when === "number" ? when : when.getTime();
  }

  async deleteAlarm(): Promise<void> {
    this.alarm = null;
  }
}

export type CommandScript = {
  stdout?: string[];
  stderr?: string[];
  exitCode?: number | Promise<number>;
  // Keeps stdout open after exit, like a background descendant holding the pipe.
  holdStdoutOpen?: boolean;
  stdoutStream?: ReadableStream<Uint8Array>;
  gate?: Promise<void>;
};

export type ExecCall = { cmd: string[]; options: ContainerExecOptions | undefined };

export function streamOf(chunks: string[], holdOpen = false): ReadableStream<Uint8Array> {
  const encoder = new TextEncoder();
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(encoder.encode(chunk));
      if (!holdOpen) controller.close();
    },
  });
}

export function process(
  exitCode: number | Promise<number>,
  stdout: ReadableStream | null = null,
  stderr: ReadableStream | null = null,
  stdin: WritableStream | null = null,
  kill: (signal?: number) => void = () => undefined,
  pid = 100,
): ExecProcess {
  return {
    stdin,
    stdout,
    stderr,
    pid,
    isPty: false,
    exitCode: Promise.resolve(exitCode),
    output: async () => ({ stdout: new ArrayBuffer(0), stderr: new ArrayBuffer(0), exitCode: 0 }),
    kill,
    resize: () => undefined,
  };
}

export class MockContainer {
  running = false;
  readonly images: Record<string, string> = {
    default: "registry.cloudflare.com/acct/crabbox@sha256:abc",
  };
  started: ContainerStartupOptions[] = [];
  destroyed = 0;
  failStart = false;
  failedStartsRemaining = 0;
  private lastStartFailed = false;
  snapshots: ContainerSnapshotOptions[] = [];
  failCommand: Error | undefined;
  hangingProbes = 0;
  killThrowsAfterExit = false;
  scriptGate: Promise<void> | undefined;
  command: CommandScript = { stdout: ["hi\n"], exitCode: 0 };
  uploadExitCode = 0;
  uploadGate: Promise<void> | undefined;
  readonly files = new Map<string, string>();
  readonly calls: ExecCall[] = [];

  start(options?: ContainerStartupOptions): void {
    if (this.running) throw new Error("container is already running");
    if (options) this.started.push(options);
    this.lastStartFailed = this.failStart || this.failedStartsRemaining > 0;
    if (this.failedStartsRemaining > 0) this.failedStartsRemaining -= 1;
    if (!this.lastStartFailed) this.running = true;
  }

  async snapshotContainer(options: ContainerSnapshotOptions): Promise<ContainerSnapshot> {
    this.snapshots.push(options);
    const snapshot: ContainerSnapshot = { id: "snap-1", size: 4096 };
    if (options.name !== undefined) snapshot.name = options.name;
    return snapshot;
  }

  async monitor(): Promise<void> {
    if (this.lastStartFailed) throw new Error("internal error");
    await new Promise<never>(() => undefined);
  }

  async destroy(): Promise<void> {
    this.destroyed += 1;
    this.running = false;
  }

  readonly kills: number[] = [];
  // Process groups signaled by the stop helper.
  readonly stoppedGroups: string[] = [];
  inactivityTimeouts = 0;

  async setInactivityTimeout(): Promise<void> {
    this.inactivityTimeouts += 1;
  }

  async exec(cmd: string[], options?: ContainerExecOptions): Promise<ExecProcess> {
    this.calls.push({ cmd, options });
    if (!this.running)
      throw new Error("exec() cannot be called on a container that is not running.");
    if (cmd[0] === "true") {
      if (this.hangingProbes > 0) {
        this.hangingProbes -= 1;
        return new Promise<never>(() => undefined);
      }
      return process(0);
    }
    if (cmd[0] === "/bin/bash" && cmd[3] === "crabbox-stop") {
      this.stoppedGroups.push(cmd[4] ?? "");
      return process(0);
    }
    if (cmd[0] === "rm") {
      this.files.delete(cmd[3] ?? "");
      return process(0);
    }
    if (cmd[0] === "/bin/sh" && options?.stdin instanceof ReadableStream) {
      this.files.set(cmd[4] ?? "", await new Response(options.stdin).text());
      await this.scriptGate;
      return process(0, null, streamOf([]));
    }
    if (cmd[0] === "/bin/sh" && options?.stdin === "pipe") {
      const path = cmd[4] ?? "";
      const chunks: string[] = [];
      const decoder = new TextDecoder();
      let closed!: () => void;
      const done = new Promise<void>((resolve) => {
        closed = resolve;
      });
      const stdin = new WritableStream<Uint8Array>({
        write: (chunk) => {
          chunks.push(decoder.decode(chunk));
        },
        close: () => {
          this.files.set(path, chunks.join(""));
          closed();
        },
      });
      const exitCode = (async () => {
        await done;
        await this.uploadGate;
        return this.uploadExitCode;
      })();
      const stderr = this.uploadExitCode === 0 ? [] : ["disk full\n"];
      return process(exitCode, null, streamOf(stderr), stdin);
    }
    if (cmd[0] === "timeout") {
      if (this.failCommand) throw this.failCommand;
      const script = this.command;
      await script.gate;
      return process(
        script.exitCode ?? 0,
        script.stdoutStream ?? streamOf(script.stdout ?? [], script.holdStdoutOpen),
        streamOf(script.stderr ?? []),
        null,
        (signal) => {
          if (this.killThrowsAfterExit) throw new Error("process already exited");
          this.kills.push(signal ?? 0);
        },
        commandPid,
      );
    }
    throw new Error(`unexpected exec ${cmd.join(" ")}`);
  }
}

export const commandPid = 4242;

export type Harness = {
  sandbox: InstanceType<typeof CrabboxSandbox>;
  storage: MemoryStorage;
  container: MockContainer;
};

export function harness(running = false): Harness {
  const storage = new MemoryStorage();
  const container = new MockContainer();
  container.running = running;
  let queue: Promise<void> = Promise.resolve();
  const ctx = {
    id: { toString: () => "fixture-object" },
    storage,
    container,
    waitUntil: (promise: Promise<unknown>) => void promise,
    blockConcurrencyWhile: async <T>(callback: () => Promise<T>): Promise<T> => {
      const run = (async () => {
        await queue.catch(() => undefined);
        return callback();
      })();
      queue = run.then(
        () => undefined,
        () => undefined,
      );
      return run;
    },
  };
  const sandbox = new CrabboxSandbox(
    ctx as unknown as DurableObjectState,
    {} as ConstructorParameters<typeof CrabboxSandbox>[1],
  );
  return { sandbox, storage, container };
}

export type CapturedInternalRequest = {
  names: string[];
  requests: Request[];
};

export function envWithCapture(
  capture: CapturedInternalRequest,
  sandbox?: Harness["sandbox"],
): Parameters<typeof worker.fetch>[1] {
  return {
    CRABBOX_RUNNER_TOKEN: "runner-token",
    CrabboxSandbox: {
      idFromName(name: string) {
        capture.names.push(name);
        return name;
      },
      get() {
        return {
          async fetch(request: Request): Promise<Response> {
            capture.requests.push(request);
            if (sandbox) return sandbox.fetch(request);
            return Response.json({ ok: true });
          },
        };
      },
    },
  } as unknown as Parameters<typeof worker.fetch>[1];
}

export function crabboxRequest(path: string, body?: Record<string, unknown>): Request {
  return new Request(`http://crabbox.internal${path}`, {
    method: body === undefined ? "GET" : "POST",
    body: body === undefined ? undefined : JSON.stringify(body),
  });
}

export function createLease(
  sandbox: InstanceType<typeof CrabboxSandbox>,
  body: Record<string, unknown> = {},
): Promise<Response> {
  return sandbox.fetch(
    crabboxRequest("/__crabbox/create", { id: "cbx_test", workdir: "/workspace/repo", ...body }),
  );
}

export function execLease(
  sandbox: InstanceType<typeof CrabboxSandbox>,
  body: Record<string, unknown> = {},
): Promise<Response> {
  return sandbox.fetch(
    crabboxRequest("/__crabbox/exec-stream", {
      command: "echo hi",
      cwd: "/workspace/repo",
      ...body,
    }),
  );
}

export function uploadLease(sandbox: InstanceType<typeof CrabboxSandbox>, body = "payload") {
  return sandbox.fetch(
    new Request("http://crabbox.internal/__crabbox/files?path=/workspace/repo/archive.tgz", {
      method: "POST",
      body,
    }),
  );
}

export async function events(response: Response): Promise<Array<Record<string, unknown>>> {
  const text = await response.text();
  return text
    .split("\n")
    .filter(Boolean)
    .map((line) => JSON.parse(line) as Record<string, unknown>);
}

// vi.waitFor advances faked Date between attempts, which skews lease timestamps.
export async function eventually(check: () => Promise<void>): Promise<void> {
  const deadline = performance.now() + 2_000;
  for (;;) {
    try {
      // oxlint-disable-next-line eslint/no-await-in-loop -- polling until the check passes.
      await check();
      return;
    } catch (error) {
      if (performance.now() > deadline) throw error;
    }
    // oxlint-disable-next-line eslint/no-await-in-loop -- see above.
    await new Promise((resolve) => setTimeout(resolve, 5));
  }
}

export function deferred<T>(): {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (error: Error) => void;
} {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((next, fail) => {
    resolve = next;
    reject = fail;
  });
  return { promise, resolve, reject };
}

export async function activeExecutions(storage: MemoryStorage): Promise<number | undefined> {
  const meta = await storage.get<{ activeExecutions?: number }>("crabbox:lease");
  return meta?.activeExecutions;
}

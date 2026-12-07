import assert from "node:assert/strict";
import { mkdtemp, readFile, writeFile, rm, mkdir, cp, stat } from "node:fs/promises";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { pathToFileURL } from "node:url";
import test from "node:test";
import {
  repoRoot, loadSources, generateSources, validateArtifacts, validateCatalog, main,
  fragmentTokens, psQuote, shellQuote, imageFields,
} from "./generate-bootstrap.mjs";

const sources = await loadSources();
const fixtures = JSON.parse(await readFile(resolve(repoRoot, "testdata/bootstrap/fixtures.json"), "utf8"));
const artifactDocument = JSON.parse(await readFile(resolve(repoRoot, "recipes/bootstrap/v1/artifacts.json"), "utf8"));
// The CLI flag supports the repository's Node 22.12 floor; the programmatic
// stripTypeScriptTypes API was added later. Cache synthetic calls to keep proof cheap.
const typeScriptResults = new Map();
function evaluateTypeScript(path, name, args = []) {
  const request = JSON.stringify({ name, args });
  const key = path + request;
  if (!typeScriptResults.has(key)) {
    const program = `const module = await import(process.argv[1]);
const {name,args} = JSON.parse(process.argv[2]);
const value = name ? module[name] : module;
console.log(JSON.stringify(typeof value === "function" ? value(...args) : value));`;
    typeScriptResults.set(key, JSON.parse(run(process.execPath, ["--experimental-strip-types", "--input-type=module", "-e", program, pathToFileURL(resolve(repoRoot, path)).href, request])));
  }
  return typeScriptResults.get(key);
}
const sharedFunctions = new Set(sources.fragments.map((fragment) => "shared" + fragment.name[0].toUpperCase() + fragment.name.slice(1)));
const shared = new Proxy({}, {
  get(_target, name) {
    return sharedFunctions.has(name)
      ? (...args) => evaluateTypeScript("worker/src/bootstrap.generated.ts", name, args)
      : evaluateTypeScript("worker/src/bootstrap.generated.ts", name);
  },
});
const hasPowerShell = spawnSync("pwsh", ["-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()"], { encoding: "utf8" }).status === 0;
const nameFor = (name) => "shared" + name[0].toUpperCase() + name.slice(1);
function parameters(fixture) {
  return { cssStyle: "coordinator", roots: [fixture.workRoot, "/var/cache/crabbox"], ...fixture, version: sources.constants.defaultTailscaleVersion, amd64SHA: sources.constants.defaultTailscaleAMD64SHA256, arm64SHA: sources.constants.defaultTailscaleARM64SHA256 };
}
function render(fragment, fixture) {
  const values = parameters(fixture);
  return shared[nameFor(fragment.name)](...Object.keys(fragment.parameters).map((name) => values[name]));
}
async function temporary(t) {
  const directory = await mkdtemp(join(tmpdir(), "crabbox-bootstrap-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  return directory;
}
function run(command, args, options = {}) {
  const result = spawnSync(command, args, { encoding: "utf8", timeout: 60000, maxBuffer: 16 * 1024 * 1024, ...options });
  assert.equal(result.status, 0, result.stderr || result.stdout || String(result.error));
  return result.stdout;
}
function isolatedLinuxBootstrapStart(directory, logout = join(directory, "absent-logout")) {
  let script = shared.sharedLinuxBootstrapStart();
  for (const [path, fixture] of [
    ["/etc/skel/.bash_logout /root/.bash_logout /home/*/.bash_logout", logout],
    ["/home/*/.crabbox-runtime-cache", join(directory, "absent-cache")],
  ]) {
    assert.ok(script.includes(path), path);
    script = script.replace(path, shellQuote(fixture));
  }
  return script;
}

test("generation is reproducible and every checked-in output is current", async () => {
  const first = generateSources(sources);
  assert.deepEqual(generateSources(await loadSources()), first);
  for (const [path, source] of first) assert.equal(await readFile(resolve(repoRoot, path), "utf8"), source, path);
});

test("early bootstrap quiesces scheduled APT on every boot without stopping package services", async (t) => {
  const script = isolatedLinuxBootstrapStart(await temporary(t));
  const disable = "systemctl disable --now --no-block apt-daily.timer apt-daily-upgrade.timer";
  const mask = "systemctl mask apt-daily.service apt-daily-upgrade.service";
  assert.ok(script.includes(disable));
  assert.ok(script.includes(mask));
  assert.ok(script.indexOf(mask) < script.indexOf("cloud-init-per instance"));
  assert.doesNotMatch(script, /mask[^\n]*--now|systemctl (?:stop|kill)[^\n]*apt-daily.*service|mask[^\n]*unattended-upgrades\.service/);
  for (const shell of ["bash", "sh"]) {
    run(shell, ["-n"], { input: script });
    const directory = await temporary(t);
    const log = join(directory, "calls");
    // cloud-init-per has already run on a resumed instance. The guard must still run.
    await writeFile(join(directory, "cloud-init-per"), "#!/bin/sh\nexit 0\n", { mode: 0o755 });
    const prelude = `systemctl() { printf '%s\\n' "$*" >>${shellQuote(log)}; return "\${SYSTEMCTL_RESULT:-0}"; }\n`;
    for (const result of ["0", "1"]) {
      await writeFile(log, "");
      run(shell, ["-euc", prelude + script], { env: { ...process.env, PATH: directory + ":" + process.env.PATH, SYSTEMCTL_RESULT: result } });
      assert.equal(await readFile(log, "utf8"), disable.slice("systemctl ".length) + "\n" + mask.slice("systemctl ".length) + "\n");
    }
    // An image without systemctl must also reach the instance bootstrap.
    run(`/bin/${shell}`, ["-euc", script], { env: { PATH: directory } });
  }
});

test("managed login logout preserves non-interactive command status and custom hooks", { skip: process.platform !== "linux" }, async (t) => {
  const directory = await temporary(t);
  const home = join(directory, "home");
  await mkdir(home);
  const logout = join(home, ".bash_logout");
  const hook = `if [ "$SHLVL" = 1 ]; then
    [ -x /usr/bin/clear_console ] && /usr/bin/clear_console -q
fi
`;
  await writeFile(logout, hook);
  await writeFile(join(directory, "cloud-init-per"), "#!/bin/sh\nexit 0\n", { mode: 0o755 });
  const script = isolatedLinuxBootstrapStart(directory, logout);
  const env = { ...process.env, HOME: home, SHLVL: "0", PATH: directory + ":" + process.env.PATH };
  run("bash", ["-euc", "systemctl() { :; };\n" + script], { env });
  const patched = await readFile(logout, "utf8");
  const patchedInode = (await stat(logout)).ino;
  run("bash", ["-euc", "systemctl() { :; };\n" + script], { env });
  assert.equal(await readFile(logout, "utf8"), patched);
  assert.equal((await stat(logout)).ino, patchedInode);
  const clearConsole = join(directory, "clear-console");
  await writeFile(clearConsole, "#!/bin/sh\nprintf 'CLEAR_CONSOLE_INVOKED\\n' >&2\nexit 1\n", { mode: 0o755 });
  const executable = patched.replaceAll("/usr/bin/clear_console", shellQuote(clearConsole));
  await writeFile(logout, executable);
  for (const status of [0, 23]) {
    const result = spawnSync("bash", ["--noprofile", "--login", "-exc", `exit ${status}`], { env, encoding: "utf8" });
    assert.equal(result.status, status, result.stderr);
    assert.doesNotMatch(result.stderr, /CLEAR_CONSOLE_INVOKED/);
  }
  const customHook = "exit 37\n";
  await writeFile(logout, customHook);
  const customInode = (await stat(logout)).ino;
  run("bash", ["-euc", "systemctl() { :; };\n" + script], { env });
  assert.equal(await readFile(logout, "utf8"), customHook);
  assert.equal((await stat(logout)).ino, customInode);
  const custom = spawnSync("bash", ["--noprofile", "--login", "-ec", "exit 0"], { env, encoding: "utf8" });
  assert.equal(custom.status, 37, custom.stderr);
});

test("explicit package installs wait for an active scheduled transaction outside bootcmd", async (t) => {
  const directory = await temporary(t);
  const counter = join(directory, "counter");
  await writeFile(join(directory, "apt-get"), `#!/bin/sh\n[ "$(cat ${shellQuote(counter)})" -eq 3 ]\n`, { mode: 0o755 });
  const script = shared.sharedLinuxBootstrapPrelude();
  assert.ok(!shared.sharedLinuxBootstrapStart().includes("systemctl show"));
  for (const shell of ["bash", "sh"]) {
    run(shell, ["-n"], { input: script });
    await writeFile(counter, "0");
    const fixture = `systemctl() {
  count=$(cat ${shellQuote(counter)})
  count=$((count + 1))
  printf '%s' "$count" >${shellQuote(counter)}
  case "$count" in 1) echo activating;; 2) echo deactivating;; *) echo inactive;; esac
}
sleep() { :; }
`;
    const env = { ...process.env, PATH: directory + ":" + process.env.PATH };
    run(shell, ["-euc", fixture + script + "\nretry apt-get update\nretry apt-get install -y jq"], { env });
    assert.equal(await readFile(counter, "utf8"), "3");
    // Missing units/non-systemd must not break an explicit package install.
    run(shell, ["-euc", "systemctl() { return 1; };\n" + script + "\nretry apt-get install -y jq"], { env });
  }
});

test("bootstrap package hooks cannot restart cloud-init, even with inherited automatic mode", async (t) => {
  const directory = await temporary(t);
  await writeFile(join(directory, "apt-get"), `#!/bin/sh
if [ "$1" = install ]; then
  # Model needrestart's APT hook: Ubuntu defaults to automatic restarts.
  if [ "\${NEEDRESTART_MODE:-a}" != l ]; then
    echo 'cloud-init-main.service restarted' >&2
    exit 1
  fi
  echo 'pending service restarts reported'
fi
`, { mode: 0o755 });
  for (const inherited of ["", "a"]) {
    const output = run("bash", ["-euc", shared.sharedLinuxBootstrapPrelude() + "\napt-get install -y jq"], {
      env: { ...process.env, PATH: directory + ":" + process.env.PATH, NEEDRESTART_MODE: inherited },
    });
    assert.match(output, /pending service restarts reported/);
  }
});

test("artifact and catalog schemas reject malformed or ambiguous data", () => {
  for (const mutate of [
    (d) => { d.artifacts.extra = {}; },
    (d) => { d.artifacts.openSSHWin64Zip.SHA256 = "not-a-digest"; },
    (d) => { d.artifacts.openSSHWin64Zip.URL = "http://example.com/file"; },
    (d) => { d.artifacts.openSSHWin64Zip.URL = "https://user:secret@example.com/file"; },
    (d) => { d.artifacts.wslTruffleHog.Version = "1.2.3'; run"; },
    (d) => { d.artifacts.defaultCodeServer.ARM64SHA256 = 42; },
  ]) {
    const document = structuredClone(artifactDocument); mutate(document);
    assert.throws(() => validateArtifacts(document));
  }
  for (const mutate of [
    (d) => { d.default = "missing"; },
    (d) => { d.images.push(d.images[0]); },
    (d) => { d.images[0].typo = "bad"; },
    (d) => { d.images[0].AppleVMSHA256 = "0"; },
    (d) => { d.images[0].ContainerName = "ubuntu:26.04"; },
    (d) => { d.images[0].ContainerName = "docker.io/library/ubuntu@sha256:missing"; },
    (d) => { d.images[0].ContainerName = `docker.io/library/ubuntu:26.04@sha256:${"a".repeat(64)}`; },
    (d) => { d.images[0].ContainerName = `ubuntu@sha256:${"a".repeat(64)}`; },
    (d) => { d.supported = [d.default, d.default]; },
    (d) => { d.aliases.test = "missing"; },
    (d) => { d.aliases[d.default] = d.default; },
    (d) => { d.images.find((image) => image.Target === "windows").Provider = "azure"; },
    (d) => { d.images.find((image) => image.Target === "windows").ContainerName = d.images[0].ContainerName; },
    (d) => { d.images.find((image) => image.Target === "windows").AWSName = ""; },

  ]) {
    const document = structuredClone(sources.catalog); mutate(document);
    assert.throws(() => validateCatalog(document));
  }
  for (const source of ["{{unknown}}", "{{raw:openSSHWin64ZipURL}}", "{{sh:unknown}}", "{{broken", "broken}}"])
    assert.throws(() => fragmentTokens({ name: "test", source, parameters: {} }, sources.constants));
  assert.throws(() => fragmentTokens({ name: "test", source: "", parameters: { user: "sh-string" } }, sources.constants));
});

test("literal fragments preserve shell braces without relaxing templates", async () => {
  assert.equal(shared.sharedGnomeDesktopTheme(), await readFile(resolve(repoRoot, "recipes/bootstrap/v1/gnomeDesktopTheme.sh"), "utf8"));
  const source = '${1:-${CRABBOX_DESKTOP_THEME:-}} {{sh:defaultTailscaleVersion}} {{broken';
  const fragment = { name: "theme", source, parameters: {}, literal: true };
  assert.deepEqual(fragmentTokens(fragment, sources.constants), [{ literal: source }]);
  const { literal, ...template } = fragment;
  assert.throws(() => fragmentTokens(template, sources.constants), /malformed placeholder/);
  for (const literal of [false, null, "true", 1, undefined]) {
    assert.throws(() => fragmentTokens({ ...fragment, literal }, sources.constants), /literal fragments/);
  }
  assert.throws(() => fragmentTokens({ ...fragment, parameters: { user: "sh-string" } }, sources.constants), /no parameters/);
});

test("compiled Go and TypeScript agree exactly for every shared fragment and fixture", async (t) => {
  const directory = await temporary(t);
  const expected = {};
  const entries = [];
  for (const fixture of fixtures) {
    const values = parameters(fixture);
    for (const fragment of sources.fragments) {
      const key = `${fixture.name}/${fragment.name}`;
      expected[key] = render(fragment, fixture);
      const args = Object.entries(fragment.parameters).map(([name, type]) => type.endsWith("strings") ? `[]string{${values[name].map(JSON.stringify).join(",")}}` : JSON.stringify(values[name]));
      entries.push(`${JSON.stringify(key)}: ${nameFor(fragment.name)}(${args.join(", ")}),`);
    }
  }
  const constants = Object.keys(sources.constants).map((name) => `${JSON.stringify(name)}:${name},`);
  await writeFile(join(directory, "bootstrap.go"), (await readFile(resolve(repoRoot, "internal/cli/bootstrap_generated.go"), "utf8")).replace("package cli", "package main"));
  await writeFile(join(directory, "quote.go"), (await readFile(resolve(repoRoot, "internal/cli/powershell_quote.go"), "utf8")).replace("package cli", "package main"));
  await writeFile(join(directory, "catalog.go"), (await readFile(resolve(repoRoot, "internal/cli/os_image.go"), "utf8")).replace("package cli", "package main"));
  await writeFile(join(directory, "main.go"), `package main\nimport("encoding/json";"os")\nfunc main(){json.NewEncoder(os.Stdout).Encode(map[string]any{"fragments":map[string]string{${entries.join("\n")}},"constants":map[string]string{${constants.join("\n")}},"images":osImageSpecs,"aliases":osImageAliases,"default":defaultOSImage})}\n`);
  const actual = JSON.parse(run("go", ["run", join(directory, "main.go"), join(directory, "bootstrap.go"), join(directory, "catalog.go"), join(directory, "quote.go")]));
  for (const [key, value] of Object.entries(expected)) assert.ok(actual.fragments[key] === value, `fragment differs: ${key}`);
  assert.deepEqual(actual.constants, sources.constants);
  for (const name of Object.keys(sources.constants)) assert.equal(shared[name], sources.constants[name]);
  const catalog = evaluateTypeScript("worker/src/os-image.generated.ts", "");
  assert.equal(actual.default, catalog.defaultOSImage);
  assert.deepEqual(actual.aliases, catalog.osImageAliases);
  assert.deepEqual(Object.fromEntries(Object.entries(actual.images).map(([name, spec]) => [name, Object.fromEntries(Object.entries(spec).map(([field, value]) => [imageFields[field], value]))])), catalog.osImageSpecs);
});

test("shell and PowerShell literals preserve quoting-sensitive data without evaluation", async (t) => {
  const directory = await temporary(t);
  for (const value of ["alice's $HOME `id` \\\" 🦀", "line\nREADY\nprintf injected\r", "", "{{user}} ${value}", "‘’‚‛“”„", "a’;throw 'injected';‘", "\n'@\n\"@\n"]) {
    assert.equal(run("bash", ["-c", `printf '%s' ${shellQuote(value)}`]), value);
    const header = shared.sharedWindowsHeader(value, value, value, [value]);
    const assignments = header.slice(header.indexOf("$user ="), header.indexOf('$base ='));
    if (hasPowerShell) {
      const output = run("pwsh", ["-NoProfile", "-NonInteractive", "-Command", `${assignments}\nConvertTo-Json -Compress @($user, $publicKey, $workRoot, $sshPorts[0])`]);
      assert.deepEqual(JSON.parse(output), [value, value, value, value]);
    }
  }
  for (const fixture of fixtures) {
    for (const fragment of sources.fragments.filter((f) => f.file.endsWith(".sh"))) {
      const file = join(directory, "syntax.sh");
      await writeFile(file, render(fragment, fixture));
      run("bash", ["-n", file]);
    }
  }
});

test("optional Linux packages reuse installed capabilities and preserve failures", { skip: process.platform === "win32" }, async (t) => {
  const fixture = await readFile(resolve(repoRoot, "testdata/bootstrap/installed-browser-fixture.sh"), "utf8");
  const packages = "tigervnc-standalone-server xfce4-session";
  const installCalls = `apt-get -o APT::Update::Error-Mode=any -o Acquire::Retries=2 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 -o Acquire::Languages=none -o Acquire::IndexTargets::deb::DEP-11::DefaultEnabled=false -o Acquire::IndexTargets::deb::CNF::DefaultEnabled=false update\napt-get -o Acquire::Retries=2 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 install -y --no-install-recommends ${packages}\n`;
  for (const entry of [
    { name: "desktop installed", command: `crabbox_install_packages ${packages}`, env: {}, code: 0, calls: "" },
    { name: "installed package held", command: `crabbox_install_packages ${packages}`, env: { HELD_PACKAGE: "xfce4-session" }, code: 0, calls: "" },
    { name: "desktop package missing", command: `crabbox_install_packages ${packages}`, env: { MISSING_PACKAGE: "xfce4-session", INSTALL_ALLOWED: "1" }, code: 0, calls: installCalls },
    { name: "desktop install fails", command: `crabbox_install_packages ${packages}`, env: { MISSING_PACKAGE: "xfce4-session", INSTALL_ALLOWED: "1", INSTALL_FAIL: "1" }, code: 47, calls: installCalls.repeat(3) },
    { name: "Chrome works", command: "crabbox_existing_browser", env: {}, code: 0, browser: "google-chrome", calls: "" },
    { name: "Chromium works", command: "crabbox_existing_browser", env: { BROWSER_PACKAGE: "chromium" }, code: 0, browser: "chromium", calls: "" },
    { name: "browser package missing", command: "crabbox_existing_browser", env: { MISSING_PACKAGE: "google-chrome-stable" }, code: 1, calls: "" },
    { name: "browser package unconfigured", command: "crabbox_existing_browser", env: { BROKEN_PACKAGE: "google-chrome-stable" }, code: 1, calls: "" },
    { name: "browser executable broken", command: "crabbox_existing_browser", env: { BROWSER_BROKEN: "1" }, code: 1, calls: "" },
  ]) {
    await t.test(entry.name, async (t) => {
      const directory = await temporary(t);
      const log = join(directory, "calls");
      const result = spawnSync("bash", ["-c", fixture + "\n" + shared.sharedLinuxOptionalPackages() + "\n" + entry.command], {
        env: { PATH: "/usr/bin:/bin", FIXTURE_BIN: join(directory, "bin"), FIXTURE_LOG: log, ...entry.env }, encoding: "utf8", timeout: 5000,
      });
      assert.equal(result.status, entry.code, result.stderr || String(result.error));
      if (entry.browser) assert.equal(result.stdout.trim(), join(directory, "bin", entry.browser));
      const calls = await readFile(log, "utf8").catch(error => { if (error.code === "ENOENT") return ""; throw error; });
      assert.equal(calls, entry.calls);
    });
  }
});

test("macOS bootstrap installs and reuses its account password without logging it", async (t) => {
  for (const traced of [false, true]) {
    await t.test(traced ? "caller enables xtrace" : "normal caller", async (t) => {
      const directory = await temporary(t);
      const bin = join(directory, "bin"), home = join(directory, "home");
      const work = join(directory, "work"), state = join(directory, "state");
      await Promise.all([bin, home, work, state, join(home, ".ssh")].map((path) => mkdir(path, { recursive: true })));
      const passwordPath = join(state, "vnc.password"), installedPath = join(state, "installed");
      const readyCalls = join(state, "ready-calls");
      // Execute the complete generated script with task-local paths and inert OS commands.
      let script = shared.sharedMacOS("fixture", "ssh-ed25519 fixture", work, ["2222", "22"]);
      script = script.replaceAll("/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", `${bin}:/usr/bin:/bin`);
      for (const [original, local] of [
        ["/var/db/crabbox", state], ["/etc/ssh/sshd_config", join(state, "sshd_config")],
        ["/usr/sbin/sshd", join(bin, "sshd")], ["/usr/local/bin/crabbox-ready", join(bin, "crabbox-ready")],
      ]) script = script.replaceAll(original, local);
      for (const command of ["sshd", "rsync", "curl", "node", "npm", "nc"]) {
        await writeFile(join(bin, command), `#!/bin/bash\nprintf '%s\\n' ${shellQuote(command)} >>${shellQuote(readyCalls)}\n`, { mode: 0o755 });
      }
      const receivePassword = `const fs = require("node:fs");
if ((fs.statSync(process.argv[1]).mode & 0o777) !== 0o600) process.exit(72);
process.stdout.write(fs.readFileSync(0));`;
      const prelude = `
umask 022
id() { return 0; }
install() { return 0; }
chown() { return 0; }
systemsetup() { return 0; }
launchctl() { return 0; }
dscl() {
  case "$2" in
    -read) printf 'NFSHomeDirectory: %s\\n' ${shellQuote(home)} ;;
    -passwd)
      [ "$#" -eq 3 ] || return 71
      ${shellQuote(process.execPath)} -e ${shellQuote(receivePassword)} ${shellQuote(passwordPath)} >>${shellQuote(installedPath)} ;;
    *) return 1 ;;
  esac
}
`;
      const invoke = () => spawnSync("bash", [...(traced ? ["-x"] : []), "-c", prelude + script], {
        encoding: "utf8", timeout: 60000, env: { PATH: `${bin}:/usr/bin:/bin` },
      });
      const first = invoke();
      assert.equal(first.status, 0, "synthetic bootstrap must complete");
      const password = (await readFile(passwordPath, "utf8")).trim();
      assert.match(password, /^[A-Za-z0-9]{16}$/u);
      assert.equal(await readFile(installedPath, "utf8"), password + "\n");
      assert.equal((await stat(passwordPath)).mode & 0o777, 0o600);
      assert.match(await readFile(readyCalls, "utf8"), /rsync\ncurl\nnode\nnpm\nnc\nnc\n$/u);
      const second = invoke();
      assert.equal(second.status, 0, "bootstrap must reuse the existing password");
      assert.equal(await readFile(passwordPath, "utf8"), password + "\n");
      assert.equal(await readFile(installedPath, "utf8"), password + "\n");
      for (const result of [first, second]) {
        assert.equal(result.stdout.includes(password), false, "bootstrap stdout must not contain its password");
        assert.equal(result.stderr.includes(password), false, "bootstrap stderr must not contain its password");
      }
      await writeFile(join(bin, "sshd"), "#!/bin/bash\necho 'synthetic sshd failure' >&2\nexit 9\n");
      const failed = invoke();
      assert.equal(failed.status, 9, "bootstrap must still stop on command failure");
      assert.match(failed.stderr, /synthetic sshd failure/u);
    });
  }
});

test("OpenSSH resolver prefers installed, then system, then PATH and fails when missing", async (t) => {
  if (!hasPowerShell) {
    t.skip("PowerShell unavailable; static and cross-runtime checks still run"); return;
  }
  const directory = await temporary(t);
  const installed = join(directory, "Program Files", "OpenSSH");
  const system = join(directory, "System32", "OpenSSH");
  await mkdir(installed, { recursive: true }); await mkdir(system, { recursive: true });
  const header = shared.sharedWindowsHeader("fixture", "fixture", "fixture", []);
  const resolver = header.slice(header.indexOf("function Resolve-CrabboxOpenSSHCommand"), header.indexOf("$user ="));
  const executable = "crabbox-fixture-keygen";
  const installPath = join(installed, executable), systemPath = join(system, executable);
  const prelude = `$ErrorActionPreference='Stop'\n${resolver}\n$openSSHInstallRoot=${psQuote(installed)}\n$openSSHSystemRoot=${psQuote(system)}\n`;
  await writeFile(installPath, ""); await writeFile(systemPath, "");
  const resolveCommand = () => run("pwsh", ["-NoProfile", "-NonInteractive", "-Command", prelude + `Resolve-CrabboxOpenSSHCommand ${psQuote(executable)}`]).trim();
  assert.equal(resolveCommand(), installPath);
  await rm(installPath); assert.equal(resolveCommand(), systemPath);
  await rm(systemPath);
  // The last fallback uses actual Get-Command resolution, without installing a service.
  const pathCommand = process.platform === "win32" ? "cmd.exe" : "sh";
  const fallback = run("pwsh", ["-NoProfile", "-NonInteractive", "-Command", prelude + `$expected=(Get-Command ${psQuote(pathCommand)}).Source; $actual=Resolve-CrabboxOpenSSHCommand ${psQuote(pathCommand)}; if ($actual -ne $expected) {throw 'PATH mismatch'}; $actual`]);
  assert.ok(fallback.trim());
  const missing = spawnSync("pwsh", ["-NoProfile", "-NonInteractive", "-Command", prelude + `Resolve-CrabboxOpenSSHCommand ${psQuote(executable)}`], { encoding: "utf8" });
  assert.notEqual(missing.status, 0); assert.match(missing.stderr, /was not found/u);
  const body = shared.sharedWindowsCore();
  assert.match(body, /\$sshKeygen = Resolve-CrabboxOpenSSHCommand "ssh-keygen.exe"/u);
  assert.match(body, /& \$sshKeygen -A/u);
  assert.match(body, /Start-Process -FilePath \$sshKeygen/u);
  assert.doesNotMatch(body, /Program Files\\OpenSSH\\ssh-keygen.exe/u);
});

test("pinned Linux installers choose the architecture digest and reject unsupported or missing pins", () => {
  for (const [label, source, prefix, amd64, arm64] of [
    ["code-server", shared.sharedCodeServerInstall(), "CS", sources.constants.defaultCodeServerAMD64SHA256, sources.constants.defaultCodeServerARM64SHA256],
    ["Tailscale", shared.sharedTailscalePinnedInstall("1.98.4", "amd-pin", "arm-pin"), "TS", "amd-pin", "arm-pin"],
  ]) {
    const selection = source.slice(0, source.indexOf(`${prefix}_INSTALL_DIR=`));
    for (const [architecture, expectedArch, expectedDigest] of [["x86_64", "amd64", amd64], ["aarch64", "arm64", arm64], ["arm64", "arm64", arm64]]) {
      assert.equal(run("bash", ["-c", `set -eu\nuname() { printf '%s' ${shellQuote(architecture)}; }\n${selection}\nprintf '%s %s' "$${prefix}_ARCH" "$${prefix}_SHA256"`]), `${expectedArch} ${expectedDigest}`, label);
    }
    const unsupported = spawnSync("bash", ["-c", `set -eu\nuname() { printf ppc64; }\n${selection}`], { encoding: "utf8" });
    assert.equal(unsupported.status, 3); assert.match(unsupported.stderr, /unsupported .* architecture/u);
  }
  const emptyPin = shared.sharedTailscalePinnedInstall("1.98.4", "", "");
  const missing = spawnSync("bash", ["-c", `set -eu\nuname() { printf x86_64; }\n${emptyPin}`], { encoding: "utf8" });
  assert.equal(missing.status, 3); assert.match(missing.stderr, /missing Tailscale checksum/u);
});

test("pinned download arguments are not evaluated as another shell program", () => {
  const version = '1.2.3"; printf INJECTED; # $(printf INJECTED)';
  const source = shared.sharedTailscalePinnedInstall(version, "checksum", "checksum");
  const end = source.indexOf("    printf '%s  %s");
  const command = `set -eu\nuname() { printf x86_64; }\nretry() { printf '%s\\n' "$@"; exit; }\n` + source.slice(0, end);
  const args = run("bash", ["-c", command]).trimEnd().split("\n");
  assert.equal(args[0], "curl");
  assert.equal(args.at(-1), `https://pkgs.tailscale.com/stable/tailscale_${version}_amd64.tgz`);
});

test("PowerShell fragments parse and download verification fails closed before extraction", async (t) => {
  if (!hasPowerShell) {
    t.skip("PowerShell unavailable"); return;
  }
  const directory = await temporary(t);
  const files = [];
  for (const fragment of sources.fragments.filter((f) => f.file.endsWith(".ps1"))) {
    const file = join(directory, fragment.name + ".ps1");
    await writeFile(file, render(fragment, fixtures.find((f) => f.name === "windows-quotes")));
    files.push(file);
  }
  const program = `$ErrorActionPreference='Stop'\nforeach ($file in @(${files.map(psQuote).join(",")})) { $tokens=$null; $errors=$null; [void][System.Management.Automation.Language.Parser]::ParseFile($file,[ref]$tokens,[ref]$errors); if ($errors.Count) { throw ($errors | Out-String) } }`;
  run("pwsh", ["-NoProfile", "-NonInteractive", "-Command", program]);
  const artifact = join(directory, "download.zip"); await writeFile(artifact, "fixture");
  const header = shared.sharedWindowsHeader("fixture", "fixture", "fixture", []);
  const assertion = header.slice(header.indexOf("function Assert-CrabboxFileSHA256"), header.indexOf("function New-CrabboxPassword"));
  run("pwsh", ["-NoProfile", "-NonInteractive", "-Command", `$ErrorActionPreference='Stop'\n${assertion}\n$path=${psQuote(artifact)}\nAssert-CrabboxFileSHA256 $path (Get-FileHash $path).Hash\ntry { Assert-CrabboxFileSHA256 $path ${psQuote("0".repeat(64))}; throw 'accepted wrong checksum' } catch { if ($_ -notmatch 'SHA-256 mismatch') {throw} }; if (Test-Path $path) {throw 'corrupt artifact retained'}`]);
  await assert.rejects(readFile(artifact), { code: "ENOENT" });
});

test("check detects missing and stale outputs without rewriting, and regeneration repairs them", async (t) => {
  const directory = await temporary(t);
  await cp(resolve(repoRoot, "recipes"), join(directory, "recipes"), { recursive: true });
  await mkdir(join(directory, "scripts"), { recursive: true });
  for (const name of ["install-linux-developer-tools.sh", "start-windows-detached-process.ps1"]) {
    await cp(resolve(repoRoot, "scripts", name), join(directory, "scripts", name));
  }
  await mkdir(join(directory, "internal/cli"), { recursive: true });
  await mkdir(join(directory, "worker/src"), { recursive: true });
  await mkdir(join(directory, "scripts"), { recursive: true });
  await assert.rejects(main(["--check"], directory), /is stale/u);
  await main([], directory);
  await main(["--check"], directory);
  const stale = join(directory, "worker/src/bootstrap.generated.ts");
  await writeFile(stale, "stale fixture\n");
  await assert.rejects(main(["--check"], directory), /is stale/u);
  assert.equal(await readFile(stale, "utf8"), "stale fixture\n");
  await main([], directory);
  await main(["--check"], directory);
  await main([], directory);
  await main(["--check"], directory);
});

test("generated catalog preserves the shipped Apple VM source-verifier contract", () => {
  run("go", ["test", "./scripts/apple-vm-image-source", "-run", "^TestExtractCurrentRealSource$", "-count=1"], { cwd: repoRoot });
});

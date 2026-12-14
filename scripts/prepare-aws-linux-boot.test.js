import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmod, mkdtemp, readFile, rm, stat, symlink, writeFile } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import test from "node:test";

const script = path.join(import.meta.dirname, "prepare-aws-linux-boot.sh");

function configure(binary, commands, units) {
  return spawnSync("bash", [
    "-c", 'source "$1"; configure_dhcp_discovery "$2" "$3" "$4"', "_", script, binary, commands, units,
  ], { encoding: "utf8" });
}

test("cloud-init DHCP wrapper preserves arguments and exit status without modifying vendor files", async (t) => {
  const root = await mkdtemp(path.join(os.tmpdir(), "crabbox-boot-dhcp-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const binary = path.join(root, "vendor dhcpcd");
  const config = path.join(root, "dhcpcd.conf");
  const commands = path.join(root, "cloud-init commands");
  const units = path.join(root, "units");
  const original = "# vendor policy\nhostname\ninterface eth0\n  metric 100\n";
  await writeFile(config, original, { mode: 0o640 });
  await writeFile(binary, '#!/bin/bash\nprintf "%s\\n" "$@"\nexit 37\n');
  await chmod(binary, 0o755);
  const before = await readFile(binary, "utf8");
  assert.equal(configure(binary, commands, units).status, 0);
  assert.equal(configure(binary, commands, units).status, 0);
  const wrapper = path.join(commands, "dhcpcd");
  const args = ["--ipv4only", "--script=/bin/true", "eth0; $(false)"];
  const result = spawnSync(wrapper, args, { encoding: "utf8" });
  assert.equal(result.status, 37, result.stderr);
  assert.deepEqual(result.stdout.trimEnd().split("\n"), ["--nodelay", ...args]);
  assert.equal((await stat(wrapper)).mode & 0o777, 0o755);
  assert.equal(await readFile(binary, "utf8"), before);
  assert.equal(await readFile(config, "utf8"), original);
  assert.equal((await stat(config)).mode & 0o777, 0o640);
  for (const unit of ["cloud-init-main", "cloud-init-local", "cloud-init-network", "cloud-init"]) {
    const dropin = await readFile(path.join(units, `${unit}.service.d/10-crabbox-dhcp.conf`), "utf8");
    assert.equal(dropin, `[Service]\nEnvironment="PATH=${commands}:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"\n`);
  }
});

test("cloud-init DHCP preparation refuses a symlinked command directory", async (t) => {
  const root = await mkdtemp(path.join(os.tmpdir(), "crabbox-boot-dhcp-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const link = path.join(root, "commands");
  await symlink(root, link);
  assert.notEqual(configure("/usr/sbin/dhcpcd", link, path.join(root, "units")).status, 0);
  await assert.rejects(stat(path.join(root, "dhcpcd")), { code: "ENOENT" });
});

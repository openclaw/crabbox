import { spawnSync } from "node:child_process";
import { mkdtempSync, writeFileSync, symlinkSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { describe, expect, it } from "vitest";

import {
  awsRunInstancesUserData,
  awsUserData,
  azureWindowsBootstrapPowerShell,
  cloudInit,
  windowsBootstrapPowerShell,
} from "../src/bootstrap";
import {
  psQuote,
  sharedLinuxBootstrapPrelude,
  sharedGnomeDesktopTheme,
  sharedWindowsRuntime,
  sharedWindowsRuntimeGate,
  sharedWindowsCore,
  sharedWindowsNativePrelude,
  sharedWslTruffleHogInstall,
  windowsVCRuntimeX64URL,
  windowsVCRuntimeX64SHA256,
  windowsVCRuntimeARM64URL,
  windowsVCRuntimeARM64SHA256,
} from "../src/bootstrap.generated";
import { leaseConfig, type LeaseConfig } from "../src/config";
import { linuxMinimalReadinessBootstrap } from "../src/linux-readiness.generated";

function expectRuntimeBeforeCore(script: string) {
  let previousEnd = -1;
  for (const fragment of [
    sharedWindowsRuntime(),
    sharedWindowsRuntimeGate(),
    sharedWindowsCore(),
  ]) {
    const index = script.indexOf(fragment);
    expect(index).toBeGreaterThanOrEqual(0);
    expect(index).toBeGreaterThanOrEqual(previousEnd);
    expect(script.split(fragment)).toHaveLength(2);
    previousEnd = index + fragment.length;
  }
  expect(script.split("function Ensure-CrabboxWindowsRuntime {")).toHaveLength(2);
  expect(script.split("\nEnsure-CrabboxWindowsRuntime\n")).toHaveLength(2);
}

describe("scheduled APT policy", () => {
  it.each([false, true])("quiesces in bootcmd before readiness, private AWS=%s", (awsPrivate) => {
    const script = cloudInit({ ...config, awsPrivate });
    const block = script.split("\nbootcmd:\n  - |\n")[1]?.split(/\n(?=\S)/)[0];
    const boot =
      block
        ?.split("\n")
        .map((line) => line.slice(4))
        .join("\n") + "\n";
    expect(block).toBeDefined();
    expect(boot).toBeDefined();
    for (const command of [
      "systemctl disable --now --no-block apt-daily.timer apt-daily-upgrade.timer",
      "systemctl mask apt-daily.service apt-daily-upgrade.service",
    ]) {
      expect(boot).toContain(command);
      const start = awsPrivate ? boot!.length : boot!.indexOf("cloud-init-per instance");
      expect(boot!.indexOf(command)).toBeLessThan(start);
    }
    for (const shell of ["bash", "sh"]) {
      const result = spawnSync(shell, ["-n"], { input: boot, encoding: "utf8" });
      expect(result.stderr).toBe("");
      expect(result.status).toBe(0);
    }
    const wait = script.indexOf("systemctl show --property=ActiveState");
    expect(wait).toBeGreaterThan(script.indexOf("\nwrite_files:\n"));
    expect(wait).toBeLessThan(script.indexOf("retry apt-get"));
    expect(script).not.toMatch(/systemctl mask[^\n]*unattended-upgrades/);
  });
});

describe("native Windows runtime readiness", () => {
  for (const architecture of ["amd64", "arm64"] as const) {
    for (const desktop of [false, true]) {
      it(`gates AWS shared core and Azure extension on ${architecture}, desktop=${desktop}`, () => {
        const windows: LeaseConfig = {
          ...config,
          target: "windows",
          windowsMode: "normal",
          architecture,
          desktop,
        };
        const scenarios = [
          { script: windowsBootstrapPowerShell(windows), writesReady: true, reboots: desktop },
          {
            script: azureWindowsBootstrapPowerShell({ ...windows, provider: "azure" }),
            writesReady: !desktop,
            reboots: false,
          },
          {
            script: azureWindowsBootstrapPowerShell({
              ...windows,
              provider: "azure",
              azureSnapshot: "fixture-snapshot",
            }),
            writesReady: !desktop,
            reboots: false,
          },
        ];
        for (const { script, writesReady, reboots } of scenarios) {
          expectRuntimeBeforeCore(script);
          const call = script.indexOf("\nEnsure-CrabboxWindowsRuntime\n");
          const clear = script.indexOf(
            "Remove-Item -LiteralPath $setupCompletePath -Force -ErrorAction Stop",
          );
          expect(clear).toBeGreaterThan(0);
          expect(call).toBeGreaterThan(clear);
          expect(script.split("\nEnsure-CrabboxWindowsRuntime\n")).toHaveLength(2);
          const ready = script.indexOf(
            "Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath",
          );
          expect(ready >= 0).toBe(writesReady);
          expect(ready > call).toBe(writesReady);
          expect(script.includes("Restart-Computer")).toBe(reboots);
        }
      });
    }
  }

  it("retains the default native mode for shared and Azure bootstrap callers", () => {
    const windows = leaseConfig({
      provider: "aws",
      target: "windows",
      sshPublicKey: "ssh-ed25519 fixture",
    });
    expect(windows.windowsMode).toBe("normal");
    expectRuntimeBeforeCore(windowsBootstrapPowerShell(windows));
    expectRuntimeBeforeCore(azureWindowsBootstrapPowerShell({ ...windows, provider: "azure" }));
  });

  it("omits native runtime prerequisites from WSL2 shared and Azure bootstrap", () => {
    const windows: LeaseConfig = { ...config, target: "windows", windowsMode: "wsl2" };
    const shared = windowsBootstrapPowerShell(windows);
    const azure = azureWindowsBootstrapPowerShell({ ...windows, provider: "azure" });
    const azureSnapshot = azureWindowsBootstrapPowerShell({
      ...windows,
      provider: "azure",
      azureSnapshot: "fixture-snapshot",
    });
    for (const script of [shared, azure, azureSnapshot]) {
      for (const unwanted of [
        "CrabboxWindowsRuntime",
        "crabboxSetupWasComplete",
        "PendingBoot",
        "VC_redist",
        "Remove-Item -LiteralPath $setupCompletePath",
        windowsVCRuntimeX64URL,
        windowsVCRuntimeX64SHA256,
        windowsVCRuntimeARM64URL,
        windowsVCRuntimeARM64SHA256,
      ]) {
        expect(script).not.toContain(unwanted);
      }
      const core = script.indexOf(sharedWindowsCore());
      const ready = script.indexOf(
        "Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath",
      );
      expect(core).toBeGreaterThan(0);
      expect(script.split(sharedWindowsCore())).toHaveLength(2);
      expect(ready).toBeGreaterThan(core);
      expect(script).toContain("Restart-Service sshd -Force");
    }
    expect(shared).toContain(sharedWindowsNativePrelude());
    expect(shared).toContain(psQuote(sharedWslTruffleHogInstall()).slice(1, -1));
    expect(shared.indexOf('$wslDistro = "Crabbox"')).toBeGreaterThan(
      shared.indexOf(sharedWindowsCore()) + sharedWindowsCore().length,
    );
    expect(shared).toContain("Restart-CrabboxBootstrap");
    expect(shared).toContain("Restart-Computer -Force");
    expect(shared).toContain("test -e /proc/sys/fs/binfmt_misc/WSLInterop");
    expect(azure).not.toContain("Restart-Computer");
    expect(azureSnapshot).not.toContain("Restart-Computer");
  });
});

const config: LeaseConfig = {
  provider: "aws",
  target: "linux",
  windowsMode: "normal",
  desktop: false,
  desktopEnv: "xfce",
  browser: false,
  code: false,
  tailscale: false,
  tailscaleTags: ["tag:crabbox"],
  tailscaleHostname: "",
  tailscaleAuthKey: "",
  tailscaleInstallMode: "package",
  tailscaleVersion: "1.98.4",
  tailscaleSHA256: {
    amd64: "e6c08a8ee7e63e69aaf1b62ecd12672b3883fbcd2a176bf6cfa42a15fdce0b6b",
    arm64: "3cb068eb1368b6bb218d0ef0aa0a7a679a7156b7c979e2279cc2c2321b5f05c7",
  },
  tailscaleExitNode: "",
  tailscaleExitNodeAllowLanAccess: false,
  profile: "project-check",
  class: "standard",
  serverType: "c7a.8xlarge",
  location: "fsn1",
  image: "ubuntu-24.04",
  awsRegion: "eu-west-1",
  awsAMI: "",
  awsSGID: "",
  awsSubnetID: "",
  awsProfile: "",
  awsRootGB: 400,
  capacityMarket: "spot",
  capacityStrategy: "most-available",
  capacityFallback: "on-demand-after-120s",
  capacityRegions: [],
  capacityAvailabilityZones: [],
  sshUser: "crabbox",
  sshPort: "2222",
  sshFallbackPorts: ["22"],
  providerKey: "crabbox-steipete",
  workRoot: "/work/crabbox",
  ttlSeconds: 1200,
  idleTimeoutSeconds: 360,
  keep: false,
  sshPublicKey: "ssh-ed25519 test",
};

async function gunzipBase64(value: string): Promise<string> {
  const bytes = Uint8Array.from(atob(value), (char) => char.charCodeAt(0));
  const stream = new Blob([bytes]).stream().pipeThrough(new DecompressionStream("gzip"));
  return await new Response(stream).text();
}

describe("cloud-init bootstrap", () => {
  it.each(["aws", "azure", "gcp", "hetzner"] as const)(
    "keeps AWS archive policy out of shared %s cloud-init",
    (provider) => {
      const input: LeaseConfig = {
        ...leaseConfig({ provider, sshPublicKey: "ssh-ed25519 fixture" }),
        selectedImage: { id: "ami-stock", source: "stock", provider: "aws", kind: "aws-ami" },
      };
      const output = cloudInit(input, "echo additional-bootstrap");
      expect(output).not.toContain("\napt:\n");
      expect(output).toContain("echo additional-bootstrap");
    },
  );

  it("does not assume an unclassified AWS image is stock", () => {
    const input = leaseConfig({ provider: "aws", sshPublicKey: "ssh-ed25519 fixture" });
    const output = awsUserData(input);
    expect(output).not.toContain("\napt:\n");
    expect(output).not.toContain("crabbox_install_packages bubblewrap");
  });

  it("installs a coordinator-generated SSH host identity", () => {
    const got = cloudInit({
      ...config,
      sshHostPrivateKey: "private-host-key",
      sshHostPublicKey: "ssh-ed25519 public-host-key",
    });

    expect(got).toContain("ssh_keys:");
    expect(got).toContain("  ed25519_private: |\n    private-host-key");
    expect(got).toContain("  ed25519_public: ssh-ed25519 public-host-key");
    expect(got).not.toContain("path: /etc/ssh/ssh_host_ed25519_key");
  });

  it.skipIf(process.platform === "win32").each(
    [false, true].flatMap((awsPrivate) => {
      const failures = awsPrivate
        ? ["", "git", "curl", "jq", "systemctl", "marker", "workroot"]
        : [
            "",
            "git",
            "rsync",
            "curl",
            "jq",
            "tmux",
            "flock",
            "systemctl",
            "ss",
            "socket",
            "marker",
            "workroot",
          ];
      return failures.map((failure) => ({
        awsPrivate,
        failure,
        scenario: failure || "success",
      }));
    }),
  )(
    "runs readiness without Bash and retains failure checks (private $awsPrivate, $scenario)",
    ({ awsPrivate, failure }) => {
      const fixture = mkdtempSync(join(tmpdir(), "crabbox-ready-"));
      try {
        // Stub tools as shell functions and source the checks: executing
        // freshly written files costs a per-file exec policy check on macOS,
        // which pushed these cases past the timeout under parallel load.
        const stubs = ["git", "rsync", "curl", "jq", "tmux", "flock", "systemctl", "ss"]
          .map(
            (tool) =>
              `${tool}() { ${
                tool === "ss" ? 'printf "%s\\n" "${SOCKETS-127.0.0.1:5900}"; ' : ""
              }[ "\${FAIL_TOOL-}" != ${tool} ]; }\n`,
          )
          .join("");
        symlinkSync("/usr/bin/grep", join(fixture, "grep"));
        const generated = cloudInit({
          ...config,
          desktop: !awsPrivate,
          awsPrivate,
          workRoot: fixture,
        });
        const extract = (path: string) => {
          const lines = generated
            .split(`  - path: ${path}\n`)[1]!
            .split("    content: |\n")[1]!
            .split("\n");
          const end = lines.findIndex((line) => line !== "" && !line.startsWith("      "));
          return lines
            .slice(0, end)
            .map((line) => line.slice(6))
            .join("\n")
            .replaceAll("/var/lib/crabbox/bootstrapped", join(fixture, "bootstrapped"))
            .replaceAll(fixture + "/workspaces", fixture);
        };
        const failWorkroot = (script: string) =>
          failure === "workroot"
            ? script.replace(
                "test " + (awsPrivate ? "-d " : "-w ") + fixture,
                "test -d " + fixture + "/missing",
              )
            : script;
        let candidate = failWorkroot(extract("/usr/local/bin/crabbox-ready"));
        expect(candidate).toMatch(/^#!\/bin\/sh\nset -eu\n/);
        expect(
          generated.includes(
            "  - path: /usr/local/lib/crabbox-ready-checks\n" +
              "    permissions: '0755'\n    content: |\n      #!/bin/sh\n      set -eu\n",
          ),
        ).toBe(!awsPrivate);
        if (!awsPrivate) {
          const checks = join(fixture, "ready-checks");
          writeFileSync(checks, failWorkroot(extract("/usr/local/lib/crabbox-ready-checks")));
          candidate = candidate.replace(
            "\nexec /usr/local/lib/crabbox-ready-checks",
            `\n. ${checks}`,
          );
        }
        expect(candidate).not.toContain("/usr/local/lib/crabbox-ready-checks");
        writeFileSync(join(fixture, "bootstrapped"), "");
        if (failure === "marker") rmSync(join(fixture, "bootstrapped"));
        const result = spawnSync("/bin/sh", ["-c", stubs + candidate], {
          env: {
            PATH: fixture,
            FAIL_TOOL: failure,
            ...(failure === "socket" ? { SOCKETS: "127.0.0.1:9999" } : {}),
          },
        });
        expect(result.status, `${awsPrivate}/${failure}: ${result.stderr}`).toBe(
          failure === "" ? 0 : 1,
        );
      } finally {
        rmSync(fixture, { recursive: true, force: true });
      }
    },
  );

  it("uses retrying package installation before cloud-final", () => {
    const got = cloudInit(config);
    const minimalUpdate = "retry apt-get -o Acquire::Languages=none";
    expect(got).toContain("package_update: false");
    expect(got).toContain(
      sharedLinuxBootstrapPrelude()
        .trimEnd()
        .split("\n")
        .map((line) => `      ${line}`)
        .join("\n"),
    );
    expect(got).toContain("bash -euxo pipefail <<'BOOT'");
    expect(got).toContain('Acquire::Retries "8";');
    expect(got).toContain(
      "crabbox_readiness_manifest_path='/var/lib/crabbox-readiness/linux.json'",
    );
    expect(got).toContain("crabbox_legacy_image_marker_path='/var/lib/crabbox/image-ready'");
    expect(got).toContain(
      "crabbox_readiness_system_path='/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin'",
    );
    expect(got).toContain("test -s '/etc/ssl/certs/ca-certificates.crt'");
    expect(got).toContain("crabbox Linux readiness manifest verified; skipping apt bootstrap");
    expect(got).toContain("crabbox legacy image readiness migrated without package-manager work");
    expect(got).toContain(minimalUpdate);
    expect(got).toContain("-o Acquire::IndexTargets::deb::DEP-11::DefaultEnabled=false");
    expect(got).toContain("-o Acquire::IndexTargets::deb::CNF::DefaultEnabled=false update");
    expect(got).toContain(
      "retry apt-get install -y --no-install-recommends $crabbox_readiness_packages",
    );
    expect(got).toContain(
      "crabbox_readiness_packages='ca-certificates curl git jq openssh-server rsync tmux util-linux'",
    );
    expect(got.indexOf("systemctl restart ssh")).toBeLessThan(got.indexOf(minimalUpdate));
    expect(got.indexOf(minimalUpdate)).toBeLessThan(
      got.indexOf("touch /var/lib/crabbox/bootstrapped"),
    );
    expect(got).toContain("curl --version >/dev/null");
    expect(got).toContain("tmux -V >/dev/null");
    expect(got).toContain("flock --version >/dev/null");
    expect(got).toContain("test -f /var/lib/crabbox/bootstrapped");
    expect(got).toContain("test -w /work/crabbox");
    expect(got).toContain("      Port 2222\n      Port 22");
    expect(got).toContain(
      "systemctl is-enabled --quiet ssh || systemctl enable --no-reload ssh || true",
    );
    expect(got).toContain("touch /var/lib/crabbox/bootstrapped");
    expect(got).toContain("After=crabbox-bootstrap.service cloud-config.service");
    expect(got).toContain("Before=cloud-final.service");
    expect(got).toContain("After=cloud-config.service network-online.target");
    expect(got).toContain("cloud-init-per instance crabbox-bootstrap-start");
    expect(got).not.toContain("multi-user.target");
    expect(got).toContain("WantedBy=cloud-init.target");
    expect(got.indexOf("ExecStart=/usr/local/bin/crabbox-ready")).toBeLessThan(
      got.indexOf("ExecStart=/usr/bin/touch /run/crabbox/workspace-ready"),
    );
    expect(got).toContain("ExecStart=/usr/bin/touch /run/crabbox/workspace-ready");
    expect(got).toContain("systemctl enable --no-reload crabbox-workspace-ready.service");
    expect(got).toContain("systemctl start --no-block crabbox-workspace-ready.service");
    expect(got).not.toContain("\npackages:\n");
    expect(got).not.toContain("systemctl enable --now ssh");
    expect(got).not.toContain("go version");
    expect(got).not.toContain("golang-go");
    expect(got).not.toContain("go.dev/dl/go");
    expect(got).not.toContain("/usr/local/go");
    expect(got).not.toContain("node --version");
    expect(got).not.toContain("pnpm --version");
    expect(got).not.toContain("docker --version");
    expect(got).not.toContain("build-essential");
    expect(got).not.toContain("docker.io");
    expect(got).not.toContain("corepack");
  });

  it("holds readiness until optional cloud-final setup has completed", () => {
    for (const options of [
      { browser: true },
      { desktop: true },
      { code: true },
      { tailscale: true, tailscaleAuthKey: "fixture" },
    ]) {
      const got = cloudInit({ ...config, ...options });
      const [early, final] = got.split("\nruncmd:");
      expect(early).toContain(
        "After=crabbox-bootstrap.service cloud-config.service cloud-final.service",
      );
      expect(early).not.toContain("touch /var/lib/crabbox/bootstrapped");
      expect(final).toContain("systemctl start crabbox-bootstrap.service");
      expect(final).toContain(
        sharedLinuxBootstrapPrelude()
          .trimEnd()
          .split("\n")
          .map((line) => `    ${line}`)
          .join("\n"),
      );
      expect(final).toContain("retry /usr/local/lib/crabbox-ready-checks");
      expect(final!.indexOf("retry /usr/local/lib/crabbox-ready-checks")).toBeLessThan(
        final!.indexOf("touch /var/lib/crabbox/bootstrapped"),
      );
      expect(final).not.toContain("crabbox_readiness_packages=");
    }
  });

  it("embeds the complete generated Linux readiness fragment before bootstrap completes", () => {
    const got = cloudInit(config);
    const embedded = linuxMinimalReadinessBootstrap
      .trimEnd()
      .split("\n")
      .map((line) => `      ${line}`)
      .join("\n");
    expect(got).toContain(embedded);
    expect(got.indexOf(embedded)).toBeLessThan(got.indexOf("touch /var/lib/crabbox/bootstrapped"));
    const legacyParentCreation = "crabbox_ensure_legacy_image_marker_parent || return 1";
    expect(embedded).toContain(legacyParentCreation);
    expect(got.indexOf(legacyParentCreation)).toBeLessThan(
      got.indexOf("install -d /var/lib/crabbox"),
    );
  });

  it("adds desktop services only when requested", () => {
    const got = cloudInit({ ...config, desktop: true });
    expect(got).toContain(
      "tigervnc-standalone-server tigervnc-tools xfce4-session xfwm4 xfce4-panel",
    );
    expect(got).toContain("xfconf xfce4-settings xauth dbus-x11");
    expect(got).toContain("arc-theme");
    expect(got).toContain("util-linux");
    expect(got).toContain("novnc websockify");
    expect(got).toContain("/etc/systemd/system/crabbox-xvfb.service");
    expect(got).toContain("/usr/local/bin/crabbox-configure-desktop-theme");
    expect(got).toContain("/etc/systemd/system/crabbox-desktop.service");
    expect(got).toContain("/usr/local/bin/crabbox-desktop-session");
    expect(got).toContain("/etc/xdg/autostart/crabbox-desktop.desktop");
    expect(got).not.toContain("/etc/systemd/system/crabbox-x11vnc.service");
    expect(got).toContain("ExecStart=/usr/bin/Xtigervnc :99");
    expect(got).toContain("-AcceptSetDesktopSize");
    expect(got).toContain("-localhost yes");
    expect(got).toContain("-SecurityTypes VncAuth");
    expect(got).toContain("ExecStart=/usr/bin/startxfce4");
    expect(got).toContain("systemctl is-active --quiet crabbox-desktop.service");
    expect(got).toContain('requested_mode="${1:-}"');
    expect(got).toContain('"$config_dir/crabbox/desktop-theme"');
    expect(got).toContain("gtk_theme=Adwaita-dark");
    expect(got).toContain('gtk_candidates="Arc-Dark Greybird-dark Adwaita-dark Greybird"');
    expect(got).toContain('gtk_candidates="Arc Greybird Adwaita"');
    expect(got).toContain("xfwm_theme=Default");
    expect(got).toContain('xfwm_candidates="Arc-Dark Greybird-dark Daloa Default"');
    expect(got).toContain('xfwm_candidates="Arc Greybird Daloa Default"');
    expect(got).toContain('ThemeName" type="string" value="$gtk_theme');
    expect(got).toContain("$config_dir/xfce4/xfconf/xfce-perchannel-xml/xfwm4.xml");
    expect(got).toContain('theme" type="string" value="$xfwm_theme');
    expect(got).toContain('box_move" type="bool" value="false');
    expect(got).toContain('box_resize" type="bool" value="false');
    expect(got).toContain('move_opacity" type="int" value="100');
    expect(got).toContain('resize_opacity" type="int" value="100');
    expect(got).toContain('snap_to_border" type="bool" value="false');
    expect(got).toContain('snap_width" type="int" value="0');
    expect(got).toContain('tile_on_move" type="bool" value="false');
    expect(got).toContain('use_compositing" type="bool" value="false');
    expect(got).toContain('wrap_windows" type="bool" value="false');
    expect(got).toContain("gtk-application-prefer-dark-theme=$gtk_prefer_dark_ini");
    expect(got).toContain('mkdir -p "$config_dir/xfce4/xfconf/xfce-perchannel-xml"');
    expect(got).toContain("xfconf-query -c xsettings -p /Gtk/ApplicationPreferDarkTheme");
    expect(got).toContain("xfconf-query -c xfwm4 -p /general/theme");
    expect(got).toContain("xfconf-query -c xfwm4 -p /general/snap_width");
    expect(got).toContain("xfconf-query -c xfce4-panel -p /panels/dark-mode");
    expect(got).toContain("/panels/$panel_id/background-rgba");
    expect(got).toContain("desktop-background-$mode.svg");
    expect(got).toContain('xfconf-query -c xfce4-desktop -p "$backdrop/image-style"');
    expect(got).toContain('xfconf-query -c xfce4-desktop -p "$backdrop/last-image"');
    expect(got).toContain("crabbox desktop theme start");
    expect(got).toContain("border-color: transparent");
    expect(got).toContain("menubar > menuitem");
    expect(got).toContain("menubar > menuitem label");
    expect(got).toContain(
      'gsettings set org.gnome.desktop.interface color-scheme "$gsettings_scheme"',
    );
    expect(got).toContain(
      "CRABBOX_DESKTOP_USER=crabbox /usr/local/bin/crabbox-configure-desktop-theme",
    );
    expect(got).toContain(
      'CRABBOX_DESKTOP_USER="$(id -un)" /usr/local/bin/crabbox-configure-desktop-theme',
    );
    expect(got).toContain("x11-xserver-utils xterm scrot ffmpeg xdotool wmctrl");
    expect(got).toContain("xfce4-terminal --title='Crabbox Desktop'");
    expect(got).toContain("xterm -title 'Crabbox Desktop'");
    expect(got).toContain("(umask 077 && openssl rand -base64 18 > /var/lib/crabbox/vnc.password)");
    expect(got).toContain("tigervncpasswd -f > /var/lib/crabbox/vnc.pass");
    expect(got).toContain("listening_sockets=$(ss -ltn)");
    expect(got).toContain(
      "systemctl disable --now crabbox-wayvnc.service crabbox-x11vnc.service 2>/dev/null || true",
    );
    expect(got).toContain("systemctl enable crabbox-xvfb.service crabbox-desktop.service");
    expect(got).toContain("systemctl restart crabbox-xvfb.service crabbox-desktop.service");
  });

  it("adds Wayland desktop services when requested", () => {
    const got = cloudInit({ ...config, desktop: true, desktopEnv: "wayland", browser: true });
    expect(got).toContain("labwc wayvnc foot grim slurp wtype wl-clipboard wlr-randr");
    expect(got).toContain("xdg-desktop-portal-wlr");
    expect(got).toContain("util-linux");
    expect(got).toContain("novnc websockify");
    expect(got).toContain("/usr/local/bin/crabbox-start-wayland-desktop");
    expect(got).toContain("/etc/systemd/system/crabbox-wayvnc.service");
    expect(got).toContain("CRABBOX_DESKTOP_ENV=wayland");
    expect(got).toContain("WLR_BACKENDS=headless");
    expect(got).toContain("exec dbus-run-session labwc");
    expect(got).toContain("install -d -m 0700 -o crabbox -g crabbox /home/crabbox/.config/labwc");
    expect(got).toContain("cat >/home/crabbox/.config/labwc/autostart");
    expect(got).toContain("wlr-randr --output HEADLESS-1 --custom-mode 1920x1080");
    expect(got).toContain("foot --title='Crabbox Desktop' >/tmp/crabbox-foot.log 2>&1 &");
    expect(got).toContain('for socket in "$XDG_RUNTIME_DIR"/wayland-*');
    expect(got).toContain('WAYLAND_DISPLAY="${socket##*/}"');
    expect(got).toContain(
      'wayvnc --config "$HOME/.config/wayvnc/config" --render-cursor --max-fps=60',
    );
    expect(got).toContain("systemctl is-active --quiet crabbox-wayvnc.service");
    expect(got).toContain(
      "systemctl disable --now crabbox-xvfb.service crabbox-desktop-session.service crabbox-x11vnc.service 2>/dev/null || true",
    );
    expect(got).toContain("systemctl enable crabbox-desktop.service crabbox-wayvnc.service");
    expect(got).toContain("systemctl restart crabbox-desktop.service crabbox-wayvnc.service");
    expect(got).toContain("--ozone-platform=wayland");
    expect(got).not.toContain("startxfce4");
    expect(got).not.toContain("x11vnc -storepasswd");
    expect(got).not.toContain("XDG_RUNTIME_DIR=/tmp/crabbox-runtime-1000");
    expect(got).not.toContain("\nset $mod");
    expect(got).not.toContain("sway --unsupported-gpu");
    expect(got).not.toContain("crabbox-sway-status");
    expect(got).not.toContain("\nSWAY");
    expect(got).not.toContain("\nCRABBOX_DESKTOP_ENV=wayland");
    expect(got).not.toContain("\nEOF");
    expect(got).not.toContain("\n#!/bin/sh\nwhile");
  });

  it("adds GNOME Wayland desktop services when requested", () => {
    const got = cloudInit({ ...config, desktop: true, desktopEnv: "gnome", browser: true });
    const themeScript = sharedGnomeDesktopTheme()
      .split("\n")
      .map((line) => (line ? `    ${line}` : ""))
      .join("\n");
    expect(got.split(themeScript)).toHaveLength(2);
    expect(got).toContain(
      "labwc wayvnc swaybg librsvg2-common gnome-panel wlr-randr grim slurp wtype wl-clipboard",
    );
    expect(got).toContain("swaybg librsvg2-common");
    expect(got).toContain("dbus-user-session xwayland");
    expect(got).toContain("gnome-terminal nautilus gsettings-desktop-schemas adwaita-icon-theme");
    expect(got).toContain("util-linux");
    expect(got).toContain("novnc websockify");
    expect(got).toContain("/usr/local/bin/crabbox-start-wayland-desktop");
    expect(got).toContain("CRABBOX_DESKTOP_ENV=gnome");
    expect(got).toContain("DISPLAY=:0");
    expect(got).toContain("WAYLAND_DISPLAY=wayland-1");
    expect(got).toContain("exec dbus-run-session labwc");
    expect(got).toContain("export GDK_BACKEND=x11");
    expect(got).toContain("export MOZ_ENABLE_WAYLAND=0");
    expect(got).toContain('theme="$(cat "$HOME/.config/crabbox/desktop-theme"');
    expect(got).toContain("gsettings set org.gnome.desktop.interface color-scheme prefer-dark");
    expect(got).toContain("/usr/local/bin/crabbox-configure-desktop-theme");
    expect(got).toContain(
      "CRABBOX_DESKTOP_USER=crabbox /usr/local/bin/crabbox-configure-desktop-theme",
    );
    expect(got).toContain('if [ "$(id -u)" -eq 0 ]; then');
    expect(got).toContain(
      'mkdir -p "$config_dir/crabbox" "$config_dir/gtk-3.0" "$config_dir/gtk-4.0" "$config_dir/labwc"',
    );
    expect(got).toContain('dbus_address="${DBUS_SESSION_BUS_ADDRESS:-}"');
    expect(got).toContain(
      "DBUS_SESSION_BUS_ADDRESS='$dbus_address' GDK_BACKEND=x11 gsettings set org.gnome.desktop.interface color-scheme",
    );
    expect(got).toContain(
      'DISPLAY="$display" XDG_RUNTIME_DIR="$runtime" DBUS_SESSION_BUS_ADDRESS="$dbus_address" GDK_BACKEND=x11 gsettings set org.gnome.desktop.interface color-scheme "$gsettings_scheme"',
    );
    expect(got).toContain('"$config_dir/labwc/themerc-override"');
    expect(got).toContain("window.active.title.bg.color");
    expect(got).toContain("window.active.button.unpressed.image.color");
    expect(got).toContain('LABWC_PID="$labwc_pid"');
    expect(got).toContain("labwc --reconfigure");
    expect(got).toContain('kill -HUP "$labwc_pid"');
    expect(got).toContain('"$config_dir/gtk-3.0/gtk.css"');
    expect(got).toContain("menubar menuitem");
    expect(got).toContain("desktop-background-$mode.svg");
    expect(got).toContain('swaybg -i "$wallpaper_file" -m fill');
    expect(got).toContain("status=$?");
    expect(got).toContain('[ "$status" -lt 128 ] || exit "$status"');
    expect(got).toContain('exec env XDG_RUNTIME_DIR="$runtime"');
    expect(got).toContain(") </dev/null >/tmp/crabbox-swaybg.log 2>&1 &");
    expect(got).not.toContain("2>&1) &");
    expect(got).not.toContain('|| XDG_RUNTIME_DIR="$runtime"');
    expect(got).toContain("nohup gnome-panel >/tmp/crabbox-gnome-panel.log 2>&1 &");
    expect(got).toContain('elif [ "$(id -u)" -ne 0 ] && pgrep -x gnome-panel');
    expect(got).toContain("gnome-panel >/tmp/crabbox-gnome-panel.log 2>&1 &");
    expect(got).toContain("gnome-terminal -- bash -l");
    expect(got).toContain("nautilus --new-window");
    expect(got).toContain("rm -f /var/lib/crabbox/display.env");
    expect(got).toContain("/etc/systemd/system/crabbox-wayvnc.service");
    expect(got).toContain("--user-data-dir=");
    expect(got).toContain("--ozone-platform=x11");
    expect(got).toContain(
      "--force-dark-mode --enable-features=WebUIDarkMode --blink-settings=preferredColorScheme=2",
    );
    expect(got).toContain("--blink-settings=preferredColorScheme=1");
    expect(got).not.toContain("startxfce4");
    expect(got).not.toContain("x11vnc -storepasswd");
    expect(got).not.toContain("gnome-shell");
    expect(got).not.toContain("lxqt-panel");
    expect(got).not.toContain("QT_QPA_PLATFORM=xcb");
    expect(got).not.toContain("waybar");
    expect(got).not.toContain('"wlr/taskbar"');
    expect(got).not.toContain("\n#!/bin/sh\nset -eu\nrequested_mode=");
  });

  it("starts ssh before optional desktop and browser bootstrap", () => {
    const got = cloudInit({ ...config, desktop: true, browser: true });
    const sshIndex = got.indexOf("systemctl restart ssh");
    const desktopIndex = got.indexOf("crabbox_install_packages tigervnc-standalone-server");
    const browserIndex = got.indexOf("crabbox_install_packages gnupg");
    const bootstrappedIndex = got.indexOf("touch /var/lib/crabbox/bootstrapped");
    expect(sshIndex).toBeGreaterThanOrEqual(0);
    expect(desktopIndex).toBeGreaterThanOrEqual(0);
    expect(browserIndex).toBeGreaterThanOrEqual(0);
    expect(bootstrappedIndex).toBeGreaterThanOrEqual(0);
    expect(sshIndex).toBeLessThan(desktopIndex);
    expect(sshIndex).toBeLessThan(browserIndex);
    expect(bootstrappedIndex).toBeGreaterThan(desktopIndex);
    expect(bootstrappedIndex).toBeGreaterThan(browserIndex);
  });

  it("compresses AWS Linux user data below the EC2 launch limit", async () => {
    const longKey = `ssh-rsa ${"a".repeat(724)}`;
    const raw = awsUserData({ ...config, desktop: true, browser: true, sshPublicKey: longKey });
    const encoded = await awsRunInstancesUserData({
      ...config,
      desktop: true,
      browser: true,
      sshPublicKey: longKey,
    });
    const compressedBytes = atob(encoded).length;
    expect(new TextEncoder().encode(raw).length).toBeGreaterThan(16 * 1024);
    expect(compressedBytes).toBeLessThan(16 * 1024);
    expect(await gunzipBase64(encoded)).toBe(raw);
  });

  it("adds browser setup only when requested", () => {
    const got = cloudInit({ ...config, browser: true });
    expect(got).toContain("gnupg build-essential python3");
    expect(got).toContain("https://dl.google.com/linux/linux_signing_key.pub");
    expect(got).toContain("EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796");
    expect(got).toContain('GNUPGHOME="$google_key_home" gpg --batch --import');
    expect(got).toContain(`awk -F: '$1 == "fpr" { print $10; exit }' || true`);
    expect(got).toContain("gpg --batch --export EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796");
    expect(got).toContain(
      'mv -f "$google_key_tmp/google-linux.gpg" /etc/apt/keyrings/google-linux.gpg',
    );
    expect(got).toContain("signed-by=/etc/apt/keyrings/google-linux.gpg");
    expect(got).toContain('repo_add_once="false"');
    expect(got).toContain('repo_reenable_on_distupgrade="false"');
    expect(got).toContain("/etc/apt/sources.list.d/crabbox-google-chrome.list");
    expect(got).toContain(
      "rm -f /etc/apt/sources.list.d/google-chrome.list /etc/apt/sources.list.d/google-chrome.sources",
    );
    expect(got).toContain("Google Linux signing key verification failed; trying Chromium fallback");
    expect(got).not.toContain("/etc/apt/trusted.gpg.d/google.asc");
    expect(got).not.toContain("> /etc/apt/sources.list.d/google-chrome.list");
    expect(got).not.toContain("> /etc/apt/sources.list.d/google-chrome.sources");
    expect(got).toContain("https://dl.google.com/linux/chrome/deb/");
    expect(got).toContain("google-chrome-stable");
    expect(got).toContain("apt-cache show chromium");
    expect(got).toContain("apt-cache show chromium-browser");
    expect(got).toContain("/etc/opt/chrome/policies/managed/crabbox.json");
    expect(got).toContain("/usr/local/bin/crabbox-browser");
    expect(got).toContain(
      "--no-first-run --no-default-browser-check --disable-default-apps --hide-crash-restore-bubble --user-data-dir=",
    );
    expect(got).toContain("browser-profile");
    expect(got).toContain("/var/lib/crabbox/browser.env");
    expect(got).toContain('test -x "$BROWSER"');
    expect(got).toContain('"$BROWSER" --version >/dev/null');
    expect(got).toContain(
      `printf '%s\\n' '{"DefaultBrowserSettingEnabled":false,"MetricsReportingEnabled":false,"PromotionalTabsEnabled":false}' > /etc/opt/chrome/policies/managed/crabbox.json`,
    );
    expect(got).not.toContain("<<'EOF'");
    expect(got).not.toContain("<<EOF");
    expect(got).not.toContain("\nEOF");
  });

  it("adds code-server setup only when requested", () => {
    const plain = cloudInit(config);
    expect(plain).not.toContain("code-server");
    const got = cloudInit({ ...config, code: true });
    expect(got).not.toContain("https://code-server.dev/install.sh");
    expect(got).not.toContain("curl -fsSL https://code-server.dev/install.sh | sh");
    expect(got).toContain("CS_VERSION='4.146.0'");
    expect(got).toContain(
      "x86_64) CS_ARCH=amd64; CS_SHA256='cf7e82ca5fe1df664d43a43d900c3c9710f8f3403a5e8d0e18f6a12d10d7401b'",
    );
    expect(got).toContain(
      "aarch64|arm64) CS_ARCH=arm64; CS_SHA256='3df88f7f1feecce3583ab0109c5f6bf14f90ae3a44939b4257ccd9850ef37a6e'",
    );
    expect(got).toContain(
      "https://github.com/coder/code-server/releases/download/v${CS_VERSION}/code-server-${CS_VERSION}-linux-${CS_ARCH}.tar.gz",
    );
    expect(got).toContain("sha256sum -c -");
    expect(got).toContain("/usr/local/lib/code-server");
    expect(got).toContain("chmod 0755 /usr/local/lib/code-server");
    expect(got).toContain("/usr/local/bin/code-server --version >/dev/null");
    expect(got).toContain("test -x /usr/local/bin/code-server");
    const copyIndex = got.indexOf('cp -a "$CS_INSTALL_DIR/." /usr/local/lib/code-server/');
    const archiveCleanupIndex = got.indexOf('rm -f "$CS_ARCHIVE"');
    const chmodIndex = got.indexOf("chmod 0755 /usr/local/lib/code-server");
    const linkIndex = got.indexOf(
      "ln -sfn /usr/local/lib/code-server/bin/code-server /usr/local/bin/code-server",
    );
    expect(copyIndex).toBeGreaterThanOrEqual(0);
    expect(archiveCleanupIndex).toBeGreaterThanOrEqual(0);
    expect(copyIndex).toBeGreaterThan(archiveCleanupIndex);
    expect(chmodIndex).toBeGreaterThan(copyIndex);
    expect(linkIndex).toBeGreaterThan(chmodIndex);
  });

  it("cleans pinned install directories when code-server and Tailscale are combined", () => {
    const got = cloudInit({
      ...config,
      code: true,
      tailscale: true,
      tailscaleHostname: "crabbox-blue-lobster",
      tailscaleAuthKey: "tskey-secret",
      tailscaleInstallMode: "pinned",
    });

    const tailscaleTrap = got.indexOf(`trap 'rm -rf "$TS_INSTALL_DIR"' EXIT`);
    const tailscaleCleanup = got.indexOf(`rm -rf "$TS_INSTALL_DIR"\n    trap - EXIT`);
    const codeServerTrap = got.indexOf(`trap 'rm -rf "$CS_INSTALL_DIR"' EXIT`);
    const codeServerCleanup = got.indexOf(`rm -rf "$CS_INSTALL_DIR"\n    trap - EXIT`);

    expect(tailscaleTrap).toBeGreaterThanOrEqual(0);
    expect(tailscaleCleanup).toBeGreaterThan(tailscaleTrap);
    expect(codeServerTrap).toBeGreaterThan(tailscaleCleanup);
    expect(codeServerCleanup).toBeGreaterThan(codeServerTrap);
  });

  it.skipIf(process.platform === "win32")(
    "enrolls before exit-node selection and fails before readiness on selection errors",
    () => {
      for (const exitNode of ["exit.example.ts.net", "100.64.0.1"]) {
        for (const fail of [false, true]) {
          const dir = mkdtempSync(join(tmpdir(), "crabbox-tailscale-"));
          try {
            const got = cloudInit({
              ...config,
              tailscale: true,
              tailscaleAuthKey: "synthetic",
              tailscaleExitNode: exitNode,
              tailscaleExitNodeAllowLanAccess: true,
            });
            const start = got.indexOf(`printf '%s' "$TS_AUTHKEY" | tailscale up`);
            const end = got.indexOf(
              `    printf '%s\\n' "$ts_ip" > /var/lib/crabbox/tailscale-ipv4`,
            );
            expect(start).toBeGreaterThanOrEqual(0);
            expect(end).toBeGreaterThan(start);
            const script = `tailscale() {
  case "$1" in
    up)
      case "$*" in *--exit-node=*) return 1 ;; esac
      touch "$JOINED" ;;
    ip) test -f "$JOINED"; echo 100.64.0.2 ;;
    set)
      test -f "$JOINED"
      test "$FAIL_SELECTION" != true
      case "$*" in *"--exit-node=$EXIT_NODE --exit-node-allow-lan-access"*) : ;; *) return 1 ;; esac ;;
    *) return 2 ;;
  esac
}
TS_AUTHKEY=synthetic
${got.slice(start, end)}
echo ready
`;
            const result = spawnSync("bash", ["-euo", "pipefail", "-c", script], {
              encoding: "utf8",
              timeout: 5000,
              env: {
                ...process.env,
                JOINED: join(dir, "joined"),
                EXIT_NODE: exitNode,
                FAIL_SELECTION: String(fail),
              },
            });
            expect(result.error).toBeUndefined();
            expect(result.status === 0).toBe(!fail);
            expect(result.stdout.includes("ready")).toBe(!fail);
          } finally {
            rmSync(dir, { recursive: true, force: true });
          }
        }
      }
    },
  );

  it("adds Tailscale setup only when requested", () => {
    const plain = cloudInit(config);
    expect(plain).not.toContain("tailscale up");
    const got = cloudInit({
      ...config,
      sshUser: "runner",
      tailscale: true,
      tailscaleTags: ["tag:crabbox"],
      tailscaleHostname: "crabbox-blue-lobster",
      tailscaleAuthKey: "tskey-secret",
      tailscaleExitNode: "mac-studio.tailnet.ts.net",
      tailscaleExitNodeAllowLanAccess: true,
    });
    expect(got).not.toContain("https://tailscale.com/install.sh");
    expect(got).toContain(
      "https://pkgs.tailscale.com/stable/${TS_DIST_ID}/${TS_CODENAME}.noarmor.gpg",
    );
    expect(got).toContain("3e03dacf222698c60b8e2f990b809ca1b3e104de127767864284e6c228f1fb39");
    expect(got).toContain(
      "deb [signed-by=/usr/share/keyrings/tailscale-archive-keyring.gpg] https://pkgs.tailscale.com/stable/%s %s main",
    );
    expect(got).toContain("retry apt-get install -y --no-install-recommends tailscale");
    expect(got).not.toContain("tailscale_${TS_VERSION}_${TS_ARCH}.tgz");
    expect(got).toContain("systemctl disable crabbox-tailscale-logout.service");
    expect(got).not.toContain("tailscale logout");
    expect(got).not.toContain("WantedBy=halt.target reboot.target shutdown.target");
    expect(got).toContain("install -d -m 0750 -o 'runner' -g 'runner' /var/lib/crabbox");
    expect(got).toContain(
      "printf '%s' \"$TS_AUTHKEY\" | tailscale up --auth-key=file:/dev/stdin --hostname='crabbox-blue-lobster' --advertise-tags='tag:crabbox'",
    );
    const upAt = got.indexOf("tailscale up ");
    const joinedAt = got.indexOf('test -n "$ts_ip"');
    const setAt = got.indexOf("tailscale set --exit-node=");
    expect(upAt).toBeGreaterThanOrEqual(0);
    expect(joinedAt).toBeGreaterThan(upAt);
    expect(setAt).toBeGreaterThan(joinedAt);
    const upLine = got.slice(upAt, got.indexOf("\n", upAt));
    expect(upLine).not.toContain("--exit-node");
    expect(got).toContain(
      "tailscale set --exit-node='mac-studio.tailnet.ts.net' --exit-node-allow-lan-access",
    );
    expect(got).not.toContain('--auth-key="$TS_AUTHKEY"');
    expect(got).toContain(
      "printf '%s\\n' 'crabbox-blue-lobster' > /var/lib/crabbox/tailscale-hostname",
    );
    expect(got).toContain(
      "tailscale version 2>/dev/null | head -n1 > /var/lib/crabbox/tailscale-version",
    );
    expect(got).toContain(
      "jq -r '.Self.ID // .Self.NodeID // .Self.StableID // empty' /var/lib/crabbox/tailscale-status.json > /var/lib/crabbox/tailscale-device-id",
    );
    expect(got).toContain(
      "printf '%s\\n' 'mac-studio.tailnet.ts.net' > /var/lib/crabbox/tailscale-exit-node",
    );
    expect(got).toContain(
      "printf '%s\\n' 'true' > /var/lib/crabbox/tailscale-exit-node-allow-lan-access",
    );
    expect(got).toContain("chown 'runner:runner' /var/lib/crabbox/tailscale-* || true");
    expect(got).toContain("test -s /var/lib/crabbox/tailscale-ipv4");
    expect(got).toContain("grep -Eq '^100\\.' /var/lib/crabbox/tailscale-ipv4");
  });

  it("can install a pinned static Tailscale build with checksums", () => {
    const got = cloudInit({
      ...config,
      tailscale: true,
      tailscaleTags: ["tag:crabbox"],
      tailscaleHostname: "crabbox-blue-lobster",
      tailscaleAuthKey: "tskey-secret",
      tailscaleInstallMode: "pinned",
      tailscaleVersion: "1.98.4",
      tailscaleSHA256: {
        amd64: "amd64sum",
        arm64: "arm64sum",
      },
    });
    expect(got).not.toContain("https://tailscale.com/install.sh");
    expect(got).toContain("TS_VERSION='1.98.4'");
    expect(got).toContain("x86_64) TS_ARCH=amd64; TS_SHA256='amd64sum'");
    expect(got).toContain("aarch64|arm64) TS_ARCH=arm64; TS_SHA256='arm64sum'");
    expect(got).toContain(
      "https://pkgs.tailscale.com/stable/tailscale_${TS_VERSION}_${TS_ARCH}.tgz",
    );
    expect(got).toContain("sha256sum -c -");
    expect(got).toContain("/etc/systemd/system/tailscaled.service");
  });

  it("builds Windows EC2Launch user data for managed VNC", () => {
    const input = {
      ...config,
      target: "windows",
      desktop: true,
      workRoot: "C:\\crabbox",
    } as const;
    expect(awsUserData(input)).toContain("version: 1.1");
    expect(awsUserData(input)).toContain("task: enableOpenSsh");
    const got = windowsBootstrapPowerShell(input);
    expect(got).toContain("function Assert-CrabboxFileSHA256");
    expect(got).toContain("Get-FileHash -LiteralPath $Path -Algorithm SHA256");
    expect(got).toContain("OpenSSH-Win64.zip");
    expect(got).toContain("0ca131f3a78f404dc819a6336606caec0db1663a692ccc3af1e90232706ada54");
    expect(got).toContain("install-sshd.ps1");
    expect(got).toContain("administrators_authorized_keys");
    expect(got).toContain("Match Group administrators");
    expect(got).toContain("$sshPorts = @('2222', '22')");
    expect(got).toContain("sshd_config");
    expect(got).toContain("Port $port");
    expect(got).toContain("Subsystem sftp internal-sftp");
    expect(got).toContain("HostKey __PROGRAMDATA__/ssh/ssh_host_ed25519_key");
    expect(got).toContain("PubkeyAuthentication yes");
    expect(got).toContain("PasswordAuthentication no");
    expect(got).toContain("Start-Process -FilePath $sshKeygen");
    expect(got).toContain('$sshKeygen = Resolve-CrabboxOpenSSHCommand "ssh-keygen.exe"');
    expect(got).toContain("foreach ($root in @($openSSHInstallRoot, $openSSHSystemRoot))");
    expect(got).toContain('$openSSHSystemRoot = Join-Path $env:WINDIR "System32\\OpenSSH"');
    expect(got).toContain('-q -t ed25519 -N "" -f "');
    expect(got).toContain("$hostKey + '\"'");
    expect(got).toContain("& $sshKeygen -A");
    expect(got).toContain("sshd failed to start with generated sshd_config");
    expect(got).toContain("crabbox-sshd-$port");
    expect(got).toContain("tightvnc-2.8.85-gpl-setup-64bit.msi");
    expect(got).toContain("d8fbed7b27ebab86df6f780f6e86f723668f3715cee521ccaa4568812aef5f3e");
    expect(got).toContain("4666c08263a3d9e2b2631cc27a4b4b4fac67ce9815470b8fe10219dc09bd8b1f");
    expect(got).toContain("NewNetworkWindowOff");
    expect(got).toContain("DoNotOpenServerManagerAtLogon");
    expect(got).toContain("VALUE_OF_PASSWORD=$vncPassword");
    expect(got).toContain("VALUE_OF_ALLOWLOOPBACK=1");
    expect(got).toContain("CrabboxUserVNC");
    expect(got).toContain("crabbox-user-vnc.cmd");
    expect(got).toContain("start-user-vnc.ps1");
    expect(got).toContain("Set-Service -StartupType Automatic");
    expect(got).toContain("Start-Service -Name tvnserver");
    expect(got).not.toContain("/SC ONLOGON");
    expect(got).not.toContain("Set-TightVNCBinaryValue");
    expect(got).not.toContain('reg.exe add "HKCU\\Software\\TightVNC\\Server"');
    expect(got).toContain("New-CrabboxPassword");
    expect(got).toContain("${userSID}:F");
    expect(got).toContain("$credentialPaths = @($passwordPath)");
    expect(got).toContain("$credentialPaths += $passwordMirrorPath");
    expect(got).toContain(
      'icacls.exe $credentialPath /inheritance:r /grant "*${userSID}:F" /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F"',
    );
    expect(got).toContain("C:\\ProgramData\\crabbox\\windows.username");
    expect(got).toContain("AutoAdminLogon");
    expect(got).toContain("PrivacyConsentStatus");
    expect(got).toContain("SkipMachineOOBE");
    expect(got).toContain("EnableFirstLogonAnimation");
    expect(got).toContain("DefaultDomainName");
    expect(got).toContain("Restart-Computer -Force");
    expect(got).toContain("exit 0");
    expect(got.indexOf("Assert-CrabboxFileSHA256 $openSSHZip")).toBeLessThan(
      got.indexOf("Expand-Archive -LiteralPath $openSSHZip"),
    );
    expect(got.indexOf("Assert-CrabboxFileSHA256 $gitInstaller")).toBeLessThan(
      got.indexOf("Start-Process -FilePath $gitInstaller"),
    );
    expect(got.indexOf("Assert-CrabboxFileSHA256 $tightVNCInstaller")).toBeLessThan(
      got.indexOf("Start-Process -FilePath msiexec.exe"),
    );
    expect(got.indexOf("$credentialPaths += $passwordMirrorPath")).toBeLessThan(
      got.indexOf("foreach ($credentialPath in $credentialPaths)"),
    );
    const setupIndex = got.indexOf(
      "Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath",
    );
    const restartIndex = got.indexOf("Restart-Computer -Force");
    expect(setupIndex).toBeGreaterThanOrEqual(0);
    expect(setupIndex).toBeLessThan(restartIndex);
  });

  it("builds Windows core bootstrap without desktop/VNC", () => {
    const input = {
      ...config,
      target: "windows",
      workRoot: "C:\\crabbox",
    } as const;
    const got = windowsBootstrapPowerShell(input);
    expect(got).toContain("function Assert-CrabboxFileSHA256");
    expect(got).toContain("OpenSSH-Win64.zip");
    expect(got).toContain("0ca131f3a78f404dc819a6336606caec0db1663a692ccc3af1e90232706ada54");
    expect(got).toContain("Git-2.56.1.2-64-bit.exe");
    expect(got).toContain("4666c08263a3d9e2b2631cc27a4b4b4fac67ce9815470b8fe10219dc09bd8b1f");
    expect(got).toContain("$passwordPath = $windowsPasswordPath");
    expect(got).toContain("$credentialPaths = @($passwordPath)");
    expect(got).toContain("PubkeyAuthentication yes");
    expect(got).toContain("PasswordAuthentication no");
    expect(got).toContain(
      'icacls.exe $credentialPath /inheritance:r /grant "*${userSID}:F" /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F"',
    );
    expect(got).toContain("Restart-Service sshd -Force");
    expect(got).toContain("Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath");
    const setupIndex = got.indexOf(
      "Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath",
    );
    const restartIndex = got.indexOf("Restart-Service sshd -Force");
    const nodeIndex = got.indexOf("\nEnsure-CrabboxNode\n");
    const pathIndex = got.lastIndexOf('SetEnvironmentVariable("Path", $machinePath, "Machine")');
    expect(nodeIndex).toBeGreaterThan(0);
    expect(pathIndex).toBeGreaterThan(nodeIndex);
    expect(restartIndex).toBeGreaterThan(pathIndex);
    expect(setupIndex).toBeGreaterThanOrEqual(0);
    expect(setupIndex).toBeLessThan(restartIndex);
    expect(got).not.toContain("tightvnc-2.8.85-gpl-setup-64bit.msi");
    expect(got).not.toContain("C:\\ProgramData\\crabbox\\vnc.password");
    expect(got).not.toContain("CrabboxUserVNC");
    expect(got).not.toContain("AutoAdminLogon");
    expect(got).not.toContain("Restart-Computer -Force");
    expect(got).not.toContain("*S-1-5-32-545:");
    expect(got).not.toContain("Authenticated Users");
  });

  it("builds Windows WSL2 bootstrap without desktop/VNC", () => {
    const input = {
      ...config,
      target: "windows",
      windowsMode: "wsl2",
      workRoot: "/work/crabbox",
    } as const;
    // Inspect the embedded shell text after unescaping its PowerShell literal.
    const got = windowsBootstrapPowerShell(input).replaceAll("''", "'");
    expect(got).toContain("$workRoot = 'C:\\crabbox'");
    expect(got).toContain("C:\\ProgramData\\crabbox\\windows.password");
    expect(got).toContain("Microsoft-Windows-Subsystem-Linux");
    expect(got).toContain("VirtualMachinePlatform");
    expect(got).toContain("HypervisorPlatform");
    expect(got).toContain("bcdedit.exe /set hypervisorlaunchtype auto");
    expect(got).toContain("wsl.3.0.5.0.x64.msi");
    expect(got).toContain("wsl.exe --update --web-download");
    expect(got).toContain("wsl.exe --set-default-version 2");
    expect(got).toContain(
      "https://cloud-images.ubuntu.com/wsl/releases/24.04/20240423/ubuntu-noble-wsl-amd64-wsl.rootfs.tar.gz",
    );
    expect(got).toContain("8251e27ffff381a4af5f41dcb94d867de3e0d9774a9241908ab34555d99315ea");
    expect(got).toContain("Assert-CrabboxFileSHA256 $wslRootfsDownload");
    expect(got).toContain("Assert-CrabboxFileSHA256 $wslRootfs");
    expect(got).toContain("$wslRootfsMinBytes = 100 * 1024 * 1024");
    expect(got).toContain("curl.exe -fL --retry 8");
    expect(got).toContain("downloaded WSL rootfs is incomplete");
    expect(got).toContain("wsl.exe --import $wslDistro $wslRoot $wslRootfs --version 2");
    expect(got).toContain("wsl.exe --set-default $wslDistro");
    expect(got).toContain("mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc");
    expect(got).toContain("test -w /proc/sys/fs/binfmt_misc/register");
    expect(got).toContain(":WSLInterop:M::MZ::/init:PF");
    expect(got).toContain("trufflehog_version='3.100.1'");
    expect(got).toContain("trufflehog_${trufflehog_version}_linux_amd64.tar.gz");
    expect(got).toContain("b2460688116f29ce33f1afe16d14fef3fa3db928e74ba55a6c9fed392c60ad69");
    expect(got).toContain("sha256sum -c -");
    expect(got).toContain('mv -f "$trufflehog_candidate" /usr/local/bin/trufflehog');
    expect(got).toContain("trufflehog --no-update --version >/dev/null");
    const nodeInstall = got.indexOf(
      "bash /var/lib/crabbox/install-linux-developer-tools.sh --node-only",
    );
    const readyScript = got.indexOf("cat >/usr/local/bin/crabbox-ready <<");
    expect(nodeInstall).toBeGreaterThan(got.indexOf("$linuxSetup = "));
    expect(readyScript).toBeGreaterThan(nodeInstall);
    expect(got.slice(readyScript)).toContain("node --version >/dev/null");
    expect(got.slice(readyScript)).toContain("npm --version >/dev/null");
    expect(got).toContain("test -e /proc/sys/fs/binfmt_misc/WSLInterop");
    expect(got).toContain("test -w '/work/crabbox'");
    expect(got).toContain("PubkeyAuthentication yes");
    expect(got).toContain("PasswordAuthentication no");
    expect(got.lastIndexOf("Assert-CrabboxFileSHA256 $wslRootfs")).toBeLessThan(
      got.indexOf("wsl.exe --import $wslDistro"),
    );
    const setupIndex = got.indexOf(
      "Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath",
    );
    const restartIndex = got.lastIndexOf("Restart-Service sshd -Force");
    expect(setupIndex).toBeGreaterThanOrEqual(0);
    expect(setupIndex).toBeLessThan(restartIndex);
    expect(got).not.toContain("tightvnc-2.8.85-gpl-setup-64bit.msi");
    expect(got).not.toContain("C:\\ProgramData\\crabbox\\vnc.password");
    expect(got).not.toContain("CrabboxUserVNC");
    expect(got).not.toContain("AutoAdminLogon");
  });

  it("builds Azure Windows extension bootstrap without restart", () => {
    const input = {
      ...config,
      provider: "azure",
      target: "windows",
      workRoot: "C:\\crabbox",
      sshPublicKey: "ssh-rsa test",
    } as const;
    const got = azureWindowsBootstrapPowerShell(input);
    expect(got).toContain("OpenSSH-Win64.zip");
    expect(got).toContain("Git-2.56.1.2-64-bit.exe");
    expect(got).toContain("administrators_authorized_keys");
    expect(got).toContain("Match Group administrators");
    expect(got).toContain("$sshPorts = @('2222', '22')");
    expect(got).toContain("PasswordAuthentication no");
    expect(got).toContain("Subsystem sftp internal-sftp");
    expect(got).toContain("ssh_host_ed25519_key");
    expect(got).toContain("Restart-Service sshd -Force");
    expect(got).toContain("Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath");
    expect(got).not.toContain("Restart-Computer");
    expect(got).not.toContain("tightvnc");
  });

  it("leaves Azure Windows desktop restart to the SSH bootstrap", () => {
    const input = {
      ...config,
      provider: "azure",
      target: "windows",
      desktop: true,
      workRoot: "C:\\crabbox",
      sshPublicKey: "ssh-rsa test",
    } as const;
    const got = azureWindowsBootstrapPowerShell(input);
    expect(got).toContain("PasswordAuthentication no");
    expect(got).not.toContain("Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath");
    expect(got).not.toContain("Restart-Computer");
    expect(got).not.toContain("tightvnc");
  });

  it("builds macOS user data for managed screen sharing", () => {
    const got = awsUserData({
      ...config,
      target: "macos",
      sshUser: "ec2-user",
      workRoot: "/Users/ec2-user/crabbox",
    });
    expect(got).toContain("#!/bin/bash");
    expect(got).toContain("/Users/ec2-user/crabbox");
    expect(got).toContain("/var/db/crabbox/vnc.password");
    expect(got).toContain("set +o pipefail");
    expect(got).toContain("set -o pipefail");
    expect(got).toContain("failed to generate vnc password");
    expect(got).toContain("crabbox_public_key='ssh-ed25519 test'");
    expect(got).toContain("authorized_keys");
    expect(got).toContain("crabbox_ssh_ports=('2222' '22')");
    expect(got).toContain("printf 'Port %s\\n' \"$port\"");
    expect(got).toContain("systemsetup -setremotelogin on");
    expect(got).toContain("com.openssh.sshd");
    expect(got).toContain("com.apple.screensharing");
    expect(got).toContain("/usr/local/bin/crabbox-ready");
    expect(got).toContain("node_version=24.22.3");
    expect(got).toContain("UsePAM yes");
    expect(got).toContain("KbdInteractiveAuthentication no");
    expect(got).toContain("node_arch=x64");
    expect(got).toContain("node_arch=arm64");
    expect(got).toContain("shasum -a 256 -c -");
    expect(got).toContain("node --version >/dev/null");
    expect(got).toContain("npm --version >/dev/null");
  });
});

it("keeps WSL here-string terminators inside work roots as data", (context) => {
  if (
    spawnSync("pwsh", ["-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()"], {
      timeout: 10_000,
    }).status !== 0
  ) {
    context.skip();
  }
  const workRoot = "/work/‘’‚‛“”„$(`n)\n'@\nthrow 'injected'\n@'\n’@\nthrow 'injected'\n@‘\nend";
  const source = windowsBootstrapPowerShell({
    ...config,
    target: "windows",
    windowsMode: "wsl2",
    workRoot,
  });
  const directory = mkdtempSync(join(tmpdir(), "crabbox-wsl-quotes-"));
  try {
    const file = join(directory, "bootstrap.ps1");
    writeFileSync(file, "\ufeff" + source);
    const result = spawnSync(
      "pwsh",
      [
        "-NoProfile",
        "-NonInteractive",
        "-Command",
        `
      $tokens=$null; $errors=$null
      $ast=[System.Management.Automation.Language.Parser]::ParseFile(${psQuote(file)},[ref]$tokens,[ref]$errors)
      if ($errors.Count) { throw ($errors | Out-String) }
      $node=$ast.Find({ param($n) $n -is [System.Management.Automation.Language.AssignmentStatementAst] -and $n.Left.Extent.Text -eq '$linuxSetup' },$true)
      $literal=$node.Right.Expression
      if ($literal -isnot [System.Management.Automation.Language.StringConstantExpressionAst]) { throw 'WSL setup must be a constant string' }
      [Console]::Out.Write([Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($literal.Value)))
    `,
      ],
      { encoding: "utf8", timeout: 30000 },
    );
    expect(result.status).toBe(0);
    const setup = Buffer.from(result.stdout.trim(), "base64").toString("utf8");
    const quotedRoot = "'" + workRoot.replaceAll("'", "'\\''") + "'";
    for (const command of ["mkdir -p ", "test -w "]) expect(setup).toContain(command + quotedRoot);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
  // Cold pwsh starts on CI runners exceed the 5 s default; cover the probe and the 30 s parse.
}, 60_000);

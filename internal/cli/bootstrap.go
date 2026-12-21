package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func awsUserData(cfg Config, publicKey string) string {
	switch cfg.TargetOS {
	case targetWindows:
		return windowsUserData(cfg, publicKey)
	case targetMacOS:
		return macOSUserData(cfg, publicKey)
	default:
		aptConfig, sandboxBootstrap := "", ""
		if cfg.TargetOS == targetLinux && cfg.OSImage == "ubuntu:26.04" &&
			cfg.AWSAMI == "" && cfg.AWSSnapshot == "" && effectiveArchitectureForConfig(cfg) == ArchitectureAMD64 {
			// Only stock Canonical images use this policy; custom images own their sources.
			// cloud-init copies primary into security unless security is explicit.
			aptConfig = `apt:
  primary:
    - arches: [amd64]
      uri: https://archive.ubuntu.com/ubuntu/
  security:
    - arches: [amd64]
      uri: http://security.ubuntu.com/ubuntu/
`
			if !cfg.Desktop && !cfg.Browser {
				sandboxBootstrap = indentCloudInitRuncmd(sharedLinuxOptionalPackages())
			}
			sandboxBootstrap += `    crabbox_install_packages bubblewrap
    runuser -u ` + shellQuote(cfg.SSHUser) + ` -- timeout 15s /usr/bin/bwrap --unshare-user --unshare-net --ro-bind / / -- /bin/true`
		}
		return cloudInitWithExtras(cfg, publicKey, cloudInitExtras{
			config: aptConfig, bootstrap: sandboxBootstrap, writeFiles: awsLinuxWorkloadTempFile(cfg),
		})
	}
}

func awsLinuxWorkloadTempFile(cfg Config) string {
	profile := sharedAwsLinuxWorkloadTemp(cfg.SSHUser, strings.TrimRight(cfg.WorkRoot, "/"))
	return `  - path: /etc/profile.d/crabbox-workload-tmp.sh
    permissions: '0644'
    content: |
` + indentCloudInitScriptFile(indentCloudInitRuncmd(profile))
}

func cloudInit(cfg Config, publicKey string) string {
	return cloudInitWithExtras(cfg, publicKey, cloudInitExtras{})
}

type cloudInitExtras struct {
	config          string
	bootcmd         string
	beforeBootstrap string
	bootstrap       string
	writeFiles      string
}

func cloudInitWithExtras(cfg Config, publicKey string, extras cloudInitExtras) string {
	portLines := ""
	for _, port := range sshPortCandidates(cfg.SSHPort, cfg.SSHFallbackPorts) {
		portLines += fmt.Sprintf("      Port %s\n", port)
	}
	readyChecks := cloudInitOptionalReadyChecks(cfg)
	writeFiles := extras.writeFiles + cloudInitOptionalWriteFiles(cfg)
	bootstrap := cloudInitOptionalBootstrap(cfg)
	if extras.bootstrap != "" {
		if bootstrap != "" {
			bootstrap += "\n"
		}
		bootstrap += extras.bootstrap
	}
	bootcmd := sharedLinuxBootstrapStart()
	if extras.bootcmd != "" {
		bootcmd += "\n" + extras.bootcmd
	}
	yamlSSHUser := yamlInlineString(cfg.SSHUser)
	yamlPublicKey := yamlInlineString(publicKey)
	shellSSHUser := shellQuote(cfg.SSHUser)
	shellWorkRoot := shellQuote(cfg.WorkRoot)
	// Optional services retain cloud-final ordering; the minimal path finishes early.
	finish := "    retry /usr/local/lib/crabbox-ready-checks\n    touch /var/lib/crabbox/bootstrapped\n"
	core := `    #!/bin/bash
    exec > >(tee -a /var/log/cloud-init-output.log) 2>&1
` + indentCloudInitRuncmd(extras.beforeBootstrap) + indentCloudInitRuncmd(sharedLinuxBootstrapPrelude()) + indentCloudInitRuncmd(sharedLinuxSSHRestart()) + indentCloudInitRuncmd(linuxMinimalReadinessBootstrap) + "\n" + fmt.Sprintf(`    mkdir -p %[1]s /var/cache/crabbox/pnpm /var/cache/crabbox/npm
`, shellWorkRoot) + indentCloudInitRuncmd(sharedLinuxOwnershipRepair(cfg.SSHUser, []string{cfg.WorkRoot, "/var/cache/crabbox"})) + `    install -d /var/lib/crabbox
` + indentCloudInitRuncmd(sharedLinuxSSHRestart()) + cloudInitEarlyBootstrap(cfg) + "\n"
	final := "    systemctl start crabbox-bootstrap.service\n"
	workspaceAfter := "crabbox-bootstrap.service cloud-config.service"
	core += indentCloudInitRuncmd(sharedLinuxBootstrapActivate())
	if bootstrap == "" {
		core += finish
	} else {
		final += indentCloudInitRuncmd(sharedLinuxBootstrapPrelude()) + bootstrap + "\n" + finish
		workspaceAfter += " cloud-final.service"
	}
	return fmt.Sprintf(`#cloud-config
package_update: false
package_upgrade: false
%[11]susers:
  - name: %[1]s
    groups: sudo
    shell: /bin/bash
    sudo: ['ALL=(ALL) NOPASSWD:ALL']
    ssh_authorized_keys:
      - %[2]s
bootcmd:
  - |
%[10]s
write_files:
  - path: /etc/ssh/sshd_config.d/99-crabbox-port.conf
    permissions: '0644'
    content: |
%[4]s
      PasswordAuthentication no
  - path: /usr/local/bin/crabbox-ready
    permissions: '0755'
    content: |
      #!/bin/sh
      set -eu
      test -f /var/lib/crabbox/bootstrapped
      exec /usr/local/lib/crabbox-ready-checks
  - path: /usr/local/lib/crabbox-ready-checks
    permissions: '0755'
    content: |
      #!/bin/sh
      set -eu
      git --version
      rsync --version >/dev/null
      curl --version >/dev/null
      jq --version >/dev/null
      tmux -V >/dev/null
      flock --version >/dev/null
      test -w %[3]s
%[5]s
  - path: /etc/systemd/system/crabbox-workspace-ready.service
    permissions: '0644'
    content: |
      [Unit]
      Description=Crabbox workspace per-boot readiness
      After=%[12]s
      ConditionPathExists=/var/lib/crabbox/bootstrapped

      [Service]
      Type=oneshot
      ExecStart=/usr/local/bin/crabbox-ready
      ExecStart=/usr/bin/install -d /run/crabbox
      ExecStart=/usr/bin/touch /run/crabbox/workspace-ready

      [Install]
      WantedBy=cloud-init.target
%[6]s
  - path: /usr/local/lib/crabbox-bootstrap.sh
    permissions: '0700'
    content: |
%[9]s
runcmd:
  - |
    bash -euxo pipefail <<'BOOT'
%[8]s
    BOOT
`, yamlSSHUser, yamlPublicKey, shellWorkRoot, portLines, readyChecks, writeFiles, shellSSHUser, final, indentCloudInitScriptFile(core), indentCloudInitRuncmd(bootcmd), extras.config, workspaceAfter)

}

func indentCloudInitScriptFile(script string) string {
	return "  " + strings.ReplaceAll(strings.TrimRight(script, "\n"), "\n", "\n  ") + "\n"
}

func CloudInitUserData(cfg Config, publicKey string) string {
	return cloudInit(cfg, publicKey)
}

// LinuxAptQuiesce is an early boot guard for provisioned Linux guests only.
// Provider-owned cloud-init renderers must not apply it to operator-owned hosts.
func LinuxAptQuiesce() string {
	return sharedLinuxAptQuiesce()
}

// LinuxAptWait lets active scheduled updates finish before explicit installs.
// Call after bootcmd, where waiting on systemd boot ordering is safe.
func LinuxAptWait() string {
	return sharedLinuxAptWait()
}

func yamlInlineString(value string) string {
	return strconv.Quote(value)
}

func windowsUserData(cfg Config, publicKey string) string {
	_ = cfg
	_ = publicKey
	return `version: 1.1
tasks:
- task: enableOpenSsh
`
}

func windowsBootstrapHeaderPowerShell(cfg Config, publicKey, workRoot string) string {
	script := sharedWindowsHeader(cfg.SSHUser, publicKey, workRoot, sshPortCandidates(cfg.SSHPort, cfg.SSHFallbackPorts))
	// An omitted mode retains the native default; WSL2 owns a separate Linux runtime.
	if cfg.WindowsMode != windowsModeWSL2 {
		script += sharedWindowsRuntime() + sharedWindowsRuntimeGate() + sharedWindowsNodeInstall() + sharedWindowsDetachInstall()
	}
	return script
}

func WindowsBootstrapPowerShell(cfg Config, publicKey string) string {
	script := windowsBootstrapHeaderPowerShell(cfg, publicKey, windowsBootstrapWorkRoot(cfg)) +
		windowsManagedCorePreludePowerShell(cfg) +
		sharedWindowsCore()
	if cfg.WindowsMode == windowsModeWSL2 {
		return script + windowsWSL2BootstrapPowerShell(cfg)
	}
	if cfg.Desktop {
		return script + windowsDesktopBootstrapPowerShell()
	}
	return script + sharedWindowsFinalize()
}

func windowsBootstrapWorkRoot(cfg Config) string {
	if cfg.WindowsMode == windowsModeWSL2 {
		return defaultWindowsWorkRoot
	}
	if cfg.WorkRoot != "" {
		return cfg.WorkRoot
	}
	return defaultWindowsWorkRoot
}

func windowsWSLWorkRoot(cfg Config) string {
	if cfg.WorkRoot != "" {
		return cfg.WorkRoot
	}
	return defaultPOSIXWorkRoot
}

func windowsManagedCorePreludePowerShell(cfg Config) string {
	if cfg.WindowsMode == windowsModeNormal && cfg.Desktop {
		return sharedWindowsDesktopPrelude()
	}
	return sharedWindowsNativePrelude()
}

func windowsWSL2BootstrapPowerShell(cfg Config) string {
	workRoot := windowsWSLWorkRoot(cfg)
	headless := ""
	if !cfg.Desktop && !cfg.Browser {
		// WSLg can stall headless distro launches from Windows service sessions.
		headless = `$managedWSLConfig = Set-CrabboxWSLConfigValue $managedWSLConfig 'wsl2' 'guiApplications=false'`
	}
	return `
	$wslConfigChanged = $false
` + strings.ReplaceAll(windowsWSL2ConfigPowerShell, "@HEADLESS_CONFIG@", headless) + `
	$wslDistro = "Crabbox"
	$wslRoot = "C:\ProgramData\crabbox\wsl\Crabbox"
	$wslRootfs = "C:\ProgramData\crabbox\wsl\ubuntu-noble-wsl-amd64.rootfs.tar.gz"
	$wslRootfsDownload = "$wslRootfs.download"
	$wslRootfsMinBytes = 100 * 1024 * 1024
	$wslSetup = "C:\ProgramData\crabbox\wsl\linux-setup.sh"
	$wslFeaturesMarker = "C:\ProgramData\crabbox\wsl-features-rebooted"
	$wslKernelMarker = "C:\ProgramData\crabbox\wsl-kernel-rebooted"
	Remove-Item -Force -LiteralPath $setupCompletePath -ErrorAction SilentlyContinue
	function Restart-CrabboxBootstrap($MarkerPath) {
	  Set-Content -NoNewline -Encoding ASCII -Path $MarkerPath -Value (Get-Date).ToString("o")
	  Restart-Computer -Force
	  exit 0
	}
	$needsFeatureReboot = $false
	foreach ($feature in @("Microsoft-Windows-Subsystem-Linux", "VirtualMachinePlatform", "HypervisorPlatform")) {
	  $state = (Get-WindowsOptionalFeature -Online -FeatureName $feature -ErrorAction SilentlyContinue).State
	  if ($state -ne "Enabled") {
	    dism.exe /online /enable-feature /featurename:$feature /all /norestart | Out-Host
	    if ($LASTEXITCODE -ne 0 -and $LASTEXITCODE -ne 3010) { throw "enable $feature failed with exit $LASTEXITCODE" }
	    $needsFeatureReboot = $true
	  }
	}
	bcdedit.exe /set hypervisorlaunchtype auto | Out-Host
	if ($LASTEXITCODE -ne 0) { throw "bcdedit hypervisorlaunchtype failed with exit $LASTEXITCODE" }
	if ($needsFeatureReboot -and -not (Test-Path -LiteralPath $wslFeaturesMarker)) {
	  Restart-CrabboxBootstrap $wslFeaturesMarker
	}
` + sharedWindowsWslPackage() + `
	if ($wslConfigChanged) {
	  wsl.exe --shutdown | Out-Host
	  if ($LASTEXITCODE -ne 0) { throw "apply managed WSL configuration failed with exit $LASTEXITCODE" }
	}
	wsl.exe --set-default-version 2 | Out-Host
	if ($LASTEXITCODE -ne 0) { throw "wsl --set-default-version 2 failed with exit $LASTEXITCODE" }
	$distros = (wsl.exe --list --quiet 2>$null) -join [Environment]::NewLine
	if ($distros -notmatch "(?m)^$([Regex]::Escape($wslDistro))$") {
	  New-Item -ItemType Directory -Force -Path (Split-Path -Parent $wslRoot), $wslRoot | Out-Null
	  if ((Test-Path -LiteralPath $wslRootfs) -and ((Get-Item -LiteralPath $wslRootfs).Length -lt $wslRootfsMinBytes)) {
	    Remove-Item -Force -LiteralPath $wslRootfs
	  }
	  if (-not (Test-Path -LiteralPath $wslRootfs)) {
	    Remove-Item -Force -LiteralPath $wslRootfsDownload -ErrorAction SilentlyContinue
	    Retry {
	      $expectedLength = 0
	      try {
	        $head = Invoke-WebRequest -Uri ` + psQuote(ubuntuWSLRootFSURL) + ` -Method Head -UseBasicParsing
	        if ($head.Headers.ContainsKey("Content-Length")) {
	          [void][Int64]::TryParse(($head.Headers["Content-Length"] | Select-Object -First 1), [ref]$expectedLength)
	        }
	      } catch {
	        $expectedLength = 0
	      }
	      if (Get-Command curl.exe -ErrorAction SilentlyContinue) {
	        & curl.exe -fL --retry 8 --retry-delay 5 --connect-timeout 30 --speed-time 30 --speed-limit 1024 -o $wslRootfsDownload ` + psQuote(ubuntuWSLRootFSURL) + `
	        if ($LASTEXITCODE -ne 0) { throw "download WSL rootfs failed with exit $LASTEXITCODE" }
	      } else {
	        Invoke-WebRequest -Uri ` + psQuote(ubuntuWSLRootFSURL) + ` -OutFile $wslRootfsDownload -UseBasicParsing
	      }
	      $actualLength = (Get-Item -LiteralPath $wslRootfsDownload).Length
	      if ($actualLength -lt $wslRootfsMinBytes) { throw "downloaded WSL rootfs is incomplete" }
	      if ($expectedLength -gt 0 -and $actualLength -ne $expectedLength) {
	        throw "downloaded WSL rootfs is incomplete: $actualLength of $expectedLength bytes"
	      }
	      Assert-CrabboxFileSHA256 $wslRootfsDownload ` + psQuote(ubuntuWSLRootFSSHA256) + `
	    }
	    Move-Item -Force -LiteralPath $wslRootfsDownload -Destination $wslRootfs
	  }
	  Assert-CrabboxFileSHA256 $wslRootfs ` + psQuote(ubuntuWSLRootFSSHA256) + `
	  wsl.exe --import $wslDistro $wslRoot $wslRootfs --version 2 | Out-Host
	  if ($LASTEXITCODE -ne 0) { throw "wsl --import failed with exit $LASTEXITCODE" }
	  wsl.exe --set-default $wslDistro | Out-Host
	  if ($LASTEXITCODE -ne 0) { throw "wsl --set-default failed with exit $LASTEXITCODE" }
	}
	$linuxSetup = ` + psQuote(windowsWSL2LinuxSetup(workRoot)) + `
	$linuxSetup = $linuxSetup.Replace(([string][char]13 + [string][char]10), ([string][char]10))
	[IO.File]::WriteAllText($wslSetup, $linuxSetup, (New-Object Text.UTF8Encoding($false)))
	wsl.exe -d $wslDistro --user root --exec bash /mnt/c/ProgramData/crabbox/wsl/linux-setup.sh
	if ($LASTEXITCODE -ne 0) { throw "WSL setup failed with exit $LASTEXITCODE" }
	wsl.exe --terminate $wslDistro | Out-Host
	if ($LASTEXITCODE -ne 0) { throw "WSL restart failed with exit $LASTEXITCODE" }
	wsl.exe -d $wslDistro --exec /usr/local/bin/crabbox-ready
	if ($LASTEXITCODE -ne 0) { throw "WSL cold-start readiness failed with exit $LASTEXITCODE" }
	Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath -Value (Get-Date).ToString("o")
	Restart-Service sshd -Force
	`
}

func windowsWSL2LinuxSetup(workRoot string) string {
	return `set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
mkdir -p /etc/cloud
# Crabbox owns this distro's setup. WSL datasource discovery can block systemd
# and root login while trying to invoke Windows tools from an SSH session.
touch /etc/cloud/cloud-init.disabled
mkdir -p ` + shellQuote(workRoot) + ` /var/cache/crabbox/pnpm /var/cache/crabbox/npm /var/lib/crabbox
cat >/etc/apt/apt.conf.d/80-crabbox-retries <<'APT'
Acquire::Retries "8";
Acquire::http::Timeout "30";
Acquire::https::Timeout "30";
APT
rm -rf /var/lib/apt/lists/*
apt-get update
apt-get install -y --no-install-recommends ca-certificates curl git jq python3 rsync sudo
if ! id -u crabbox >/dev/null 2>&1; then
  useradd --create-home --user-group --shell /bin/bash crabbox
fi
groupadd -f docker
usermod --append --groups sudo,docker --shell /bin/bash crabbox
test "$(id -u crabbox)" -ne 0
install -d -m 0755 /etc/sudoers.d
printf '%s\n' 'crabbox ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/crabbox
chmod 0440 /etc/sudoers.d/crabbox
visudo -cf /etc/sudoers.d/crabbox
chown -R crabbox:crabbox ` + shellQuote(workRoot) + ` /var/cache/crabbox
# All WSL transports inherit this identity, including staged helpers and rsync.
# Preserve the distro's boot, automount, networking, and interop settings.
python3 - <<'WSL_USER'
import configparser
from pathlib import Path
path = Path('/etc/wsl.conf')
config = configparser.ConfigParser(interpolation=None)
config.optionxform = str
config.read(path)
if not config.has_section('user'):
    config.add_section('user')
config.set('user', 'default', 'crabbox')
with path.open('w') as output:
    config.write(output, space_around_delimiters=False)
WSL_USER
` + sharedLinuxNodeInstall() + sharedWslTruffleHogInstall() + `cat >/usr/local/bin/crabbox-ready <<'READY'
#!/bin/sh
set -eu
test "$(id -u)" -ne 0
test "$(id -un)" = crabbox
test "$HOME" = /home/crabbox
test -w "$HOME"
sudo -n true
test -w /var/cache/crabbox/npm
test -w /var/cache/crabbox/pnpm
git --version >/dev/null
python3 --version >/dev/null
rsync --version >/dev/null
curl --version >/dev/null
jq --version >/dev/null
trufflehog --no-update --version >/dev/null
node --version >/dev/null
npm --version >/dev/null
wslpath -w ` + shellQuote(workRoot) + ` >/dev/null
test -w ` + shellQuote(workRoot) + `
READY
chmod 0755 /usr/local/bin/crabbox-ready
touch /var/lib/crabbox/bootstrapped
sudo -H -u crabbox /usr/local/bin/crabbox-ready`
}

// The lease owns distro lifetime: WSL's client-idle shutdown kills detached
// daemons even while their Linux processes remain active. WSLg stays optional.
const windowsWSL2ConfigPowerShell = `
function Set-CrabboxWSLConfigValue([string]$Text, [string]$Section, [string]$Setting) {
  $result = [Collections.Generic.List[string]]::new()
  $inSection = $false
  $hasSection = $false
  $hasKey = $false
  $keyPattern = '^\s*' + [Regex]::Escape(($Setting -split '=', 2)[0]) + '\s*='
  if ($Text.Length -gt 0) {
    foreach ($line in ($Text -split '\r?\n')) {
      if ($line -match '^\s*\[([^\]]+)\]\s*(?:[;#].*)?$') {
        if ($inSection -and -not $hasKey) { $result.Add($Setting) }
        $inSection = $Matches[1].Trim() -eq $Section
        $hasSection = $hasSection -or $inSection
        $hasKey = $false
      }
      if ($inSection -and $line -match $keyPattern) {
        $result.Add($Setting)
        $hasKey = $true
      } else { $result.Add($line) }
    }
  }
  if (-not $hasSection) { $result.Add('[' + $Section + ']'); $inSection = $true; $hasKey = $false }
  if ($inSection -and -not $hasKey) { $result.Add($Setting) }
  return $result -join [char]10
}
$wslConfigPath = Join-Path $HOME '.wslconfig'
$wslConfig = ''
if (Test-Path -LiteralPath $wslConfigPath) { $wslConfig = [IO.File]::ReadAllText($wslConfigPath) }
$managedWSLConfig = Set-CrabboxWSLConfigValue $wslConfig 'general' 'instanceIdleTimeout=-1'
@HEADLESS_CONFIG@
$wslConfigChanged = $managedWSLConfig -cne $wslConfig
if ($wslConfigChanged) {
  [IO.File]::WriteAllText($wslConfigPath, $managedWSLConfig, [Text.UTF8Encoding]::new($false))
}
`

func windowsDesktopBootstrapPowerShell() string {
	return windowsDesktopLauncherServicePowerShell() + sharedWindowsDesktop()
}

func azureWindowsSnapshotRehydratePowerShell(cfg Config, publicKey string) string {
	workRoot := windowsBootstrapWorkRoot(cfg)
	script := windowsBootstrapHeaderPowerShell(cfg, publicKey, workRoot) +
		windowsManagedCorePreludePowerShell(cfg) +
		azureWindowsSnapshotResetCredentialsPowerShell() +
		sharedWindowsCore()
	if cfg.Desktop {
		return script + azureWindowsSnapshotRotateVNCPasswordPowerShell() + windowsDesktopBootstrapPowerShell()
	}
	return script + sharedWindowsFinalize()
}

func azureWindowsSnapshotRotateVNCPasswordPowerShell() string {
	return `
function ConvertTo-CrabboxVNCPassword([string]$Password) {
  $plain = New-Object byte[] 8
  $bytes = [Text.Encoding]::ASCII.GetBytes($Password)
  [Array]::Copy($bytes, $plain, [Math]::Min($plain.Length, $bytes.Length))
  # VNC's fixed DES key with each byte bit-reversed for the platform DES implementation.
  $key = [byte[]](0xE8, 0x4A, 0xD6, 0x60, 0xC4, 0x72, 0x1A, 0xE0)
  $des = [Security.Cryptography.DES]::Create()
  try {
    $des.Mode = [Security.Cryptography.CipherMode]::ECB
    $des.Padding = [Security.Cryptography.PaddingMode]::None
    $des.Key = $key
    $encryptor = $des.CreateEncryptor()
    try { return $encryptor.TransformFinalBlock($plain, 0, $plain.Length) }
    finally { $encryptor.Dispose() }
  } finally {
    $des.Dispose()
  }
}
$tightVNCServiceKey = "HKLM:\Software\TightVNC\Server"
$vncPassword = (Get-Content -Raw -LiteralPath $vncPasswordPath).Trim()
$encryptedVNCPassword = ConvertTo-CrabboxVNCPassword $vncPassword
Stop-Service -Name tvnserver -Force -ErrorAction SilentlyContinue
New-Item -Force -Path $tightVNCServiceKey | Out-Null
New-ItemProperty -Force -Path $tightVNCServiceKey -Name UseVncAuthentication -PropertyType DWord -Value 1 | Out-Null
New-ItemProperty -Force -Path $tightVNCServiceKey -Name Password -PropertyType Binary -Value $encryptedVNCPassword | Out-Null
New-ItemProperty -Force -Path $tightVNCServiceKey -Name UseControlAuthentication -PropertyType DWord -Value 1 | Out-Null
New-ItemProperty -Force -Path $tightVNCServiceKey -Name ControlPassword -PropertyType Binary -Value $encryptedVNCPassword | Out-Null
New-ItemProperty -Force -Path $tightVNCServiceKey -Name AllowLoopback -PropertyType DWord -Value 1 | Out-Null
New-ItemProperty -Force -Path $tightVNCServiceKey -Name AcceptHttpConnections -PropertyType DWord -Value 0 | Out-Null
`
}

func azureWindowsSnapshotResetCredentialsPowerShell() string {
	return `
$vncPasswordPath = "C:\ProgramData\crabbox\vnc.password"
Remove-Item -LiteralPath $vncPasswordPath, $windowsUsernamePath, $windowsPasswordPath -Force -ErrorAction SilentlyContinue
Get-ChildItem -LiteralPath "$env:ProgramData\ssh" -Filter "ssh_host_*" -File -ErrorAction SilentlyContinue | Remove-Item -Force -ErrorAction SilentlyContinue
`
}

func azureWindowsBootstrapPowerShell(cfg Config, publicKey string) string {
	workRoot := windowsBootstrapWorkRoot(cfg)
	setupComplete := `Set-Content -NoNewline -Encoding ASCII -Path $setupCompletePath -Value (Get-Date).ToString("o")`
	if cfg.Desktop {
		setupComplete = ""
	}
	return windowsBootstrapHeaderPowerShell(cfg, publicKey, workRoot) + `
$passwordPath = Join-Path $base "windows.password"
$usernamePath = Join-Path $base "windows.username"
$passwordMirrorPath = $null
` + sharedWindowsCore() + `
git --version | Out-Null
tar --version | Out-Null
` + setupComplete + `
Restart-Service sshd -Force
`
}

func macOSUserData(cfg Config, publicKey string) string {
	workRoot := cfg.WorkRoot
	if workRoot == "" {
		workRoot = defaultMacOSWorkRoot
	}
	return "#!/bin/bash\nset -euo pipefail\n(\n" + sharedMacOSSSHSession() + ")\n(\n" + sharedMacOSNodeInstall() + ")\n" + sharedMacOS(cfg.SSHUser, publicKey, workRoot, sshPortCandidates(cfg.SSHPort, cfg.SSHFallbackPorts))
}

func cloudInitOptionalReadyChecks(cfg Config) string {
	var b strings.Builder
	if cfg.Tailscale.Enabled {
		b.WriteString("      test -s /var/lib/crabbox/tailscale-ipv4\n")
		b.WriteString("      grep -Eq '^100\\.' /var/lib/crabbox/tailscale-ipv4\n")
	}
	if cfg.Desktop {
		if isWaylandDesktopEnv(cfg.DesktopEnv) {
			b.WriteString("      systemctl is-active --quiet crabbox-desktop.service\n")
			b.WriteString("      systemctl is-active --quiet crabbox-wayvnc.service\n")
		} else {
			b.WriteString("      systemctl is-active --quiet crabbox-xvfb.service\n")
			b.WriteString("      systemctl is-active --quiet crabbox-desktop.service\n")
		}
		// Check the producer separately: POSIX sh has no portable pipefail.
		b.WriteString("      listening_sockets=$(ss -ltn)\n")
		b.WriteString("      printf '%s\\n' \"$listening_sockets\" | grep -q '127.0.0.1:5900'\n")
	}
	if cfg.Browser {
		b.WriteString("      test -s /var/lib/crabbox/browser.env\n")
		b.WriteString("      . /var/lib/crabbox/browser.env\n")
		b.WriteString("      test -x \"$BROWSER\"\n")
		b.WriteString("      \"$BROWSER\" --version >/dev/null\n")
	}
	if cfg.Code {
		b.WriteString("      test -x /usr/local/bin/code-server\n")
		b.WriteString("      /usr/local/bin/code-server --version >/dev/null\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func cloudInitOptionalWriteFiles(cfg Config) string {
	var parts []string
	if files := cloudInitGuestExpiryGuardFiles(cfg); files != "" {
		parts = append(parts, files)
	}
	if cfg.Desktop && isWaylandDesktopEnv(cfg.DesktopEnv) {
		parts = append(parts, cloudInitWaylandDesktopWriteFiles(normalizedDesktopEnv(cfg.DesktopEnv)))
	} else if cfg.Desktop {
		parts = append(parts, `  - path: /etc/systemd/system/crabbox-xvfb.service
    permissions: '0644'
    content: |
      [Unit]
      Description=Crabbox resize-capable TigerVNC display
      After=network.target

      [Service]
      User=crabbox
      ExecStart=/usr/bin/Xtigervnc :99 -geometry 1920x1080 -depth 24 -localhost yes -rfbport 5900 -SecurityTypes VncAuth -PasswordFile=/var/lib/crabbox/vnc.pass -AlwaysShared -AcceptSetDesktopSize -nolisten tcp -ac
      Restart=always

      [Install]
      WantedBy=multi-user.target
  - path: /usr/local/lib/crabbox/xfce-session.sh
    permissions: '0644'
    content: |
      `+strings.ReplaceAll(strings.TrimSuffix(sharedXfceSessionEnvironment(), "\n"), "\n", "\n      ")+`
  - path: /usr/local/bin/crabbox-configure-desktop-theme
    permissions: '0755'
    content: |
      `+strings.ReplaceAll(strings.TrimSuffix(sharedXfceDesktopTheme("classic"), "\n"), "\n", "\n      ")+`
  - path: /etc/systemd/system/crabbox-desktop.service
    permissions: '0644'
    content: |
      [Unit]
      Description=Crabbox XFCE desktop session
      After=crabbox-xvfb.service
      Requires=crabbox-xvfb.service

      [Service]
      User=crabbox
      Environment=DISPLAY=:99
      ExecStart=/usr/bin/startxfce4
      Restart=always

      [Install]
      WantedBy=multi-user.target
      # Published CLI reset commands still request this legacy name.
      Alias=crabbox-desktop-session.service
  - path: /usr/local/bin/crabbox-desktop-session
    permissions: '0755'
    content: |
      `+strings.ReplaceAll(strings.TrimSuffix(sharedXfceDesktopSession(), "\n"), "\n", "\n      ")+`
  - path: /etc/xdg/autostart/crabbox-desktop.desktop
    permissions: '0644'
    content: |
      [Desktop Entry]
      Type=Application
      Name=Crabbox Desktop
      Exec=/usr/local/bin/crabbox-desktop-session
      OnlyShowIn=XFCE;
`)
	}
	return strings.Join(parts, "\n")
}

func cloudInitWaylandDesktopWriteFiles(desktopEnv string) string {
	displayEnv := ""
	if desktopEnv == desktopEnvGnome {
		displayEnv = "      DISPLAY=:0\n      GDK_BACKEND=x11\n      MOZ_ENABLE_WAYLAND=0\n"
	}
	return `  - path: /usr/local/bin/crabbox-start-wayland-desktop
    permissions: '0755'
    content: |
      #!/bin/sh
      set -eu
      runtime="${XDG_RUNTIME_DIR:-/tmp/crabbox-runtime-$(id -u)}"
      install -d -m 0700 "$runtime"
      export XDG_RUNTIME_DIR="$runtime"
      export WLR_BACKENDS=headless
      export WLR_LIBINPUT_NO_DEVICES=1
      export WLR_RENDERER="${WLR_RENDERER:-pixman}"
      export MOZ_ENABLE_WAYLAND=1
      rm -f /var/lib/crabbox/display.env
      exec dbus-run-session labwc
  - path: /etc/systemd/system/crabbox-desktop.service
    permissions: '0644'
    content: |
      [Unit]
      Description=Crabbox Wayland desktop session
      After=network.target

      [Service]
      User=crabbox
      Environment=WLR_BACKENDS=headless
      Environment=WLR_LIBINPUT_NO_DEVICES=1
      Environment=WLR_RENDERER=pixman
      ExecStart=/usr/local/bin/crabbox-start-wayland-desktop
      Restart=always

      [Install]
      WantedBy=multi-user.target
  - path: /usr/local/bin/crabbox-start-wayvnc
    permissions: '0755'
    content: |
      #!/bin/sh
      set -eu
      runtime="${XDG_RUNTIME_DIR:-/tmp/crabbox-runtime-$(id -u)}"
      export XDG_RUNTIME_DIR="$runtime"
      for i in $(seq 1 60); do
        for socket in "$XDG_RUNTIME_DIR"/wayland-*; do
          [ -S "$socket" ] || continue
          export WAYLAND_DISPLAY="${socket##*/}"
          cat >/var/lib/crabbox/desktop.env <<EOF
      CRABBOX_DESKTOP_ENV=` + desktopEnv + `
      XDG_RUNTIME_DIR=$XDG_RUNTIME_DIR
      WAYLAND_DISPLAY=$WAYLAND_DISPLAY
` + displayEnv + `      EOF
          exec /usr/bin/wayvnc --config "$HOME/.config/wayvnc/config" --render-cursor --max-fps=60
        done
        sleep 1
      done
      echo "wayland socket not ready" >&2
      exit 1
  - path: /etc/systemd/system/crabbox-wayvnc.service
    permissions: '0644'
    content: |
      [Unit]
      Description=Crabbox loopback WayVNC server
      After=crabbox-desktop.service
      Requires=crabbox-desktop.service

      [Service]
      User=crabbox
      ExecStart=/usr/local/bin/crabbox-start-wayvnc
      Restart=always

      [Install]
      WantedBy=multi-user.target
`
}

func cloudInitEarlyBootstrap(cfg Config) string {
	return cloudInitGuestExpiryGuardBootstrap(cfg)
}

func cloudInitOptionalBootstrap(cfg Config) string {
	var parts []string
	if cfg.Desktop || cfg.Browser {
		parts = append(parts, indentCloudInitRuncmd(sharedLinuxOptionalPackages()))
	}
	if cfg.Tailscale.Enabled {
		parts = append(parts, cloudInitTailscaleBootstrap(cfg))
	}
	if cfg.Desktop && isWaylandDesktopEnv(cfg.DesktopEnv) {
		desktopEnv := normalizedDesktopEnv(cfg.DesktopEnv)
		packages := "labwc wayvnc foot grim slurp wtype wl-clipboard wlr-randr dbus-user-session xwayland xdg-desktop-portal-wlr fonts-dejavu-core fonts-liberation iproute2 openssl procps util-linux novnc websockify"
		autostart := `    wlr-randr --output HEADLESS-1 --custom-mode 1920x1080 >/tmp/crabbox-wlr-randr.log 2>&1 || true
    foot --title='Crabbox Desktop' >/tmp/crabbox-foot.log 2>&1 &
`
		configDirs := "/home/crabbox/.config/labwc /home/crabbox/.config/wayvnc"
		desktopEnvExtra := ""
		themeBootstrap := ""
		themeConfigure := ""
		if desktopEnv == desktopEnvGnome {
			packages = "labwc wayvnc swaybg librsvg2-common gnome-panel wlr-randr grim slurp wtype wl-clipboard dbus-user-session xwayland xdg-desktop-portal-wlr xdg-desktop-portal-gtk gnome-terminal nautilus gsettings-desktop-schemas adwaita-icon-theme fonts-dejavu-core fonts-liberation iproute2 openssl procps util-linux novnc websockify"
			autostart = `    wlr-randr --output HEADLESS-1 --custom-mode 1920x1080 >/tmp/crabbox-wlr-randr.log 2>&1 || true
    for _ in $(seq 1 20); do
      [ -S /tmp/.X11-unix/X0 ] && break
      sleep 0.2
    done
    export XDG_CURRENT_DESKTOP=GNOME
    export XDG_SESSION_DESKTOP=gnome
    theme="$(cat "$HOME/.config/crabbox/desktop-theme" 2>/dev/null || printf dark)"
    if [ "$theme" = light ]; then
      export GTK_THEME=Adwaita
      gsettings set org.gnome.desktop.interface color-scheme prefer-light >/dev/null 2>&1 || true
      gsettings set org.gnome.desktop.interface gtk-theme Adwaita >/dev/null 2>&1 || true
    else
      export GTK_THEME=Adwaita-dark
      gsettings set org.gnome.desktop.interface color-scheme prefer-dark >/dev/null 2>&1 || true
      gsettings set org.gnome.desktop.interface gtk-theme Adwaita-dark >/dev/null 2>&1 || true
    fi
    export DISPLAY="${DISPLAY:-:0}"
    export GDK_BACKEND=x11
    export MOZ_ENABLE_WAYLAND=0
    wallpaper_file="$HOME/.config/crabbox/desktop-background-$theme.svg"
    if command -v swaybg >/dev/null 2>&1; then
      (
        if swaybg -i "$wallpaper_file" -m fill; then
          exit 0
        else
          status=$?
        fi
        [ "$status" -lt 128 ] || exit "$status"
        exec swaybg -c "#0d1117"
      ) </dev/null >/tmp/crabbox-swaybg.log 2>&1 &
    fi
    gnome-panel >/tmp/crabbox-gnome-panel.log 2>&1 &
    gnome-terminal -- bash -l >/tmp/crabbox-gnome-terminal.log 2>&1 &
    nautilus --new-window "$HOME" >/tmp/crabbox-nautilus.log 2>&1 &
`
			desktopEnvExtra = "    DISPLAY=:0\n    GDK_BACKEND=x11\n    MOZ_ENABLE_WAYLAND=0\n"
			themeBootstrap = indentCloudInitRuncmd(`cat >/usr/local/bin/crabbox-configure-desktop-theme <<'THEME'
` + sharedGnomeDesktopTheme() + `THEME
chmod 0755 /usr/local/bin/crabbox-configure-desktop-theme
`)
			themeConfigure = "    CRABBOX_DESKTOP_USER=crabbox /usr/local/bin/crabbox-configure-desktop-theme\n"
		}
		parts = append(parts, `    crabbox_install_packages `+packages+`
    install -d -m 0750 -o crabbox -g crabbox /var/lib/crabbox
    if [ ! -s /var/lib/crabbox/vnc.password ]; then
      (umask 077 && openssl rand -base64 18 > /var/lib/crabbox/vnc.password)
    fi
    chown crabbox:crabbox /var/lib/crabbox/vnc.password
    chmod 0600 /var/lib/crabbox/vnc.password
    crabbox_uid="$(id -u crabbox)"
    crabbox_runtime="/tmp/crabbox-runtime-$crabbox_uid"
    install -d -m 0700 -o crabbox -g crabbox "$crabbox_runtime"
    install -d -m 0700 -o crabbox -g crabbox `+configDirs+`
`+themeBootstrap+`    cat >/home/crabbox/.config/labwc/autostart <<'AUTOSTART'
`+autostart+`    AUTOSTART
    chmod 0755 /home/crabbox/.config/labwc/autostart
    cat >/home/crabbox/.config/wayvnc/config <<'WAYVNC'
    address=127.0.0.1
    port=5900
    enable_auth=false
    xkb_layout=us
    WAYVNC
    cat >/var/lib/crabbox/desktop.env <<EOF
    CRABBOX_DESKTOP_ENV=`+desktopEnv+`
    XDG_RUNTIME_DIR=$crabbox_runtime
    WAYLAND_DISPLAY=wayland-1
`+desktopEnvExtra+`
    EOF
    chown -R crabbox:crabbox /home/crabbox/.config /var/lib/crabbox/desktop.env
    chmod 0644 /var/lib/crabbox/desktop.env
`+themeConfigure+`    systemctl daemon-reload
    systemctl disable --now crabbox-xvfb.service crabbox-desktop-session.service crabbox-x11vnc.service 2>/dev/null || true
    systemctl enable crabbox-desktop.service crabbox-wayvnc.service
    systemctl restart crabbox-desktop.service crabbox-wayvnc.service`)
	} else if cfg.Desktop {
		parts = append(parts, `    crabbox_install_packages tigervnc-standalone-server tigervnc-tools xfce4-session xfwm4 xfce4-panel xfdesktop4 xfce4-terminal xfconf xfce4-settings xauth dbus-x11 x11-xserver-utils xterm scrot ffmpeg xdotool wmctrl xclip xsel fonts-dejavu-core fonts-liberation iproute2 openssl arc-theme util-linux novnc websockify
    install -d -m 0750 -o crabbox -g crabbox /var/lib/crabbox
    if [ ! -s /var/lib/crabbox/vnc.password ]; then
      (umask 077 && openssl rand -base64 18 > /var/lib/crabbox/vnc.password)
    fi
    head -c 8 /var/lib/crabbox/vnc.password | tigervncpasswd -f > /var/lib/crabbox/vnc.pass
    chown crabbox:crabbox /var/lib/crabbox/vnc.password /var/lib/crabbox/vnc.pass
    chmod 0600 /var/lib/crabbox/vnc.password /var/lib/crabbox/vnc.pass
    printf 'CRABBOX_DESKTOP_ENV=xfce\nDISPLAY=:99\n' >/var/lib/crabbox/desktop.env
    chown crabbox:crabbox /var/lib/crabbox/desktop.env
    chmod 0644 /var/lib/crabbox/desktop.env
    systemctl disable --now crabbox-desktop-session.service 2>/dev/null || true
    rm -f /etc/systemd/system/crabbox-desktop-session.service
    systemctl stop crabbox-desktop.service 2>/dev/null || true
    env -u DISPLAY CRABBOX_DESKTOP_USER=crabbox /usr/local/bin/crabbox-configure-desktop-theme
    systemctl daemon-reload
    systemctl disable --now crabbox-wayvnc.service crabbox-x11vnc.service 2>/dev/null || true
    systemctl enable crabbox-xvfb.service crabbox-desktop.service
    systemctl restart crabbox-xvfb.service crabbox-desktop.service`)
	}
	if cfg.Browser {
		parts = append(parts, `    crabbox_install_packages gnupg build-essential python3
    browser_path="$(crabbox_existing_browser || true)"
    if [ -z "$browser_path" ] && [ "$(dpkg --print-architecture)" = "amd64" ]; then
      install -d -m 0755 /etc/apt/keyrings
      google_key_tmp="$(mktemp -d /etc/apt/keyrings/google-linux.gpg.tmp.XXXXXX)"
      google_key_home="$google_key_tmp/gnupg"
      install -d -m 0700 "$google_key_home"
      google_key_ready=0
      if curl -fsSL https://dl.google.com/linux/linux_signing_key.pub > "$google_key_tmp/google.asc" &&
         GNUPGHOME="$google_key_home" gpg --batch --import "$google_key_tmp/google.asc" >/dev/null 2>&1; then
        google_key_fingerprint="$(GNUPGHOME="$google_key_home" gpg --batch --with-colons --fingerprint `+googleLinuxSigningKeyFingerprint+` 2>/dev/null | awk -F: '$1 == "fpr" { print $10; exit }' || true)"
        if [ "$google_key_fingerprint" = "`+googleLinuxSigningKeyFingerprint+`" ] &&
           GNUPGHOME="$google_key_home" gpg --batch --export `+googleLinuxSigningKeyFingerprint+` > "$google_key_tmp/google-linux.gpg" &&
           [ -s "$google_key_tmp/google-linux.gpg" ]; then
          chmod 0644 "$google_key_tmp/google-linux.gpg"
          mv -f "$google_key_tmp/google-linux.gpg" /etc/apt/keyrings/google-linux.gpg
          google_key_ready=1
        fi
      fi
      rm -rf "$google_key_tmp"
      if [ "$google_key_ready" = 1 ]; then
        install -d -m 0755 /etc/default
        google_defaults_tmp="$(mktemp /etc/default/google-chrome.tmp.XXXXXX)"
        if [ -f /etc/default/google-chrome ]; then
          awk '!/^[[:space:]]*repo_add_once=/ && !/^[[:space:]]*repo_reenable_on_distupgrade=/' /etc/default/google-chrome > "$google_defaults_tmp"
        fi
        printf '%s\n' 'repo_add_once="false"' 'repo_reenable_on_distupgrade="false"' >> "$google_defaults_tmp"
        chmod 0644 "$google_defaults_tmp"
        mv -f "$google_defaults_tmp" /etc/default/google-chrome
        rm -f /etc/apt/sources.list.d/google-chrome.list /etc/apt/sources.list.d/google-chrome.sources
        echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/google-linux.gpg] https://dl.google.com/linux/chrome/deb/ stable main" > /etc/apt/sources.list.d/crabbox-google-chrome.list
        if apt-get update && retry apt-get install -y --no-install-recommends google-chrome-stable; then
          rm -f /etc/apt/sources.list.d/google-chrome.list /etc/apt/sources.list.d/google-chrome.sources
          browser_path="$(command -v google-chrome || true)"
        else
          rm -f /etc/apt/sources.list.d/crabbox-google-chrome.list /etc/apt/sources.list.d/google-chrome.list /etc/apt/sources.list.d/google-chrome.sources
          retry apt-get update || true
        fi
      else
        echo "Google Linux signing key verification failed; trying Chromium fallback" >&2
      fi
    fi
    if [ -z "$browser_path" ]; then
      if apt-cache show chromium >/dev/null 2>&1 && retry apt-get install -y --no-install-recommends chromium; then
        browser_path="$(command -v chromium || true)"
      elif apt-cache show chromium-browser >/dev/null 2>&1 && retry apt-get install -y --no-install-recommends chromium-browser; then
        browser_path="$(command -v chromium-browser || true)"
      fi
    fi
    if [ -n "$browser_path" ]; then
      browser_wrapper=/usr/local/bin/crabbox-browser
      install -d -m 0755 /etc/opt/chrome/policies/managed /etc/chromium/policies/managed
      printf '%s\n' '{"DefaultBrowserSettingEnabled":false,"MetricsReportingEnabled":false,"PromotionalTabsEnabled":false}' > /etc/opt/chrome/policies/managed/crabbox.json
      cp /etc/opt/chrome/policies/managed/crabbox.json /etc/chromium/policies/managed/crabbox.json
      if [ -f /var/lib/crabbox/desktop.env ] && grep -q '^CRABBOX_DESKTOP_ENV=gnome$' /var/lib/crabbox/desktop.env; then
        printf '%s\n' '#!/bin/sh' 'if [ -f /var/lib/crabbox/desktop.env ]; then . /var/lib/crabbox/desktop.env; fi' 'export DISPLAY="${DISPLAY:-:0}"' 'export XDG_RUNTIME_DIR WAYLAND_DISPLAY' 'export GDK_BACKEND=x11 MOZ_ENABLE_WAYLAND=0' 'profile="${CRABBOX_BROWSER_PROFILE:-$HOME/.cache/crabbox/browser-profile}"' 'theme="$(cat "${CRABBOX_DESKTOP_THEME_FILE:-$HOME/.config/crabbox/desktop-theme}" 2>/dev/null || printf dark)"' 'umask 077' 'mkdir -p "$profile"' 'chmod 700 "$profile"' 'if [ "$theme" = light ]; then' "  exec \"$browser_path\" --no-first-run --no-default-browser-check --disable-default-apps --hide-crash-restore-bubble --blink-settings=preferredColorScheme=1 --user-data-dir=\"\$profile\" --ozone-platform=x11 --window-size=1500,900 --window-position=80,80 \"\$@\"" 'fi' "exec \"$browser_path\" --no-first-run --no-default-browser-check --disable-default-apps --hide-crash-restore-bubble --force-dark-mode --enable-features=WebUIDarkMode --blink-settings=preferredColorScheme=2 --user-data-dir=\"\$profile\" --ozone-platform=x11 --window-size=1500,900 --window-position=80,80 \"\$@\"" > "$browser_wrapper"
      elif [ -f /var/lib/crabbox/desktop.env ] && grep -q '^CRABBOX_DESKTOP_ENV=wayland$' /var/lib/crabbox/desktop.env; then
        printf '%s\n' '#!/bin/sh' 'if [ -f /var/lib/crabbox/desktop.env ]; then . /var/lib/crabbox/desktop.env; fi' 'export XDG_RUNTIME_DIR WAYLAND_DISPLAY' 'export MOZ_ENABLE_WAYLAND=1' 'profile="${CRABBOX_BROWSER_PROFILE:-$HOME/.cache/crabbox/browser-profile}"' 'umask 077' 'mkdir -p "$profile"' 'chmod 700 "$profile"' "exec \"$browser_path\" --no-first-run --no-default-browser-check --disable-default-apps --hide-crash-restore-bubble --user-data-dir=\"\$profile\" --ozone-platform=wayland --window-size=1500,900 --window-position=80,80 \"\$@\"" > "$browser_wrapper"
      else
        printf '%s\n' '#!/bin/sh' 'profile="${CRABBOX_BROWSER_PROFILE:-$HOME/.cache/crabbox/browser-profile}"' 'umask 077' 'mkdir -p "$profile"' 'chmod 700 "$profile"' "exec \"$browser_path\" --no-first-run --no-default-browser-check --disable-default-apps --hide-crash-restore-bubble --user-data-dir=\"\$profile\" --window-size=1500,900 --window-position=80,80 \"\$@\"" > "$browser_wrapper"
      fi
      chmod 0755 "$browser_wrapper"
      printf 'CHROME_BIN=%s\nBROWSER=%s\n' "$browser_wrapper" "$browser_wrapper" > /var/lib/crabbox/browser.env
      chown crabbox:crabbox /var/lib/crabbox/browser.env
      chmod 0644 /var/lib/crabbox/browser.env
    fi`)
	}
	if cfg.Code {
		parts = append(parts, `    retry apt-get install -y --no-install-recommends libatomic1
    `+sharedCodeServerInstall()+`
    /usr/local/bin/code-server --version >/dev/null`)
	}
	return strings.Join(parts, "\n")
}

func indentCloudInitRuncmd(script string) string {
	if script == "" {
		return ""
	}
	lines := strings.SplitAfter(script, "\n")
	for i, line := range lines {
		if line == "" {
			continue
		}
		lines[i] = "    " + line
	}
	return strings.Join(lines, "")
}

func cloudInitTailscaleBootstrap(cfg Config) string {
	authKey := strings.TrimSpace(cfg.Tailscale.AuthKey)
	hostname := strings.TrimSpace(cfg.Tailscale.Hostname)
	if hostname == "" {
		hostname = RenderTailscaleHostname(cfg.Tailscale.HostnameTemplate, "", "lease", cfg.Provider)
	}
	sshUser := strings.TrimSpace(cfg.SSHUser)
	if sshUser == "" {
		sshUser = "crabbox"
	}
	sshUserOwner := shellQuote(sshUser)
	sshUserGroup := shellQuote(sshUser)
	sshUserChown := shellQuote(sshUser + ":" + sshUser)
	tags := strings.Join(cfg.Tailscale.Tags, ",")
	tailscaleUpArgs := []string{
		"--auth-key=file:/dev/stdin",
		"--hostname=" + shellQuote(hostname),
		"--advertise-tags=" + shellQuote(tags),
	}
	exitNode := strings.TrimSpace(cfg.Tailscale.ExitNode)
	// tailscale up rejects a MagicDNS name while this node is still starting
	// and has no peers. Select the exit node only after an address is present.
	exitNodeSelect := ""
	if exitNode != "" {
		exitNodeSelect = "    tailscale set --exit-node=" + shellQuote(exitNode)
		if cfg.Tailscale.ExitNodeAllowLANAccess {
			exitNodeSelect += " --exit-node-allow-lan-access"
		}
		exitNodeSelect += "\n"
	}
	if authKey == "" {
		return `    echo "tailscale requested but no auth key was injected" >&2
    exit 1`
	}
	// TS_CONTROL_URL on the operator shell forwards to the box so the
	// embedded `tailscale up` registers against a self-hosted control plane
	// (Headscale, etc.) via --login-server. Unset means the default Tailscale
	// control plane, which keeps the existing behavior identical.
	controlURL := strings.TrimSpace(os.Getenv("TS_CONTROL_URL"))
	loginServerExport := ""
	if controlURL != "" {
		loginServerExport = "TS_LOGIN_SERVER=" + shellQuote(controlURL) + "\n    "
	}
	loginServerFlag := `${TS_LOGIN_SERVER:+--login-server="$TS_LOGIN_SERVER"}`
	tailscaleUpScript := `    ` + cloudInitTailscaleInstallBootstrap() + `
    systemctl enable --now tailscaled || service tailscaled start || true
    if command -v systemctl >/dev/null 2>&1; then
      systemctl disable crabbox-tailscale-logout.service >/dev/null 2>&1 || true
      rm -f /etc/systemd/system/crabbox-tailscale-logout.service
      systemctl daemon-reload || true
    fi
    rm -f /usr/local/bin/crabbox-tailscale-logout
    install -d -m 0750 -o ` + sshUserOwner + ` -g ` + sshUserGroup + ` /var/lib/crabbox
    set +x
    ` + loginServerExport + `TS_AUTHKEY=` + shellQuote(authKey) + `
    printf '%s' "$TS_AUTHKEY" | tailscale up ` + strings.Join(tailscaleUpArgs, " ") + " " + loginServerFlag + `
    unset TS_AUTHKEY
    set -x
    ts_ip=""
    for _ in $(seq 1 24); do
      ts_ip="$(tailscale ip -4 2>/dev/null | head -n1 || true)"
      if [ -n "$ts_ip" ]; then break; fi
      sleep 5
    done
    test -n "$ts_ip"
` + exitNodeSelect + `    printf '%s\n' "$ts_ip" > /var/lib/crabbox/tailscale-ipv4
    printf '%s\n' ` + shellQuote(hostname) + ` > /var/lib/crabbox/tailscale-hostname
    tailscale version 2>/dev/null | head -n1 > /var/lib/crabbox/tailscale-version || true
    if [ -n ` + shellQuote(exitNode) + ` ]; then
      printf '%s\n' ` + shellQuote(exitNode) + ` > /var/lib/crabbox/tailscale-exit-node
      printf '%s\n' ` + shellQuote(fmt.Sprint(cfg.Tailscale.ExitNodeAllowLANAccess)) + ` > /var/lib/crabbox/tailscale-exit-node-allow-lan-access
    fi
    if tailscale status --json >/var/lib/crabbox/tailscale-status.json 2>/dev/null; then
      jq -r '.Self.DNSName // empty' /var/lib/crabbox/tailscale-status.json > /var/lib/crabbox/tailscale-fqdn || true
      jq -r '.Self.ID // .Self.NodeID // .Self.StableID // empty' /var/lib/crabbox/tailscale-status.json > /var/lib/crabbox/tailscale-device-id || true
    fi
    chown ` + sshUserChown + ` /var/lib/crabbox/tailscale-* || true
    chmod 0640 /var/lib/crabbox/tailscale-* || true`
	if pond := NormalizePondName(cfg.Pond); pond != "" {
		tailscaleUpScript += "\n" + indentCloudInitRuncmd(cloudInitPondHostsBootstrap(pond))
	}
	return tailscaleUpScript
}

func cloudInitTailscaleInstallBootstrap() string {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("CRABBOX_TAILSCALE_INSTALL_MODE")), "pinned") {
		return sharedTailscalePackageInstall()
	}
	version := firstNonEmpty(strings.TrimSpace(os.Getenv("CRABBOX_TAILSCALE_VERSION")), defaultTailscaleVersion)
	amd64SHA := firstNonEmpty(strings.TrimSpace(os.Getenv("CRABBOX_TAILSCALE_SHA256_AMD64")), defaultTailscaleAMD64SHA256)
	arm64SHA := firstNonEmpty(strings.TrimSpace(os.Getenv("CRABBOX_TAILSCALE_SHA256_ARM64")), defaultTailscaleARM64SHA256)
	return sharedTailscalePinnedInstall(version, amd64SHA, arm64SHA)
}

// cloudInitPondHostsBootstrap installs /usr/local/bin/crabbox-pond-hosts and a
// systemd timer that rewrites /etc/hosts.cbx plus a managed /etc/hosts block
// every 30s with one entry per pond peer reachable on the local tailnet. Peers
// are discovered purely from the box-local `tailscale status --json` output
// filtered by the pond ACL tag, so the broker never sees a Tailscale
// credential. Each peer renders as `<tailnet-ipv4> <slug>.cbx` where `<slug>`
// is the suffix of the `crabbox-<slug>` hostname template every
// Tailscale-capable provider already uses.
func cloudInitPondHostsBootstrap(pond string) string {
	tag := pondTailscaleTag(localCoordinatorOwner(), pond)
	if tag == "" {
		return ""
	}
	hostsFile := shellQuote(pondHostsFile)
	tagLiteral := shellQuote(tag)
	systemHostsFile := shellQuote("/etc/hosts")
	return `install -m 0644 /dev/null ` + hostsFile + ` || true
cat >/usr/local/bin/crabbox-pond-hosts <<'PONDHOSTS'
#!/bin/sh
set -eu
TAG="$1"
OUT="$2"
SYSTEM_HOSTS="${3:-/etc/hosts}"
TMP="$(mktemp)"
trap 'rm -f "$TMP" "$TMP".raw "$TMP".hosts' EXIT
if ! tailscale status --json >"$TMP".raw 2>/dev/null; then
  exit 0
fi
jq -r --arg tag "$TAG" '
  [(.Peer // {}) | to_entries[] | .value]
  | map(select((.Tags // []) | index($tag)))
  | map({ ip: ((.TailscaleIPs // [])[0] // ""), host: ((.HostName // "") | sub("^crabbox-"; "")) })
  | map(select(.ip != "" and .host != ""))
  | unique_by(.ip)
  | .[]
  | "\(.ip) \(.host).cbx"
' "$TMP".raw > "$TMP"
printf '# managed by crabbox-pond-hosts; do not edit\n' >"$OUT".new
cat "$TMP" >>"$OUT".new
mv "$OUT".new "$OUT"
chmod 0644 "$OUT"
BEGIN="# crabbox pond hosts begin"
END="# crabbox pond hosts end"
if [ -f "$SYSTEM_HOSTS" ]; then
  awk -v begin="$BEGIN" -v end="$END" '
    $0 == begin { skip = 1; next }
    $0 == end { skip = 0; next }
    !skip { print }
  ' "$SYSTEM_HOSTS" >"$TMP".hosts
else
  : >"$TMP".hosts
fi
{
  cat "$TMP".hosts
  printf '%s\n' "$BEGIN"
  cat "$TMP"
  printf '%s\n' "$END"
} >"$SYSTEM_HOSTS".new
mv "$SYSTEM_HOSTS".new "$SYSTEM_HOSTS"
chmod 0644 "$SYSTEM_HOSTS"
PONDHOSTS
chmod 0755 /usr/local/bin/crabbox-pond-hosts
cat >/etc/systemd/system/crabbox-pond-hosts.service <<'PONDUNIT'
[Unit]
Description=Refresh Crabbox pond peer hostnames
After=tailscaled.service network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/crabbox-pond-hosts ` + tag + ` ` + pondHostsFile + ` /etc/hosts
PONDUNIT
cat >/etc/systemd/system/crabbox-pond-hosts.timer <<'PONDTIMER'
[Unit]
Description=Refresh Crabbox pond hostnames every ` + pondHostsRefreshPeriod + `

[Timer]
OnBootSec=10s
OnUnitActiveSec=` + pondHostsRefreshPeriod + `
AccuracySec=2s
Unit=crabbox-pond-hosts.service

[Install]
WantedBy=timers.target
PONDTIMER
systemctl daemon-reload
systemctl enable --now crabbox-pond-hosts.timer
/usr/local/bin/crabbox-pond-hosts ` + tagLiteral + ` ` + hostsFile + ` ` + systemHostsFile + ` || true
test -f ` + hostsFile + `
`
}

func XfceDesktopThemeScript() string {
	return sharedXfceDesktopTheme("classic")
}

func XfceSessionEnvironmentScript() string {
	return sharedXfceSessionEnvironment()
}

func XfceDesktopSessionScript() string {
	return sharedXfceDesktopSession()
}

func GnomeDesktopThemeScript() string {
	return sharedGnomeDesktopTheme()
}

func managedWindowsDesktopBootstrapPowerShell(user string) string {
	return `param([string]$userPassword)
` + windowsBootstrapUtilitiesPowerShell() + tightVNCReconcilePowerShell() + managedWindowsDesktopAutoLogonSecretPowerShell() + `
$user = ` + psQuote(user) + `
$base = "C:\ProgramData\crabbox"
$setupCompletePath = Join-Path $base "desktop-setup-complete"
$vncPasswordPath = "C:\ProgramData\crabbox\vnc.password"
$tightVNCInstaller = "$env:TEMP\tightvnc-2.8.85-gpl-setup-64bit.msi"
New-Item -ItemType Directory -Force -Path $base | Out-Null
if ([string]::IsNullOrWhiteSpace($userPassword)) {
  throw "managed Windows desktop bootstrap requires the guest password"
}
if (-not (Get-LocalUser -Name $user -ErrorAction SilentlyContinue)) {
  throw "managed Windows desktop user was not found: $user"
}
$vncPasswordChanged = $false
if (-not (Test-Path -LiteralPath $vncPasswordPath)) {
  $vncPasswordChanged = $true
  New-CrabboxPassword | Set-Content -NoNewline -Encoding ASCII -Path $vncPasswordPath
}
$vncPassword = (Get-Content -Raw -Path $vncPasswordPath).Trim()
if ($vncPassword.Length -lt 12 -or $vncPassword -notmatch '[A-Z]' -or $vncPassword -notmatch '[a-z]' -or $vncPassword -notmatch '[0-9]' -or $vncPassword -notmatch '[^A-Za-z0-9]') {
  $vncPassword = New-CrabboxPassword
  Set-Content -NoNewline -Encoding ASCII -Path $vncPasswordPath -Value $vncPassword
  $vncPasswordChanged = $true
}
$userSID = (Get-LocalUser -Name $user).SID.Value
icacls.exe $vncPasswordPath /inheritance:r /grant "*${userSID}:F" /grant "*S-1-5-32-544:F" /grant "*S-1-5-18:F" | Out-Null
$vncReconcilePendingPath = Join-Path $base "vnc-reconcile-pending"
Invoke-CrabboxTightVNCReconcile -PasswordChanged $vncPasswordChanged -PendingPath $vncReconcilePendingPath -ServerPath "C:\Program Files\TightVNC\tvnserver.exe" -Remove { Remove-CrabboxPreinstalledTightVNC }` + windowsDesktopBootstrapPowerShell() + managedWindowsDesktopDisplayPowerShell()
}

// crabboxAutoLogonSecretSource stores the auto-logon password as the LSA secret
// that Winlogon reads when the registry has no DefaultPassword value.
const crabboxAutoLogonSecretSource = `using System;
using System.ComponentModel;
using System.Runtime.InteropServices;

namespace Crabbox {
    public static class AutoLogonSecret {
        [StructLayout(LayoutKind.Sequential)]
        private struct LsaUnicodeString { public ushort Length; public ushort MaximumLength; public IntPtr Buffer; }
        [StructLayout(LayoutKind.Sequential)]
        private struct LsaObjectAttributes { public int Length; public IntPtr RootDirectory; public IntPtr ObjectName; public int Attributes; public IntPtr SecurityDescriptor; public IntPtr SecurityQualityOfService; }
        [DllImport("advapi32.dll")]
        private static extern uint LsaOpenPolicy(IntPtr systemName, ref LsaObjectAttributes attributes, int access, out IntPtr policy);
        [DllImport("advapi32.dll")]
        private static extern uint LsaStorePrivateData(IntPtr policy, ref LsaUnicodeString key, ref LsaUnicodeString data);
        [DllImport("advapi32.dll")]
        private static extern uint LsaClose(IntPtr policy);
        [DllImport("advapi32.dll")]
        private static extern int LsaNtStatusToWinError(uint status);
        private const int PolicyCreateSecret = 0x20;

        private static LsaUnicodeString Unicode(string value) {
            LsaUnicodeString result = new LsaUnicodeString();
            result.Buffer = Marshal.StringToHGlobalUni(value);
            result.Length = (ushort)(value.Length * 2);
            result.MaximumLength = (ushort)(result.Length + 2);
            return result;
        }

        public static void StoreDefaultPassword(string password) {
            LsaObjectAttributes attributes = new LsaObjectAttributes();
            attributes.Length = Marshal.SizeOf(typeof(LsaObjectAttributes));
            IntPtr policy;
            uint status = LsaOpenPolicy(IntPtr.Zero, ref attributes, PolicyCreateSecret, out policy);
            if (status != 0) throw new Win32Exception(LsaNtStatusToWinError(status));
            LsaUnicodeString key = Unicode("DefaultPassword");
            LsaUnicodeString data = Unicode(password);
            try {
                status = LsaStorePrivateData(policy, ref key, ref data);
                if (status != 0) throw new Win32Exception(LsaNtStatusToWinError(status));
            } finally {
                Marshal.FreeHGlobal(key.Buffer);
                Marshal.ZeroFreeGlobalAllocUnicode(data.Buffer);
                LsaClose(policy);
            }
        }
    }
}
`

// managedWindowsDesktopAutoLogonSecretPowerShell defines the shared recipe's
// Set-CrabboxAutoLogonPassword hook, which stores the auto-logon password as
// the LSA secret Winlogon reads instead of the Winlogon DefaultPassword
// registry value that any local account can read. The recipe calls it before
// its first reboot. It also removes a registry value left by an older
// bootstrap. AWS and Azure bootstraps do not define the hook.
func managedWindowsDesktopAutoLogonSecretPowerShell() string {
	return `
function Set-CrabboxAutoLogonPassword([string]$Password) {
  if (-not ('Crabbox.AutoLogonSecret' -as [type])) {
    Add-Type -TypeDefinition @'
` + crabboxAutoLogonSecretSource + `'@
  }
  $crabboxWinlogon = "HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon"
  [Crabbox.AutoLogonSecret]::StoreDefaultPassword($Password)
  Remove-ItemProperty -LiteralPath $crabboxWinlogon -Name DefaultPassword -ErrorAction SilentlyContinue
  if ($null -ne (Get-ItemProperty -LiteralPath $crabboxWinlogon -Name DefaultPassword -ErrorAction SilentlyContinue)) {
    throw "auto-logon password is still stored in the Winlogon registry"
  }
}
`
}

// managedWindowsDesktopDisplayPowerShell keeps a managed guest's virtual display
// from blanking, which freezes captured frames. It is appended only to the
// managed desktop bootstrap so the shared recipe leaves AWS and Azure guests'
// own power and screensaver preferences alone.
func managedWindowsDesktopDisplayPowerShell() string {
	return `
foreach ($powerSetting in @("monitor-timeout-ac", "monitor-timeout-dc", "standby-timeout-ac", "standby-timeout-dc")) {
  & powercfg.exe /change $powerSetting 0 | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "failed to disable desktop power timeout $powerSetting" }
}
foreach ($desktopKey in @("HKCU:\Control Panel\Desktop", "Registry::HKEY_USERS\.DEFAULT\Control Panel\Desktop")) {
  if (Test-Path -LiteralPath $desktopKey) {
    Set-ItemProperty -LiteralPath $desktopKey -Name ScreenSaveActive -Value "0" -Type String
    Set-ItemProperty -LiteralPath $desktopKey -Name ScreenSaveTimeOut -Value "0" -Type String
    Set-ItemProperty -LiteralPath $desktopKey -Name ScreenSaverIsSecure -Value "0" -Type String
  }
}
`
}

// tightVNCReconcilePowerShell defines the reconcile seam: the intent to remove a
// preinstalled TightVNC is persisted before the removal, so a failed removal is
// retried by the next bootstrap instead of being forgotten.
func tightVNCReconcilePowerShell() string {
	return `function Remove-CrabboxPreinstalledTightVNC {
  # A TightVNC installed with another password would keep it; remove it so
  # the shared recipe reinstalls it with the managed secret.
  Stop-Service -Name tvnserver -Force -ErrorAction SilentlyContinue
  $tightVNCProduct = Get-ItemProperty "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*", "HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall\*" -ErrorAction SilentlyContinue | Where-Object { $_.DisplayName -like "TightVNC*" -and $_.PSChildName -match '^\{[0-9A-Fa-f-]+\}$' } | Select-Object -First 1
  if (-not $tightVNCProduct) { throw "preinstalled TightVNC could not be reconciled with the managed VNC password" }
  $uninstall = Start-Process -FilePath msiexec.exe -ArgumentList @("/x", $tightVNCProduct.PSChildName, "/qn", "/norestart") -Wait -PassThru
  if ($uninstall.ExitCode -ne 0 -and $uninstall.ExitCode -ne 3010) { throw "TightVNC removal failed with exit code $($uninstall.ExitCode)" }
}
function Invoke-CrabboxTightVNCReconcile {
  param([bool]$PasswordChanged, [string]$PendingPath, [string]$ServerPath, [scriptblock]$Remove)
  if ($PasswordChanged) {
    Set-Content -NoNewline -Encoding ASCII -Path $PendingPath -Value "1"
  }
  if ((Test-Path -LiteralPath $PendingPath) -and (Test-Path -LiteralPath $ServerPath)) {
    & $Remove
  }
  Remove-Item -Force -LiteralPath $PendingPath -ErrorAction SilentlyContinue
}
`
}

func managedWindowsDesktopTerminalBootstrapPowerShell() string {
	return `$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
$gitInstaller = Join-Path $env:TEMP "crabbox-git-for-windows.exe"
$git = "C:\Program Files\Git\cmd\git.exe"
$mintty = "C:\Program Files\Git\usr\bin\mintty.exe"
function Invoke-CrabboxDesktopDownload {
  for ($attempt = 1; $attempt -le 8; $attempt++) {
    try {
      Invoke-WebRequest -Uri ` + psQuote(gitForWindowsSetupURL) + ` -OutFile $gitInstaller -UseBasicParsing
      return
    } catch {
      if ($attempt -eq 8) { throw }
      Start-Sleep -Seconds ($attempt * 5)
    }
  }
}
if (-not (Test-Path -LiteralPath $git) -or -not (Test-Path -LiteralPath $mintty)) {
  Invoke-CrabboxDesktopDownload
  $actual = (Get-FileHash -LiteralPath $gitInstaller -Algorithm SHA256).Hash.ToLowerInvariant()
  if ($actual -ne ` + psQuote(gitForWindowsSetupSHA256) + `) {
    Remove-Item -Force -LiteralPath $gitInstaller -ErrorAction SilentlyContinue
    throw "Git for Windows SHA-256 mismatch"
  }
  try {
    $process = Start-Process -FilePath $gitInstaller -ArgumentList "/VERYSILENT","/NORESTART","/NOCANCEL","/SP-" -PassThru -Wait
    if ($process.ExitCode -ne 0 -and $process.ExitCode -ne 3010) {
      throw "Git for Windows install failed with exit $($process.ExitCode)"
    }
  } finally {
    Remove-Item -Force -LiteralPath $gitInstaller -ErrorAction SilentlyContinue
  }
}
if (-not (Test-Path -LiteralPath $git) -or -not (Test-Path -LiteralPath $mintty)) {
  throw "Git for Windows desktop terminal is unavailable after install"
}
$machinePath = [Environment]::GetEnvironmentVariable("Path", "Machine")
foreach ($path in @("C:\Program Files\Git\cmd", "C:\Program Files\Git\usr\bin")) {
  if ($machinePath -notlike "*$path*") { $machinePath = "$machinePath;$path" }
  if ($env:Path -notlike "*$path*") { $env:Path = "$env:Path;$path" }
}
[Environment]::SetEnvironmentVariable("Path", $machinePath, "Machine")
Restart-Service sshd -Force
Write-Output "GIT=$git"
Write-Output "MINTTY=$mintty"
`
}

// WindowsNodeBaselinePowerShell installs and verifies the shared native Windows
// Node/npm baseline (the same recipe the generic Windows bootstrap runs).
func WindowsNodeBaselinePowerShell() string {
	return `
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
` + windowsBootstrapUtilitiesPowerShell() + sharedWindowsNodeInstall()
}

func windowsBootstrapUtilitiesPowerShell() string {
	return sharedWindowsUtilities()
}

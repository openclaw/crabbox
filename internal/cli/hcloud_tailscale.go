package cli

import "strconv"

const (
	hetznerInstanceIDPath    = "/sys/class/dmi/id/product_serial"
	hetznerTailscaleInstance = "/etc/crabbox/hetzner-tailscale-instance"
	hetznerTailscaleGuard    = "/usr/bin/grep -Fqx -f " + hetznerTailscaleInstance + " " + hetznerInstanceIDPath
	hetznerTailscaleForkEnv  = "/etc/crabbox/hetzner-tailscale-fork.env"
)

func SetHetznerCheckpointSource(cfg *Config, serverID int64) {
	cfg.hetznerCheckpointSourceID = strconv.FormatInt(serverID, 10)
}

func hetznerCloudInit(cfg Config, publicKey string) string {
	if !cfg.Tailscale.Enabled && cfg.hetznerCheckpointSourceID == "" {
		return cloudInit(cfg, publicKey)
	}
	forkEnv, forkServiceConfig, reset := "", "", ""
	if cfg.hetznerCheckpointSourceID != "" {
		// A later environment file clears FLAGS before systemd expands ExecStart.
		forkEnv = "printf '%s\\n' 'FLAGS=' > " + hetznerTailscaleForkEnv + "\n"
		forkServiceConfig = "EnvironmentFile=" + hetznerTailscaleForkEnv + "\n"
		// Older snapshots lack the guard: stop an inherited daemon so it cannot
		// rewrite the source's keys after the state directory is removed.
		reset = `systemctl stop tailscaled.service 2>/dev/null || true
rm -rf -- /var/lib/tailscale
rm -f -- /var/lib/crabbox/tailscale-*
sync
`
	}
	// The SMBIOS serial is the Hetzner server ID. The copied guard can check it
	// before cloud-init runs, without depending on any cached metadata.
	bootcmd := `(
set -eu
instance_id=$(cat ` + hetznerInstanceIDPath + `)
case "$instance_id" in
  ''|0|*[!0-9]*) echo "invalid Hetzner instance ID" >&2; exit 1 ;;
esac
instance_file=` + hetznerTailscaleInstance + `
source_id=` + shellQuote(cfg.hetznerCheckpointSourceID) + `
if [ -e "$instance_file" ]; then
  bound_id=$(cat "$instance_file")
  if [ "$bound_id" = "$instance_id" ]; then
    exit 0
  fi
  if [ -z "$source_id" ] || [ "$bound_id" != "$source_id" ]; then
    echo "refusing to replace Tailscale binding for a different Hetzner server" >&2
    exit 1
  fi
fi
dropin=/etc/systemd/system/tailscaled.service.d/10-crabbox-hetzner-instance.conf
install -d -m 0755 /etc/crabbox "${dropin%/*}"
` + forkEnv + `cat > "$dropin.tmp" <<'UNIT'
[Unit]
After=cloud-init.service cloud-init-network.service

[Service]
ExecCondition=` + hetznerTailscaleGuard + `
` + forkServiceConfig + `UNIT
mv -f -- "$dropin.tmp" "$dropin"
systemctl daemon-reload
` + reset + `printf '%s\n' "$instance_id" > "$instance_file.tmp"
mv -f -- "$instance_file.tmp" "$instance_file"
)`
	return cloudInitWithExtras(cfg, publicKey, cloudInitExtras{
		bootcmd: bootcmd,
		beforeBootstrap: `if ! ` + hetznerTailscaleGuard + `; then
  echo "Hetzner Tailscale instance preparation did not finish" >&2
  exit 1
fi
`,
	})
}

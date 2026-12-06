{{include:linuxAptQuiesce}}

# Read cached helper pages during boot; admission still verifies every byte.
for cache in /home/*/.crabbox-runtime-cache; do
  [ -d "$cache" ] && [ ! -L "$cache" ] && [ -f "$cache/artifact" ] && [ ! -L "$cache/artifact" ] || continue
  uid=$(stat -c %u -- "$cache") || continue
  [ "$uid" != 0 ] && [ "$(stat -c %u -- "$cache/artifact")" = "$uid" ] || continue
  systemd-run --quiet --collect --no-block --unit="crabbox-runtime-prefetch-$uid" --property="User=$uid" --property="Group=$uid" /usr/bin/timeout 20s /usr/bin/dd if="$cache/artifact" of=/dev/null bs=1M count=64 status=none >/dev/null 2>&1 || true
done

# bootcmd precedes write_files. Queue the unit without waiting for cloud-config,
# which supplies the script, users, SSH keys, and APT configuration it needs.
# Order after cloud-config without requiring its success, like cloud-final.
cloud-init-per instance crabbox-bootstrap-start sh -eu <<'CRABBOX_EARLY'
rm -f /var/lib/crabbox/bootstrapped
cat >/etc/systemd/system/crabbox-bootstrap.service <<'UNIT'
[Unit]
Description=Crabbox instance bootstrap
Wants=cloud-config.service network-online.target
After=cloud-config.service network-online.target
Before=cloud-final.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/bash -euxo pipefail /usr/local/lib/crabbox-bootstrap.sh
TimeoutStartSec=0
StandardOutput=journal+console
StandardError=journal+console
UNIT
systemctl daemon-reload
systemctl start --no-block crabbox-bootstrap.service
CRABBOX_EARLY

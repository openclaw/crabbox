#!/usr/bin/env bash
set -euo pipefail

configure_dhcp_discovery() {
  local binary="$1" command_dir="$2" unit_dir="$3" unit
  [[ ! -L "$command_dir" && ! -L "$command_dir/dhcpcd" ]] || return 1
  install -d -m 0755 "$command_dir"
  printf '#!/bin/bash\nexec %q --nodelay "$@"\n' "$binary" >"$command_dir/dhcpcd"
  chmod 0755 "$command_dir/dhcpcd"
  # Scope the wrapper to cloud-init; keep the package conffile and normal PATH intact.
  for unit in cloud-init-main cloud-init-local cloud-init-network cloud-init; do
    install -d -m 0755 "$unit_dir/$unit.service.d"
    cat >"$unit_dir/$unit.service.d/10-crabbox-dhcp.conf" <<UNIT
[Service]
Environment="PATH=$command_dir:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
UNIT
  done
}

install_image_preflight() {
  # Overlap cold capability reads with cloud-init. Bootstrap still performs its full proof.
  install -d -m 0755 /etc/systemd/system
  cat >/etc/systemd/system/crabbox-image-preflight.service <<'UNIT'
[Unit]
Description=Crabbox image capability preflight
DefaultDependencies=no
After=systemd-remount-fs.service
Before=shutdown.target
Conflicts=shutdown.target
ConditionPathExists=/var/lib/crabbox-readiness/linux.json

[Service]
Type=oneshot
ExecStart=/usr/local/libexec/crabbox/linux-readiness.generated.sh --verify linux-builder
TimeoutStartSec=30s

[Install]
WantedBy=multi-user.target
UNIT
  systemctl enable crabbox-image-preflight.service
}

main() {
  if [[ "$(id -u)" != 0 ]]; then
    exec sudo -H bash "$0" "$@"
  fi
  # systemd-networkd owns the persistent link; cloud-init uses dhcpcd for IMDS discovery.
  if [[ -x /usr/sbin/dhcpcd ]]; then
    configure_dhcp_discovery /usr/sbin/dhcpcd /usr/local/libexec/crabbox/cloud-init /etc/systemd/system
  fi
  test -x /usr/local/libexec/crabbox/linux-readiness.generated.sh
  install_image_preflight
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi

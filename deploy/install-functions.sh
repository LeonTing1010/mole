set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
MOLE_INSTALL_DEADLINE=${MOLE_INSTALL_DEADLINE:-$(($(date +%s)+240))}
mole_run() {
  local remaining=$((MOLE_INSTALL_DEADLINE-$(date +%s)))
  test "$remaining" -gt 0 || { echo "required installation deadline exceeded" >&2; return 124; }
  timeout --kill-after=5 "${remaining}s" "$@"
}
mole_download() {
  local url=$1 digest=$2 target=$3 attempt
  for attempt in $(seq 1 "${MOLE_DOWNLOAD_ATTEMPTS:-3}"); do
    if mole_run curl -fSL --connect-timeout 10 --max-time 60 -o "$target" "$url"; then
      if printf '%s  %s\n' "$digest" "$target" | sha256sum -c -; then return 0; fi
    fi
    rm -f "$target"
  done
  echo "verified download failed" >&2
  return 1
}
mole_download_hy2() {
  local arch digest
  case $(uname -m) in
    x86_64) arch=amd64; digest=907ba8c9693edb104b20582681fb7dc15639d5b64a9cbb616a7b539190a86691 ;;
    aarch64) arch=arm64; digest=a68a61a84452ca250ce0368202521965ca9cc9d801a404f1dc9008ac6cf677a7 ;;
    *) echo "unsupported server architecture" >&2; return 1 ;;
  esac
  mole_download "https://github.com/HyNetworks/hysteria/releases/download/app/v2.13.0/hysteria-linux-$arch" "$digest" "$1"
}
mole_install_hy2() {
  local tmp
  tmp=$(mktemp)
  mole_download_hy2 "$tmp"
  install -m 755 "$tmp" /usr/local/bin/hysteria
  rm -f "$tmp"
  # The independent installers may both create service accounts. Serialize only
  # account/package mutation, not their downloads; the shared deadline bounds
  # this flock wait as well as the command it protects.
  id hysteria >/dev/null 2>&1 || mole_run flock /run/mole-userdb.lock useradd --system --home-dir /var/lib/hysteria --create-home --shell /usr/sbin/nologin hysteria
  mkdir -p /etc/hysteria
  cat > /etc/systemd/system/hysteria-server.service << 'HY2_UNIT'
[Unit]
Description=Hysteria Server
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStart=/usr/local/bin/hysteria server --config /etc/hysteria/config.yaml
WorkingDirectory=/var/lib/hysteria
User=hysteria
Group=hysteria
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW
NoNewPrivileges=true
Restart=on-failure
RestartSec=2
[Install]
WantedBy=multi-user.target
HY2_UNIT
}
mole_wait_dpkg() {
  while :; do
    if command -v fuser >/dev/null 2>&1; then
      fuser /var/lib/dpkg/lock-frontend /var/lib/dpkg/lock /var/lib/apt/lists/lock >/dev/null 2>&1 || return 0
    else
      # dpkg --audit is read-only and succeeds even while apt owns the lock.
      # Probe the same POSIX record locks dpkg uses, without changing packages.
      command -v python3 >/dev/null 2>&1 || { echo "lock probing requires fuser or python3" >&2; return 1; }
      if mole_run python3 -c '
import fcntl, os, sys
files = []
try:
    for path in sys.argv[1:]:
        if not os.path.exists(path):
            continue
        f = open(path, "r+")
        files.append(f)
        fcntl.lockf(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
except BlockingIOError:
    sys.exit(1)
' /var/lib/dpkg/lock-frontend /var/lib/dpkg/lock /var/lib/apt/lists/lock; then return 0; fi
    fi
    mole_run sleep 3
  done
}
# Package maintainer scripts may touch the same accounts as the HY2 installer.
# Ordinary broken-package errors can be retried by dpkg -i, but never run or
# continue package recovery after the shared deadline expires.
mole_configure_pending() {
  local status
  if mole_run flock /run/mole-userdb.lock dpkg --force-confold --configure -a; then
    return 0
  else
    status=$?
    case "$status" in 124|137) return "$status" ;; esac
  fi
}
mole_download_singbox() {
  local arch digest
  case $(uname -m) in
    x86_64) arch=amd64; digest=4e9b8809aed0e3ac78ad14fa3a0af533402425d736f0cc9dc75b1c03d381b614 ;;
    aarch64) arch=arm64; digest=8f52525d84ff0f4fd2cec4bb12ed330590fc741ea5250fe7cfc94ae1f1069ac2 ;;
    *) echo "unsupported server architecture" >&2; return 1 ;;
  esac
  mole_download "https://github.com/SagerNet/sing-box/releases/download/v1.14.4/sing-box_1.14.4_linux_$arch.deb" "$digest" "$1"
}
mole_install_singbox() {
  local tmp attempt
  tmp=$(mktemp --suffix=.deb)
  mole_download_singbox "$tmp"
  for attempt in 1 2 3; do
    mole_wait_dpkg
    mole_configure_pending
    if mole_run flock /run/mole-userdb.lock dpkg --force-confold -i "$tmp"; then
      if test "$(dpkg-query -W -f='${Status}' sing-box)" = 'install ok installed' && id sing-box >/dev/null 2>&1 && test -s /usr/lib/systemd/system/sing-box.service; then
        rm -f "$tmp"
        return 0
      fi
    fi
    mole_run sleep 5
  done
  rm -f "$tmp"
  echo "sing-box package configuration incomplete" >&2
  return 1
}

# Downloads can overlap. Only dpkg and account creation need the shared lock.
# Wait for both installers, even when one fails, before releasing the boot lock.
mole_install_engines() {
  local tcp_pid udp_pid tcp_rc=0 udp_rc=0
  mole_install_singbox & tcp_pid=$!
  mole_install_hy2 & udp_pid=$!
  wait "$tcp_pid" || tcp_rc=$?
  wait "$udp_pid" || udp_rc=$?
  if (( tcp_rc || udp_rc )); then
    echo "engine installation failed: sing-box=$tcp_rc hysteria=$udp_rc" >&2
    return 1
  fi
}

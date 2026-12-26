#!/usr/bin/env bash
set -euo pipefail
export MOLE_INSTALL_DEADLINE=$(($(date +%s)+420))
source /usr/local/lib/mole-install-functions.sh
mkdir -p /var/log/mole
installer= archive=
trap 'rc=$?; rm -f "$installer" "$archive"; if [ "$rc" = 0 ]; then echo ready; else echo failed; fi > /var/log/mole/brutal.status' EXIT
echo installing > /var/log/mole/brutal.status
# Reading /proc directly avoids a false negative from lsmod receiving SIGPIPE.
if command -v brutalctl >/dev/null 2>&1 && grep -q '^brutal ' /proc/modules; then exit 0; fi
mole_wait_dpkg
mole_run apt-get -qq update || echo "using existing package indexes" >&2
for attempt in 1 2 3; do
  mole_wait_dpkg
  mole_configure_pending
  if mole_run apt-get -qq -o DPkg::Lock::Timeout=60 install -y dkms "linux-headers-$(uname -r)" curl; then
    break
  fi
  if (( attempt == 3 )); then exit 1; fi
  mole_run sleep 5
done
installer=$(mktemp)
archive=$(mktemp --suffix=.tar.gz)
mole_download https://raw.githubusercontent.com/HyNetworks/tcp-brutal/d2397ff8bca04a29fd2de01cf7d2d4b825224de8/scripts/install_dkms.sh 399eebb8df5e14f4ca1e11468b292f27585f633aa56f08d0c20e9eb1d5f35880 "$installer"
mole_download https://github.com/HyNetworks/tcp-brutal/releases/download/v2.0.1/tcp-brutal.dkms.tar.gz 64a2778f308f7684cb5a137d578bc071e373960a3b9b79f9de015b84b29a7299 "$archive"
mole_run bash "$installer" --local "$archive"
mole_run modprobe brutal
command -v brutalctl >/dev/null
grep -q '^brutal ' /proc/modules

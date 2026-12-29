#!/usr/bin/env bash
# Fresh installation only. The operator supplies a root-owned staging directory
# with the pinned engine and this release's Python helper and systemd unit.
set -euo pipefail
umask 077
stage="${1:?missing staging directory}"
v4="${2:?missing public IPv4}"
v6="${3:?missing public IPv6}"
bin=/usr/local/lib/mole-masque
conf=/etc/mole-masque
unit=/etc/systemd/system/mole-masque.service
hash=1c04ae73f5e41073af8fc831bc87f3e835e8d6e5b9a96608a699913497955fce
[[ $EUID == 0 && $stage =~ ^/var/tmp/mole-connect-ip\.[a-zA-Z0-9]{8}$ ]]
[[ ! -L "$stage" && "$(stat -c %u:%a "$stage")" == 0:700 ]]
exec 9>>/run/mole-install.lock
flock -w 20 9
cd "$stage"
for f in sing-box masque.py mole-masque.service; do
    [[ -f $f && ! -L $f && "$(stat -c %u "$f")" == 0 ]]
done
echo "$hash  sing-box" | sha256sum --check --status
for f in "$bin" "$conf" "$unit" prepared; do
    [[ ! -e "$f" && ! -L "$f" ]]
done
[[ "$(systemctl show -p LoadState --value mole-masque.service)" == not-found ]]
for service in hysteria-server sing-box mole-brutal-keeper; do
    systemctl is-active --quiet "$service"
done
before="$(systemctl show -p MainPID --value hysteria-server sing-box mole-brutal-keeper)"
[[ -z "$(ss -H -lun '( sport = :8443 or sport = :18443 )')" ]]
ufw status | awk '/^Status: active/{ok=1} /8443/{found=1} END{exit (!ok || found)}'
python3 -IB masque.py prepare prepared "$v4" "$v6"
./sing-box check -c prepared/server.json
ip -o -4 addr show scope global | awk -v v="$v4" '{split($4,a,"/"); if(a[1]==v) ok=1} END{exit !ok}'
ip -o -6 addr show scope global | awk -v v="$v6" '{split($4,a,"/"); if(a[1]==v) ok=1} END{exit !ok}'

made_bin=0 made_conf=0 made_unit=0 added_rule=0
rollback() {
    local rc=$?
    trap - EXIT
    set +e
    if (( added_rule )); then
        ufw --force delete allow proto udp from 0.0.0.0/0 to "$v4" port 8443
    fi
    if (( made_unit )); then
        systemctl disable --now mole-masque.service
        rm -f "$unit"
        systemctl daemon-reload
    fi
    if (( made_conf )); then
        rm -f "$conf/server.json"
        rmdir "$conf"
    fi
    if (( made_bin )); then
        rm -f "$bin/sing-box" "$bin/masque.py"
        rmdir "$bin"
    fi
    exit "$rc"
}
trap rollback EXIT
mkdir -m 0755 "$bin"
made_bin=1
mkdir -m 0700 "$conf"
made_conf=1
install -m 0755 sing-box "$bin/sing-box"
install -m 0644 masque.py "$bin/masque.py"
install -m 0600 prepared/server.json "$conf/server.json"
install -m 0644 mole-masque.service "$unit"
made_unit=1
systemd-analyze verify "$unit"
systemctl daemon-reload
systemctl enable --now mole-masque.service
ready() {
    systemctl is-active --quiet mole-masque.service &&
        ss -H -lun 'sport = :8443' | awk -v ip="$v4" '$4==ip":8443"{ok++} END{exit !(NR==1 && ok==1)}' &&
        ss -H -lun 'sport = :18443' | awk '$4=="127.0.0.1:18443"{ok++} END{exit !(NR==1 && ok==1)}'
}
for _ in {1..50}; do
    if ready; then break; fi
    sleep 0.1
done
ready
ufw allow proto udp from 0.0.0.0/0 to "$v4" port 8443 comment 'mole-connect-ip'
added_rule=1
ufw status | awk '/mole-connect-ip/ && /8443/{n++} END{exit !(n==1)}'
ready
[[ "$before" == "$(systemctl show -p MainPID --value hysteria-server sing-box mole-brutal-keeper)" ]]
trap - EXIT
printf '%s\n' 'mole-masque ready; existing services unchanged'

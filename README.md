# mole

Deploy a self-hosted REALITY + TCP Brutal VPN in **one command**. Self-healing,
auto-tuned, CN-direct by default. No subscription, no account, no third-party
ingress — you bring a VPS, mole brings everything else.

---

## 3-minute quick start

```bash
# 1. Install mole CLI (macOS)
go install github.com/LeonTing1010/mole@latest

# 2. Buy a VPS on Vultr, copy the API key, then:
export VULTR_API_KEY=...

# 3. One command creates + boots + verifies a full REALITY + hy2 tunnel
mole server deploy --name mole-tokyo --region nrt --plan vc2-1c-2gb

# 4. Connect your laptop — auto-tunes Brutal gain on first up
mole use mole-tokyo
mole up --tune-on-start

# (opt) re-tune anytime after VPS reboot or IP change
mole server tune
```

That's it. ~3 minutes. The VPS runs sing-box v1.14.4 + hysteria2 v2.13.0 +
tcp-brutal v2.0.1 (gracefully falls back to BBR if your VPS lacks kernel headers).
Your client tunnel is self-healing — REALITY leg dies → auto failover to hy2 →
REALITY comes back → auto switch back. Automatic rate tuning is opt-in.

## Deploying a server without the mole CLI

If you already have a VPS and just want to seed it with mole, use one of the
paths below. The default listeners use TCP and UDP port 443. The keeper
listens on loopback port 8098. Client links are in `/etc/mole/config.json`.

### Path 1: cloud-init (Vultr / Hetzner / DO — **recommended**)

```bash
# Vultr example:
vultr-cli instance create \
  --region lax --plan vc2-1c-2gb --os 26 \
  --label mole-server \
  --userdata "$(cat deploy/cloud-init.yaml)"

# Hetzner example:
hcloud server create --name mole --type cx22 --image ubuntu-24.04 \
  --user-data-from-file deploy/cloud-init.yaml
```

After boot (~3 min):

```bash
ssh root@<ip>
cat /etc/mole/config.json   # contains reality_uri and hy2_uri

# On your laptop, paste the reality_uri printed above:
mole server import 'vless://...' --name mole-reality
# Alternatively import hy2_uri as a separate profile:
# mole server import 'hysteria2://...' --name mole-hy2
mole up
```

Cloud-init and the manual installer download both engines concurrently and
check each service before reporting success. Docker extracts the same verified
binaries without running systemd installation hooks. All paths share the
keeper implementation. After editing deployment assets, regenerate cloud-init with
`python3 scripts/render-cloud-init.py > deploy/cloud-init.yaml`.

Everything — sing-box, hy2, Brutal DKMS, Brutal keeper, self-signed cert,
REALITY keys, UUID, hy2 password — is generated on first boot. **No hardcoded
secrets in the cloud-init file.** Brutal DKMS is optional; the tunnel works
without it (falls back to BBR), so a VPS image missing kernel headers never
blocks REALITY.

### Path 2: Docker

```bash
# On any Docker host with kernel 6.1+ (tcp-brutal v2 requires it):
docker build -t mole-server deploy/

docker run -d --name mole-server --net host --privileged \
  -e MOLE_SERVER_IP=<public-server-ip> \
  -v /etc/mole:/etc/mole \
  -v /proc:/proc \
  mole-server

# Brutal DKMS still needs to be installed on the HOST (kernel module, not container):
sudo install -m 644 deploy/install-functions.sh /usr/local/lib/mole-install-functions.sh
sudo bash deploy/install-brutal.sh
```

Secrets are generated on first start and retained in the mounted `/etc/mole`.
Existing `REALITY_PRIV`, `REALITY_SHORT`, `USER_UUID`, and `HY2_PASSWORD` environment
values are supported; a conflicting value on restart is rejected. Client links are
in `/etc/mole/config.json`, mode 0600. The keeper listens only on loopback.
Docker requires host-installed TCP Brutal for pacing; both transports work without it.

For manual installation on Debian/Ubuntu, run `sudo bash scripts/mole-server.sh`
from this checkout. `MOLE_REVISION` selects the source revision to download;
`MOLE_SERVER_IP` supplies the public IP when automatic discovery is unavailable.

### Path 3: mole CLI (full lifecycle)

```bash
mole server deploy              # create VPS, verify, record
mole server ls                  # list deployed (alias: list)
mole server verify <name>       # re-check without repairing
mole server destroy <name>      # delete VPS + local record
mole server sync                # diff local list vs Vultr API (alias: reconcile)
mole server adopt <instance-id> --password <hy2> # adopt a Vultr instance
mole server import <uri>        # import a hysteria2:// or REALITY vless:// link
mole server link [name]         # print vless:// link for other clients
mole server tune [name]         # auto-scan Brutal cwnd_gain (alias: gain-tune)
```

---

## Core capabilities

### Dual-leg transport with automatic failover

On dual-transport nodes, startup checks REALITY (TCP) and Hysteria2 (UDP)
in parallel. Each protocol can use a different address family. The client
keeps the configured IPv4 preference and cancels the IPv6 probe as soon
as IPv4 succeeds. Direct routes for node addresses cover individual hosts
(`/32` for IPv4 and `/128` for IPv6).

```bash
mole leg auto        # REALITY primary, hy2 fallback (default)
mole leg adaptive    # opt in to matched download comparisons and failover
mole leg reality     # pin to REALITY only
mole leg hy2         # pin to hy2 only
```

Adaptive mode requires both transports and a Hysteria2 bandwidth ladder.
When enabled from a pinned UDP leg, Mole verifies its keeper and Internet
egress before retaining it as the starting path. On the next healthy, idle
scheduler tick, Mole compares REALITY with the selected
HY2 rung on isolated keeper routes. It keeps failure recovery enabled.
Healthy links are rechecked hourly. A physical link or rung change can
trigger an earlier comparison after eight minutes. The first pair uses
4 MiB of payload. Only a qualifying challenger earns a second pair in reverse
order, for 8 MiB total. These downloads count toward your data allowance.

Each pair needs over 20% higher throughput, a shorter sum of download time
and one loaded request, and a loaded request within one second. The candidate
must also pass a fresh Internet egress check. Missing observations, a local
link problem or a change in the current route invalidate the comparison.
A speed-selected HY2 leg stays eligible for immediate failure recovery.
Normal health failover retains its own recovery checks. The optional TCP rate
governor can still remeasure capacity on a healthy speed-selected HY2 path.
Use `mole leg auto` to stop comparisons. A manual pin also cancels adaptive
mode. Older running daemons keep their existing pin until the next `mole up`.

### HY2 rate selection

Combine `mole leg adaptive` with `mole ceiling tune` to tune the HY2 rate
while keeping automatic failover. The private probe route loads at
`mole up`. The saved seed is the upper limit. While HY2 is the healthy
speed-selected path, Mole compares one adjacent rung at most every 30
minutes, starting with the lower neighbour. It can climb back to the seed.
A physical link change or restart discards the in-memory result. Numeric
pins and clock control disable these comparisons.

Each comparison downloads 4 MiB, or 8 MiB if the first pair qualifies.
Both orders must shorten download time plus one loaded keeper request.
A candidate must meet one of these conditions in each pair.

- At least 10% more throughput with latency growth limited to the larger
  of 25 ms and 25% of baseline latency.
- At least 90% of baseline throughput with a latency reduction of at least
  25% and at least 50 ms.

The candidate also needs a loaded response within one second and a fresh
Internet check within one second. Missing samples or a change of route,
link or user setting stop the decision. Emergency fallback and health
backoff take priority. `mole ceiling` reports the requested limit and whether
the running supervisor has applied the mode.

Adaptive comparisons and automatic TCP tests start only after two consecutive
seconds below 64 KiB/s of combined sing-box traffic. Missing traffic readings
defer the test. After a local link outage, Mole waits three minutes before
testing again. One scheduler tick can start only one comparison. While HY2
is selected for speed, the standby TCP governor can run at most one cycle
per hour. Health checks, automatic failover and pacing refreshes continue
independently. Traffic that begins after a test starts can still overlap it.

For download-priority Hysteria2 without protocol comparisons, run
`mole ceiling tune` once. On a dual-transport node, use `mole leg hy2` for
this startup-only comparison. At each
`mole up`, Mole starts from the saved rung or the last confirmed result for
that node. It then compares up to two nearby rungs using the node's keeper,
without switching foreground traffic during the test. A candidate needs two
complete download samples that each beat the starting rung by more than 20%.
The startup comparison transfers at most 24 MiB. A failed or inconclusive
comparison keeps the starting rung.

This tunes client-to-node downloads over Hysteria2. Upload, Internet egress,
and the choice of transport are outside the comparison. A numeric
`mole ceiling` command returns to a fixed rung. `mole ceiling auto` returns to
the time-of-day schedule.

Automatic mode uses one transport for new connections: REALITY while it is
healthy, Hysteria2 after confirmed primary failure, and REALITY again after
confirmed recovery. Manual protocol pins override automatic selection. Local
link failures do not count as transport failures; existing ENOBUFS self-healing,
scheduled ceilings and TCP pacing remain active.

A single application connection uses a single transport.
The optional REALITY rate governor is independent and remains opt-in. The old
`both` mode has been removed; a saved `both` pin is treated as `auto` when this
version starts. Existing connections retain their transport when the selector
changes.

### Optional web isolation

Enable `mole interactive on` with `mole leg adaptive` and `mole ceiling tune`
before a normal start. Run `mole interactive` to distinguish the saved
preference from live selectors. `mole interactive off` requests a return to
the shared connection on the next scheduler tick.

On healthy, elected HY2 at 80/10 Mbps or above, Mole checks both sessions
against the same small URL. Web isolation requires two wins by at least
40 ms and 20% each. A failed check or a slowdown beyond the larger of
40 ms and 20% returns web traffic to the main path. Only while split,
Mole reserves 20/3 Mbps for web traffic. At 200/26 the bulk session
gets 180/23. These are congestion control settings, not measured speeds
or a hard cap across old and new flows. Only already proxied TCP ports
80 and 443 on the following domain suffixes qualify.

- Chat and API traffic on chatgpt.com, openai.com, oaistatic.com,
  claude.ai and anthropic.com
- Search on www.google.com, www.bing.com and duckduckgo.com

Large transfers on the same sites share the web session. Existing
connections continue on their original path. A failed web check, a
manual pin or an emergency handoff returns new requests to the main path.

At most once per minute the scheduler measures a small request through
the bulk session between two aggregate traffic readings. It requires
at least 256 KiB/s upstream and at most a quarter as much downstream in
both readings. Two consecutive delays at least twice a recent quiet
baseline and at least 150 ms higher halve the aggregate upload setting
without changing the download rung, even if both paths still share one
connection. After five minutes, three healthy
upload samples can restore it. A healthy idle reading after 15 minutes
also releases the limit. No synthetic upload runs in the daemon.

### TCP Brutal congestion control

On the REALITY path the optional [tcp-brutal](https://github.com/apernet/tcp-brutal)
kernel module paces TCP traffic to the client. The keeper tracks peers on
the configured REALITY port. Hysteria2 uses its own QUIC congestion control.

```bash
mole ceiling              # show current rung + auto profile
mole ceiling 40           # pin to 40 Mbps (no reconnect — Clash API call)
mole ceiling auto         # back to time-of-day schedule

mole server tune [name]   # compare TCP window gains on the running dual-transport node
mole up --tune-on-start   # tune on first up when brutal_gain is unset
```

The gain sweep tests 10, 15, 20, 25 and 30 using eight parallel streams.
Each sample carries six seconds of data at the initial pacing rate, capped
at 64 MiB. The payload stays constant throughout the sweep. If the two best
results are within 15%, three alternating rounds compare their medians.
The manual command verifies the selected gain with one more download before
saving it. A failed sweep attempts to restore the original gain. The rate
governor waits for an active sweep to finish before probing again.

### Automatic REALITY rate tuning

TCP Brutal paces at exactly the rate it is told and never probes for more. That
is why it beats BBR on long, lossy paths: no slow-start climb, and path loss is
not mistaken for congestion. The price is that a wrong rate is never
self-corrected, and the bottleneck is usually the side the node cannot see —
Wi-Fi, a saturated uplink, a tethering quota. Declare 600 Mbps over a 30 Mbps
Wi-Fi link and Brutal will keep flooding it; single streams collapse to a
fraction of the link.

Set `reality_rate_auto` on the server entry to hand the declared rate to a
client-side governor instead:

```json
{ "name": "icn-...", "reality_down_mbps": 35, "reality_rate_auto": true }
```

`reality_down_mbps` is the initial rate. Automatic mode can reuse the last
confirmed tuning result for the same node, local network and initial setting,
bounded by the configured peak. On stable links the rate governor itself generates no periodic bulk tests.

On a matching network, a saved rate skips the startup download when the
radio speed is comparable. A new network, a twofold change in Wi-Fi speed
or recovery after an outage can trigger a fresh comparison. Older Wi-Fi
cache entries without a radio reading need one refresh.

Each comparison uses one baseline and at most one higher-rate trial, each
up to 16 MiB. A severe shortfall can lower the rate immediately. A healthy baseline
permits a 35% step even on an asymmetric radio. A high transmit rate can
justify a larger trial up to half that reading or four times the original
rate, whichever is lower. All trials respect the configured ceiling. The trial needs at least 10% more throughput and acceptable
loaded latency. Mole restores the baseline on rejection and limits an
accepted rate to 125% of measured payload throughput. A severe reduction or
incomplete comparison allows one retry after at least eight minutes with a fresh
link reading, subject to the idle and standby limits above. Until measured, the reduced rate can seed the next startup
but cannot suppress the next comparison.

For a known connection, set `reality_down_mbps` to the measured rate and leave
`reality_rate_auto` off. Direct keeper edits can be overwritten by the daemon.

Off by default — leaving `reality_rate_auto` unset keeps `reality_down_mbps` a
fixed pin.

### Self-healing supervisor

The daemon checks the active route and reconciles it with the selected profile.

| Tick | Checks | Action |
|---|---|---|
| 1 min | Health and ENOBUFS flood counter | Step down after sustained flooding and up after 15 clean minutes. Hold during local link failures and path outages. |
| 10 min or rate change | REALITY pacing | Refresh the rate and flag unpaced operation after two unconfirmed updates. |
| Continuous | Fresh connections and keepalives | Check the alternate path before switching new flows. |
| Engine restart | Selector and pacing | Reapply the current settings and request a fresh keepalive. |

Use `mole status` to check the active path, pacing and lid-close policy.

### CN-direct routing by default

All traffic is split at the TUN boundary:

- **China IPs** (`geoip-cn.srs`) → **direct** interface (no tunnel, no VPS)
- **Foreign IPs** → through the VPS tunnel
- **Chinese `.com` sites** (baidu, bilibili, xiaohongshu, aliyun, …) → real
  IP via AliDNS (`geosite-cn.srs`), so they route direct *not* to the VPS

DNS uses sing-box's **fake-IP generator** for foreign A queries — no upstream
dependency. If your VPS dies, foreign sites hang (as designed) but domestic
sites keep working.

### Kill switch (macOS)

PF anchor `com.apple/mole` is armed **before** sing-box starts. Physical
interface egress is blocked except for the VPS endpoint, China IPv4 space,
LAN, and DHCP. If sing-box dies, foreign connections **block** (fail-closed)
rather than silently leaking. `mole down` disarms it.

### Fake-IP persistence

DNS metadata (`~/.mole/sing-box-cache.db`, mode 0600) survives restarts so
cached application mappings don't force fresh fake-IP allocations and connection
drops on engine restart.

---

## CLI quick reference

```
mole up          [--no-killswitch] [--no-destroy-on-lid-close]   # bring tunnel up (background)
mole down        [--destroy]                                      # tear down; optionally destroy VPS
mole status                                                       # server, leg, rung, health, exit IP
mole ceiling     [mbps|auto|tune]                                      # show or pin bandwidth rung
mole leg         [auto|adaptive|reality|hy2]                               # show or pin leg mode
mole reload                                                       # reload custom-rules.json + hotrule-sets

mole server deploy    [--name X --region Y --plan Z --no-reality --no-hy2]
mole server destroy   <name>
mole server ls
mole server sync      [--destroy-remote]
mole server verify    <name> [--timeout 6m]
mole server looking-glass      # direct ping and ICMP traceroute to Vultr Tokyo and Seoul
mole server adopt     <reality-uri> [<hy2-uri>]
mole server import    <config.json>
mole server link      [name] [--hy2]
mole server tune [name]
```

---

## What's inside

| Layer | Component | Role |
|---|---|---|
| Client | sing-box **v1.14.4** | TUN + routing + DNS + REALITY/hy2 outbound + Clash API |
| Client | **smux** (not yamux!) | Session pooling — 8 connections share one TCP, ~82% faster |
| Server | sing-box v1.14.4 | REALITY inbound (VLESS + XRay reality) |
| Server | hysteria2 **v2.13.0** | Hy2 inbound on same port + TLS cert |
| Server | TCP Brutal **v2.0.1** | Kernel module, cwnd_gain tuned per-IP |
| Server | Brutal keeper | Python (stdlib) on :8098 — in-band rate push + bulk test + health |
| Client | mole supervisor | Scheduler: ceiling pin/clock, leg pin, failover, self-heal, keeper confirm |

Pinned versions + SHA-256 digests in `cmd/nodeinstall.go` and `cmd/brutal.go`.
Upgrading requires updating both. Version qualification before use: mole
flags new sing-box minor releases as `unverified` on a fresh VPS.

### Architecture

```
┌─ Laptop ─────────────────────────────────────────────┐
│ mole daemon (supervisor)                              │
│  ├── sing-box TUN (gVisor stack, auto_route=1, strict)│
│  ├── Clash API (selector flip, no reconnect)          │
│  ├── Brutal rate push → forwarder → keeper            │
│  └── keepalive + self-healing                         │
│                                                       │
│  REALITY outbound ────────── TCP/443 ──┐              │
│  hy2 ladder (selector × 8) ─ QUIC/443 ─┤              │
└────────────────────────────────────────┼──────────────┘
                                         │
                                    VPS /443
                                         │
              ┌──────────────────────────┼──────────────────────────┐
              │                          │                          │
    REALITY inbound              hy2 inbound              Brutal keeper
    (VLESS + reality)         (password + salamander)    (:8098 loopback)
              │                          │                          │
              └──────────────────────────┴──────────────────────────┘
                                         │
                                    kernel 6.1+
                                         │
                                  tcp-brutal DKMS
                                  rate + cwnd_gain per-peer
```

---

## Requirements

| | Client (macOS) | VPS |
|---|---|---|
| OS | macOS 13+ | Ubuntu 22.04+ (Debian bookworm also works) |
| Runtime | sing-box v1.14.x | sing-box v1.14.4 + hysteria2 v2.13.0 |
| Privilege | root (`mole up` sudo-execs) | — |
| Outbound | — | port 443/tcp + 443/udp open |
| Kernel | 6.0+ for Brutal (graceful skip) | 6.1+ strongly recommended |

## Testing

```bash
go test ./...              # all packages; live tests need a mole tunnel up
go test ./core -v -run Leg  # specific sub-suite
```

37% test coverage (10k of 27k lines). Live tests measure real bulk throughput,
real ENOBUFS pressure, real keeper confirmations. No mocks for transport paths.

## Status

- **Sing-box** v1.14.4 ✓ qualified
- **Hysteria2** v2.13.0 ✓ qualified
- **TCP Brutal** v2.0.1 ✓ qualified (with cwnd_gain tuning, gain=20 default, per-IP override via `server tune`)
- **cloud-init.yaml** ✓ — Vultr / Hetzner confirmed boot
- **Dockerfile** ✓ — local build + run tested

## License

MIT

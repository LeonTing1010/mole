package cmd

import (
	"fmt"

	nodeassets "github.com/LeonTing1010/mole/deploy"
)

// TCP Brutal on the REALITY leg.
//
// Measured 2026-09-06 on a CN→KR path dropping 3–6% of packets, paired
// 8 MB samples in the same minutes: REALITY under BBR carried a median 19 Mbps
// with a floor of 3.5; the same leg under Brutal carried 24 with a floor of
// 13; hy2's Brutal carried 31 but failed 27 of 30 new connections. Brutal is
// what makes hy2 fast on a lossy evening, and it is a congestion control, not
// a transport — apernet ships it as a kernel module (tcp-brutal v2) that
// applies per destination to any TCP the host sends. So the fast property
// moves onto the leg that has the stable property, and switching legs turns
// from the normal case into the safety net.
//
// v2 needs nothing from the application: `brutalctl add <client>/32 <mbps>`
// once, and every TCP connection the node opens or accepts toward that
// address is paced at that rate. What it does need is the client's address
// and the rate, both of which change — the address with every Wi-Fi
// re-association, the rate with every ceiling rung — and neither end can
// reach the other out of band (the management API was deleted for good
// reasons; the cloud firewall admits UDP/443 and TCP/443 only). Hence the
// keeper below: a loopback-only service on the node that
//
//   - adds the rule for every peer currently established on the REALITY port — the
//     node's own socket table is the one place the client's address is
//     already known — at the current rate, every few seconds;
//   - accepts the rate IN-BAND: the client fetches
//     http://127.0.0.1:8098/rate?mbps=N through the REALITY leg, the node's
//     sing-box dials its own loopback, and the keeper applies N. Reachable
//     only through the authenticated tunnel, so no new surface;
//   - serves /bulk?bytes=N, a throughput sample that measures exactly the
//     VPS→client segment with no origin in the way and no rate limit
//     (speed.cloudflare.com answers a rate-limited request with one byte and
//     200 OK). For hand-run A/Bs through the tunnel.

// brutalKeeperSnippet installs the module and the keeper, with the given
// default rate. No shebang, no `set -e` of its own: the module install can
// fail on a kernel without headers, and that must not take the REALITY
// server down with it — the leg then simply runs BBR, as it did before.
func brutalKeeperSnippet(defaultMbps, port int) string {
	return fmt.Sprintf(`
# ---- TCP Brutal for the REALITY leg (see cmd/brutal.go) ----
export DEBIAN_FRONTEND=noninteractive
echo %d > /etc/mole-brutal-rate
cat > /usr/local/bin/mole-brutal-keeper << 'PYEOF'
%s
PYEOF
chmod 755 /usr/local/bin/mole-brutal-keeper
cat > /etc/systemd/system/mole-brutal-keeper.service << 'EOF'
[Unit]
Description=mole: TCP Brutal rule keeper and in-band rate endpoint for the REALITY leg
After=network-online.target

[Service]
Environment=MOLE_REALITY_PORT=%d
ExecStart=/usr/bin/python3 /usr/local/bin/mole-brutal-keeper
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
EOF
cat > /usr/local/lib/mole-install-functions.sh << 'INSTALL_FUNCTIONS'
%s
INSTALL_FUNCTIONS
cat > /usr/local/bin/mole-brutal-install << 'BRUTAL_INSTALL'
%s
BRUTAL_INSTALL
chmod 755 /usr/local/bin/mole-brutal-install
mkdir -p /var/log/mole
cat > /etc/systemd/system/mole-brutal-install.service << 'BRUTAL_UNIT'
[Unit]
Description=mole optional TCP Brutal installation
After=network-online.target sing-box.service
[Service]
Type=oneshot
ExecStart=/usr/local/bin/mole-brutal-install
TimeoutStartSec=425
StandardOutput=append:/var/log/mole/brutal-install.log
StandardError=append:/var/log/mole/brutal-install.log
ExecStopPost=/bin/sh -c 'test "$SERVICE_RESULT" = success || echo failed > /var/log/mole/brutal.status'
BRUTAL_UNIT
systemctl daemon-reload
if ! systemctl enable mole-brutal-keeper || ! systemctl restart mole-brutal-keeper; then
  echo "Brutal keeper unavailable; REALITY transport remains active" >&2
fi
systemctl start --no-block mole-brutal-install || echo "Optional Brutal installer could not start" >&2
`, defaultMbps, brutalKeeperPy, port, nodeInstallFunctions, nodeassets.InstallBrutal)
}

// The keeper uses the node's standard Python runtime.
var brutalKeeperPy = nodeassets.BrutalKeeper

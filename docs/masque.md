# Optional CONNECT-IP for one verified deployment

This feature uses the [sing-box MASQUE client](https://sing-box.sagernet.org/en/docs/configuration/endpoint/masque-client/) and [server](https://sing-box.sagernet.org/en/docs/configuration/endpoint/masque-server/) from [1.15.0-beta.7](https://github.com/SagerNet/sing-box/releases/tag/v1.15.0-beta.7). Keep both stable executables. Normal deployments and manual transport pins continue to use the standard client. The beta client runs the entire configuration, including the TUN. The default hybrid mode keeps the original two transports. It uses its own FakeIP database and startup measurement key.

## What changes

| Traffic | Hybrid routing |
| --- | --- |
| DNS, block, explicit direct rules, QUIC rejection, interactive websites and management probes | Retain their previous priority |
| Proxied TCP on 80 and 443, either IP family | Main or interactive transport |
| Other proxied IPv4 TCP | Main transport |
| Remaining eligible UDP and IPv6 traffic from the TUN | Verified CONNECT-IP, falling back to the main selector |

### Using CONNECT-IP as the primary transport

On an enrolled node with a verified REALITY fallback, run `mole masque primary` and keep `mole leg adaptive` selected. At the next normal start all previously proxied traffic, including web TCP and upstream encrypted DNS, follows a single selector. The configuration omits HY2, its probes, rate ladder, calibration, pacing changes and interactive lane. It retains the existing direct, block, DNS interception and QUIC rules. HY2 preferences stay saved for later use.

The selector starts on REALITY. CONNECT-IP must prove both address families and packet sizes within four seconds. After selection, a fixed loopback forwarder on TCP/8100 resolves `one.one.one.one` through encrypted DNS and verifies the HTTPS exit address over the selected path. On failure the client selects REALITY, reads back the selection and checks delivery again. Neither a successful API call nor a previously cached selection can qualify the path. If the beta is unavailable at startup, the stable client can run REALITY alone. A failed exit check on both paths prevents readiness.

Use `mole masque hybrid` to restore the default split at the next normal adaptive start. Both mode commands verify the gateway and preserve the running session. A manual leg policy takes priority at startup. In primary mode, requesting a leg pin retires CONNECT-IP to REALITY. HY2 needs a new normal start because this configuration contains no HY2 transport.

### Network and address families

The outer connection uses IPv4 UDP/8443, HTTP/3 and a pinned TLS identity. It carries both inner address families. The node uses userspace forwarding to public TCP and UDP destinations. A website can observe the node's exit when its connection uses the proxy. Direct destinations continue to see the normal direct exit. The access network can observe the gateway address, UDP port, packet sizes and timing. This does not hide traffic metadata.

Mole keeps fake A records for proxied domains and gets real AAAA records through the main transport's encrypted resolver. A site with no AAAA answer keeps working over IPv4. Domestic and explicitly direct names retain the existing IPv4 DNS policy. The physical-interface kill switch is unchanged. Application address selection still matters. See [Happy Eyeballs](https://www.rfc-editor.org/rfc/rfc8305.html).

### Applications with their own resolver

An application such as WeChat can obtain a domestic IPv6 address without using system DNS. Accepting a TCP connection in the TUN and then failing on the physical IPv6 guard can surface as an upload error. For TCP ports 80, 443 and 8080, Mole now rejects the initial connection when the destination has no reverse DNS mapping and would reach the automatic domestic direct rule. This gives the application a chance to try IPv4. The rule applies across applications and keeps sending resets during bursts. See [sing-box pre-match](https://sing-box.sagernet.org/en/docs/configuration/shared/pre-match/) and [reject](https://sing-box.sagernet.org/en/docs/configuration/route/rule_action/#reject).

The rule preserves earlier choices identifiable at connection time, including explicit IP routes and the VPS. A hostname available only after sniffing cannot influence a decision made before the handshake. A client with only an IPv6 address and no fallback can still fail. This change opens no physical IPv6 path. It takes effect when a new CONNECT-IP configuration loads. Domain-only hot reloads do not replace TUN rules.

## Verification and control

- `mole masque status` reports the local preference, engine verification, adaptive mode and live state separately.
- `mole masque check` uses an isolated client, a bound uplink, four ephemeral loopback ports, and fixed destinations. It leaves the active TUN, DNS and primary selections alone.
- `mole masque off` withdraws the opt-in and sends new proxied flows to the existing main transport in hybrid mode or REALITY in primary mode. A normal subsequent start restores the stable client. The service, the node firewall rule and the saved registration remain available.
- `mole masque on` checks the registered gateway again and restores its saved preference at the next adaptive start. A new registration defaults to hybrid. No mode switch reconnects the VPN.

At startup and after a network change the running engine must independently pass both HTTPS exit checks and both UDP checks. HTTPS goes to Cloudflare's `one.one.one.one/cdn-cgi/trace` at fixed IPv4 and IPv6 addresses. Only the match against the verified VPS address is needed. The UDP payloads carry fresh random data and fill a 1280-byte inner IP packet. The gateway maps two documentation addresses exclusively to a size-checked, loopback-only echo. UDP success tests the tunnel, while the two HTTPS checks also verify external delivery.

In hybrid mode the optional proof runs in parallel with the primary exit check with a two-second deadline. The relay selector starts on the primary and is read back after changes. A failed probe leaves the primary available. A local beta preflight or initial engine failure gets one checked standard configuration attempt. In both modes, once active, the gateway receives a small alternating UDP check every 30 seconds. Every tenth round rechecks both exits and UDP paths. A miss triggers immediate confirmation. Repeated failure retires the relay until the next verified start. In primary mode the health check also retires a failing application path even if UDP echoes still work. Existing connections may keep their original transport.

## Install on an existing node

Use a deployment with both verified public addresses and REALITY. The default hybrid policy also requires HY2 and a bandwidth ladder. The existing deployment process provisions both transports. Check that the firewall group is scoped to the intended node. Additions to a shared group also apply to other attached instances.

1. Verify the [release](https://github.com/SagerNet/sing-box/releases/tag/v1.15.0-beta.7) and revision `1914b7044e237153661c19205a4f9f9fc525354d`. Place the extracted macOS arm64 binary in `~/.mole/bin/masque-1.15.0-beta.7/sing-box` with mode 0700. The client verifies the extracted digest in `core/masque_engine.go` before executing it.
2. On the verified Ubuntu amd64 host, create a private root-owned directory with `mktemp -d /var/tmp/mole-connect-ip.XXXXXXXX`. Place the extracted Linux `sing-box`, `deploy/masque.py`, `deploy/mole-masque.service` and `deploy/install-masque.sh` there. Run `bash install-masque.sh "$PWD" "$PUBLIC_V4" "$PUBLIC_V6"` from that directory. The installer checks the engine digest, existing services, addresses and ports. It creates a separate dynamic-user systemd service, adds one IPv4 UFW rule, and rolls back its own changes on failure.
3. Permit inbound IPv4 UDP/8443 at the provider for this node. Retain the rule receipt. Transfer only `prepared/client.json` over the verified administrative channel to `mole masque enroll` on standard input. Keep secrets out of command arguments, logs and source control. Enrollment verifies the current deployment and both exits before writing `masque.json` and `masque.enabled` under that deployment. It refuses to overwrite an existing registration.
4. Confirm `mole masque status`, delete the private staging files and retain the protected server configuration in `/etc/mole-masque/server.json`. Use `mole leg adaptive` for the next normal start. Verify live state with `mole status -v`. The generated certificate lasts 365 days. Rotate the certificate and registration together before expiry. Rebuilt nodes need fresh enrollment.

For full removal, disable the client, remove only the recorded provider rule and matching UFW entry, then disable and stop `mole-masque.service`. Check ownership before removing its unit, `/usr/local/lib/mole-masque` and `/etc/mole-masque`. Preserve the standard sing-box, HY2 and keeper services.

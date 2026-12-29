"""Provision one independent HTTP/3 CONNECT-IP service. Run only on the node."""

import argparse
import ipaddress
import json
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile


NAME = "gateway.mole.invalid"
PORT = 8443
ECHO = 18443
PROBES = ["192.0.2.7/32", "2001:db8::7/128"]
EXCLUDED = [
    "0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
    "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
    "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
    "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "::/128", "::1/128",
    "::ffff:0:0/96", "64:ff9b::/96", "100::/64", "2001::/32", "2001:db8::/32",
    "2002::/16", "fc00::/7", "fe80::/10", "ff00::/8",
]


def prepare(target, v4, v6):
    v4, v6 = str(ipaddress.IPv4Address(v4)), str(ipaddress.IPv6Address(v6))
    target.mkdir(mode=0o700)
    with tempfile.TemporaryDirectory(dir=target) as scratch:
        key = Path(scratch) / "key"
        cert = subprocess.run([
            "openssl", "req", "-x509", "-nodes", "-newkey", "ec",
            "-pkeyopt", "ec_paramgen_curve:P-256", "-keyout", str(key),
            "-days", "365", "-subj", "/CN=" + NAME,
            "-addext", "subjectAltName=DNS:" + NAME,
            "-addext", "basicConstraints=critical,CA:FALSE",
            "-addext", "extendedKeyUsage=serverAuth",
        ], capture_output=True, check=True, text=True, timeout=20).stdout
        tls = dict(enabled=True, server_name=NAME, certificate=cert, key=key.read_text())
    password = secrets.token_urlsafe(32)
    client = dict(server=v4, password=password, certificate=cert)
    ep = dict(type="masque-server", tag="gateway", listen=v4, listen_port=PORT,
              version=[3], system=False, mtu=1280, tls=tls,
              address=["10.247.83.1/24", "fd78:6d6f:6c65:1::1/112"],
              users=[dict(username="mole", password=password)])
    rules = [
        dict(inbound=["gateway"], network="udp", ip_cidr=PROBES, port=[ECHO],
             action="route", outbound="egress", override_address="127.0.0.1"),
        dict(ip_cidr=EXCLUDED + [v4 + "/32", v6 + "/128"], action="reject"),
        dict(inbound=["gateway"], network=["tcp", "udp"], ip_cidr=["0.0.0.0/0", "2000::/3"],
             action="route", outbound="egress"),
        dict(action="reject"),
    ]
    server = dict(log=dict(disabled=True), endpoints=[ep], route=dict(rules=rules),
                  outbounds=[dict(type="direct", tag="egress")])
    for name, data in (("server", server), ("client", client)):
        path = target / (name + ".json")
        path.touch(mode=0o600, exist_ok=False)
        path.write_text(json.dumps(data) + "\n")


def probe(payload):
    return len(payload) in (1232, 1252) and payload.startswith(b"mole-ip-1")


def serve(engine, config):
    # systemd owns the entire control group. An engine exit also ends the echo.
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
        sock.bind(("127.0.0.1", ECHO))
        sock.settimeout(2)
        with subprocess.Popen([engine, "run", "-c", config]) as proc:
            try:
                while proc.poll() is None:
                    try:
                        packet, peer = sock.recvfrom(1253)
                    except socket.timeout:
                        continue
                    if peer[0] == "127.0.0.1" and probe(packet):
                        sock.sendto(packet, peer)
            finally:
                if proc.poll() is None:
                    proc.terminate()
    return 1


def main():
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="action", required=True)
    init = commands.add_parser("prepare")
    init.add_argument("target", type=Path)
    init.add_argument("ipv4")
    init.add_argument("ipv6")
    run = commands.add_parser("serve")
    run.add_argument("engine")
    run.add_argument("config")
    args = parser.parse_args()
    if args.action == "prepare":
        prepare(args.target, args.ipv4, args.ipv6)
        return 0
    return serve(args.engine, args.config)


if __name__ == "__main__":
    sys.exit(main())

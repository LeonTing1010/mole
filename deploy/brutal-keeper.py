#!/usr/bin/env python3
# mole-brutal-keeper: see cmd/brutal.go in mole. Loopback only.
import http.server, ipaddress, os, subprocess, threading, time, urllib.parse

# The two env overrides exist so the keeper can be run and tested off the node.
# Unset — which is how systemd starts it — they are exactly the old constants.
RATE_FILE = os.environ.get("MOLE_BRUTAL_RATE_FILE", "/etc/mole-brutal-rate")
GAIN_FILE = os.environ.get("MOLE_BRUTAL_GAIN_FILE", "/etc/mole-brutal-gain")
PROC_RULES = "/proc/net/tcp_brutal/rules"
PORT = int(os.environ.get("MOLE_BRUTAL_PORT", 8098))
LISTEN = "127.0.0.1"
LEG_PORT = int(os.environ.get("MOLE_REALITY_PORT", 443))
BLOCK = os.urandom(1 << 20)  # 1 MiB of incompressible bytes, repeated for /bulk
DEFAULT_MBPS = max(1, int(os.environ.get("MOLE_DEFAULT_MBPS", "100")))
DEFAULT_GAIN = max(5, min(80, int(os.environ.get("MOLE_DEFAULT_GAIN", "20"))))  # 2.0x window (Brutal INIT_CWND_GAIN). 2026-11-10 A/B on good IPs showed
                    # gain=20 + rate=600 (473 Mbps non-peak) beats gain=15 + rate=600 (213 Mbps).
                    # The /gain HTTP endpoint lets operators tune this per-IP without re-deploying;
                    # gain=15 may still be optimal on lossy IPs where too many in-flight packets
                    # cause loss/retransmit collapse.

def read_setting(path, default):
    try:
        with open(path) as stream:
            return int(stream.read())
    except (OSError, ValueError):
        return default


def write_setting(path, n):
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        f.write("%d\n" % n)
    os.replace(tmp, path)


def read_rate():
    return max(1, read_setting(RATE_FILE, DEFAULT_MBPS))


def read_gain():
    return max(5, min(80, read_setting(GAIN_FILE, DEFAULT_GAIN)))


def peers():
    """Addresses currently established on the leg port, as the node sees them.

    Never raises: this is called from a request handler, and an exception here
    would close the connection on the client, which reads as "the keeper did
    not answer" — indistinguishable from a dead tunnel, and one of the few
    failures that would leave the client with no reason to report.
    """
    try:
        out = subprocess.run(["ss", "-Htn", "state", "established", "( sport = :%d )" % LEG_PORT],
                             capture_output=True, text=True, check=True, timeout=2).stdout
    except Exception:
        return set()
    ips = set()
    for line in out.splitlines():
        cols = line.split()
        if len(cols) < 4:
            continue
        host, sep, port = cols[3].rpartition(":")
        if not sep or not port.isdecimal() or not 0 < int(port) <= 65535:
            continue
        try:
            address = ipaddress.ip_address(host.removeprefix("[").removesuffix("]"))
            address = address.ipv4_mapped if isinstance(address, ipaddress.IPv6Address) and address.ipv4_mapped else address
            if address.is_unspecified or address.is_multicast or "%" in str(address):
                continue
            ips.add(str(address))
        except ValueError:
            continue
    return ips

applied = set()  # peers confirmed by the last sweep
lock = threading.RLock()

def module_ok():
    try:
        with open("/proc/modules") as f:
            if any(line.startswith("brutal ") for line in f):
                return True, ""
    except Exception as e:
        return False, "cannot read /proc/modules: %s" % e
    return False, "kernel module 'brutal' is not loaded"

def apply():
    """Reconcile both the pacing rule and route for each current peer."""
    with lock:
        rate = read_rate()
        gain = read_gain()
        ok, detail = module_ok()
        ips = peers()
        applied.clear()
        if not ok:
            return 0, len(ips), detail
        routes = ensure_routes(ips)
        for ip in routes:
            prefix = str(ipaddress.ip_network(ip))
            try:
                with open(PROC_RULES, "w") as f:
                    f.write("add %s rate=%d gain=%d\n" % (prefix, rate * 125000, gain))
                applied.add(ip)
            except OSError as e:
                detail = "/proc write failed: %s" % str(e)[:200]
        if ips - routes and not detail:
            detail = "Brutal route not installed"
        if not ips:
            detail = "no peer established on TCP/%d" % LEG_PORT
        return len(applied), len(ips), detail


def ensure_routes(ips):
    """Return only peers with a confirmed route marking Brutal as their CC."""
    confirmed = set()
    for version in (4, 6):
        prefixes = {str(ipaddress.ip_network(ip)): ip for ip in ips
                    if ipaddress.ip_address(ip).version == version}
        if not prefixes:
            continue
        ip_cmd = ["ip"] if version == 4 else ["ip", "-6"]
        try:
            existing = subprocess.run(ip_cmd + ["route", "show", "proto", "233"],
                                      capture_output=True, text=True, check=True, timeout=2)
            for line in existing.stdout.splitlines():
                cols = line.split()
                if not cols:
                    continue
                prefix = str(ipaddress.ip_network(cols[0]))
                if prefix in prefixes and "congctl lock brutal" in line:
                    confirmed.add(prefixes[prefix])
            missing = {prefix: ip for prefix, ip in prefixes.items() if ip not in confirmed}
            if not missing:
                continue
            default = subprocess.run(ip_cmd + ["route", "show", "default"],
                                     capture_output=True, text=True, check=True, timeout=2).stdout.splitlines()
            cols = default[0].split()
            dev = cols[cols.index("dev") + 1]
            via = cols[cols.index("via") + 1] if "via" in cols else None
            for prefix, ip in missing.items():
                hop = ["via", via] if via else []
                result = subprocess.run(ip_cmd + ["route", "replace", prefix] + hop +
                                        ["dev", dev, "congctl", "lock", "brutal", "proto", "233"],
                                        capture_output=True, timeout=2)
                if result.returncode == 0:
                    confirmed.add(ip)
        except (OSError, subprocess.SubprocessError, ValueError, IndexError):
            continue
    return confirmed


def loop():
    while True:
        try:
            apply()
        except Exception:
            pass
        time.sleep(3)


class H(http.server.BaseHTTPRequestHandler):
    timeout = 30  # idle socket, not total time to deliver a slow download

    def log_message(self, *a):
        pass
    def do_GET(self):
        u = urllib.parse.urlparse(self.path)
        q = urllib.parse.parse_qs(u.query)
        if u.path in ("/rate", "/gain"):
            rate_arg = q.get("mbps", [None])[0] if u.path == "/rate" else None
            gain_arg = q.get("gain" if u.path == "/rate" else "g", [None])[0]
            with lock:
                try:
                    rate = max(1, min(10000, int(rate_arg))) if rate_arg is not None else None
                    gain = max(5, min(80, int(gain_arg))) if gain_arg is not None else None
                except ValueError:
                    self.reply("invalid rate or gain\n", 400)
                    return
                if rate is not None:
                    write_setting(RATE_FILE, rate)
                if gain is not None:
                    write_setting(GAIN_FILE, gain)
                if rate is not None or gain is not None:
                    got, npeers, detail = apply()
                else:
                    ips = peers()
                    got, npeers, detail = len(ips & applied), len(ips), ""
                body = "rate=%d\ngain=%d\napplied=%d\npeers=%d\n" % (read_rate(), read_gain(), got, npeers)
                if detail:
                    body += "detail=%s\n" % detail
            self.reply(body, 200 if got else 503)
        elif u.path == "/bulk":
            try:
                n = max(1, min(64 << 20, int(q.get("bytes", ["2000000"])[0])))
            except ValueError:
                n = 2000000
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("Content-Length", str(n))
            self.end_headers()
            block = memoryview(BLOCK)
            while n:
                chunk = block[:n]
                self.wfile.write(chunk)
                n -= len(chunk)
        elif u.path == "/reachable":
            # This request arrived through an authenticated tunnel. It proves
            # transport delivery, independently of the optional kernel module.
            self.reply("rate=%d\napplied=0\npeers=0\nreachable=1\n" % read_rate())
        elif u.path == "/tuning":
            try:
                result = subprocess.run(["python3", "/usr/local/lib/mole-network-state.py"], capture_output=True, text=True, timeout=12)
                if result.returncode == 0:
                    self.reply(result.stdout)
                else:
                    self.reply('{"status":"unobserved"}', 503)
            except (OSError, subprocess.TimeoutExpired):
                self.reply('{"status":"unobserved"}', 503)
        elif u.path == "/health":
            ok, detail = module_ok()
            ips = peers()
            rules = ""
            try:
                rules = subprocess.run(["brutalctl", "list"], capture_output=True, text=True, check=True, timeout=2).stdout
            except (OSError, subprocess.SubprocessError):
                detail = detail or "brutalctl list unavailable"
            with lock:
                body = "rate=%d\napplied=%d\npeers=%d\n" % (read_rate(), len(ips & applied), len(ips))
            if detail:
                body += "detail=%s\n" % detail
            self.reply(body + rules, 200 if ok else 503)
        else:
            self.send_error(404)
    def reply(self, body, status=200):
        b = body.encode()
        self.send_response(status)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

class Server(http.server.ThreadingHTTPServer):
    # One gain sweep can open eight connections in a single burst, alongside
    # latency probes and control requests. TCPServer defaults to only five.
    request_queue_size = 32

if __name__ == "__main__":
    threading.Thread(target=loop, daemon=True).start()
    Server((LISTEN, PORT), H).serve_forever()

#!/usr/bin/env python3
"""Opt-in matched upload experiment; never installs or changes a tunnel."""
import argparse
import hashlib
import http.server
import json
import os
import pathlib
import signal
import subprocess
import tempfile
import time
import urllib.parse

MAX_BYTES = 16 << 20


class Receiver(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        try:
            size = int(self.headers.get('Content-Length', '0'))
        except ValueError:
            size = 0
        if (self.path != '/upload' or self.headers.get('X-Mole-Session') != self.server.session
                or self.headers.get('Transfer-Encoding') or not 0 < size <= MAX_BYTES):
            self.send_error(400)
            return
        digest = hashlib.sha256()
        left = size
        try:
            while left:
                chunk = self.rfile.read(min(64 << 10, left))
                if not chunk:
                    return
                digest.update(chunk)
                left -= len(chunk)
            body = json.dumps({'bytes': size, 'sha256': digest.hexdigest(),
                               'session': self.server.session}).encode()
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except OSError:
            return

    def setup(self):
        self.request.settimeout(10)
        super().setup()


def serve(port, seconds, session):
    # No public listener or persistent service. SIGALRM is a hard lifetime
    # bound even if a peer dribbles bytes to keep its socket timeout alive.
    with http.server.HTTPServer(('127.0.0.1', port), Receiver) as server:
        server.session = session
        server.timeout = 1
        signal.alarm(seconds)
        try:
            deadline = time.monotonic() + seconds
            while time.monotonic() < deadline:
                server.handle_request()
        finally:
            signal.alarm(0)


def parse_case(value):
    name, sep, url = value.partition('=')
    u = urllib.parse.urlsplit(url)
    if (not sep or not name or u.scheme != 'http' or not u.hostname or
            u.username or u.password or u.path != '/upload' or u.query or u.fragment):
        raise argparse.ArgumentTypeError('case must be LABEL=http://HOST:PORT/upload')
    return name, url


def sample(url, payload, digest, session, timeout, receipt):
    # curl's total time excludes process startup and report parsing; --max-time
    # bounds the full exchange, not just each socket read. No env proxy or
    # redirect can silently move a sample onto another route.
    result = subprocess.run(['curl', '--disable', '--silent', '--show-error',
        '--noproxy', '*', '--globoff', '--proto', '=http', '--max-time', str(timeout),
        '--max-filesize', '4096',
        '--header', 'X-Mole-Session: ' + session, '--header', 'Expect:',
        '--data-binary', '@' + str(payload), '--output', str(receipt),
        '--write-out', '%{http_code} %{size_upload} %{time_total}', '--url', url],
        capture_output=True, text=True, timeout=timeout + 2)
    if result.returncode:
        raise ValueError(f'curl exit {result.returncode}')
    status, sent, elapsed = result.stdout.split()
    size = payload.stat().st_size
    elapsed = float(elapsed)
    data = json.loads(receipt.read_text())
    if (status != '200' or int(sent) != size or not 0 < elapsed <= timeout or
            data != {'bytes': size, 'sha256': digest, 'session': session}):
        raise ValueError('upload receipt or timing invalid')
    return {'bytes': size, 'seconds': elapsed, 'mbps': size * 8 / elapsed / 1e6}


def run(cases, rounds, size, timeout, session):
    report = {'payload_bytes': size, 'rounds': rounds, 'samples': [], 'complete': False,
              'note': 'Explicitly routed paths; route identity must be verified independently.'}
    with tempfile.TemporaryDirectory() as directory:
        payload = pathlib.Path(directory) / 'payload'
        receipt = pathlib.Path(directory) / 'receipt'
        data = os.urandom(size)
        payload.write_bytes(data)
        digest = hashlib.sha256(data).hexdigest()
        for index in range(rounds):
            for name, url in (cases if index % 2 == 0 else reversed(cases)):
                row = {'round': index + 1, 'case': name}
                try:
                    receipt.unlink(missing_ok=True)
                    row.update(sample(url, payload, digest, session, timeout, receipt))
                except (OSError, ValueError, subprocess.TimeoutExpired) as error:
                    row['error'] = type(error).__name__
                    report['samples'].append(row)
                    return report
                report['samples'].append(row)
    report['complete'] = True
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='mode', required=True)
    receiver = sub.add_parser('serve')
    receiver.add_argument('--port', type=int, required=True, choices=range(1024, 65536), metavar='1024..65535')
    receiver.add_argument('--seconds', type=int, default=180, choices=range(1, 601), metavar='1..600')
    sender = sub.add_parser('run')
    sender.add_argument('--case', type=parse_case, action='append', required=True)
    sender.add_argument('--rounds', type=int, default=3, choices=range(1, 11))
    sender.add_argument('--mib', type=int, default=4, choices=range(1, 17))
    sender.add_argument('--timeout', type=int, default=20, choices=range(1, 61), metavar='1..60')
    sender.add_argument('--output', type=pathlib.Path, required=True)
    args = parser.parse_args()
    session = os.environ.get('MOLE_UPLOAD_SESSION', '')
    if not 16 <= len(session) <= 128 or not session.isascii() or not session.isalnum():
        parser.error('set MOLE_UPLOAD_SESSION to a random alphanumeric session ID')
    if args.mode == 'serve':
        serve(args.port, args.seconds, session)
        return 0
    if not 2 <= len(args.case) <= 4 or len({name for name, _ in args.case}) != len(args.case):
        parser.error('provide 2–4 uniquely labelled cases')
    report = run(args.case, args.rounds, args.mib << 20, args.timeout, session)
    args.output.write_text(json.dumps(report, indent=2) + '\n')
    return 0 if report['complete'] else 2


if __name__ == '__main__':
    raise SystemExit(main())

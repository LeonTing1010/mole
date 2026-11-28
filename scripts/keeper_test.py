"""Keeper acknowledgement contract with a simulated kernel."""
import io
import pathlib
import runpy
import threading
import unittest
from types import SimpleNamespace


class KeeperContract(unittest.TestCase):
    def setUp(self):
        path = pathlib.Path(__file__).resolve().parents[1] / 'deploy/brutal-keeper.py'
        module = runpy.run_path(str(path))
        self.ns = module['apply'].__globals__
        self.rate = 106
        self.last_rule = ''
        self.commands = []
        self.route_returncode = 0

        class Rule(io.StringIO):
            def close(inner):
                if not inner.closed:
                    self.last_rule = inner.getvalue()
                super().close()

        self.ns.update(open=lambda *args: Rule(), read_rate=lambda: self.rate,
                       read_gain=lambda: 20, write_rate=lambda rate: setattr(self, 'rate', rate),
                       peers=lambda: {'192.0.2.4'}, module_ok=lambda: (True, ''),
                       subprocess=SimpleNamespace(run=self.run_command))

    def run_command(self, args, **kwargs):
        self.commands.append(args)
        if args[:4] == ['ip', 'route', 'show', 'default']:
            return SimpleNamespace(stdout='default via 192.0.2.1 dev eth0', returncode=0)
        if args[:3] == ['ip', 'route', 'replace']:
            return SimpleNamespace(stdout='', returncode=self.route_returncode)
        return SimpleNamespace(stdout='', returncode=0)

    def request(self, path):
        h = object.__new__(self.ns['H'])
        h.path = path
        replies = []
        h.reply = lambda body, status: replies.append((status, body))
        h.do_GET()
        return replies[0]

    # A route failure leaves new production sockets without Brutal pacing.
    def test_route_must_be_configured_before_keeper_confirms(self):
        self.route_returncode = 2
        status, body = self.request('/rate?mbps=125')
        self.assertEqual(status, 503)
        self.assertIn('applied=0', body)

    # Reading status must never edit a live tuning run.
    def test_rate_query_does_not_apply_rules(self):
        self.request('/rate')
        self.assertEqual(self.last_rule, '')
        self.assertFalse(any(args[:3] == ['ip', 'route', 'replace'] for args in self.commands))

    # A background sweep must not overwrite a newly acknowledged setting.
    def test_sweep_cannot_apply_an_older_rate_after_write_confirmation(self):
        sampled_peers = threading.Event()
        allow_sweep = threading.Event()
        other_done = threading.Event()
        reply = []

        def peers():
            if threading.current_thread().name == 'sweep':
                sampled_peers.set()
                allow_sweep.wait(2)
            return {'192.0.2.4'}

        def update():
            reply.append(self.request('/rate?mbps=125'))
            other_done.set()

        self.ns['peers'] = peers
        sweep = threading.Thread(target=self.ns['apply'], name='sweep')
        sweep.start()
        try:
            self.assertTrue(sampled_peers.wait(2))
            writer = threading.Thread(target=update)
            writer.start()
            other_done.wait(0.2)
        finally:
            allow_sweep.set()
            sweep.join(2)
        writer.join(2)
        self.assertEqual(reply[0][0], 200)
        self.assertIn('rate=15625000', self.last_rule)

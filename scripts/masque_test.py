"""Local deployment contract for the optional, authenticated IP endpoint."""
import importlib.util
import json
import re
import subprocess
from pathlib import Path
import tempfile
import unittest

SOURCE = Path(__file__).resolve().parents[1] / "deploy" / "masque.py"
spec = importlib.util.spec_from_file_location("gateway", SOURCE)
gateway = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gateway)


class MasqueNode(unittest.TestCase):
    # Why: this service is on the existing node. It must not bind 443,
    # reuse existing secrets, expose an open proxy, or replace a prior install.
    def test_isolated_gateway(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "masque"
            gateway.prepare(target, "192.0.2.20", "2001:db8::20")
            files = {f.name: f.read_bytes() for f in target.iterdir()}
            with self.assertRaises(FileExistsError):
                gateway.prepare(target, "192.0.2.20", "2001:db8::20")
            self.assertEqual(files, {f.name: f.read_bytes() for f in target.iterdir()})
            for f in target.iterdir():
                self.assertEqual(f.stat().st_mode & 0o077, 0)
            server = json.loads(files["server.json"])
            client = json.loads(files["client.json"])
            ep, = server["endpoints"]
            self.assertEqual(ep["type"], "masque-server")
            self.assertEqual(ep["listen_port"], 8443)
            self.assertEqual(ep["version"], [3])
            self.assertFalse(ep.get("system"))
            self.assertTrue(ep["tls"]["enabled"])
            self.assertNotIn(b"PRIVATE KEY", files["client.json"])
            self.assertEqual(client["certificate"], ep["tls"]["certificate"])
            self.assertGreaterEqual(len(client["password"]), 32)
            self.assertEqual(ep["users"], [{"username": "mole", "password": client["password"]}])
            rules = server["route"]["rules"]
            self.assertEqual(rules[0]["network"], "udp")
            self.assertEqual(rules[0]["port"], [18443])
            self.assertEqual(rules[0]["override_address"], "127.0.0.1")
            self.assertEqual(rules[1]["action"], "reject")
            self.assertIn("127.0.0.0/8", rules[1]["ip_cidr"])
            self.assertIn("fc00::/7", rules[1]["ip_cidr"])
            self.assertIn("192.0.2.20/32", rules[1]["ip_cidr"])
            self.assertIn("2001:db8::20/128", rules[1]["ip_cidr"])

    # Why: the UDP check must not double as a general echo/amplification service.
    def test_probe_envelope(self):
        for n in (1232, 1252):
            self.assertTrue(gateway.probe(b"mole-ip-1"+bytes(n-9)))
            self.assertFalse(gateway.probe(bytes(n)))
        for n in (0, 20, 1229, 1251, 1253, 1500):
            self.assertFalse(gateway.probe(b"mole-ip-1"+bytes(n)))

    def test_invalid_identity_leaves_no_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            for v4, v6 in (("invalid", "::1"), ("192.0.2.2", "bad"), ("192.0.2.1", "192.0.2.2")):
                with self.assertRaises(ValueError):
                    gateway.prepare(Path(tmp)/"node", v4, v6)
                self.assertEqual([], list(Path(tmp).iterdir()))

    # Why: an interrupted setup must never disable a pre-existing daemon,
    # remove a shared firewall rule, or sweep an unrelated file.
    def test_installer_rollback(self):
        installer = SOURCE.with_name("install-masque.sh").read_text()
        rollback = re.search(r"^rollback\(\) \{.*?^\}", installer, re.S | re.M).group(0)
        for step in range(5):
            with self.subTest(step=step), tempfile.TemporaryDirectory() as root:
                folder = Path(root)
                for rel in ["bin/masque.py", "bin/sing-box", "conf/server.json", "test.service", "old.service"]:
                    file = folder / rel
                    file.parent.mkdir(exist_ok=True)
                    file.write_text("test")
                # Exercise the shipped EXIT handler, with host commands replaced
                # by builtins and only temporary filesystem paths in scope.
                setup = """
set -eu
bin=$PWD/bin conf=$PWD/conf unit=$PWD/test.service v4=192.0.2.40
made_bin=$1 made_conf=$2 made_unit=$3 added_rule=$4
systemctl() { echo "service $*"; }
ufw() { echo "firewall $*"; }
"""
                script = setup + rollback + "\ntrap rollback EXIT\nexit 77\n"
                result = subprocess.run(["bash", "-c", script, "test", *[str(int(step >= i)) for i in range(1, 5)]],
                                        cwd=root, text=True, capture_output=True, timeout=3)
                self.assertEqual(result.returncode, 77, result.stderr)
                self.assertEqual((folder / "bin").exists(), step < 1)
                self.assertEqual((folder / "conf").exists(), step < 2)
                self.assertEqual((folder / "test.service").exists(), step < 3)
                self.assertEqual((folder / "old.service").read_text(), "test")
                expected = []
                if step == 4:
                    expected.append("firewall --force delete allow proto udp from 0.0.0.0/0 to 192.0.2.40 port 8443")
                if step >= 3:
                    expected += ["service disable --now mole-masque.service", "service daemon-reload"]
                self.assertEqual(result.stdout.splitlines(), expected)

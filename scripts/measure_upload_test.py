import hashlib
import http.server
import importlib.util
import pathlib
import tempfile
import threading
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('measure_upload', pathlib.Path(__file__).with_name('measure-upload.py'))
measure = importlib.util.module_from_spec(spec)
spec.loader.exec_module(measure)


class UploadTests(unittest.TestCase):
    def setUp(self):
        self.server = http.server.HTTPServer(('127.0.0.1', 0), measure.Receiver)
        self.server.session = 'a' * 32
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.url = f'http://127.0.0.1:{self.server.server_port}/upload'
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.thread.join, 2)
        self.addCleanup(self.server.shutdown)

    def test_real_transfer_and_order(self):
        result = measure.run([('a', self.url), ('b', self.url)], 2, 65536, 5, self.server.session)
        self.assertTrue(result['complete'], result)
        self.assertEqual([r['case'] for r in result['samples']], ['a', 'b', 'b', 'a'])
        self.assertTrue(all(r['bytes'] == 65536 and r['mbps'] > 0 for r in result['samples']))

    def test_wrong_session_stops_experiment(self):
        result = measure.run([('a', self.url), ('b', self.url)], 2, 1024, 5, 'b' * 32)
        self.assertFalse(result['complete'])
        self.assertEqual(len(result['samples']), 1)
        self.assertIn('error', result['samples'][0])
        self.assertNotIn('mbps', result['samples'][0])

    def test_receipt_digest_is_required(self):
        with tempfile.TemporaryDirectory() as directory:
            p = pathlib.Path(directory) / 'payload'
            p.write_bytes(b'x')
            with self.assertRaises(ValueError):
                measure.sample(self.url, p, hashlib.sha256(b'y').hexdigest(), self.server.session, 5, p.with_name('receipt'))

    def test_failed_sample_does_not_schedule_other_paths(self):
        with mock.patch.object(measure, 'sample', side_effect=ValueError('failed')) as sample:
            result = measure.run([('a', self.url), ('b', self.url)], 3, 1024, 5, self.server.session)
        self.assertFalse(result['complete'])
        self.assertEqual(sample.call_count, 1)


if __name__ == '__main__':
    unittest.main()

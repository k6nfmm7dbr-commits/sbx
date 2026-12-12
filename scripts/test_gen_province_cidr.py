"""Offline, tiny-fixture tests; no network or checked-in 36 MB source required."""
import hashlib
import importlib.util
import ipaddress
import pathlib
import sys
import tempfile
import unittest
from unittest.mock import patch

SCRIPT = pathlib.Path(__file__).with_name("gen-province-cidr.py")
spec = importlib.util.spec_from_file_location("province_generator", SCRIPT)
gen = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gen)


class GeneratorTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.source = pathlib.Path(self.temp.name) / "source.txt"
        fields = {short: full for full, short in gen.SHORT.items()}
        self.lines = [f"{ipaddress.IPv4Address(i)}|{ipaddress.IPv4Address(i)}|中国|{fields[p]}|0|0|CN\n"
                      for i, p in enumerate(gen.ORDER)]
        self.lines += [f"0.0.0.34|255.255.255.255|Reserved|Reserved|Reserved|0|0\n"]

    def parse(self, lines=None):
        data = "".join(self.lines if lines is None else lines).encode()
        self.source.write_bytes(data)
        return gen.parse_source(self.source, hashlib.sha256(data).hexdigest(), len(data), len(self.lines))

    def test_complete_fixture_and_deterministic_metadata(self):
        ranges, china, unknown = self.parse()
        rendered = gen.render(ranges, gen.SOURCE_COMMIT, gen.SOURCE_SHA256, 1, 35, china, unknown)
        self.assertEqual(china, 34)
        self.assertEqual(unknown, 0)
        self.assertIn("DataSHA256", rendered)
        self.assertEqual(rendered, gen.render(ranges, gen.SOURCE_COMMIT, gen.SOURCE_SHA256, 1, 35, china, unknown))

    def test_truncation_gap_overlap_badline_unknown_rejected(self):
        variants = [self.lines[:-1], self.lines[1:], self.lines[:1] + self.lines,
                    [self.lines[0].replace("|0|0|CN", "|0|CN")] + self.lines[1:],
                    [self.lines[0].replace("北京市", "未知省")] + self.lines[1:],
                    [self.lines[0].replace("0.0.0.0", "bad")] + self.lines[1:]]
        for lines in variants:
            with self.subTest(lines=lines[:1]):
                with self.assertRaises((ValueError, OSError)):
                    self.parse(lines)

    def test_hash_mismatch_and_atomic_output(self):
        self.parse()
        with self.assertRaises(ValueError):
            gen.parse_source(self.source, "0" * 64, self.source.stat().st_size, 35)
        dest = pathlib.Path(self.temp.name) / "output.go"
        dest.write_text("last-good")
        # Default pin must reject this complete but unverified fixture without
        # touching an existing output (even when all 34 provinces are present).
        with patch.object(sys, "argv", [str(SCRIPT), str(self.source), "--output", str(dest)]):
            self.assertEqual(gen.main(), 1)
        self.assertEqual(dest.read_text(), "last-good")


if __name__ == "__main__":
    unittest.main()

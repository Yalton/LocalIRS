import re
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
MODEL = ROOT / "architecture" / "localirs.c4"


class ArchitectureMapTest(unittest.TestCase):
    def test_source_references_exist(self):
        text = MODEL.read_text()
        references = re.findall(r"source '([^']+):(\d+)-(\d+)'", text)
        self.assertGreaterEqual(len(references), 14)
        for filename, start, end in references:
            with self.subTest(filename=filename):
                lines = (ROOT / filename).read_text().splitlines()
                self.assertTrue(1 <= int(start) <= int(end) <= len(lines))

    def test_compose_deployment_does_not_claim_service(self):
        text = MODEL.read_text()
        deployment = text.split("deployment {", 1)[1].split("\nviews {", 1)[0]
        self.assertEqual(re.findall(r"instanceOf\s+([\w.]+)", deployment),
                         ["ansiblebox.localirs.db"])
        self.assertNotIn("specification {", text)


if __name__ == "__main__":
    unittest.main()

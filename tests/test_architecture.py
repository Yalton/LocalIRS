import re
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
MODEL = ROOT / "architecture" / "localirs.c4"


class ArchitectureMapTest(unittest.TestCase):
    def test_source_references_exist(self):
        text = MODEL.read_text()
        references = re.findall(r"source '([^']+):(\d+)-(\d+)'", text)
        self.assertGreaterEqual(len(references), 5)
        for filename, start, end in references:
            with self.subTest(filename=filename):
                lines = (ROOT / filename).read_text().splitlines()
                self.assertTrue(1 <= int(start) <= int(end) <= len(lines))

    def test_compose_deployment_does_not_claim_service(self):
        text = MODEL.read_text()
        deployment = text.split("deployment {", 1)[1].split("\nviews {", 1)[0]
        self.assertEqual(re.findall(r"instanceOf\s+([\w.]+)", deployment),
                         ["postgres"])
        self.assertNotIn("specification {", text)


    def test_components_and_relations_match_the_code(self):
        text = MODEL.read_text()
        names = {"httpapi": "http"}
        packages = {path.name for path in (ROOT / "internal").iterdir() if path.is_dir()}
        for package in packages:
            with self.subTest(package=package):
                self.assertIn(f"source 'internal/{package}'", text)
        imports = set()
        for path in [*ROOT.glob("internal/**/*.go"), *ROOT.glob("cmd/**/*.go")]:
            if path.name.endswith("_test.go"):
                continue
            parts = path.relative_to(ROOT).parts
            user = "entrypoint" if parts[0] == "cmd" else parts[1]
            for used in re.findall(r'"localirs/internal/(\w+)"', path.read_text()):
                if used != user:
                    imports.add((names.get(user, user), names.get(used, used)))
        drawn = text.split("// Cross-component import relations", 1)[1].split("// Runtime-only", 1)[0]
        self.assertEqual(set(re.findall(r"api\.(\w+) -> api\.(\w+) ", drawn)), imports)


if __name__ == "__main__":
    unittest.main()

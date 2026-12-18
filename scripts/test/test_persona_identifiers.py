"""Check the canonical Go command and module identities."""
import os
import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]


class PersonaIdentifiersTest(unittest.TestCase):
    def test_go_commands_have_only_canonical_source_directories(self):
        former = 'jar' + 'vis'
        for command, retired in (('personad', former + 'd'), ('persona-link', former + '-link')):
            target = ROOT / 'server/cmd' / command
            self.assertTrue(target.is_dir())
            self.assertFalse(target.is_symlink())
            self.assertFalse(os.path.lexists(target.parent / retired))
        self.assertTrue((ROOT / 'server/go.mod').read_text().startswith('module github.com/nwverse/persona/server\n'))
        for path in (ROOT / 'server').rglob('*.go'):
            for module in re.findall(r'"(github\.com/[^/]+/[^/]+/server)/internal/', path.read_text()):
                self.assertEqual('github.com/nwverse/persona/server', module)


if __name__ == '__main__':
    unittest.main()

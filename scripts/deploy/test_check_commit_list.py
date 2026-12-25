"""check_commit_list.sh: a release or deploy stops before it builds programs that carry a short list of commits."""
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CHECK = "scripts/deploy/check_commit_list.sh"


class CheckCommitListTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.base = Path(temporary.name)
        self.env = dict(os.environ, GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_NOSYSTEM="1",
                        GIT_CEILING_DIRECTORIES=str(self.base),
                        GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.com",
                        GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.com")
        self.source = self.base / "source"
        self.source.mkdir()
        self.git(self.source, "init", "-q", "-b", "main")
        self.git(self.source, "commit", "-q", "--allow-empty", "-m", "one")
        self.git(self.source, "tag", "v0.1.0")
        self.git(self.source, "commit", "-q", "--allow-empty", "-m", "two")

    def git(self, cwd, *args):
        subprocess.run(["git", *args], cwd=cwd, env=self.env, check=True, capture_output=True, timeout=30)

    def check(self, repo):
        script = repo / CHECK
        script.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(ROOT / CHECK, script)
        return subprocess.run([str(script)], cwd=self.base, env=self.env, capture_output=True, text=True, timeout=30)

    def clone(self, name, *options):
        self.git(self.base, "clone", "-q", *options, "file://" + str(self.source), name)
        return self.base / name

    def test_whole_history_with_its_tags_goes_on(self):
        result = self.check(self.clone("whole"))
        self.assertEqual((result.returncode, result.stderr), (0, ""))

    def test_a_shallow_clone_stops_until_its_history_is_fetched(self):
        repo = self.clone("shallow", "--depth", "1")
        result = self.check(repo)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("shallow clone", result.stderr)
        command = "git fetch --unshallow --tags origin"
        self.assertIn(command, result.stderr)
        self.git(repo, *command.split()[1:])
        self.assertEqual(self.check(repo).returncode, 0)

    def test_a_clone_without_release_tags_stops_until_they_are_fetched(self):
        repo = self.clone("untagged", "--no-tags")
        result = self.check(repo)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("no release tag", result.stderr)
        command = "git fetch --tags origin"
        self.assertIn(command, result.stderr)
        self.git(repo, *command.split()[1:])
        self.assertEqual(self.check(repo).returncode, 0)

    def test_source_without_a_repository_goes_on(self):
        exported = self.base / "exported"
        exported.mkdir()
        self.assertEqual(self.check(exported).returncode, 0)

    def test_every_release_and_deploy_checks_before_it_writes_the_list(self):
        for script in ("scripts/deploy/deploy.sh", "scripts/release/publish.sh"):
            text = (ROOT / script).read_text(encoding="utf-8")
            self.assertLess(text.index("scripts/deploy/check_commit_list.sh"), text.index("go generate ./internal/runtimepkg"), script)
        # The tag release builds with publish.sh from its own checkout, which actions/checkout makes shallow by default.
        workflow = (ROOT / ".github/workflows/release.yml").read_text(encoding="utf-8")
        checkout = workflow[:workflow.index("run: scripts/release/publish.sh")].rsplit("actions/checkout@", 1)[1]
        self.assertIn("fetch-depth: 0", checkout.split("- name:", 1)[0])


if __name__ == "__main__":
    unittest.main()

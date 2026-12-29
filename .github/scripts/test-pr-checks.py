"""Small regression cases for path-specific PR gates."""
from pathlib import Path
import runpy
import unittest
from unittest.mock import patch


checks = runpy.run_path(str(Path(__file__).with_name("pr-checks.py")))


class PRChecks(unittest.TestCase):
    def test_selected_jobs(self):
        for path, expected in (
            ("docs/architecture.md", set()),
            ("README.md", {"build"}),
            ("internal/proxy/proxy.go", {"build"}),
            ("coordinator/worker.mjs", {"coordinator"}),
            ("internal/provider/zai/zcode/verify.go", {"build", "browser"}),
            ("packaging/new\ncoordinator/test", {"build", "release"}),
            ("go.mod", {"build", "release", "browser"}),
        ):
            with self.subTest(path=path):
                scope = checks["scope"]({path})
                self.assertEqual({name for name, enabled in scope.items() if enabled}, expected)

    @patch("subprocess.check_output", return_value=str(Path("internal/codexdesktop").absolute()))
    def test_desktop_scripts_select_native_fixture(self, _):
        for path in ("desktop_submission.js", "desktop_submission_test.js"):
            args = checks["focused_tests"]({"internal/codexdesktop/" + path})
            self.assertRegex("TestRemoteSubmissionRecovery", args[args.index("-run") + 1])
            self.assertIn("./internal/codexdesktop", args)

    @patch("subprocess.check_output", return_value=str(Path("cmd/cq").absolute()))
    def test_selected_tests(self, _):
        args = checks["focused_tests"]({"cmd/cq/readme_test.go", "internal/removed/file_test.go",
                                         ".github/workflows/release.yml"})
        pattern = args[args.index("-run") + 1]
        self.assertRegex("TestReleaseEmbedsCodexStage11Provenance", pattern)
        self.assertRegex("TestREADMEListsEveryPublicCommandPath", pattern)
        self.assertNotRegex("TestReleaseEmbedsCodexStage11ProvenanceSuffix", pattern)
        self.assertNotIn("./internal/removed", args)


if __name__ == "__main__":
    unittest.main()

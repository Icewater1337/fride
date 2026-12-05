import os
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(__file__))
import slop_gate as g  # noqa: E402

CFG = dict(g.DEFAULTS)


def diff(path, added=(), removed=(), new=False):
    """A unified diff of one file, as git diff -U0 writes it."""
    head = "diff --git a/%s b/%s\n%s--- %s\n+++ b/%s\n" % (
        path, path, "new file mode 100644\n" if new else "", "/dev/null" if new else "a/" + path, path)
    body = "@@ -%s +%s @@\n" % ("0,0" if new else "1,%d" % len(removed), "1,%d" % len(added))
    return head + body + "".join("-%s\n" % r for r in removed) + "".join("+%s\n" % a for a in added)


def rules(d, ns="", **cfg):
    found, _ = g.scan(d, ns, dict(CFG, **cfg))
    return sorted((f["severity"], f["rule"]) for f in found)


class Blocks(unittest.TestCase):
    def test_skips_and_focus(self):
        for line in ["it.skip('x', f)", "xit('x')", "@pytest.mark.skip", "\tt.Skip(\"no\")", "t.Skipf(\"no\")",
                     "self.skipTest('x')", "test.only('x')"]:
            self.assertEqual(len(rules(diff("a_test.go", [line]))), 1, line)

    def test_suppressions(self):
        for line in ["// eslint-disable-next-line", "x() //nolint:errcheck", "import x  # noqa: F401"]:
            self.assertEqual(rules(diff("a.go", [line])), [("block", "lint-suppression")], line)
        for line in ["// @ts-ignore", "// @ts-expect-error", "y = 1  # type: ignore"]:
            self.assertEqual(rules(diff("a.go", [line])), [("block", "type-suppression")], line)

    def test_guarded_go_skip_is_allowed(self):
        guarded = diff("a_test.go", ["\tif os.Getuid() == 0 {", "\t\tt.Skip(\"root\")", "\t}"])
        self.assertEqual(rules(guarded), [])
        self.assertEqual(rules(diff("a_test.go", ["\tt.Skip(\"later\")"])), [("block", "skipped-test")])
        self.assertEqual(rules(diff("a.test.js", ["if (x) {", "it.skip('a')", "}"])), [("block", "skipped-test")])

    def test_prose_is_exempt_but_secrets_are_not(self):
        self.assertEqual(rules(diff("docs/a.md", ["use // nolint and eslint-disable"])), [])
        key = "AKIA" + "ABCDEFGHIJKLMNOP"
        self.assertEqual(rules(diff("docs/a.md", [key])), [("block", "secret:aws-access-key")])

    def test_ignored_and_generated_paths(self):
        self.assertEqual(rules(diff("x/gate.py", ["# noqa"]), ignorePaths=["x/**"]), [])
        key = "ghp_" + "a" * 36
        self.assertEqual(rules(diff("vendor/a.go", [key])), [("block", "secret:github-token")])
        self.assertEqual(rules(diff("vendor/a.go", ["// nolint"])), [])

    def test_placeholder_credential_passes(self):
        self.assertEqual(rules(diff("a.py", ['password = "changeme-changeme"'])), [])
        self.assertEqual(rules(diff("a.py", ['password = "hunter2hunter2xx"'])), [("block", "secret:generic-credential")])

    def test_test_fixture_credentials(self):
        line = 'password = "hunter2hunter2xx"'
        self.assertEqual(rules(diff("a_test.go", [line])), [])
        self.assertEqual(rules(diff("a_test.go", ["sk-ant-" + "a" * 30])), [("block", "secret:anthropic-key")])

    def test_deleted_test_file(self):
        self.assertEqual(rules("", "D\tinternal/a_test.go\nD\tinternal/a.go\nR100\told_test.go\tnew_test.go"),
                         [("block", "deleted-test-file")])

    def test_size_limits(self):
        self.assertEqual(rules(diff("a.go", ["x"] * 6, new=True), maxNewFileLines=5), [("block", "oversized-new-file")])
        self.assertEqual(rules(diff("a.go", ["x"] * 5, new=True), maxNewFileLines=5), [])
        self.assertEqual(rules(diff("a.go", ["x"] * 3, ["y"] * 3), maxDiffLines=5), [("block", "diff-too-large")])
        self.assertEqual(rules(diff("go.sum", ["x"] * 99), maxDiffLines=5), [])  # generated: not counted


def kinds(text, **cfg):
    return g.personal(text, dict(CFG, **cfg))


class Personal(unittest.TestCase):
    """Every value is built in code, so this file holds no real-looking personal data."""

    def test_each_pattern(self):
        at = "@"
        cases = {
            "email": ["mail " + "jo.smith" + at + "corp" + ".com", "a+b" + at + "mail.ch"],
            "whatsapp-jid": ["49" + "1" * 9 + at + "s.whatsapp" + ".net", "4" * 10 + ":12" + at + "s.whatsapp.net"],
            "phone": ["call +" + "49 151 2345 6789", "call +" + "41 79 123 45 67", "tel 0" + "79 123 45 67", "tel (" + "555) 123-" + "4567",
                      "tel " + "555-123" + "-4567"],
            "home-path": ["/" + "Users/" + "jane/src", "cd /" + "home/" + "jane", "C:" + "\\\\Users\\jane\\x".replace("\\\\", "\\")],
            "private-ip": ["10." + "1.2.3", "172." + "16.0.9", "172." + "31.255.1", "192." + "168.1.20", "100." + "64.1.1",
                           "100." + "127.9.9"],
            "hostname": ["ssh mac" + "-mini", "host box" + ".local", "host x" + ".tail1234.ts" + ".net"],
        }
        for kind, texts in cases.items():
            for t in texts:
                self.assertEqual(kinds(t), [kind], t)

    def test_not_personal(self):
        for t in ["go install x" + "@v1.2.3", "git" + "@github.com:o/r.git", "1.2.3.4", "172." + "32.0.1", "100." + "63.0.1",
                  "100." + "128.0.1", "10." + "1.2.3.4", "version 1.22.3", "2026-12-05 12:30:00", "/home/user/x",
                  "/home/" + "$USER/x", "/Users/<name>/x", "noreply" + "@anthropic.com", "a" + "@example.com",
                  "7" + "@users.noreply.github.com", "x" + "@mail.example.org"]:
            self.assertEqual(kinds(t), [], t)

    def test_allowlist(self):
        self.assertEqual(kinds("jo" + "@corp.com", allowEmails=["*@corp.com"]), [])
        self.assertEqual(kinds("/home/" + "jane/x", allowPaths=["/home/" + "jane/*"]), [])
        self.assertEqual(kinds("box" + ".local", allowHosts=["box" + ".local"]), [])
        self.assertEqual(kinds("10." + "1.2.3 mac" + "-mini", allowRegexes=["mac" + "-mini"]), [])
        self.assertEqual(kinds("10." + "1.2.3", allowRegexes=["mac" + "-mini"]), ["private-ip"])

    def test_scan_blocks_added_lines_and_messages(self):
        d = diff("docs/a.md", ["mail " + "jo@corp" + ".com"], ["old " + "jo@corp" + ".com"])
        self.assertEqual(rules(d), [("block", "personal-info:email")])
        self.assertEqual(rules(d, ignorePaths=["docs/**"]), [])
        self.assertEqual(rules(d, personalMode="warn"), [("flag", "personal-info:email")])
        found, _ = g.scan("", "", CFG, [("commit messages", "ring 0" + "79 123 45 67"), ("PR body", "fine")])
        self.assertEqual([(f["file"], f["rule"]) for f in found], [("commit messages", "personal-info:phone")])

    def test_the_gates_own_files_are_clean(self):
        here = os.path.dirname(__file__)
        for name in os.listdir(here):
            if name.endswith(".py"):
                with open(os.path.join(here, name), encoding="utf-8") as fh:
                    self.assertEqual(kinds(fh.read()), [], name)


class Flags(unittest.TestCase):
    def test_test_cases_and_assertions_removed(self):
        self.assertEqual(rules(diff("a_test.go", ["x"], ["func TestA(t *testing.T) {"])), [("flag", "test-cases-removed")])
        self.assertEqual(rules(diff("a_test.go", ["x"], ["\tt.Errorf(\"no\")"])), [("flag", "assertions-removed")])
        self.assertEqual(rules(diff("a_test.go", ["func TestA(t *testing.T) {"], ["func TestB(t *testing.T) {"])), [])
        self.assertEqual(rules(diff("a.go", ["x"], ["func TestA(t *testing.T) {"])), [])  # not a test file

    def test_swallowed_errors(self):
        self.assertEqual(rules(diff("a.js", ["try { f() } catch (e) {}"])), [("flag", "swallowed-error")])
        self.assertEqual(rules(diff("a.go", ["if err != nil {", "}"])), [("flag", "swallowed-error")])
        self.assertEqual(rules(diff("a.py", ["except Exception:", "    pass"])), [("flag", "swallowed-error")])
        self.assertEqual(rules(diff("a.js", ["p.catch(() => {})", "catch (e) {", "  log(e)", "}"])), [])

    def test_snapshot_without_test(self):
        self.assertEqual(rules(diff("web/a.snap", ["x"])), [("flag", "snapshot-without-test")])
        self.assertEqual(rules(diff("web/a.snap", ["x"]) + diff("web/a.test.js", ["x"])), [])


class Parsing(unittest.TestCase):
    def test_line_numbers_and_content_that_looks_like_a_header(self):
        d = diff("a.go", ["x"]).replace("+x\n", "+++ // nolint\n")
        found, _ = g.scan(d, "", CFG)
        self.assertEqual([(f["rule"], f["line"]) for f in found], [("lint-suppression", 1)])

    def test_deleted_file_is_not_scanned(self):
        d = "diff --git a/a.go b/a.go\ndeleted file mode 100644\n--- a/a.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-// nolint\n"
        self.assertEqual(g.scan(d, "", CFG)[0], [])


class Config(unittest.TestCase):
    def test_load(self):
        self.assertEqual(g.load_config("")["mode"], "fail")
        self.assertEqual(g.load_config('{"mode": "warn", "maxDiffLines": 3}')["maxDiffLines"], 3)
        for bad in ['{"personalMode": "off"}', "[]", '{"mod": "warn"}', '{"mode": "off"}', '{"enabled": "no"}', '{"maxDiffLines": 0}',
                    '{"ignorePaths": [1]}', "{"]:
            with self.assertRaises(ValueError, msg=bad):
                g.load_config(bad)

    def test_glob(self):
        self.assertTrue(g.matches("a_test.go", ["**/*_test.go"]))
        self.assertTrue(g.matches("a/b/c_test.go", ["**/*_test.go"]))
        self.assertFalse(g.matches("a/b/c.go", ["**/*_test.go"]))
        self.assertFalse(g.matches("a/b.go", ["*.go"]))

    def test_report_modes(self):
        found, stats = g.scan(diff("a.go", ["// nolint"]), "", CFG)
        self.assertTrue(g.report(found, stats, CFG)[1])
        self.assertFalse(g.report(found, stats, dict(CFG, mode="warn"))[1])
        self.assertFalse(g.report([g.finding("flag", "swallowed-error")], stats, CFG)[1])


class EndToEnd(unittest.TestCase):
    def test_main_against_a_real_repo(self):
        with tempfile.TemporaryDirectory() as d:
            run = lambda *a: subprocess.run(("git", "-C", d, "-c", "user.name=t", "-c", "user.email=t@t") + a,
                                            check=True, capture_output=True)
            run("init", "-q")
            with open(os.path.join(d, "a_test.go"), "w") as fh:
                fh.write("package a\n")
            run("add", "."), run("commit", "-qm", "base")
            run("tag", "base")
            run("rm", "-q", "a_test.go"), run("commit", "-qm", "drop test")
            here = os.getcwd()
            os.chdir(d)
            try:
                self.assertEqual(g.main(["--base", "base"]), 1)
                os.environ["SLOP_GATE_LABELS"] = '["slop-gate:skip"]'
                self.assertEqual(g.main(["--base", "base"]), 0)
            finally:
                os.environ.pop("SLOP_GATE_LABELS", None)
                os.chdir(here)


if __name__ == "__main__":
    unittest.main()

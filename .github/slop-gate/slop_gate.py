#!/usr/bin/env python3
"""Deterministic slop gate: scans a pull request's diff for ways of lowering the bar.

    slop_gate.py --base BASE_SHA [--head HEAD_SHA]

Settings come from .github/slop-gate.json (read from the base commit, so a pull request
cannot switch the gate off for itself; the working copy is used only when the base has none).
SLOP_GATE_LABELS (a JSON list of the PR's label names) lets the skip label bypass the gate.
PR_TITLE and PR_BODY are scanned for personal info, like the commit messages.
Standard library only; runs on Python 3.9+. See docs/SLOP-GATE.md.
"""
import argparse
import fnmatch
import json
import os
import re
import subprocess
import sys

CONFIG_PATH = ".github/slop-gate.json"
DEFAULTS = {
    "enabled": True,
    "mode": "fail",  # fail: a block fails the check; warn: blocks are reported, never fail
    "personalMode": "fail",  # the personal-info rule on its own: warn reports it without failing
    "skipLabel": "slop-gate:skip",
    "maxDiffLines": 800,
    "maxNewFileLines": 500,
    "ignorePaths": [],  # skip the suppression, skip and size-of-file rules (secrets are always checked)
    "generated": ["**/*.lock", "**/go.sum", "**/package-lock.json", "**/vendor/**", "**/node_modules/**",
                  "**/dist/**", "**/*.min.*", "**/*.snap"],  # not counted at all, except for secrets
    # Known-safe values for the personal-info rule: fnmatch globs on the matched value, case-insensitive.
    "allowEmails": ["noreply@*", "*@example.*", "*@*.example.*", "*@users.noreply.github.com", "git@*"],
    "allowPaths": ["/home/user/*", "/home/runner/*", "/home/you/*", "/home/username/*", "/home/name/*",  # personal-data:ignore
                   "/users/user/*", "/users/you/*", "/users/username/*", "/users/name/*", "/users/runner/*"],  # personal-data:ignore
    "allowHosts": ["example.ts.net", "*.example.ts.net", "example.local", "*.example.local"],
    "allowRegexes": [],  # a line (or commit message line) matching one of these is not scanned for personal info
    "testPaths": ["**/*_test.go", "**/test_*.py", "**/*.test.*", "**/*.spec.*", "**/test/**", "**/tests/**",
                  "**/__tests__/**", "**/test-*.sh"],
}
PROSE = re.compile(r"\.(?:md|markdown|rst|adoc)$", re.I)
# A Go skip inside `if ... {` or a case is a guard on the environment (no sh, root, Windows), not a lowered bar.
GUARD = re.compile(r"^\s*(?:if\b.*\{|\} else\b.*\{|case\b.*:|default:)\s*$")
GO_SKIP = re.compile(r"\b[tb]\.Skip(?:Now|f)?\(")
# Personal-info rule: [kind, pattern]. The value is never printed (the log is public).
PERSONAL = [(k, re.compile(p, re.I)) for k, p in [
    ("whatsapp-jid", r"\b\d{8,}(?::\d+)?@(?:s\.whatsapp\.net|g\.us|lid)\b"),
    ("email", r"(?<![\w.+-])[\w.+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}\b"),
    ("phone", r"(?<![\w.])\+\d{1,3}[ .-]?\(?\d{1,4}\)?(?:[ .-]?\d{2,4}){2,4}(?!\d)"
              r"|(?<![\w.:/+-])0\d{2,3}[ /.-]\d{3}[ .-]\d{2}[ .-]?\d{2}(?!\d)"
              r"|(?<![\w.+-])\(?\d{3}\)?[ .-]\d{3}[ .-]\d{4}(?![\d.-])"),
    ("home-path", r"(?<![\w.])(?:/(?:users|home)/|[a-z]:\\users\\)(?![<$%{*])[^/\\\s\"'`:;,)]+(?:[/\\]|\b)"),
    ("private-ip", r"(?<![\d.])(?:10\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])|192\.168|100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7]))"
                   r"\.\d{1,3}\.\d{1,3}(?![\d.]*\d)"),
    ("hostname", r"\bmac-?mini\b|\b[a-z0-9][\w-]*\.(?:ts\.net|local|lan)\b"),
]]
SNAPSHOT = ["**/*.snap", "**/__snapshots__/**"]

PLACEHOLDER = re.compile(r"example|changeme|change_me|placeholder|your[-_ ]?|xxxx|\*\*\*\*|<[^>]+>|\$\{|process\.env"
                         r"|os\.environ|dummy|redacted|fake|test[-_]?(key|secret|token|password)", re.I)
SECRETS = [
    ("aws-access-key", r"\bAKIA[0-9A-Z]{16}\b"),
    ("private-key", r"-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY"),
    ("github-token", r"\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36,}\b|\bgithub_pat_[A-Za-z0-9_]{40,}\b"),
    ("anthropic-key", r"\bsk-ant-[A-Za-z0-9_-]{20,}"),
    ("openai-key", r"\bsk-(?:proj-)?[A-Za-z0-9_-]{32,}"),
    ("slack-token", r"\bxox[baprs]-[A-Za-z0-9-]{10,}"),
    ("google-api-key", r"\bAIza[0-9A-Za-z_-]{35}\b"),
    ("stripe-live-key", r"\b[sr]k_live_[A-Za-z0-9]{16,}"),
    ("generic-credential", r"(?i)(?:password|passwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token)[\"']?"
                           r"\s*[:=]\s*[\"'][^\"'\s]{12,}[\"']"),
]
SECRETS = [(r, re.compile(p)) for r, p in SECRETS]

# Blocks on a code file's added line.
SUPPRESSIONS = [(r, re.compile(p)) for r, p in [
    ("lint-suppression", r"eslint-disable|biome-ignore|#\s*(?:ruff:\s*)?noqa|#\s*pylint:\s*disable|//\s*nolint"),
    ("type-suppression", r"@ts-ignore|@ts-expect-error|@ts-nocheck|#\s*type:\s*ignore"),
    ("skipped-test", r"\b(?:it|test|describe)\.skip\(|\bx(?:it|describe)\(|@pytest\.mark\.skip|pytest\.skip\("
                     r"|@unittest\.skip|\.skipTest\(|\b[tb]\.Skip(?:Now|f)?\(|@Disabled\b|@Ignore\b|#\[ignore"),
    ("focused-test", r"\b(?:it|test|describe)\.only\(|\bf(?:it|describe)\("),
]]
# Flags: a test case opens / an assertion is made / a comment line.
CASE = re.compile(r"^\s*(?:(?:it|test)\(|(?:async\s+)?def\s+test_\w*\s*\(|func\s+Test\w*\s*\(|[\w.]*t\.Run\(|#\[(?:tokio::)?test\b)")
ASSERT = re.compile(r"^\s*assert\s|(?<![\w$])assert\w*[._(]|(?<![\w.$])expect\(|\b[tb]\.(?:Error|Errorf|Fatal|Fatalf|Fail|FailNow)\(|\brequire\.")
COMMENT = re.compile(r"^\s*(?:/{2}|/\*|\*|#(?!\[))")
EMPTY_BLOCK = re.compile(r"(?<![\w.$])(?:catch\s*(?:\([^()]*\)\s*)?|if err != nil\s*)\{\s*\}")
BLOCK_OPEN = re.compile(r"(?<![\w.$])(?:catch\s*(?:\([^()]*\)\s*)?|if err != nil\s*)\{\s*$")
BARE_EXCEPT = re.compile(r"^\s*except(?:\s+(?:Exception|BaseException)(?:\s+as\s+\w+)?)?\s*:\s*(pass\s*)?$")


def glob(pattern):
    """** crosses directories, * and ? do not; a leading **/ also matches the repository root."""
    out, i = "", 0
    while i < len(pattern):
        if pattern.startswith("**/", i):
            out, i = out + "(?:.*/)?", i + 3
        elif pattern.startswith("**", i):
            out, i = out + ".*", i + 2
        else:
            c = pattern[i]
            out += "[^/]*" if c == "*" else "[^/]" if c == "?" else re.escape(c)
            i += 1
    return re.compile(out + r"\Z")


def personal(text, cfg):
    """Kinds of personal info found in text (a block of lines), minus the allowlist. Values are never returned."""
    allow = {"email": cfg["allowEmails"], "home-path": cfg["allowPaths"], "hostname": cfg["allowHosts"]}
    rxs = [re.compile(r) for r in cfg["allowRegexes"]]
    kinds = []
    for line in text.split("\n"):
        if any(r.search(line) for r in rxs):
            continue
        for kind, rx in PERSONAL:
            for m in rx.finditer(line):
                v = m.group(0).lower()
                if kind == "home-path" and not v.endswith(("/", "\\")):
                    v += "/"
                if kind == "email" and v.endswith(("@s.whatsapp.net", "@g.us", "@lid")):
                    continue  # reported as a whatsapp-jid
                if any(fnmatch.fnmatchcase(v, a.lower()) for a in allow.get(kind, [])):
                    continue
                if kind not in kinds:
                    kinds.append(kind)
    return kinds


def matches(path, patterns):
    return any(glob(p).match(path) for p in patterns)


def parse_diff(diff):
    """Per file: path, is_new, added and removed (line number, text) pairs."""
    files, cur, n, old, last = [], None, 0, 0, ""
    for line in diff.split("\n"):
        if line.startswith("diff --git "):
            cur = {"path": None, "new": False, "body": False, "prev": {}, "added": [], "removed": []}
            files.append(cur)
        elif cur is None:
            continue
        elif line.startswith("new file mode"):
            cur["new"] = True
        elif line.startswith("+++ ") and not cur["body"]:
            p = line[4:].strip('"')
            cur["path"] = p[2:] if p.startswith("b/") else None  # None: a deleted file ("/dev/null")
        elif line.startswith("@@"):
            cur["body"] = True
            m = re.match(r"@@ -(\d+)(?:,\d+)? \+(\d+)", line)
            old, n = (int(m.group(1)), int(m.group(2))) if m else (1, 1)
            last = ""
        elif line.startswith("+") and cur["body"]:
            cur["added"].append((n, line[1:]))
            cur["prev"][n], last = last, line[1:]  # the line above, to tell a guarded skip from a bare one
            n += 1
        elif line.startswith("-") and cur["body"]:
            cur["removed"].append((old, line[1:]))
            old += 1
        elif line.startswith(" ") and cur["body"]:
            last, n, old = line[1:], n + 1, old + 1
    return [f for f in files if f["path"]]


def finding(severity, rule, file=None, line=None, detail=""):
    return {"severity": severity, "rule": rule, "file": file, "line": line, "detail": detail}


def count(lines, regex):
    return sum(1 for _, t in lines if regex.search(t) and not COMMENT.match(t))


def scan(diff, name_status, cfg, messages=()):
    """Returns (findings, stats). A finding is a dict with severity "block" or "flag"."""
    found, files = [], parse_diff(diff)
    psev = "block" if cfg["personalMode"] == "fail" else "flag"
    added = removed = 0
    paths = set()
    for f in files:
        p = f["path"]
        paths.add(p)
        is_test = matches(p, cfg["testPaths"])
        for n, text in f["added"]:  # credentials are checked in every file, generated or not
            for rule, rx in SECRETS:
                m = rx.search(text)
                # Test fixtures hold made-up values; only the specific vendor-key formats count there.
                if m and not (rule == "generic-credential" and (is_test or PLACEHOLDER.search(m.group(0)))):
                    found.append(finding("block", "secret:" + rule, p, n, "a likely credential (value not shown)"))
                    break
        if matches(p, cfg["generated"]):
            continue
        added, removed = added + len(f["added"]), removed + len(f["removed"])
        if matches(p, cfg["ignorePaths"]):
            continue
        prose = bool(PROSE.search(p))
        for n, text in f["added"]:
            for kind in personal(text, cfg):
                found.append(finding(psev, "personal-info:" + kind, p, n, "value not shown"))
        if not prose:
            for n, text in f["added"]:
                for rule, rx in SUPPRESSIONS:
                    if rx.search(text) and not (GO_SKIP.search(text) and GUARD.match(f["prev"][n])):
                        found.append(finding("block", rule, p, n, text.strip()[:100]))
                        break
        if f["new"] and len(f["added"]) > cfg["maxNewFileLines"]:
            found.append(finding("block", "oversized-new-file", p, None,
                                 "%d lines (limit %d)" % (len(f["added"]), cfg["maxNewFileLines"])))
        if is_test and not f["new"] and not prose:
            (cr, ca), (ar, aa) = [(count(f["removed"], rx), count(f["added"], rx)) for rx in (CASE, ASSERT)]
            if cr > ca:
                found.append(finding("flag", "test-cases-removed", p, None, "%d removed, %d added" % (cr, ca)))
            elif ar > aa:
                found.append(finding("flag", "assertions-removed", p, None, "%d removed, %d added" % (ar, aa)))
        if not prose:
            for i, (n, text) in enumerate(f["added"]):
                nxt = f["added"][i + 1] if i + 1 < len(f["added"]) else None
                follows = nxt is not None and nxt[0] == n + 1
                bare = BARE_EXCEPT.match(text)
                if EMPTY_BLOCK.search(text) or (BLOCK_OPEN.search(text) and follows and nxt[1].lstrip().startswith("}")):
                    found.append(finding("flag", "swallowed-error", p, n, "empty catch or error block"))
                elif bare and (bare.group(1) or (follows and nxt[1].strip() == "pass")):
                    found.append(finding("flag", "swallowed-error", p, n, "except clause whose body is only pass"))
    for label, text in messages:  # commit messages and the PR title and body
        found.extend(finding(psev, "personal-info:" + k, label, None, "value not shown") for k in personal(text, cfg))
    for row in name_status.split("\n"):
        status, path = row[:1], row.split("\t")[-1]  # a rename row is R<score>, old, new
        if status == "D" and matches(path, cfg["testPaths"]) and not matches(path, cfg["ignorePaths"]):
            found.append(finding("block", "deleted-test-file", path))
        if path:
            paths.add(path)
    snaps = sorted(p for p in paths if matches(p, SNAPSHOT))
    if snaps and not any(matches(p, cfg["testPaths"]) and p not in snaps for p in paths):
        found.append(finding("flag", "snapshot-without-test", None, None, ", ".join(snaps[:5])))
    if added + removed > cfg["maxDiffLines"]:
        found.append(finding("block", "diff-too-large", None, None,
                             "%d changed lines (limit %d); split the work" % (added + removed, cfg["maxDiffLines"])))
    return found, {"files": len(files), "added": added, "removed": removed}


def load_config(text):
    """Defaults, overridden by the JSON object in text. Raises ValueError on a wrong key, type or value."""
    cfg, user = dict(DEFAULTS), json.loads(text) if text.strip() else {}
    if not isinstance(user, dict):
        raise ValueError("%s must hold a JSON object" % CONFIG_PATH)
    for key, value in user.items():
        if key not in DEFAULTS:
            raise ValueError("unknown key %r" % key)
        want = type(DEFAULTS[key])
        if type(value) is not want or (key in ("mode", "personalMode") and value not in ("fail", "warn")) \
                or (want is list and not all(isinstance(v, str) for v in value)) or (want is int and value < 1):
            raise ValueError("bad value for %r" % key)
        cfg[key] = value
    return cfg


def report(findings, stats, cfg):
    """Markdown for the job log and the step summary. Returns (markdown, fails)."""
    blocks = [f for f in findings if f["severity"] == "block"]
    fails = bool(blocks) and cfg["mode"] == "fail"
    head = "FAILED" if fails else "passed" if not blocks else "passed with warnings (mode: warn)"
    out = ["## Slop gate: %s" % head, "", "%d files, %d lines added, %d removed (generated files not counted)."
           % (stats["files"], stats["added"], stats["removed"]), ""]
    for title, group in (("Blocking" if cfg["mode"] == "fail" else "Would block", blocks),
                         ("Flags (never fail)", [f for f in findings if f["severity"] == "flag"])):
        if group:
            out += ["### %s" % title, ""]
            out += ["- `%s` %s %s" % (f["rule"], "%s%s" % (f["file"] or "", ":%d" % f["line"] if f["line"] else ""),
                                      f["detail"]) for f in group] + [""]
    if blocks:
        out.append("To bypass for a hand-made change, add the `%s` label; to change the rules, edit `%s`."
                   % (cfg["skipLabel"], CONFIG_PATH))
    return "\n".join(out), fails


def annotate(findings, cfg):
    """GitHub workflow annotations; every value is escaped so a file name cannot inject a command."""
    msg = lambda s: str(s).replace("%", "%25").replace("\r", "%0D").replace("\n", "%0A")
    prop = lambda s: msg(s).replace(":", "%3A").replace(",", "%2C")
    for f in findings:
        level = "error" if f["severity"] == "block" and cfg["mode"] == "fail" else "warning"
        loc = "" if not f["file"] else " file=%s%s" % (prop(f["file"]), ",line=%d" % f["line"] if f["line"] else "")
        print("::%s%s::%s" % (level, loc, msg("slop-gate %s %s" % (f["rule"], f["detail"]))))


def git(*args):
    return subprocess.run(("git", "-c", "core.quotepath=false") + args, check=True, capture_output=True,
                          text=True, encoding="utf-8", errors="replace").stdout


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--head", default="HEAD")
    a = ap.parse_args(argv)
    try:
        try:
            text = git("show", "%s:%s" % (a.base, CONFIG_PATH))
        except subprocess.CalledProcessError:
            text = open(CONFIG_PATH, encoding="utf-8").read() if os.path.exists(CONFIG_PATH) else ""
        cfg = load_config(text)
    except ValueError as e:  # includes bad JSON; a broken config must not silently disable the gate
        print("slop gate: %s is invalid: %s" % (CONFIG_PATH, e))
        return 2
    try:
        labels = json.loads(os.environ.get("SLOP_GATE_LABELS") or "[]")
    except ValueError:
        labels = []
    if not cfg["enabled"] or cfg["skipLabel"] in labels:
        print("Slop gate skipped: %s." % ("disabled in " + CONFIG_PATH if not cfg["enabled"] else "label " + cfg["skipLabel"]))
        return 0
    rng = "%s...%s" % (a.base, a.head)
    messages = [("commit messages", git("log", "--format=%B", "%s..%s" % (a.base, a.head))),
                ("PR title", os.environ.get("PR_TITLE", "")), ("PR body", os.environ.get("PR_BODY", ""))]
    findings, stats = scan(git("diff", "--no-color", "--no-ext-diff", "-M", "-U1", rng),
                           git("diff", "--name-status", "-M", rng), cfg, messages)
    md, fails = report(findings, stats, cfg)
    print(md)
    annotate(findings, cfg)
    if os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as fh:
            fh.write(md + "\n")
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main())

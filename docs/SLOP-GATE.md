# Slop gate

A pull request check (`.github/workflows/slop-gate.yml`) that scans the diff
against the base for ways of lowering the bar instead of meeting it. It is
deterministic: a Python script (`.github/slop-gate/slop_gate.py`, standard
library only) with unit tests beside it. On by default, optional to turn off.

**Blocks** (fail the check in `fail` mode): newly added test skips and focus
(`.skip(`, `.only(`, `xit`, `t.Skip`, `@pytest.mark.skip`, ...), new lint or
type suppressions (`eslint-disable`, `@ts-ignore`, `@ts-expect-error`,
`//nolint`, `# noqa`, `# type: ignore`), deleted test files, committed
credentials, a new file over `maxNewFileLines`, a diff over `maxDiffLines`.

**Personal info** also blocks, on added lines, commit messages and the PR title
and body (not the commit author or committer addresses): email addresses,
phone numbers, WhatsApp JIDs, home directories (`/Users/<name>/`,
`/home/<name>/`), private and Tailscale IP addresses, and machine hostnames
(`.local`, `.lan`, `.ts.net`, mac-mini). The value is never printed. Known-safe
values go in the `allow*` keys. Tests and fixtures must build such values in
code (`"user" + "@" + "example.com"`), so the repo never holds them.

**Flags** (reported, never fail): a test file losing test cases or assertions,
empty catch blocks and swallowed errors, snapshot changes with no test change.

Prose files (`.md`, `.rst`, ...) are exempt from the suppression and skip rules.
Credentials are checked in every file. The result is in the job log and the
run's step summary, and as annotations on the files.

## Settings: `.github/slop-gate.json`

Read from the **base** commit, so a pull request cannot switch the gate off for
itself (only when the base has none, the pull request's own file is used). A
wrong key or value fails the check rather than silently disabling it.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `true` | `false` turns the gate off. |
| `mode` | `"fail"` | `"warn"` reports blocks but never fails. |
| `personalMode` | `"fail"` | Like `mode`, for the personal-info rule only. This repo starts at `"warn"`; switch it to `"fail"` once it runs clean. |
| `skipLabel` | `"slop-gate:skip"` | A pull request with this label bypasses the gate (hand-made changes). |
| `maxDiffLines` | `800` | Added plus removed lines, generated files not counted. |
| `maxNewFileLines` | `500` | Longest new file. |
| `ignorePaths` | `[]` | Globs skipped by every rule except credentials (still counted in the diff size). Personal info is skipped here too. |
| `allowEmails` | `noreply@*`, `*@example.*`, `*@users.noreply.github.com`, `git@*` | Globs on the matched address. |
| `allowPaths` | `/home/user/*`, `/home/runner/*`, ... | Globs on the matched home directory (ends in `/`). |
| `allowHosts` | `example.local`, `*.example.ts.net` | Globs on the matched hostname. |
| `allowRegexes` | `[]` (this repo: the 555 fixture numbers) | A line matching one of these regexes is not scanned for personal info. |
| `generated` | locks, `go.sum`, `vendor`, ... | Globs not counted at all (credentials still checked). |
| `testPaths` | `*_test.go`, `test_*.py`, `*.test.*`, ... | What counts as a test file. |

Globs: `**` crosses directories, `*` and `?` do not. A listed key replaces its
default, it does not extend it.

To skip it for one pull request, add the label; the check re-runs. To make it a
required check, set it in branch protection (`slop gate / slop-gate`).

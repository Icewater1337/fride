# Changelog

## Unreleased

- `fride merge`: merge a task's pull request pinned to the commit that was
  checked (`gh pr merge --match-head-commit`, `glab mr merge --sha`); with
  `--auto`, an agent whose base moved has its branch updated and waits for
  green CI again. Switches `mergeSafety.pinnedMerge` and `mergeSafety.baseCheck`
  (top level and per repo), both on by default; a merge by hand is only warned.
- Risk-routed auto-merge: `fride merge --auto` escalates to the owner (as news)
  instead of merging when the change touches a protected path (`.github/**`,
  sandbox profiles, secrets/credentials/auth, migrations), when the diff, commit
  messages or pull request body hold personal data, or when the random
  spot-check (default 20%) draws it. FrIDE's own repo is not escalated by being
  FrIDE's own. Switches `mergeSafety.autoMerge`, `protectedPaths`,
  `personalInfoCheck`, `denyPatterns`, `spotCheck`; all on by default, per repo
  too; a merge by hand is never blocked.

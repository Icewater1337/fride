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
- Loop caps and stall brake: a task's failed CI and proof runs are counted
  (default cap 5, `mergeSafety.maxFailedRuns`); the same failure twice in a row
  (fingerprint of the failing checks and output) stops the loop and tells the
  owner "not converging" as news, instead of typing it into the agent again.
  Switch `mergeSafety.stallBrake`, on by default, per repo too; by hand it only warns.

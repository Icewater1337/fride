# Changelog

## Unreleased

- Evidence before done: an agent's move of a task to Done (orchestrator, companion)
  needs evidence of each point of the plan and no weakened tests, else the task
  goes back to the agent with the missing points named; by hand it only warns.
  On by default; `evidence.enabled` and `evidence.weakenedTests` in config.json.
- `fride merge`: merge a task's pull request pinned to the commit that was
  checked (`gh pr merge --match-head-commit`, `glab mr merge --sha`); with
  `--auto`, an agent whose base moved has its branch updated and waits for
  green CI again. Switches `mergeSafety.pinnedMerge` and `mergeSafety.baseCheck`
  (top level and per repo), both on by default; a merge by hand is only warned.
- Learning loop: a retro after a task with problems records lessons, tagged with
  repository, role and area, in `$FRIDE_HOME/lessons/` (`lessons.json` is the
  source, `LESSONS.md` is generated, the Reviews view and `fride lessons` show
  them). New agents get the ones that apply, most repeated first, capped at 12.
  A lesson that recurs 3 times is flagged as one that should become a check.
  On by default; `lessons.enabled` and `lessons.briefCap` in config.json.

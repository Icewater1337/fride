# Changelog

## Unreleased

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

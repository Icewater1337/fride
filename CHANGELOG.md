# Changelog

## Unreleased

- Learning loop: a retro after a task with problems records lessons, tagged with
  repository, role and area, in `$FRIDE_HOME/lessons/` (`lessons.json` is the
  source, `LESSONS.md` is generated, the Reviews view and `fride lessons` show
  them). New agents get the ones that apply, most repeated first, capped at 12.
  A lesson that recurs 3 times is flagged as one that should become a check.
  On by default; `lessons.enabled` and `lessons.briefCap` in config.json.

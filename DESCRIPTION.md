Fixes #276

## What was wrong
`TestFailedFinishRemovesCreatedBranch` flaked because `t.TempDir()` cleanup raced a write into a test repo's `.git/objects/pack`. Every git call in `internal/move` goes through `cmd.Run` (or `.Run()` in tests), so production code leaves no child process or goroutine running. The writer is git's detached `gc --auto`, which the test commits can trigger and which outlives the command that started it.

## Fix
`TestMain` in `internal/move` sets `GIT_CONFIG_*` env (`gc.auto=0`, `maintenance.auto=false`). Every test and helper in the package, including the production `git()`, inherits it, so all move tests are covered, not just this one. No assertion weakened, no cleanup retry. `TestGitAutoGCIsOff` guards the setting.

## Evidence
`go test ./internal/move -run TestFailedFinishRemovesCreatedBranch -count=50 -race` passes. The flake did not reproduce locally before the fix, so that loop is not a before/after proof.

🤖 Generated with [Claude Code](https://claude.com/claude-code)

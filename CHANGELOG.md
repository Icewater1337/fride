# Changelog

## Unreleased

- Companion: it can hand work to a bucket that you open for it (the bucket's
  settings, or `fride bucket companion <bucket> on`), follow it there, answer
  questions and close it. It sees only what it started, takes no files out,
  and a bucket that sleeps wakes for it. Every bucket is closed unless you
  open it ([docs/COMPANION.md](docs/COMPANION.md#buckets)).
- Done parks a task's code, to free the disk: its worktrees are deleted, with
  the dependencies and build output in them, and only the workspace's `.fride`
  folder stays. Uncommitted work is first pushed to a branch of its own
  (`wip/<task>-<commit>`), which the task names; what cannot be parked safely
  stays, with the reason on the card. Moving the task out of Done brings the
  code back and runs the setup steps again. `fride task park --all` does it for
  tasks that are done already (`--dry-run` lists what it would push), and
  `keepDoneCode` in config.json turns it off. Not under a companion.
  `fride task status` now goes through a running `fride serve`, so it closes the
  task's sessions and writes the rationale as the board does.
- Buckets, the level above workspaces ([docs/BUCKETS.md](docs/BUCKETS.md)):
  "private", "work", each with its own environment, repositories, commit
  identity and logins, all in one window. Everything there is now is in the
  bucket `default`, which is this FrIDE itself; updating moves and converts
  nothing, and the previous release still starts on the same folder. A bucket
  runs in a virtual machine of Docker Sandboxes: no files, ports or logins of
  this computer or of another bucket, and only the hosts it names. The package
  servers of the usual languages, of Debian, Ubuntu and Alpine are open to all. Its git
  tokens stay outside. Panels reach only the bucket they were made in.
  A new bucket asks for its git login, by a direct sign-in with GitHub or
  GitLab, with an access token, or by the identity a companion set, and for who
  commits in it. Tasks move from
  `default` into a bucket, checked on arrival and with a copy kept for 30 days,
  as is a deleted bucket. `fride bucket` does the same in a terminal, and
  `fride task new --bucket` makes a task in one. What agents need beside the git
  login is the bucket's too: variables, files, logins of Claude Code and Codex,
  SSH keys, registry logins and narrower git tokens, each for the bucket, one
  repository or one task. They are typed in once, kept encrypted outside of the
  bucket, and never shown again.
- Orchestrator: a Codex or Antigravity task that keeps working is no longer
  reported stalled 20 minutes after the first look, and its inbox thread keeps
  getting progress notes. Without a transcript to follow, screen activity now
  counts as activity (#380).
- Shared files (`share`): a key a profile's service sets in the file
  (`services.*.files`, such as `PORT`) is no longer merged, so one task's port
  no longer reaches the main checkout and the other workspaces, and a key the
  stack removed is not put back (#360). Those keys are now written atomically
  and under the merge's lock. A main checkout that already got a task's port
  keeps it; fix it by hand. A backtick-quoted value over several lines is kept
  whole (#361).
- AI review: a file over the line cap (3,000 lines, or past the 40,000-line
  budget) is now given to the pass by its path, for the model to Read from
  disk, instead of being left out silently. A capped file no group covers is
  listed in the Review tab as not reviewed by AI (`notReviewed` on the pass).
- Short questions to the owner: the orchestrator and the agents ask only what is
  really the owner's (irreversible, money, other people, secrets, taste) and
  just do and report what follows from the brief. A question's text is at most
  280 characters, enforced in code (the rest moves to its details); it may
  carry quick-answer `options` and collapsed `details`. New, optional fields on
  thread messages, the companion's thread (`options`, `details`) and its
  `question` webhook (`question`, `options`, `details`); `text` and `question`
  stay, now short. The web UI shows the options as quick answers and the
  details collapsed.
- Every task's guide asks for small commits, one logical change each, pushed to
  the task branch after each one and never to main or another base branch;
  workspaces made earlier get the new wording when FrIDE next starts an agent there.
- Evidence before done: an agent's move of a task to Done (orchestrator, companion)
  needs evidence of each point of the plan and no weakened tests, else the task
  goes back to the agent with the missing points named; by hand it only warns.
  On by default; `evidence.enabled` and `evidence.weakenedTests` in config.json.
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
- Learning loop: a retro after a task with problems records lessons, tagged with
  repository, role and area, in `$FRIDE_HOME/lessons/` (`lessons.json` is the
  source, `LESSONS.md` is generated, the Reviews view and `fride lessons` show
  them). New agents get the ones that apply, most repeated first, capped at 12.
  A lesson that recurs 3 times is flagged as one that should become a check.
  On by default; `lessons.enabled` and `lessons.briefCap` in config.json.

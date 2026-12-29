<p align="center">
  <img src="web/mascot.jpg" alt="FrIDE's mascot: a fox in a headset at a desk full of worktrees, task boards and stacks" width="360">
</p>

# FrIDE

A small agentic IDE for work that spans several repositories.

One Go binary gives you:

- **task workspaces**: a folder with one git worktree per repository, all on
  the task's branch;
- **a coding agent per task** (Claude Code, Codex CLI or Antigravity CLI),
  started in that folder so it sees every repository side by side;
- **your whole dev stack per task**, started from those worktrees on ports of
  the task's own, so several tasks run at once without colliding with each
  other or with your main checkout;
- a kanban board, a file browser, terminal tabs, token usage, a decision log;
- **an orchestrator**: one agent above the others that opens workspaces from a
  sentence and keeps several of them moving while you are elsewhere.

FrIDE knows nothing about your project out of the box. **A coding agent sets
it up with you**: it asks where your repositories are and which of them make
up the app, works out how each one installs and runs, and keeps going until
your stack starts.

Why it exists: Claude Code has no multi-repo worktree flow. `claude --worktree`
makes a worktree for the one repository you are in, and `--add-dir` gives
access to a second repository but no worktree, so edits there land on its main
checkout.

## Quick start

```bash
git clone https://github.com/Icewater1337/fride && cd fride
claude          # or codex, or any coding agent
```

Then ask: **"Set up FrIDE for me."** The agent follows [SETUP.md](SETUP.md).
It builds the binary and asks which folders to scan and which repositories are
core. Then it reads your repositories, proposes the ways your stack can boot,
writes `~/.fride/config.json` and proves that it works. When it is done:

```bash
./fride serve            # http://127.0.0.1:7777
```

To update later, run `fride update`. It installs the latest release; a new
one is published every day on which `main` changed.

Requirements: Go 1.27+, git, lsof (macOS and Linux), and at least one agent
CLI. Docker only if your stack uses containers.

## Concepts

**Task.** One unit of work. It has a workspace, a branch, an agent and a port
slot. Create one in the UI (*New task*) or with
`fride task new "PROJ-42 search filters"`. Without a list of repositories, it
gets the core repositories.

**Profile.** One way to boot your stack, such as "everything from source" or
"dependencies from docker compose". You choose a profile per task and can
switch it later. Within a profile, a service runs **from source** when its
repository is checked out in the task. Otherwise it comes from a **container**
that is shared by all tasks or the task's own, or it is left out. So one
profile covers "this task changes the backend" as well as "this task only
touches the frontend".

**Slot.** Each running task holds a slot *k*, and every per-task port is the
service's base port + *k*. Slot 0, the base port itself, is left to your main
checkout. That is how ten tasks can run the same app at once.

**Rationale.** While a task runs, its agent records the decisions it takes and
the user's calls (`fride note`). When the task is done, they become a document in
the task, `docs/rationale/<task>.md`. A *ledger* repository can also collect the
documents of every task, published through plain git, including GitLab merge
requests that merge by themselves (see `ledger` in docs/CONFIG.md). Work the
agent found but left out of the task, such as a second bug or a flaky test, is
recorded as a *follow-up* (`fride note followup`): the card shows how many, the
document lists them, and a companion gets them with the task's `done` event
(docs/COMPANION.md), ready to become new tickets.

**Ideas.** A task that explores an idea rather than implementing a ticket
keeps a page about it, written by its agent as the work happens, and
*Publish idea* sends the page to the team's ideas repository (see `ideas` in
docs/CONFIG.md).

**Evidence before done.** An agent's move to Done waits for evidence of each point of
the task's plan and for tests that were not weakened, and is sent back with the
missing points named; by hand it only warns. On by default, `"evidence": { "enabled": false }`
turns it off (docs/CONFIG.md, evidence).

**Lessons.** What tasks that had problems taught is kept in
`$FRIDE_HOME/lessons/` (`lessons.json`, and a generated `LESSONS.md`), shown in
the Reviews view, and handed to new agents by repository, role and area. On by
default; `"lessons": { "enabled": false }` turns it off (docs/CONFIG.md, lessons).

**Review.** Hidden by default, and Done then waits for no approval;
`"review": { "tabDisabled": false }` in config.json brings back what this
paragraph describes. The *Review* tab, first in a task's tab bar, shows what the
task changed in every repository against its base: committed, uncommitted and
untracked files, in a file tree with a per-file *viewed* mark that comes back
when the agent changes the file again. Above the diff, *Review focus* lists the
spots to read first (sensitive areas, skipped tests, deleted files, missing
tests, the agent's own assumptions), and *Evidence* lists the test, build and
lint commands the agent ran, with their output and whether they ran after its
last edit. Each hunk names the agent edit that wrote it, what the agent said it
was doing, and what it was asked, and a gutter marks each added line as written
by an agent edit, changed since, or by no agent edit. Moved code is folded as a
move. *Run AI review* groups the hunks by intent, rates each group for reading
effort and impact, and lists findings that quote their hunk exactly and that a
second model confirmed; they can be dismissed and voted on. A click on a line
number starts a comment, which can go to the task's agent as a follow-up; a
*blocking* comment keeps the task out of Done until you mark it satisfied. The
revert check runs a repository's tests (`repos.<name>.test`) against the
merge-base to see whether they notice the change. *Tour* orders the files from
schema to tests, a header chip scores the merge risk, and a change past about
400 lines offers to split itself into a verified stack of commits on a new
branch. The *Reviews* view lists every task with something to review, and whose
turn it is. Below it, and in `fride quality`, FrIDE follows its tasks' changes
past the merge: how many per week or month were reverted, needed follow-up
fixes or caused an incident (`fride incident`). Those, and the AI findings you
voted on, form an eval set that `fride review eval` replays the AI review
against. See [docs/REVIEW.md](docs/REVIEW.md).

**Proof before a pull request.** A task's agent opens its pull request with
the `pr` skill FrIDE writes into every workspace. It commits and runs
`fride pr`, which runs each changed repository's build and tests
(`repos.<name>.build` and `.test`), refuses while one fails, and pushes and
opens the pull request with their output attached. Two more skills run only
when the user starts them. `/pr-review` reviews the change from every side at
once (`/code-review`, subagents for needless complexity, tests, and
workarounds instead of proper fixes, and three runs of a repository's own
`*-review` skill if it ships one), fixes what holds up, and then opens or
updates the pull request. `/watch-pr` watches its pipeline until it passes. The Review tab shows the proof
and the version it was taken on, and the orchestrator sends back an agent
whose pull request has none.

**Agent review.** *Agent review* in a task's header starts a reviewer in a tab of its
own, with the agent, model and effort you pick. It finds the merge requests
(or pull requests) of the task's branches and reviews them against each
repository's own review rules (`.pr_agent.toml`, `AGENTS.md` and the like) plus
a general rubric, then writes its findings to `REVIEW.md` in the workspace. It
only reads: nothing is pushed or commented.

**config.json.** Everything above, for your stack, in one declarative file,
written during setup and readable by a person. Reference:
[docs/CONFIG.md](docs/CONFIG.md). `fride config check` validates it.

## Your computers, as one (fleet mode)

`fride serve --fleet` links the computers you work on, over your own Tailscale
tailnet, signed in with your Google (or other) account. Only your own devices
are answered. Then:

- the board shows every computer's tasks, and their terminals and files work
  from any of them;
- a new task can run on any of your computers;
- **Continue on…** moves a task to another computer: branches, *uncommitted
  work*, decision log and the agent's conversation, which resumes there;
- **Open here** serves a stack running on another computer on this one's
  `localhost`, port for port, so the same URL and its login just work.

See [docs/FLEET.md](docs/FLEET.md).

## Run by a companion (companion mode)

`fride serve --under-fridolin` (or `FRIDE_UNDER_FRIDOLIN=1`, or
`companion.enabled` in config.json) hands fleet duties to a **companion**: a
program on the same computer that runs FrIDE as part of a larger system,
places tasks on your machines and relays news to wherever you are. FrIDE's own
fleet mode stays off; everything else, the orchestrator included, works as
always.

- `fride pair-companion` prints a one-time code the companion trades for a
  long-lived API token (`POST /api/companion/pair`, loopback only; FrIDE keeps
  only its hash).
- With the token, the companion hands over messages, follows and answers
  threads, closes tasks, asks whether a stack fits in memory, and exports and
  imports tasks, all under `/api/companion/`.
- Thread news goes to the companion's loopback webhook as JSON signed with
  HMAC-SHA256 (`X-Fride-Signature`), retried with backoff, never holding up
  the orchestrator.
- `fride task export <task> <file>` and `fride task import <file> [--as <id>]`
  carry a task as one file: branches, uncommitted work, decision log and the
  agent's conversation. They work in every mode.

Without the mode, FrIDE is exactly what it was. See
[docs/COMPANION.md](docs/COMPANION.md).

## Git identities

GitHub for one project, a self-hosted GitLab for another: list each account
in config.json (`git.identities`), and a task commits and pushes as the one
its first repository's host names, or the one you pick when you create it.
Its sessions get the commit name and email, a credential helper that gives
the account's token to that host only, and `GH_TOKEN` or `GITLAB_TOKEN` for
`gh` and `glab`. Tokens are set with `fride git token set <id>` or in
Settings, and stored readable by you alone. See [docs/GIT.md](docs/GIT.md).

## Messages from outside (the inbox)

`fride in "<message>"` hands the orchestrator a message from anywhere: a
script, a chat bridge, an assistant relaying a voice note. It routes the
message to the task it clearly continues, starts a new task for it with the
request as the agent's first instruction, answers it, or asks back. Each
message is a **thread** that keeps what came of it, so the sender can read it
later with `fride in status <id>` or in the UI's Inbox, and answer with
`fride in reply <id> "…"`. Sent with `--follow`, the thread also gets the news
of the task it went to, and the orchestrator acts for that task; without it
the message is handed over and the task is left alone.

The same is `POST /api/inbox` on the local API. See [docs/INBOX.md](docs/INBOX.md).

## Done parks the code

A finished task's worktrees hold gigabytes of dependencies and build output.
Moving a task to Done therefore parks its code: once the rationale, the retro
and the ledger are done with it, the worktrees are deleted, and the workspace
keeps only its `.fride` folder.

- **Uncommitted work**, untracked files included, becomes one commit on a new
  branch `wip/<task>-<commit>` on `origin`; the card and the task name it. The
  commit says `[skip ci]`. The task's own branch is neither moved nor pushed, so
  an open pull request does not change. Commits you had not pushed stay on the
  local branch.
- **Files beside the worktrees** (plans, notes, samples) and local config you
  edited in the workspace (`.env`) are never pushed. They move into
  `.fride/parked`.
- **Other ignored files are deleted**: that is the point for `node_modules` and
  build output, and it holds for anything else git ignores.
- **What cannot be parked stays**, and the card says why: a push that was
  refused, a rebase in progress, an untracked file over 100 MB.

Moving the task back to Open or In progress brings everything back, with the
uncommitted work uncommitted again, and runs the setup steps (`npm ci`) anew.
The `wip/` branch stays on `origin`; delete it when you no longer want it.

`fride task park --all` does this for tasks that were done before; look at what
it would push first with `--dry-run`. `"keepDoneCode": true` in config.json
turns parking off. Under a companion it is off, as the companion archives closed
tasks itself.

## Deleting a task, and taking it back

*Delete task* (and `fride task rm`, and a delete from another computer of the
fleet or a companion) first puts a copy into the trash, where it stays
restorable for 30 days:

- per repository, everything not committed — modified, deleted and untracked
  files — as a commit on top of the branch, pinned by
  `refs/fride/trash/<id>/<repo>` in the repository. The ref also pins the
  branch's commits, so a branch the delete removed comes back where it stood;
- the task record, its decision log, its review state, the files at the
  workspace root and the agent's conversation, under `~/.fride/trash/<id>`.

Ignored files (`.env`, `node_modules`, build output) are not kept; a restored
workspace copies its local config again, like a new one. *Recently deleted* on
the board lists the trash and restores a task with one click;
`fride task restore <id>` does the same. The task comes back on its branch,
with its uncommitted work as uncommitted changes. A branch that has moved on
or is checked out elsewhere is never touched: the task continues on
`<branch>-restored`. When another task has taken the id since, the restore
refuses (`--as <new-id>` restores it under another), and in the board it
offers `<id>-restored`.

When the copy cannot be made — an untracked file over 100 MB, a folder in the
workspace that is not a worktree of its repository — the delete refuses and
deletes nothing. Deleting anyway, without a copy, is a second, explicit choice:
*Delete for good* in the board, `--no-trash` on the CLI. Entries expire after
30 days, when the server starts, once a day while it runs, and on each delete;
`fride task trash rm <id>` drops one sooner.

## CLI

Everything the UI does is a subcommand, so the agent inside a workspace can
drive its own stack. `[task]` is inferred from the working directory, and any
unique prefix of a task name works.

```bash
fride doctor                              # is this machine ready?
fride scan ~/work                         # what is in these repositories?
fride config check                        # validate config.json

fride task new <name> [repo[:baseref]...] [--profile p] [--agent claude|codex|antigravity] [--branch b] [--git-identity id]
fride task ls
fride task git-identity <task> <id|none>  # for sessions started from now on
fride git ls                              # the git identities, and whether each has a token
fride git token set <id>                  # the token from stdin, or typed without echo
fride task profile <task> <profile>       # applies at the next stack up
fride task service <task> <svc> <shared|task|off|default>
fride task rm <task> [--force] [--no-trash]   # a copy stays restorable for 30 days
fride task trash [rm <id>]                # recently deleted tasks
fride task restore <id> [--as <new-id>]   # bring one back

fride stack up [task] [--wait] [--force]  # --wait: block until ready, exit 1 with logs if not
fride stack status [task]
fride stack logs [task] <service>
fride stack down [task]
fride stack slots

fride infra [status|up|down] [task]       # the containers behind a task
fride infra down --shared                # stop the containers all tasks share

fride note decision "..." --why "..."     # the decision log the rationale document is built from
fride note followup "..." --why "..." [--repo R] [--path P]   # work found but left for a new task
fride rationale [task] [--narrate] [--publish]   # --publish: also push it to the ledger repo
fride idea ls | idea cat <path> | idea publish [task]   # the ideas repository

fride proof [task]                        # each changed repo's build and tests, as Markdown
fride pr [task] --title "..." --body-file f.md   # prove, push, open or update the pull request
fride merge [task] [--auto]               # merge pinned to the checked commit (mergeSafety in docs/CONFIG.md)

fride fleet                               # this computer and your others (fleet mode)
fride task move <task> <computer>         # continue a task on another computer
fride task export <task> <file>           # the task as one file …
fride task import <file> [--as <id>]      # … and back, in a fresh workspace

fride serve --under-fridolin              # companion mode (docs/COMPANION.md)
fride pair-companion                      # one-time code for the companion's token

fride orch say "start a task with backend and frontend from main on feat/PROJ-42"
fride orch on [--ask]                     # supervise every task in progress; off: back to chat

fride in "fix the empty state of the search page" --from chat [--ref <id>] [--follow] [--wait]
fride in ls | in status <id> | in reply <id> "…" | in close <id>
```

`FRIDE_HOME` moves the state folder (default `~/.fride`). Several independent
setups can coexist that way, as can a throwaway one for trying things out.

## How starting works

`stack up` resolves the task's profile against its workspace and slot, then:

1. starts the containers the profile needs: shared ones once for every task,
   the task's own through a generated compose override with its ports.
   Anything already listening on a port is adopted, not duplicated;
2. writes the task's ports and URLs into each service's local config files
   (`files`), removing keys that point at a service the task does not have;
3. starts every service from source through `fride _run`, detached. Each
   service waits for its repository's setup (dependency install) and for its
   dependencies, then becomes the configured command. That is why `stack up`
   returns at once, from the CLI as much as from the UI.

`stack up --wait` then follows the stack until every service listens and
answers its health URL. When a process exits or a setup fails, it prints the
end of that log and exits 1. The setup agent iterates on exactly that loop.

A few things worth knowing:

- **Stopping reaps by port, not just by pid.** Build tools fork the real
  server from a daemon and dev servers fork children of their own. Killing the
  launcher would leave the old build listening, and the next start would
  silently keep serving it. Only what the task started is reaped: a process
  on the port of a service whose start was refused is left running, with a
  warning.
- **A stack does not start into a full machine.** When the computer, or
  Docker, has less memory left than a stack needs (`memory` in config.json),
  `stack up` refuses and says what is full; `--force`, or *Start anyway* in
  the UI, overrides it.
- **A busy port is never adopted as a fresh start.** `stack up` on a port
  that something else holds refuses, rather than reporting success against the
  old process.
- **Commands run through your shell (`$SHELL -c`) with FrIDE's environment.**
  zsh reads `~/.zshenv` for every shell, so put variables tools need there
  (tokens, `JAVA_HOME`). Things initialised only in `~/.zshrc` are not seen by
  non-interactive shells.
- **Logs and pids live under `~/.fride/run/<task>/`**, outside the
  workspace, so `git status` stays clean and deleting a workspace never eats
  the logs.
- **Restarting `fride serve` ends the terminal tabs** (the PTYs belong to that
  process), but not the stack, which is detached. The agent's conversation
  survives as well: the task's *Resume* menu reopens it.

## Agents

A task picks its agent CLI when it is created. Claude Code sessions start with
`--permission-mode auto`. A task can opt into skipping permission checks
entirely; that is shown in amber. Resuming conversations and token usage read
Claude Code's own transcripts.

The orchestrator is a headless Claude Code session with **no** shell and no
write tools. It reads the workspaces and the tasks' journals (Read, Grep,
Glob), so it can find finished work by what it was about, and acts only through
a closed set of actions (create a task, send one line to an agent, start a
stack…) that FrIDE validates, rate-limits and logs in the chat. In Orchestrate mode it
supervises every task in progress, and moves tasks to open or done itself;
a task the user sets in progress is taken on at the next look. One of those
actions builds its own tabs in the web UI, small HTML/JS apps with the whole
FrIDE API behind them: a task board, a review queue. See
[docs/PANELS.md](docs/PANELS.md).

Screenshots can go with a chat message: paste, drop or attach them (PNG,
JPEG, GIF or WebP, up to 8 of 10 MB each). The orchestrator opens them with
Read. When it hands the work to a task's agent, the image is copied into that
task's workspace (`.fride/attachments/`) and the agent is given the copy.

Once a task's branch has a pull request, FrIDE follows it with `gh` or
`glab`: the board shows its CI, conflicts and reviews, and for the tasks the
orchestrator watches, a failing check (with the end of its log), each review
comment from someone who can push to the repository, and a merge conflict
are typed into the agent, each once. See
[pullRequests](docs/CONFIG.md#pullrequests).

## Security posture

The server binds to `127.0.0.1` only, and checks the `Host` header (DNS
rebinding) and the `Origin` header, including on the WebSocket upgrade, where
the same-origin policy does not apply. There is no authentication: any process
running as you can drive the API. Do not expose it beyond loopback. In
companion mode, `/api/companion/*` also needs the companion's bearer token and
refuses browsers (any `Origin`) and non-loopback callers.
Secret-bearing local files (`.env*`, `.npmrc`, `*.pem`, `*.key`) are withheld
from the file browser's API, and from the Review tab's diff.

## Development

See [AGENTS.md](AGENTS.md) for the layout. `go test ./...` runs the unit tests
and an end-to-end test that builds the binary and runs a two-service stack
(needs python3).

## License

MIT, see [LICENSE](LICENSE).

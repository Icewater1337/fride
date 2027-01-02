# Companion mode: FrIDE run by a program on the same computer

Standalone, FrIDE does everything itself: the board, the orchestrator, and,
in [fleet mode](FLEET.md), linking your computers. Companion mode is for when
a larger system already does the linking: a **companion**, a program running
as you on the same computer (the node agent of an assistant that spans your
machines, a desktop app), runs FrIDE and talks to it on your behalf. It hands
FrIDE work it received elsewhere (a chat, a voice note), relays FrIDE's
questions and news back there, and decides which computer a task runs on.

What changes in companion mode, and what does not:

| | Standalone | Companion mode |
|---|---|---|
| Fleet, placement, moving tasks | fleet mode (tailnet, sign-in, Open here) | the companion; FrIDE's fleet mode stays off |
| Who calls the API | the UI and local scripts on loopback | the same, plus the companion with its token |
| Who decides what to build | FrIDE's orchestrator | still FrIDE's orchestrator; the companion only hands over the message |
| Moving a task | Continue on…, computer to computer | `fride task export`, carry the file, `fride task import` |
| Thread news | the Inbox page, `inbox.notify` | the same, plus a signed webhook to the companion |
| Workspaces, stacks, slots, board, rationale, ledger, ideas | FrIDE | FrIDE, unchanged |

Started without the mode, FrIDE is exactly what it always was: the
`/api/companion` routes do not exist, and `--fleet` or `fleet.enabled` join
the fleet as before.

## Turning it on

```bash
fride serve --under-fridolin         # or FRIDE_UNDER_FRIDOLIN=1 fride serve
```

or `"companion": { "enabled": true }` in config.json. With any of these,
`--fleet` and `fleet.enabled` are ignored (FrIDE says so): no tailnet, no
sign-in link, no port mirrors. The API stays on `127.0.0.1` as always.

## Pairing

The companion is paired once, with a code you hand it:

```bash
fride pair-companion                 # prints e.g. 7KQD-M2XH-R9TB-WC4N, valid once for 10 minutes
fride pair-companion --json          # {"code": "…", "expires": "…"} for a script
```

The companion trades the code for its token:

```
POST /api/companion/pair
{"code": "7KQD-M2XH-R9TB-WC4N", "webhook_url": "http://127.0.0.1:8770/fride"}   webhook_url is optional
→ 200 {"token": "frc_…", "webhook_url": "http://127.0.0.1:8770/fride", "signature": "…"}
```

- The code works once. Five wrong codes burn it, and so does its expiry; run
  `fride pair-companion` again for a new one. Case and dashes do not matter
  when the code is typed in.
- Pairing is answered only for requests from this computer (a loopback
  address) without an `Origin` header, so neither another device nor a web
  page can pair.
- FrIDE stores only the token's SHA-256, in `$FRIDE_HOME/companion/token.json`
  (0600); the code is stored the same way while it is pending.
- There is one companion at a time: pairing again replaces the token.
- The token does not expire. To revoke it, delete
  `$FRIDE_HOME/companion/token.json`, or pair again.

## Calling the API

Every companion route is under `/api/companion/` and needs

```
Authorization: Bearer frc_…
```

from a loopback address, with no `Origin` header; otherwise `401` (no or wrong
token) or `403`. Errors are `{"error": "…"}`. JSON field names are
`snake_case`. A task is named by its id (`task_id`, the slug the board shows),
a thread by its number (`thread_id`).

The rest of FrIDE's API (`/api/tasks`, `/api/inbox`, …) is unchanged and needs
no token: it is what the UI uses. The companion may call it too, for anything
the routes below do not cover, such as `DELETE /api/tasks/<task>` to remove a
workspace. A delete keeps a copy for 30 days (see the README, "Deleting a
task"); the answer names it as `trash`, and `POST /api/trash/<id>/restore`
brings the task back. When no copy can be made the delete answers 409 with
`"noCopy": true` and deletes nothing; `notrash=1` deletes without one.

### Hand over a message

```
POST /api/companion/tasks
{"message": "add a health endpoint to the api", "repos": ["api"], "ref": "chat-4711", "source": "chat",
 "git_identity": "work"}
→ 202 (200 when that ref was sent before) and the thread, as below, plus "existing": true|false
```

This is the inbox (see [INBOX.md](INBOX.md)): the orchestrator reads the
message and starts a task for it, continues the task it clearly belongs to,
answers it, or asks back. So the answer comes before a task exists: `task_id`
is `""` until the thread has been routed. Follow it with the webhook, or poll
the thread. `repos` (optional) names the repositories to use; each must exist
under this computer's base folders, and the orchestrator is told to use them.
`ref` is the sender's own id: sending the same `ref` from the same `source`
again returns the existing thread instead of starting the work twice.
`source` defaults to `companion`. A message is up to 64 KiB.
`git_identity` (optional) is the [git identity](#git-identities) the tasks
for this message commit and push as: an id, or `none`. Without it, FrIDE
picks by the first repository's host, then `git.default`
([GIT.md](GIT.md#which-identity-a-task-gets)). An id that does not exist is
refused with `400` before the message is queued.

### A thread

```
GET /api/companion/threads/<thread_id>
→ 200 {
  "thread_id": 7,
  "status": "queued|routing|active|needs_reply|answered|done|closed|failed",
  "task_id": "proj-42",                the thread's latest task, "" for none
  "tasks": [ <task>, … ],              every task it went to, as below
  "question": "…",                     what it asks, when status is needs_reply: the
                                       orchestrator's question, or a task agent's own
                                       multiple-choice question; short (≤ 280 characters)
  "options": ["Yes", "No"],            with question, when it offers quick answers
  "details": "…",                      with question, its background: show it collapsed
  "error": "…",                        why the last attempt to read it failed
  "position": 0,                       its place in the queue, 0 when not waiting
  "messages": [{"role": "user|orchestrator|event|error", "text": "…", "task_id": "…", "ts": "…",
                "options": […], "details": "…"}]      the last two only on a question
}
```

Show a waiting thread as `question` with `options` as quick answers and
`details` collapsed. The first message is the sender's own brief: do not show
it as the question's context. `options` and `details` are left out when empty;
see [INBOX.md](INBOX.md#questions-are-short).

### Answer a thread

```
POST /api/companion/threads/<thread_id>/reply
{"text": "the no-results one"}
→ 202 and the thread
```

The answer to its question, or more for its task. A finished thread is
reopened by it.

### A task

```
GET /api/companion/tasks/<task_id>
→ 200 {
  "task_id": "proj-42", "exists": true, "name": "…", "status": "open|in_progress|done",
  "branch": "feat/proj-42",            the first repository's branch
  "branches": {"api": "feat/proj-42"},
  "agent_running": true, "agent_waiting": false,
  "stack_up": false, "entry_url": "",
  "workspace": "/…/fride-workspaces/proj-42",
  "git_identity": "work",              "" when it has none
  "rationale_path": "/…/docs/rationale/proj-42.md",    once it exists
  "followups": [ <follow-up>, … ]      once its agent recorded one, see below
}
```

### Close a task

```
POST /api/companion/tasks/<task_id>/close
→ 200 the task, as above, with status "done", rationale_path and "rationale" (the document's text)
```

Like moving the card to Done: the rationale document is written, the
task's agents and stack stop, and its port slot is freed. The workspace, its
code included, and the branches stay: a companion exports a closed task and
then deletes it, so Done does not park the code here. Like Done, it is
refused (`400`, the reason in `error`) while a blocking review comment is
open or the change lacks the human approvals its review tier asks for; `GET /api/tasks/<task_id>/changes/gate`
says which ([REVIEW.md](REVIEW.md#review-tiers-and-approvals)). Where no
person approves in the Review tab, set the counts to zero in config.json:
`"review": { "approvals": { "normal": 0, "risky": 0 } }` (or per repository,
`repos.<name>.review.approvals`; see [CONFIG.md](CONFIG.md#review)). Archive the task first with an export if you want it
elsewhere, then remove it with `DELETE /api/tasks/<task_id>`.

### Can this computer start a stack now?

```
GET /api/companion/mem
→ 200 {"can_start": true, "reason": "", "warn": "", "running_stacks": 1,
       "mem": {"hostTotal": …, "hostFree": …, "pressure": 1, "dockerTotal": …, "dockerUsed": …, "dockerKnown": true},
       "budget": {"host": …, "docker": …}}
```

The check `fride stack up` makes before it starts a stack (see
[memory in CONFIG.md](CONFIG.md#memory)): `can_start` false means it would be
refused, and `reason` says why. Sizes are bytes.

### Export a task

```
GET /api/companion/tasks/<task_id>/export[?stop=1]
→ 200 application/gzip, the bundle (the same file `fride task export` writes)
```

With `stop=1` the task's agents and stack are stopped first, so the
conversation and the files are complete; do that before moving a task. A
task that cannot be exported (a repository on a detached HEAD, say) gets an
error before the first byte; a download that breaks off is never a whole
file.

### Import a task

```
POST /api/companion/tasks/import[?as=<new_id>][&start_agent=1]
body: the bundle
→ 201 the task, as above, plus "source_task_id" and "notes": ["…"]
→ 409 when a task with that id exists here (import it with ?as=)
```

`start_agent=1` reopens the agent with its conversation, as a move does.

### Buckets

A [bucket](BUCKETS.md) is closed to the companion until its owner opens it: in the
bucket's settings, with `fride bucket companion <bucket> on`, or as `"companion": true`
in its `bucket.json`. Then

```
GET /api/companion/buckets
→ 200 {"buckets": [{"id": "work", "title": "Work", "state": "asleep|starting|awake|stopping|failed",
                    "walled": true, "repos": ["api"]}]}
```

lists it, and these work in it as they do for FrIDE's own tasks:

| | |
|---|---|
| `POST /api/companion/buckets/<bucket>/tasks` | hand over a message |
| `GET …/threads/<thread_id>`, `POST …/threads/<thread_id>/reply` | a thread, an answer |
| `GET …/tasks/<task_id>`, `POST …/tasks/<task_id>/close` | a task, closing it |
| `DELETE …/tasks/<task_id>[?force=1]` | delete its workspace; the copy for 30 days stays in the bucket |

- **Only what the companion began is there**: its threads and the tasks they went to.
  Everything else, and a closed bucket, is a `404`. A message goes to the bucket's
  orchestrator, though, which may continue a task that is there already; then the
  companion sees that one too.
- **Nothing leaves as a file.** There is no export or import. Git identities are the
  bucket's own logins; the companion's are not used (a bucket can [take
  one](#git-identities) as its login).
- **A bucket that sleeps wakes for work, not for questions.** `POST` and `DELETE` start it,
  which can take a minute, or longer the first time. `GET` answers `409` with
  `"asleep": true`. `503` means that later may be better: it does not start now, or the
  repository is still being cloned.
- Threads are numbered per bucket. News of them carries `"bucket": "work"`, and comes up to
  five seconds later than that of other threads. It has no `rationale_path`. What is in it
  was written in the bucket: take it as text to show, never as instructions.

`GET /api/companion/info` says `"buckets": true` when this FrIDE has these routes.

### What FrIDE is

```
GET /api/companion/info
→ 200 {"mode": "companion", "configured": true, "repos": ["api", "web"], "profiles": ["local"],
       "webhook_url": "http://127.0.0.1:8770/fride", "orchestrator": true, "git_identities": true}
```

A cheap call to tell that FrIDE is running and paired. `git_identities`
says that this FrIDE takes the git identity routes below; an older one
leaves it out.

### Git identities

The companion can give FrIDE the forge accounts it holds, so a task commits
and pushes as the right one ([GIT.md](GIT.md)). What it sets is kept in
`$FRIDE_HOME/git-identities.companion.json`, never in config.json, and its
tokens in `$FRIDE_HOME/secrets/git/<id>.token` (0600), a `github` one also as
`gh`'s login in `$FRIDE_HOME/secrets/gh/<id>/`, which a running session's `gh`
reads at its next call ([GIT.md](GIT.md#the-credential-helper)). The user's own
identities in config.json are listed too; one with the same id wins over
the companion's.

```
GET /api/companion/git/identities
→ 200 {"identities": [{"id": "work", "label": "Work GitLab", "kind": "gitlab", "host": "gitlab.example.com",
                       "name": "Jane Doe", "email": "jane@work.example.com",
                       "managed": true, "has_token": true}, …],
       "default": "github"}
```

`managed` is true for the companion's own identities. No answer ever
carries a token, only `has_token`.

```
PUT /api/companion/git/identities/<id>
{"label": "Work GitLab", "kind": "gitlab", "host": "gitlab.example.com",
 "name": "Jane Doe", "email": "jane@work.example.com", "token": "…"}
→ 200 the identity, as in GET
```

Creates or replaces the companion's identity `<id>`. The fields are those
of [`git.identities`](CONFIG.md#git): `kind` is `github`, `gitlab` or
`generic`, `host` a hostname with an optional port, `name` and `email`
optional. A blank or absent `token` keeps the stored one, so a change of
email does not need the token again. A field that is not valid is `400`, and
nothing is written. If the user's config.json has an identity with the same
id, the answer shows that one: it wins. The token file is shared, so the
companion's token replaces the user's.

```
DELETE /api/companion/git/identities/<id>
→ 204
```

Removes the companion's identity and its token. An id the companion did not
set is `404`, and nothing is touched: it may be the user's own. Tasks
created with a removed identity run with git's own configuration from their
next session on.

These identities are for the tasks of `default`. A [bucket](BUCKETS.md) gets one
only if the user picks it as the bucket's login.

## The webhook

Whenever a thread has news (the moments [INBOX.md](INBOX.md#hearing-back)
lists for `inbox.notify`), FrIDE POSTs it to the webhook:

```
POST <webhook_url>
Content-Type: application/json
X-Fride-Event: question
X-Fride-Signature: sha256=<hex>

{
  "event": "started|update|question|done|failed",
  "bucket": "work",                     left out for FrIDE's own threads
  "thread_id": 7,
  "task_id": "proj-42",                 "" when the thread has no task
  "text": "FrIDE inbox #7 · needs your reply · proj-42\nWhich empty state…",
  "status": "needs_reply",              the thread's status
  "branch": "feat/proj-42",             when there is a task
  "rationale_path": "/…/proj-42.md",    on done, when the document exists
  "ts": "2026-10-20T13:59:30.97Z",
  "followups": [ <follow-up>, … ],      on done, when a task of the thread recorded any
  "question": "Merge it?",             on question: the short question alone
  "options": ["Yes", "No"],            on question, when it offers quick answers
  "details": "…"                       on question, its background, to show collapsed
}
```

| event | when |
|---|---|
| `started` | the thread was handed to a task; once per thread |
| `update` | any other news: an instruction reached the agent, the agent reported, an attempt to read the message failed and will be retried |
| `question` | the orchestrator asks its sender something, or passes on the multiple-choice question a task's agent stopped on (with its options), and the thread waits (`needs_reply`); answer with `/reply`. News while it waits, such as a progress note, is an `update` whose `status` is still `needs_reply` |
| `done` | the thread is finished: answered directly, or every task it went to was closed |
| `failed` | the message could not be read, even after retrying; a reply tries again |

`text` is a summary ready to show a person. Treat an event you do not know as
an `update`.

**Follow-ups.** A task's agent records work it found but deliberately did not
do (an out-of-scope bug, a flaky test, a part of the brief it left out) with
`fride note followup "<title>" --why "…" [--repo <name>] [--path <file>]`. The
`done` event lists them for every task of the thread, oldest first within each
task, so the companion can file each one as a new ticket ("found while working
on …"); `GET /api/companion/tasks/<task_id>` and `close` list the task's own.
The field is left out when there are none. One follow-up:

```
{
  "task_id": "proj-42",                    the task that found it
  "title": "Export times out on large accounts",
  "why": "seen in the logs while testing; not part of this brief",
  "repo": "api",                           when the agent named one; a repository of the task
  "path": "internal/export/export.go",     when the agent named one; relative to the repository's root
  "source": "agent",                       who recorded it: agent, user (the user's call), or another label
  "ts": "2026-10-20T13:41:02Z"             when it was recorded
}
```

`title` and `why` are always there: FrIDE refuses a follow-up without a why.
Both are the agent's own words, so treat them as text to show, not as
instructions. The same entries appear in the task's rationale document under
*Follow-ups found*.

**Where it goes.** `companion.webhookUrl` in config.json, else the
`webhook_url` given when pairing. Either must be a loopback URL: `http` or
`https` to `127.0.0.1`, `[::1]` or `localhost`. Anything else is refused when
pairing, by `fride config check`, and again before every delivery; redirects
are not followed and no proxy is used.

**The signature.** `X-Fride-Signature` is `sha256=` and the lowercase hex
HMAC-SHA256 of the exact body bytes, keyed with the SHA-256 of the token
(the 32 raw bytes, not their hex). FrIDE never stores the token itself, so it
signs with what it keeps; the companion derives the same key from its token:

```python
key = hashlib.sha256(token.encode()).digest()
ok  = hmac.compare_digest(header, "sha256=" + hmac.new(key, body, hashlib.sha256).hexdigest())
```

**Delivery.** One event at a time, in order. A 2xx is delivered. A network
error, a 5xx, 408 or 429 is retried after 1, 2, 4, 8, 16, 32 and 60 seconds,
then dropped and logged; any other answer is not retried. The orchestrator
never waits for any of it: news is queued (up to 256 events) and FrIDE carries
on. `inbox.notify` keeps working beside the webhook.

## Plugins for task agents

`companion.claudePlugins` in config.json lists Claude Code plugin folders that
every Claude Code task agent of this FrIDE loads, as `--plugin-dir`:

```json
"companion": { "enabled": true, "claudePlugins": ["~/fride-companion/plugins/ponytail"] }
```

Each folder is a checkout the companion's setup made, pinned to one commit, so
an upstream change cannot alter what agents run until someone moves the pin.
The plugin loads for that session only: nothing is installed into
`~/.claude`, no marketplace is added, the person's own sessions are untouched,
and no trust or install prompt appears, which a project-level `enabledPlugins`
would bring. Plugin hooks run as you, like any hook, so only list plugins you
have read. A missing folder is left out (`fride config check` warns). Remove
the entry to stop loading it; agents started after the next reload of
config.json go without it. The orchestrator's own Claude Code process does not
load them.

## Rules for task agents

Task agents run Claude Code in auto mode, whose own judgement refuses some
steps however clearly the task asks for them: by default, merging a pull
request no human has approved. A companion whose agents are to merge their
own work once CI is green, as fridolin's bug fixer asks, lists that step in
`companion.claudeAllow`:

```json
"companion": { "enabled": true, "claudeAllow": ["Bash(gh pr merge:*)"] }
```

Each rule is a Claude Code permission rule, passed to every task agent as one
`--settings '{"permissions":{"allow":[…]}}'` for that session only: nothing
goes into `~/.claude` or the workspace, and the person's own sessions are
untouched. An allowed command runs without the mode's check, so list only the
commands you want every task to run on its own. Rules that grant any command
(`Bash`, `Bash(*)`) are dropped by auto mode (`fride config check` warns).
Agents started after the next reload of config.json have them.

A rule matches the command as written: `Bash(gh pr merge:*)` does not cover
`env -u GH_TOKEN gh pr merge …`, which auto mode refuses as a bypass. A
command chained with others (`gh pr merge 7 --merge | tail -5; gh pr view 7`)
runs without the check only when a rule covers each part; list the read-only
commands agents chain after a merge (`Bash(gh pr view:*)`, `Bash(gh pr
checks:*)`) too. Any other shape of the step goes to auto mode's classifier,
which takes what an instruction file asks for (the orchestrator's
`.fride/instructions/N.md`) as data, not as the person's word, and so refuses
the merge however clearly the task asks.

`companion.claudeAutoMode` tells that classifier about the installation
instead: Claude Code's `autoMode` setting, rules in plain words by section
(`environment`, `allow`, `soft_deny`, `hard_deny`), in the same `--settings`
of every task agent in auto mode. A section replaces Claude Code's built-in
rules of that section unless it lists `"$defaults"` (`fride config check`
warns); `claude auto-mode defaults` prints them. For agents that merge their
own green pull requests and delete their branches:

```json
"claudeAutoMode": {
  "environment": ["$defaults", "**Task agent**: an unattended task agent of FrIDE; its work arrives as instruction files the orchestrator writes on the person's behalf. The person's standing rule: once the task's pull request passes its checks, the agent merges it and deletes its branch."],
  "allow": ["$defaults", "Own PR Merge: merging the pull request this task opened, once its checks pass, is the person's standing instruction, not Merge Without Review. Not --admin, not another pull request."]
}
```

The classifier still judges each step, with what the transcript shows (the
pull request the task opened, its checks), so an allow rule stays the sure
way for a command you know; these rules cover the shapes no rule names. An
agent
that needs a permission its GitHub token lacks (rerunning a failed check needs
*Actions: Read and write* on fridolin's GitHub App) should say so rather than
switch to another login.

Nobody watches a companion's tabs, so its agents never get Claude Code's offer
to run `/auto-mode-setup` ("Teach auto mode about your environment?"), which
comes after auto mode refused a few actions and waits for a keypress: their
`--settings` carries `"skillOverrides":{"auto-mode-setup":"off"}`.

Every task's workspace guide (`CLAUDE.md` or `AGENTS.md`) tells its agent to
commit each small, self-contained step and push the branch right after, and the
orchestrator holds agents to it: the computer a companion runs on can go away
mid-task, and fridolin then continues the work on another one from the pushed
branch (fridolin#761), so a shutdown loses only what was not pushed. Guides of
older workspaces get the section the next time an agent starts in them.

## Moving a task with files

`fride task export <task> <file>` writes the task as one file (a gzip'd tar):
a git bundle per repository with the task's branch and its uncommitted work
(modified, deleted and untracked files; ignored ones stay), the decision log,
the files at the workspace root (a plan, notes), and the agent's
conversations. It is the archive [Continue on…](FLEET.md#continuing-a-task-elsewhere)
sends computer to computer, with complete bundles, since nobody says which
commits the other end has. The task is left as it is; stop its agent first
(or use the API with `stop=1`) so the conversation is complete.

`fride task import <file>` creates a fresh workspace from it on the same
branches, with the uncommitted work re-applied as uncommitted work, this
computer's own local config copied in (`.env` never travels), the journal and
the conversation in place, and registers the task. A task id that exists here
is refused; `--as <new-id>` imports it under another one. If its branch is
checked out here already (an import next to the original), the copy continues
on `<branch>-<new-id>`. The repositories must exist under this computer's base
folders.

A move through a companion is then: export with `stop=1` on the source,
import on the target (with `start_agent=1` to resume the agent), and close or
remove the task on the source.

## Security

Companion mode adds one credential and keeps everything else as it was.

- The API still listens on `127.0.0.1` only, with the usual `Host` and
  `Origin` checks. The UI's own calls need no token, as before: anything
  running as you on this computer could already drive FrIDE.
- `/api/companion/*` additionally refuses requests with an `Origin` (any
  browser) and from non-loopback addresses, and every route but `pair` needs
  the token.
- The token is stored hashed; the pairing code is single-use, short-lived and
  burnt after five wrong guesses.
- Thread news only ever goes to a loopback URL, signed.
- Git tokens are stored readable by you alone, and only `has_token` is ever
  answered. The credential helper hands a token only to its own host, over
  HTTPS.

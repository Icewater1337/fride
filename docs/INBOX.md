# The inbox: messages from outside

The inbox is how work reaches FrIDE when you are not at the board. Anything
that can run a command or make a local HTTP request can hand the orchestrator a
message: a script, a chat bridge, an assistant that relays your voice notes.
The orchestrator reads it and does one of four things:

- **continues a task**: the message clearly belongs to an existing task (it
  names the task, its ticket or its branch), so it is typed into that task's
  agent, after resuming the agent if none is running;
- **starts a task**: the message describes new work, so a task is created and
  the request becomes its agent's first instruction;
- **answers**: the message is a question the board, the code or a task's
  git state answers (each worktree's branch, last commit, upstream, unpushed
  commits and uncommitted files are given to it, so "is it pushed?" needs no
  agent);
- **asks back**: it cannot tell which task is meant, or what is wanted. It
  never guesses a task: an instruction typed into the wrong agent costs more
  than a question.

Each message is a **thread**. The thread keeps the answer and what was done.
A message that went to a task is handed over, and that is all: the instruction
is typed into the task's agent, and nobody looks at the task for the thread
again.

Sent with `--follow`, the thread also **follows** the tasks it went to: when
an agent finishes, stops on a question or gets stuck, the orchestrator reports
it there, tells a hung agent to go on, and FrIDE types what is wrong with the
task's pull request into its agent. That happens in chat mode too. There the
orchestrator still nudges an agent that sits idle short of its brief (resend a
brief that never arrived, commit and push, open the pull request despite
failures the base has too) and reports it, within the same limit on sends
as orchestrate mode; anything else it only *proposes* and waits for a reply. Following acts on a task while nobody watches it, so it is
asked for per message and never assumed: a relay whose sender waits for the
outcome asks for it, a script that only hands work over does not.

## Sending a message

```bash
fride in "fix the empty state of the search page in the frontend"
fride in --from chat --ref msg-4711 "the search task should also cover the mobile layout"
some-tool | fride in --from voice -          # the message on standard input
fride in "…" --wait                          # wait for the answer and print it
fride in "…" --follow                        # and report on its task from then on
```

- `--follow` has the thread follow the tasks it goes to (above). Without it
  the thread ends as `handed_over` once it went to a task.

- `--from` labels where the message came from. It is shown in the thread and
  told to the orchestrator. The default is `cli`.
- `--ref` is the sender's own id for the message. Sending the same ref from the
  same source again returns the existing thread instead of starting the work
  twice, so a relay can safely retry after a timeout.
- `--json` prints the thread as JSON, for scripts.

Over HTTP, on the computer running `fride serve`:

```
POST /api/inbox              {"text": "…", "source": "chat", "ref": "msg-4711", "follow": true}
                             → 202 and the thread (200 if that ref was already sent)
GET  /api/inbox              every thread, newest first
GET  /api/inbox/<id>         one thread with its messages
POST /api/inbox/<id>/reply   {"text": "…"}   ("follow": true: follow its tasks from now on)
POST /api/inbox/<id>/close   stop following it; its tasks are left alone
```

A message is up to 64 KiB. Send the instruction or a relevant excerpt, not a
whole transcript.

## Following a thread

```bash
fride in ls                  # every thread and its state
fride in status 7            # what came of #7 so far
fride in reply 7 "use the backend repo"
fride in reply 7 --follow "tell me when it is pushed"   # follow its task from now on
fride in close 7
```

A thread is `queued` until the orchestrator reads it, then `routing` while it
does. After that it is `active` (following one or more tasks), `handed_over`
(it went to a task, and was not asked to follow it), `needs_reply` (it asked
something), or `answered` (nothing to follow). It is `done` once
every task it went to has been closed, `closed` when you stop following it, and
`failed` when it could not be read after three attempts. A reply reopens any
of these.

The UI's **Inbox** shows the same threads. Writing there with no thread
selected sends a new message with the source `ui`, the way a relay would;
**Follow the task** beside Send is `--follow`.

## Hearing back

A thread is only useful to someone who reads it. Set `inbox.notify` in
config.json to a command, and FrIDE runs it whenever a thread has news: the
orchestrator's answer, what it did, an instruction reaching its agent, the
task finishing or stopping on a question. The command gets a summary ready to
forward in `FRIDE_TEXT`, the thread's number, status, source and ref in
`FRIDE_THREAD`, `FRIDE_STATUS`, `FRIDE_SOURCE` and `FRIDE_REF`, and all of it
as JSON on stdin. See [inbox in CONFIG.md](CONFIG.md#inbox).

Only a thread that follows its tasks has news after its first answer. In
[companion mode](COMPANION.md) every thread follows, and the same news also goes to the companion's
webhook, as signed JSON with an event (`started`, `update`, `question`,
`done`, `failed`), and the companion follows and answers threads through
`/api/companion/threads/<id>`, and a companion reply never hands a thread over.

A thread stored by a build from before following was asked for has no `follow`
setting: on load, an `active` one or one from the companion keeps following (as
every thread did then); any other is handed over unless you reply with
`--follow`. An explicit `follow: false` is never changed.

A relay that took the message in from a chat can use the thread number to post
the summary back into that chat, and to send the answer to a question there
back with `fride in reply`.

## Questions are short

The sender is asked only what is really theirs to decide: something
irreversible or destructive, money, other people, secrets, or a matter of
taste the brief leaves open. What follows from the brief or earlier
instructions (open or merge a green pull request it asks for, rerun a flaky
job, merge the base in, resume a stalled agent) is done and reported, not
asked.

A question is a message whose `text` is the question alone, one or two
short sentences, at most 280 characters: FrIDE moves anything longer into its
details, keeping the last sentence that asks something as the question. It
may also carry:

```
"options": ["Yes", "No"]     quick answers, at most 6; any other reply works too
"details": "…"               the background, to show collapsed; never the brief
```

Both are left out when empty, so a reader that knows only `text` still shows
a readable question. The UI shows the options as buttons that fill the reply
box and the details folded away; `FRIDE_TEXT` and the webhook's `text` carry
the question and its options (`→ Yes · No`), not the details, which are in
the note's JSON (`messages[].details`).

## How it behaves

- **Messages queue.** One arriving while the orchestrator is busy waits its
  turn instead of being refused, and the queue survives a restart.
- **A failing orchestrator is retried.** If a turn fails (not signed in, no
  network), the message is put back and offered again after the usual
  backoff, three times in all.
- **Instructions wait for the agent.** A new or resumed agent is still
  starting when the orchestrator decides what to tell it. So the instruction
  is held and typed in once the agent is at its prompt, however long the
  agent stays busy. Another instruction for the same task meanwhile joins it,
  in order, instead of overtaking it. Only an agent that is not running at
  all is given up on, after ten minutes, and the sender is told.
- **An agent stopped on an API error is told to continue.** Claude Code ends
  a turn cut off by an API error ("The response stopped arriving") at its
  prompt, where it would sit idle. The orchestrator types "continue" for it,
  in any mode, up to three times with a growing pause, and tells the sender
  once; if it keeps failing, it says so and leaves it to them.
- **A usage limit is waited out.** When the error is a usage limit whose
  message says when it resets ("5-hour limit reached ∙ resets 3pm", with or
  without a date or a time zone), repeating it cannot help. The orchestrator
  tells the sender once that the agent is paused until two minutes after the
  reset, then types "continue" for it, and the wait does not count toward the
  three tries. Right before typing it looks again, and types only if the
  agent is still at its prompt on that same error. A later reading of the
  reset only moves the pause later. A limit whose reset it cannot read, or
  one already past, is handled like any other API error.
- **Long work sends progress notes.** When a thread's agent has been working
  for 15 minutes with no news in the thread, the sender gets a short note:
  what the agent last said, and how long ago. An agent whose conversation has
  not moved for 20 minutes is stalled. The orchestrator looks at a stall
  first: a task whose work is done is closed and reported done, a hung agent
  is told once to finish or say what it is stuck on. The sender is told it may
  be stuck once per stall, after that look, and again only if it moves and
  stalls anew.
- **An agent's question reaches the thread.** When an agent stops on Claude
  Code's multiple-choice question (AskUserQuestion), the question is passed on
  to the threads following its task, once, as a short question with its
  options' labels as quick answers and the whole of it, word for word with
  the options' descriptions, in its details; the thread waits on its sender
  (`needs_reply`). The reply is the
  answer. If the question is answered in FrIDE instead, the thread is told
  that no reply is needed and goes back to following.
- **Questions are answered as messages.** An answer to Claude Code's
  multiple-choice question (AskUserQuestion) is not typed at the dialog,
  whose Enter would pick the highlighted option. The dialog is closed with
  Esc and the answer typed at the prompt, with everything the sender said.
  A permission dialog is still answered only in the task's own tab.
- **A folder Claude Code does not trust stops a new agent.** Claude Code
  asks once per folder whether to trust it, with "No, exit" preselected, so
  typing an instruction there would end the session. The orchestrator types
  nothing at that question and tells the sender instead. Trust the workspace
  folder once (run `claude` in it and choose "Yes, I trust this folder"),
  which covers every task below it; `fride doctor` checks it.
- **Sends are rate-limited.** An inbox message gets the same limits as the
  orchestrator's own nudges, because nobody is watching.

## Security

The inbox is served only on `127.0.0.1`, beside the orchestrator's own routes,
and never on the fleet listener: a message starts work on the computer that
reads it. Like the rest of the API there is no authentication, so anything
running as you on this computer can send one. Whatever you connect to it, such
as a bridge from a chat app or a voice recorder, decides who gets to start work
here, so filter at that end.

# Buckets

A bucket is the level above workspaces: "private", "work", whatever you keep
apart. Every task belongs to one. A bucket has an environment of its own, in
which all its tasks run, with its own repositories, its own commit identity
and its own logins. What separates is the bucket, not the workspace: tasks of
one bucket can see each other, tasks of two buckets cannot.

Without another bucket, FrIDE is what it was: everything is in the bucket
`default`, which is this FrIDE itself. Updating moves and converts nothing.

## How it works

```
browser ── FrIDE (the front, and the bucket "default")
             ├── engine of "private"   its workspaces, agents, stacks
             └── engine of "work"      its workspaces, agents, stacks
```

`fride serve` shows one window over all buckets. For every bucket beside
`default` it starts an **engine**, a FrIDE of that bucket alone. The front
opens every connection; an engine never calls the front. It proves itself to
an engine with a random key that is new at every start, and takes what an
engine answers as data: nothing of it runs in your browser.

A bucket sleeps until it is used. Its tasks stay on the board as they were
last seen, marked *asleep*, and opening one starts the bucket. It goes back to
sleep after half an hour in which no agent worked, no stack ran and nobody was
at one of its tasks (`idle_stop_minutes`; 0 never).

## Making one

The bucket menu at the top of the window has *New bucket*; `fride bucket new`
asks the same in a terminal. Nothing is made before the check at the end, and
cancelling leaves nothing behind.

1. **Name and colour.**
2. **Its wall.** A virtual machine of its own. Where this computer cannot run
   one, FrIDE says what is missing and which command mends it. A bucket without
   a wall is only made when you choose that.
3. **Git login**, at GitHub, GitLab or another server, theirs or your own:
   - *Sign in with GitHub or GitLab*: FrIDE shows a short code, you confirm it
     on the server's page. This needs `gh` or `glab` on this computer; your own
     logins in them are neither read nor changed. The login reaches everything
     the account does.
   - *Access token*: you make one on the server's page and paste it. It can be
     limited to some repositories.
   - *Not now*: the bucket works, and cannot push.
4. **Commit identity.** Filled in from the account, for you to confirm. It is
   never empty and never taken from this computer's git settings.
5. **Repositories**, from those the login sees, or by address. They are cloned
   into the bucket. SSH addresses become HTTPS ones, as there is no SSH key.
6. **The check** reads each repository and says whether the login may push.

More logins, each with a commit identity of its own, are added in the bucket's
settings. [GIT.md](GIT.md#logins-of-buckets) says how they are kept and renewed.

## Moving tasks out of `default`

*Move to bucket…* on a task, or *Move tasks…* on the Buckets page for several.
FrIDE stops the task's agent and stack and copies it over. In the bucket the
commit and the uncommitted work of each repository are compared with what is
here. Only then does the task go from here, and a copy stays in *Recently
deleted* for 30 days. If anything differs, it stays here.

- Repositories the bucket lacks are added to it, if you agree.
- Ignored files, such as `.env`, and secrets do not go along. They are removed
  with the old workspace, and are not in its copy either.
- The Review tab's record of who wrote which line goes only with the
  conversation: it holds every line an agent wrote, those in ignored files too.
- The agent's conversation comes along if you say so: it can hold anything that
  was read or said here.

Tasks do not move from one bucket to another, nor back to `default`.

## Deleting one

It asks for the bucket's name. The bucket stops and waits 30 days under
*Deleted buckets*, with its tasks and its virtual machine, but without its
logins: those FrIDE forgets at once and ends at the server where it can. After
that, or with *Delete for good*, the machine is removed too.

`default` cannot be deleted, only renamed.

## What separates

| `runs_in` | |
|---|---|
| `sbx` | A virtual machine of [Docker Sandboxes](https://docs.docker.com/ai/sandboxes/), one per bucket. This is the wall, described below. |
| `here` | A process on this computer. **No wall**: an agent in it can read your files and those of other buckets, as every agent in `default` can. For trying buckets out and for tests; it is never chosen for you, and FrIDE marks it *not isolated*. |

`default` has no wall either.

### The sandbox

All workspaces of the bucket are in the same machine and share its files,
ports and logins. From in there:

- **Files.** No folder of this computer is mounted. Clones, workspaces and
  conversations are on the machine's own disk.
- **Network.** Everything leaves through the sandbox's proxy, which lets
  through the hosts of the bucket's logins and repositories, the ones you name
  in `network`, and those every bucket gets: the services of Claude and OpenAI,
  and the registries of Go, npm, PyPI and Docker Hub. No port of this computer
  is among them: not the front's, not another bucket's, not your database's.
  Nor can one be named in `network`.
- **Git logins.** The token stays outside. In the bucket there is a
  placeholder, and the proxy puts the token into requests to that login's
  server. An agent can use the login, for as long as it runs there, but cannot
  copy the token.
- **The front.** It reaches the engine through one port on 127.0.0.1, with its
  key. There is no way back.

Changes to a bucket's hosts and logins hold at once, for a running one too. If
something you take away cannot be closed, FrIDE stops the bucket and says so.

What it does not do: an agent may send what it can read to a host the bucket
may reach. Keep `network` short, and give a login no more rights than it needs.

FrIDE checks the following before each start, and says which command mends what
is missing. They are settings for all your sandboxes, so it never changes them
itself:

| | |
|---|---|
| Docker Sandboxes 0.50 or newer, running, signed in to Docker | `brew install docker/tap/sbx`, `sbx daemon start`, `sbx login` |
| The rule for all sandboxes denies everything | `sbx policy init deny-all` |
| Sandboxes do not get your SSH keys, browser or clipboard | `sbx settings set ssh.agentForwardingEnabled false`, the same for `browser.enabled`, `clipboard.imagePaste` and, where it exists, `claude.chrome` |
| No MCP server is registered: every sandbox could use it, whatever its rules say | `sbx mcp ls` |

Logins that Docker Sandboxes holds for *all* sandboxes (`sbx secret ls -g`)
would be added to a bucket's requests too. The bucket then does not reach
that host, and does not start if it is one of its own.

**`sbx rm` and `sbx prune` delete a bucket's work.** `prune` removes every
sandbox that is not running, and a sleeping bucket's is not. Its name starts
with `fride-bucket-`. FrIDE does not quietly make a new one: it says that the
machine is gone.

A machine takes memory as it needs it, up to `memory_mb` (8192 unless set), and
starts only when 2 GB are free. The limit is set when the machine is made.

FrIDE itself runs in there as a Linux program of the same version. A release
fetches it once from its own release and checks it against `SHA256SUMS`. If you
build FrIDE yourself, build that one too, beside the binary; the error says how.

### Panels

A [panel](PANELS.md) of one bucket reaches that bucket and no other.

## Files

Everything is in `$FRIDE_HOME/buckets/`, the one folder that buckets add:

```
buckets/<id>/bucket.json     the settings
buckets/<id>/state.json      whether it is awake
buckets/<id>/board.json      its tasks as last seen, shown while it sleeps
buckets/<id>/engine.log
buckets/<id>/vault.json      its logins' tokens, encrypted; the key is in the keychain
buckets/.engine/             FrIDE for the virtual machines
buckets/.trash/              deleted buckets
buckets/<id>/home/           the engine's own FRIDE_HOME       (runs_in "here")
buckets/<id>/repos/          its clones                        (runs_in "here")
buckets/<id>/workspaces/     its tasks                         (runs_in "here")
```

`bucket.json`:

```json
{
  "id": "work",
  "title": "Work",
  "color": "blue",
  "runs_in": "sbx",
  "repos": ["https://git.example.com/shop/backend.git"],
  "commit": { "name": "Jane Doe", "email": "jane@work.example.com" },
  "network": ["*.example.com", "files.example.org:8443"],
  "memory_mb": 8192,
  "idle_stop_minutes": 30
}
```

`commit` is who the bucket's commits are by. It is required, and there is no
fallback: never this computer's git settings, never another bucket's.

On Linux without a keychain the key is the file `buckets/.key`, readable by you
alone. `buckets/.key-id` says which key it is, so keep it with the folder when
you move that.

An older FrIDE ignores the folder and starts as before.

## Commands

They talk to the running `fride serve`.

| | |
|---|---|
| `fride bucket` | the buckets, what they need from you, and the deleted ones |
| `fride bucket new [<name>]` | make one; `--help` lists the flags that answer its questions beforehand |
| `fride bucket start`, `stop <bucket>` | wake it, put it to sleep |
| `fride bucket sign-in <bucket> [<login>]` | sign in again; with `--add` at another server |
| `fride bucket delete <bucket>`, `restore <deleted>` | |
| `fride task new --bucket <bucket> <name> [<repo>…]` | a task in it |
| `fride task move <task> @<bucket> [--conversation] [--add-repos]` | |

## API

A task's address is `""` for this FrIDE, the name of a [computer](FLEET.md),
or `@<id>` for a bucket. It goes wherever the API takes a computer:
`/api/node/@work/tasks`, `/ws/term?node=@work&id=…`.

| | |
|---|---|
| `GET /api/buckets` | all buckets, with their state |
| `POST /api/buckets` | create one from its settings; `signins` names, per identity, the sign-in to take its login from. `?check=1` only says whether it could be made |
| `GET`, `PATCH /api/buckets/<id>` | read it, change the fields named |
| `DELETE /api/buckets/<id>?confirm=<name>` | delete it; a copy stays 30 days |
| `POST /api/buckets/<id>/start`, `/stop` | wake it, put it to sleep; `start?new=1` makes a new machine for one whose own is gone |
| `PUT`, `DELETE /api/buckets/<id>/logins/<login>` | take over a sign-in (`{"signin", "identity"}`), remove the login |
| `POST …/logins/<login>/check`, `GET …/repos`, `POST …/try` | does the server take it, what does it see, may it push (`{"repo"}`) |
| `GET /api/deleted-buckets`, `POST …/<entry>/restore`, `DELETE …/<entry>` | the trash |
| `GET /api/places` | where a bucket can run here, and what is missing for it |
| `POST /api/signin` | start a sign-in: `{"kind", "host"}`, with `token` for an access token |
| `GET`, `DELETE /api/signin/<id>` | where it stands (`state`, `code`, `url`, `account`), cancel it |
| `POST /api/tasks/<task>/move` | `{"to": "@work", "check": true}` says what a move would do; without `check` it moves |

No answer holds a token.

A request to a bucket that sleeps is answered 409 and does not wake it.

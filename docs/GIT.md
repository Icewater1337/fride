# Git identities

You may work on more than one forge: GitHub for your own projects, a
self-hosted GitLab for work. Each wants its own token, and its commits under
its own name and email. A **git identity** is one such account. A task is
created with one, and everything the task does with git uses it: its agent
and shell sessions, and FrIDE's own git calls for it.

## Defining identities

In config.json ([reference](CONFIG.md#git)):

```json
"git": {
  "identities": [
    { "id": "github", "label": "GitHub", "kind": "github", "host": "github.com",
      "name": "Jane Doe", "email": "jane@example.com" },
    { "id": "work", "label": "Work GitLab", "kind": "gitlab", "host": "gitlab.example.com",
      "name": "Jane Doe", "email": "jane@work.example.com" }
  ],
  "default": "github"
}
```

A companion program ([COMPANION.md](COMPANION.md#git-identities)) can add
identities of its own. They are kept in
`$FRIDE_HOME/git-identities.companion.json`, never in config.json, and are
listed next to yours, marked as the companion's. If both have an identity
with the same `id`, yours wins.

`fride git ls` lists them all, with whether a token is set.

## Tokens

The token never goes into config.json. It lives in
`$FRIDE_HOME/secrets/git/<id>.token`, readable by you alone (0600, in a 0700
folder). Set it in one of three ways:

```bash
fride git token set work            # typed without echo, or piped in from a password manager
fride git token rm work
```

- in the UI: **Settings → Git identities**, a password field per identity;
- through the companion API.

No log, API answer, task record, command line or URL carries a token. The UI
and the API only say whether one is set.

FrIDE also reads a task's pull request with the task's identity, to show its
CI and reviews and tell the agent what is wrong with it. For that the token
needs read access to pull requests, checks, commit statuses and Actions
(GitHub), or `read_api` (GitLab). See
[pullRequests](CONFIG.md#pullrequests).

## Which identity a task gets

When a task is created, the identity can be chosen: the **Git identity**
select in the New task dialog, `fride task new … --git-identity <id>`,
`gitIdentity` in `POST /api/tasks`, the orchestrator's `create_task`, or
`git_identity` on a message to the companion API. `none` means no identity.

When none is chosen:

1. the identity whose `host` is the host of the first repository's `origin`
   (`https://gitlab.example.com/group/api.git` or
   `git@gitlab.example.com:group/api.git`; for an ssh remote only the
   hostname counts);
2. else `git.default`;
3. else none, and the task runs with git's own configuration, as every task
   did before identities existed.

The task keeps the choice. The task header shows it; click it to switch,
or run `fride task git-identity <task> <id|none>`. A switch applies to
sessions started afterwards. A running one keeps the environment it was
started with.

## What an identity does in its task

Every agent and shell session of the task, and FrIDE's own git calls for it
(the fetch when the workspace is created, the commits of a review split,
`fride rationale --commit`), run with these environment variables. No
repository config file is changed, so another task, or your own terminal,
is not affected.

| | |
|---|---|
| `GIT_AUTHOR_NAME`, `GIT_COMMITTER_NAME` | `name`, when set |
| `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_EMAIL` | `email`, when set |
| `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_n`, `GIT_CONFIG_VALUE_n` | `credential.https://<host>.helper`, first empty, then `!fride git credential --home <FRIDE_HOME> <id>` |
| `GH_CONFIG_DIR`, with `GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN` and `GITHUB_ENTERPRISE_TOKEN` empty, and `GH_HOST` for a host other than github.com | kind `github`, for `gh` (see below) |
| `GITLAB_TOKEN`, `GITLAB_HOST` | kind `gitlab`, for `glab` |
| `FRIDE_GIT_IDENTITY` | the identity's id |

The empty helper comes first because git asks every helper configured for
a host, in order, and an empty one clears the list collected so far. These
entries are read after all config files, so for this host the helper you
configured yourself (a keychain holding another account) is not asked.
Every other host keeps it. Entries `GIT_CONFIG_COUNT` already had when FrIDE
started stay, and the identity's come after them.

## The credential helper

`fride git credential <id> get` speaks git's credential protocol
(gitcredentials(7)). It answers only a request for `https` and the
identity's own host, so a token never goes to another server, whatever a
remote or a redirect names. It gives:

| kind | username | password |
|---|---|---|
| `github` | `x-access-token` | the token |
| `gitlab` | `oauth2` | the token |
| `generic` | `git` | the token |

It ignores `store` and `erase`: the token is FrIDE's, and a failed push is
no reason to forget it. Without a token it answers nothing and says on
stderr how to set one, which git shows. It reads the token when git asks,
so a token set while a session runs is used by that session's next push.

`gh` never asks git's helper. So a `github` identity's token is also `gh`'s
login: `<FRIDE_HOME>/secrets/gh/<id>/` (0700), with `hosts.yml` (0600)
holding the token for the identity's host, rewritten whole each time the
token is set (`fride git token set`, the API, the companion) and removed
with it. A session gets the folder as `GH_CONFIG_DIR`, and `gh` reads it at
every call, so a token set while a session runs is used by its next `gh`
call too. That matters for a companion's token, which lasts an hour while an
agent may work for longer. A token stored by an older FrIDE has no login
until it is set again; until then a session gets it as `GH_TOKEN` (and
`GH_ENTERPRISE_TOKEN` for another host), read once when the session starts.
`glab` reads `GITLAB_TOKEN` when the session starts.

The helper reads the FrIDE home it was given (`--home`), not
`$FRIDE_HOME`, so it answers for the FrIDE that started the task whatever an
agent's shell sets later.

## Logins of buckets

A [bucket](BUCKETS.md) has identities of its own, made with it or in its
settings. What is above holds for them inside the bucket. This is different:

- **There is no way around them.** Where no identity fits, the bucket's commit
  identity signs the commit and nothing is pushed. This computer's git
  settings, its `gh` and `glab` logins, and other buckets' are never used.
- **The token is kept by the FrIDE you look at**, encrypted, with the key in the
  keychain. A bucket in a virtual machine never gets it: requests to the login's
  server get it on their way out.
- **You can sign in directly**, without making a token.

| Server | Direct sign-in |
|---|---|
| github.com and GitHub Enterprise | needs `gh` here (`brew install gh`) |
| gitlab.com, and your own GitLab from 19.7 | needs `glab` 1.136 or newer here (`brew install glab`) |
| your own GitLab, 17.9 to 19.6 | the same, and the ID of an application you add there once. FrIDE shows the page, the name and the scopes |
| an older GitLab, or another git server | not possible; use an access token |

A direct login reaches every repository of the account. To give a bucket less,
use a fine-grained access token on GitHub, or a project token on GitLab.

For an access token tick `repo` and `workflow` at GitHub, or `api` and
`write_repository` at GitLab.

Where a companion set git identities ([COMPANION.md](COMPANION.md#git-identities)),
each is offered as a third way to sign in. A bucket has none of them until you
pick one. It then follows the companion: a new token reaches the bucket, awake or
not, and when the companion takes the identity back or gives it another server,
the bucket has no login there any more.

While a bucket is awake, FrIDE renews its direct GitLab logins itself, also
while agents work, and asks each server once an hour whether a login still
holds. One that is refused, or ends within 14 days, is marked on the bucket,
with *Sign in again* beside it. A sleeping bucket's logins are looked at when
it starts.

One repository or one task can have a token of its own, which wins there over
the bucket's login: a [secret](BUCKETS.md#secrets) of the kind `git`. An SSH key
is a secret too.

GitHub keeps ten direct logins of one tool per account and drops the oldest for
an eleventh. FrIDE says so from the eighth on. Access tokens do not count.

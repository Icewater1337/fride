# config.json reference

Everything FrIDE knows about your stack lives in one file:
`~/.fride/config.json`, or `$FRIDE_HOME/config.json` when `FRIDE_HOME` is set.
`fride config path` prints where it is, and `fride config check` validates it.
Run the check after every edit: each message names the field and says what to
change.

Normally a coding agent writes this file with you during setup (see
[SETUP.md](../SETUP.md)). This page describes every field, for the agent and
for anyone fixing the file by hand.

## A complete example

A backend (Gradle, Spring Boot), a frontend (Vite) and a Postgres database.
There are two profiles. `local` runs both apps from source, and the backend
starts its own database. `docker` takes the database and a mock from the
backend's compose file.

```json
{
  "version": 1,
  "name": "Shop",
  "workspaceRoot": "~/fride-workspaces",
  "baseFolders": ["~/work"],
  "coreRepos": ["shop-backend", "shop-web"],
  "maxSlots": 10,

  "repos": {
    "shop-backend": {
      "copy": [".env.properties"],
      "ide": "idea"
    },
    "shop-web": {
      "copy": [".env"],
      "setup": [
        { "run": "npm ci", "creates": "node_modules", "fallback": "npm install" }
      ]
    }
  },

  "requirements": [
    { "name": "npm registry token", "env": "NPM_TOKEN",
      "why": "installing the frontend's private packages",
      "fix": "export NPM_TOKEN in ~/.zshenv" },
    { "name": "docker", "command": "docker info",
      "why": "the backend's Testcontainers database" }
  ],

  "defaultProfile": "local",
  "profiles": {
    "local": {
      "description": "Both apps from source; the backend starts its own Testcontainers database",
      "entry": "web",
      "services": {
        "api": {
          "repo": "shop-backend",
          "run": "./gradlew --console=plain :app:bootRun",
          "port": 8090,
          "files": { ".env.properties": { "server.port": "{{port}}" } },
          "health": "http://localhost:{{port}}/actuator/health",
          "facts": { "database": "jdbc:postgresql://[^\\s)]+" },
          "ide": { "kind": "gradle", "task": ":app:bootRun" },
          "startTimeout": 600
        },
        "web": {
          "repo": "shop-web",
          "run": "npm run dev -- --port {{port}} --strictPort",
          "port": 3100,
          "env": { "API_URL": "{{url.api}}", "BROWSER": "none" },
          "dependsOn": ["api"]
        }
      }
    },
    "docker": {
      "description": "Apps from source; database and payment mock from the backend's compose file",
      "entry": "web",
      "compose": {
        "files": ["{{main.shop-backend}}/docker-compose.yml"],
        "dir": "{{repo.shop-backend}}"
      },
      "services": {
        "postgres": { "container": { "service": "postgres", "port": 5432 } },
        "payments": {
          "port": 8140,
          "container": { "service": "payments-mock", "port": 8040, "scope": "task" }
        },
        "api": {
          "repo": "shop-backend",
          "run": "./gradlew --console=plain :app:bootRun --args='--spring.profiles.active=docker'",
          "port": 8090,
          "files": { ".env.properties": {
            "server.port": "{{port}}",
            "DB_URL": "jdbc:postgresql://localhost:{{ports.postgres}}/shop",
            "PAYMENTS_URL": "{{url.payments}}"
          } },
          "dependsOn": ["postgres"]
        },
        "web": {
          "repo": "shop-web",
          "run": "npm run dev -- --port {{port}} --strictPort",
          "port": 3100,
          "env": { "API_URL": "{{url.api}}", "BROWSER": "none" },
          "dependsOn": ["api"]
        }
      }
    }
  }
}
```

A [bucket](BUCKETS.md) has a `config.json` of its own, which starts almost empty
and can hold everything here but `git`. Buckets themselves are not set up in here but in
`$FRIDE_HOME/buckets/<id>/bucket.json`, by the window or `fride bucket`.

## Top level

| field | meaning |
|---|---|
| `version` | Always `1`. |
| `name` | A label for the stack, shown in the UI header. |
| `workspaceRoot` | Where task workspaces go. Each task gets `<root>/<task>/<repo>`. Default `~/fride-workspaces`. |
| `baseFolders` | Folders holding your repositories side by side. Each is scanned **one level deep** for git repositories. |
| `coreRepos` | The repositories that make up the app. A new task checks them out by default. |
| `maxSlots` | How many task stacks can run at once. Default 10. See [Ports](#ports). |
| `rebaseOnUp` | `true` rebases every task branch onto the newest version of its base before the task's stack starts (fetching it first when it is an `origin/` branch). Unstaged and untracked work is carried across (`git rebase --autostash`). A branch with staged changes (autostash would unstage them), with uncommitted changes to files the base also changed, or one that conflicts with it, is left exactly as it was, index included, and the start says why; the stack starts either way. A stack that is already running is not rebased. Default `false`: it rewrites branches that may be pushed already, and `fride pr` then force-pushes them, refusing if someone else pushed meanwhile. |
| `keepDoneCode` | `true` leaves the worktrees of a Done task in its workspace. Default `false`: Done [parks the code](../README.md#done-parks-the-code), which frees the disk and pushes uncommitted work to a branch of its own. |
| `repos` | Settings per repository, keyed by folder name. |
| `defaultProfile` | The profile a new task boots with. |
| `profiles` | The ways the stack can boot. |
| `requirements` | Things the machine must have, checked by `fride doctor`. |
| `ledger` | Publish every task's rationale document to a shared git repository. See [ledger](#ledger). |
| `ideas` | The repository a task's idea pages are published to. See [ideas](#ideas). |
| `memory` | What one more stack needs, checked before a stack starts. See [memory](#memory). |
| `inbox` | `{ "notify": "<shell command>" }`: how the sender of an inbox message hears back. See [inbox](#inbox). |
| `panels` | `{ "model": "opus", "confirmRisky": false }`: the orchestrator's own web UI tabs. See [panels](#panels). |
| `orchestrator` | `{ "dangerous": true }`: the tasks the orchestrator creates skip their agents' permission checks. See [orchestrator](#orchestrator). |
| `fleet` | `{ "enabled": true, "name": "studio", "ephemeral": false }`: link this computer with your others. See [FLEET.md](FLEET.md). |
| `companion` | `{ "enabled": true, "webhookUrl": "http://127.0.0.1:8770/fride" }`: run under a local companion program. See [companion](#companion). |
| `git` | `{ "identities": [...], "default": "github" }`: the git identities a task can commit and push as. See [git](#git). |
| `review` | `{ "tabDisabled": false, "maxRounds": 3, "finders": 3, "agree": 2, "approvals": {...} }`: whether the Review tab is shown (hidden by default), the cap on a task's review rounds, how many finders the AI pass runs and must agree, and how many human approvals each review tier needs before a task can be Done. See [review](#review). |
| `evidence` | `{ "enabled": true, "weakenedTests": true }`: an agent cannot mark a task done without evidence of each point of its plan. On unless turned off. See [evidence](#evidence). |
| `lessons` | `{ "enabled": true, "briefCap": 12 }`: the learning loop, on unless turned off. See [lessons](#lessons). |
| `quality` | How often `fride serve` updates the quality record and replays the AI review's eval set. See [quality](#quality). |
| `pullRequests` | `{ "watch": true, "feedback": true }`: follow the pull requests of task branches, and tell agents what is wrong with theirs. On unless turned off. See [pullRequests](#pullrequests). |
| `mergeSafety` | `{ "pinnedMerge": true, "baseCheck": true, "autoMerge": true, "spotCheck": 0.2, ... }`: brakes on an agent merging its own pull request: pinned commit, base check, risk-routed auto-merge. Every switch is on unless turned off; also per repo. See [mergeSafety](#mergesafety). |

## repos.&lt;name&gt;

| field | meaning |
|---|---|
| `copy` | Git-ignored local files copied from the main checkout into every new worktree, such as `.env` or `config/local.yml`. If you leave it out, the repo's own `.worktreeinclude` is used, which is the file `claude --worktree` reads too. Literal paths only. Copies follow the main checkout: whenever an agent starts in a workspace, a listed file it is missing is copied, and one that changed in the main checkout (a rotated secret) is copied again, unless it was edited in the workspace since FrIDE copied it. Edited files are never overwritten. A workspace made before FrIDE kept that record keeps its old copies. |
| `share` | Git-ignored `KEY=VALUE` files that the repo's own tooling keeps one of per checkout, typically its store of secrets, and that you mean as one store. A new worktree gets them like `copy`. Then, whenever an agent or a stack starts in a workspace, FrIDE merges the file key by key with the main checkout's, after merging every other workspace's into it first. A secret set in any checkout reaches all of them, including workspaces that edited their copy. A changed value is taken from the side that changed it since the last merge. A record of hashes per key, never values, tells which side that was. A value both sides changed, or one FrIDE cannot place, is kept on both sides and reported; delete the line from the copy that is wrong. Keys are never deleted. Keys a profile's service sets in the file (`services.*.files`, such as its port) are the task's own and are never merged. Values quoted with `"`, `'` or a backtick may span lines. Only files that git ignores in the main checkout are merged, because a merge may create the file there. |
| `ide` | The JetBrains launcher this repo opens in: `idea`, `pycharm`, `webstorm`, `goland` and so on. Empty means FrIDE detects it from the build files. |
| `setup` | Steps that prepare a fresh worktree, such as dependency installs or code generation. They run in the background when a task is created. They run again before a service from this repo starts, if a step's `creates` path is missing. |
| `test` | A shell command that runs this repo's tests from a fresh checkout, installs included: `npm ci && npm test`, `go test ./...`. The Review tab's revert check runs it in a scratch worktree at the merge-base with only the changed test files in place, to see whether the tests notice the change. `fride proof` and `fride pr` run it in the task's worktree before a pull request; when it fails, they run it on the base commit too, and failures the base has as well do not block the pull request (see [REVIEW.md](REVIEW.md)). |
| `build` | A shell command that builds this repo in a task's worktree: `go build ./...`, `npm run build`, `./gradlew assemble`. `fride proof` and `fride pr` run it before `test`. What it writes must be git-ignored: a build that changes the tree it proves fails the proof. |
| `proof` | `"local"` (the default) or `"ci"`. With `"ci"`, CI is this repo's proof: `fride proof` and `fride pr` skip the local build and tests, `fride pr` opens the pull request as a draft with a note that CI is the proof, and the workspace guide tells the agent to watch CI and fix failures until green. `fride pr` does not run a review in either mode (a review runs only on request, `/pr-review`). |
| `agentMerge` | Default `false`. With `true` (and `proof: "ci"`), the guide lets the agent mark the pull request ready and merge it once CI is green (`gh pr ready`, `gh pr merge --merge --delete-branch`). Otherwise ready and merge stay with the owner. |
| `checks` | Build and test commands for parts of a repository, such as the components of a monorepo: `fride proof` and `fride pr` run only the checks whose paths the change touches. See [below](#reposnamechecks). |
| `review` | `{ "tiers": [...] }`: which review tier a change to this repo's paths falls in, and so how many human approvals it needs before the task can be Done. See [below](#reposnamereview). |

A setup step is `{ "run": "...", "creates": "path", "fallback": "..." }`:

- `run` is a shell command, run in the worktree.
- `creates` is a path the step produces. When it exists, the step is skipped, so setup is cheap to repeat. A step without `creates` runs once per worktree.
- `fallback` runs when `run` fails, for example `npm ci` refusing an out-of-sync lockfile, then `npm install`.

A service waits for its repo's setup to finish before it starts. A setup that fails is reported on the board and by `stack up --wait`.

### repos.&lt;name&gt;.checks

In a monorepo, one repository holds parts with builds and tests of their own,
and a change usually touches one or two of them. With `checks`, the proof runs
only the checks whose paths the change touches, instead of everything:

```json
"repos": {
  "mono": {
    "checks": [
      { "name": "backend", "paths": ["services/api/", "shared/schema/"],
        "build": "cd services/api && ./gradlew assemble", "test": "cd services/api && ./gradlew test" },
      { "name": "web", "paths": ["apps/web/"], "test": "cd apps/web && npm ci && npm test" },
      { "name": "docs", "paths": ["*.md", "docs/"] }
    ]
  }
}
```

| field | meaning |
|---|---|
| `checks[].name` | The check's label in the proof ("web test"). |
| `checks[].paths` | Patterns as in [review tiers](#reposnamereview): `.gitignore` style, from the repo root when they hold a slash. A check runs when any changed file matches. Put shared code under every check that depends on it. |
| `checks[].build`, `checks[].test` | Run in the repository's root, build first. A check with neither marks paths that need nothing run. |

The changed files are those between the merge-base and the tree being proven,
a rename counting both of its paths. A changed file that no check covers runs
the repository's own `build` and `test`. Without those it fails the proof and
says which files: a change is never proven with part of it untested.

### repos.&lt;name&gt;.review

A change's review tier is set by the paths it touches: by default `auto` needs
no human approval, `normal` one, `risky` two (see [REVIEW.md](REVIEW.md#review-tiers-and-approvals)
and [`review.approvals`](#review)). FrIDE has generic defaults: docs are auto;
auth, secrets, payments, migrations, CI/CD and infrastructure are risky;
everything else is normal. Rules here come first and override them:

```json
"repos": {
  "api": {
    "review": {
      "tiers": [
        { "tier": "auto", "paths": ["internal/experiments/**"], "why": "flag-guarded: runs only behind the experiments flag" },
        { "tier": "normal", "paths": ["deploy/local/"], "why": "the local dev stack, not production" },
        { "tier": "risky", "paths": ["internal/ledger/", "*.proto"] }
      ],
      "approvals": { "risky": 3 }
    }
  }
}
```

| field | meaning |
|---|---|
| `tiers[].tier` | `auto`, `normal` or `risky`. |
| `tiers[].paths` | Patterns, as in `.gitignore`: one without a slash matches a name at any depth (`*.md`), one with a slash matches from the repo root (`docs/**`, `/Makefile`); `*` stays within a folder, `**` crosses folders, `{a,b}` is either. Every pattern also covers what is below it, so `flags` and `flags/` both mean the whole folder. Case matters. |
| `tiers[].why` | Shown to the reviewer next to each file the rule placed. |
| `approvals` | [`review.approvals`](#review) for this repository: `{ "auto": 0, "normal": 1, "risky": 2 }`, each tier left out keeping the global count. A task whose repos differ needs the most any of its repos needs. |

The first rule a path matches decides. The order is: a change to the repo's
own rules file (always risky), these rules, the repo's own
`.fride/review.json`, FrIDE's defaults. `.fride/review.json` has the same
shape (`{ "tiers": [...] }`), is committed with the repo so the team shares
it, and is read as it is at the merge-base, so a change cannot lower its own
tier. One that does not parse makes the repo risky until it is fixed, and so
does one that sets `approvals`: how many people must approve is this setup's
decision, made in config.json, not something a branch carries in.

Nothing is flag-guarded by default: FrIDE cannot see from a path whether code
runs behind a flag. List such paths as `auto`, with a `why`. Where no person
approves (a companion closes tasks, agents merge their own work), set the
counts to zero: `"approvals": { "normal": 0, "risky": 0 }` here for one repo,
or in [`review`](#review) for all. `fride config check` reports an unknown
tier, a rule without paths, an empty pattern, and a count outside 0 to 5.

## profiles.&lt;name&gt;

| field | meaning |
|---|---|
| `description` | One line, shown when picking a profile. |
| `entry` | The service whose URL is "the app". This is what *Open the app* opens. |
| `compose` | `{ "files": [...], "dir": "..." }`. These are the compose file(s) that container services come from, plus the directory the task's own containers resolve relative paths against. Both are templated. Use the **main** checkout's compose file (`{{main.x}}`), because a task that did not check that repo out has no copy. `dir` defaults to the first file's folder; if it points at a worktree the task doesn't have, the default is used. |
| `services` | The parts of the stack, keyed by a short name that templates use (`{{ports.api}}`). |

## profiles.&lt;name&gt;.services.&lt;name&gt;

| field | meaning |
|---|---|
| `repo` | The repository this service runs from. |
| `dir` | The working directory, templated. Default: the repo's worktree. A service with `dir` and no `repo` always runs, for example a mock started from a main checkout. |
| `run` | The command that starts the service **in the foreground**. It runs through your shell (`$SHELL -c`) with FrIDE's environment. A project's own launcher that starts the service detached and returns once it is ready works too: a `run` that exited counts as failed only while nothing listens on the port. Give such a service a `stop`. |
| `pre` | A command run before every start, for example to remove a stale sidecar container. If it fails, the failure is logged and the service still starts. |
| `stop` | A command run on `stack down`, in the service's directory, before FrIDE signals its processes and reaps its port, templated like `run`: how the launcher `run` handed the service to stops what it started (detached processes, containers). Its output goes to the service's log; a failure is reported and the stack is stopped anyway. It runs as the stack was started, also after a profile switch. A stack started before the service had a `stop` (or by an older FrIDE) gets the one the profile has now, for the same service on the same port. |
| `port` | The **base** port. A task in slot *k* uses `port + k`. See [Ports](#ports). |
| `external` | `true` for a listener that something else starts, such as a proxy a dev server spawns. FrIDE starts nothing for it. It only watches `port + k`, so `--wait` and the entry link work. FrIDE does not stop it either: the launcher's `stop` command should, or the slot stays out of use while it runs (see [Ports](#ports)). |
| `env` | Extra environment variables for `run`, templated. Each replaces a variable of the same name that FrIDE inherited, so a `PORT` or `API_URL` exported in your shell never wins over the task's own. |
| `files` | Keys set in KEY=VALUE files (dotenv, `.properties`) before every start: `{ ".env": { "PORT": "{{port}}" } }`. Paths are relative to `dir`. Other keys and comments are kept. A value that refers to a service the task does not have **removes** the key instead, so the app falls back to its own default rather than to a port nothing listens on. |
| `url` | How to open the service, templated. Default `http://localhost:{{port}}`. |
| `health` | An HTTP URL that answers below 500 once the service is ready. A redirect counts, so a login redirect means the service is up. Without it, "listening" counts as ready. |
| `dependsOn` | Services to wait for (listening, on `127.0.0.1` or `[::1]`) before `run`. |
| `container` | Where the service comes from when it is not run from source. See below. |
| `ide` | A JetBrains run configuration: `{ "kind": "gradle", "task": ":app:bootRun", "args": "..." }`, `{ "kind": "npm", "script": "dev" }` or `{ "kind": "uvicorn", "module": "app.main:app" }`. With this set, *Start* can hand the service to the IDE (or `stack up --ide api`). |
| `facts` | Regexes over the service's log. The last match (or its first group) is shown in the status view. Useful for a private database URL or a generated password. |
| `startTimeout` | Seconds `stack up --wait` allows. Default 300. Raise it for slow first builds. |

### How a service is provided to a task

For each task, every service resolves to one of the following. The rules apply in this order:

1. **source**: its `repo` is checked out in the task's workspace and it has a `run` command. It is started from that worktree on `port + slot`.
2. **external**: `external: true` (and its `repo`, if any, is checked out). Nothing is started; FrIDE watches `port + slot`.
3. **container**: it has a `container`. The task's own override applies first (`fride task service <task> <svc> shared|task|off`), then `container.scope`.
4. **absent**: none of the above. It is not part of this task, and templates that refer to it remove their keys.

That is how one profile covers "this task changes the backend and the worker" next to "this task only touches the frontend". The repos you check out run from source, and everything else comes from containers, or is left out.

### container

| field | meaning |
|---|---|
| `service` | The compose service name. Default: the service's key. |
| `port` | The host port compose publishes. A shared container is used on this port. |
| `targetPort` | The port inside the container. Default `port`. |
| `scope` | `shared` (the default) means one container serves every task, in the compose project `fride-<id>-shared`. `task` means the task gets its own container in `fride-<id>-task-<task>`, published on the service's `port + slot`. That needs a base `port`. `off` means no container. `<id>` is a short hash of the FrIDE home, so two FrIDE setups never share a project. |
| `oneShot` | `true` for a container that runs to completion, such as a bucket init. |
| `env` | Environment for **task-scoped** containers, templated, for example to point a container at this task's backend instead of a compose service name. Inside a container, `localhost` is the container itself: reach a service on your machine at `http://host.docker.internal:{{ports.api}}`. Values are literal: a `$` reaches the container as a `$`, compose does not interpolate it. For a host variable, use `{{env.<NAME>}}`. |

Containers that are already published on their port are adopted, not duplicated. That covers a plain `docker compose up` in your main checkout. A port held by something outside docker is reused too. Compose is always run with `--no-deps`: the profile decides where each dependency comes from, so it must list every container the stack needs.

`fride stack down` stops only the task's own containers. Shared ones keep running for other tasks; `fride infra down --shared` stops them.

A running stack keeps the profile and scopes it was started with. `fride task profile` and `fride task service` apply at the next start, and `fride stack down` stops what was started, not what the task's profile says by then.

## Templates

`{{name}}` and `{{namespace.name}}` are the only syntax.

| variable | value |
|---|---|
| `{{port}}` | this service's port in this task |
| `{{slot}}` | the task's slot number |
| `{{task}}` | the task slug |
| `{{workspace}}` | the task's workspace folder |
| `{{dir}}` | this service's working directory |
| `{{home}}` | your home directory |
| `{{ports.<svc>}}` | another service's port, as this task sees it: `port + slot` from source, the canonical port for a shared container |
| `{{url.<svc>}}` | another service's URL |
| `{{repo.<name>}}` | a repository's worktree in this task |
| `{{main.<name>}}` | a repository's main checkout |
| `{{env.<NAME>}}` | an environment variable of the FrIDE process |

A variable that is not available in a task makes the value unavailable: a service the task does not have, a repo it did not check out, or an unset environment variable. In `files` and container `env`, that removes the key. In `env`, it leaves the variable out, an inherited one of the same name included. In `run`, it is an error.

## Ports

Every per-task port is **base + slot**. Slot 0, the base port itself, is never used by a task. It is left to your main checkouts, so a task never collides with the app you run by hand.

Tasks can run different profiles at the same time, so the ranges `base+1 … base+maxSlots` of two different bases must not overlap anywhere in the file. With `maxSlots: 10`, keep bases at least 10 apart. Use bases that end in 0 (3100, 8090, 8140), and don't put a base just below a port something else uses. A shared container's port must not fall inside any range either. `fride config check` reports both problems.

When a service's usual port is, say, 8080, a good base is 8090. The main checkout keeps 8080, and tasks get 8091, 8092 and so on.

A slot is handed to a task only while none of the ports the task would use in it is listening, its external services' ports included, whoever holds them. Something left running from an earlier stack keeps its slot out of use until it stops.

## ledger

Every task's design-rationale document lives in the task itself, at
`docs/rationale/<task>.md` in its first core repository. It is written when the
task moves to Done, or from the Rationale panel. A **ledger** additionally
collects the documents of all tasks in one git repository, so the reasoning
behind past work can be found in one place. FrIDE uses nothing but git for this:
the credentials that push your code are enough.

```json
"ledger": {
  "remote": "https://gitlab.example.com/team/rationale-ledger.git",
  "branch": "main",
  "pushOptions": [
    "merge_request.create",
    "merge_request.target={{target}}",
    "merge_request.title=Design rationale: {{title}}",
    "merge_request.remove_source_branch",
    "merge_request.merge_when_pipeline_succeeds"
  ],
  "waitForMerge": 90,
  "author": "Jane Doe <jane@example.com>"
}
```

That is a GitLab setup. Each document is pushed to its own branch,
`rationale/<task>`, and GitLab opens a merge request and merges it by itself, so
no API token is needed. On GitHub, leave out `pushOptions`; git prints the link
for opening a pull request, and FrIDE shows it.

| field | meaning |
|---|---|
| `remote` | The ledger repository's git URL. |
| `branch` | Its main branch. Default `main`. |
| `dir` | The folder for documents, which go in by year: `<dir>/<year>/<task>.md`. Default `rationale`. `index.md` and `log.md` at the root are rebuilt on every publish. |
| `push` | `branch` (the default) pushes each document to its own branch for a merge or pull request. `direct` commits straight onto `branch`. |
| `pushOptions` | Passed as `git push -o …`. `{{task}}`, `{{title}}`, `{{branch}}` and `{{target}}` are filled in. |
| `waitForMerge` | Seconds a publish waits for its branch to be merged before the next publish may start. Set it when the server merges by itself: publishes based on a `main` without the previous one conflict on the shared index and never merge. |
| `author` | `"Name <email>"` for the ledger's commits. Without it, git's own configuration applies, and for a ledger outside your usual folders that may not be the identity the server expects. |
| `onDone` | Publish automatically when a task moves to Done. Default `true`. |

Publishing by hand: `fride rationale <task> --publish`, or **Publish to the
ledger** in the rationale dialog. A document that has not changed since the
last publish is not pushed again. `fride doctor` checks that the ledger can be
reached.

## ideas

Not every task implements a ticket. When one explores an idea instead (a
spike, a proof of concept, "what if we…"), its agent keeps a page about the
idea while the work happens: what it is, what was tried, what came out of it,
what is still open. With an ideas repository configured, FrIDE installs the
`document-idea` skill into every workspace that tells the agent how, and
**Publish idea** in the task view (or `fride idea publish`) commits the page to
that repository. The skill checks the repository first (`fride idea ls`,
`fride idea cat`), so an idea that exists is extended, not duplicated.

```json
"ideas": {
  "remote": "https://gitlab.example.com/team/specs.git",
  "branch": "main",
  "dir": "ideas",
  "pushOptions": [
    "merge_request.create",
    "merge_request.target={{target}}",
    "merge_request.title=idea: {{title}}",
    "merge_request.remove_source_branch",
    "merge_request.merge_when_pipeline_succeeds"
  ],
  "author": "Jane Doe <jane@example.com>"
}
```

The page is written to `.idea-brain/<dir>/<slug>.md` in the workspace, with
images in `.idea-brain/references/assets/`: the repository's own layout, so
publishing copies the folder as it is onto a branch of its own,
`idea/<task>-<time>`, and adds the page to the `## <dir>` section of the root
`index.md`. Like the ledger it is plain git: on GitLab the push options open a
merge request that merges itself, on GitHub git prints the link for a pull
request.

| field | meaning |
|---|---|
| `remote` | The ideas repository's git URL. |
| `branch` | Its main branch. Default `main`. |
| `dir` | The folder with one page per idea. Default `ideas`. |
| `pushOptions` | Passed as `git push -o …`. `{{task}}`, `{{title}}` (the pages' titles), `{{branch}}` and `{{target}}` are filled in. |
| `author` | `"Name <email>"` for the commits. Without it, git's own configuration applies. |

## memory

A stack that boots into a full machine does not fail cleanly: the OS kills
something, and on macOS that can be FrIDE itself and the agent sessions it
holds. So before a stack starts, FrIDE checks that there is room for it, and
refuses with the reason when there is not. The task view shows the headroom
under **Start**, and offers to start anyway; from the shell it is
`fride stack up --force`. A stack that is already running is never refused,
and the orchestrator never forces.

```json
"memory": { "perStackGB": 3, "dockerPerStackGB": 2 }
```

| field | meaning |
|---|---|
| `perStackGB` | The computer's RAM one stack needs. Default 2. Measure yours: the sum of the services' resident memory once the stack is up. |
| `dockerPerStackGB` | Docker's memory one stack needs: the containers its services start, Testcontainers included. Default 0, not checked. On macOS Docker has a fixed allotment of its own, which fills while the computer still looks idle, and a full one shows up as a service that cannot reach its database. |

`0` turns a check off. The computer's side counts what can be handed out without
swapping (`vm_stat` on macOS, `MemAvailable` on Linux). On macOS the kernel's
memory pressure counts too: critical always refuses, and a raised level refuses
when only about one stack fits. Docker's side sums `docker stats`.

## inbox

Messages from outside the IDE (`fride in`, `POST /api/inbox`) each get a
thread; see [INBOX.md](INBOX.md). `notify` is a shell command run whenever a
thread has news: the orchestrator's answer, what it did, an instruction
reaching its agent, what became of the thread's task. It is how whoever sent
the message hears back, wherever they are.

```json
"inbox": { "notify": "curl -s -d \"$FRIDE_TEXT\" https://example.com/hooks/fride" }
```

The command runs through your shell, in the FrIDE state folder, with up to 30
seconds to finish. It gets:

| | |
|---|---|
| `FRIDE_TEXT` | A summary to forward as it is: the thread, where it stands, and what was said and done. |
| `FRIDE_THREAD`, `FRIDE_STATUS`, `FRIDE_SOURCE`, `FRIDE_REF` | The thread's number, status, source and the sender's own ref. Enough to route the summary back to where the message came from. |
| stdin | The same as JSON: `{"thread": {…}, "messages": [{"role", "text", "task", "time"}…], "text": "…"}`. |

News is sent once per turn or look, never for the sender's own messages, and
never twice: a failing command is logged and not retried. Edits apply from the
next reload of config.json (**Re-check** in Settings, or a restart).

## panels

The orchestrator can build its own tabs in the web UI: small HTML/JS apps with
the whole FrIDE API behind them. See [PANELS.md](PANELS.md).

```json
"panels": { "model": "opus", "confirmRisky": false }
```

| field | meaning |
|---|---|
| `model` | The model of the orchestrator turns that likely build or change a panel: a chat message or panel event that mentions a panel, dashboard, widget, chart, tab or UI. Default `opus`. `sonnet` keeps every turn on the routine model. |
| `confirmRisky` | Ask before a panel's API call that deletes, moves, restores, resets, stops a stack or drives a terminal goes through. Default `false`: panels act without asking, and every call they make is written to `panels/audit.log` either way. |

## orchestrator

The tasks the orchestrator creates.

```json
"orchestrator": { "dangerous": true }
```

| field | meaning |
|---|---|
| `dangerous` | Default `false`. `true` starts the agents of the tasks the orchestrator creates with their permission checks skipped (shown in amber on the board, like a task created that way by hand), unless the orchestrator asks otherwise for a task because the user did. The orchestrator acts while nobody watches, so this is opted into. |

## companion

Companion mode: a program on the same computer runs FrIDE and talks to it
with a token it was paired with. See [COMPANION.md](COMPANION.md).

```json
"companion": { "enabled": true, "webhookUrl": "http://127.0.0.1:8770/fride" }
```

| field | meaning |
|---|---|
| `enabled` | Start `fride serve` in companion mode, as `--under-fridolin` or `FRIDE_UNDER_FRIDOLIN=1` do. Fleet mode then stays off. |
| `webhookUrl` | Where thread news is POSTed, signed. Loopback only (`127.0.0.1`, `[::1]`, `localhost`); `fride config check` refuses anything else. Default: the URL the companion gave when it paired. |
| `claudePlugins` | Claude Code plugin folders every Claude Code task agent loads, each passed as `--plugin-dir` (a plugin, or a folder of plugins), new and resumed sessions alike. `~` is expanded; a relative path is relative to FrIDE's home. Nothing is installed into `~/.claude`, and no prompt asks. A folder that is missing is left out and `fride config check` warns. Remove an entry (or the field) to opt out; it applies to agents started after the next reload. See [plugins for task agents](COMPANION.md#plugins-for-task-agents). |
| `claudeAllow` | Claude Code permission rules every Claude Code task agent has without asking, as `"Bash(gh pr merge:*)"`, passed as one `--settings '{"permissions":{"allow":[…]}}'`, new and resumed sessions alike. In auto mode a rule also stands over the mode's own judgement, which by default refuses to merge a pull request no human approved: list `Bash(gh pr merge:*)` where agents are to merge their own green pull requests. A rule that grants any command (`Bash`, `Bash(*)`) is dropped by auto mode, and `fride config check` warns. Applies to agents started after the next reload. See [rules for task agents](COMPANION.md#rules-for-task-agents). |
| `claudeAutoMode` | Claude Code's `autoMode` setting for every Claude Code task agent in auto mode, in the same `--settings` argument: rules in plain words by section (`environment`, `allow`, `soft_deny`, `hard_deny`, each a list of strings) that tell auto mode's classifier about this installation, such as that agents merge their own green pull requests and delete their branches. The classifier takes what an instruction file asks for as data, not as the person's word, so a step an allow rule does not name exactly (another shape of the same command) is refused without them. A section replaces Claude Code's built-in rules of that section unless it lists `"$defaults"`; `fride config check` warns. Rules are trimmed, empty and repeated ones dropped. Applies to agents started after the next reload. See [rules for task agents](COMPANION.md#rules-for-task-agents). |

## git

The git identities a task can be created with: who its commits are made as,
and which token its pushes use. See [GIT.md](GIT.md).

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

| field | meaning |
|---|---|
| `identities[].id` | Lowercase letters, digits, `-` and `_`, up to 32, starting with a letter or digit. Unique. `none` is reserved: it asks for no identity. |
| `identities[].label` | What the UI shows. Default: the id. |
| `identities[].kind` | `github`, `gitlab` or `generic`. It decides the username the credential helper gives, and whether `gh` or `glab` is told the token. |
| `identities[].host` | A hostname, with an optional `:port`, such as `gitlab.example.com`. No `https://`, no path: HTTPS is assumed. A new task whose first repository's `origin` is on this host gets this identity; the first match wins. |
| `identities[].name`, `identities[].email` | The commit identity. Optional; empty leaves git's own configuration in charge. |
| `default` | The identity of a new task whose first repository's host matches none. Empty: no identity. It may name one the companion set. |

No token goes here. Set it with `fride git token set <id>` or in Settings;
it is kept in `$FRIDE_HOME/secrets/git/<id>.token`. Identities a companion
sets are in `$FRIDE_HOME/git-identities.companion.json`, and one of yours
with the same id wins. `fride config check` checks each identity, that ids
are unique, and that `default` names one of them. Edits apply from the next
reload of config.json, to tasks created and sessions started after it.

## review

The Review tab's AI pass, the review rounds of a task, and the approvals its
change needs; see [REVIEW.md](REVIEW.md#review-rounds) and
[review tiers](REVIEW.md#review-tiers-and-approvals).

```json
"review": { "tabDisabled": false, "maxRounds": 3, "finders": 3, "agree": 2,
            "approvals": { "auto": 0, "normal": 1, "risky": 2 } }
```

| field | meaning |
|---|---|
| `tabDisabled` | Default `true`: the UI shows no Review tab, no *Reviews* view and no *Agent review* button, and never loads a task's change for them. What only the tab could resolve no longer blocks: every tier needs 0 approvals, whatever `approvals` says, and an open blocking thread does not keep a task out of Done. `fride proof` and `fride pr` work as before. `false` brings the tab and its gate back. |
| `maxRounds` | The most review→fix rounds of one task. A round is one review of a new version of the change, by the AI pass or the agent reviewer. Past the cap a review of a new version is refused, the owner gets a thread suggesting to rethink the approach (it does not keep the task out of Done), and only they can start another round (*Run anyway*). Default 3; `0` turns the cap off; at most 20. |
| `finders` | How many finders the AI pass runs in parallel, each with its own focus: correctness, security, tests, resilience, performance, in that order. Default 3, at most 5. Each is a strong model reading the whole change, so the pass costs about one model call per finder more. `1` is a single finder covering everything, with no vote. |
| `agree` | How many finders must report a problem before it is shown, each finding saying who agreed. Default 2; between 1 and `finders`. `1` shows what any finder found, with the agreement still marked. |
| `approvals` | How many human approvals, given in the Review tab, each review tier needs before the task can be Done: `{ "auto": 0, "normal": 1, "risky": 2 }`, which are the defaults. A tier left out keeps its default. Each count is between 0 and 5. All zeros turns the gate off: tiers are still worked out and shown, and Done never waits for an approval. Set that where something other than a person closes tasks (a companion's close, the orchestrator). `repos.<name>.review.approvals` overrides it for one repository. |

Edits apply from the next reload of config.json.

## evidence

An agent cannot mark a task done by saying so. When the orchestrator or the
companion moves a task to Done, FrIDE checks every point of the task's plan:
the bullet or numbered lines of its latest `plan` entry (`fride note plan`),
numbered P1, P2… in order. Each needs an evidence note in the decision log:

```bash
fride note note "evidence P1: file path/in/repo.go"       # committed in a repo of the task
fride note note "evidence P2: test TestWidgetRenders"     # found in a committed test file of the change
fride note note "evidence P3: check"                      # the last `fride proof` passed
fride note note "evidence P4: verified by hand: opened the page, saw it render"
```

A claim that does not hold (a file that is not committed, a test not found, no
green proof, a by-hand note that does not say how) is not evidence. The change
must also not have weakened tests: a deleted test file, a skipped test, or a
test file that lost 5 or more lines more than it gained. Missing evidence
refuses the move and types an instruction naming the missing points into the
task's agent. A task with no plan has no points and is not held.

A move to Done **by hand** from the board is never blocked: it succeeds and
shows the same message as a warning.

**After the task's pull request is merged** the task is closing: its agent is
told, once, to change no code and to commit and push nothing, and evidence
cites the merged change instead of anything new:

```bash
fride note note "evidence P1: pr https://github.com/org/api/pull/12 test TestWidgetRenders"
fride note note "evidence P2: pr https://github.com/org/api/pull/12 file docs/widget.md"
fride note note "evidence P3: pr https://github.com/org/api/pull/12 commit 1a2b3c4d"
fride note note "evidence P1: ..." --task <name>   # from outside the workspace
```

A reference is checked against the forge, never trusted: the pull request must
be merged, on a repository of the task, and list the commit or file; a test
name must be in one of its test files as they are at its head commit. The
orchestrator records such notes itself (its `record_evidence` action), so the
agent need not touch the workspace. `file` and `test` evidence is read at the
merged head too, so a commit made after the merge is no evidence. Commits on the
branch past the merged head are flagged on the pull request's line (board,
orchestrator) and reported once to whoever follows the task; the owner decides
what becomes of them. Only GitHub pull requests can be cited for now.

```json
"evidence": { "enabled": true, "weakenedTests": true }
```

| Key | Meaning |
| --- | --- |
| `enabled` | Default `true`. `false` turns the whole check off, warnings included. |
| `weakenedTests` | Default `true`. `false` skips only the weakened-tests part. |

There is no per-repository switch: the plan belongs to the task, not to a
repository.

## lessons

The learning loop. When a task is moved to Done and had problems (issues in its
decision log, decisions the owner made against the agent, a change that needed
several review rounds), a retro agent proposes the cause and the text of a
lesson. FrIDE's code does the counting, deduplication, tagging and capping.
A lesson carries the repository, the agent role (`coder`, `reviewer`,
`orchestrator`, or none for all) and the area (a path in the repository, or
none) it applies to. Every new workspace's agent guide carries the lessons
for its repositories and role whose area exists in the worktree, most repeated
first, at most `briefCap`. A lesson that has come up in 3 tasks is flagged as
one that should become a check: it appears in its own section of `LESSONS.md`
and in the web view, and is added to the finished task's follow-ups, so it
reaches the owner through the rationale document.

```json
"lessons": { "enabled": true, "briefCap": 12 }
```

| Key | Meaning |
| --- | --- |
| `enabled` | Default `true`. `false` stops the retro and leaves lessons out of new briefs; the files stay. |
| `briefCap` | Most lessons in one agent's brief, 1 to 50. Default 12. |

Where they live: `$FRIDE_HOME/lessons/lessons.json` is the source of truth and
`LESSONS.md` beside it is generated from it (overwritten on every change). Edit
or delete lessons in the JSON by hand: an entry FrIDE cannot read is kept as it
is and never crashes anything, and a file that is not a JSON list is left
untouched and reported. The Reviews view shows them, and `fride lessons` lists
them. A task counts once per lesson, so running a retro twice changes nothing.

## quality

What became of the tasks' changes after they merged (reverted, followed by
fixes, the cause of an incident), and the replay of the AI review against the
ones that went wrong: see [REVIEW.md](REVIEW.md#outcomes-and-evals). Both run
when asked (`fride quality`, `fride review eval`, the **Reviews** view). This
section lets `fride serve` run them by itself.

```json
"quality": { "refreshHours": 24, "evalHours": 168, "evalMax": 5 }
```

| field | meaning |
|---|---|
| `refreshHours` | How often the server fetches each task's base branch and looks for merges, reverts and follow-ups. Default 0: only when asked. A refresh is a `git fetch` per repository and a few `git log`s. |
| `evalHours` | How often the server replays the eval set. Default 0: only when asked. Each case is one AI review pass, as `review.finders` and `review.agree` set it (two model turns plus one per finder), so this spends model calls. |
| `evalMax` | The most cases one replay takes, the ones replayed longest ago first. Default 5; `fride config check` warns past 50. |
| `followUpDays` | How soon after a merge a fix commit that rewrites the change's lines counts as a follow-up. Default 14. |

The server looks every ten minutes whether a run is due, counting runs the CLI
made too, so a scheduled refresh does not repeat one you just ran. Without a
server, a crontab does the same; its `PATH` has to reach both `fride` and
`claude` (and set `FRIDE_HOME` there too if you moved it):

```
PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin
0 7 * * * fride quality >/dev/null && fride review eval --max 5
```

## mergeSafety

`fride merge [task] [--auto] [--squash|--rebase] [--delete-branch] [--sha <sha>]` merges the
task's pull requests (GitHub through `gh`, GitLab through `glab`). `--auto` is
an agent merging on its own; without it a person is merging, and nothing below
blocks them: it is only warned about on stderr.

```json
"mergeSafety": { "pinnedMerge": true, "baseCheck": true, "autoMerge": true, "spotCheck": 0.2, "stallBrake": true, "maxFailedRuns": 5 }
```

| field | meaning |
|---|---|
| `pinnedMerge` | Merge only the commit that was checked: `gh pr merge --match-head-commit <sha>` (`glab mr merge --sha`), so a push that landed after CI was read is refused by the forge. `--sha` names the commit that passed; without it, the head read just now. Default `true`. |
| `baseCheck` | With `--auto`, when the base moved since (the branch is behind), update the branch (`gh pr update-branch`, `glab mr rebase`) and stop; merge again once CI is green on the new head. By hand it only warns. Default `true`. |

With `--auto`, a pull request whose CI has not passed is refused as well, and
the change goes through the **auto-merge policy**: unless it is clear, the
agent stops and the owner is told as news (the same place a stopped CI nudge
is told, so it reaches your messenger); you then merge by hand. A merge by
hand (no `--auto`) is never blocked by the policy.

| field | meaning |
|---|---|
| `autoMerge` | `false`: an agent always escalates. Default `true`. |
| `protectedPaths` | Globs (`**` crosses folders) that an agent never merges on its own. Default `.github/**`, `**/*sandbox*`, `**/*.sb`, `**/*secret*`, `**/*credential*`, `**/*auth*`, `**/.env*`, `**/migrations/**`, `**/migrate/**`. A list replaces the default. FrIDE's own repo is not on it. |
| `personalInfoCheck` | Any personal data in the added diff lines, the commit messages or the pull request body blocks the auto-merge: emails (other than noreply and example addresses), phone numbers, WhatsApp ids, absolute home paths (`/Users/<name>`, `/home/<name>`), private and tailnet addresses, tokens and keys. Default `true`. |
| `denyPatterns` | Extra case-insensitive regular expressions the check looks for: names of people, your machines' hostnames. FrIDE cannot know them, so they live here. A pattern that does not compile blocks too. |
| `spotCheck` | Share (0 to 1) of changes that would auto-merge and go to the owner anyway. Default `0.2`; `0` is off. The draw comes from the head commit, so asking again about the same commit gets the same answer. |

**Loop caps and the stall brake.** An agent that fixes and retries can loop all
night. FrIDE counts a task's failed CI runs (a new failing head commit of a
pull request it follows) and failed `fride proof` / `fride pr` runs. When the
**same failure** comes back twice in a row (same failing checks and output, by
fingerprint: numbers, timings and hashes ignored) or the cap is reached, it
stops typing the failure into the agent, tells the agent to stop, and tells the
owner "not converging" as news. A green run clears the count. Review rounds
keep their own cap, `review.maxRounds` (default 3). The brake only stops
automation: `fride proof` run by hand just prints the warning.

| field | meaning |
|---|---|
| `stallBrake` | `false` turns the brake off (CI failures are then capped by the old limit of 3 tellings per pull request). Default `true`. |
| `maxFailedRuns` | Cap on failed CI or proof runs per task. Default `5`; `0` is no cap. |

The check errs towards a finding: a false alarm costs a look, a miss publishes
the data. What cannot be read (the commit is not in the worktree) escalates. Each
switch can be set per repo under `repos.<name>.mergeSafety`, which wins over
the top level.

## pullRequests

Once a task's branch has a pull request (a merge request, on GitLab), FrIDE
follows it: its state, its CI, whether it conflicts with its base, and the
reviews and review threads still open. Each card on the board shows its
task's pull requests, coloured by what they need; a task whose pull requests
have all merged (and none is open) is shown under Done, until you drop it
there to close it. The orchestrator's prompt carries the same facts.

For a task the orchestrator supervises, or an inbox thread follows (one sent
with `--follow`, see [INBOX.md](INBOX.md)), FrIDE also types what is wrong
into the task's agent, without a model call:

- **CI failed**, once every check of the head commit has finished: each
  failed check with its link and the last 20 lines of its log (GitHub
  Actions and GitLab CI; terminal escapes stripped; for GitHub, the lines
  up to the step's error rather than the runner's cleanup after it);
- **changes requested**, one message per review;
- **an unresolved review thread**, one message per thread, with its
  comments; again when a reviewer answers in it, not when the pull
  request's author does;
- **a merge conflict** with the base ("rebase onto it"), but not for a pull
  request stacked on another open one, whose conflicts its parent's merge
  settles.

Reviews and review comments are passed on only from people who can push to
the repository, and from the pull request's own author (the account the task
pushes as). On a public repository anyone can review a pull request, and the
agent has a shell: a stranger's review must not become an instruction. On
GitHub that is the author's role as GitHub states it on each review and
comment: `OWNER`, `MEMBER` or `COLLABORATOR`. On GitLab a note carries no
role, so the author's project membership is looked up (`Developer` or
above, inherited membership included) and kept for ten minutes. A role that
is missing, or a lookup that fails, counts as no access. A thread is passed
on with its trusted comments only, and not at all when it has none; the
threads following the task are told once per author that something from
them was not passed on. What is passed on is introduced as the reviewer's
words about the change, not as instructions beyond it.

Each is a message of its own, typed only while the agent sits at its prompt
(not working, not on a dialog, not just told something, no instruction held
for it), one per look; the next waits until it is back at its prompt. Each
is told once, and one condition at most 3 times (three failing commits in a
row, three rounds on one thread): then the threads following the task are
told FrIDE has stopped, instead. CI that passes, and a pull request that is
mergeable again, start over. Whoever follows the task hears of every
message typed. What was told is kept in the orchestrator's state, so a
restart repeats nothing.

```json
"pullRequests": { "watch": true, "feedback": false }
```

| field | meaning |
|---|---|
| `watch` | Look the pull requests up and show them. Default `true`. `false` turns all of this off. |
| `feedback` | Type what is wrong into the agents. Default `true`; nothing is typed while `watch` is off. |

FrIDE asks through `gh` (GitHub) and `glab` (GitLab), run in the task's
worktree with the task's [git identity](GIT.md), so it asks as the account
the agent pushes as; a task without one uses the tools' own login. Which
tool is told by the host of the worktree's `origin`, as identities are
chosen: the identity for that host names it, else `github.com` is GitHub and
`gitlab.com` or a `gitlab.*` host is GitLab. Only branches that have been
pushed are asked about. An open pull request is looked up every 45 seconds,
its review threads every 2 minutes, a pushed branch without one every 2
minutes, a merged one every 10; a failing lookup waits longer each time.
Without the tool, without a login, or on any other host, nothing is shown
and nothing typed; a failure is logged once, not on every round.

The token the tool uses needs to read, besides the repository:

| | |
|---|---|
| GitHub, fine-grained token or app | **Pull requests: read** (the pull request, reviews, review threads), **Checks: read** and **Commit statuses: read** (CI), **Actions: read** (job logs). A classic token needs `repo`. |
| GitLab | `read_api` (or `api`), as a member who can see the project's pipelines, job logs and members. Without the members, no GitLab review comment is passed on. |

## requirements

`{ "name": "...", "env": "VAR" }` checks that a variable is set. `{ "name": "...", "command": "..." }` checks that a command exits 0. Add `why` and `fix` so `fride doctor` can explain the failure. FrIDE never prints a value.

## Skills of your own

Not a field of config.json, but beside it: every folder in
`$FRIDE_HOME/skills/` (`~/.fride/skills/`) with a `SKILL.md` is a skill that
every workspace gets, as `.claude/skills/<name>` (where Claude Code finds
project skills). A skill's other files, such as scripts, come along with it.

```
~/.fride/skills/
  e2e/SKILL.md
  video/SKILL.md
  video/record.mjs
```

Manage them in Settings → Skills (add, edit SKILL.md, delete), with
`fride skill ls | cat | write | rm`, or in the folder by hand. Deleting moves
the folder to `skills/.deleted/` rather than erasing it, since a skill can hold
scripts of your own. Skill names are lower-case letters, digits and hyphens.
The skills API is served on this computer only, never over the fleet.

FrIDE links each skill rather than copying it: when a workspace is created,
whenever an agent starts in one, and on every change made in Settings or
through `fride skill`. So an edit reaches every workspace at once, and a skill
removed from the folder by hand loses its links at the next agent start.

A skill folder of the same name already in the workspace (one of FrIDE's own,
or one made by hand) is left alone. Deleting, moving or exporting a task never
takes these files along: they stay here. A skill named after one of Claude
Code's own commands (`ship`, say) replaces that command in workspaces, which is
how a workspace gets a version of it that spans all of its repositories.

### Example: a repository where CI is the proof

fridolin's own repository (Icewater1337/fridolin) is proven by GitHub CI, because the local proof gets OOM-killed on small machines, and its agent may merge once CI is green:

```json
"repos": { "fridolin": { "proof": "ci", "agentMerge": true } }
```

### Conflicts with the base

For every repository, `proof` or not: when a pull request conflicts with its base or is behind it, the workspace guide tells the agent to merge the base in, resolve the conflicts itself keeping both sides' intent, re-run the tests, push and wait for green CI, without asking the owner. It asks only when a resolution would drop someone else's change or needs a product decision.

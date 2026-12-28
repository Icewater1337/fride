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

## What separates

| `runs_in` | |
|---|---|
| `here` | A process on this computer. **No wall**: an agent in it can read your files and those of other buckets, as every agent in `default` can. For trying buckets out and for tests; it is never chosen for you, and FrIDE marks it *not isolated*. |

`default` has no wall either.

## Files

Everything is in `$FRIDE_HOME/buckets/`, which FrIDE only makes with the first
bucket:

```
buckets/<id>/bucket.json     the settings
buckets/<id>/state.json      whether it is awake
buckets/<id>/board.json      its tasks as last seen, shown while it sleeps
buckets/<id>/engine.log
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
  "runs_in": "here",
  "repos": ["https://git.example.com/shop/backend.git"],
  "commit": { "name": "Jane Doe", "email": "jane@work.example.com" },
  "idle_stop_minutes": 30
}
```

`commit` is who the bucket's commits are by. It is required, and there is no
fallback: never this computer's git settings, never another bucket's.

An older FrIDE ignores the folder and starts as before.

## API

A task's address is `""` for this FrIDE, the name of a [computer](FLEET.md),
or `@<id>` for a bucket. It goes wherever the API takes a computer:
`/api/node/@work/tasks`, `/ws/term?node=@work&id=…`.

| | |
|---|---|
| `GET /api/buckets` | all buckets, with their state |
| `POST /api/buckets` | create one from its settings |
| `GET`, `PATCH /api/buckets/<id>` | read it, change the fields named |
| `POST /api/buckets/<id>/start`, `/stop` | wake it, put it to sleep |

A request to a bucket that sleeps is answered 409 and does not wake it.

<p align="center">
  <img src="docs/icon.svg" width="128" height="128" alt="dbmap icon">
</p>

<h1 align="center">dbmap</h1>

<p align="center">
  Reach your databases from any folder in one call, safe by default and compact enough<br>
  that your AI agent gets the answer without a second try.
</p>

<p align="center">
  <a href="https://github.com/marcosfons/dbmap/releases/latest"><img src="https://img.shields.io/github/v/release/marcosfons/dbmap?color=2f81f7" alt="Latest release"></a>
  <img src="https://img.shields.io/badge/engines-Postgres%20%7C%20SQL%20Server%20%7C%20SQLite-336791" alt="Postgres, SQL Server and SQLite">
  <img src="https://img.shields.io/badge/go-1.27%2B%2C%20one%20binary-00add8" alt="Go 1.27+, one binary">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-97ca00" alt="MIT license"></a>
</p>

---

An agent working with a database spends most of its calls on things that are not the question:
guessing a table name, looking up columns one table at a time, retrying after an error, piping
output through `head`, sleeping while it waits for an import, or failing because the VPN is off.
Every one of those calls re-reads the whole conversation.

dbmap is one command that answers in one call. It knows each project's databases, how to reach
them (ssh hops, Docker on a VM, NetBird) and what their names are, and it is written to be read
by a model:

```text
$ dbmap "SELECT name, created_at FROM public.customer LIMIT 2"
-- ran with public.customer → crm.customer (the only table named customer)
name      | created_at
----------+---------------------------------
Ana Co    | 2026-10-28T07:07:28.423891+00:00
Bruno Ltd | 2026-10-29T11:02:10.112004+00:00
(2 rows)
(dbmap: 290 chars, read it whole)

$ dbmap "SELECT i.paid_at FROM sales.invoice i"
ERROR: column i.paid_at does not exist
paid_at is a column of: sales.payment (joins by invoice_id)
columns of sales.invoice: id bigint, customer_id bigint → crm.customer, status text, ...
```

## Why it works well with agents

- **Fixes what it can, explains what it cannot.** A wrong table or column with exactly one
  possible fix is corrected, rerun and reported in one line. Otherwise the error comes with the
  real names close to the wrong one, where a column really lives and how it joins, and the
  columns of every table the query names: enough to get the next call right.
- **One call per question.** Lookups, queries and checks for several tables and envs go in one
  call (or a script on stdin), run side by side over one connection and print in order.
- **Never floods the context, never needs a pipe.** Rows, cell width and characters per table
  are capped in the database itself; every cut says how to get more; the output ends with its
  size and "read it whole", so agents stop reaching for `head` and `tail`.
- **Safe by construction.** Every read is one statement in a READ ONLY transaction that is rolled
  back, with statement and lock timeouts. Writes need `--write` and an env that allows them,
  never production; `try` runs a migration and always rolls back.
- **Understands SQL the way Postgres does.** PostgreSQL's own parser is compiled in: statements
  are split, classified and their names located exactly, never by regex.
- **Knows the network.** Direct, ssh tunnels through several hops, or psql run over ssh
  inside Docker. When the route is down it says so to the person, with the fix, and tells the
  agent to stop instead of retrying:

  ```text
  dbmap: CANNOT REACH erp.dev - NetBird is on profile personal, this database needs acme.
    why: the database's route goes through an address only reachable over NetBird
    fix (person): netbird profile select acme && netbird up
    agent: stop here and ask the person to fix the connection; retrying will not help.
  ```

- **Asks you, not the agent, when the network is yours to fix.** While an agent waits, a
  dialog on your desktop shows the same block: fix it and press **Retry**, press **Run fix**
  to let dbmap run the fix (`netbird up`, or the `run` of your own check), or **Stop** with a
  message the agent receives. The agent's call succeeds or fails in the same tool call, with no
  new turn and no retyped query. Nobody answering closes it after 60 s.

- **Fresh names, fast.** The catalog is cached outside your projects and checked against the
  database with one cheap query before it is used, so lookups are live without introspecting
  every time, and a stale cache never steers an answer.
- **Remembers what you learned.** Notes per database (how an external schema is organised, the
  traps already found) and the findings agents recorded with `dbmap learn` print the first time
  a session touches it; `dbmap mean` records what a column means once real rows confirmed it.
- **A first glance at health.** `dbmap health` runs deterministic checks (unused, duplicate and
  missing indexes, dead rows, long transactions, blocking, backups, waits, top statements) and
  gives each finding its number and the next command; `stats` and `bench` look closer.
- **Waits without sleep loops.** `wait` reruns a query until a value is reached, changes or
  holds still, bounded and tolerant of a dropped connection; `delta` shows how numbers moved.

## Install

Needs Go 1.27+ and a C compiler (Xcode command line tools on macOS), for PostgreSQL's parser.

```sh
go install github.com/marcosfons/dbmap@latest    # into $(go env GOPATH)/bin
```

Or from a clone, to follow `main`:

```sh
git clone https://github.com/marcosfons/dbmap.git
cd dbmap && make install    # builds ./dbmap and links it into ~/.local/bin
```

Update with `dbmap update`: a binary from `go install` installs the new release in the same folder
and removes the older copies Go keeps in its module cache; one built in a clone pulls and builds
there. Once a day dbmap asks GitHub for the latest release in the background (the call never
waits for it) and, when one is out, ends an answer with a line saying so, at most once a day;
`DBMAP_UPDATE_CHECK=off` turns that off. To remove dbmap, delete the binary (or
`make uninstall`) and `rm -rf ~/.cache/dbmap ~/.config/dbmap ~/.local/state/dbmap`.

## Set up a project

Put a `dbmap.toml` in the folder that holds the work, usually a `dba` folder. Secrets stay in
your env files; the config only names them.

```toml
name = "acme"
scope = ["~/work/acme"]          # calls from anywhere under here use this project
env_file = [".env"]

[db.app]
engine = "postgres"
notes = "notes/app.md"
migrations = "../postgres/migrations"
migrations_table = "public.schema_migrations"

[db.app.env.dev]
ssh = ["dev-vm"]                 # psql inside Docker on the VM, no port open
exec = "cd /srv/stack && docker compose exec -T postgres psql -U postgres -d app"
needs = ["netbird"]

[db.app.env.prod]
host = "${PROD_PG_HOST}"
user = "${PROD_PG_USER}"
password = "${PROD_PG_PASSWORD}"
database = "app"
ssh = ["jump", "prod-vm"]        # a tunnel through two hops
prod = true
```

`dbmap where` shows what it resolved. Every key, multiple users, VPN checks and how the project
is found from parent and cousin folders: [docs/config.md](docs/config.md).

## Use

| | |
|---|---|
| `dbmap "SELECT ..."` | read on the default env (never production) |
| `dbmap prod "SELECT ..."` | an env word picks the env; `@db` or `db.env` another database |
| `dbmap -d archive "SELECT ..."` | another database on the same server (SQL Server instances hold many) |
| `dbmap --as tenant=ORG "SELECT ..."` | as a preset: a login, a role and session settings (RLS) |
| `dbmap c sales.invoice paid_at` | columns, only those named after the table; `→` marks foreign keys |
| `dbmap t sales.invoice` / `dbmap t sales` | a table whole, with its triggers, RLS and what uses it / a schema's tables |
| `dbmap around sales.invoice` | what acts on it, whole: triggers and the source they run, policies, grants, cascading keys, the views, functions and jobs that write or read it |
| `dbmap find customer` | tables and columns named like it |
| `dbmap fn sales.close_invoice sales.open_invoice -g update` | functions, views and triggers, several in one call; `-g` only the matching lines |
| `dbmap plan -a -s "SELECT ..."` | where the time goes, with warnings (Postgres and SQL Server) |
| `dbmap health [area]` | first-glance checks: each finding with its number and the next command |
| `dbmap stats sales.invoice` | what the server counts about a table, its indexes, a function |
| `dbmap bench "A" "B" -r 5` | variants in alternating rounds: server time, CPU, reads, same rows or not |
| `dbmap wait "SELECT status ..." --until "= done"` | until a value, `--change` or `--stable 3` |
| `dbmap delta "SELECT ..." --after 30s` | how each row's numbers moved |
| `dbmap try migration.sql` | run it in a transaction that always rolls back |
| `dbmap sizes/table table=sales.invoice` / `dbmap queries` | a saved query with its parameters / the list |
| `dbmap "SELECT ..." -o out.csv` | every row to the file, one line on the screen |
| `dbmap mig` | migrations applied on the env vs the files here |
| `dbmap ping` | every env's route and login, in parallel |
| `dbmap notes app` / `dbmap mean t.col "..."` | the database's notes / record a confirmed meaning |
| `dbmap learn "..."` | a finding (a trap, a convention) shown with the notes next session |
| `dbmap h failed` | this session's failed calls |

Several things in one call: `dbmap c a.x b.y "SELECT ...; SELECT ..." prod mig`, or a script:

```sh
dbmap <<'Q'
c sales.invoice
SELECT status, count(*) FROM sales.invoice GROUP BY 1;
prod SELECT max(version) FROM public.schema_migrations;
Q
```

`dbmap help` is one screen; `dbmap help TOPIC` (query, wait, write, config, errors) one more.

## Teach your agent

`dbmap prompt` prints a ~25-line snippet for your `CLAUDE.md` (or `AGENTS.md`): how to batch,
that the output needs no pipes, that a wrong name is fixed for it, how to wait, and to stop and
ask you when the route is down. With it, agents rarely need the help.

## How it works

```
dbmap.toml --> target (db, env, user) --> route: direct | ssh tunnel | psql over ssh
          --> engine: Postgres (pgx | psql) | SQL Server | SQLite --> read-only transaction, row cap, rollback
          --> catalog cache (~/.cache/dbmap, fingerprint-checked) --> hints and fixes
```

Projects register themselves in `~/.config/dbmap/projects.toml` the first time dbmap runs in
them, so calls from parent and cousin folders find them. ssh connections are shared through a
master socket in `/tmp/dbmap-UID` for 30 minutes. Every call is appended to
`~/.local/state/dbmap/history.jsonl` (what ran, how long, how big, never secrets). Several agent
sessions can run dbmap at once: shared files are written atomically and introspection runs once
while the others wait for it. The reasons behind these choices: [docs/background.md](docs/background.md).

## Not yet

The TOTVS Protheus dictionary, the rest of the health checks, naming patterns of external
schemas, and schema snapshots as a second source. [REQUIREMENTS.md](REQUIREMENTS.md) tracks every requirement as done, partial, to
improve or missing; [docs/health.md](docs/health.md) lists the planned checks.

## License

[MIT](LICENSE). Changes are listed in [CHANGELOG.md](CHANGELOG.md).

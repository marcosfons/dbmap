# Changelog

All notable changes to dbmap. Versions follow [Semantic Versioning](https://semver.org);
`dbmap version` prints the current one. What is still missing is tracked in REQUIREMENTS.md.

## [Unreleased]

## [0.3.2] - 2026-12-11

### Fixed
- `dbmap prod <<'Q'` runs the script on stdin, every line on that env unless it names its own;
  envs before a script were taken as the whole call and it answered "nothing to run".

## [0.3.1] - 2026-12-10

### Fixed
- `find` lists functions and views by their name too, not only those whose source uses it.

## [0.3.0] - 2026-12-10

### Added
- `find PATTERN` also searches the source of every function, procedure, view, trigger and
  row-level policy (Postgres) and lists where the name is used, with line numbers.
- `server [PATTERN]`: the version, the login and what it may read (superuser, bypasses RLS, reads
  all data and settings), the key settings and every one changed from its default (or those
  named like the pattern), and the extensions with the versions they could update to.
- A query that finds nothing on a table whose row-level security applies to the role it ran as
  says so, and whether a session setting was set: "none" and "hidden" no longer look the same.
- `dbmap update` replaces the binary with the latest release (a clone pulls and builds), and
  removes older copies from Go's module cache. A daily background check ends an answer with a
  line when a release is out (`DBMAP_UPDATE_CHECK=off` turns it off); `version` shows it too.
- `dbmap prompt` carries a version line; once a day an answer names the project's CLAUDE.md or
  AGENTS.md files that hold an older one, so agent instructions do not go stale after an update.
- `t TABLE` shows what acts on it: triggers (bookkeeping ones like updated_at stamps, audit
  trails and functions shared by many tables folded into one line), rules, RLS and its policies,
  keys that cascade from it, what a view reads, and the views, functions, trigger functions
  and jobs (pg_cron, TimescaleDB, SQL Agent) that write, read or name it.
- `around TABLE`: all of that whole, with trigger definitions and the source they run, owner
  and grants, a view's definition, and one `dbmap fn ...` line for every user's source.
- `fn` finds triggers (Postgres: with the function they run) and, on SQLite, views and triggers.
- A misspelled table is healed like a column: when exactly one table is a small edit away (in
  the schema written, if any), the query reruns with it and says so.
- The agent prompt names `-d NAME` for another database on the same server.

### Fixed
- Script lines written like command lines: `plan -a "SELECT ..."` and `wait "..." --until ...`
  took the quotes as SQL and swallowed the lines after; flags after a command's words
  (`fn NAME -g PATTERN`) were read as names.
- `stats` on a TimescaleDB hypertable listed every chunk's index; they fold into the
  hypertable's index.
- SQL Server `t`/`around`: a login without access to the dependency views lost the triggers,
  policies and jobs too; now only what uses the table is missing, with a note.
- SQL Server `health`: the per-database checks say which database they read, and their next
  command keeps `-d`.
- A permission error under `--role` or a preset names the role the query ran under.
- A project whose dbmap.toml moved (or was deleted) left its registry entry claiming the old
  scope, and every call there failed to open the missing file; such entries are now skipped and
  pruned.
- pg_partman's template tables no longer show in `find` and the hints.

## [0.2.0] - 2026-12-06

### Added
- SQL Server: reads in a rolled-back transaction with a lock timeout and the server stopping at
  the row limit, `-d DB` for any database of the instance (Postgres too), catalog and lookups,
  hints on errors, `fn`, estimated and actual plans with the server's missing indexes, a file or
  batch kept whole with all its result sets, `--role` and `--set`.
- Presets: `--as NAME=V,...` acts as a login, a role and session settings in one word (what one
  tenant sees under RLS); `where` lists them.
- Saved queries: `dbmap NAME k=v` runs a database's `queries/NAME.sql` with psql parameters,
  defaults, timeout and role from its header; `dbmap queries [WORD]` lists them.
- `-o FILE`: every row to a CSV, JSON, TSV or table file, one line on the screen.
- `health [area]`: 21 Postgres and 10 SQL Server first-glance checks, each finding with its
  number and the next command; `stats TABLE`; `bench "A" "B"` compares variants by server time
  and checks they return the same rows.
- `learn "..."`: findings about a database, shown with its notes on a session's first touch.
- `port` may come from an env file; a TLS mismatch is a block that names the setting.
- `make itest`: the whole stack on a throwaway Postgres in Docker, over pgx and psql.

### Changed
- A dead route reports in 1.5 s when a VPN check is down (was up to 11 s) and 5 s otherwise
  (was up to 14 s); the psql route reports a dead hop as CANNOT REACH instead of a query error.

## [0.1.0] - 2026-12-06

First release: one command for AI agents and people to reach databases, replacing the
per-folder `bin/q` scripts.

### Added
- Projects in `dbmap.toml`, found from any folder (nearest file, or the deepest registered
  scope for parent and cousin folders); many databases, envs and users per project; secrets as
  `${VAR}` from env files read literally.
- Routes: direct, ssh tunnels through several hops (system ssh, shared master), psql run over
  ssh (`docker compose exec`); NetBird (profile, session) and custom VPN checks; a dead route is
  a `CANNOT REACH` block for the person, exit 3.
- Postgres through pgx or psql, with PostgreSQL's own parser (libpg_query) compiled in; SQLite
  through a pure Go driver, opened read-only.
- Reads as one READ ONLY transaction, rolled back, through a cursor that stops at the row limit,
  values cut in the server with their real size; statement and lock timeouts.
- Batches and scripts on stdin, run four at a time and printed in order; output sized for a
  model, ending with its size.
- Self-healing reads: a wrong table or column with exactly one fix is corrected and rerun;
  otherwise hints with close names, where a column lives and how it joins, and the columns of
  every table the query names.
- `t`, `c` (with foreign keys and column filters), `find`, `fn -g`, `plan` (`-a`, `-s`,
  `--full`), `try` (always rolled back, errors at file:line), `--write` with `--ddl` and
  `--all-rows`, `wait` (`--until`, `--change`, `--stable`), `delta`, `mig`, `where`, `ping`,
  `notes`, `mean`, `refresh`, `h`, `help`, `prompt`.
- Catalog cache outside projects, verified by a fingerprint, refreshed on a missing name, safe
  for concurrent sessions; history of every call for a future benchmark.
- A dead route asks the person on their desktop while the agent's call waits: Retry once fixed,
  Run fix (`netbird up`, a profile switch, or a check's `run` command), or Stop with a message
  the agent receives. One dialog at a time across processes; `alert`, `alert_timeout` and
  `DBMAP_ALERT` set it; never shown to a person at a terminal or by `ping`.
- `make leaks`, part of `make check`: private names listed outside the repo never reach a file
  or a commit message.

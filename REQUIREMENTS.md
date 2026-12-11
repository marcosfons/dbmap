# dbmap requirements

dbmap is one global command (`~/.local/bin/dbmap`) that AI agents and people use to reach
databases: look up names, run read-only queries, wait for a value, check health. It replaces the
per-folder `bin/q` scripts (bash, Python and TypeScript ones, and a lab's tools for an external
database); where they come from and what was measured about them is in
[docs/background.md](docs/background.md).

**The measure of every feature: fewer tool calls to reach the answer.** Each agent tool call
re-reads the whole conversation, so a second call costs far more than a longer first answer.
Measured on a TypeScript q (263 calls, 35 sessions): 16% of calls only found or fixed a name, 80% of
outputs were piped through `head`/`tail`/`grep`, 14% of calls failed, and agents retyped long
queries after errors. Every requirement below is there to remove one of those calls.

**Milestone**: **v1** = the first complete version (Postgres, SQLite, SQL Server, the Protheus
dictionary, database knowledge, health), **v2** = next, **later** = written down, not planned yet.
Releases before v1 is complete are 0.x (0.1.0 is the first).

**Status**, kept current with every change: **[done]** works and is tested, **[partial]** some of
it works (what is missing follows), **[improve]** works but is bad in a way that matters,
**[missing]** not started.

## Where it stands (0.3.0)

- Built: projects and discovery, config and secrets, routes (tunnel, exec, NetBird and custom
  checks, diagnosis), Postgres (pgx, psql over ssh, libpg_query) and SQLite, safe reads,
  batches and scripts, self-healing names and hints, lookups, plans, writes and `try`, `wait`,
  `delta`, migrations, notes, meanings, history, help; SQL Server (E6, reads, lookups and
  plans on a real instance).
- The person is alerted on their desktop when a route is down and can Retry, Run fix or Stop
  with a message while the agent's call waits (R11); public examples are a fictional shop and a
  leak check keeps private names out of the repo (N5, N10).
- Biggest gaps for v1: the Protheus dictionary (K8), the rest of the health checks (H4),
  naming patterns (K10), schema snapshots (K7), a map of an area (K11), end-to-end runs with
  real models (N9).
- What acts on a table (K12): `t` shows triggers, RLS and what uses it, `around` the whole of
  it, bookkeeping triggers folded; tried on Postgres, SQLite and a real SQL Server instance.
- Known bad: timestamps print as wide ISO JSON (A2).
- 0.3.0: where a name is used in code (K13), the server in one call (K14), "hidden" told from
  "none" under RLS (A17), updates and stale agent instructions (P13).

## 1. Agent ergonomics (the core)

- **A1 v1 [done]** One call answers one question: many items per call (names, statements split
  on `;`, a script on stdin), four at a time, printed in order under `== item`. One failing
  item never stops the others; the exit code says if any failed. A script line may be written
  like a command line: flags anywhere on it, the statement of `plan`, `wait` or `delta` quoted.
  Envs on the command line before a script (`dbmap prod <<'Q'`) hold for its lines.
- **A2 v1 [improve]** Output sized for a model: rows, cell width and characters per table are
  capped, and every cut says how to get more. Improve: timestamps print as JSON ISO
  (`2026-10-28T07:07:28.423891+00:00`), wider than needed; a zero-row result prints
  `(no rows)` without its column names.
- **A3 v1 [done]** Output ends with `(dbmap: 3.1k chars, read it whole)`; help and the prompt
  say pipes and `2>&1` are not needed. A global agent rule like "pipe long output through tail"
  needs an exception for dbmap, or agents keep piping: the README says so.
- **A4 v1 [done]** Filters inside the tool replace `| grep`: `c TABLE col...`, `fn X -g pattern`,
  `help TOPIC`.
- **A5 v1 [done]** Comments cut to ~100 chars with `…`; whole with `--comments`.
- **A6 v1 [done]** No noise: no SQL echo for a single item, no history ids, no decorative lines.
- **A7 v1 [partial]** A failed query answers with what fixes it: tables named like a wrong one,
  close columns, where a column really lives and how it joins, the columns of every table it
  names and the keys between them, missing FROM names, ambiguous columns, timeouts, operators.
  Missing: broken constraints (the check/FK/unique key read plainly, the failing values),
  missing grants (what the role has), function signatures in the hint itself. Improve: partman
  `template_*` tables show up among "is a column of".
- **A8 v1 [partial]** Self-healing reads: when a read fails on a name and exactly one fix exists
  (one table with that name in any schema, else one table a small edit away, in the schema
  written if any; one column of the right table a small edit away),
  dbmap reruns the fixed query and prints `-- ran with a → b`. Never for writes or with two
  candidates. Done for Postgres (spans from libpg_query, tested on real data); missing for
  engines without a parser (SQLite: hints only).
- **A9 v1 [done]** `c` marks foreign keys (`customer_id bigint → crm.customer`) so the agent
  asks for every table it needs in one call.
- **A10 v1 [done]** Callable from any folder; finds its project itself (section 2).
- **A11 v1 [partial]** Help is ~2.3k chars, topics one screen, `dbmap prompt` the CLAUDE.md
  snippet (~2.4k chars), installed in the CLAUDE.md of the projects that have a `dbmap.toml`.
  Missing: the projects without a config yet.
- **A12 v1 [partial]** Works for small models on low effort: few verbs, forgiving parsing (SQL may
  start with `--`, env words anywhere, flags anywhere, "did you mean" for commands). Missing:
  trying it with a small model on low effort and fixing what it trips on.
- **A13 v1 [done]** Machine formats `-j`, `-c`, `-t`: every row (1000 unless `-n`), notes on stderr.
- **A14 v1 [done]** `-x` expanded display, automatic for one wide row.
- **A15 v2 [missing]** `@N` reruns a history entry, `@N old=new` with a substitution (only if it
  proves useful: agents rarely remembered ids in q).
- **A16 v1 [done]** `-o FILE`: every row (100k unless `-n`, values uncut) to the file, in the
  format its extension names (.csv, .json, .tsv, else a table) or `-j/-c/-t`; the screen gets one
  line with rows, columns, path and size. A second item of the call writing the same path gets
  `name-2.ext`.
## 2. Projects, discovery and configuration

- **A17 v1 [done]** An empty answer under row-level security says so (Postgres): the tables whose
  policies apply to the role the query ran as, and whether a session setting was set, so an agent
  tells "hidden" from "none" before answering.
- **P1 v1 [done]** One binary, many projects. A project is a folder with `dbmap.toml`
  ([docs/config.md](docs/config.md)).
- **P2 v1 [done]** Resolution: `-P name|path` / `DBMAP_PROJECT`; otherwise the project whose root or
  `scope` holds the current folder most closely (the nearest `dbmap.toml` above is registered
  first). Parent (`~/work/shop`), child and cousin (`~/work/acme/api-server` →
  `~/work/acme/dba`) folders resolve; two equal claims are reported.
- **P3 v1 [done]** Projects register in `~/.config/dbmap/projects.toml` the first time dbmap runs
  inside them; vanished projects drop out.
- **P4 v1 [done]** Many databases per project (`[db.NAME]`, e.g. a SQL Server and a Postgres),
  each with an engine and envs (`[db.NAME.env.dev]`); default database and env; `prod` is never
  the default.
- **P5 v1 [done]** Env words anywhere: `dbmap prod "..."`, `@db`, `db.env`.
- **P6 v1 [done]** Secrets never in `dbmap.toml`: `${VAR}` from env files the config names
  (anywhere on disk, per project, database or env) or the environment; read literally, never as shell.
- **P7 v1 [improve]** No password, token or DSN in output, errors, logs or history. Improve: audit
  the messages ssh, psql and drivers return (only pgx's config error is scrubbed today).
- **P8 v1 [done]** `access = "read" | "write"` per env and user; `prod = true` marked in output.
- **P9 v1 [done]** Many logins per env (`[db.X.env.prod.users.admin]`, `-u admin`), `--role`
  (`SET LOCAL ROLE`; SQL Server `EXECUTE AS USER`), `--set name=value` session settings, and
  presets per database (`[db.X.as.NAME]`: a login, a role, settings filled from params), so
  what a tenant sees is one word: `--as tenant=ORG[,PERSON]`; `where` lists them. Tried on a
  real RLS database (the app role sees one organization of 18).
- **P12 v1 [done]** `port` takes a number or `${VAR}` from an env file, like every other key.
- **P10 v1 [partial]** `dbmap where` prints project, databases, envs, routes, access. Missing:
  `dbmap config check` (validate every env, its env files and variables, without connecting).
- **P13 v1 [done]** Updates: `dbmap update` (a `go install` binary or a clone), a daily
  background check that ends one answer a day with "X is out", and a note when a CLAUDE.md or
  AGENTS.md of the project holds an older `dbmap prompt` than this binary's (its marker line).
- **P11 v2 [missing]** `dbmap init` writes a commented `dbmap.toml` (from a `.env` when there is one).

## 3. Reaching the database (routes and preflight)

- **R1 v1 [done]** Direct: host/port, local socket host, a SQLite file.
- **R2 v1 [partial]** SSH tunnel through hops (`ssh = ["jump", "vm"]`) with the system ssh (config,
  keys, agent, ProxyJump), one master per hop chain (ControlMaster, 30 min), forward on a port
  derived from the destination. Implemented; missing: a test against a real tunnelled server
  (a server behind a jump host, a standby behind an allowlist), and checking the forward
  survives ControlPersist.
- **R3 v1 [done]** Remote exec: psql run on a host over ssh (`docker compose exec`), tested on
  a real dev VM; same read-only SQL as the TCP path.
- **R4 v1 [done]** A dead route reported fast: the env's `needs` run beside the first attempt (a
  pass is cached a minute; a failed connection asks again without the cache), and one that is
  down while the attempt is still going after 1.5 s is the answer. After a failure the path is
  diagnosed before any retry, and only a failure nothing explains is retried. Measured on dead
  addresses: a VPN check down 1.5 s (was 11 s), an ssh hop 5 s (was 10 s, and on the psql route
  it surfaced as a query error), a direct host 5 s (was 14 s). Routes through ssh check the
  shared master up front, and a route error after connecting is still a CANNOT REACH block.
- **R5 v1 [done]** A dead route is addressed to the person: exit 3, `CANNOT REACH db.env - what`,
  why, the fix command, and "agent: stop and ask". The person also sees it on screen (R11).
- **R6 v1 [done]** Classified: VPN down or on the wrong NetBird profile or session expired, custom
  check down, hop unreachable, DNS, ssh login refused, host key, tunnel up but server not
  answering, login refused, database missing.
- **R7 v1 [partial]** Transient failures retried before reporting: connecting is retried once.
  Missing: retry of a statement cancelled by a hot standby's recovery conflict (SQLSTATE 40001,
  "conflict with recovery" on a hot standby) and of a connection dropped mid-call.
- **R8 v1 [done]** Connect timeout 5 s, statement timeout 120 s (per env, `--timeout` per call),
  lock timeout 2 s on Postgres.
- **R9 v1 [done]** `dbmap ping` checks every env of a database in parallel, with its preconditions.
- **R10 v1 [missing]** VPN client checks built in for clients other than NetBird (macOS
  `scutil --nc`, WireGuard, OpenVPN, Tailscale), like NetBird's; today each needs a
  `[check.NAME]` command with its `run`.
- **R11 v1 [partial]** The person fixes a dead route while the agent waits, instead of the agent
  ending its turn: when stdout is not a terminal and there is a desktop, a dialog shows the block
  with **Retry** (connect again; still down shows the new reason), **Run fix** (when the fix is a
  safe command: `netbird up`, a profile switch, a check's `run`) and **Stop** with a message the
  agent receives as `person: ...` plus "do not retry". It closes after `alert_timeout` (60 s,
  under an agent's 2 min tool call). One dialog at a time across processes; calls that waited
  take its answer for the same target. `alert = "notify" | "off"`, `DBMAP_ALERT`; `ping` never
  asks. Done on macOS (osascript), tested by hand on the timeout path. Missing: Retry and Run fix
  tried in a real outage; the Linux path (zenity, notify-send) untried; the time spent waiting
  for the person told to the agent when Retry worked.

## 4. Engines

- **E1 v1 [done]** One CLI over engine modules: shared core (`Read`, `Write`, `Catalog`,
  `Fingerprint`), optional abilities by interface (`Planner`, `Routines`); a missing one says
  `plan: not supported on sqlite`.
- **E2 v1 [done]** Engine-specific features are expected; they share flags and output, not semantics.
- **E3** Priority: Postgres **v1 [done]**, SQLite **v1 [done]**, SQL Server **v1 [partial]**
  (E6), MySQL **later [missing]**.
- **E4 v1 [partial]** Postgres: pgx for TCP, psql for exec routes. Missing: psql meta commands
  (`\set`, `\gset`) in `try` scripts on the psql route (q.ts supported them); the psql route
  cannot tell NULL from '' in utility results (SHOW).
- **E5 v1 [done]** SQLite opened read-only (`mode=ro`, `query_only`) unless the env allows writes.
- **E6 v1 [partial]** SQL Server through `go-mssqldb`. Done and tried on a real 2019 instance
  (23 databases, read-only login): reads in their own session, in a transaction always rolled
  back, `SET LOCK_TIMEOUT 2000`, the server stopping at the row limit (`SET ROWCOUNT`), the
  env's timeout; `-d DB` picks a database per call with its own catalog and connection;
  values printed plainly (decimals, uniqueidentifiers, dates without zero parts, binary by
  size); errors with their number, line when it says something, and the same hints as the
  other engines (tables named like it, did you mean, the columns of what it names); `params`
  for encrypt and trust, a TLS failure reported as a block naming the setting; catalog from
  `sys.*` (rows, size, comments, keys, indexes with INCLUDE and filters, checks); `fn` from
  `OBJECT_DEFINITION`; `plan` estimated (`SHOWPLAN_XML`) and actual (`-a`, `STATISTICS XML`,
  rolled back) with self cost, misestimates, warnings and the server's missing indexes;
  `--role` as `EXECUTE AS USER`, `--set` as `sp_set_session_context`. Missing: writes and `try`
  tried on a scratch SQL Server (never on a real one); `db.schema.table` names in lookups (`-d`
  only); health from DMVs (H4: what the old Python tools' health, lock, profile and benchmark
  scripts did); `sqlcmd` over ssh as an exec route; SQL classified by the server (N8): today
  statements are split on `;` and classified by their first word, which only shapes messages
  (the login and the rollback are the guard).

## 5. Reading safely, writing deliberately

- **S1 v1 [done]** Reads: one statement per `READ ONLY` transaction, rolled back, with timeouts;
  rows come through a cursor, which also refuses a data-modifying `WITH`.
- **S2 v1 [done]** Writes only with `--write` on `access = "write"`; DDL also `--ddl`;
  UPDATE/DELETE without WHERE also `--all-rows`; production refused unless `allow_prod_write`.
- **S3 v1 [done]** `try`: files and SQL in one transaction that always rolls back; an error names
  the file and line. Tested on SQLite and on Postgres (`make itest`).
- **S4 v1 [done]** Row cap in the database; long values cut in Postgres with their real size
  (`…[2 MB]`); SQLite cuts after reading.
- **S5 v1 [done]** `no_ddl = true` (vendor schemas like an ERP's) refuses schema changes, even in `try`.

## 6. Schema knowledge

- **K1 v1 [done]** Lookups: `t` (table: columns, keys, indexes, checks, and what acts on it, K12;
  `t SCHEMA` lists a schema), `c` (columns, one line each), `find` (regex over tables and
  columns), `fn` (source of functions, procedures, views and triggers, several names per call;
  SQLite: views and triggers).
- **K2 v1 [done]** The catalog is cached per project/db/env in `~/.cache/dbmap/catalog`, outside
  projects, loaded only by commands that need it.
- **K3 v1 [done]** A stale cache never steers the model: lookups verify the cache by fingerprint
  (cheap) before answering; a name the cache lacks triggers one live refresh; rewrites are
  proven by rerunning; cached answers when the database is down say their age; `--offline`.
- **K4 v1 [partial]** Refresh only when the fingerprint changed; one catalog per database of an
  instance (`-d`), read only when a call needs it. Missing: per schema or per table reads for
  huge databases: an ERP database with ~10k tables takes ~60 s and 23 MB on its first lookup
  (later ones read the cache in under 0.1 s).
- **K5 v1 [done]** Notes per database (`notes = "notes/tms.md"`): the part before the second
  heading prints the first time an agent session touches that database; `dbmap notes [db]`
  prints it whole. Improve later: shown only when a session id is known (Claude Code's).
- **K6 v1 [done]** Meanings: `dbmap mean TABLE[.COL] "what it is"` records a meaning confirmed
  against real rows with the date in the project's `meanings.tsv` (db, name, meaning, date);
  `t`, `c` and `find` show it with `[checked]`.
- **K7 v1 [missing]** Schema snapshots in the project (`schema_dir`, like a `postgres/schema` folder,
  with `<schema>.proposal.sql`) as a second source: comments, grants, RLS as written, the
  proposal of a table, and a mark when snapshot and live disagree (q.ts's `t -p`, `live`).
- **K8 v1 [missing]** Protheus (the TOTVS ERP, on SQL Server): tables do not carry the name of
  what they store; the dictionary does. dbmap reads it so names work like any other database:
  SX2 (table code to name and physical table, `SA1` → `SA1010`, the suffix is the company), SX3
  (fields: title, description, type, size, combo values `X3_CBOX`), SIX (indexes), SX9
  (relations). `find cliente` finds `SA1010`; `c SA1010` shows each field's title and allowed
  values; hints know the conventions: `D_E_L_E_T_ = '*'` marks deleted rows, `R_E_C_N_O_` is the
  row id, `*_FILIAL` the branch. Verify on the instance where the dictionary lives (in the
  database in recent releases) before building. The schema is vendor-owned: `no_ddl`.
- **K9 later [missing]** Offline catalog export to TSV (like the external database lab's `schema/*.tsv`
  and `bin/t`), for people without access.
- **K10 v1 [partial]** Database knowledge store: what an agent learned about one database, kept
  in the project, so the next session does not rediscover it. Done: notes (structure, what to
  read first), meanings (confirmed), and findings (`dbmap learn [@db] "... (checked: how)"`,
  dated in `learned.tsv`, the newest 8 shown with the notes on a session's first touch and all
  of them in `dbmap notes`). Missing: naming patterns of external schemas (`dt_` date, `ds_`
  description, `cd_` code; Protheus field prefixes) used by `find` and the hints to map a
  concept to columns. Knowledge points the way; it never answers instead of the database.
- **K12 v1 [partial]** What acts on a relation, in the lookup itself: before a write the agent
  needs what it sets off, and the logic of a schema often lives in views, functions and jobs
  around its tables rather than in the tables. `t` adds one line each: triggers (event, WHEN,
  the function), rules, RLS (enabled, forced or the owner bypassing it, no policy) and its
  policies, keys of other tables that cascade from it, what a view reads, and who uses it:
  views, routines and trigger functions on other tables that write it, read it or only name it
  (dynamic SQL), and scheduled jobs that run them (pg_cron, TimescaleDB policies and jobs, SQL
  Agent). Bookkeeping triggers fold into one line that still names them: a PL/pgSQL function
  that only sets columns of the new row from no table (updated_at, an id), one named like an
  audit, history or timestamp, one function on 5 or more tables. `around TABLE` prints each
  whole: trigger definitions with the source of the function they run (bookkeeping ones point
  to `fn`), policies, owner and grants, a view's definition, every user, and one `dbmap fn ...`
  line for all their sources. Postgres: catalog and pg_depend; routine bodies read by
  PostgreSQL's parser (SQL functions, PL/pgSQL statements and expressions), so a write is a
  statement whose target is the table and a mention is the qualified name in text only. Tried on
  a real Postgres (hundreds of shared audit and sync triggers, forced RLS, pg_cron and
  TimescaleDB jobs). SQL Server: `sys.sql_expression_dependencies` with
  `dm_sql_referenced_entities` telling writes from reads, security policies, grants, msdb job
  steps; tried on a real instance, where a login without the dependency views still gets
  triggers, policies, grants and jobs, and a note says what it could not read. SQLite: from the
  stored SQL (no parser: a write by statement shape, else a mention). Missing: event triggers, publications and column grants
  (Postgres); jobs of a pg_cron installed in another database; dynamic SQL that builds the name
  (`format('%I', ...)`) is not found; SQLite bookkeeping found only by name or a single
  self-update.
- **K11 v1 [missing]** A map of an area in one call (q.ts `map`): each table of a schema on one
  line with rows, size, indexes and what it is; a table with what points at it and what it
  points at; `--sample` 3 rows of each.

- **K13 v1 [done]** Where a name is used in code: `find` also searches the source of functions,
  procedures, views, triggers and row-level policies (Postgres), each hit with its line numbers,
  so an agent never greps schema files or reads every body to find a column's users.
- **K14 v1 [partial]** The server in one call (`server [PATTERN]`): version, the login's rights,
  key and changed settings, extensions. Postgres only; SQL Server missing.

## 7. Saved queries

- **Q1 v1 [done]** Saved queries per database (`queries = "folder"`): `dbmap NAME k=v` runs
  `folder/NAME.sql` with psql's `:'name'`, `:"name"` and `:name` (strings, comments, dollar
  quotes and casts untouched); the leading comment is its help and may set `title`, `default`
  parameters, `timeout` and `role`; `dbmap queries [WORD]` lists them with their parameters, one
  match with its whole help. Commands, envs and SQL are never taken for a name; a parameter is
  read before SQL (`table=x`). On SQL Server a file is one batch with all its result sets. Used
  on two real query folders (Postgres checks with defaults; T-SQL batches).
- **Q2 v2 [missing]** `flags`: saved checks that point at what looks wrong, each with the number
  that tripped it (the TypeScript q's `flags`); merges with H4.

## 8. Waiting, polling and comparing (no `sleep` loops)

- **W1 v1 [done]** `wait`: rerun a query until `--until "OP VALUE"`, `--change` or `--stable N`,
  every `--every` (5 s), bounded by `--timeout` (90 s, under an agent tool call's own 2 min),
  printing only changes.
- **W2 v1 [done]** `--errors N`: route failures in a row retried before giving up.
- **W3 v1 [done]** `delta`: run twice `--after 30s`, per row the change and the rate per second,
  still rows counted.
- **W4 v2 [missing]** Without polling where the engine allows: Postgres `LISTEN` on a channel.
- **W5 v2 [missing]** `--expect "count = 0"` on any query, failing the item when not met (scripts
  that check a migration or an import).

## 9. Migrations

- **M1 v1 [done]** `mig`: versions applied on the env against the project's files: count and
  newest, files not applied, applied with no file.
- **M2 v1 [done]** Warns when the migrations checkout is behind its upstream (as of the last fetch).
- **M3 v2 [missing]** Read a migration against the database's current state: what it touches, what
  already exists, whether it would apply.
- **M4 later [missing]** Squash: one migration equivalent to many, from the live schema.

## 10. Performance and health (first glance, deterministic)

- **H1 v1 [partial]** `plan`: estimated, analyzed (`-a`), summary (`-s`: time, rows, buffers, hot
  nodes, warnings for seq scans that filter most rows, 10x misestimates, spills to disk, stale
  visibility map, no partition pruning), `--full` raw. Analyzing a write runs it rolled back.
  Missing: generic plans for `$1` parameters, `-o` to write a big plan to a file, `stmt QUERYID`
  (a pg_stat_statements entry with its generic plan), plans as a role/tenant (P9 presets).
- **H2 v1 [done]** `bench "A" "B" -r 5`: rounds alternating which variant goes first; median,
  min and max of the time the server measured (Postgres EXPLAIN ANALYZE, SQL Server STATISTICS
  XML with CPU), pages read, rows, and whether the variants return the same rows (as sets, up to
  10k); wall time on engines without a server measure. Reads only.
- **H3 v1 [done]** `stats TABLE`: Postgres size (heap, indexes), estimated rows, partitions
  folded, seq vs index scans, writes and HOT updates, live and dead rows, changes since analyze,
  last vacuum and analyze, each index's size and scans summed over partitions and TimescaleDB
  chunks (a chunk's index folds into the hypertable's by name), a function's
  calls and times; SQL Server rows, sizes, partitions, statistics date, each index's seeks,
  scans, lookups and writes since the restart, a procedure's runs.
- **H4 v1 [partial]** `health [area|check]`: each check one read-only query with its rule,
  run side by side (each bounded at 20 s); findings worst first with the number that tripped it
  and the next command, the clean checks in one line, the ones that could not run and why, and
  what each cannot know. Postgres (21): invalid, unused (partitions folded, chunks skipped),
  duplicate and foreign-key indexes (a selective leading column counts), no primary key, dead
  rows, stale statistics, wraparound, long transactions, blocking, connections, replication
  slots, sequences, cache hits, temp spills and top statements, pending restart, RLS without
  policies, login superusers, WAL archive, TimescaleDB jobs. SQL Server (10): blocking, long
  transactions, last backups, parallelism defaults, top waits, top statements by CPU, missing
  and unused indexes, big heaps, stale statistics; the last four read one database, which the
  output names, and their next command keeps `-d`. Tried on three real servers (it found a
  97%-dead table, 194 GB of temp spills, a transaction open 2 days, 2 GB of unread indexes).
  Missing from docs/health.md: column types, alignment, partition coverage, chunk sizes,
  autovacuum settings, WAL rate, pg_stat_io, settings vs the machine, pg_hba and SSL, grants
  and SECURITY DEFINER, audit; SQL Server's equivalents of those.
- **H5 v1 [partial]** Statement analysis from pg_stat_statements and SQL Server's plan cache:
  `health statements` shows the top five by time or CPU and the temp spills; `delta` covers
  windows by hand. Missing: a `top` with every column (mean, max, rows per call, I/O, WAL) and
  snapshots kept between calls for a window.
- **H6 v2 [missing]** Host and backup checks over ssh: pgBackRest, WAL archive lag, disk, memory,
  container limits, the Postgres log by message (what the old tools' host, backup and log
  scripts did).
- **H7 later [missing]** Trends: keep check results to compare over time (growth, bloat drift).
- **H8 later [missing]** A web console like the TypeScript q's (checks side by side across
  envs, charts), if agents and people still want it once `health` exists.

## 11. History and measurement

- **B1 v1 [done]** Every item appends to `~/.local/state/dbmap/history.jsonl`: time, agent session,
  project, target, command, SQL, ok/error kind, rows, output chars, duration, items in the call,
  whether stdout was a terminal. Never secrets.
- **B2 v1 [done]** `dbmap h` lists this session's recent entries; `h failed`, `h slow`, `h TEXT`.
- **B3 later [missing]** Benchmark of the tool: calls per task, retries after errors, piped calls,
  chars per call, rewrites that saved a call, compared across versions, from history plus
  Claude Code transcripts (an agent's `| head` cannot be seen from inside: the tool's stdout is
  a pipe either way). The scripts of the first analysis are described in docs/background.md.

## 12. Non-functional

- **N1 [done]** Starts in under 10 ms; lookups verify the cache with one cheap query.
- **N2 [done]** One stripped binary (~20 MB: PostgreSQL's parser and pure Go SQLite inside), no
  runtime, no per-project dependencies; `make install` links it into `~/.local/bin`.
- **N3 [partial]** Readable code: small packages, one job each, no dead code, comments say why.
  Tests for config, catalog, engine, the Postgres parser, route (the block, alert mode and
  answers, checks), the SQL Server engine's values and plans, and the CLI (on SQLite).
  `make itest` runs the whole stack on a throwaway Postgres in Docker, over pgx and over psql
  run by a command: fixes, hints, keys, write consent, `try` file:line and rollback, plans,
  `wait`, `-d`, presets under RLS. Missing: tests for render and the SQLite engine; a scratch
  SQL Server for its write path.
- **N4 [done]** Exit codes: 1 an item failed, 2 the call or config is wrong, 3 a route is down.
- **N5 [done]** Privacy: the repo is public, so real projects, companies, VPNs, hosts, paths,
  configs, schemas, credentials and data never go in code, tests, docs, commit messages or
  release notes. Real context lives in the gitignored `private/` folder; `make leaks` (part of
  `make check`) refuses the patterns in `private/leaks.txt` in every file and commit message.
- **N6 [done]** Concurrent sessions: shared files written atomically or appended under a lock;
  introspection of a target runs once under a lock while others wait and reuse it;
  per-session state keyed by the session.
- **N7 [done]** Dependencies at their latest release (`make deps` lists newer ones).
- **N8 [partial]** SQL is understood by the engine's own parser, never by regexes: Postgres
  through libpg_query (done); name resolution through the server's catalog; SQL Server through
  the server (`SET PARSEONLY`, `sys.dm_exec_describe_first_result_set`, `SHOWPLAN_XML`) or
  Microsoft's ScriptDom (missing, with E6). Text heuristics only route command-line words and
  serve engines without a parser, and never decide safety, which the database enforces.
- **N9 v1 [missing]** End-to-end runs with real models (a small one on low effort too, A12)
  against the owner's own databases: tasks, calls per task, failures, piping, measured per
  version (B3). They live in `private/e2e`, never in the public repo; public tests build their
  own scratch SQLite (and, with N3, a disposable Postgres) from the fictional schema of N10.
- **N10 [done]** Public examples mean something without being anyone's: a fictional shop
  (`crm.customer`, `sales.invoice`, `sales.invoice_line`, `sales.payment`), companies like Ana
  Co and Bruno Ltd, hosts like `dev-vm` and `erp.example`, NetBird profiles like `acme`, paths
  like `~/work/acme`. README, help, docs and tests use only these.

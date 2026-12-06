# Background

Where dbmap comes from, what was measured, and why it is built the way it is. What dbmap must
do is in [REQUIREMENTS.md](../REQUIREMENTS.md); this file keeps the context behind it (IDs point
there).

## What the owner asked for

- One global command for AI agents to reach databases with fast exploratory search and easy
  queries, replacing the per-folder tools below and supporting every feature they have.
- Above all, **fewer tool calls**: every agent call re-reads the whole context, and most extra
  calls were mistakes in names, lookups and retries.
- Fast, reliable, extensible; modular per engine with engine-specific features allowed
  (Postgres first, then SQLite, SQL Server, MySQL later); one CLI.
- No big per-project `venv`/`node_modules`; dependencies kept current (N2, N7).
- One binary called from anywhere: projects found from where it is called, including parent and
  cousin folders (P2); envs kept outside a central readable store, configs point at env files (P6).
- Routes of every kind: local, ssh tunnels, several hops, NetBird, other VPN clients; when the
  route is down the tool tells the person why and what to run, before the model reads anything,
  and lets the person fix it and retry while the agent's call waits (R4-R6, R11).
- Introspection cached outside the projects, fast and lazy, never steering the model wrong (K2,
  K3); useful for huge instances (a SQL Server with many databases) and metadata-driven schemas
  (an ERP that names its tables by code, K8).
- Per-database knowledge for external schemas that look nothing like your own (K5, K6, K10).
- Waiting without `sleep`: rerun, expected value or change, timeout, tolerated failures (W1-W5).
- Multiple users, read-only vs write, dev/prod as separate connections, migrations folders that
  may be outdated (P8, P9, M1-M4).
- Performance and health analysis: deterministic first glance over the long list in
  [health.md](health.md), knowing that growth is not deterministic (H1-H8).
- A short prompt for CLAUDE.md and a help that agents read whole without grep or tail (A3, A11).
- Later: a benchmark of the tool itself from its usage (B3).
- Several agent sessions use dbmap at the same time (N6).
- SQL understood by the databases' own parsers, never by hand-written parsing (N8).
- A clean, simple structure (few folders), readable and maintainable code.

## The tools dbmap replaces

Before dbmap, each project had its own `bin/q`:

| Tool | What it has that matters |
|---|---|
| a bash `q` over psql | saved queries by name (`queries/x.sql`), `-c` CSV, `-s` save to `results/`, `-t` tuples; a `tunnel` script (ssh -L with a control socket); read-only user, 15 s timeout |
| a Python `q` (pymssql) with a psycopg twin | SQL Server and Postgres in one folder; `-d DATABASE`; saved queries; `-c`, `-s`, `-t`; read-only logins; scripts for health, locks, plans, profiles, benchmarks, backups and host checks (E6, H6) |
| a TypeScript `q` (node) | the most complete: schema from `.sql` snapshots (`t c i k`, `t -p` proposals, `fn`, `find`, `grep`), `map`, queries over ssh + `docker compose exec psql`, batching and `<<'Q'` scripts, sized output, error hints, `--write/--ddl/--all-rows`, `try` with rollback and psql meta commands, `plan -a -s/--full`, `bench`, `stats`, `stmt`, saved checks and `flags`, `mig`, history with `@N`, `--org/--role/--as` for RLS; a companion web console, snapshots, host resources and logs |
| a lab's `q`, `t`, `schema` for an external database | live read-only queries through an ssh tunnel; an offline catalog in `schema/*.tsv` refreshed by `schema`; `meanings.tsv` (a meaning recorded only after real rows confirmed it); `t` searches it offline |

## The external database example

A partner's system on a Postgres hot standby, reached with a read-only login. Only allowlisted
addresses reach it, so a laptop goes through an ssh tunnel via a VM. Its names, keys and types
look nothing like the team's own (`dt_` dates, `ds_` descriptions, `cd_` codes). What worked: the
catalog kept offline, meanings recorded only once confirmed against real rows, an offline
search, and live queries for anything that matters, so a stale copy never steers the answer.
Traps found there (duplicate rows in a payments table) must stay known to the next session. An
ERP whose tables are named by code, with a dictionary saying what each holds, is the same
problem harder. Each external database gets its own small notes, loaded on demand when the
agent touches it: how the schema is organised, which metadata table to read first, the traps
already found (K5, K8, K10). Hot standby queries can be cancelled by recovery conflicts, which
must be retried, not reported (R7).

## What was measured on the TypeScript q (263 calls, 35 sessions)

Baseline: the shell q tools, 2,078 calls in 100 sessions. Output per call (median/p90/max):
TypeScript q 1.4k/4.3k/9.8k chars, shell 0.8k/3.5k/25.7k. Calls per session 7.5 vs 20.8. Database
lookup calls per session went from 10.9 to 8.1 with q; characters per session stayed about the
same (13.5k to 13k). Never used: `@N`, `h`, `map`, `bench`, `stats`, `grep`, `-x`.

| Finding | Where it went |
|---|---|
| 212 of 263 calls piped through head/tail/grep/cut, because a global CLAUDE.md rule said "pipe through tail -n 40"; 47 of 89 `head -N` probably cut the output, sometimes the fix hints | A2, A3 (footer line, prompt) |
| `| cut -c1-150` because column comments made lines wide | A5 |
| `| grep` to pick one column or one help topic; `fn ... | head -150` | A4 |
| 37 errors (14%), ~20 guessed names; one table guessed in the wrong schema 8 times though it was the only table with that name | A8 (now fixed in the same call) |
| Retyping long queries after errors (22 of 80 back-to-back pairs repeated 150+ chars) | A8; A15 if still needed |
| `-- @N` footer and SQL echo nobody read; agents added `grep -v "^--"` | A6 |
| `cd .../database &&` on 234 of 263 commands; `2>&1` on 246 though q wrote nothing to stderr | A10, A3 |
| Lookups one table at a time (17 lookup → lookup pairs), lookup then query (12 pairs) | A9, prompt: "write the SQL straight away" |
| A counter column lived in a sibling table; the hint only showed the named table's columns | A7 ("is a column of ... joins by") |
| `sleep 45` polling an import | W1 |
| Output size and piping not recorded, so the next review needed transcript parsing | B1, B3 |

## Design decisions

- **Go**: one static binary with no runtime, ~10 ms startup, mature drivers for Postgres (pgx),
  SQLite (modernc, pure Go), SQL Server (go-mssqldb) and MySQL; Go's module cache is shared, not
  per project. Rust was the alternative, with weaker SQL Server support and slower iteration.
- **The databases' own understanding of SQL**: Postgres's parser is compiled in (pg_query_go,
  libpg_query) for splitting, classifying and locating names; which table a column belongs to
  comes from the catalog or the server; SQL Server will use the server itself (N8). Hand-written
  parsing was rejected as error-prone.
- **Two transports, one behaviour for Postgres**: pgx over TCP, or psql over ssh for servers with
  no port open (Postgres in Docker on a VM, reached with `docker compose exec`). Both
  send the same SQL: a READ ONLY transaction, a cursor over a JSON-wrapped row so the server stops
  at the limit, cuts long values with their size, and keeps repeated column names.
- **System ssh, not an ssh library**: `~/.ssh/config`, keys, agent and ProxyJump behave exactly as
  in a terminal; ControlMaster shares one connection across calls and sessions.
- **Diagnose after a failure**: the happy path pays nothing; only a failed connection runs the
  preconditions and probes (R4 lists what still needs to be faster).
- **The person fixes the route inside the agent's call**: an agent that reads "CANNOT REACH"
  ends its turn, the person fixes the VPN, and a new turn re-reads everything and retypes the
  query. A dialog that waits (bounded under the agent's own tool timeout) with Retry, Run fix and
  Stop turns that into the same call (R11).
- **Catalog fingerprint**: one cheap query (catalog row versions) decides whether the cached
  catalog is still true, so lookups are both live and fast.
- **Everything an agent needs on stdout**: agents read stdout and stderr together anyway, and
  notes on stderr made them add `2>&1`; machine formats are the exception.

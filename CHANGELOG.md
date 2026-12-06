# Changelog

All notable changes to dbmap. Versions follow [Semantic Versioning](https://semver.org);
`dbmap version` prints the current one. What is still missing is tracked in REQUIREMENTS.md.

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

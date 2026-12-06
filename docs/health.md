# Health checks

`dbmap health [area...]` runs deterministic checks and prints findings: severity, the number that
tripped it, and the next command to look closer. A check reads catalogs and statistics views only
(no `count(*)` on big tables, no locks held) unless marked **heavy**, which needs `--heavy`.

What a first glance cannot know, and every report says so where it matters:
- Counters count since their reset (pg_stat_statements, pg_stat_*): a quiet table may be new.
- Today's sizes say nothing about tomorrow's growth: a 10k-row table that gains 1M rows a day is
  only visible with `delta` or kept snapshots (`H7`).
- Estimates (bloat, rows) come from statistics that may be stale; the check says so when
  `last_analyze` is old.

Each check is one entry: id, area, engine, query, rule, severity, help. Postgres first; SQL Server
equivalents come with its engine. Status: **v1** first version, **v2** next, **later**.

## Queries (`statements`)

- v1 Top statements from pg_stat_statements by total time, mean, max, min, stddev, calls, rows per
  call, shared/local/temp blocks, WAL bytes, plan time; p90/p95 estimated from mean and stddev.
- v1 Statements returning many more rows than their callers likely use (rows per call high, mean
  row width wide): "returns more data than needed" candidates.
- v1 Statements with temp file use (sorts/hashes spilling: `work_mem`).
- v2 Lock wait time per statement (needs pg_stat_statements 1.11+ / log_lock_waits from logs).
- v1 pg_stat_statements missing, not in `shared_preload_libraries`, or full (`pg_stat_statements_info.dealloc`).

## Indexes

- v1 Unused indexes (idx_scan = 0 since reset), excluding unique/PK, with their size.
- v1 Duplicate and redundant indexes (same columns, or a prefix of another).
- v1 Missing index candidates: tables with high seq_scan × rows read and few index scans.
- v1 Foreign keys without an index on the referencing columns.
- v1 Index sizes and index-to-table ratio.
- v2 Index bloat estimate (btree, from statistics); **heavy** exact with pgstattuple.
- v1 Invalid indexes (failed CREATE INDEX CONCURRENTLY).

## Tables and storage

- v1 Table size, rows (estimate), row width, TOAST size, growth since the last snapshot.
- v1 Table bloat estimate and dead tuple ratio.
- v1 Tables unused (no scans, no writes since reset) and tables with no primary key.
- v1 Column datatypes worth changing: `varchar(n)` vs `text`, `timestamp` without time zone,
  `int` primary keys near overflow (sequence close to max), `numeric` without scale for money,
  `json` instead of `jsonb`, wide text in hot tables.
- v1 Column alignment padding (ordering wasting bytes per row) for big tables.
- v2 Naming that breaks the database's own pattern (column suffixes, plural/singular, case,
  `_id` vs `_uuid`), learned from the majority of the database itself.
- v1 Sequences close to their limit.

## Partitioning and TimescaleDB

- v1 Partitioned tables: partition count, sizes, default partition holding rows, missing future
  partitions.
- v2 Partition pruning: statements touching all partitions (from plans of top statements).
- v1 TimescaleDB: hypertables, chunk sizes vs memory, chunk interval, compression ratio and
  uncompressed old chunks, retention policies present.
- v1 TimescaleDB jobs: failed or late jobs, job history errors, job history growth and its cleanup.

## Maintenance (vacuum, analyze, WAL)

- v1 Tables never vacuumed/analyzed or long since, dead tuples above threshold.
- v1 Autovacuum settings per table and global, workers saturated, wraparound age
  (`age(datfrozenxid)`, `relfrozenxid`) with distance to the forced shutdown.
- v1 Stale statistics: rows changed since last analyze vs reltuples.
- v1 Long transactions and idle in transaction sessions holding back vacuum (xmin horizon),
  replication slots holding WAL.
- v1 WAL: size of pg_wal, generation rate (`delta` of `pg_stat_wal`), full page writes share.
- v2 Write amplification: UPDATEs that change nothing (n_tup_upd vs n_tup_hot_upd, triggers
  without `WHEN (OLD IS DISTINCT FROM NEW)`), HOT update ratio and fillfactor.

## Locks and activity

- v1 Current blocking chains (who blocks whom, for how long, the statements).
- v1 Deadlock count (`pg_stat_database.deadlocks`) and from logs when reachable.
- v1 Connections per state, per application, per user, against `max_connections`.
- v1 Lock contention by relation from `pg_locks`.

## Resources and cache

- v1 Cache hit ratio per database and per table/index (heap and index blocks).
- v1 I/O per table (`pg_statio_*`), checkpoints (requested vs timed), bgwriter/checkpointer
  buffers written, `pg_stat_io` on 16+.
- v2 CPU, memory and disk of the host and the container over ssh (`H6`).
- v2 Network: round trip from the client and between app and database; slow links shown.

## Configuration

- v1 Settings compared with the machine (RAM, CPUs from the host or `--ram/--cpus`):
  shared_buffers, effective_cache_size, work_mem × connections, maintenance_work_mem,
  max_connections vs real use, random_page_cost on SSD, max_wal_size, checkpoint_timeout,
  parallel workers, JIT.
- v1 Settings pending a restart (`pg_settings.pending_restart`) and whether a restart is safe now
  (active sessions, replication, long transactions).
- v1 Settings changed from the default and where (file, ALTER SYSTEM, role, database).
- v2 Trade-offs given the workload: fewer connections allow more memory per connection, etc.

## Security and access

- v1 Roles: superusers, roles that can log in, no password expiry, `CREATEROLE`/`BYPASSRLS`,
  members of powerful roles, unused roles.
- v1 `pg_hba` rules (`pg_hba_file_rules`): trust or password (non scram) methods, `0.0.0.0/0`.
- v1 SSL on and used by connections (`pg_stat_ssl`), certificate expiry where readable.
- v1 RLS: tables with policies but RLS disabled, RLS enabled without policies, tables of a
  multi-tenant schema without RLS, policies that are always true, FORCE missing for owners.
- v1 Grants: PUBLIC grants on schemas/functions, tables a role reads that it should not,
  SECURITY DEFINER functions without a fixed `search_path`.
- v2 Missing grants: the app role lacks access a table pattern suggests it needs.
- v1 Audit: pgaudit present and configured, tables with sensitive names (password, token, cpf,
  email) without audit or with broad grants.
- v1 Encryption: SSL, password encryption (scram), `pgcrypto` columns; at rest is reported as
  unknown unless the host says.

## Backups (`backup`)

- v2 pgBackRest: `pgbackrest info` over ssh, last full/diff/incr age, failures, retention.
- v1 WAL archiving: `pg_stat_archiver` last archived age, failed count; recovery point gap
  ("a failure now loses N hours of data").
- v2 Backup size and cost: repository size, WAL archive size per day.
- later Restore test age (from a configured marker).

## Compression

- v1 TOAST compression method (pglz vs lz4), TimescaleDB compression coverage, tables that would
  benefit (large, append-only, old rows never updated).

## SQL Server (v2)

- Wait stats, missing index DMVs, index usage, blocking, Query Store top queries, file growth,
  log reuse wait, backups from msdb, MAXDOP/cost threshold, tempdb files.

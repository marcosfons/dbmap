package postgres

import (
	"strings"

	"github.com/marcosfons/dbmap/internal/engine"
)

// checks are the first-glance health checks (docs/health.md). Each reads catalogs and
// statistics views only, applies its rule in SQL and returns one row per finding:
// severity, object, value, detail.
var checks = []engine.Check{
	{ID: "invalid-index", Area: "indexes", Next: "dbmap t {object}", SQL: `
SELECT 'high', i.indexrelid::regclass::text, pg_size_pretty(pg_relation_size(i.indexrelid)),
       'invalid index (a failed CREATE INDEX CONCURRENTLY?) on ' || i.indrelid::regclass::text || ': drop and build it again'
FROM pg_index i WHERE NOT i.indisvalid`},

	{ID: "unused-index", Area: "indexes", Next: "dbmap stats {object}",
		Cannot: "scans count since the statistics were reset; an index used by a monthly job looks unused",
		SQL: `
WITH ix AS (
  SELECT coalesce(pi.inhparent, s.indexrelid) AS ix, sum(s.idx_scan) AS scans, sum(pg_relation_size(s.indexrelid)) AS bytes
  FROM pg_stat_user_indexes s LEFT JOIN pg_inherits pi ON pi.inhrelid = s.indexrelid
  GROUP BY 1)
SELECT 'warn', ix.ix::regclass::text, pg_size_pretty(ix.bytes), 'never scanned, on ' || i.indrelid::regclass::text
FROM ix JOIN pg_index i ON i.indexrelid = ix.ix
JOIN pg_class ic ON ic.oid = ix.ix JOIN pg_namespace n ON n.oid = ic.relnamespace
WHERE ix.scans = 0 AND NOT i.indisunique AND NOT i.indisprimary AND ix.bytes > 8 * 1024 * 1024
  AND n.nspname NOT LIKE '\_timescaledb%' -- chunk indexes belong to their hypertable
ORDER BY ix.bytes DESC LIMIT 10`},

	{ID: "duplicate-index", Area: "indexes", Next: "dbmap t {object}", SQL: `
SELECT 'warn', a.indrelid::regclass::text, pg_size_pretty(pg_relation_size(b.indexrelid)),
       b.indexrelid::regclass::text || ' repeats ' || a.indexrelid::regclass::text || ' (same columns)'
FROM pg_index a JOIN pg_index b ON a.indrelid = b.indrelid AND a.indexrelid < b.indexrelid
 AND a.indkey::text = b.indkey::text AND coalesce(a.indexprs::text, '') = coalesce(b.indexprs::text, '')
 AND coalesce(a.indpred::text, '') = coalesce(b.indpred::text, '') AND a.indclass::text = b.indclass::text
JOIN pg_class c ON c.oid = a.indrelid AND c.relkind = 'r'`},

	{ID: "fk-without-index", Area: "indexes", Next: "dbmap stats {object}",
		Cannot: "a foreign key needs an index only when its target's rows are deleted or updated, or joins use it",
		SQL: `
WITH fk AS ( -- a partitioned table is checked once, with the rows of its partitions
  SELECT c.oid, c.conrelid, c.confrelid, c.conkey FROM pg_constraint c JOIN pg_class t ON t.oid = c.conrelid
  WHERE c.contype = 'f' AND c.conparentid = 0 AND t.relkind IN ('r', 'p') AND NOT t.relispartition),
rels AS (
  SELECT conrelid AS parent, conrelid AS rel FROM fk
  UNION SELECT fk.conrelid, i.inhrelid FROM fk JOIN pg_inherits i ON i.inhparent = fk.conrelid),
sized AS (SELECT r.parent, sum(greatest(k.reltuples, 0)) AS n FROM rels r JOIN pg_class k ON k.oid = r.rel GROUP BY r.parent),
selective AS ( -- columns the planner counts as many-valued; a parent has no statistics until analyzed by hand
  SELECT DISTINCT r.parent, st.attname FROM rels r JOIN pg_class k ON k.oid = r.rel
  JOIN pg_stats st ON st.schemaname = k.relnamespace::regnamespace::text AND st.tablename = k.relname
  WHERE st.n_distinct < -0.01 OR st.n_distinct > 1000)
SELECT 'warn', fk.conrelid::regclass::text, to_char(z.n, 'FM999G999G999') || ' rows',
       '(' || (SELECT string_agg(a.attname, ', ' ORDER BY k.n) FROM unnest(fk.conkey) WITH ORDINALITY k(att, n)
               JOIN pg_attribute a ON a.attrelid = fk.conrelid AND a.attnum = k.att)
       || ') → ' || fk.confrelid::regclass::text || ' has no index led by these columns'
FROM fk JOIN sized z ON z.parent = fk.conrelid
WHERE z.n > 10000
  AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = fk.conrelid
    AND (i.indkey::int2[])[0:array_length(fk.conkey, 1) - 1] @> fk.conkey AND (i.indkey::int2[])[0:array_length(fk.conkey, 1) - 1] <@ fk.conkey)
  AND NOT EXISTS ( -- an index led by one of the key's columns that is selective serves it too
    SELECT 1 FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
    JOIN selective sl ON sl.parent = fk.conrelid AND sl.attname = a.attname
    WHERE i.indrelid = fk.conrelid AND i.indkey[0] = ANY (fk.conkey))
ORDER BY z.n DESC LIMIT 15`},

	{ID: "no-primary-key", Area: "tables", Next: "dbmap t {object}", SQL: `
SELECT 'warn', c.oid::regclass::text, to_char(greatest(c.reltuples, 0), 'FM999G999G999') || ' rows', 'no primary key'
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND c.reltuples > 1000
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE '\_timescaledb%'
  AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'p')
ORDER BY c.reltuples DESC LIMIT 10`},

	{ID: "dead-tuples", Area: "maintenance", Next: "dbmap stats {object}",
		Cannot: "dead tuples are estimates from the statistics collector",
		SQL: `
SELECT CASE WHEN n_dead_tup > n_live_tup THEN 'high' ELSE 'warn' END, relid::regclass::text,
       round(100.0 * n_dead_tup / nullif(n_live_tup + n_dead_tup, 0)) || '% dead',
       to_char(n_dead_tup, 'FM999G999G999') || ' dead rows; last autovacuum ' || coalesce(to_char(last_autovacuum, 'YYYY-MM-DD HH24:MI'), 'never')
FROM pg_stat_user_tables
WHERE n_dead_tup > 10000 AND n_dead_tup > 0.2 * (n_live_tup + n_dead_tup)
ORDER BY n_dead_tup DESC LIMIT 10`},

	{ID: "stale-statistics", Area: "maintenance", Next: "dbmap stats {object}", SQL: `
SELECT 'warn', relid::regclass::text, to_char(n_mod_since_analyze, 'FM999G999G999') || ' rows changed',
       'since the last analyze (' || coalesce(to_char(greatest(last_analyze, last_autoanalyze), 'YYYY-MM-DD'), 'never') || '): the planner estimates from old numbers'
FROM pg_stat_user_tables
WHERE n_live_tup > 10000 AND n_mod_since_analyze > greatest(0.5 * n_live_tup, 100000)
ORDER BY n_mod_since_analyze DESC LIMIT 10`},

	{ID: "wraparound", Area: "maintenance", Next: "dbmap health maintenance", SQL: `
SELECT CASE WHEN age(datfrozenxid) > 1500000000 THEN 'high' ELSE 'warn' END, datname,
       to_char(age(datfrozenxid), 'FM999G999G999') || ' xids old',
       'transaction id age; at 2 billion the server stops writes: a vacuum must freeze it'
FROM pg_database WHERE age(datfrozenxid) > 500000000`},

	{ID: "long-transactions", Area: "activity", Next: "dbmap \"SELECT pid, state, xact_start, query FROM pg_stat_activity WHERE pid = {object}\"",
		SQL: `
SELECT CASE WHEN now() - xact_start > interval '1 hour' THEN 'high' ELSE 'warn' END, pid::text,
       to_char(now() - xact_start, 'HH24:MI:SS') || ' open',
       state || ' by ' || coalesce(usename, '?') || coalesce(' (' || nullif(application_name, '') || ')', '') || ': ' || left(regexp_replace(query, '\s+', ' ', 'g'), 120)
FROM pg_stat_activity
WHERE xact_start < now() - interval '10 minutes' AND pid <> pg_backend_pid()
  AND (state LIKE 'idle in transaction%' OR now() - xact_start > interval '30 minutes')
ORDER BY xact_start LIMIT 10`},

	{ID: "blocking", Area: "activity", Next: "dbmap \"SELECT pid, state, query FROM pg_stat_activity WHERE pid = {object}\"", SQL: `
SELECT 'high', b.pid::text, to_char(now() - w.query_start, 'HH24:MI:SS') || ' waiting',
       'blocks pid ' || w.pid || ': ' || left(regexp_replace(w.query, '\s+', ' ', 'g'), 100)
FROM pg_stat_activity w CROSS JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS bp(pid)
JOIN pg_stat_activity b ON b.pid = bp.pid
WHERE now() - w.query_start > interval '5 seconds' LIMIT 10`},

	{ID: "connections", Area: "activity", Next: "dbmap \"SELECT usename, application_name, state, count(*) FROM pg_stat_activity GROUP BY 1, 2, 3 ORDER BY 4 DESC\"", SQL: `
SELECT CASE WHEN n > 0.9 * m THEN 'high' ELSE 'warn' END, 'max_connections', n || ' of ' || m, 'connections in use'
FROM (SELECT count(*) AS n, current_setting('max_connections')::int AS m FROM pg_stat_activity) x WHERE n > 0.75 * m`},

	{ID: "replication-slots", Area: "maintenance", Next: "dbmap \"SELECT * FROM pg_replication_slots\"", SQL: `
SELECT CASE WHEN active THEN 'warn' ELSE 'high' END, slot_name,
       pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) || ' of WAL held',
       CASE WHEN active THEN 'its reader lags' ELSE 'inactive: nothing reads it, WAL piles up until the disk fills' END
FROM pg_replication_slots
WHERE restart_lsn IS NOT NULL AND pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn) > 1024 * 1024 * 1024`},

	{ID: "sequence-limit", Area: "tables", Next: "dbmap \"SELECT * FROM pg_sequences WHERE schemaname || '.' || sequencename = '{object}'\"", SQL: `
SELECT CASE WHEN last_value::numeric / max_value > 0.9 THEN 'high' ELSE 'warn' END, schemaname || '.' || sequencename,
       round(100 * last_value::numeric / max_value) || '% used', 'of ' || max_value || ' (' || data_type || ')'
FROM pg_sequences WHERE last_value IS NOT NULL AND last_value::numeric / max_value > 0.75`},

	{ID: "cache-hit", Area: "resources", Next: "dbmap health resources",
		Cannot: "a ratio since the statistics reset; a cold start lowers it for a while",
		SQL: `
SELECT 'warn', datname, round(100.0 * blks_hit / nullif(blks_hit + blks_read, 0), 1) || '% hits',
       to_char(blks_read, 'FM999G999G999') || ' blocks read from disk: shared_buffers may be small for the working set'
FROM pg_stat_database WHERE datname = current_database() AND blks_read > 100000
  AND blks_hit::numeric / nullif(blks_hit + blks_read, 0) < 0.95`},

	{ID: "temp-spills", Area: "statements", Needs: "pg_stat_statements", Next: "dbmap plan -a -s \"<the statement>\"",
		Cannot: "pg_stat_statements counts since its reset",
		SQL: `
SELECT 'warn', left(regexp_replace(query, '\s+', ' ', 'g'), 80), pg_size_pretty(temp_blks_written * 8192) || ' to temp files',
       calls || ' calls, mean ' || round(mean_exec_time::numeric, 1) || ' ms: sorts or hashes spill (work_mem)'
FROM pg_stat_statements WHERE temp_blks_written > 131072 ORDER BY temp_blks_written DESC LIMIT 5`},

	{ID: "top-statements", Area: "statements", Needs: "pg_stat_statements", Next: "dbmap plan -a -s \"<the statement>\"",
		Cannot: "pg_stat_statements counts since its reset",
		SQL: `
SELECT 'info', left(regexp_replace(query, '\s+', ' ', 'g'), 80),
       round((100 * total_exec_time / sum(total_exec_time) OVER ())::numeric) || '% of time',
       calls || ' calls, mean ' || round(mean_exec_time::numeric, 1) || ' ms, ' || round(rows::numeric / nullif(calls, 0)) || ' rows per call'
FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 5`},

	{ID: "pending-restart", Area: "config", Next: "dbmap \"SELECT name, setting, pending_restart FROM pg_settings WHERE pending_restart\"", SQL: `
SELECT 'info', name, setting, 'changed, waits for a restart' FROM pg_settings WHERE pending_restart`},

	{ID: "rls-without-policy", Area: "security", Next: "dbmap t {object}", SQL: `
SELECT 'warn', c.oid::regclass::text, 'RLS on, no policy', 'every role but the owner and superusers sees no rows'
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relrowsecurity AND c.relkind IN ('r', 'p') AND NOT EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = c.oid)
UNION ALL
SELECT 'warn', c.oid::regclass::text, 'policies, RLS off', 'its policies are not applied: ALTER TABLE ... ENABLE ROW LEVEL SECURITY'
FROM pg_class c WHERE NOT c.relrowsecurity AND EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = c.oid)`},

	{ID: "login-superusers", Area: "security", Next: "dbmap \"SELECT rolname, rolsuper, rolcanlogin, rolvaliduntil FROM pg_roles WHERE rolsuper\"", SQL: `
SELECT 'info', rolname, 'superuser', 'can log in' FROM pg_roles WHERE rolsuper AND rolcanlogin AND rolname <> 'postgres'`},

	{ID: "wal-archive", Area: "backup", Next: "dbmap \"SELECT * FROM pg_stat_archiver\"", SQL: `
SELECT CASE WHEN failed_count > 0 AND (last_archived_time IS NULL OR last_failed_time > last_archived_time) THEN 'high' ELSE 'warn' END,
       'archiver', coalesce(to_char(now() - last_archived_time, 'DD"d" HH24"h"'), 'never') || ' since the last WAL archived',
       CASE WHEN last_failed_time > coalesce(last_archived_time, 'epoch') THEN 'archiving fails: ' || last_failed_wal ELSE 'a failure now loses what was written since' END
FROM pg_stat_archiver
WHERE current_setting('archive_mode') <> 'off'
  AND (last_archived_time IS NULL OR now() - last_archived_time > interval '1 hour' OR last_failed_time > last_archived_time)`},

	{ID: "timescaledb-jobs", Area: "maintenance", Needs: "timescaledb", Next: "dbmap \"SELECT * FROM timescaledb_information.job_stats WHERE job_id = {object}\"", SQL: `
SELECT 'warn', j.job_id::text, j.last_run_status, coalesce(j.hypertable_schema || '.' || j.hypertable_name, '') || ' ' || jb.proc_name || ': ' || j.total_failures || ' failures'
FROM timescaledb_information.job_stats j JOIN timescaledb_information.jobs jb USING (job_id)
WHERE j.last_run_status = 'Failed'`},
}

// stats are the sections of `dbmap stats NAME`: a table (partitions folded) or a function.
func stats(name string) []engine.Section {
	lit := quoteLit(strings.Trim(name, `"`))
	return []engine.Section{
		{Title: "table", SQL: `
WITH t AS (SELECT to_regclass(` + lit + `) AS oid),
parts AS (SELECT t.oid AS relid FROM t UNION ALL SELECT i.inhrelid FROM pg_inherits i, t WHERE i.inhparent = t.oid)
SELECT pg_size_pretty(sum(pg_total_relation_size(p.relid))) AS total, pg_size_pretty(sum(pg_relation_size(p.relid))) AS heap,
  pg_size_pretty(sum(pg_indexes_size(p.relid))) AS indexes, to_char(sum(greatest(c.reltuples, 0)), 'FM999G999G999') AS rows_est,
  count(*) - 1 AS partitions,
  sum(s.seq_scan) AS seq_scans, sum(s.seq_tup_read) AS seq_rows_read, sum(s.idx_scan) AS idx_scans,
  sum(s.n_tup_ins) AS inserts, sum(s.n_tup_upd) AS updates, sum(s.n_tup_hot_upd) AS hot_updates, sum(s.n_tup_del) AS deletes,
  sum(s.n_live_tup) AS live, sum(s.n_dead_tup) AS dead, sum(s.n_mod_since_analyze) AS changed_since_analyze,
  max(greatest(s.last_vacuum, s.last_autovacuum))::timestamp(0) AS last_vacuum, max(greatest(s.last_analyze, s.last_autoanalyze))::timestamp(0) AS last_analyze
FROM parts p JOIN pg_class c ON c.oid = p.relid LEFT JOIN pg_stat_user_tables s ON s.relid = p.relid
HAVING (SELECT oid FROM t) IS NOT NULL`},
		// A partition's index is attached to its parent's (pg_inherits); a TimescaleDB chunk's is
		// not, and is named after the chunk and the parent's index: both fold into the parent's.
		{Title: "indexes (partitions folded)", SQL: `
WITH t AS (SELECT c.oid, n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = to_regclass(` + lit + `))
SELECT coalesce(pi.inhparent,
    CASE WHEN s.relid <> t.oid AND left(s.indexrelname, length(s.relname) + 1) = s.relname || '_'
      THEN to_regclass(format('%I.%I', t.nspname, substr(s.indexrelname, length(s.relname) + 2))) END,
    s.indexrelid)::regclass::text AS index,
  pg_size_pretty(sum(pg_relation_size(s.indexrelid))) AS size,
  sum(s.idx_scan) AS scans, sum(s.idx_tup_read) AS rows_read, bool_or(i.indisunique) AS uniq
FROM t, pg_stat_user_indexes s JOIN pg_index i ON i.indexrelid = s.indexrelid
LEFT JOIN pg_inherits pi ON pi.inhrelid = s.indexrelid
WHERE s.relid = t.oid OR s.relid IN (SELECT inhrelid FROM pg_inherits WHERE inhparent = t.oid)
GROUP BY 1 ORDER BY sum(pg_relation_size(s.indexrelid)) DESC`},
		{Title: "function", SQL: `
SELECT f.funcid::regprocedure::text AS function, f.calls, round(f.total_time::numeric, 1) AS total_ms,
  round(f.self_time::numeric, 1) AS self_ms, round((f.total_time / nullif(f.calls, 0))::numeric, 2) AS mean_ms
FROM pg_stat_user_functions f WHERE f.schemaname || '.' || f.funcname = ` + lit + ` OR f.funcname = ` + lit},
	}
}

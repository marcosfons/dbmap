package sqlserver

import (
	"strings"

	"github.com/marcosfons/dbmap/internal/engine"
)

// checks read DMVs and catalog views only (VIEW SERVER STATE), apply their rule in SQL and
// return severity, object, value, detail. Index checks cover the current database (-d).
var checks = []engine.Check{
	{ID: "blocking", Area: "activity", Next: "dbmap \"SELECT * FROM sys.dm_exec_requests WHERE session_id = {object}\"", SQL: `
SELECT 'high', CAST(r.blocking_session_id AS nvarchar(10)), CONCAT(r.wait_time / 1000, ' s waiting'),
       CONCAT('blocks session ', r.session_id, ' in ', DB_NAME(r.database_id), ': ', LEFT(REPLACE(REPLACE(t.text, CHAR(10), ' '), CHAR(13), ' '), 100))
FROM sys.dm_exec_requests r OUTER APPLY sys.dm_exec_sql_text(r.sql_handle) t
WHERE r.blocking_session_id <> 0 AND r.wait_time > 5000`},

	{ID: "long-transactions", Area: "activity", Next: "dbmap \"SELECT * FROM sys.dm_exec_sessions WHERE session_id = {object}\"", SQL: `
SELECT CASE WHEN DATEDIFF(minute, a.transaction_begin_time, GETDATE()) > 60 THEN 'high' ELSE 'warn' END,
       CAST(s.session_id AS nvarchar(10)), CONCAT(DATEDIFF(minute, a.transaction_begin_time, GETDATE()), ' min open'),
       CONCAT(s.login_name, ' from ', s.host_name, ' (', s.program_name, '), ', s.status)
FROM sys.dm_tran_active_transactions a JOIN sys.dm_tran_session_transactions st ON st.transaction_id = a.transaction_id
JOIN sys.dm_exec_sessions s ON s.session_id = st.session_id
WHERE a.transaction_begin_time < DATEADD(minute, -10, GETDATE()) AND s.session_id <> @@SPID`},

	{ID: "last-backup", Area: "backup", Next: "dbmap \"SELECT TOP 5 type, backup_finish_date FROM msdb.dbo.backupset WHERE database_name = '{object}' ORDER BY backup_finish_date DESC\"",
		Cannot: "it reads msdb's history: backups taken by other tools without it are not seen",
		SQL: `
SELECT CASE WHEN b.last_full IS NULL OR b.last_full < DATEADD(day, -7, GETDATE()) THEN 'high' ELSE 'warn' END, d.name,
       COALESCE(CONCAT(DATEDIFF(day, b.last_full, GETDATE()), ' days since a full backup'), 'never backed up (full)'),
       CONCAT('recovery ', d.recovery_model_desc, CASE WHEN d.recovery_model_desc <> 'SIMPLE' AND (b.last_log IS NULL OR b.last_log < DATEADD(hour, -24, GETDATE())) THEN '; no log backup in 24 h: the log grows' ELSE '' END)
FROM sys.databases d
LEFT JOIN (SELECT database_name, MAX(CASE WHEN type = 'D' THEN backup_finish_date END) AS last_full,
                  MAX(CASE WHEN type = 'L' THEN backup_finish_date END) AS last_log
           FROM msdb.dbo.backupset GROUP BY database_name) b ON b.database_name = d.name
WHERE d.database_id > 4 AND d.state_desc = 'ONLINE'
  AND (b.last_full IS NULL OR b.last_full < DATEADD(day, -2, GETDATE())
       OR d.recovery_model_desc <> 'SIMPLE' AND (b.last_log IS NULL OR b.last_log < DATEADD(hour, -24, GETDATE())))`},

	{ID: "parallelism-defaults", Area: "config", Next: "dbmap \"SELECT name, value_in_use FROM sys.configurations WHERE name LIKE '%parallel%' OR name LIKE '%degree%'\"", SQL: `
SELECT 'warn', name, CAST(value_in_use AS nvarchar(20)),
       CASE name WHEN 'cost threshold for parallelism' THEN 'still the default 5: cheap queries go parallel (CXPACKET waits); 30-50 is common'
                 ELSE 'MAXDOP 0: a query may use every core' END
FROM sys.configurations
WHERE (name = 'cost threshold for parallelism' AND value_in_use = 5) OR (name = 'max degree of parallelism' AND value_in_use = 0)`},

	{ID: "top-waits", Area: "resources", Next: "dbmap health resources",
		Cannot: "waits add up since the last restart or clear",
		SQL: `
SELECT TOP 5 'info', wait_type, CONCAT(CAST(100.0 * wait_time_ms / SUM(wait_time_ms) OVER () AS decimal(5, 1)), '% of waits'),
       CONCAT(waiting_tasks_count, ' waits, ', wait_time_ms / NULLIF(waiting_tasks_count, 0), ' ms each')
FROM sys.dm_os_wait_stats
WHERE wait_time_ms > 0 AND wait_type NOT IN ('SLEEP_TASK', 'BROKER_TASK_STOP', 'BROKER_TO_FLUSH', 'SQLTRACE_BUFFER_FLUSH', 'CLR_AUTO_EVENT',
  'CLR_MANUAL_EVENT', 'LAZYWRITER_SLEEP', 'CHECKPOINT_QUEUE', 'WAITFOR', 'XE_TIMER_EVENT', 'XE_DISPATCHER_WAIT', 'FT_IFTS_SCHEDULER_IDLE_WAIT',
  'LOGMGR_QUEUE', 'REQUEST_FOR_DEADLOCK_SEARCH', 'BROKER_EVENTHANDLER', 'BROKER_RECEIVE_WAITFOR', 'DIRTY_PAGE_POLL', 'HADR_FILESTREAM_IOMGR_IOCOMPLETION',
  'SP_SERVER_DIAGNOSTICS_SLEEP', 'QDS_PERSIST_TASK_MAIN_LOOP_SLEEP', 'QDS_ASYNC_QUEUE', 'QDS_CLEANUP_STALE_QUERIES_TASK_MAIN_LOOP_SLEEP',
  'SQLTRACE_INCREMENTAL_FLUSH_SLEEP', 'ONDEMAND_TASK_QUEUE', 'SLEEP_SYSTEMTASK', 'SLEEP_DBSTARTUP', 'SLEEP_DCOMSTARTUP', 'SLEEP_MASTERDBREADY',
  'SLEEP_MASTERMDREADY', 'SLEEP_MASTERUPGRADED', 'SLEEP_MSDBSTARTUP', 'SLEEP_TEMPDBSTARTUP', 'PWAIT_ALL_COMPONENTS_INITIALIZED', 'XE_LIVE_TARGET_TVF',
  'WAIT_XTP_OFFLINE_CKPT_NEW_LOG', 'PREEMPTIVE_XE_DISPATCHER', 'PREEMPTIVE_OS_FLUSHFILEBUFFERS', 'SOS_WORK_DISPATCHER', 'PARALLEL_REDO_DRAIN_WORKER',
  'PARALLEL_REDO_LOG_CACHE', 'PARALLEL_REDO_TRAN_LIST', 'PARALLEL_REDO_WORKER_SYNC', 'PARALLEL_REDO_WORKER_WAIT_WORK', 'HADR_WORK_QUEUE',
  'HADR_TIMER_TASK', 'HADR_CLUSAPI_CALL', 'HADR_NOTIFICATION_DEQUEUE', 'HADR_LOGCAPTURE_WAIT', 'BROKER_TRANSMITTER', 'KSOURCE_WAKEUP', 'CHKPT')
ORDER BY wait_time_ms DESC`},

	{ID: "top-statements", Area: "statements", Next: "dbmap plan -a -s \"<the statement>\"",
		Cannot: "the plan cache forgets statements it evicts and everything at a restart",
		SQL: `
SELECT 'info', LEFT(REPLACE(REPLACE(SUBSTRING(t.text, s.statement_start_offset / 2 + 1, 400), CHAR(10), ' '), CHAR(13), ' '), 80),
       CONCAT(CAST(100.0 * s.total_worker_time / s.all_cpu AS decimal(5, 1)), '% of CPU'),
       CONCAT(s.execution_count, ' runs, ', s.total_worker_time / NULLIF(s.execution_count, 0) / 1000, ' ms CPU each, in ', COALESCE(DB_NAME(CAST(pa.value AS int)), '?'))
FROM (SELECT TOP 5 *, SUM(total_worker_time) OVER () AS all_cpu FROM sys.dm_exec_query_stats ORDER BY total_worker_time DESC) s
CROSS APPLY sys.dm_exec_sql_text(s.sql_handle) t
OUTER APPLY (SELECT value FROM sys.dm_exec_plan_attributes(s.plan_handle) WHERE attribute = 'dbid') pa -- ad hoc text has no dbid of its own
ORDER BY s.total_worker_time DESC`},

	{ID: "missing-index", Area: "indexes", PerDB: true, Next: "dbmap stats {object}",
		Cannot: "the server's suggestions since the last restart; it never weighs the cost of writes",
		SQL: `
SELECT TOP 10 'warn', CONCAT(OBJECT_SCHEMA_NAME(d.object_id, d.database_id), '.', OBJECT_NAME(d.object_id, d.database_id)),
       CONCAT(CAST(s.avg_user_impact AS int), '% less cost, ', s.user_seeks + s.user_scans, ' uses'),
       CONCAT('(', COALESCE(d.equality_columns, ''), CASE WHEN d.equality_columns IS NOT NULL AND d.inequality_columns IS NOT NULL THEN ', ' ELSE '' END,
              COALESCE(d.inequality_columns, ''), ')', COALESCE(' INCLUDE (' + d.included_columns + ')', ''))
FROM sys.dm_db_missing_index_details d
JOIN sys.dm_db_missing_index_groups g ON g.index_handle = d.index_handle
JOIN sys.dm_db_missing_index_group_stats s ON s.group_handle = g.index_group_handle
WHERE d.database_id = DB_ID() AND s.user_seeks + s.user_scans > 100
ORDER BY s.avg_total_user_cost * s.avg_user_impact * (s.user_seeks + s.user_scans) DESC`},

	{ID: "unused-index", Area: "indexes", PerDB: true, Next: "dbmap stats {object}",
		Cannot: "usage counts since the last restart; an index used by a monthly job looks unused",
		SQL: `
DECLARE @u TABLE (object_id int, index_id int, reads bigint, writes bigint); -- read the usage DMV once, not per index
INSERT INTO @u SELECT object_id, index_id, user_seeks + user_scans + user_lookups, user_updates
FROM sys.dm_db_index_usage_stats WHERE database_id = DB_ID();
WITH unused AS ( -- never read since the restart; sized only after this filter
  SELECT i.object_id, i.index_id, i.name, COALESCE(u.writes, 0) AS writes FROM sys.indexes i
  JOIN sys.objects o ON o.object_id = i.object_id AND o.type = 'U' AND o.is_ms_shipped = 0
  LEFT JOIN @u u ON u.object_id = i.object_id AND u.index_id = i.index_id
  WHERE i.type = 2 AND i.is_primary_key = 0 AND i.is_unique = 0 AND COALESCE(u.reads, 0) = 0)
SELECT TOP 10 'warn', CONCAT(OBJECT_SCHEMA_NAME(x.object_id), '.', OBJECT_NAME(x.object_id)), CONCAT(z.pages * 8 / 1024, ' MB'),
       CONCAT(x.name, ': never read, written ', x.writes, ' times')
FROM unused x CROSS APPLY (SELECT SUM(ps.reserved_page_count) AS pages FROM sys.dm_db_partition_stats ps
                           WHERE ps.object_id = x.object_id AND ps.index_id = x.index_id) z
WHERE z.pages * 8 / 1024 >= 10
ORDER BY z.pages DESC`},

	{ID: "big-heaps", Area: "tables", PerDB: true, Next: "dbmap t {object}", SQL: `
SELECT TOP 10 'warn', CONCAT(OBJECT_SCHEMA_NAME(p.object_id), '.', OBJECT_NAME(p.object_id)), CONCAT(SUM(p.rows), ' rows'),
       'a heap (no clustered index): lookups scan, deletes leave space behind'
FROM sys.partitions p WHERE p.index_id = 0 AND OBJECTPROPERTY(p.object_id, 'IsUserTable') = 1
GROUP BY p.object_id HAVING SUM(p.rows) > 1000000 ORDER BY SUM(p.rows) DESC`},

	{ID: "stale-statistics", Area: "maintenance", PerDB: true, Next: "dbmap stats {object}", SQL: `
SELECT TOP 10 'warn', CONCAT(OBJECT_SCHEMA_NAME(s.object_id), '.', OBJECT_NAME(s.object_id)),
       CONCAT(sp.modification_counter, ' rows changed'),
       CONCAT('statistics ', s.name, ' updated ', COALESCE(CONVERT(varchar(10), sp.last_updated, 120), 'never'), ' over ', sp.rows, ' rows')
FROM sys.stats s CROSS APPLY sys.dm_db_stats_properties(s.object_id, s.stats_id) sp
WHERE OBJECTPROPERTY(s.object_id, 'IsUserTable') = 1 AND sp.rows > 100000 AND sp.modification_counter > 0.2 * sp.rows
ORDER BY sp.modification_counter DESC`},
}

// stats are the sections of `dbmap stats NAME` on SQL Server: a table of the current database,
// its indexes with their use since the restart, or a procedure's runs.
func stats(name string) []engine.Section {
	lit := quote(strings.NewReplacer("[", "", "]", "").Replace(name))
	return []engine.Section{
		{Title: "table", SQL: `
SELECT OBJECT_SCHEMA_NAME(o.object_id) + '.' + o.name AS name, SUM(CASE WHEN ps.index_id IN (0, 1) THEN ps.row_count END) AS rows,
  SUM(ps.reserved_page_count) * 8 / 1024 AS reserved_mb, SUM(CASE WHEN ps.index_id IN (0, 1) THEN ps.used_page_count END) * 8 / 1024 AS data_mb,
  COUNT(DISTINCT ps.partition_number) AS partitions, o.create_date, o.modify_date,
  (SELECT MAX(STATS_DATE(s.object_id, s.stats_id)) FROM sys.stats s WHERE s.object_id = o.object_id) AS stats_updated
FROM sys.objects o JOIN sys.dm_db_partition_stats ps ON ps.object_id = o.object_id
WHERE o.object_id = OBJECT_ID(` + lit + `) AND o.type = 'U'
GROUP BY o.object_id, o.name, o.create_date, o.modify_date`},
		{Title: "indexes (use since the last restart)", SQL: `
SELECT i.name AS index_name, i.type_desc AS kind, SUM(ps.reserved_page_count) * 8 / 1024 AS mb,
  MAX(u.user_seeks) AS seeks, MAX(u.user_scans) AS scans, MAX(u.user_lookups) AS lookups, MAX(u.user_updates) AS writes,
  MAX(u.last_user_seek) AS last_seek
FROM sys.indexes i JOIN sys.dm_db_partition_stats ps ON ps.object_id = i.object_id AND ps.index_id = i.index_id
LEFT JOIN sys.dm_db_index_usage_stats u ON u.database_id = DB_ID() AND u.object_id = i.object_id AND u.index_id = i.index_id
WHERE i.object_id = OBJECT_ID(` + lit + `)
GROUP BY i.name, i.type_desc ORDER BY SUM(ps.reserved_page_count) DESC`},
		{Title: "procedure or function", SQL: `
SELECT OBJECT_SCHEMA_NAME(p.object_id, p.database_id) + '.' + OBJECT_NAME(p.object_id, p.database_id) AS name, p.execution_count AS runs,
  p.total_worker_time / 1000 AS cpu_ms, p.total_elapsed_time / 1000 AS elapsed_ms,
  p.total_elapsed_time / NULLIF(p.execution_count, 0) / 1000 AS mean_ms, p.total_logical_reads AS reads, p.last_execution_time
FROM sys.dm_exec_procedure_stats p WHERE p.database_id = DB_ID() AND p.object_id = OBJECT_ID(` + lit + `)`},
	}
}

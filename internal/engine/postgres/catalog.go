package postgres

// fingerprintSQL changes when a relation, column, constraint or comment changes: catalog rows
// get a new xmin on every DDL, while ANALYZE and VACUUM update pg_class in place and leave it.
// Temporary tables are left out so other sessions' work does not invalidate the cache.
const fingerprintSQL = `SELECT concat_ws(':',
 (SELECT count(*) || '/' || max(xmin::text::bigint) FROM pg_class WHERE relpersistence <> 't'),
 (SELECT max(a.xmin::text::bigint) FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid WHERE c.relpersistence <> 't' AND c.relkind IN ('r','p','v','m','f')),
 (SELECT count(*) || '/' || max(xmin::text::bigint) FROM pg_constraint),
 (SELECT count(*) || '/' || max(xmin::text::bigint) FROM pg_description))`

// catalogSQL returns every user relation (partitions and TimescaleDB internals folded into their
// parent) as JSON in catalog.Table's shape.
const catalogSQL = `SELECT coalesce(json_agg(t ORDER BY t.schema, t.name), '[]')::text FROM (
SELECT n.nspname AS schema, c.relname AS name,
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'p' THEN 'partitioned' WHEN 'v' THEN 'view' WHEN 'm' THEN 'matview' ELSE 'foreign' END AS kind,
  coalesce(obj_description(c.oid, 'pg_class'), '') AS comment,
  c.reltuples::bigint AS rows,
  CASE WHEN c.relkind = 'p' THEN coalesce((SELECT sum(pg_total_relation_size(i.inhrelid)) FROM pg_inherits i WHERE i.inhparent = c.oid), 0)::bigint
       WHEN c.relkind IN ('r', 'm') THEN pg_total_relation_size(c.oid) ELSE 0 END AS bytes,
  (SELECT coalesce(json_agg(json_build_object('name', a.attname, 'type', format_type(a.atttypid, a.atttypmod),
      'not_null', a.attnotnull, 'default', coalesce(pg_get_expr(d.adbin, d.adrelid), ''),
      'comment', coalesce(col_description(c.oid, a.attnum), '')) ORDER BY a.attnum), '[]')
     FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
    WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped) AS columns,
  (SELECT coalesce(json_agg(json_build_object('name', k.conname,
      'cols', (SELECT json_agg(a.attname ORDER BY x.i) FROM unnest(k.conkey) WITH ORDINALITY x(n, i) JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = x.n),
      'ref', (SELECT rn.nspname || '.' || rc.relname FROM pg_class rc JOIN pg_namespace rn ON rn.oid = rc.relnamespace WHERE rc.oid = k.confrelid),
      'ref_cols', (SELECT json_agg(a.attname ORDER BY x.i) FROM unnest(k.confkey) WITH ORDINALITY x(n, i) JOIN pg_attribute a ON a.attrelid = k.confrelid AND a.attnum = x.n))
      ORDER BY k.conname), '[]')
     FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'f') AS fks,
  (SELECT coalesce(json_agg(json_build_object('name', i.relname, 'def', pg_get_indexdef(x.indexrelid),
      'primary', x.indisprimary, 'unique', x.indisunique) ORDER BY NOT x.indisprimary, i.relname), '[]')
     FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid WHERE x.indrelid = c.oid) AS indexes,
  (SELECT coalesce(json_agg(k.conname || ': ' || pg_get_constraintdef(k.oid) ORDER BY k.conname), '[]')
     FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype = 'c') AS checks
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f') AND NOT c.relispartition
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname !~ '^(pg_toast|pg_temp|_timescaledb|timescaledb_)'
  -- pg_partman's template tables copy each partitioned table's columns: noise in find and hints
  AND NOT (c.relname LIKE 'template\_%' AND n.oid IN (SELECT extnamespace FROM pg_extension WHERE extname = 'pg_partman'))
) t`

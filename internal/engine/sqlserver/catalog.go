package sqlserver

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/marcosfons/dbmap/internal/catalog"
)

// Fingerprint changes when an object of the database is created, dropped or altered (an index
// built on a table changes the table's modify_date too).
func (c *conn) Fingerprint(ctx context.Context) (string, error) {
	var fp string
	err := c.db.QueryRowContext(ctx, `SELECT CONCAT(DB_NAME(), '|', COUNT(*), '|', CONVERT(varchar(30), MAX(modify_date), 126))
FROM sys.objects WHERE is_ms_shipped = 0`).Scan(&fp)
	return fp, mapErr(err)
}

// Catalog reads the current database's tables and views with plain catalog queries, put
// together here: FOR JSON would send one big string in pieces.
func (c *conn) Catalog(ctx context.Context) (*catalog.Catalog, error) {
	fp, err := c.Fingerprint(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[int64]*catalog.Table{}
	cat := &catalog.Catalog{Fingerprint: fp, Fetched: time.Now()}
	err = c.each(ctx, tablesSQL, func(r *sql.Rows) error {
		var id, rows, bytes int64
		var t catalog.Table
		var kind string
		var comment sql.NullString
		if err := r.Scan(&id, &t.Schema, &t.Name, &kind, &comment, &rows, &bytes); err != nil {
			return err
		}
		t.Kind, t.Comment, t.Rows, t.Bytes = "table", comment.String, rows, bytes
		if strings.TrimSpace(kind) == "V" {
			t.Kind, t.Rows = "view", -1
		}
		byID[id] = &t
		cat.Tables = append(cat.Tables, &t)
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = c.each(ctx, columnsSQL, func(r *sql.Rows) error {
		var id int64
		var col catalog.Column
		var typ string
		var length, prec, scale int
		var nullable bool
		var def, comment sql.NullString
		if err := r.Scan(&id, &col.Name, &typ, &length, &prec, &scale, &nullable, &def, &comment); err != nil {
			return err
		}
		if t := byID[id]; t != nil {
			col.Type, col.NotNull, col.Default, col.Comment = typeText(typ, length, prec, scale), !nullable, def.String, comment.String
			t.Columns = append(t.Columns, col)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var lastFK string
	err = c.each(ctx, fksSQL, func(r *sql.Rows) error {
		var id int64
		var name, col, ref, refCol string
		if err := r.Scan(&id, &name, &col, &ref, &refCol); err != nil {
			return err
		}
		t := byID[id]
		if t == nil {
			return nil
		}
		if key := fmt.Sprint(id, name); key != lastFK || len(t.FKs) == 0 {
			lastFK = key
			t.FKs = append(t.FKs, catalog.FK{Name: name, Ref: ref})
		}
		fk := &t.FKs[len(t.FKs)-1]
		fk.Cols, fk.RefCols = append(fk.Cols, col), append(fk.RefCols, refCol)
		return nil
	})
	if err != nil {
		return nil, err
	}
	type ixKey struct {
		id   int64
		name string
	}
	type ix struct {
		catalog.Index
		kind, filter   string
		keys, includes []string
	}
	var order []ixKey
	idx := map[ixKey]*ix{}
	err = c.each(ctx, indexesSQL, func(r *sql.Rows) error {
		var k ixKey
		var kind, col string
		var filter sql.NullString
		var primary, unique, included, desc bool
		if err := r.Scan(&k.id, &k.name, &kind, &primary, &unique, &included, &desc, &col, &filter); err != nil {
			return err
		}
		x := idx[k]
		if x == nil {
			x = &ix{Index: catalog.Index{Name: k.name, Primary: primary, Unique: unique}, kind: kind, filter: filter.String}
			idx[k] = x
			order = append(order, k)
		}
		if desc {
			col += " DESC"
		}
		if included {
			x.includes = append(x.includes, col)
		} else {
			x.keys = append(x.keys, col)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, k := range order {
		x, t := idx[k], byID[k.id]
		if t == nil {
			continue
		}
		def := strings.ToLower(x.kind) + " (" + strings.Join(x.keys, ", ") + ")"
		if len(x.includes) > 0 {
			def += " INCLUDE (" + strings.Join(x.includes, ", ") + ")"
		}
		if x.filter != "" {
			def += " WHERE " + x.filter
		}
		x.Def = def
		t.Indexes = append(t.Indexes, x.Index)
	}
	err = c.each(ctx, checksSQL, func(r *sql.Rows) error {
		var id int64
		var name, def string
		if err := r.Scan(&id, &name, &def); err != nil {
			return err
		}
		if t := byID[id]; t != nil {
			t.Checks = append(t.Checks, name+" CHECK "+def)
		}
		return nil
	})
	return cat, err
}

func (c *conn) each(ctx context.Context, query string, row func(*sql.Rows) error) error {
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		return mapErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return mapErr(rows.Err())
}

// typeText writes a column type as it is declared: varchar(20), nvarchar(max), decimal(12,2).
func typeText(typ string, length, prec, scale int) string {
	switch typ {
	case "varchar", "char", "varbinary", "binary":
		if length == -1 {
			return typ + "(max)"
		}
		return fmt.Sprintf("%s(%d)", typ, length)
	case "nvarchar", "nchar":
		if length == -1 {
			return typ + "(max)"
		}
		return fmt.Sprintf("%s(%d)", typ, length/2)
	case "decimal", "numeric":
		return fmt.Sprintf("%s(%d,%d)", typ, prec, scale)
	case "datetime2", "datetimeoffset", "time":
		if scale != 7 {
			return fmt.Sprintf("%s(%d)", typ, scale)
		}
	}
	return typ
}

const tablesSQL = `SELECT o.object_id, s.name, o.name, o.type, CAST(ep.value AS nvarchar(4000)),
  COALESCE(p.rows_, -1), COALESCE(a.bytes_, 0)
FROM sys.objects o
JOIN sys.schemas s ON s.schema_id = o.schema_id
LEFT JOIN sys.extended_properties ep ON ep.class = 1 AND ep.major_id = o.object_id AND ep.minor_id = 0 AND ep.name = 'MS_Description'
LEFT JOIN (SELECT object_id, SUM(rows) AS rows_ FROM sys.partitions WHERE index_id IN (0, 1) GROUP BY object_id) p ON p.object_id = o.object_id
LEFT JOIN (SELECT p.object_id, SUM(a.total_pages) * CAST(8192 AS bigint) AS bytes_
           FROM sys.partitions p JOIN sys.allocation_units a ON a.container_id = p.partition_id GROUP BY p.object_id) a ON a.object_id = o.object_id
WHERE o.type IN ('U', 'V') AND o.is_ms_shipped = 0
ORDER BY s.name, o.name`

const columnsSQL = `SELECT c.object_id, c.name, TYPE_NAME(c.user_type_id), c.max_length, c.precision, c.scale, c.is_nullable,
  dc.definition, CAST(ep.value AS nvarchar(4000))
FROM sys.columns c
JOIN sys.objects o ON o.object_id = c.object_id AND o.type IN ('U', 'V') AND o.is_ms_shipped = 0
LEFT JOIN sys.default_constraints dc ON dc.object_id = c.default_object_id
LEFT JOIN sys.extended_properties ep ON ep.class = 1 AND ep.major_id = c.object_id AND ep.minor_id = c.column_id AND ep.name = 'MS_Description'
ORDER BY c.object_id, c.column_id`

const fksSQL = `SELECT fk.parent_object_id, fk.name, pc.name, SCHEMA_NAME(ro.schema_id) + '.' + ro.name, rc.name
FROM sys.foreign_keys fk
JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id
JOIN sys.columns pc ON pc.object_id = fkc.parent_object_id AND pc.column_id = fkc.parent_column_id
JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id AND rc.column_id = fkc.referenced_column_id
JOIN sys.objects ro ON ro.object_id = fk.referenced_object_id
ORDER BY fk.parent_object_id, fk.name, fkc.constraint_column_id`

const indexesSQL = `SELECT i.object_id, i.name, i.type_desc, i.is_primary_key, i.is_unique, ic.is_included_column, ic.is_descending_key, c.name, i.filter_definition
FROM sys.indexes i
JOIN sys.objects o ON o.object_id = i.object_id AND o.type IN ('U', 'V') AND o.is_ms_shipped = 0
JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
WHERE i.type > 0 AND i.name IS NOT NULL
ORDER BY i.object_id, i.index_id, ic.is_included_column, ic.key_ordinal, ic.index_column_id`

const checksSQL = `SELECT cc.parent_object_id, cc.name, cc.definition FROM sys.check_constraints cc ORDER BY cc.parent_object_id, cc.name`

// Routine gives the source of a view, procedure, function or trigger: schema.name, or a bare
// name in any schema (one definition each).
func (c *conn) Routine(ctx context.Context, name string) ([]string, error) {
	where := "o.name = @p1"
	args := []any{strings.Trim(name, "[]")}
	if schema, obj, ok := strings.Cut(name, "."); ok {
		where = "s.name = @p1 AND o.name = @p2"
		args = []any{strings.Trim(schema, "[]"), strings.Trim(obj, "[]")}
	}
	rows, err := c.db.QueryContext(ctx, `SELECT OBJECT_DEFINITION(o.object_id) FROM sys.objects o JOIN sys.schemas s ON s.schema_id = o.schema_id
WHERE `+where+` AND o.type IN ('V', 'P', 'FN', 'IF', 'TF', 'TR') ORDER BY s.name`, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var def sql.NullString
		if err := rows.Scan(&def); err != nil {
			return nil, mapErr(err)
		}
		if def.Valid {
			out = append(out, strings.TrimSpace(def.String))
		}
	}
	return out, mapErr(rows.Err())
}

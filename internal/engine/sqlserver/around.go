package sqlserver

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"github.com/marcosfons/dbmap/internal/engine"
)

// Around reads what acts on a table or view: its triggers, security policies (row-level
// security), grants, the foreign keys that cascade from it, and the objects the server records
// as referencing it (views, procedures, functions, triggers on other tables), each marked
// writes or reads as sys.dm_sql_referenced_entities tells. Agent jobs whose steps name it or one
// of those routines come from msdb when the login may read it.
func (c *conn) Around(ctx context.Context, schema, name string) (*engine.Around, error) {
	var id sql.NullInt64
	full := "[" + strings.ReplaceAll(schema, "]", "]]") + "].[" + strings.ReplaceAll(name, "]", "]]") + "]"
	if err := c.db.QueryRowContext(ctx, `SELECT OBJECT_ID(@p1)`, full).Scan(&id); err != nil {
		return nil, mapErr(err)
	}
	if !id.Valid {
		return nil, fmt.Errorf("no table or view %s.%s", schema, name)
	}
	a := &engine.Around{}
	note := func(what string, err error) {
		if err != nil {
			a.Notes = append(a.Notes, what+" not read: "+mapErr(err).Error())
		}
	}
	err := c.each(ctx, fmt.Sprintf(`SELECT tr.name, tr.is_instead_of_trigger, tr.is_disabled, te.type_desc, OBJECT_DEFINITION(tr.object_id)
FROM sys.triggers tr JOIN sys.trigger_events te ON te.object_id = tr.object_id
WHERE tr.parent_id = %d ORDER BY tr.name, te.type`, id.Int64), func(r *sql.Rows) error {
		var name, event string
		var instead, disabled bool
		var def sql.NullString
		if err := r.Scan(&name, &instead, &disabled, &event, &def); err != nil {
			return err
		}
		event = strings.ToLower(event)
		if n := len(a.Triggers); n > 0 && a.Triggers[n-1].Name == name {
			a.Triggers[n-1].Event += " or " + event
			return nil
		}
		when := "after "
		if instead {
			when = "instead of "
		}
		a.Triggers = append(a.Triggers, engine.Trigger{Name: name, Event: when + event, Disabled: disabled, Shared: 1, Def: strings.TrimSpace(def.String)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	note("security policies", c.each(ctx, fmt.Sprintf(`SELECT sp.name, sp.is_enabled, p.predicate_type_desc, COALESCE(p.operation_desc, ''), p.predicate_definition
FROM sys.security_predicates p JOIN sys.security_policies sp ON sp.object_id = p.object_id
WHERE p.target_object_id = %d ORDER BY sp.name, p.predicate_type, p.operation`, id.Int64), func(r *sql.Rows) error {
		var name, kind, op, def string
		var enabled bool
		if err := r.Scan(&name, &enabled, &kind, &op, &def); err != nil {
			return err
		}
		p := engine.Policy{Name: name, Command: strings.ToLower(strings.TrimSpace(kind + " " + op)), Disabled: !enabled}
		if kind == "FILTER" {
			p.Using = def
		} else {
			p.Check = def
		}
		if enabled {
			a.RLS = "enabled"
		}
		a.Policies = append(a.Policies, p)
		return nil
	}))
	if len(a.Policies) > 0 && a.RLS == "" {
		a.RLS = "policies disabled"
	}
	grants := map[string][]string{}
	var grantees []string
	note("grants", c.each(ctx, fmt.Sprintf(`SELECT pr.name, p.state_desc, p.permission_name, COALESCE(COL_NAME(p.major_id, p.minor_id), '')
FROM sys.database_permissions p JOIN sys.database_principals pr ON pr.principal_id = p.grantee_principal_id
WHERE p.class = 1 AND p.major_id = %d ORDER BY pr.name, p.permission_name`, id.Int64), func(r *sql.Rows) error {
		var who, state, perm, col string
		if err := r.Scan(&who, &state, &perm, &col); err != nil {
			return err
		}
		if state == "DENY" {
			perm = "DENY " + perm
		}
		if col != "" {
			perm += " (" + col + ")"
		}
		if grants[who] == nil {
			grantees = append(grantees, who)
		}
		grants[who] = append(grants[who], perm)
		return nil
	}))
	for _, g := range grantees {
		a.Grants = append(a.Grants, g+": "+strings.Join(grants[g], ", "))
	}
	note("owner", c.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COALESCE(USER_NAME(COALESCE(o.principal_id, s.principal_id)), '')
FROM sys.objects o JOIN sys.schemas s ON s.schema_id = o.schema_id WHERE o.object_id = %d`, id.Int64)).Scan(&a.Owner)) // no principal: the schema's owner
	err = c.each(ctx, fmt.Sprintf(`SELECT SCHEMA_NAME(t.schema_id) + '.' + t.name, fk.name, COL_NAME(fkc.parent_object_id, fkc.parent_column_id),
  fk.delete_referential_action_desc, fk.update_referential_action_desc
FROM sys.foreign_keys fk JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id JOIN sys.tables t ON t.object_id = fk.parent_object_id
WHERE fk.referenced_object_id = %d AND (fk.delete_referential_action > 0 OR fk.update_referential_action > 0)
ORDER BY 1, fk.name, fkc.constraint_column_id`, id.Int64), func(r *sql.Rows) error {
		var table, key, col, del, upd string
		if err := r.Scan(&table, &key, &col, &del, &upd); err != nil {
			return err
		}
		if n := len(a.Cascades); n > 0 && a.Cascades[n-1].Table == table+"\x00"+key {
			a.Cascades[n-1].Cols = append(a.Cascades[n-1].Cols, col)
			return nil
		}
		a.Cascades = append(a.Cascades, engine.Cascade{Table: table + "\x00" + key, Cols: []string{col}, OnDelete: refAction(del), OnUpdate: refAction(upd)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range a.Cascades {
		a.Cascades[i].Table, _, _ = strings.Cut(a.Cascades[i].Table, "\x00")
	}
	note("what the view reads", c.each(ctx, fmt.Sprintf(`SELECT DISTINCT COALESCE(d.referenced_schema_name, OBJECT_SCHEMA_NAME(d.referenced_id), 'dbo') + '.' + d.referenced_entity_name
FROM sys.sql_expression_dependencies d JOIN sys.objects o ON o.object_id = d.referencing_id
WHERE d.referencing_id = %d AND o.type = 'V' AND d.referenced_minor_id = 0 AND d.referenced_class = 1`, id.Int64), func(r *sql.Rows) error {
		var rel string
		err := r.Scan(&rel)
		a.Reads = append(a.Reads, rel)
		return err
	}))
	users, err := c.referencing(ctx, id.Int64, true)
	if err != nil { // dm_sql_referenced_entities stops at the first object that no longer binds
		var plain error
		if users, plain = c.referencing(ctx, id.Int64, false); plain != nil {
			note("what uses it", plain) // a login may lack the dependency views; the rest still holds
		} else {
			a.Notes = append(a.Notes, "reads and writes not told apart: "+mapErr(err).Error())
		}
	}
	a.Users = users
	jobs, err := c.agentJobs(ctx, name, users)
	note("SQL Agent jobs (msdb)", err)
	a.Users = append(a.Users, jobs...)
	return a, nil
}

func refAction(desc string) string {
	switch desc {
	case "CASCADE", "SET_NULL", "SET_DEFAULT":
		return strings.ToLower(strings.ReplaceAll(desc, "_", " "))
	}
	return ""
}

// referencing lists the objects whose definition references the object. With how, each one's
// own references are read back to tell a write from a read.
func (c *conn) referencing(ctx context.Context, id int64, how bool) ([]engine.User, error) {
	q := `SELECT DISTINCT SCHEMA_NAME(o.schema_id) + '.' + o.name, o.type, COALESCE(OBJECT_SCHEMA_NAME(tr.parent_id) + '.' + OBJECT_NAME(tr.parent_id), ''), %s
FROM sys.sql_expression_dependencies d JOIN sys.objects o ON o.object_id = d.referencing_id
LEFT JOIN sys.triggers tr ON tr.object_id = o.object_id
%s
WHERE d.referenced_id = %d AND d.referencing_id <> %d AND COALESCE(tr.parent_id, 0) <> %d`
	if how {
		q = fmt.Sprintf(q, "CAST(MAX(CAST(r.is_updated AS int)) OVER (PARTITION BY o.object_id) AS bit)",
			"CROSS APPLY sys.dm_sql_referenced_entities(QUOTENAME(SCHEMA_NAME(o.schema_id)) + '.' + QUOTENAME(o.name), 'OBJECT') r", id, id, id) +
			fmt.Sprintf(" AND r.referenced_id = %d", id)
	} else {
		q = fmt.Sprintf(q, "CAST(NULL AS bit)", "", id, id, id)
	}
	var out []engine.User
	err := c.each(ctx, q+" ORDER BY 1", func(r *sql.Rows) error {
		var name, typ, on string
		var upd sql.NullBool
		if err := r.Scan(&name, &typ, &on, &upd); err != nil {
			return err
		}
		u := engine.User{Name: name, Kind: objectKind(strings.TrimSpace(typ)), On: on, How: "reads"}
		switch {
		case !upd.Valid && u.Kind != "view":
			u.How = "mentions"
		case upd.Bool:
			u.How = "writes"
		}
		out = append(out, u)
		return nil
	})
	return out, err
}

func objectKind(t string) string {
	switch t {
	case "V":
		return "view"
	case "P", "PC":
		return "procedure"
	case "TR":
		return "trigger"
	case "FN", "IF", "TF", "FS", "FT":
		return "function"
	}
	return strings.ToLower(t)
}

// agentJobs are the SQL Agent job steps that run in this database and name the object or a
// routine that uses it.
func (c *conn) agentJobs(ctx context.Context, name string, users []engine.User) ([]engine.User, error) {
	var out []engine.User
	err := c.each(ctx, `SELECT j.name, j.enabled, s.step_name, s.command FROM msdb.dbo.sysjobs j JOIN msdb.dbo.sysjobsteps s ON s.job_id = j.job_id
WHERE s.subsystem = 'TSQL' AND s.database_name = DB_NAME() ORDER BY j.name, s.step_id`, func(r *sql.Rows) error {
		var job, step, cmd string
		var enabled bool
		if err := r.Scan(&job, &enabled, &step, &cmd); err != nil {
			return err
		}
		u := engine.User{Kind: "job", Name: job + " / " + step, Text: strings.Join(strings.Fields(cmd), " ")}
		if !enabled {
			u.On = "disabled"
		}
		if word(name).MatchString(cmd) {
			u.How = "mentions"
		}
		for _, f := range users {
			if f.Kind != "procedure" && f.Kind != "function" {
				continue
			}
			bare := f.Name[strings.LastIndexByte(f.Name, '.')+1:]
			if word(bare).MatchString(cmd) && (u.How == "" || f.How == "writes") {
				u.How, u.Via = f.How, f.Name
			}
		}
		if u.How != "" {
			out = append(out, u)
		}
		return nil
	})
	return out, err
}

func word(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^a-z0-9_@#$])\[?` + regexp.QuoteMeta(name) + `\]?($|[^a-z0-9_@#$])`)
}

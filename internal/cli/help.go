package cli

import (
	"sort"
	"strconv"
	"strings"
)

const helpMain = `dbmap: databases for agents and people. Read this whole; no grep, head or tail needed.
Run from any folder: the project is found from where you are (dbmap where shows it).

  dbmap "SELECT ..."              read on the default env: READ ONLY, rolled back, 50 rows
  dbmap prod "SELECT ..."         an env word picks the env; @db or db.env another database
  dbmap c sales.invoice paid_at   columns (only those named after a table); → marks a foreign key
  dbmap t sales.invoice           a table whole: columns, keys, triggers, RLS, what uses it;  t sales: a schema
  dbmap around sales.invoice      what a write sets off and what uses it, whole: triggers with their source,
                                  policies, grants, cascades, views/functions/jobs that write or read it
  dbmap find customer             tables, columns, functions and views named like it (regex), and the
                                  functions, views, triggers and RLS policies whose source uses it
  dbmap fn sales.close_invoice sales.open_invoice -g update   functions, views, triggers; -g matching lines
  dbmap plan -a -s "SELECT ..."   where the time goes (-a runs it, -s summary, --full raw)
  dbmap health [area]             first-glance checks: findings, the number, the next command
  dbmap server [PATTERN]          version, your login's rights, key and changed settings, extensions
  dbmap stats TABLE | bench "A" "B" -r 5   server counters / variants compared by server time
  dbmap wait "SELECT ..." --until ">= 10" --every 5s --timeout 90s     no sleep loops
  dbmap delta "SELECT ..." --after 30s   how the numbers moved
  dbmap try file.sql | dbmap try "UPDATE ..."   runs in a transaction that always rolls back
  dbmap NAME k=v                  a saved query (queries/NAME.sql); dbmap queries [WORD] lists them
  dbmap mig | where | ping | notes [db] | h [failed|slow] | version | update
  dbmap mean sales.invoice.status "1 open, 2 paid, 9 void"   record a meaning real rows confirmed
  dbmap learn "payment has duplicate rows per invoice (checked: ...)"   a finding for next time

Many things in one call (one connection, run side by side, printed in order under "== item"):
  dbmap c sales.invoice crm.customer "SELECT ...; SELECT ..." prod mig
  dbmap <<'Q'        one command per line, SQL until ";", no shell quoting
                     (dbmap prod <<'Q': every line on prod unless it names its env)
  c sales.invoice
  SELECT status, count(*) FROM sales.invoice GROUP BY 1;
  prod SELECT max(version) FROM public.schema_migrations;
  Q

Flags: -x expanded  -j JSON  -c CSV  -t TSV (machine formats: all rows, notes on stderr)
  -n N rows (0 all)  -w N cell width (0 never cut)  --timeout 5m  -u USER  --role R
  -d DB another database on the same server (SQL Server instances hold many)
  --set app.tenant=ID (session setting, for RLS)  --as NAME[=V,...] a preset: login, role, settings
  --comments whole comments  --offline cache only
  --write commit a write (env with access = write, never prod)  --ddl  --all-rows  -P project
  -o FILE every row to the file (.csv .json .tsv or a table), one line on the screen

A wrong name is fixed when only one fix exists: the query reruns and says "-- ran with a → b".
Otherwise the error lists the real names, the columns of every table it names and the joins.
Exit 3 with "CANNOT REACH" means the network/VPN is down: stop and ask the person to fix it.
More: dbmap help TOPIC (query, wait, write, config, errors), dbmap prompt (CLAUDE.md snippet).
`

var helpTopics = map[string]string{
	"query": `Reading
  Each statement is one READ ONLY transaction, rolled back, with the env's timeout (120 s) and a
  2 s lock timeout. Rows stop at -n (50) in the database; values are cut to -w (80) in the
  database with their real size (…[2 MB]); one table stops at 20k characters and says so.
  A statement that took 1 s or more adds a line with its time.
  -x prints one column per line (automatic for one wide row). -j/-c/-t give every row (1000
  unless -n) for pipes. Postgres SQL is split and classified by PostgreSQL's own parser.
  Several statements in one argument run as separate items; a write keeps them together.
`,
	"wait": `Waiting without sleep loops
  dbmap wait "SELECT status FROM job WHERE id = 7" --until "= done"
  dbmap wait "SELECT count(*) FROM import_row" --change          until it differs from the first
  dbmap wait "SELECT count(*) FROM queue" --stable 3             the same value 3 checks in a row
  --every 5s (default)  --timeout 90s (default; keep it under your tool call's own timeout)
  --errors 3: connection failures in a row that are retried before giving up.
  Only changes print. Exit 1 when the timeout passes first.
  dbmap delta "SELECT relname, n_tup_ins FROM pg_stat_user_tables" --after 60s
  prints each row's numbers, their change and change per second; still rows are counted.
`,
	"write": `Writing
  Reads are the default. A write needs --write and an env with access = "write"; a schema change
  also --ddl; UPDATE/DELETE without WHERE also --all-rows. Production refuses writes unless its
  env says allow_prod_write = true. Databases marked no_ddl refuse schema changes always.
  dbmap try a.sql b.sql "SELECT ..."   files and SQL in order, one transaction, always rolled
  back; an error names the file and line. Refused on production.
`,
	"config": `Configuration: dbmap.toml in the project folder (details: docs/config.md in dbmap's repo)
  name = "acme"                scope = ["~/work/acme"]    (folders whose calls resolve here)
  env_file = [".env"]          secrets as ${VAR}; files read as KEY=VALUE, never as shell
  [db.erp] engine = "postgres" | "sqlserver" | "sqlite", default_env = "dev", notes = "notes/erp.md"
  [db.erp.env.dev] host, port, user, password, database | path (sqlite)
    ssh = ["jump", "vm"] tunnel through hops | exec = "docker compose exec -T postgres psql ..."
    needs = ["netbird"], access = "read" | "write", prod = true, timeout = "60s"
  [db.erp.env.dev.users.NAME] another login (-u NAME)
  [db.erp.as.NAME] user, role, params = ["org"], set = { "app.org" = ":org" }   --as NAME=V
  [check.NAME] cmd = "...", ok = "regex", why = "...", fix = "...", run = "..."   for needs
  alert = "dialog" | "notify" | "off", alert_timeout = "60s"   a dead route asks the person
  Project lookup: -P, then the nearest dbmap.toml above, then the deepest registered scope.
`,
	"errors": `When something fails
  ERROR: ... is the database's own message, then lines that fix it: tables named like a wrong
  one, close columns, where a column really lives and how it joins, the columns of every table
  the statement names, the keys between them. Exit 1.
  CANNOT REACH ... (exit 3): the route is down (VPN, ssh hop, server, login). The block says
  what, why and the command the person runs. Agents stop and ask; retrying will not help.
  The person may already have been shown it on screen while your call waited (up to 60 s):
  "person: chose Stop ... wrote: ..." is their answer, follow it and do not ask again.
  Exit 2: the call itself is wrong (unknown word, missing argument, config error).
`,
}

func help(args []string) string {
	if len(args) == 0 {
		return helpMain
	}
	if h, ok := helpTopics[args[0]]; ok {
		return h
	}
	topics := make([]string, 0, len(helpTopics))
	for k := range helpTopics {
		topics = append(topics, k)
	}
	sort.Strings(topics)
	return "no help topic " + args[0] + "; topics: " + strings.Join(topics, ", ") + "\n"
}

// prompt is the snippet for a CLAUDE.md: enough to use dbmap without reading its help.
// promptVersion goes up whenever the prompt below changes, so a project's copy can be told stale.
const promptVersion = 2

var prompt = `## Databases: dbmap

<!-- dbmap prompt ` + strconv.Itoa(promptVersion) + `: dbmap prompt prints the current one -->

` + "`dbmap`" + ` reaches this project's databases from any folder. Output is sized for you: read it
whole, never pipe it through head/tail/grep, and 2>&1 is not needed.

- Write the SQL straight away: ` + "`dbmap \"SELECT ...\"`" + ` (read only, rolled back, 50 rows). A wrong
  table or column with a single fix is corrected and rerun ("-- ran with a → b"); otherwise the
  error lists the real names and the columns of every table the query names.
- Batch: one call per question. ` + "`dbmap c a.x b.y \"SELECT ...; SELECT ...\" prod mig`" + ` or a script:
  ` + "`dbmap <<'Q'`" + ` with one command per line and SQL until ";"; envs before
  ` + "`<<'Q'`" + ` hold for every line.
- Envs: a word before the item (` + "`dbmap prod \"SELECT ...\"`" + `); another database: ` + "`@name`" + `; another
  database on the same server: ` + "`-d NAME`" + ` (a SQL Server instance holds many).
  ` + "`dbmap where`" + ` shows databases, envs, routes, logins, presets (` + "`--as NAME=V`" + `: login, role and
  settings, e.g. what one tenant sees) and which are read only or production.
- Look up: ` + "`dbmap c TABLE [col...]`" + ` columns (→ marks foreign keys: ask for every table you need
  in one call), ` + "`dbmap t TABLE`" + ` whole table, ` + "`dbmap fn NAME... -g PATTERN`" + `. Where a name is used:
  ` + "`dbmap find PATTERN`" + ` (tables, columns, and every function, view, trigger and policy whose source has
  it). The server, your login's rights and the extensions: ` + "`dbmap server [PATTERN]`" + `.
- "nothing found" under row-level security may mean hidden, not none: dbmap says so under the
  result; check as a login that bypasses RLS or with the tenant set before answering "none".
- Before changing rows, or to find the logic around a table: ` + "`dbmap around TABLE`" + ` (triggers and what
  they run, RLS policies, cascades, views, functions and jobs that write or read it).
- Waiting: ` + "`dbmap wait \"SELECT ...\" --until \">= 10\"`" + ` (or --change, --stable 3; --timeout 90s),
  never sleep loops. ` + "`dbmap delta \"SELECT ...\" --after 30s`" + ` for rates.
- Performance: ` + "`dbmap plan -a -s \"SELECT ...\"`" + ` first; ` + "`plan -a`" + ` per node; ` + "`--full`" + ` raw.
  ` + "`dbmap health [area]`" + ` first glance; ` + "`dbmap stats TABLE`" + `; ` + "`dbmap bench \"A\" \"B\"`" + ` compares variants.
- Writes: ` + "`dbmap try file.sql`" + ` always rolls back; ` + "`--write`" + ` commits (never on prod).
- Notes of a database print the first time you touch it; ` + "`dbmap notes NAME`" + ` reprints them. When a
  query against real rows confirms what a column means, record it: ` + "`dbmap mean t.col \"...\"`" + `; a
  trap or convention you found: ` + "`dbmap learn \"... (checked: how)\"`" + `.
- A line "dbmap X is out": tell the person (` + "`dbmap update`" + `); do not update in the middle of a task.
- Exit 3 "CANNOT REACH": the VPN/route is down. Stop and ask the user to fix it; do not retry.
  A "person:" line means they already answered an on-screen alert: follow what it says.
- Saved queries: ` + "`dbmap queries [WORD]`" + ` lists them; ` + "`dbmap NAME k=v`" + ` runs one. ` + "`-o FILE`" + ` puts every
  row in a file and one line on the screen.
- ` + "`dbmap help TOPIC`" + ` (query, wait, write, config, errors) is one short screen.
`

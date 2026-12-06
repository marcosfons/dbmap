# Configuration

A project is a folder with a `dbmap.toml`. dbmap finds it from wherever it is called (see
"Which project"), so the file lives next to the work it serves, usually a `dba` folder.

Secrets never go in `dbmap.toml`: write `${VAR}` and keep the value in an env file the config
names. Env files are read as `KEY=VALUE` lines, literally: never run as shell, so a value with
`;` or `$` stays a value. `${VAR:-default}` gives a default. The process environment wins over
env files.

## Reference

```toml
name = "acme"                    # default: the folder's name
scope = ["~/work/acme"]          # folders whose calls resolve here; default: this folder's parent
env_file = [".env"]              # for every database; paths are relative to this file, ~ is home
default_db = "erp"               # needed when there is more than one [db.*]
meanings = "meanings.tsv"        # where `dbmap mean` records confirmed meanings (the default)
learned = "learned.tsv"          # where `dbmap learn` records findings (the default)
alert = "dialog"                 # a blocked route asks the person: dialog (default), notify, off
alert_timeout = "60s"            # how long the dialog waits for them (keep it under 2 minutes)

[check.office-vpn]               # a precondition an env can need, run when a connection fails
cmd = "scutil --nc status 'Office' | head -1"
ok = "^Connected"                # regex on the output; without it, exit status 0 means up
why = "the servers answer only inside the office VPN"
fix = "connect the Office VPN"   # what the person runs or does
run = "scutil --nc start 'Office'"   # optional: offered as "Run fix" in the alert

[db.erp]
engine = "postgres"              # postgres, sqlserver, sqlite (mysql comes later)
default_env = "dev"              # default: dev, then local, then any non-production env
env_file = ["~/secrets/erp.env"] # adds to the project's env files
notes = "notes/erp.md"           # printed (its first part) the first time a session touches erp
migrations = "postgres/migrations"
migrations_table = "public.schema_migrations"
migrations_column = "version"    # the default; files match when their name starts with it
queries = "queries"              # saved queries: dbmap NAME k=v runs queries/NAME.sql (below)
no_ddl = true                    # vendor-owned schema: schema changes refused, even in try

[db.erp.env.dev]
host = "${ERP_HOST}"             # as seen from the last ssh hop when ssh is set
port = 5432                      # default per engine
user = "${ERP_USER}"
password = "${ERP_PASSWORD}"
database = "erp"
params = { sslmode = "require" } # engine connection parameters
ssh = ["jump", "erp-vm"]         # hops (names from ~/.ssh/config work); the last one forwards
needs = ["netbird:acme", "office-vpn"]   # built in: netbird, or netbird:PROFILE; else a [check.NAME]
access = "read"                  # read (default) or write
timeout = "120s"                 # statement timeout (default 120s)
alert = "notify"                 # this env only: a notification instead of a dialog

[db.erp.env.dev.users.admin]     # another login on the same env: dbmap -u admin ...
user = "${ERP_ADMIN_USER}"
password = "${ERP_ADMIN_PASSWORD}"
access = "write"

[db.erp.as.tenant]               # a preset: dbmap --as tenant=ORG[,PERSON] "SELECT ..."
about = "what the api sees for one organization"
user = "admin"                   # optional: a login of the env (users.NAME)
role = "erp_api"                 # SET LOCAL ROLE (SQL Server: EXECUTE AS USER)
params = ["org", "person"]       # the values after = fill these, in order; one left out is not set
set = { "app.org" = ":org", "app.person" = ":person" }   # session settings; ":name" takes a param

[db.erp.env.prod]
host = "${ERP_PROD_HOST}"
ssh = ["erp-prod"]
prod = true                      # marked in output; writes refused unless allow_prod_write = true

[db.app.env.local]               # SQLite: a file, relative to the project
path = "data/app.db"
```

### Reaching a database

| How | Keys |
|---|---|
| Direct (localhost, LAN, VPN address) | `host`, `port` |
| SSH tunnel through hops | `ssh = ["hop1", "hop2"]` plus `host`/`port` as seen from the last hop |
| A client run by a command (no port open) | `exec = "docker compose exec -T postgres psql -U postgres -d app"`, with `ssh` to run it on a host or `dir` to run it locally |
| SQLite file | `path` |

`port` takes a number or `"${VAR}"`. `-d NAME` runs a call on another database of the same
server (SQL Server keeps many in one instance; a Postgres server too), with its own catalog.

**SQL Server** (`engine = "sqlserver"`) is reached by host and port, with `ssh` hops for a
tunnel. `params` go to the driver: `encrypt = "false" | "true" | "strict"`, and, for a server
whose certificate is self-signed, `TrustServerCertificate = "true"` (it turns off the check of
the server's identity; dbmap names it when the handshake fails). It has no read-only
transaction: a read runs in its own session inside a transaction that is always rolled back,
with `SET LOCK_TIMEOUT 2000` and the server stopping at the row limit, so give it a login that
can only read. `plan` needs the SHOWPLAN permission in the database (`plan -a` runs the
statement, rolled back). `--role` is `EXECUTE AS USER`, `--set k=v` is `sp_set_session_context`.

Tunnels and exec share one ssh master connection per hop chain (sockets in `/tmp/dbmap-UID`),
kept for 30 minutes, so only the first call pays for the handshake.

When a connection fails, dbmap runs the env's `needs` first, then probes the first hop, the ssh
login and the port behind the tunnel, and reports the first thing that is down with what to do
(exit 3). It never reports a dead VPN as a query error.

### When the route is down: the alert

The block is written for the person, but an agent is usually the one reading it. So when
stdout is not a terminal and there is a desktop (macOS without `SSH_CONNECTION`, or Linux with
a display and `zenity`), dbmap also shows it in a dialog and the call waits:

- **Retry**: you fixed it (connected the VPN, started the server); dbmap connects again and the
  agent gets its answer in the same call. Still down: the dialog comes back with the new reason.
- **Run fix**: shown when the fix is a command dbmap may run (`netbird up`, a profile switch,
  a check's `run`); it runs it, then retries.
- **Stop**: the agent gets the block plus `person: chose Stop ... and wrote: "..."` and is told
  not to retry. On macOS the text field carries a message for it ("use the local env").
- Nobody answers within `alert_timeout`: the block goes out as usual, saying so.

One dialog shows at a time across every dbmap process; calls that waited behind it take its
answer when it was about the same database. `alert = "notify"` only posts a notification;
`alert = "off"` or `DBMAP_ALERT=off` turns it off (`DBMAP_ALERT` wins over the config). A
person at a terminal reads the block directly, and `dbmap ping` never asks.

### Saved queries

`queries = "folder"` on a database makes every `folder/NAME.sql` a command: `dbmap NAME k=v`
(`NAME` may have folders: `sizes/table`). Parameters are psql's: `:'name'` a quoted literal,
`:"name"` a quoted name, `:name` the value as written, so the file also runs with `psql -v`.
The leading comment is its help; these lines in it set how it runs:

```sql
-- title: Open invoices of a customer
-- default: customer=1 days=30
-- timeout: 3m
-- role: shop_api
-- What is still open, oldest first. A customer with many is worth a call.
SELECT id, status FROM sales.invoice WHERE customer_id = :'customer' AND ...
```

`dbmap queries [WORD]` lists them with their parameters; one match prints its whole help. A
name that is a command, an env or SQL is never taken for a saved query. On SQL Server a file is
one batch (variables, temp tables, several result sets).

## Which project

1. `-P NAME|PATH` or `DBMAP_PROJECT`.
2. Otherwise the nearest `dbmap.toml` walking up from the current folder is registered in
   `~/.config/dbmap/projects.toml`, and among every registered project the one whose folder or
   `scope` holds the current folder most closely wins.

So with `~/work/acme/dba/dbmap.toml` (scope defaults to `~/work/acme`), a call from
`~/work/acme/api-server` reaches it; with `~/work/shop/database/dba/dbmap.toml` and
`scope = ["~/work/shop"]`, calls from `~/work/shop` and any folder under it do. Two
projects claiming the same folder at the same depth are reported, never guessed.

## Examples

A shop whose Postgres runs in Docker on VMs reached over NetBird, no port open, so psql runs
over ssh; plus a partner's read-only standby that only allowlisted addresses reach.

```toml
name = "shop"
scope = ["~/work/shop"]

[db.shop]
engine = "postgres"
notes = "notes/shop.md"
migrations = "../postgres/migrations"
migrations_table = "public.schema_migrations"

[db.shop.env.local]
exec = "docker compose exec -T postgres psql -U postgres -d shop"
dir = ".."
access = "write"

[db.shop.env.dev]
ssh = ["dev-vm"]
exec = "cd /opt/shop && docker compose exec -T postgres psql -U postgres -d shop"
needs = ["netbird"]
access = "write"

[db.shop.env.prod]
ssh = ["prod-vm"]
exec = "cd /opt/shop && docker compose exec -T postgres psql -U postgres -d shop"
needs = ["netbird"]
prod = true

# A partner's read-only standby that only allowlisted IPs reach: tunnel through the dev VM.
[db.partner]
engine = "postgres"
notes = "notes/partner.md"
env_file = ["../partner/.env"]
[db.partner.env.prod]
host = "${PARTNER_PG_HOST}"
user = "${PARTNER_PG_USER}"
password = "${PARTNER_PG_PASSWORD}"
database = "${PARTNER_PG_DB}"
ssh = ["dev-vm"]
prod = true
```

Then `dbmap "SELECT ..."` runs on shop dev, `dbmap prod "..."` on prod, `dbmap @partner "..."`
on the standby.

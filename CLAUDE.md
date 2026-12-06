# dbmap

One Go binary that AI agents and people use to reach databases. Read `REQUIREMENTS.md` before a
feature: every feature exists to save an agent a tool call, and the IDs there (A8, R5, ...) are
how changes refer to it. `docs/background.md` holds the context behind them (the tools dbmap
replaces, what was measured, design decisions).

## Tracking the work

- `REQUIREMENTS.md` is the source of truth for what exists: every requirement carries
  `[done]`, `[partial]`, `[improve]` or `[missing]`. Update the status (and the "Where it
  stands" summary) in the same change that moves it; say what is still missing on a partial one.
- A new wish or a found flaw becomes a requirement line (or a note on one), not a TODO comment.

## Run and check

```sh
make build            # ./dbmap
make install          # link it into ~/.local/bin (a later make build updates it in place)
make check            # gofmt, vet, tests, leaks: before every commit
make itest            # the whole stack on a throwaway Postgres in Docker: after engine or route changes
make deps             # direct dependencies with a newer release: keep it empty
DBMAP_HOME=/tmp/x     # put config, cache and state in a scratch folder while trying things
```

- A change is done when `make check` passes and a real call still works: a query, a lookup
  and an error with hints, on the scratch SQLite project the tests build and on a Postgres.
- Never test writes, or the refusal of writes, against a real database (dev included): use a
  scratch SQLite file with an env that has `access = "write"`.

## Layout

See README "Layout". Engines live in `internal/engine/<name>` and register in `init`; the CLI
asks for optional abilities (`Planner`, `Routines`) with a type assertion, so an engine adds a
feature without touching the others.

## Rules

- **The engine's parser, never regexes, decides what SQL is.** Postgres goes through
  libpg_query (`postgres/parse.go`): statements, kinds, names and their spans. Rewrites splice
  the spans the parser gave. Text heuristics only route command-line words
  (`engine.LooksLikeSQL`) and serve engines without a parser, and never decide safety: the
  database enforces read only.
- **Reads are safe by construction**: READ ONLY transaction, rolled back, cursor with the row
  limit, timeouts. Writes need `--write` plus `access = "write"`, never on `prod = true`.
- **A stale cache never steers an answer**: lookups verify the catalog by fingerprint; a missing
  name refreshes it; rewrites are proven by rerunning; cached answers say their age.
- **Concurrent sessions are normal**: shared files go through `config.WriteAtomic`,
  `config.AppendLine` or `config.Lock`. No plain `os.WriteFile` on anything under the cache,
  state or config folders.
- **Output for a model**: everything an agent needs on stdout, sized, ending with
  `(dbmap: N chars, read it whole)`; machine formats (-j/-c/-t) keep notes on stderr. No noise:
  no echo of a single item's SQL, no decorative lines, `-` as a separator.
- **A dead route is the person's problem**: return a `route.Blocked` (exit 3) with what, why
  and the fix; never let it surface as a query error.
- **Secrets**: never printed, logged or stored in history; configs take `${VAR}` from env files.
- **No dead code**; comments say why, not history. Dependencies at their latest release.

## Privacy (the repo is public)

- Nothing about the real projects dbmap serves goes in the repo: no company, client, product
  or VPN names, hosts, IPs, local paths (home folders, the owner's project folders), real
  `dbmap.toml` contents, schema, table or column names, queries, data, measurements tied to a
  named project, credentials. That covers code, comments, tests, docs, help text, commit
  messages, tags and release notes.
- Examples use the fictional set in REQUIREMENTS N10: the shop schema (`crm.customer`,
  `sales.invoice`, `sales.invoice_line`, `sales.payment`), Ana Co and Bruno Ltd, `dev-vm`,
  `erp.example`, NetBird profile `acme`, `~/work/acme`. Need a new example: extend that set,
  never copy a real one and rename a few words.
- Real context lives in `private/` (gitignored, its own git): the original background and
  requirements, machine notes, and later the end-to-end tests against real databases (N9).
  Read it for context; never copy from it into tracked files.
- `make leaks` (run by `make check`) refuses the patterns in `private/leaks.txt` in every file,
  untracked ones included, and in commit messages. A new private name met while working gets
  a pattern there in the same change.

## Git and releases

- **Commit messages are one line**: a short imperative subject, nothing else. No body, no
  paragraphs, no `Co-Authored-By` or any other trailer or attribution.
- Remote `git@github.com:marcosfons/dbmap.git` (private). `main` is pushed; never rewrite pushed
  history unless the owner asks.
- Run `make check` before every commit; it includes `make leaks`.
- Release: add the version to `CHANGELOG.md`, bump `Version` in `internal/cli/cli.go` and the
  release badge in `README.md`, update "Where it stands" in `REQUIREMENTS.md`, `make check`,
  commit, tag `vX.Y.Z`, push the tag, then
  `gh release create vX.Y.Z --title "dbmap X.Y.Z" --notes-file <that CHANGELOG section>`.
  0.x until every v1 requirement is done.

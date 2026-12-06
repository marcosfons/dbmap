# dbmap: one Go binary. `make install` builds it here and links it into ~/.local/bin, so a
# later `make` updates the installed command in place.
PREFIX ?= $(HOME)/.local
BIN := $(PREFIX)/bin

.PHONY: build install uninstall test check leaks itest deps

build:              ## build ./dbmap (stripped)
	@go build -trimpath -ldflags "-s -w" -o dbmap .

install: build      ## link ./dbmap into $(BIN) (default ~/.local/bin)
	@mkdir -p "$(BIN)"
	@ln -sfn "$(CURDIR)/dbmap" "$(BIN)/dbmap"
	@echo "installed $(BIN)/dbmap -> $(CURDIR)/dbmap"

uninstall:          ## remove the link (caches stay in ~/.cache/dbmap, history in ~/.local/state/dbmap)
	@rm -f "$(BIN)/dbmap"

test:               ## unit tests
	@go test ./...

check: leaks        ## formatting, vet, tests and the leak check: run before every commit
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt needed"; exit 1; }
	@go vet ./...
	@go test ./...

# A throwaway Postgres in Docker for the integration test (not part of check: it needs Docker).
ITEST_PG := dbmap-itest
itest:              ## the whole stack against a scratch Postgres in Docker (pgx and psql routes)
	@docker rm -f $(ITEST_PG) >/dev/null 2>&1 || true
	@docker run -d --rm --name $(ITEST_PG) -e POSTGRES_PASSWORD=itest -p 127.0.0.1:55499:5432 postgres:18 >/dev/null
	@for i in $$(seq 1 30); do docker exec $(ITEST_PG) pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done; sleep 1
	@DBMAP_TEST_POSTGRES="host=127.0.0.1 port=55499 user=postgres password=itest dbname=postgres" \
	  DBMAP_TEST_PSQL="docker exec -i $(ITEST_PG) psql -X -U postgres" \
	  go test -count=1 -run TestPostgres ./internal/cli; s=$$?; docker rm -f $(ITEST_PG) >/dev/null; exit $$s

# The patterns are private (private/ is gitignored); without the file there is nothing to check.
leaks:              ## refuse private names in files, untracked ones included, and commit messages
	@test -f private/leaks.txt || exit 0; \
	pat=$$(grep -vE '^[[:space:]]*(#|$$)' private/leaks.txt | paste -sd'|' -); \
	files=$$(git grep --untracked -nIiE "$$pat" -- . ':!private' | cut -c1-160); \
	msgs=$$(git log --all --format='%h %B' | grep -iE "$$pat" | cut -c1-160); \
	test -z "$$files$$msgs" || { echo "private names (private/leaks.txt) found:"; echo "$$files"; echo "$$msgs"; exit 1; }

deps:               ## direct dependencies with a newer release (keep this list empty)
	@go list -m -u -f '{{if and (not .Indirect) .Update}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}' all

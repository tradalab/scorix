# Scorix Project Makefile
#
# Install scorix CLI first:
#   go install github.com/tradalab/scorix/cmd/scorix@latest
SCORIX_CLI := scorix

gen:
	$(SCORIX_CLI) generate proto -d .
	$(SCORIX_CLI) generate model -d .

# Force-regenerate everything. Destroys custom edits in *_model.go and logic
# files - only use after committing local changes.
gen-force:
	$(SCORIX_CLI) generate proto -d . --force
	$(SCORIX_CLI) generate model -d . --force

dev:
	$(SCORIX_CLI) dev

shell-build:
	cd shell && pnpm build

shell-dev:
	cd shell && pnpm dev

run: build
	./dist/{{ .Name }}

run-web: build
	./dist/{{ .Name }} -mode=web

build:
	$(SCORIX_CLI) build -o dist/{{ .Name }}

# Neither half may write: a lint that runs `eslint --fix` passes on code nobody committed.
lint:
	$(SCORIX_CLI) lint
	cd shell && pnpm lint

test:
	$(SCORIX_CLI) test

# Everything a change has to pass, in one run.
check:
	$(SCORIX_CLI) check

.PHONY: gen gen-force dev shell-build shell-dev run run-web build lint test check

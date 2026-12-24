#!/usr/bin/env bash
# What CI runs, on this machine. Green here is green there.
#
#   scripts/check.sh        lint and test, then pg when AGENT_LOOP_PG_DSN is set
#   scripts/check.sh lint   formatting, vet, staticcheck, module map, file sizes, known vulnerabilities
#   scripts/check.sh test   unit tests, fuzz seeds, replayed scenarios and the example workflow, offline
#   scripts/check.sh pg     the Postgres store against AGENT_LOOP_PG_DSN (make pg-up gives one)
set -euo pipefail
cd "$(dirname "$0")/.."

lint() {
	local unformatted
	unformatted=$(gofmt -l .)
	[ -z "$unformatted" ] || { echo "gofmt: $unformatted" >&2; return 1; }
	go build ./...
	go vet ./...
	go vet -tags=pg ./...
	go vet -tags=rest ./...
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -tags=pg ./...
	scripts/imports.sh
	scripts/sizes.sh
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
}

tests() {
	go test -race -count=1 ./...
	go run ./cmd/example-workflow >/dev/null
}

pg() {
	: "${AGENT_LOOP_PG_DSN:?set it to a Postgres with pgvector; make pg-up starts one}"
	go test -tags=pg -race -count=1 ./store/pg/...
}

case ${1:-all} in
lint) lint ;;
test) tests ;;
pg) pg ;;
all)
	lint
	tests
	if [ -n "${AGENT_LOOP_PG_DSN:-}" ]; then
		pg
	else
		echo "pg: NOT RUN, AGENT_LOOP_PG_DSN is not set (make pg-up)" >&2
	fi
	;;
*)
	echo "usage: scripts/check.sh [lint|test|pg]" >&2
	exit 2
	;;
esac

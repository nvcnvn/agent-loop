#!/usr/bin/env bash
# Holds every tracked file to what a reader takes in whole: Go to 1,000 lines, tests included, and
# Markdown to 60 KiB. Split a file that outgrows its limit by topic; there is no list of exceptions.
set -euo pipefail
cd "$(dirname "$0")/.."

git ls-files -co --exclude-standard '*.go' '*.md' | while IFS= read -r f; do
	[ -f "$f" ] || continue
	case $f in
	*.go) size=$(wc -l <"$f") limit=1000 unit=lines ;;
	*) size=$(wc -c <"$f") limit=61440 unit=bytes ;;
	esac
	[ "$size" -le "$limit" ] || echo "sizes: $f is $((size)) $unit, over the limit of $limit: split it"
done | { ! grep . >&2; }

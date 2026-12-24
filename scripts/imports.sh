#!/usr/bin/env bash
# The module map: which of our packages each package may import. Dependencies point inward to core
# and the ports, adapters are known only to the binaries, and tests are free. An import that is not
# listed fails; widen the map only when the design changes.
set -euo pipefail
cd "$(dirname "$0")/.."

map='
core:
observe:
policy: core
model: core
model/ollama: core model
model/openai: core model
store: core
store/pg: core store
store/storetest: core store
tool: core
tool/mcp: core tool
tool/memory: core model store tool
runtime: core model observe policy store tool
api: core model observe policy runtime store tool tool/memory
scenario:
cmd/agent-loop: *
cmd/example-workflow: *
cmd/eval: core
cmd/hello: *
'
module=$(go list -m)
go list -f '{{.ImportPath}} {{join .Imports " "}}' ./... | MAP=$map awk -v m="$module/" '
BEGIN {
	n = split(ENVIRON["MAP"], rows, "\n")
	for (i = 1; i <= n; i++) {
		k = split(rows[i], p, ":")
		if (k == 2) allowed[p[1]] = " " p[2] " "
	}
}
{
	pkg = $1
	sub("^" m, "", pkg)
	if (!(pkg in allowed)) { print pkg " is not in the module map"; next }
	for (i = 2; i <= NF; i++) {
		if (index($i, m) != 1) continue
		dep = substr($i, length(m) + 1)
		if (allowed[pkg] !~ /\*/ && index(allowed[pkg], " " dep " ") == 0) print pkg " may not import " dep
	}
}' | sed 's/^/imports: /' | { ! grep . >&2; }

//go:build pg

package pg_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// docs/02-postgres-schema.sql is what the migrations leave, up to the order of columns.
func TestPg_SchemaDocMatchesMigrations(t *testing.T) {
	freshStore(t)
	doc, err := os.ReadFile("../../docs/02-postgres-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "CREATE SCHEMA doc; SET LOCAL search_path = doc, public;\n"+string(doc)); err != nil {
		t.Fatal(err)
	}
	describe := func(schema string) []string {
		rows, err := tx.Query(ctx, `
			SELECT format('%s.%s %s null=%s default %s', c.relname, a.attname, format_type(a.atttypid, a.atttypmod), NOT a.attnotnull, pg_get_expr(d.adbin, d.adrelid))
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			WHERE c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped AND c.relnamespace = $1::text::regnamespace
			UNION ALL SELECT format('%s %s', conrelid::regclass, pg_get_constraintdef(oid)) FROM pg_constraint
			WHERE contype <> 'n' AND conrelid <> 0 AND connamespace = $1::text::regnamespace
			UNION ALL SELECT indexdef FROM pg_indexes WHERE schemaname = $1`, schema)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		for i := range got {
			got[i] = strings.NewReplacer("public.", "", "doc.", "").Replace(got[i])
		}
		slices.Sort(got)
		return got
	}
	want, got := describe("public"), describe("doc")
	for _, line := range want {
		if !slices.Contains(got, line) {
			t.Errorf("the migrations have, and the document has not: %s", line)
		}
	}
	for _, line := range got {
		if !slices.Contains(want, line) {
			t.Errorf("the document has, and the migrations have not: %s", line)
		}
	}
	if len(want) < 100 {
		t.Fatalf("only %d lines describe the schema", len(want))
	}
}

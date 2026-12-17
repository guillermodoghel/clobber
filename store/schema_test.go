package store

import (
	"context"
	"testing"

	"github.com/clobberhq/clobber/store/storetest"
	"github.com/jackc/pgx/v5"
)

// WithSchema is what lets a projection share a database that belongs to something else: every
// table lands in its own schema, and the public schema stays untouched.
func TestWithSchemaKeepsTheTablesInTheirSchema(t *testing.T) {
	dsn := storetest.ScratchDB(t)
	ctx := context.Background()

	st, err := Open(ctx, dsn, WithSchema("projection"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Twice: Migrate must stay idempotent with the schema in front.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)

	var inSchema int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'projection'`,
	).Scan(&inSchema); err != nil {
		t.Fatalf("counting: %v", err)
	}
	if inSchema == 0 {
		t.Fatal("no tables landed in the projection schema")
	}
	var inPublic int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'`,
	).Scan(&inPublic); err != nil {
		t.Fatalf("counting public: %v", err)
	}
	if inPublic != 0 {
		t.Fatalf("%d tables leaked into public", inPublic)
	}

	// And a query through the pool resolves the schema-local table.
	if _, err := st.pool.Exec(ctx,
		`INSERT INTO progress (cell, seq) VALUES ('cell-test', 7)
		 ON CONFLICT (cell) DO UPDATE SET seq = 7`); err != nil {
		t.Fatalf("writing through the pool: %v", err)
	}
	if seq, err := st.watermark(ctx, "cell-test"); err != nil || seq != 7 {
		t.Fatalf("watermark = %d (%v), want 7", seq, err)
	}

	// A name that would need quoting is refused, not quoted: the identifier is concatenated
	// into DDL and the refusal is the injection surface's whole closure.
	if _, err := Open(ctx, dsn, WithSchema(`bad"schema`)); err == nil {
		t.Fatal("a quoted schema name must be refused")
	}
	if _, err := Open(ctx, dsn, WithSchema("1starts_with_digit")); err == nil {
		t.Fatal("a leading digit must be refused")
	}
}

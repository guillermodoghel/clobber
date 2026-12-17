// Package storetest provides the scratch Postgres databases the projection tests run against.
// Tests create a throwaway database per test and drop it afterwards, so they can assert against
// full table contents without stepping on each other, and the suite skips (loudly) when no
// Postgres is reachable rather than failing a machine that does not have one.
package storetest

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// adminDSNs are tried in order to find a Postgres to create scratch databases in.
// CLOBBER_TEST_PG overrides everything.
func adminDSNs() []string {
	if dsn := os.Getenv("CLOBBER_TEST_PG"); dsn != "" {
		return []string{dsn}
	}
	return []string{
		"postgres://localhost:5432/postgres",
		"postgres:///postgres?host=%2Ftmp",
	}
}

// ScratchDB creates a throwaway database and returns its DSN. The database is dropped when the
// test finishes. Skips the test when no Postgres answers.
func ScratchDB(t *testing.T) string {
	t.Helper()
	// 15 seconds, not 5: the whole suite runs these tests in parallel against one dockerized
	// Postgres, and connection setup under that load has been seen past 5 on an idle laptop.
	// A scratch database harness that flakes teaches people to ignore red, which is worse than
	// the ten extra seconds a real outage would cost here.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var admin *pgx.Conn
	var adminDSN string
	var lastErr error
	for _, dsn := range adminDSNs() {
		c, err := pgx.Connect(ctx, dsn)
		if err == nil {
			admin, adminDSN = c, dsn
			break
		}
		lastErr = err
	}
	if admin == nil {
		t.Skipf("no Postgres reachable for projection tests (set CLOBBER_TEST_PG): %v", lastErr)
	}

	name := fmt.Sprintf("clobber_test_%d_%04d", time.Now().UnixNano(), rand.Intn(10000))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		admin.Close(ctx)
		t.Fatalf("creating scratch database: %v", err)
	}
	admin.Close(ctx)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			t.Logf("dropping %s: %v", name, err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Logf("dropping %s: %v", name, err)
		}
	})

	// The admin DSNs above always reference the maintenance database "postgres" exactly once,
	// as the URL path; point the scratch DSN at the new database instead.
	switch {
	case strings.Contains(adminDSN, "/postgres?"):
		return strings.Replace(adminDSN, "/postgres?", "/"+name+"?", 1)
	case strings.HasSuffix(adminDSN, "/postgres"):
		return strings.TrimSuffix(adminDSN, "postgres") + name
	default:
		t.Fatalf("cannot derive a scratch DSN from %q", adminDSN)
		return ""
	}
}

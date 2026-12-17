import "server-only";
import postgres from "postgres";
import { MIGRATIONS, SCHEMA_STATEMENTS } from "./schema";
import { timed } from "./timed";

// Lazy singleton so the module can be imported at build time without a
// DATABASE_URL, and so Vercel serverless instances reuse one connection.
let client: postgres.Sql | undefined;
let schemaReady: Promise<void> | undefined;

// One fixed advisory lock id for the whole migration runner: two serverless
// instances starting at once must not apply the same migration twice.
const MIGRATION_LOCK = "select pg_advisory_xact_lock(7412990321)";

// pg_advisory_xact_lock waits forever by default, and forever is a real
// duration here: a Vercel instance that froze mid transaction keeps the lock
// until its connection dies, and every instance behind it blocks on a page
// render. That is what turned /dashboard/admin into a 300 second function
// timeout (CLO-271). A lock we cannot take in five seconds is one another
// instance is holding, and failing says so; the next request retries.
const MIGRATION_TX_BOUNDS = [
  "set local lock_timeout = '5s'",
  "set local statement_timeout = '30s'",
];

// A connection that never establishes is the other unbounded wait: every fetch
// in this dashboard carries AbortSignal.timeout, and until now the database
// carried nothing.
const CONNECT_TIMEOUT_S = 10;

// How many of this instance's reads may be in flight at once.
//
// It was 1, "so Vercel serverless instances reuse one connection", and one
// connection is a queue: a screen whose sections read in parallel does not read
// in parallel at all, it reads one at a time behind whoever got there first.
// /dashboard/admin is four concurrent readers, and the timing log of a single
// render says exactly what that costs (CLO-271):
//
//   admin.openRequests ok 210ms
//   admin.signups      failed 10001ms: the dashboard database did not answer within 10s.
//   admin.botEnvs      failed 10001ms
//   layout.orgNav      failed 10002ms
//
// The same database, in the same render, answering one of them in 210 ms and
// starving the other three for the full deadline. They were never waiting on
// Postgres, they were waiting on each other. Note the number they fail at:
// READ_DEADLINE_MS and CONNECT_TIMEOUT_S are both ten seconds, so a starved
// reader is racing its own deadline against postgres.js giving up on the pool,
// and either way the section renders an error next to a database that is idle.
//
// Four, not more: this is a pooler (the Supabase transaction pooler, which
// exists to take many client connections and multiplex them onto few server
// ones), so the cost of a connection here is small, and four covers the widest
// screen in the dashboard with room over. A pool is not a leak: max is a
// ceiling on concurrency, not a number of sockets held open.
const POOL_MAX = 4;

function getClient(): postgres.Sql {
  if (!client) {
    const url = process.env.DATABASE_URL;
    if (!url) {
      throw new Error("DATABASE_URL is not set");
    }
    // Supabase over the "Transaction" pooler URL (port 6543): the pooler
    // runs in transaction mode and does not support prepared statements,
    // which postgres.js uses by default, hence prepare: false. ssl is taken
    // from the URL (Supabase URLs carry sslmode=require).
    client = postgres(url, {
      max: POOL_MAX,
      prepare: false,
      connect_timeout: CONNECT_TIMEOUT_S,
    });
  }
  return client;
}

async function ensureSchema(sql: postgres.Sql): Promise<void> {
  for (const stmt of SCHEMA_STATEMENTS) {
    await sql.unsafe(stmt);
  }

  // Read the applied set once, WITHOUT a lock, and only enter the locking path
  // for migrations that are actually missing. On a schema that is up to date,
  // which is every cold start between two deploys, this whole function is now
  // three "create table if not exists" and one select: the advisory lock is off
  // the request path entirely rather than taken fourteen times to learn nothing
  // (CLO-271). The lock still guards the write, which is what it was for.
  const applied = new Set(
    (await sql<{ name: string }[]>`select name from schema_migrations`).map(
      (row) => row.name,
    ),
  );

  for (const migration of MIGRATIONS) {
    if (applied.has(migration.name)) {
      continue;
    }
    await sql.begin(async (tx) => {
      for (const bound of MIGRATION_TX_BOUNDS) {
        await tx.unsafe(bound);
      }
      await tx.unsafe(MIGRATION_LOCK);
      // Re-read inside the lock: the instance that held it may have been
      // applying this very migration while we waited.
      const done = await tx<{ name: string }[]>`
        select name from schema_migrations where name = ${migration.name}
      `;
      if (done.length > 0) {
        return;
      }
      for (const stmt of migration.statements) {
        await tx.unsafe(stmt);
      }
      await tx`insert into schema_migrations (name) values (${migration.name})`;
    });
  }
}

// All queries go through db(): it hands back the client after making sure the
// schema exists (checked once per process; create table if not exists plus the
// recorded migrations after).
export async function db(): Promise<postgres.Sql> {
  const sql = getClient();
  if (!schemaReady) {
    schemaReady = ensureSchema(sql);
  }
  try {
    // Timed on its own, because "the database did not answer" has two very
    // different causes and the caller's line cannot tell them apart: the schema
    // check at the front of a cold start, or the query behind it. Only the
    // first call of a process does any work here; the rest await a settled
    // promise and report 0ms.
    await timed("db.ready", () => schemaReady!);
  } catch (err) {
    schemaReady = undefined; // retry on the next call
    throw err;
  }
  return sql;
}

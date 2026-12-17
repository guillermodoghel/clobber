import crypto from "node:crypto";
import { NextResponse } from "next/server";
import { db } from "@/lib/db";
import { encryptSecret } from "@/lib/crypto";
import {
  createKey,
  createPublishableKey,
  createTenant,
  CellError,
} from "@/lib/cp";

// POST /api/admin/recreate-environments: the reconciliation half of a cell reset. The sandbox
// is published as resettable; when a reset happens, every environment row here points at a
// tenant that no longer exists on the cell. This walks the rows, recreates each tenant through
// the admin API, mints and stores a fresh management key (encrypted, same scheme as creation)
// and a fresh publishable key, revokes the dashboard's record of user-minted keys (their
// secrets died with the old cell) and forgets the old accounts. Balances, markets and orders
// are gone; that is what a reset means, and the tool exists so a reset costs minutes, not an
// afternoon of hand surgery.
//
// Guarded by SIM_TARGETS_TOKEN, the operator-grade token the bot fleet already holds. It lives
// server-side only; a browser never calls this.
export async function POST(req: Request): Promise<NextResponse> {
  const want = process.env.SIM_TARGETS_TOKEN;
  if (!want) {
    return NextResponse.json({ error: "Not configured." }, { status: 503 });
  }
  const got = (req.headers.get("authorization") ?? "").replace(/^Bearer /, "");
  const a = crypto.createHash("sha256").update(got).digest();
  const b = crypto.createHash("sha256").update(want).digest();
  if (!crypto.timingSafeEqual(a, b)) {
    return NextResponse.json({ error: "Unauthorized." }, { status: 401 });
  }

  const log: string[] = [];
  try {
    const sql = await db();
    const envs = await sql<
      { id: string; name: string; cell_tenant_id: string }[]
    >`select id, name, cell_tenant_id from environments order by created_at`;

    for (const env of envs) {
      let mgmt;
      try {
        // A fresh cell answers 201 with the tenant's first admin key; a tenant that survived
        // (or was already recreated) answers 409 and gets a new key minted instead.
        mgmt = await createTenant(env.cell_tenant_id);
      } catch (err) {
        if (err instanceof CellError && err.status === 409) {
          mgmt = await createKey(env.cell_tenant_id, "admin", "test");
        } else {
          log.push(`${env.id} (${env.name}): FAILED ${err instanceof Error ? err.message : err}`);
          continue;
        }
      }
      let publishable: string | null = null;
      try {
        publishable = (await createPublishableKey(env.cell_tenant_id)).secret;
      } catch {
        // the live screens backfill lazily
      }
      await sql`
        update environments
        set mgmt_key_id = ${mgmt.id},
            mgmt_key_encrypted = ${encryptSecret(mgmt.secret, env.id)},
            publishable_key = ${publishable}
        where id = ${env.id}
      `;
      await sql`
        update api_keys set revoked_at = now()
        where environment_id = ${env.id} and revoked_at is null
      `;
      await sql`delete from env_accounts where environment_id = ${env.id}`;
      log.push(`${env.id} (${env.name}): tenant ${env.cell_tenant_id} ready, keys rotated`);
    }
    return NextResponse.json({ ok: true, log });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail, log }, { status: 500 });
  }
}

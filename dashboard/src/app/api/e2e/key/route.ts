import { NextResponse } from "next/server";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { requireRole } from "@/lib/members";
import { orgOf } from "@/lib/provision";
import { createKey } from "@/lib/cp";

const ROLES = ["admin", "trading", "read_only"] as const;
type Role = (typeof ROLES)[number];

// Sandbox environments mint test keys (ck_test_ prefix on the cell side), same as
// src/app/actions.ts mintKey.
const KEY_KIND = "test" as const;

// POST /api/e2e/key: test-only, mounted only when E2E_LOGIN_SECRET is set. Mirrors
// src/app/actions.ts mintKey (the same createKey call, the same admin-role gate, the same
// api_keys bookkeeping) so dashboard/scripts/e2e-signup.mjs exercises the real key-minting
// path without needing to POST a Next.js server action id.
export async function POST(req: Request): Promise<NextResponse> {
  const secret = process.env.E2E_LOGIN_SECRET;
  if (!secret) {
    return NextResponse.json({ error: "not found" }, { status: 404 });
  }
  if (req.headers.get("authorization") !== `Bearer ${secret}`) {
    return NextResponse.json({ error: "unauthorized" }, { status: 401 });
  }

  const who = await orgOf(await auth());
  if (!who.ok) {
    return NextResponse.json({ error: who.error }, { status: 401 });
  }

  let body: { envId?: string; role?: string };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "invalid JSON body" }, { status: 400 });
  }
  const envId = (body.envId ?? "").trim();
  const role = (body.role ?? "") as Role;
  if (!ROLES.includes(role)) {
    return NextResponse.json(
      { error: "role must be admin, trading or read_only" },
      { status: 400 },
    );
  }

  try {
    const sql = await db();
    if (role === "admin") {
      const gate = await requireRole(sql, who.userId, who.orgId, "admin");
      if (!gate.ok) {
        return NextResponse.json({ error: gate.error }, { status: 403 });
      }
    }
    const [env] = await sql<{ cell_tenant_id: string }[]>`
      select cell_tenant_id from environments
      where id = ${envId} and org_id = ${who.orgId}
    `;
    if (!env) {
      return NextResponse.json({ error: "unknown environment" }, { status: 404 });
    }

    const key = await createKey(env.cell_tenant_id, role, KEY_KIND);
    await sql`
      insert into api_keys (id, environment_id, role, kind)
      values (${key.id}, ${envId}, ${role}, ${KEY_KIND})
      on conflict (id) do nothing
    `;
    return NextResponse.json({ key: { id: key.id, secret: key.secret, role } });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 500 });
  }
}

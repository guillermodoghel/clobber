import { NextResponse } from "next/server";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { requireRole } from "@/lib/members";
import { orgOf, provisionEnvironment } from "@/lib/provision";

// POST /api/e2e/provision: test-only, mounted only when E2E_LOGIN_SECRET is set (see
// src/auth.ts for the matching credentials provider, and its comment on why that env var
// must never reach Vercel). dashboard/scripts/e2e-signup.mjs drives this instead of the
// create-environment form's server action: those are POSTs carrying an
// internal Next.js action id minted at build time, which a plain-Node script with no
// dependencies has no practical way to reconstruct. Every check a real request goes through
// still runs: the session cookie names the signed-in user (auth()), orgOf resolves their
// org, requireRole re-checks admin (CLAUDE.md: creating environments is admin-only), and provisionEnvironment is the exact function the UI's own server action
// (src/app/actions.ts createEnvironment) calls, so this exercises the real provisioning
// path, not a parallel one.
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

  let body: { envName?: string };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "invalid JSON body" }, { status: 400 });
  }
  const envName = (body.envName ?? "").trim();
  if (!envName) {
    return NextResponse.json({ error: "envName is required" }, { status: 400 });
  }

  try {
    const sql = await db();
    const gate = await requireRole(sql, who.userId, who.orgId, "admin");
    if (!gate.ok) {
      return NextResponse.json({ error: gate.error }, { status: 403 });
    }

    const result = await provisionEnvironment(who.orgId, envName, null);
    if (!result.ok) {
      return NextResponse.json({ error: result.error }, { status: 502 });
    }
    return NextResponse.json({
      envId: result.envId,
      adminKey: result.adminKey,
      mgmtError: result.mgmtError,
      keyError: result.keyError,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 500 });
  }
}

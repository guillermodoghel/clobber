"use server";

// The org switcher's server half (W5-D1 in docs/BACKLOG.md, "membership-aware
// orgOf"). Setting the cookie is gated the same way every other membership
// check in this app is: a DB query, never the client's word alone, so a
// tampered cookie value can at most be silently ignored, never smuggle a user
// into an org they are not a member of (orgOf's resolveOrgId re-checks
// membership again on every read anyway, this only avoids writing a cookie
// that could never win).

import { cookies } from "next/headers";
import { revalidatePath } from "next/cache";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { ORG_COOKIE_NAME } from "@/lib/members";
import { ensureUser } from "@/lib/users";
import type { ActionResult } from "@/lib/types";

export async function switchOrg(orgId: number): Promise<ActionResult> {
  const session = await auth();
  if (!session?.githubId) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }
  if (!Number.isInteger(orgId) || orgId <= 0) {
    return { ok: false, error: "Unknown org." };
  }

  try {
    const { userId } = await ensureUser(session);
    const sql = await db();
    const [membership] = await sql<{ org_id: number }[]>`
      select org_id from org_members
      where org_id = ${orgId} and user_id = ${userId}
    `;
    if (!membership) {
      return { ok: false, error: "You are not a member of that org." };
    }
    cookies().set(ORG_COOKIE_NAME, String(orgId), {
      httpOnly: true,
      sameSite: "lax",
      path: "/",
      maxAge: 60 * 60 * 24 * 365,
    });
    revalidatePath("/", "layout");
    return { ok: true, message: "Switched." };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Could not switch orgs: ${detail}` };
  }
}

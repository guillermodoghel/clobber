"use server";

import { auth } from "@/auth";
import { db } from "@/lib/db";
import { readRequest, recordRequest } from "@/lib/goLive";
import { orgOf } from "@/lib/provision";
import type { GoLiveResult } from "@/lib/types";

// The submit behind the "Go live" form (CLO-262). The identity comes from the
// session, never from the form: who is asking is the one thing we already know
// and the one thing a form field could get wrong.
export async function requestProduction(
  _prev: GoLiveResult | null,
  formData: FormData,
): Promise<GoLiveResult> {
  const session = await auth();
  if (!session?.githubId) {
    return { ok: false, error: "You are signed out. Sign in again." };
  }

  const posted: Record<string, string | undefined> = {};
  for (const [key, value] of formData.entries()) {
    if (typeof value === "string") posted[key] = value;
  }
  const read = readRequest(posted);
  if (!read.ok) return { ok: false, error: read.error };

  // An org we cannot resolve is not a reason to drop the request: the user is
  // who we answer, the org is context. It is recorded as null and the operator
  // screen still names the person.
  const who = await orgOf(session);
  try {
    const sql = await db();
    if (!who.ok) {
      return { ok: false, error: who.error };
    }
    await recordRequest(sql, who.userId, who.orgId, read.request);
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Could not record the request: ${detail}` };
  }

  return { ok: true, email: read.request.email };
}

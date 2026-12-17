"use server";

// Server actions for /dashboard/members (W5-D1 in docs/BACKLOG.md). Every
// action re-checks admin on the server: the page hiding the invite form and
// the role/remove controls from a developer is navigation, this is the gate,
// per CLAUDE.md ("role changes are admin-only").

import { revalidatePath } from "next/cache";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import {
  DEFAULT_INVITE_ROLE,
  GITHUB_LOGIN_SHAPE,
  ROLES,
  isRole,
  requireRole,
  type Role,
} from "@/lib/members";
import { orgOf } from "@/lib/provision";
import type { ActionResult } from "@/lib/types";

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

type AdminLookup =
  | { ok: true; userId: number; orgId: number }
  | { ok: false; error: string };

async function requireAdmin(): Promise<AdminLookup> {
  const who = await orgOf(await auth());
  if (!who.ok) return who;
  try {
    const sql = await db();
    const gate = await requireRole(sql, who.userId, who.orgId, "admin");
    if (!gate.ok) return { ok: false, error: gate.error };
    return { ok: true, userId: who.userId, orgId: who.orgId };
  } catch (err) {
    return {
      ok: false,
      error: `Could not reach the dashboard database: ${errorMessage(err)}`,
    };
  }
}

// Invite a GitHub login into this org. Lands as developer unless the admin
// picks admin explicitly; claimed on the invited login's next sign-in
// (users.ts's ensureUser), same as the operator's environment invites.
export async function inviteMember(
  _prev: ActionResult | null,
  formData: FormData,
): Promise<ActionResult> {
  const admin = await requireAdmin();
  if (!admin.ok) return { ok: false, error: admin.error };

  const login = String(formData.get("github_login") ?? "")
    .trim()
    .replace(/^@/, "");
  const roleField = String(formData.get("role") ?? "") || DEFAULT_INVITE_ROLE;
  if (!GITHUB_LOGIN_SHAPE.test(login)) {
    return { ok: false, error: "Give a GitHub login (letters, digits, hyphens)." };
  }
  if (!isRole(roleField)) {
    return { ok: false, error: "Pick a role: admin or developer." };
  }

  try {
    const sql = await db();
    // A login already a member of this org has nothing to claim.
    const [existing] = await sql<{ user_id: number }[]>`
      select m.user_id
      from org_members m
      join users u on u.id = m.user_id
      where m.org_id = ${admin.orgId} and lower(u.login) = ${login.toLowerCase()}
    `;
    if (existing) {
      return { ok: false, error: "That GitHub login is already a member." };
    }
    await sql`
      insert into member_invites (org_id, github_login, role, invited_by)
      values (${admin.orgId}, ${login}, ${roleField}, ${admin.userId})
    `;
    revalidatePath("/dashboard/members");
    return {
      ok: true,
      message: `Invited ${login} as ${roleField}. It lands the next time they sign in.`,
    };
  } catch (err) {
    return { ok: false, error: `Could not record the invite: ${errorMessage(err)}` };
  }
}

// Cancel a member invite nobody has claimed yet.
export async function cancelMemberInvite(inviteId: number): Promise<ActionResult> {
  const admin = await requireAdmin();
  if (!admin.ok) return { ok: false, error: admin.error };

  try {
    const sql = await db();
    const rows = await sql`
      delete from member_invites
      where id = ${inviteId} and org_id = ${admin.orgId} and claimed_at is null
      returning id
    `;
    if (rows.length === 0) {
      return { ok: false, error: "That invite was already claimed or does not exist." };
    }
    revalidatePath("/dashboard/members");
    return { ok: true, message: "Invite cancelled." };
  } catch (err) {
    return { ok: false, error: `Could not cancel the invite: ${errorMessage(err)}` };
  }
}

// Change an existing member's role. The org owner's role is fixed at admin:
// "owner stays a member with admin" per docs/BACKLOG.md, and this dashboard
// has no way to transfer ownership yet.
export async function changeMemberRole(
  memberUserId: number,
  role: Role,
): Promise<ActionResult> {
  const admin = await requireAdmin();
  if (!admin.ok) return { ok: false, error: admin.error };
  if (!isRole(role) || !ROLES.includes(role)) {
    return { ok: false, error: "Pick a role: admin or developer." };
  }

  try {
    const sql = await db();
    const [owner] = await sql<{ owner_user_id: number }[]>`
      select owner_user_id from orgs where id = ${admin.orgId}
    `;
    if (owner && owner.owner_user_id === memberUserId) {
      return { ok: false, error: "The org owner's role cannot be changed." };
    }
    const rows = await sql`
      update org_members set role = ${role}
      where org_id = ${admin.orgId} and user_id = ${memberUserId}
      returning user_id
    `;
    if (rows.length === 0) {
      return { ok: false, error: "That user is not a member of this org." };
    }
    revalidatePath("/dashboard/members");
    return { ok: true, message: "Role updated." };
  } catch (err) {
    return { ok: false, error: `Could not update the role: ${errorMessage(err)}` };
  }
}

// Remove a member from the org. Same owner protection as changeMemberRole,
// and an admin cannot remove themselves through this screen (they would lose
// the ability to undo it).
export async function removeMember(memberUserId: number): Promise<ActionResult> {
  const admin = await requireAdmin();
  if (!admin.ok) return { ok: false, error: admin.error };
  if (memberUserId === admin.userId) {
    return { ok: false, error: "You cannot remove yourself." };
  }

  try {
    const sql = await db();
    const [owner] = await sql<{ owner_user_id: number }[]>`
      select owner_user_id from orgs where id = ${admin.orgId}
    `;
    if (owner && owner.owner_user_id === memberUserId) {
      return { ok: false, error: "The org owner cannot be removed." };
    }
    const rows = await sql`
      delete from org_members
      where org_id = ${admin.orgId} and user_id = ${memberUserId}
      returning user_id
    `;
    if (rows.length === 0) {
      return { ok: false, error: "That user is not a member of this org." };
    }
    revalidatePath("/dashboard/members");
    return { ok: true, message: "Member removed." };
  } catch (err) {
    return { ok: false, error: `Could not remove the member: ${errorMessage(err)}` };
  }
}

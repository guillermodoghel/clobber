import "server-only";
import type { Session } from "next-auth";
import { db } from "./db";
import type { Role } from "./members";

// Upserts the user row from the GitHub identity and auto-creates the one
// "personal" org per user on first login. Returns the ids the pages need.
//
// Membership-aware since 2026-08-28 (W5-D1 in docs/BACKLOG.md): the owner of
// that personal org is also given an org_members row with role admin ("owner
// stays a member with admin"), so orgOf's answer is backed by a real
// membership row rather than only orgs.owner_user_id. Any open member_invites
// row for this login (an admin inviting a GitHub login into their org, see
// src/app/dashboard/members) is claimed here too: the same sign-in claim path
// the operator's environment invites table already uses (invites,
// ClaimInviteBanner), extended rather than forked. Unlike an environment
// invite, claiming a member invite mints no key and shows nothing, so it
// claims itself silently on sign-in instead of waiting for a banner click.
export async function ensureUser(
  session: Session,
): Promise<{ userId: number; orgId: number }> {
  if (!session.githubId) {
    throw new Error("Session has no GitHub identity");
  }
  const sql = await db();
  const email = session.user?.email ?? null;
  const login = session.login ?? null;

  const [user] = await sql<{ id: number }[]>`
    insert into users (github_id, email, login, last_seen_at)
    values (${session.githubId}, ${email}, ${login}, now())
    on conflict (github_id) do update
      set email = coalesce(excluded.email, users.email),
          login = coalesce(excluded.login, users.login),
          last_seen_at = now()
    returning id
  `;

  let [org] = await sql<{ id: number }[]>`
    select id from orgs where owner_user_id = ${user.id}
  `;
  if (!org) {
    const inserted = await sql<{ id: number }[]>`
      insert into orgs (name, owner_user_id)
      values ('personal', ${user.id})
      on conflict (owner_user_id) do nothing
      returning id
    `;
    org =
      inserted[0] ??
      (
        await sql<{ id: number }[]>`
          select id from orgs where owner_user_id = ${user.id}
        `
      )[0];
  }

  await sql`
    insert into org_members (org_id, user_id, role)
    values (${org.id}, ${user.id}, 'admin')
    on conflict (org_id, user_id) do nothing
  `;

  if (login) {
    const openInvites = await sql<
      { id: number; org_id: number; role: Role }[]
    >`
      select id, org_id, role from member_invites
      where lower(github_login) = ${login.toLowerCase()} and claimed_at is null
    `;
    for (const invite of openInvites) {
      await sql.begin(async (tx) => {
        await tx`
          insert into org_members (org_id, user_id, role)
          values (${invite.org_id}, ${user.id}, ${invite.role})
          on conflict (org_id, user_id) do nothing
        `;
        await tx`
          update member_invites set claimed_at = now()
          where id = ${invite.id} and claimed_at is null
        `;
      });
    }
  }

  return { userId: user.id, orgId: org.id };
}

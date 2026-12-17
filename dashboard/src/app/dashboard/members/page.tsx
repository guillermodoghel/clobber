import Link from "next/link";
import { redirect } from "next/navigation";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { orgOf } from "@/lib/provision";
import { roleOf, roleSatisfies, type Role } from "@/lib/members";
import { InviteMemberForm } from "./InviteMemberForm";
import { MemberRow } from "./MemberRow";
import { CancelInviteButton } from "./CancelInviteButton";

export const dynamic = "force-dynamic";

interface MemberRowData {
  user_id: number;
  login: string | null;
  role: Role;
}

interface OpenMemberInvite {
  id: number;
  github_login: string;
  role: Role;
  created_at: string;
}

export default async function MembersPage() {
  const session = await auth();
  if (!session?.githubId) {
    redirect("/");
  }

  let orgId: number;
  let userId: number;
  let members: MemberRowData[];
  let ownerUserId: number;
  let openInvites: OpenMemberInvite[] = [];
  let isAdmin: boolean;
  try {
    const who = await orgOf(session);
    if (!who.ok) throw new Error(who.error);
    orgId = who.orgId;
    userId = who.userId;
    const sql = await db();
    const role = await roleOf(sql, userId, orgId);
    isAdmin = roleSatisfies(role, "admin");

    members = await sql<MemberRowData[]>`
      select m.user_id, u.login, m.role
      from org_members m
      join users u on u.id = m.user_id
      where m.org_id = ${orgId}
      order by (m.role = 'admin') desc, u.login asc
    `;
    const [org] = await sql<{ owner_user_id: number }[]>`
      select owner_user_id from orgs where id = ${orgId}
    `;
    ownerUserId = org?.owner_user_id ?? userId;

    if (isAdmin) {
      openInvites = await sql<OpenMemberInvite[]>`
        select id, github_login, role, created_at::text
        from member_invites
        where org_id = ${orgId} and claimed_at is null
        order by created_at desc
      `;
    }
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return (
      <div className="panel p-6">
        <h1 className="text-lg font-semibold text-danger">
          Dashboard database unreachable
        </h1>
        <p className="mt-2 text-sm text-dim">
          Members cannot be listed right now: {detail}
        </p>
      </div>
    );
  }

  return (
    <div>
      <div className="flex items-center justify-between">
        <h1 className="text-xl font-semibold">Members</h1>
        <Link href="/dashboard" className="text-sm text-dim hover:text-fg">
          Back to environments
        </Link>
      </div>
      <p className="mt-2 text-sm text-dim">
        Two roles: admin (billing, members, environments, admin-role
        keys, and everything a developer can do) and developer (trading and
        read_only keys, market management, everything except billing).
        Invitees land as developer.
      </p>

      {isAdmin ? (
        <div className="mt-6">
          <InviteMemberForm />
        </div>
      ) : (
        <p className="mt-4 text-sm text-dim">
          Only an org admin can invite members or change roles.
        </p>
      )}

      {isAdmin && openInvites.length > 0 ? (
        <div className="panel mt-6 p-4">
          <h2 className="text-sm font-semibold">Pending invites</h2>
          <ul className="mt-3 space-y-2">
            {openInvites.map((invite) => (
              <li
                key={invite.id}
                className="flex items-center justify-between text-sm"
              >
                <span>
                  <span className="font-mono">{invite.github_login}</span>{" "}
                  <span className="text-dim">as {invite.role}</span>
                </span>
                <CancelInviteButton inviteId={invite.id} />
              </li>
            ))}
          </ul>
        </div>
      ) : null}

      <div className="panel mt-6 overflow-x-auto">
        <table className="w-full text-left text-sm">
          <thead>
            <tr className="border-b border-edge text-xs text-dim">
              <th className="px-5 py-3 font-medium">GitHub login</th>
              <th className="px-5 py-3 font-medium">Role</th>
              <th className="px-5 py-3" />
            </tr>
          </thead>
          <tbody>
            {members.map((member) => (
              <MemberRow
                key={member.user_id}
                userId={member.user_id}
                login={member.login}
                role={member.role}
                isOwner={member.user_id === ownerUserId}
                isSelf={member.user_id === userId}
                canManage={isAdmin}
              />
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

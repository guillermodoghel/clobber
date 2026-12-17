import { db } from "@/lib/db";
import { ProvisionAccessForm } from "@/components/ProvisionAccessForm";
import { InviteCancelButton } from "@/components/InviteCancelButton";

export const dynamic = "force-dynamic";

interface InviteRow {
  id: number;
  github_login: string;
  env_name: string;
  note: string | null;
  created_at: string;
  claimed_at: string | null;
  invited_by_login: string | null;
}

function when(ts: string | null): string {
  if (!ts) return "-";
  return new Date(ts).toLocaleString("en-US", {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

// The alta screen: grant a GitHub login access to the sandbox, and watch the
// invites that are still waiting. Everything the grant creates goes through
// the ordinary provisioning path; there is no operator-only shape on the cell.
export default async function AdminAccessPage() {
  let invites: InviteRow[] = [];
  let dbError: string | null = null;
  try {
    const sql = await db();
    invites = await sql<InviteRow[]>`
      select i.id, i.github_login, i.env_name, i.note,
             i.created_at::text, i.claimed_at::text,
             u.login as invited_by_login
      from invites i
      left join users u on u.id = i.invited_by
      order by i.created_at desc
      limit 50
    `;
  } catch (err) {
    dbError = err instanceof Error ? err.message : String(err);
  }

  const open = invites.filter((i) => !i.claimed_at);
  const claimed = invites.filter((i) => i.claimed_at);

  return (
    <section>
      <h2 className="text-base font-semibold">Grant sandbox access</h2>
      <p className="mt-1 text-sm text-dim">
        If the login has signed in before, the environment is created in their
        org right now and you get the admin key once, to hand over. If not, an
        invite waits: they see it on their first sign-in and the key is shown
        to them instead.
      </p>

      <div className="panel mt-4 p-5">
        <ProvisionAccessForm />
      </div>

      {dbError ? (
        <div className="mt-4 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          The dashboard database is unreachable: {dbError}
        </div>
      ) : null}

      <h3 className="mt-8 text-sm font-semibold">Waiting to be claimed</h3>
      {open.length === 0 ? (
        <div className="panel mt-2 p-5 text-sm text-dim">No open invites.</div>
      ) : (
        <div className="panel mt-2 overflow-x-auto">
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-4 py-2 font-medium">Login</th>
                <th className="px-4 py-2 font-medium">Environment</th>
                <th className="px-4 py-2 font-medium">Note</th>
                <th className="px-4 py-2 font-medium">Invited</th>
                <th className="px-4 py-2 font-medium">By</th>
                <th className="px-4 py-2 font-medium"></th>
              </tr>
            </thead>
            <tbody className="font-mono text-xs">
              {open.map((i) => (
                <tr key={i.id} className="border-b border-edge/50">
                  <td className="px-4 py-2">{i.github_login}</td>
                  <td className="px-4 py-2">{i.env_name}</td>
                  <td className="px-4 py-2 text-dim">{i.note ?? ""}</td>
                  <td className="px-4 py-2 text-dim">{when(i.created_at)}</td>
                  <td className="px-4 py-2 text-dim">{i.invited_by_login ?? "-"}</td>
                  <td className="px-4 py-2">
                    <InviteCancelButton inviteId={i.id} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {claimed.length > 0 ? (
        <>
          <h3 className="mt-8 text-sm font-semibold">Claimed</h3>
          <div className="panel mt-2 overflow-x-auto">
            <table className="w-full text-left text-sm">
              <thead>
                <tr className="border-b border-edge text-xs text-dim">
                  <th className="px-4 py-2 font-medium">Login</th>
                  <th className="px-4 py-2 font-medium">Environment</th>
                  <th className="px-4 py-2 font-medium">Invited</th>
                  <th className="px-4 py-2 font-medium">Claimed</th>
                </tr>
              </thead>
              <tbody className="font-mono text-xs">
                {claimed.map((i) => (
                  <tr key={i.id} className="border-b border-edge/50">
                    <td className="px-4 py-2">{i.github_login}</td>
                    <td className="px-4 py-2">{i.env_name}</td>
                    <td className="px-4 py-2 text-dim">{when(i.created_at)}</td>
                    <td className="px-4 py-2 text-dim">{when(i.claimed_at)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      ) : null}
    </section>
  );
}

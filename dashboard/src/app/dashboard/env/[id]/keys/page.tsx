import { notFound } from "next/navigation";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { loadEnvironment } from "@/lib/environments";
import { roleOf, roleSatisfies } from "@/lib/members";
import { ensureUser } from "@/lib/users";
import { MintKeyForm } from "@/components/MintKeyForm";
import { RevokeButton } from "@/components/RevokeButton";
import { CopyButton } from "@/components/CopyButton";

export const dynamic = "force-dynamic";

interface KeyRow {
  id: string;
  role: string;
  kind: string;
  created_at: string;
  revoked_at: string | null;
}

export default async function EnvironmentKeysPage({
  params,
}: {
  params: { id: string };
}) {
  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) notFound();
    return (
      <div className="panel p-6 text-sm text-dim">{found.error}</div>
    );
  }
  const env = found.env;

  // CLAUDE.md: minting an admin-role key is admin-only. The mintKey server
  // action is the real gate; this only decides whether MintKeyForm offers
  // the option.
  let canMintAdmin = false;
  try {
    const session = await auth();
    if (session?.githubId) {
      const { userId } = await ensureUser(session);
      const sql = await db();
      canMintAdmin = roleSatisfies(await roleOf(sql, userId, found.orgId), "admin");
    }
  } catch {
    canMintAdmin = false;
  }

  let keys: KeyRow[];
  try {
    const sql = await db();
    keys = await sql<KeyRow[]>`
      select id, role, kind, created_at::text, revoked_at::text
      from api_keys
      where environment_id = ${env.id}
      order by created_at desc
    `;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return (
      <div className="panel p-6">
        <h1 className="text-lg font-semibold text-danger">
          Dashboard database unreachable
        </h1>
        <p className="mt-2 text-sm text-dim">
          The keys of this environment cannot be listed right now: {detail}
        </p>
      </div>
    );
  }

  return (
    <section>
      <h2 className="text-base font-semibold">API keys</h2>
      <p className="mt-1 text-sm text-dim">
        Secrets are shown once at mint time and stored nowhere in this
        dashboard. Only key ids and metadata live here.
      </p>
      <p className="mt-1 text-sm text-dim">
        {env.mgmt_key_id
          ? "This environment also holds one admin key that the dashboard itself uses for the Currencies, Markets and Accounts tabs. It is not listed here, its secret is stored encrypted and it is never shown."
          : "This environment has no dashboard management key, so the Currencies, Markets and Accounts tabs cannot serve it. Recreate the environment to get one."}
      </p>

      <div className="mt-4">
        <MintKeyForm envId={env.id} canMintAdmin={canMintAdmin} />
      </div>

      <div className="panel mt-6 overflow-x-auto">
        {keys.length === 0 ? (
          <div className="p-5 text-sm text-dim">
            No keys yet. Mint one above.
          </div>
        ) : (
          <table className="w-full text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-xs text-dim">
                <th className="px-5 py-3 font-medium">Key id</th>
                <th className="px-5 py-3 font-medium">Role</th>
                <th className="px-5 py-3 font-medium">Kind</th>
                <th className="px-5 py-3 font-medium">Created</th>
                <th className="px-5 py-3 font-medium">Status</th>
                <th className="px-5 py-3" />
              </tr>
            </thead>
            <tbody>
              {keys.map((key) => (
                <tr key={key.id} className="border-b border-edge/50">
                  <td className="px-5 py-3 font-mono text-xs">{key.id}</td>
                  <td className="px-5 py-3 font-mono text-xs">{key.role}</td>
                  <td className="px-5 py-3 font-mono text-xs">{key.kind}</td>
                  <td className="px-5 py-3 text-xs text-dim">
                    {new Date(key.created_at).toLocaleString("en-US")}
                  </td>
                  <td className="px-5 py-3 text-xs">
                    {key.revoked_at ? (
                      <span className="text-danger">
                        revoked{" "}
                        {new Date(key.revoked_at).toLocaleDateString("en-US")}
                      </span>
                    ) : (
                      <span className="text-accent">active</span>
                    )}
                  </td>
                  <td className="px-5 py-3 text-right">
                    {key.revoked_at ? null : (
                      <RevokeButton envId={env.id} keyId={key.id} />
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>

      {env.publishable_key ? (
        <div className="panel mt-6 flex items-center justify-between p-4">
          <div>
            <h3 className="text-sm font-semibold">Publishable key</h3>
            <p className="mt-1 text-sm text-dim">
              Safe to ship in a browser bundle: it reads the public feed
              channels (book, trades, ticker, candles) and can do nothing else.
            </p>
            <code className="mt-2 block font-mono text-xs">
              {env.publishable_key}
            </code>
          </div>
          <CopyButton text={env.publishable_key} />
        </div>
      ) : null}

    </section>
  );
}

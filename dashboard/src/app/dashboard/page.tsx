import Link from "next/link";
import { redirect } from "next/navigation";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { hasOnboarded } from "@/lib/onboarding";
import { hasAccepted } from "@/lib/terms";
import { orgOf } from "@/lib/provision";
import { CreateEnvForm } from "@/components/CreateEnvForm";
import {
  ClaimInviteBanner,
  type OpenInvite,
} from "@/components/ClaimInviteBanner";

export const dynamic = "force-dynamic";

interface EnvRow {
  id: string;
  name: string;
  kind: string;
  created_at: string;
  simulate_activity: boolean;
}

export default async function DashboardPage() {
  const session = await auth();
  if (!session?.githubId) {
    redirect("/");
  }

  let envs: EnvRow[];
  let invites: OpenInvite[] = [];
  // An account that has never been through the welcome (CLO-256) is sent
  // there instead: three questions and its first sandbox. Read before
  // deciding, never redirect() inside the try, which works by throwing and
  // would be swallowed by the catch below. A database we cannot reach leaves
  // this true, so the failure is reported by the console's own error panel
  // rather than by a redirect loop.
  let onboarded = true;
  // Same rule for the terms: no row, no console, and the welcome screen is
  // where both are collected (CLO-260).
  let accepted = true;
  try {
    const who = await orgOf(session);
    if (!who.ok) throw new Error(who.error);
    const orgId = who.orgId;
    const sql = await db();
    onboarded = await hasOnboarded(sql, who.userId);
    accepted = await hasAccepted(sql, who.userId);
    envs = await sql<EnvRow[]>`
      select id, name, kind, created_at::text, simulate_activity
      from environments
      where org_id = ${orgId}
      order by created_at desc
    `;
    if (session.login) {
      // An operator invite waiting on this login: claiming it provisions the
      // environment into this org and shows the admin key, once, here.
      invites = await sql<OpenInvite[]>`
        select id, env_name, note from invites
        where lower(github_login) = ${session.login.toLowerCase()}
          and claimed_at is null
        order by created_at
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
          Environments cannot be listed right now: {detail}
        </p>
      </div>
    );
  }

  if (!onboarded || !accepted) redirect("/welcome");

  return (
    <div>
      <div className="flex items-center justify-between">
        <h1 className="text-xl font-semibold">Environments</h1>
        {/* Members lives in the header, one click from any screen, and on a
            phone, where the header hides it, here. */}
        <div className="flex items-center gap-4 md:hidden">
          <Link href="/dashboard/members" className="text-sm text-dim hover:text-fg">
            Members
          </Link>
        </div>
      </div>

      <ClaimInviteBanner invites={invites} />

      <div className="mt-6">
        <CreateEnvForm />
      </div>

      <div className="mt-6">
        {envs.length === 0 ? (
          <div className="panel p-6 text-sm text-dim">
            No environments yet. Create a sandbox environment above: it
            provisions the environment on the sandbox cell and hands you an
            admin key.
          </div>
        ) : (
          <ul className="panel divide-y divide-edge/70">
            {envs.map((env) => (
              <li key={env.id}>
                <Link
                  href={`/dashboard/env/${env.id}`}
                  className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-6 px-4 py-3 hover:bg-ink/50 sm:grid-cols-[minmax(0,1fr)_9rem_6rem]"
                >
                  <div className="flex min-w-0 items-center gap-2">
                    <span className="truncate font-medium">{env.name}</span>
                    <span className="shrink-0 rounded border border-edge px-1.5 py-px font-mono text-[11px] text-dim">
                      {env.kind}
                    </span>
                    {env.kind === "sandbox" && env.simulate_activity ? (
                      <span className="inline-flex shrink-0 items-center gap-1 text-[11px] text-accent">
                        <span className="h-1.5 w-1.5 rounded-full bg-accent" />
                        bots on
                      </span>
                    ) : null}
                  </div>
                  <span className="hidden font-mono text-[11px] text-dim sm:block">
                    {env.id}
                  </span>
                  <span className="text-right text-xs text-dim">
                    {new Date(env.created_at).toLocaleDateString("en-US", {
                      month: "short",
                      day: "numeric",
                      year: "numeric",
                    })}
                  </span>
                </Link>
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

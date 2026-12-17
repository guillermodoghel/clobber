import type { Metadata } from "next";
import { Suspense } from "react";
import { Archivo, IBM_Plex_Mono } from "next/font/google";
import Link from "next/link";
import { headers } from "next/headers";
import type { Session } from "next-auth";
import { auth, signOut } from "@/auth";
import { isStaff } from "@/lib/staff";
import { db } from "@/lib/db";
import { READ_DEADLINE_MS, withDeadline } from "@/lib/deadline";
import { timed } from "@/lib/timed";
import { orgOf } from "@/lib/provision";
import { ENTRADAS_SURFACE, RESERVAS_SURFACE, SOLADA_SURFACE, STATUS_SURFACE, SURFACE_HEADER } from "@/lib/solada";
import { OrgSwitcher, type OrgOption } from "@/components/OrgSwitcher";
import { AppNav } from "@/components/AppNav";
import "./globals.css";

// The public site's two families, so a customer who arrives from clobberhq.com
// is looking at the same instrument. Archivo speaks, Plex Mono counts.
const archivo = Archivo({
  subsets: ["latin"],
  weight: ["400", "500", "600", "700"],
  variable: "--font-archivo",
  display: "swap",
});
const plexMono = IBM_Plex_Mono({
  subsets: ["latin"],
  weight: ["400", "500"],
  variable: "--font-plex-mono",
  display: "swap",
});
const fontVars = `${archivo.variable} ${plexMono.variable}`;

export const metadata: Metadata = {
  title: "Clobber sandbox",
  description:
    "Create a sandbox environment, get API keys, run the quickstart.",
};

// The org switcher, read on its own time. Only worth rendering when a signed-in
// user is actually a member of more than one org (org_members joined to orgs),
// and best-effort throughout: this is a convenience in the header, so every
// failure here renders as no switcher, never as a broken page.
async function OrgNav({ session }: { session: Session | null }) {
  if (!session?.githubId) return null;

  let orgOptions: OrgOption[] = [];
  let currentOrgId: number | null = null;
  try {
    const read = async () => {
      const who = await orgOf(session);
      if (!who.ok) return null;
      const sql = await db();
      const rows = await sql<{ id: number; name: string }[]>`
        select o.id, o.name
        from org_members m
        join orgs o on o.id = m.org_id
        where m.user_id = ${who.userId}
        order by o.name asc
      `;
      return { orgId: who.orgId, rows };
    };
    const answer = await timed("layout.orgNav", () =>
      withDeadline(read(), READ_DEADLINE_MS, "the dashboard database"),
    );
    if (answer && answer.rows.length > 1) {
      currentOrgId = answer.orgId;
      orgOptions = answer.rows;
    }
  } catch {
    return null;
  }

  if (orgOptions.length <= 1 || currentOrgId === null) return null;
  return <OrgSwitcher orgs={orgOptions} currentOrgId={currentOrgId} />;
}

export default async function RootLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  // The corridor's own surface (solada.clobberhq.com, and the /solada route on
  // any host) and the public status page (status.clobberhq.com) are product
  // pages, not screens of this dashboard: no chrome, no sign in, no sandbox
  // wordmark. The middleware is what says so; it strips the header off
  // anything a client sends before setting its own.
  const surface = headers().get(SURFACE_HEADER);
  if (surface === SOLADA_SURFACE || surface === STATUS_SURFACE || surface === RESERVAS_SURFACE || surface === ENTRADAS_SURFACE) {
    return (
      <html lang="en" className={fontVars}>
        <body className="min-h-screen">{children}</body>
      </html>
    );
  }

  const session = await auth();

  return (
    <html lang="en" className={fontVars}>
      <body className="min-h-screen">
        <header className="border-b border-edge">
          <div className="mx-auto flex max-w-6xl items-center justify-between px-6 py-3">
            <div className="flex items-center gap-6">
              <Link href="/" className="text-lg font-bold tracking-[-0.03em]">
                clobber<span className="text-signal">.</span>
                <span className="ml-2 font-mono text-[11px] font-medium uppercase tracking-[0.08em] text-dim">
                  sandbox
                </span>
              </Link>
              {session?.githubId ? <AppNav /> : null}
            </div>
            <nav className="flex items-center gap-5 text-sm">
              {/* Behind its own boundary, with no fallback at all: the switcher
                  is a nav control, and a nav control does not get to hold the
                  first byte of every page in this dashboard. It appears when
                  its two queries answer and the header is already on screen.
                  It used to be awaited here, in the root layout, with no
                  ceiling and no boundary: ensureUser (which WRITES), then the
                  org resolution, then the membership read, all before React
                  could emit anything. That is the same shape CLO-271 took off
                  /dashboard/admin, left standing one level up. */}
              <Suspense fallback={null}>
                <OrgNav session={session} />
              </Suspense>
              {session?.githubId ? (
                // Production is opened with a person (CLO-262), so the door to
                // that conversation lives where somebody is already working,
                // on every page, rather than back on the landing page behind a
                // form that asks who they are.
                <Link
                  href="/dashboard/go-live"
                  className="text-dim hover:text-fg"
                >
                  Go live
                </Link>
              ) : null}
              <a
                href="https://docs.clobberhq.com"
                className="text-dim hover:text-fg"
              >
                Docs
              </a>
              {isStaff(session) ? (
                <Link href="/dashboard/admin" className="text-dim hover:text-fg">
                  Admin
                </Link>
              ) : null}
              {session?.githubId ? (
                <form
                  action={async () => {
                    "use server";
                    await signOut({ redirectTo: "/" });
                  }}
                >
                  <button
                    className="flex items-center gap-2 text-dim hover:text-fg"
                    type="submit"
                    title="Sign out"
                  >
                    {session.login ? (
                      <span className="hidden font-mono text-xs sm:inline">{session.login}</span>
                    ) : null}
                    <span className="rounded-md border border-edge px-2 py-0.5 text-xs">
                      Sign out
                    </span>
                  </button>
                </form>
              ) : null}
            </nav>
          </div>
        </header>
        <main className="mx-auto max-w-6xl px-6 py-8">{children}</main>
      </body>
    </html>
  );
}

import Link from "next/link";
import { notFound, redirect } from "next/navigation";
import { auth } from "@/auth";
import { loadEnvironment } from "@/lib/environments";
import { EnvTabs } from "@/components/EnvTabs";

export const dynamic = "force-dynamic";

// The shell every environment screen shares: name, kind, id, and the tabs. The
// environment is loaded once per request (React cache) and shared with the page
// underneath.
export default async function EnvironmentLayout({
  children,
  params,
}: {
  children: React.ReactNode;
  params: { id: string };
}) {
  const session = await auth();
  if (!session?.githubId) {
    redirect("/");
  }

  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) {
      notFound();
    }
    return (
      <div className="panel p-6">
        <h1 className="text-lg font-semibold text-danger">
          Environment unavailable
        </h1>
        <p className="mt-2 text-sm text-dim">{found.error}</p>
      </div>
    );
  }

  const env = found.env;
  const where = [env.region, env.cell_id].filter(Boolean).join(" / ");

  // A column on the left from lg up: which environment this is, and its
  // sections, sticky while the page scrolls. The content gets the rest of the
  // width, which is what the markets table and the charts were missing when
  // the tabs and the title sat above them in one 850px reading column.
  return (
    <div className="lg:grid lg:grid-cols-[12rem_minmax(0,1fr)] lg:gap-10">
      <aside className="lg:sticky lg:top-6 lg:self-start">
        <Link href="/dashboard" className="text-xs text-dim hover:text-fg">
          &larr; Environments
        </Link>
        <div className="mt-3 flex items-center gap-2">
          <h1 className="truncate text-lg font-semibold" title={env.name}>
            {env.name}
          </h1>
          <span className="shrink-0 rounded border border-edge px-1.5 py-px font-mono text-[11px] text-dim">
            {env.kind}
          </span>
        </div>
        <div className="mt-1 font-mono text-[11px] leading-5 text-dim">
          <div title="Environment id">{env.id}</div>
          {where ? <div title="Region / cell">{where}</div> : null}
        </div>

        <div className="mt-5 lg:mt-6">
          <EnvTabs envId={env.id} kind={env.kind} />
        </div>
      </aside>

      <div className="mt-6 min-w-0 lg:mt-0">{children}</div>
    </div>
  );
}

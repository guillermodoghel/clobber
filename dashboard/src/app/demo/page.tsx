import { listMarkets, type Market } from "@/lib/api";
import { corridorConfig } from "@/lib/corridor";
import { demoConfig } from "@/lib/demo";
import { EXAMPLE_PARAM } from "@/lib/demoExample";
import { DemoApp } from "./DemoApp";

export const dynamic = "force-dynamic";

// The public demo: no signup, no Auth.js, no Clobber credential in the
// browser beyond the publishable key. A stranger lands here, creates a passkey
// identity, claims the faucet, and trades against the bots and against other
// visitors, watching everything move over the same feed a customer would use.
//
// `?example=` names the tab (src/lib/demoExample.ts) and is read here rather
// than in the browser, so a permalink paints the right tab on the first frame
// instead of flipping to it after hydration.
export default async function DemoPage({
  searchParams,
}: {
  searchParams: { [key: string]: string | string[] | undefined };
}) {
  const example =
    typeof searchParams[EXAMPLE_PARAM] === "string"
      ? (searchParams[EXAMPLE_PARAM] as string)
      : null;
  const cfg = demoConfig();
  if (!cfg) {
    return (
      <main className="mx-auto max-w-3xl px-6 py-16">
        <h1 className="text-xl font-semibold">Demo</h1>
        <p className="mt-2 text-sm text-dim">
          This deployment has no demo environment configured.
        </p>
      </main>
    );
  }

  let markets: Market[] = [];
  let loadError: string | null = null;
  try {
    // Open ones from the server: a page of everything is an alphabetical
    // slice, and the day's scalar sorts last (CLO-254).
    const page = await listMarkets(cfg.adminKey, { status: "open", limit: 50 });
    markets = page.data.filter((m) => m.status === "open");
  } catch (err) {
    loadError = err instanceof Error ? err.message : String(err);
  }

  // The Solada corridor lives in its own permanent environment now, so it is
  // configured separately and survives a morning where the demo has nothing
  // open: it never resets.
  const solada = await corridorConfig();

  return (
    <main className="mx-auto max-w-5xl px-6 py-10">
      <header className="flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-xl font-semibold">Clobber, live</h1>
          <p className="mt-1 max-w-xl text-sm text-dim">
            A real matching engine, a real double-entry ledger, real markets of
            all three kinds. No account needed: create a passkey, claim play
            money, trade. Yesterday&apos;s markets settled this morning; you can
            watch today&apos;s do the same.
          </p>
        </div>
        <a
          href="https://clobber-docs.pages.dev/"
          className="btn px-3 py-1 text-xs"
        >
          API docs
        </a>
      </header>

      {loadError ? (
        <div className="panel mt-6 p-6 text-sm text-danger">
          The demo cell is unreachable right now: {loadError}
        </div>
      ) : markets.length === 0 && !solada ? (
        <div className="panel mt-6 p-6 text-sm text-dim">
          Today&apos;s markets have not opened yet. Check back in a minute.
        </div>
      ) : (
        <DemoApp
          markets={markets}
          feedUrl={cfg.feedUrl}
          feedKey={cfg.publishableKey}
          solada={solada}
          example={example}
        />
      )}
    </main>
  );
}

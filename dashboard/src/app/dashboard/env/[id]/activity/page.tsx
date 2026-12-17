import { notFound } from "next/navigation";
import { describeApiError, listMarkets } from "@/lib/api";
import { loadEnvironment, managementKey } from "@/lib/environments";
import { simActivitySnapshot } from "@/lib/simActivityRead";
import { SimulateActivityToggle } from "@/components/SimulateActivityToggle";

export const dynamic = "force-dynamic";

// The sandbox bots, on a tab of their own: they used to sit under the API keys,
// where nobody looking for "make my book move" would open, and the modes were a
// select with two labels nobody could tell apart without reading clobbersim.
export default async function SimulatedActivityPage({
  params,
}: {
  params: { id: string };
}) {
  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) notFound();
    return <div className="panel p-6 text-sm text-dim">{found.error}</div>;
  }
  const env = found.env;

  if (env.kind !== "sandbox") {
    return (
      <section>
        <h2 className="text-base font-semibold">Simulated activity</h2>
        <p className="mt-1 text-sm text-dim">
          Simulated traders only run in sandbox environments. A {env.kind}{" "}
          environment trades what its own clients send.
        </p>
      </section>
    );
  }

  // The pace estimate needs how many markets a maker and taker pair would
  // cover. Null when the dashboard cannot ask, and the panel then says the
  // per market figure only.
  let openMarkets: number | null = null;
  let marketsError: string | null = null;
  const key = managementKey(env);
  if (key.ok) {
    try {
      const res = await listMarkets(key.secret, { limit: 200 });
      openMarkets = res.data.filter((m) => m.status === "open").length;
    } catch (err) {
      marketsError = describeApiError(err);
    }
  }

  // The panel reports the request AND the traffic, so it needs the control
  // plane's last hour before it renders (CLO-109).
  const sim = await simActivitySnapshot(env);

  return (
    <section>
      <h2 className="text-base font-semibold">Simulated activity</h2>
      <p className="mt-1 max-w-2xl text-sm text-dim">
        Bots from the sandbox fleet trade in this environment through the
        public API, so a book has something moving in it while you build
        against it. Every order they place is a real command on the engine and
        shows up in the feed, the fills and the overview&apos;s Commands/s.
      </p>
      {marketsError ? (
        <p className="mt-1 text-xs text-dim">
          Could not count the open markets ({marketsError}), so the pace
          estimate is per market only.
        </p>
      ) : null}
      <SimulateActivityToggle
        envId={env.id}
        initial={sim}
        openMarkets={openMarkets}
      />
    </section>
  );
}

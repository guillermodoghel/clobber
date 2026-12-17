import { redirect } from "next/navigation";
import { auth, signIn } from "@/auth";

export const dynamic = "force-dynamic";

// The door. It is the first Clobber surface a stranger touches, and until now it
// was a centred column of three paragraphs under a wordmark the header was
// already showing. This is the same words, arranged as the instrument: the
// proposition and the one action on the left, and on the right the thing being
// sold, drawn the way the product draws it.
//
// The book below is the design system's signature (docs/design-system.md, "two
// sides meet around a central space"), and it is an ILLUSTRATION, labelled as
// one: it is the quickstart's own example, the market and the fill that the API
// contract walks through, not a live read of anything. Static on purpose, the
// system has no entrance animations.

// Asks above, bids below, meeting at the spread. The price and quantity that
// cross (0.61 x 250 on WILL-IT-RAIN-BA) are the contract's quickstart, steps 4
// and 5, so the picture and the documentation say the same thing.
const ASKS: [string, string][] = [
  ["0.64", "1,400"],
  ["0.63", "820"],
  ["0.62", "310"],
];
const BIDS: [string, string][] = [
  ["0.61", "250"],
  ["0.60", "940"],
  ["0.59", "1,180"],
];
const DEPTH_MAX = 1400;

function Level({
  price,
  qty,
  side,
}: {
  price: string;
  qty: string;
  side: "bid" | "ask";
}) {
  const width = (Number(qty.replace(/,/g, "")) / DEPTH_MAX) * 100;
  const tone = side === "bid" ? "text-accent" : "text-danger";
  const wash = side === "bid" ? "bg-accent/10" : "bg-danger/10";
  return (
    <div className="relative flex items-baseline justify-between px-3 py-1">
      {/* The depth, ranged from the side the quantity belongs to, so the two
          sides read as facing each other across the spread rather than as one
          list painted two colours. */}
      <div
        aria-hidden
        className={`absolute inset-y-0 right-0 ${wash}`}
        style={{ width: `${width}%` }}
      />
      <span className={`relative font-mono text-[13px] font-medium tabular-nums ${tone}`}>
        {price}
      </span>
      <span className="relative font-mono text-[13px] tabular-nums text-dim">
        {qty}
      </span>
    </div>
  );
}

export default async function LandingPage() {
  const session = await auth();
  if (session?.githubId) {
    redirect("/dashboard");
  }

  return (
    <div className="mt-6 md:mt-12">
      <div className="grid items-start gap-10 md:grid-cols-[1fr,19rem] md:gap-12">
        <div>
          {/* The kicker's signal dash: on a light surface signal is a two pixel
              mark and never carries text (docs/design-system.md). */}
          <p className="flex items-center gap-2 font-mono text-xs font-medium uppercase tracking-[0.08em] text-dim">
            <span aria-hidden className="inline-block h-0.5 w-5 bg-signal" />
            Sandbox
          </p>

          <h1 className="mt-4 text-balance text-3xl font-bold leading-[1.08] tracking-[-0.03em] sm:text-4xl">
            A hosted central limit order book for your markets.
          </h1>

          <p className="mt-5 max-w-[46ch] text-dim">
            Create an environment, get API keys, run the quickstart. Sandbox
            first: the identical matching engine, free, isolated from
            production.
          </p>

          <form
            className="mt-8"
            action={async () => {
              "use server";
              await signIn("github", { redirectTo: "/dashboard" });
            }}
          >
            <button type="submit" className="btn btn-primary px-6 py-3">
              <svg
                aria-hidden
                viewBox="0 0 16 16"
                className="h-4 w-4 fill-current"
              >
                <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8Z" />
              </svg>
              Sign in with GitHub
            </button>
          </form>

          <p className="mt-5 max-w-[62ch] text-pretty text-xs leading-relaxed text-dim">
            {/* A stranger signing in is agreeing to something, and a door that
                does not say what is a door we would not want to defend. The two
                documents named are the ones that bind a sandbox user: the rest of
                the set is linked from them. */}
            By signing in you accept the{" "}
            <a
              href="https://clobberhq.com/legal/terms/"
              className="text-accent hover:underline"
            >
              Terms of Service
            </a>{" "}
            and the{" "}
            <a
              href="https://clobberhq.com/legal/acceptable-use/"
              className="text-accent hover:underline"
            >
              Acceptable Use Policy
            </a>
            .
          </p>
        </div>

        <div className="panel overflow-hidden">
          <div className="flex items-baseline justify-between border-b border-edge px-3 py-2">
            <span className="font-mono text-[11px] font-medium uppercase tracking-[0.08em] text-dim">
              WILL-IT-RAIN-BA
            </span>
            <span className="font-mono text-[11px] uppercase tracking-[0.08em] text-dim">
              binary
            </span>
          </div>

          <div className="flex items-baseline justify-between px-3 pt-2 font-mono text-[10px] uppercase tracking-[0.08em] text-dim">
            <span>Price</span>
            <span>Qty</span>
          </div>

          <div className="pb-1 pt-1">
            {ASKS.map(([price, qty]) => (
              <Level key={price} price={price} qty={qty} side="ask" />
            ))}
          </div>

          {/* The central space the two sides meet around. */}
          <div className="flex items-center gap-3 border-y border-edge bg-ink px-3 py-1.5">
            <span className="font-mono text-[11px] uppercase tracking-[0.08em] text-dim">
              Spread
            </span>
            <span className="h-px flex-1 bg-edge" />
            <span className="font-mono text-[11px] tabular-nums text-fg">0.01</span>
          </div>

          <div className="pb-1 pt-1">
            {BIDS.map(([price, qty]) => (
              <Level key={price} price={price} qty={qty} side="bid" />
            ))}
          </div>

          <p className="border-t border-edge px-3 py-2 text-[11px] leading-snug text-dim">
            The quickstart&apos;s own example: a resting bid at{" "}
            <span className="font-mono tabular-nums text-fg">0.61</span> crossed
            for <span className="font-mono tabular-nums text-fg">250</span>.
          </p>
        </div>
      </div>

      <div className="mt-12 border-t border-edge pt-6">
        <dl className="grid gap-6 sm:grid-cols-3">
          {[
            [
              "Environment",
              "One tenant, pinned to a region and a cell. Sandbox is free and never touches production.",
            ],
            [
              "API keys",
              "Admin, trading and read only, issued per environment, revocable from this dashboard.",
            ],
            [
              "Quickstart",
              "From zero to a matched trade in six calls, against the same engine production runs.",
            ],
          ].map(([term, line]) => (
            <div key={term}>
              <dt className="flex items-center gap-2 font-mono text-[11px] font-medium uppercase tracking-[0.08em] text-fg">
                <span aria-hidden className="inline-block h-0.5 w-3 bg-signal" />
                {term}
              </dt>
              <dd className="mt-2 text-sm leading-relaxed text-dim">{line}</dd>
            </div>
          ))}
        </dl>
      </div>

      <p className="mt-10 text-sm text-dim">
        New to Clobber? Start with the{" "}
        <a
          href="https://docs.clobberhq.com"
          className="text-accent hover:underline"
        >
          API documentation
        </a>
        .
      </p>
    </div>
  );
}

import { NextResponse } from "next/server";
import {
  createCurrency,
  createMarket,
  listAllMarkets,
  resolveMarket,
  type Market,
} from "@/lib/api";
import { DEMO_CURRENCIES, demoConfig } from "@/lib/demo";

// POST /demo/api/reset: the daily turn of the demo, guarded by a bearer token
// so only the scheduler can turn it. It resolves the day's binary and scalar
// markets (the visitor-visible half of a prediction market is the settlement,
// and this is the one demo where a stranger gets to see one), then opens the
// next day's markets under date-suffixed symbols (symbols are unique per
// environment forever, so reuse is not an option). The pair market persists:
// pair markets never resolve, by the domain model.
//
// It is also the setup path: on a fresh environment it configures the two
// currencies and creates everything, so "reset" and "bootstrap" are one
// idempotent routine. The demo tenant itself is never deleted (no such admin
// operation exists, deliberately: a tenant is history), so old settled markets
// accumulate as a browsable record, which suits a product whose whole pitch is
// the audit trail.

interface DayMarket {
  prefix: string;
  kind: string;
  make: (symbol: string) => Parameters<typeof createMarket>[1];
}

const DAY_MARKETS: DayMarket[] = [
  {
    prefix: "RAIN-BA",
    kind: "binary",
    make: (symbol) => ({
      symbol,
      kind: "binary",
      tick_size: "0.01",
      settlement_currency: "PLAY",
    }),
  },
  {
    prefix: "TEMP-BA",
    kind: "scalar",
    make: (symbol) => ({
      symbol,
      kind: "scalar",
      tick_size: "0.50",
      min_price: "0.00",
      max_price: "45.00",
      settlement_currency: "PLAY",
    }),
  },
];

const PAIR_SYMBOL = "GEMS-PLAY";

function daySuffix(d: Date): string {
  const mm = String(d.getUTCMonth() + 1).padStart(2, "0");
  const dd = String(d.getUTCDate()).padStart(2, "0");
  return `${mm}${dd}`;
}

// The scheduler asks with GET, by hand it is POST, and both turn the same day.
//
// A GET that changes the world is not a shape to be proud of, and it is what
// Vercel's cron sends: a cron job names a path and nothing else, no method and
// no header of our choosing. The first scheduled turn answered 405 for exactly
// this reason. GET is therefore accepted, and narrowed to the one caller it
// exists for: only CRON_SECRET opens it, never the hand token.
export async function GET(req: Request): Promise<NextResponse> {
  return turn(req, "cron");
}

export async function POST(req: Request): Promise<NextResponse> {
  return turn(req, "any");
}

async function turn(
  req: Request,
  who: "cron" | "any",
): Promise<NextResponse> {
  const cfg = demoConfig();
  if (!cfg || !cfg.resetToken) {
    return NextResponse.json(
      { error: "The demo reset is not configured on this deployment." },
      { status: 503 },
    );
  }
  // Two credentials open this door, and the second one is the scheduler's.
  // Vercel's cron sends `Authorization: Bearer $CRON_SECRET` and nothing else,
  // so accepting only DEMO_RESET_TOKEN would mean the turn could never be
  // automated. CRON_SECRET is checked only when it is set, so an unset one is
  // not an open door.
  const auth = req.headers.get("authorization") ?? "";
  const cronSecret = process.env.CRON_SECRET;
  const byToken = who === "any" && auth === `Bearer ${cfg.resetToken}`;
  const byCron = Boolean(cronSecret) && auth === `Bearer ${cronSecret}`;
  if (!byToken && !byCron) {
    return NextResponse.json({ error: "Unauthorized." }, { status: 401 });
  }

  const log: string[] = [];
  try {
    // Currencies are idempotent to configure: already_exists is success.
    for (const cur of DEMO_CURRENCIES) {
      try {
        await createCurrency(cfg.adminKey, { code: cur.code, scale: cur.scale });
        log.push(`currency ${cur.code} configured`);
      } catch {
        // exists; exactly what a reset wants
      }
    }

    // Every market, settled included: bySymbol below is what stops the turn
    // from opening a symbol that already exists, and a symbol it cannot see is
    // a symbol it will collide with. A page of 200 was the same cliff as the
    // demo's 50, further away (CLO-254).
    const markets = await listAllMarkets(cfg.adminKey, { limit: 200 });
    const suffix = daySuffix(new Date());
    // Settle yesterday, never today: a same-day re-run (a retry, a manual
    // bootstrap) must not resolve the markets it just opened. Learned by doing
    // exactly that on 2026-08-11.
    const open = markets.filter(
      (m) => m.status === "open" && !m.symbol.includes(`-${suffix}`),
    );

    // Settle yesterday: binary flips a coin, scalar lands somewhere plausible
    // in its range. Randomness is fine here for the same reason it is fine in
    // clobbersim: this is a client of the API, not the engine.
    for (const m of open) {
      if (m.kind === "binary" && m.symbol.startsWith("RAIN-BA")) {
        await resolveMarket(cfg.adminKey, m.symbol, {
          outcome: Math.random() < 0.5 ? "yes" : "no",
        });
        log.push(`${m.symbol} resolved`);
      }
      if (m.kind === "scalar" && m.symbol.startsWith("TEMP-BA")) {
        // On the 0.50 tick grid, somewhere plausible for a Buenos Aires day.
        const halves = Math.round((8 + Math.random() * 22) * 2);
        await resolveMarket(cfg.adminKey, m.symbol, {
          outcome: (halves / 2).toFixed(2),
        });
        log.push(`${m.symbol} resolved`);
      }
    }

    // Open today. Symbols are unique per environment forever, so if the day's
    // base name is taken by an already-settled market (a same-day incident, a
    // manual resolve), probe numbered variants instead of failing the day.
    const bySymbol = new Map(markets.map((m: Market) => [m.symbol, m]));
    for (const dm of DAY_MARKETS) {
      const base = `${dm.prefix}-${suffix}`;
      // One market of this kind per day: an open one anywhere in the probe
      // sequence means done. The flag is a real boolean, not an empty-string
      // sentinel: the first version used "" and, "" being falsy, the loop kept
      // probing past the open market and opened a duplicate (2026-08-11, the
      // -3 markets).
      let chosen: string | null = null;
      let alreadyOpen = false;
      for (let i = 1; i <= 9 && !chosen && !alreadyOpen; i++) {
        const candidate = i === 1 ? base : `${base}-${i}`;
        const existing = bySymbol.get(candidate);
        if (!existing) {
          chosen = candidate;
        } else if (existing.status === "open") {
          alreadyOpen = true;
          log.push(`${candidate} already open`);
        }
      }
      if (chosen && !alreadyOpen) {
        await createMarket(cfg.adminKey, dm.make(chosen));
        log.push(`${chosen} created`);
      }
    }
    if (!bySymbol.has(PAIR_SYMBOL)) {
      // Pair markets have no default price range (only binary defaults to
      // 0..1), so the band is explicit: GEMS quoted in PLAY, wide enough that
      // the bots' random walk never touches a wall.
      await createMarket(cfg.adminKey, {
        symbol: PAIR_SYMBOL,
        kind: "pair",
        tick_size: "0.01",
        min_price: "0.01",
        max_price: "100.00",
        settlement_currency: "PLAY",
        base_currency: "GEMS",
      });
      log.push(`${PAIR_SYMBOL} created`);
    }

    // Said out loud, because the answer goes to a scheduler that reads nothing.
    // A turn that silently stopped happening is how the demo came to serve two
    // market kinds of three; this line is what makes the next one answerable
    // from the logs instead of from the markets list.
    console.log("demo turn ok: " + (log.join("; ") || "nothing to do"));
    return NextResponse.json({ ok: true, log });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    console.error("demo turn failed: " + detail + " after " + (log.join("; ") || "nothing"));
    return NextResponse.json({ error: detail, log }, { status: 502 });
  }
}

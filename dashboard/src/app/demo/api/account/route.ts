import { NextResponse } from "next/server";
import {
  ApiError,
  describeApiError,
  getBalances,
  getLedger,
  getPositions,
  listFills,
  listOrders,
  type Balance,
  type Fill,
  type LedgerRow,
  type Order,
  type Position,
} from "@/lib/api";
import { db } from "@/lib/db";
import { corridorConfigured, listSwaps, type DemoSwap } from "@/lib/demoSwaps";
import {
  currentSession,
  demoConfig,
  healSession,
  isDeadAccount,
  type DemoSession,
} from "@/lib/demo";

// GET /demo/api/account: everything the visitor's own account holds, in one
// read: wallets (total, held, available per currency), open positions, resting
// orders across every market, recent fills, the double-entry ledger, and the
// corridor swaps this identity started (src/lib/demoSwaps.ts). Each part is
// fetched independently and carries its own error, so a cell without a
// projection (fills and the ledger answer 501 there) still shows the wallets.
//
// ?include=live trims it to the parts that move between polls (wallets,
// positions, orders, swaps); ?ledger_cursor= walks the ledger one page further.
// Read server-side with the demo keys, the /demo credential model: the browser
// never holds an account-scoped credential.

export interface AccountView {
  account: string;
  since: string | null;
  faucet: {
    claimed_today: boolean;
    last_claim: string | null;
  };
  balances?: Balance[];
  balances_error?: string;
  positions?: Position[];
  positions_error?: string;
  orders?: Order[];
  orders_error?: string;
  fills?: Fill[];
  fills_error?: string;
  ledger?: { rows: LedgerRow[]; next_cursor?: string };
  ledger_error?: string;
  swaps?: DemoSwap[];
  swaps_error?: string;
  // Whether this deployment can ask the corridor daemon about swap states.
  corridor: boolean;
}

// missingProjection names the one failure a visitor should read as a fact
// about the cell, not as a fault of theirs.
function readError(err: unknown, what: string): string {
  if (err instanceof ApiError && err.status === 501) {
    return `This cell keeps no ${what} projection.`;
  }
  return describeApiError(err);
}

async function sessionFacts(session: DemoSession): Promise<{
  since: string | null;
  faucet: AccountView["faucet"];
}> {
  const sql = await db();
  const [row] = await sql<
    { since: Date | null; last_claim: Date | null; today: boolean | null }[]
  >`
    select s.created_at as since,
      max(g.created_at) as last_claim,
      bool_or(g.day = (now() at time zone 'utc')::date) as today
    from demo_sessions s
    left join demo_faucet_grants g on g.session_id = s.id
    where s.id = ${session.id}
    group by s.created_at
  `;
  return {
    since: row?.since ? row.since.toISOString() : null,
    faucet: {
      claimed_today: row?.today ?? false,
      last_claim: row?.last_claim ? row.last_claim.toISOString() : null,
    },
  };
}

export async function GET(req: Request): Promise<NextResponse> {
  const cfg = demoConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The demo is not configured on this deployment." },
      { status: 503 },
    );
  }
  const session = await currentSession(cfg, req);
  if (!session) {
    return NextResponse.json(
      { error: "Create your demo identity first." },
      { status: 401 },
    );
  }
  const params = new URL(req.url).searchParams;
  const live = params.get("include") === "live";
  const ledgerCursor = params.get("ledger_cursor") ?? undefined;

  // Balances first, alone: it is the read that tells a pre-reset session its
  // account died with the old cell, and the remap has to land before the
  // other reads name an account.
  let active = session;
  let balances: Balance[] | undefined;
  let balancesError: string | undefined;
  try {
    try {
      balances = (await getBalances(cfg.adminKey, active.accountId)).balances;
    } catch (err) {
      if (!isDeadAccount(err)) throw err;
      active = await healSession(cfg, active);
      balances = (await getBalances(cfg.adminKey, active.accountId)).balances;
    }
  } catch (err) {
    balancesError = readError(err, "balance");
  }
  const account = active.accountId;

  const [facts, positions, orders, fills, ledger, swaps] = await Promise.allSettled([
    sessionFacts(active),
    getPositions(cfg.adminKey, account),
    listOrders(cfg.tradingKey, account, { limit: 100 }),
    live ? Promise.resolve(null) : listFills(cfg.tradingKey, account, { limit: 50 }),
    live
      ? Promise.resolve(null)
      : getLedger(cfg.adminKey, account, { limit: 50, cursor: ledgerCursor }),
    listSwaps(active),
  ]);

  const view: AccountView = {
    account,
    since: facts.status === "fulfilled" ? facts.value.since : null,
    faucet:
      facts.status === "fulfilled"
        ? facts.value.faucet
        : { claimed_today: false, last_claim: null },
    corridor: corridorConfigured(),
  };
  if (swaps.status === "fulfilled") {
    view.swaps = swaps.value;
  } else {
    view.swaps_error = describeApiError(swaps.reason);
  }
  if (balances) view.balances = balances;
  if (balancesError) view.balances_error = balancesError;

  if (positions.status === "fulfilled") {
    view.positions = positions.value.positions;
  } else {
    view.positions_error = readError(positions.reason, "position");
  }
  if (orders.status === "fulfilled") {
    view.orders = orders.value.data.filter(
      (o) => o.status === "open" || o.status === "partially_filled",
    );
  } else {
    view.orders_error = readError(orders.reason, "order");
  }
  if (!live) {
    if (fills.status === "fulfilled" && fills.value) {
      view.fills = fills.value.data;
    } else if (fills.status === "rejected") {
      view.fills_error = readError(fills.reason, "fills");
    }
    if (ledger.status === "fulfilled" && ledger.value) {
      view.ledger = {
        rows: ledger.value.data,
        next_cursor: ledger.value.next_cursor,
      };
    } else if (ledger.status === "rejected") {
      view.ledger_error = readError(ledger.reason, "ledger");
    }
  }
  return NextResponse.json(view);
}

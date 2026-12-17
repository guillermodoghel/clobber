import { NextResponse } from "next/server";
import { ApiError, listOrders, placeOrder } from "@/lib/api";
import {
  chargeOrderBudget,
  currentSession,
  demoConfig,
  healSession,
  isDeadAccount,
} from "@/lib/demo";

// GET /demo/api/orders?market=SYM: the session's live orders in one market,
// open and partially filled only. The engine is the source (these orders are
// resting on its book right now); terminal history is what the fills panel
// and the tape are for.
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
  const market = new URL(req.url).searchParams.get("market") ?? undefined;
  try {
    const page = await listOrders(cfg.tradingKey, session.accountId, {
      market,
      limit: 100,
    });
    const open = page.data.filter(
      (o) => o.status === "open" || o.status === "partially_filled",
    );
    return NextResponse.json({ orders: open });
  } catch (err) {
    if (err instanceof ApiError) {
      return NextResponse.json({ error: err.message }, { status: 502 });
    }
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}

// POST /demo/api/orders: the write proxy. The browser never holds a Clobber
// credential; this route holds the demo trading key and stamps the session's
// own account into Clobber-Account, so a visitor is physically unable to trade
// as anyone else. Validation is deliberately thin: the engine is the judge of
// prices, quantities and balances, and its refusals come back verbatim with
// their documented codes.
export async function POST(req: Request): Promise<NextResponse> {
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
  if (!(await chargeOrderBudget(session))) {
    return NextResponse.json(
      { error: "Slow down: the demo allows 30 orders per minute per visitor." },
      { status: 429 },
    );
  }

  let body: {
    market?: string;
    side?: string;
    type?: string;
    price?: string;
    qty?: string;
    time_in_force?: string;
  };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }
  const market = String(body.market ?? "");
  const side = String(body.side ?? "");
  const type = String(body.type ?? "limit");
  const qty = String(body.qty ?? "");
  const price =
    body.price === undefined || body.price === "" ? undefined : String(body.price);
  const tif =
    body.time_in_force === undefined || body.time_in_force === ""
      ? undefined
      : String(body.time_in_force);
  if (!market || !side || !qty) {
    return NextResponse.json(
      { error: "market, side and qty are required." },
      { status: 400 },
    );
  }
  // Every demo market order carries a slippage cap. An uncapped market order is a limit at
  // the market's ceiling, so the engine reserves ceiling x qty up front (2,000 PLAY for 20
  // GEMS that cost ~900), which reads as a nonsense refusal to a visitor. Two percent past
  // the top of book keeps the reserve close to the real cost; the unfilled remainder cancels.
  const slippage = type === "market" ? 200 : undefined;

  try {
    let account = session.accountId;
    let order;
    try {
      order = await placeOrder(cfg.tradingKey, account, {
        market,
        side,
        type,
        price,
        qty,
        time_in_force: tif,
        max_slippage_bps: slippage,
      });
    } catch (err) {
      if (!isDeadAccount(err)) throw err;
      // A pre-reset session: remap it and let the caller see the honest result
      // (a fresh account holds nothing, so this usually answers
      // insufficient_balance and the visitor claims the faucet again).
      account = (await healSession(cfg, session)).accountId;
      order = await placeOrder(cfg.tradingKey, account, {
        market,
        side,
        type,
        price,
        qty,
        time_in_force: tif,
        max_slippage_bps: slippage,
      });
    }
    return NextResponse.json(order, { status: 201 });
  } catch (err) {
    if (err instanceof ApiError) {
      return NextResponse.json(
        { error: err.message, code: err.code },
        { status: err.status >= 400 && err.status < 500 ? err.status : 502 },
      );
    }
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}

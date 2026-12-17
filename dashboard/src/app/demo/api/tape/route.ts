import { NextResponse } from "next/server";
import { CellError, readTape, type TapePage } from "@/lib/cp";
import { demoConfig } from "@/lib/demo";

// GET /demo/api/tape: the demo tenant's command log, read through the cell's
// admin surface with the operator token this server holds. Public, like the
// rest of the demo's read side, and pinned on the way in: the tenant is always
// the demo's, whatever the query says, and the market is a required id, so a
// visitor sees exactly the tape of the market on their screen and nothing of
// anyone else on the cell. Idempotency keys and request hashes are stripped:
// they are a caller's private correlation, not part of the public record.
//
// History is append-only, so a page positioned by before= or at= never
// changes and is cached hard at the edge; the live pages (from=, no position)
// are cached for seconds. A 429 from the cell (its reads are capped) passes
// through as a 429, so the client backs off instead of hammering.

// A cold bucket read can take a while; the function must outlive the cell's
// answer or the retry starts cold again. See TAPE_TIMEOUT_MS in lib/cell.ts.
export const maxDuration = 60;

const MAX_LIMIT = 200;
const MARKET_ID = /^[A-Za-z0-9_-]{1,64}$/;
const CURSOR = /^[A-Za-z0-9_:-]{1,128}$/;

export async function GET(req: Request): Promise<NextResponse> {
  const cfg = demoConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The demo is not configured on this deployment." },
      { status: 503 },
    );
  }
  const url = new URL(req.url);
  const q = url.searchParams;
  const market = q.get("market") ?? "";
  if (!MARKET_ID.test(market)) {
    return NextResponse.json({ error: "market is required." }, { status: 400 });
  }
  const limitRaw = Number(q.get("limit") ?? "50");
  if (!Number.isInteger(limitRaw) || limitRaw < 1 || limitRaw > MAX_LIMIT) {
    return NextResponse.json(
      { error: `limit is 1 to ${MAX_LIMIT}.` },
      { status: 400 },
    );
  }

  const params = new URLSearchParams();
  params.set("tenant", cfg.tenantId);
  params.set("market", market);
  params.set("limit", String(limitRaw));
  let immutable = false;
  const positions = ["before", "from", "at", "cursor"].filter((k) => q.get(k));
  if (positions.length > 1) {
    return NextResponse.json(
      { error: "Send one of before, from, at, cursor." },
      { status: 400 },
    );
  }
  for (const k of ["before", "from"] as const) {
    const v = q.get(k);
    if (v === null) continue;
    if (!/^\d{1,19}$/.test(v)) {
      return NextResponse.json({ error: `${k} is a sequence.` }, { status: 400 });
    }
    params.set(k, v);
    immutable = k === "before";
  }
  const at = q.get("at");
  if (at) {
    const t = Date.parse(at);
    if (Number.isNaN(t)) {
      return NextResponse.json({ error: "at is a timestamp." }, { status: 400 });
    }
    params.set("at", new Date(t).toISOString());
    immutable = true;
  }
  const cursor = q.get("cursor");
  if (cursor) {
    if (!CURSOR.test(cursor)) {
      return NextResponse.json({ error: "Bad cursor." }, { status: 400 });
    }
    params.set("cursor", cursor);
  }
  const order = q.get("order");
  if (order) {
    if (order !== "asc" && order !== "desc") {
      return NextResponse.json({ error: "order is asc or desc." }, { status: 400 });
    }
    params.set("order", order);
  }

  try {
    const page = await readTape(params);
    const body: TapePage = {
      ...page,
      data: page.data.map((r) => {
        const { idem_key, request_hash, issued_at_ns, ...rest } = r;
        void idem_key;
        void request_hash;
        void issued_at_ns;
        return { ...rest, body: r.body, idempotent: r.idem_key !== undefined } as never;
      }),
    };
    const res = NextResponse.json(body);
    res.headers.set(
      "Cache-Control",
      immutable
        ? "public, s-maxage=300, stale-while-revalidate=3600"
        : "public, s-maxage=3, stale-while-revalidate=10",
    );
    return res;
  } catch (err) {
    if (err instanceof CellError && (err.status === 404 || err.status === 501)) {
      // A cell without the journal read side (an older binary): the panel
      // stays quiet rather than showing a stranger an error about our deploy.
      const res = NextResponse.json({ unavailable: true, data: [], exhausted: true, scanned: 0 });
      res.headers.set("Cache-Control", "public, s-maxage=30");
      return res;
    }
    if (err instanceof CellError && err.status === 429) {
      return NextResponse.json(
        { error: "The cell is busy reading its journal; try again in a moment." },
        { status: 429, headers: { "Retry-After": "3" } },
      );
    }
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}

import { NextResponse } from "next/server";
import { adminKey, maintain, provision, raiseLimits, relistRetired, retirePrefix } from "@/lib/reservasStore";

// The reservations demo's heartbeat (CLO-283). The LAN box's cron calls it
// once a minute with ?maintain=1. The simulated crowd it used to play here is
// gone (CLO-287): the sandbox fleet trades in the environment with its own
// accounts, and the page syncs what happened from the cell. ?provision=1
// creates the environment the first time and hands back its admin key once,
// for the operator's own copy. ?limits=pro moves the
// environment onto the pro caps. ?retire=LUMBRE closes a batch of an earlier
// restaurant's markets (reservasStore.ts, retirePrefix). ?relist=1 lists the tables
// the retired crowd still holds, a batch per call (relistRetired).
//
// Bearer RESERVAS_TICK_TOKEN, and nothing else: this route spends a cell's
// write budget and mints play money.

export const dynamic = "force-dynamic";
export const maxDuration = 60;

export async function GET(req: Request): Promise<NextResponse> {
  return tick(req);
}

export async function POST(req: Request): Promise<NextResponse> {
  return tick(req);
}

async function tick(req: Request): Promise<NextResponse> {
  const token = process.env.RESERVAS_TICK_TOKEN;
  if (!token) {
    return NextResponse.json({ error: "RESERVAS_TICK_TOKEN is not set on this deployment." }, { status: 503 });
  }
  if ((req.headers.get("authorization") ?? "") !== `Bearer ${token}`) {
    return NextResponse.json({ error: "Unauthorized." }, { status: 401 });
  }
  const q = new URL(req.url).searchParams;
  const log: string[] = [];
  let secret: string | undefined;
  try {
    if (q.get("provision") === "1") {
      const p = await provision();
      log.push(...p.log);
      secret = p.secret;
    }
    const limits = q.get("limits");
    if (limits === "basic" || limits === "pro") log.push(await raiseLimits(limits));
    const key = await adminKey();
    if (!key) {
      return NextResponse.json({ error: "Not provisioned yet: call with ?provision=1 first.", log }, { status: 409 });
    }
    const retire = q.get("retire");
    if (retire) log.push(...(await retirePrefix(key, retire)));
    if (q.get("relist") === "1") log.push(...(await relistRetired(key, Date.now())));
    if (q.get("maintain") === "1") log.push(...(await maintain(key, Date.now())));
    return NextResponse.json({ ok: true, log, ...(secret ? { admin_key: secret } : {}) });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    console.error("reservas tick failed: " + detail + " after " + (log.join("; ") || "nothing"));
    return NextResponse.json({ error: detail, log, ...(secret ? { admin_key: secret } : {}) }, { status: 502 });
  }
}

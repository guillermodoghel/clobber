import { NextResponse } from "next/server";
import { adminKey, maintain, provision, raiseLimits } from "@/lib/entradasStore";

// The concert demo's heartbeat (CLO-289). The LAN box's cron calls it once a
// minute with ?maintain=1: open the window's missing shows, release the books
// of the ones that closed. The crowd is the sandbox fleet (flow mode), not
// this route. ?provision=1 creates the environment the first time and hands
// back its admin key once, for the operator's own copy. ?limits=pro moves the
// environment onto the pro caps.
//
// Bearer RESERVAS_TICK_TOKEN, the reservations demo's: one token for the demos'
// heartbeats, one secret on the box. This route spends a cell's write budget
// and mints play money.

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
    if (q.get("maintain") === "1") log.push(...(await maintain(key, Date.now())));
    return NextResponse.json({ ok: true, log, ...(secret ? { admin_key: secret } : {}) });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    console.error("entradas tick failed: " + detail + " after " + (log.join("; ") || "nothing"));
    return NextResponse.json({ error: detail, log, ...(secret ? { admin_key: secret } : {}) }, { status: 502 });
  }
}

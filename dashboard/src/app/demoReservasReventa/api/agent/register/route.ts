import { NextResponse } from "next/server";
import { describeApiError } from "@/lib/api";
import { adminKey, registerAgent, visitorView } from "@/lib/reservasStore";

// POST { "name": "..." }: an AI agent gets a demo account with $25,000 of play
// money and a bearer token, shown once. See /reservations-demo/llms.txt.
export const dynamic = "force-dynamic";

export async function POST(req: Request): Promise<NextResponse> {
  const body = (await req.json().catch(() => null)) as { name?: unknown } | null;
  if (!body || typeof body.name !== "string") {
    return NextResponse.json({ error: 'Send JSON: { "name": "your agent name" }.' }, { status: 400 });
  }
  const key = await adminKey();
  if (!key) return NextResponse.json({ error: "The demo is still being set up. Try again in a minute." }, { status: 503 });
  try {
    const r = await registerAgent(key, body.name);
    if ("error" in r) return NextResponse.json({ error: r.error }, { status: r.status });
    const me = await visitorView(key, r.account, Date.now());
    return NextResponse.json({
      token: r.token,
      name: r.name,
      balance: me.cash.available,
      note: "Keep the token: it is shown once. Send it as Authorization: Bearer <token>.",
    }, { status: 201 });
  } catch (err) {
    return NextResponse.json({ error: describeApiError(err) }, { status: 502 });
  }
}

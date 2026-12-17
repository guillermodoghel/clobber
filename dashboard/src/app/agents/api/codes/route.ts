import { NextResponse } from "next/server";
import { agentsConfig, isOperator, listCodes, mintCodes } from "@/lib/agents";

// The operator's half of the desk: mint codes to hand out, and read back which
// ones came home. The credential check is isOperator in lib/agents.
export const dynamic = "force-dynamic";

export async function POST(req: Request): Promise<NextResponse> {
  if (!agentsConfig()) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  if (!isOperator(req)) {
    return NextResponse.json({ error: "Operator credential required." }, { status: 401 });
  }
  let body: { count?: number; note?: string; amount?: string };
  try {
    body = await req.json();
  } catch {
    body = {};
  }
  const count = Math.min(Math.max(Number(body.count ?? 1) | 0, 1), 50);
  const note = String(body.note ?? "").slice(0, 200);
  try {
    const codes = await mintCodes(count, note, body.amount ? String(body.amount) : undefined);
    return NextResponse.json({ minted: codes.length, codes });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}

export async function GET(req: Request): Promise<NextResponse> {
  if (!agentsConfig()) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  if (!isOperator(req)) {
    return NextResponse.json({ error: "Operator credential required." }, { status: 401 });
  }
  try {
    const codes = await listCodes();
    return NextResponse.json({
      total: codes.length,
      claimed: codes.filter((c) => c.claimed).length,
      codes,
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 502 });
  }
}

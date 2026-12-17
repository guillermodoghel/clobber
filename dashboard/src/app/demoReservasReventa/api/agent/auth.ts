import { NextResponse } from "next/server";
import { adminKey, agentFromToken } from "@/lib/reservasStore";

// The agents' door shares one gate: the environment's key must exist and the
// bearer token must name a registered agent. Every refusal says how to fix it.
export async function agentGate(
  req: Request,
): Promise<{ key: string; agent: { name: string; account: string } } | NextResponse> {
  const key = await adminKey();
  if (!key) return NextResponse.json({ error: "The demo is still being set up. Try again in a minute." }, { status: 503 });
  const agent = await agentFromToken(req.headers.get("authorization"));
  if (!agent) {
    return NextResponse.json(
      { error: "Send Authorization: Bearer rsv_... from POST /reservations-demo/api/agent/register. See /reservations-demo/llms.txt." },
      { status: 401 },
    );
  }
  return { key, agent };
}

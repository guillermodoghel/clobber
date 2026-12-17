import { NextResponse } from "next/server";
import { agentsConfig, currentAgent } from "@/lib/agents";
import { cancelOrder } from "@/lib/api";

// DELETE /agents/api/orders/{id}: cancel one of this agent's resting orders.
// The account comes from the token, never from the request, so an agent can
// only ever cancel its own: the id alone is not authority here.
export async function DELETE(
  req: Request,
  { params }: { params: { id: string } },
): Promise<NextResponse> {
  const cfg = agentsConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The agent desk is not configured on this deployment." },
      { status: 503 },
    );
  }
  const session = await currentAgent(cfg, req);
  if (!session) {
    return NextResponse.json(
      { error: "Send your desk token as a bearer. POST /agents/api/join mints one." },
      { status: 401 },
    );
  }
  try {
    return NextResponse.json(
      await cancelOrder(cfg.adminKey, session.accountId, params.id),
    );
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 400 });
  }
}

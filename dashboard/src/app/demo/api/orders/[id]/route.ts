import { NextResponse } from "next/server";
import { ApiError, cancelOrder } from "@/lib/api";
import { currentSession, demoConfig } from "@/lib/demo";

// DELETE /demo/api/orders/{id}: cancel one of the session's orders. The
// Clobber-Account header the proxy stamps is what scopes it: another
// visitor's order id reads as not found on the cell, never as forbidden,
// exactly the API's own isolation rule.
export async function DELETE(
  req: Request,
  { params }: { params: { id: string } },
): Promise<NextResponse> {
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
  try {
    const order = await cancelOrder(cfg.tradingKey, session.accountId, params.id);
    return NextResponse.json(order);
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

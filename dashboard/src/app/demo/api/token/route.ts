import { NextResponse } from "next/server";
import {
  chargeSessionMintBudget,
  demoConfig,
  findOrCreateSession,
  sessionByAnchor,
  sessionCookieValue,
} from "@/lib/demo";
import { MINTS_PER_HOUR, clientIp } from "@/lib/demoToken";

// POST /demo/api/token: the same demo identity /demo/api/session hands a
// browser, handed to a caller that has no cookie jar.
//
// The session, the account, the faucet and the order budget are identical:
// this route differs from its neighbour in transport only. It returns the
// signed value in the body and sets no cookie, because a caller that asked for
// a token holds it itself; the browser keeps the cookie, which is the carrier
// a visitor must not be able to read.
//
// Idempotent per anchor, like everything else keyed on it: the same anchor
// comes back to the same account tomorrow, which is what makes the daily
// faucet coherent for an agent too. Pick one and keep it.
export async function POST(req: Request): Promise<NextResponse> {
  const cfg = demoConfig();
  if (!cfg) {
    return NextResponse.json(
      { error: "The demo is not configured on this deployment." },
      { status: 503 },
    );
  }
  let body: { anchor?: string };
  try {
    body = await req.json();
  } catch {
    return NextResponse.json({ error: "Malformed request." }, { status: 400 });
  }
  const anchor = String(body.anchor ?? "").slice(0, 512);
  if (anchor.length < 16) {
    return NextResponse.json(
      {
        error:
          "The identity anchor is too short: send at least 16 characters, unique to you, and reuse it to come back to the same account.",
      },
      { status: 400 },
    );
  }

  try {
    // A returning anchor costs nothing and is never charged: only an identity
    // that becomes a new account on the cell reaches the counter.
    let session = await sessionByAnchor(anchor);
    if (!session) {
      if (!(await chargeSessionMintBudget(clientIp(req.headers)))) {
        return NextResponse.json(
          {
            error: `Slow down: the demo allows ${MINTS_PER_HOUR} new identities per hour from one address. Reuse your anchor to come back to the one you have.`,
          },
          { status: 429 },
        );
      }
      session = await findOrCreateSession(cfg, anchor);
    }
    return NextResponse.json({
      account: session.accountId,
      token: sessionCookieValue(session.id, cfg.sessionSecret),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json(
      { error: `Could not create your demo identity: ${detail}` },
      { status: 502 },
    );
  }
}

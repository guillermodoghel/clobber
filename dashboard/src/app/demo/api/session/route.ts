import { NextResponse } from "next/server";
import {
  DEMO_COOKIE,
  chargeSessionMintBudget,
  demoConfig,
  findOrCreateSession,
  sessionByAnchor,
  sessionCookieValue,
} from "@/lib/demo";
import { clientIp } from "@/lib/demoToken";

// POST /demo/api/session: exchange a browser identity anchor (a passkey
// credential id, or the opaque fallback token) for a signed session cookie and
// a demo account on the cell. Idempotent per anchor: the same passkey lands on
// the same account, which is what makes "come back tomorrow for more faucet"
// coherent.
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
      { error: "The identity anchor is too short." },
      { status: 400 },
    );
  }

  try {
    // The mint cap lives on the resource, not on the door: an account on the
    // demo tenant costs the same whether a browser or a script asked for it,
    // and capping only the token route would leave the loop this one open.
    // A returning anchor never reaches the counter, so a visitor coming back
    // is free and only genuinely new identities are counted (CLO-241).
    let session = await sessionByAnchor(anchor);
    if (!session) {
      if (!(await chargeSessionMintBudget(clientIp(req.headers)))) {
        return NextResponse.json(
          {
            error:
              "Too many new demo identities from this address in the last hour. Try again shortly.",
          },
          { status: 429 },
        );
      }
      session = await findOrCreateSession(cfg, anchor);
    }
    const res = NextResponse.json({ account: session.accountId });
    res.cookies.set(DEMO_COOKIE, sessionCookieValue(session.id, cfg.sessionSecret), {
      httpOnly: true,
      sameSite: "lax",
      secure: process.env.NODE_ENV === "production",
      maxAge: 60 * 60 * 24 * 365,
      path: "/demo",
    });
    return res;
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json(
      { error: `Could not create your demo identity: ${detail}` },
      { status: 502 },
    );
  }
}

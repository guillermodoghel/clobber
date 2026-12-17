import crypto from "node:crypto";
import { NextResponse } from "next/server";
import { db } from "@/lib/db";
import { decryptSecret } from "@/lib/crypto";
import { simTarget, type SimTarget } from "@/lib/simRate";

// GET /api/sim/targets: the service side of the simulate_activity toggle. The
// bot runner (clobbersim on the sandbox box) polls this with a bearer token
// and receives, for every sandbox environment whose toggle is on, the key it
// should animate that environment with.
//
// This hands out decrypted management keys to the token holder, deliberately:
// the bots create and fund their own accounts, which is admin work, and every
// key here is a ck_test_ of a free sandbox. The token is the fence; compare in
// constant time, answer 401 with nothing else, and serve nothing at all when
// the deployment has no token configured.
export async function GET(req: Request): Promise<NextResponse> {
  const want = process.env.SIM_TARGETS_TOKEN;
  if (!want) {
    return NextResponse.json({ error: "Not configured." }, { status: 503 });
  }
  const got = (req.headers.get("authorization") ?? "").replace(/^Bearer /, "");
  const a = crypto.createHash("sha256").update(got).digest();
  const b = crypto.createHash("sha256").update(want).digest();
  if (!crypto.timingSafeEqual(a, b)) {
    return NextResponse.json({ error: "Unauthorized." }, { status: 401 });
  }

  try {
    const sql = await db();
    const rows = await sql<
      {
        id: string;
        mgmt_key_encrypted: string | null;
        sim_rate: number | null;
        sim_mode: string | null;
      }[]
    >`
      select id, mgmt_key_encrypted, sim_rate, sim_mode from environments
      where kind = 'sandbox' and simulate_activity and mgmt_key_encrypted is not null
      order by id
    `;
    // rate is the pace the environment's panel asked for (CLO-284), taker
    // arrivals per second per market; absent means the fleet's own default,
    // which is also what an older clobbersim that ignores the field does.
    // mode (CLO-286) is present only when the environment asked for one:
    // absent is maker_taker, and "flow" makes rate count actions across the
    // whole environment instead of arrivals per market (cmd/clobbersim/flow.go).
    const targets: SimTarget[] = [];
    for (const row of rows) {
      try {
        targets.push(
          simTarget(
            row.id,
            decryptSecret(row.mgmt_key_encrypted as string, row.id),
            row.sim_rate,
            row.sim_mode,
          ),
        );
      } catch {
        // A key that will not decrypt is that environment's existing problem
        // (the management screens already report it); the fleet skips it.
      }
    }
    return NextResponse.json({ targets });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return NextResponse.json({ error: detail }, { status: 500 });
  }
}

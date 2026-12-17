import "server-only";

// The corridor's money, as soladad reports it on GET /liquidity (solada/monitor/
// liquidity.go): the solvency picture per currency, the daemon's limits, and
// every swap that moved funds as an inflow and an outflow. Read server side
// with SOLADA_URL, the same daemon address the public proxy uses, but this
// endpoint is not one the proxy forwards: it is the staff screen's.

const TIMEOUT_MS = 10_000;

export interface LiquidityCurrency {
  currency: string;
  chain: string;
  // Decimal strings, or null when the reading is unavailable this collection
  // (no vault address, a failed chain or ledger read); never a zero standing
  // in for an unknown.
  vault_onchain: string | null;
  // What the chain's escrow contract holds for this currency; null outside
  // escrow payout mode or on a failed read, same convention as vault_onchain.
  // por_margin already folds it in server side (solada/monitor).
  escrow_onchain: string | null;
  ledger_owed: string | null;
  mm_inventory: string | null;
  por_margin: string | null;
}

export interface ChainLimit {
  chain: string;
  currency: string;
  min: string;
  max: string;
  min_payout: string;
  confirmations: number;
}

export interface FlowLeg {
  chain: string;
  currency: string;
  address: string;
  amount: string;
  txid?: string;
  explorer?: string;
  state?: string;
}

export interface Flow {
  swap_id: string;
  direction: string;
  state: string;
  created_at: string;
  updated_at: string;
  in: FlowLeg | null;
  out: FlowLeg | null;
  rate?: string;
  fee: string | null;
  fail_reason?: string;
}

export interface Liquidity {
  at: string;
  corridor: string;
  ledger_ok: boolean;
  currencies: LiquidityCurrency[];
  quote: { mid: string; spread_bps: string } | null;
  watcher_age_seconds: Record<string, number>;
  swaps_by_state: Record<string, number>;
  limits: ChainLimit[];
  flows: Flow[];
  flows_total: number;
}

export class CorridorError extends Error {}

export function corridorConfigured(): boolean {
  return Boolean(process.env.SOLADA_URL);
}

export async function corridorLiquidity(): Promise<Liquidity> {
  const base = process.env.SOLADA_URL;
  if (!base) {
    throw new CorridorError("SOLADA_URL is not set on this deployment.");
  }
  let res: Response;
  try {
    res = await fetch(`${base.replace(/\/+$/, "")}/liquidity`, {
      headers: { Accept: "application/json" },
      cache: "no-store",
      signal: AbortSignal.timeout(TIMEOUT_MS),
    });
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    throw new CorridorError(`soladad is unreachable (${detail}).`);
  }
  if (!res.ok) {
    throw new CorridorError(
      res.status === 404
        ? "soladad answered 404: the running daemon predates GET /liquidity, deploy the current build."
        : `soladad answered ${res.status}.`,
    );
  }
  return (await res.json()) as Liquidity;
}

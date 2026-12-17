// Pure classification of a market's halt state. No IO, no framework: a
// node:test file (halts.test.ts) exercises it directly.
//
// GET /v1/markets/{symbol} carries `status` and, since the M5.3 circuit
// breaker (MILESTONES.md, "Circuit breaker"), `halt_reason`: a market halted
// by an operator has an empty or absent reason, a market the circuit breaker
// auto-halted has a non-empty one. That is the one signal this file works
// from; it never guesses.

export interface HaltableMarket {
  status: string;
  halt_reason?: string;
}

export type HaltClassification =
  | { kind: "open" }
  | { kind: "operator_halted" }
  | { kind: "auto_halted"; reason: string };

export function classifyHalt(market: HaltableMarket): HaltClassification {
  if (market.status !== "halted") return { kind: "open" };
  const reason = market.halt_reason?.trim();
  if (reason) return { kind: "auto_halted", reason };
  return { kind: "operator_halted" };
}

export interface HaltAlert {
  symbol: string;
  reason: string;
}

// The overview alert row and the markets list marker both read this. The
// contract's GET market has no "halted in the last 24 h" history field, so
// this reports markets that are auto-halted right now, not a history of
// halts; nothing here invents a history source.
export function buildHaltAlerts(
  markets: { symbol: string; status: string; halt_reason?: string }[],
): HaltAlert[] {
  const alerts: HaltAlert[] = [];
  for (const market of markets) {
    const classification = classifyHalt(market);
    if (classification.kind === "auto_halted") {
      alerts.push({ symbol: market.symbol, reason: classification.reason });
    }
  }
  return alerts;
}

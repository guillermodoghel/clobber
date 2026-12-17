"use client";

import { useState, useTransition } from "react";
import { setMarketStatusAction } from "@/app/env-actions";
import { classifyHalt, type HaltableMarket } from "@/lib/halts";
import { ResolveMarketDialog } from "./ResolveMarketDialog";

// Lifecycle buttons, one PATCH of status each, offered only where the
// transition is legal. The engine judges the transition table; this only avoids
// showing a button that could not possibly work.
function transitionsFor(status: string): { label: string; status: string }[] {
  switch (status) {
    case "draft":
      return [{ label: "Open", status: "open" }];
    case "open":
      return [
        { label: "Halt", status: "halted" },
        { label: "Close", status: "closed" },
      ];
    case "halted":
      return [
        { label: "Resume", status: "open" },
        { label: "Close", status: "closed" },
      ];
    default:
      return [];
  }
}

// Labels a halted market's detail page with why it is halted: the circuit
// breaker's own reason when it auto-halted the market, or "halted by an
// operator" when the reason is empty (an operator halt has no reason field to
// show). Rendered next to the Resume action. GET market has no "halted in the
// last 24 h" history, so this reads the market's current state only.
export function HaltReasonNotice({ market }: { market: HaltableMarket }) {
  const classification = classifyHalt(market);
  if (classification.kind === "open") return null;
  if (classification.kind === "operator_halted") {
    return (
      <div className="mt-3 rounded-md border border-edge bg-panel px-3 py-2 text-xs text-dim">
        Halted by an operator.
      </div>
    );
  }
  return (
    <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-xs text-danger">
      Automatic halt (circuit breaker): {classification.reason}
    </div>
  );
}

export function MarketActions({
  envId,
  symbol,
  status,
  kind,
  haltReason,
}: {
  envId: string;
  symbol: string;
  status: string;
  kind: string;
  haltReason?: string;
}) {
  const [pending, startTransition] = useTransition();
  const [notice, setNotice] = useState<
    { ok: boolean; text: string } | null
  >(null);

  function move(next: string) {
    setNotice(null);
    startTransition(async () => {
      const res = await setMarketStatusAction(envId, symbol, next);
      setNotice(
        res.ok ? { ok: true, text: res.message } : { ok: false, text: res.error },
      );
    });
  }

  // Pair markets are plain spot and never resolve; resolved and settled markets
  // are done.
  const canResolve =
    kind !== "pair" && status !== "resolved" && status !== "settled";

  return (
    <div className="flex flex-col items-end gap-1">
      {status === "halted" ? (
        <HaltReasonNotice market={{ status, halt_reason: haltReason }} />
      ) : null}
      <div className="flex flex-wrap items-center justify-end gap-2">
        {transitionsFor(status).map((t) => (
          <button
            key={t.status}
            type="button"
            className="btn px-3 py-1 text-xs"
            disabled={pending}
            onClick={() => move(t.status)}
          >
            {pending ? "Working..." : t.label}
          </button>
        ))}
        {canResolve ? (
          <ResolveMarketDialog envId={envId} symbol={symbol} kind={kind} />
        ) : null}
      </div>
      {notice ? (
        <span
          className={
            notice.ok ? "text-xs text-accent" : "text-xs text-danger"
          }
        >
          {notice.text}
        </span>
      ) : null}
    </div>
  );
}

"use client";

import { useState } from "react";
import { useFormState } from "react-dom";
import { resolveMarketAction } from "@/app/env-actions";
import type { ActionResult } from "@/lib/types";
import { FormNotice } from "./FormNotice";
import { SubmitButton } from "./SubmitButton";

// Resolution settles every position in the market and cannot be undone, so the
// dialog asks for the symbol typed exactly, the way a production runbook would.
export function ResolveMarketDialog({
  envId,
  symbol,
  kind,
}: {
  envId: string;
  symbol: string;
  kind: string;
}) {
  const [open, setOpen] = useState(false);
  const [confirm, setConfirm] = useState("");
  const [outcome, setOutcome] = useState(kind === "scalar" ? "value" : "yes");
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    resolveMarketAction,
    null,
  );

  if (!open) {
    return (
      <button
        type="button"
        className="btn btn-danger px-3 py-1 text-xs"
        onClick={() => setOpen(true)}
      >
        Resolve
      </button>
    );
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-fg/40 p-6"
      role="dialog"
      aria-modal="true"
    >
      <div className="panel w-full max-w-xl p-6 shadow-float">
        <h2 className="text-lg font-semibold">
          Resolve <span className="font-mono">{symbol}</span>
        </h2>
        <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          Resolution is irreversible. It settles every position in this market,
          pays winners 1.00 per contract from escrow and pays losers nothing.
          Void refunds cost and reverses fees. There is no undo.
        </div>

        <form action={formAction} className="mt-5 space-y-4">
          <input type="hidden" name="envId" value={envId} />
          <input type="hidden" name="symbol" value={symbol} />

          <fieldset>
            <legend className="text-xs text-dim">Outcome</legend>
            <div className="mt-2 flex flex-wrap items-center gap-4 text-sm">
              {(kind === "scalar"
                ? [
                    { value: "value", label: "value" },
                    { value: "void", label: "void" },
                  ]
                : [
                    { value: "yes", label: "yes" },
                    { value: "no", label: "no" },
                    { value: "void", label: "void" },
                  ]
              ).map((option) => (
                <label
                  key={option.value}
                  className="inline-flex items-center gap-2"
                >
                  <input
                    type="radio"
                    name="outcome"
                    value={option.value}
                    checked={outcome === option.value}
                    onChange={() => setOutcome(option.value)}
                  />
                  <span className="font-mono">{option.label}</span>
                </label>
              ))}
              {kind === "scalar" && outcome === "value" ? (
                <input
                  type="text"
                  name="scalar_value"
                  placeholder="0.61"
                  className="input w-32 font-mono"
                  required
                />
              ) : null}
            </div>
          </fieldset>

          <label className="flex flex-col gap-1 text-xs text-dim">
            Type the symbol to confirm
            <input
              type="text"
              name="confirm"
              value={confirm}
              onChange={(e) => setConfirm(e.target.value)}
              placeholder={symbol}
              className="input w-72 font-mono"
              autoComplete="off"
            />
          </label>

          <div className="flex justify-end gap-3">
            <button
              type="button"
              className="btn"
              onClick={() => setOpen(false)}
            >
              {result?.ok ? "Close" : "Cancel"}
            </button>
            <SubmitButton
              label="Resolve market"
              pendingLabel="Resolving..."
              className="btn btn-danger"
              disabled={confirm !== symbol}
            />
          </div>
        </form>

        <FormNotice result={result} />
      </div>
    </div>
  );
}

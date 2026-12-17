"use client";

import { useState } from "react";
import { useFormState } from "react-dom";
import { createMarketAction } from "@/app/env-actions";
import type { ActionResult } from "@/lib/types";
import { FormNotice } from "./FormNotice";
import { SubmitButton } from "./SubmitButton";

// The create form offers exactly the fields the cell serves today. closes_at is
// absent on purpose: the cell answers 501 for it, so a field here would only
// produce a refusal.
export function CreateMarketForm({
  envId,
  currencies,
}: {
  envId: string;
  currencies: string[];
}) {
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    createMarketAction,
    null,
  );
  const [kind, setKind] = useState("binary");

  if (currencies.length === 0) {
    return (
      <div className="panel p-5 text-sm text-dim">
        A market settles in a currency, and this environment has none yet. Add
        one on the Currencies tab first.
      </div>
    );
  }

  return (
    <div className="panel p-5">
      <form action={formAction} className="flex flex-wrap items-end gap-3">
        <input type="hidden" name="envId" value={envId} />
        <label className="flex flex-col gap-1 text-xs text-dim">
          Symbol
          <input
            type="text"
            name="symbol"
            required
            maxLength={64}
            placeholder="WILL-IT-RAIN-BA"
            className="input w-56 font-mono"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Kind
          <select
            name="kind"
            className="input"
            value={kind}
            onChange={(e) => setKind(e.target.value)}
          >
            <option value="binary">binary</option>
            <option value="scalar">scalar</option>
            <option value="pair">pair</option>
          </select>
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Tick size
          <input
            type="text"
            name="tick_size"
            required
            placeholder="0.01"
            className="input w-28 font-mono"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Settlement currency
          <select name="settlement_currency" className="input" required>
            {currencies.map((code) => (
              <option key={code} value={code}>
                {code}
              </option>
            ))}
          </select>
        </label>
        {kind === "pair" ? (
          <label className="flex flex-col gap-1 text-xs text-dim">
            Base currency
            <select name="base_currency" className="input" required>
              {currencies.map((code) => (
                <option key={code} value={code}>
                  {code}
                </option>
              ))}
            </select>
          </label>
        ) : null}
        <label className="flex flex-col gap-1 text-xs text-dim">
          Lot size (optional)
          <input
            type="text"
            name="lot_size"
            placeholder="1"
            className="input w-24 font-mono"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Min price {kind === "scalar" ? "" : "(optional)"}
          <input
            type="text"
            name="min_price"
            placeholder={kind === "binary" ? "0" : ""}
            className="input w-24 font-mono"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Max price {kind === "scalar" ? "" : "(optional)"}
          <input
            type="text"
            name="max_price"
            placeholder={kind === "binary" ? "1" : ""}
            className="input w-24 font-mono"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Maker fee bps
          <input
            type="number"
            name="maker_fee_bps"
            placeholder="0"
            className="input w-28"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Taker fee bps
          <input
            type="number"
            name="taker_fee_bps"
            placeholder="0"
            className="input w-28"
          />
        </label>
        <SubmitButton label="Create market" pendingLabel="Creating..." />
      </form>
      <p className="mt-3 text-xs text-dim">
        Binary markets default to a 0 to 1 price range. Scalar markets need
        their own min and max price. Pair markets trade a base currency against
        the settlement currency and never resolve.
      </p>
      <FormNotice result={result} />
    </div>
  );
}

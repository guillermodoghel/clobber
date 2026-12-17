"use client";

import { useState } from "react";
import { useFormState } from "react-dom";
import { creditAccountAction } from "@/app/env-actions";
import type { ActionResult } from "@/lib/types";
import { FormNotice } from "./FormNotice";
import { SubmitButton } from "./SubmitButton";

// A manual credit against one account, through the documented credits endpoint.
export function CreditForm({
  envId,
  accountId,
  currencies,
}: {
  envId: string;
  accountId: string;
  currencies: string[];
}) {
  const [open, setOpen] = useState(false);
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    creditAccountAction,
    null,
  );

  if (currencies.length === 0) {
    return (
      <span className="text-xs text-dim">
        Add a currency before crediting.
      </span>
    );
  }

  if (!open) {
    return (
      <button
        type="button"
        className="btn px-3 py-1 text-xs"
        onClick={() => setOpen(true)}
      >
        Credit
      </button>
    );
  }

  return (
    <div className="w-full">
      <form action={formAction} className="flex flex-wrap items-end gap-2">
        <input type="hidden" name="envId" value={envId} />
        <input type="hidden" name="accountId" value={accountId} />
        <label className="flex flex-col gap-1 text-xs text-dim">
          Currency
          <select name="currency" className="input" required>
            {currencies.map((code) => (
              <option key={code} value={code}>
                {code}
              </option>
            ))}
          </select>
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Amount
          <input
            type="text"
            name="amount"
            required
            placeholder="1000.00"
            className="input w-32 font-mono"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Reason (optional)
          <input
            type="text"
            name="reason"
            maxLength={128}
            placeholder="sandbox top up"
            className="input w-48"
          />
        </label>
        <SubmitButton
          label="Credit"
          pendingLabel="Crediting..."
          className="btn btn-primary px-3 py-2 text-xs"
        />
        <button
          type="button"
          className="btn px-3 py-2 text-xs"
          onClick={() => setOpen(false)}
        >
          Close
        </button>
      </form>
      <FormNotice result={result} />
    </div>
  );
}

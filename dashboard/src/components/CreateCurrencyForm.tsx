"use client";

import { useFormState } from "react-dom";
import { createCurrencyAction } from "@/app/env-actions";
import type { ActionResult } from "@/lib/types";
import { FormNotice } from "./FormNotice";
import { SubmitButton } from "./SubmitButton";

export function CreateCurrencyForm({ envId }: { envId: string }) {
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    createCurrencyAction,
    null,
  );

  return (
    <div>
      <form action={formAction} className="flex flex-wrap items-end gap-3">
        <input type="hidden" name="envId" value={envId} />
        <label className="flex flex-col gap-1 text-xs text-dim">
          Code
          <input
            type="text"
            name="code"
            required
            maxLength={16}
            placeholder="USDC"
            className="input w-32 font-mono uppercase"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Scale
          <input
            type="number"
            name="scale"
            required
            min={0}
            max={8}
            defaultValue={2}
            className="input w-24"
          />
        </label>
        <label className="flex flex-col gap-1 text-xs text-dim">
          Name (optional)
          <input
            type="text"
            name="name"
            maxLength={128}
            placeholder="USD Coin"
            className="input w-56"
          />
        </label>
        <SubmitButton label="Add currency" pendingLabel="Adding..." />
      </form>
      <FormNotice result={result} />
    </div>
  );
}

"use client";

import { useFormState } from "react-dom";
import { createAccountAction } from "@/app/env-actions";
import type { ActionResult } from "@/lib/types";
import { FormNotice } from "./FormNotice";
import { SubmitButton } from "./SubmitButton";

// reference is the only field offered: display_name and metadata answer 501
// today, so asking for them would only earn a refusal.
export function CreateAccountForm({ envId }: { envId: string }) {
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    createAccountAction,
    null,
  );

  return (
    <div>
      <form action={formAction} className="flex flex-wrap items-end gap-3">
        <input type="hidden" name="envId" value={envId} />
        <label className="flex flex-col gap-1 text-xs text-dim">
          Reference
          <input
            type="text"
            name="reference"
            required
            maxLength={128}
            placeholder="user_alice"
            className="input w-64 font-mono"
          />
        </label>
        <SubmitButton label="Create account" pendingLabel="Creating..." />
      </form>
      <FormNotice result={result} />
    </div>
  );
}

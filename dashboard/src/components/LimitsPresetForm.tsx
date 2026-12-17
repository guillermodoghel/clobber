"use client";

import { useFormState } from "react-dom";
import { setEnvironmentLimitsAction } from "@/app/env-actions";
import { LIMIT_PRESETS, type LimitPreset } from "@/lib/limits";
import type { ActionResult } from "@/lib/types";
import { FormNotice } from "./FormNotice";
import { SubmitButton } from "./SubmitButton";

// What each preset actually applies, read off engine/limits.go through
// lib/limits.ts's mirror. These labels are the numbers a click really sets,
// which they were not between 2026-09-06 and 2026-09-14: the picker offered
// "Production (200 markets, 100,000 accounts, 50,000 open orders)" and the
// engine applied 1,000 / 250,000 / 500,000, and offered "Dedicated (no cap)"
// and the engine applied the Pro ceiling.
const PRESET_LABEL: Record<LimitPreset, string> = {
  sandbox: "Sandbox (20 markets, 1,000 accounts, 5,000 open orders)",
  basic: "Basic (1,000 markets, 250,000 accounts, 500,000 open orders)",
  pro: "Pro (8,000 markets, 2,000,000 accounts, 4,000,000 open orders)",
};

// The STAFF-ONLY preset picker on the environment overview: a radio group plus
// a submit button. The page renders it only for staff and the server action
// re-checks the staff flag (env-actions.ts carries why it is staff and not org
// admin); this component is neither gate.
export function LimitsPresetForm({
  envId,
  currentPreset,
}: {
  envId: string;
  currentPreset: LimitPreset | "custom";
}) {
  const [result, formAction] = useFormState<ActionResult | null, FormData>(
    setEnvironmentLimitsAction,
    null,
  );

  return (
    <form action={formAction} className="mt-4">
      <input type="hidden" name="envId" value={envId} />
      <fieldset className="flex flex-col gap-2">
        <legend className="text-xs text-dim">
          Preset, operator only{" "}
          {currentPreset === "custom"
            ? "(currently custom: these caps match no named preset)"
            : `(currently ${currentPreset})`}
        </legend>
        {LIMIT_PRESETS.map((preset) => (
          <label key={preset} className="flex items-center gap-2 text-sm">
            <input
              type="radio"
              name="preset"
              value={preset}
              defaultChecked={preset === currentPreset}
              className="accent-accent"
            />
            {PRESET_LABEL[preset]}
          </label>
        ))}
      </fieldset>
      <SubmitButton
        label="Set preset"
        pendingLabel="Setting preset..."
        className="btn btn-primary mt-3 px-3 py-2 text-xs"
      />
      <FormNotice result={result} />
    </form>
  );
}

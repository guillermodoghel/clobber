"use client";

// The per-row preset control on the operator's tenants table (CLO-281). The
// environment overview has the same three presets in a radio group; this is
// the table-cell shape of it, and the reason it exists there AND here is in
// admin-actions.ts: the overview can only serve environments in the operator's
// own org, and most tenants on a shared cell belong to somebody else.
//
// A select plus its own button, rather than a select that fires on change: a
// misclick in a list of tenants would otherwise re-plan the wrong one, and the
// numbers behind these three names differ by two orders of magnitude.

import { useState, useTransition } from "react";
import { adminSetTenantLimits } from "@/app/admin-actions";
import { LIMIT_PRESETS, type LimitPreset } from "@/lib/limits";

export function AdminLimitsPreset({
  tenant,
  current,
}: {
  tenant: string;
  current: LimitPreset | "custom";
}) {
  const [choice, setChoice] = useState<string>(
    current === "custom" ? "" : current,
  );
  const [pending, startTransition] = useTransition();
  const [message, setMessage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  return (
    <div className="mt-1">
      <div className="flex items-center gap-1">
        <select
          value={choice}
          disabled={pending}
          onChange={(e) => {
            setChoice(e.target.value);
            setMessage(null);
            setError(null);
          }}
          aria-label={`Preset for ${tenant}`}
          className="rounded border border-edge bg-transparent px-1 py-0.5 text-xs"
        >
          {current === "custom" ? <option value="">custom</option> : null}
          {LIMIT_PRESETS.map((preset) => (
            <option key={preset} value={preset}>
              {preset}
            </option>
          ))}
        </select>
        <button
          type="button"
          disabled={pending || choice === "" || choice === current}
          onClick={() =>
            startTransition(async () => {
              setMessage(null);
              setError(null);
              const res = await adminSetTenantLimits(tenant, choice);
              if (res.ok) setMessage(res.message);
              else setError(res.error);
            })
          }
          title="Apply this preset to the tenant's caps, whoever owns it."
          className="rounded border border-edge px-2 py-0.5 text-xs text-dim hover:text-fg disabled:opacity-40"
        >
          {pending ? "..." : "Set"}
        </button>
      </div>
      {message ? (
        <div className="mt-1 max-w-[18rem] text-xs text-dim">{message}</div>
      ) : null}
      {error ? (
        <div className="mt-1 max-w-[18rem] text-xs text-danger">{error}</div>
      ) : null}
    </div>
  );
}

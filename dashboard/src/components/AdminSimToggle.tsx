"use client";

// The operator's per-row bots switch on the admin tenants screen. Same
// optimistic flip as the owner's SimulateActivityToggle, sized for a table
// cell, and the same distinction in its wording: this is what was REQUESTED of
// the sim fleet, while the Cmd/s column two cells to the left is what the
// tenant is actually doing (CLO-109). A tenant animated from outside the fleet
// reads "off" here with a rate beside it, which is the demo tenant's normal.

import { useState, useTransition } from "react";
import { adminSetSimulateActivity } from "@/app/admin-actions";

export function AdminSimToggle({
  envId,
  enabled,
}: {
  envId: string;
  enabled: boolean;
}) {
  const [on, setOn] = useState(enabled);
  const [pending, startTransition] = useTransition();
  const [error, setError] = useState<string | null>(null);

  function flip() {
    const next = !on;
    setOn(next);
    setError(null);
    startTransition(async () => {
      const res = await adminSetSimulateActivity(envId, next);
      if (!res.ok) {
        setOn(!next);
        setError(res.error);
      }
    });
  }

  return (
    <div>
      <button
        type="button"
        onClick={flip}
        disabled={pending}
        aria-pressed={on}
        title={
          on
            ? "The fleet is asked to animate this environment; click to stop asking. What it is actually doing is the Cmd/s column."
            : "The fleet is not asked to animate this environment; click to ask. A rate in Cmd/s with this off means something outside the fleet is trading here."
        }
        className={
          on
            ? "rounded border border-accent px-2 py-0.5 text-xs text-accent"
            : "rounded border border-edge px-2 py-0.5 text-xs text-dim hover:text-fg"
        }
      >
        {on ? "on" : "off"}
      </button>
      {error ? <div className="mt-1 text-xs text-danger">{error}</div> : null}
    </div>
  );
}

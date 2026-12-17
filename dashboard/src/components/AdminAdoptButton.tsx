"use client";

import { useState, useTransition } from "react";
import { adoptTenant } from "@/app/admin-actions";

// The adopt control on the operator's tenants table (CLO-105): one button on
// every tenant the cell holds that no environment points at. Same shape as
// InviteCancelButton, and for the same reason: a table cell is the wrong place
// for a form, so the action takes what the row already knows.
//
// It arms before it fires. Adopting mints an admin key on a live tenant and
// writes a row into an org, and one of the candidates on sandbox-1 is the
// public demo's tenant, which lives outside the dashboard on purpose. A misclick
// should not be able to change that quietly.
export function AdminAdoptButton({ tenant }: { tenant: string }) {
  const [pending, startTransition] = useTransition();
  const [message, setMessage] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [armed, setArmed] = useState(false);

  return (
    <div>
      {armed ? (
        <span>
          <button
            type="button"
            disabled={pending}
            onClick={() =>
              startTransition(async () => {
                setError(null);
                setMessage(null);
                const res = await adoptTenant(tenant);
                if (res.ok) setMessage(res.message);
                else setError(res.error);
                setArmed(false);
              })
            }
            className="rounded border border-edge px-2 py-0.5 text-xs hover:text-fg"
          >
            {pending ? "..." : "Adopt, yes"}
          </button>
          <button
            type="button"
            disabled={pending}
            onClick={() => setArmed(false)}
            className="ml-2 text-xs text-dim hover:text-fg"
          >
            no
          </button>
        </span>
      ) : (
        <button
          type="button"
          onClick={() => {
            setMessage(null);
            setError(null);
            setArmed(true);
          }}
          className="rounded border border-edge px-2 py-0.5 text-xs text-dim hover:text-fg"
          title="Give this tenant an environment row in your org, so the management screens can serve it."
        >
          Adopt
        </button>
      )}
      {message ? <div className="mt-1 text-xs text-dim">{message}</div> : null}
      {error ? <div className="mt-1 text-xs text-danger">{error}</div> : null}
    </div>
  );
}

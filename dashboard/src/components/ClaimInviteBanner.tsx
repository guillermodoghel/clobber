"use client";

// The invite's landing: a banner on /dashboard for the invited login. Claiming
// provisions the environment into their org through the ordinary path, so the
// admin key is shown once, here, to its owner.

import { useState } from "react";
import { useFormState, useFormStatus } from "react-dom";
import { claimInvite } from "@/app/admin-actions";
import type { CreateEnvResult } from "@/lib/types";
import { KeySecret } from "./KeySecret";

export interface OpenInvite {
  id: number;
  env_name: string;
  note: string | null;
}

function ClaimButton() {
  const { pending } = useFormStatus();
  return (
    <button type="submit" className="btn btn-primary" disabled={pending}>
      {pending ? "Creating..." : "Create it"}
    </button>
  );
}

function OneInvite({ invite }: { invite: OpenInvite }) {
  const [result, formAction] = useFormState<CreateEnvResult | null, FormData>(
    claimInvite,
    null,
  );
  const [dismissed, setDismissed] = useState<CreateEnvResult | null>(null);

  const active = result !== dismissed ? result : null;
  const failure = active?.ok === false ? active : null;
  const success = active?.ok === true ? active : null;

  return (
    <div className="mt-2 flex flex-wrap items-center justify-between gap-3 rounded-md border border-accent/40 bg-accent/5 px-4 py-3">
      <div className="text-sm">
        You were invited to a sandbox environment named{" "}
        <span className="font-mono">{invite.env_name}</span>
        {invite.note ? <span className="text-dim"> ({invite.note})</span> : null}.
        Claiming it creates the environment in your org and shows you its admin
        key, once.
      </div>
      <form action={formAction}>
        <input type="hidden" name="inviteId" value={invite.id} />
        <ClaimButton />
      </form>

      {failure ? (
        <div className="w-full text-sm text-danger">{failure.error}</div>
      ) : null}

      {success ? (
        <div
          className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-fg/40 p-6"
          role="dialog"
          aria-modal="true"
        >
          <div className="panel w-full max-w-2xl p-6 shadow-float">
            <h2 className="text-lg font-semibold">
              Environment <span className="font-mono">{success.name}</span>{" "}
              created
            </h2>
            <p className="mt-1 font-mono text-xs text-dim">
              environment {success.envId}
            </p>
            {success.keyError ? (
              <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
                {success.keyError}
              </div>
            ) : null}
            {success.mgmtError ? (
              <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
                {success.mgmtError}
              </div>
            ) : null}
            {success.adminKey ? (
              <div className="mt-5">
                <h3 className="text-sm font-semibold">
                  Admin API key{" "}
                  <span className="font-mono text-xs text-dim">
                    ({success.adminKey.id})
                  </span>
                </h3>
                <div className="mt-2">
                  <KeySecret secret={success.adminKey.secret} />
                </div>
              </div>
            ) : null}
            <div className="mt-6 flex justify-end">
              <button
                type="button"
                className="btn"
                onClick={() => {
                  setDismissed(result);
                  // The env list behind this banner is stale until a reload;
                  // revalidatePath already ran, a refresh shows the new row.
                  window.location.reload();
                }}
              >
                I stored the key, close
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </div>
  );
}

export function ClaimInviteBanner({ invites }: { invites: OpenInvite[] }) {
  if (invites.length === 0) return null;
  return (
    <div>
      {invites.map((inv) => (
        <OneInvite key={inv.id} invite={inv} />
      ))}
    </div>
  );
}

"use client";

import { useState } from "react";
import { useFormState, useFormStatus } from "react-dom";
import { mintKey } from "@/app/actions";
import type { MintKeyResult } from "@/lib/types";
import { KeySecret } from "./KeySecret";

function SubmitButton() {
  const { pending } = useFormStatus();
  return (
    <button type="submit" className="btn btn-primary" disabled={pending}>
      {pending ? "Minting..." : "Mint key"}
    </button>
  );
}

// canMintAdmin hides the admin option for a signed-in developer: CLAUDE.md
// makes minting an admin-role key admin-only. This is a UI nicety only, not
// the gate; the mintKey server action re-checks the role itself, so an admin
// option removed here cannot be the only thing standing between a developer
// and an admin key.
export function MintKeyForm({
  envId,
  canMintAdmin,
}: {
  envId: string;
  canMintAdmin: boolean;
}) {
  const [result, formAction] = useFormState<MintKeyResult | null, FormData>(
    mintKey,
    null,
  );
  const [dismissed, setDismissed] = useState<MintKeyResult | null>(null);

  const active = result !== dismissed ? result : null;
  const success = active?.ok === true ? active : null;
  const failure = active?.ok === false ? active : null;

  return (
    <div>
      <form action={formAction} className="flex flex-wrap items-center gap-3">
        <input type="hidden" name="envId" value={envId} />
        <label className="text-sm text-dim" htmlFor="role">
          Role
        </label>
        <select id="role" name="role" className="input" defaultValue="trading">
          {canMintAdmin ? <option value="admin">admin</option> : null}
          <option value="trading">trading</option>
          <option value="read_only">read_only</option>
        </select>
        <SubmitButton />
      </form>

      {failure ? (
        <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {failure.error}
        </div>
      ) : null}

      {success ? (
        <div
          className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-fg/40 p-6"
          role="dialog"
          aria-modal="true"
        >
          <div className="panel w-full max-w-xl p-6 shadow-float">
            <h2 className="text-lg font-semibold">
              {success.key.role} key minted{" "}
              <span className="font-mono text-xs text-dim">
                ({success.key.id})
              </span>
            </h2>
            <div className="mt-4">
              <KeySecret secret={success.key.secret} />
            </div>
            <div className="mt-6 flex justify-end">
              <button
                type="button"
                className="btn"
                onClick={() => setDismissed(result)}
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

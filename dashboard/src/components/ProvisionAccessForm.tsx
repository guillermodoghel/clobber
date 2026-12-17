"use client";

// The alta form: a GitHub login, an environment name, an optional note. Two
// outcomes: the environment exists now and the admin key shows once (hand it
// over), or an invite waits for that login's first sign-in.

import { useState } from "react";
import { useFormState, useFormStatus } from "react-dom";
import { provisionAccess } from "@/app/admin-actions";
import type { ProvisionAccessResult } from "@/lib/types";
import { KeySecret } from "./KeySecret";

function SubmitButton() {
  const { pending } = useFormStatus();
  return (
    <button type="submit" className="btn btn-primary" disabled={pending}>
      {pending ? "Granting..." : "Grant access"}
    </button>
  );
}

export function ProvisionAccessForm() {
  const [result, formAction] = useFormState<ProvisionAccessResult | null, FormData>(
    provisionAccess,
    null,
  );
  const [dismissed, setDismissed] = useState<ProvisionAccessResult | null>(null);

  const active = result !== dismissed ? result : null;
  const failure = active?.ok === false ? active : null;
  const created = active?.ok === true && active.mode === "created" ? active : null;
  const invited = active?.ok === true && active.mode === "invited" ? active : null;

  return (
    <div>
      <form action={formAction} className="flex flex-wrap items-end gap-3">
        <label className="text-sm">
          <div className="text-xs text-dim">GitHub login</div>
          <input
            type="text"
            name="github_login"
            required
            maxLength={39}
            placeholder="octocat"
            className="input mt-1 w-44"
          />
        </label>
        <label className="text-sm">
          <div className="text-xs text-dim">Environment name</div>
          <input
            type="text"
            name="name"
            required
            maxLength={64}
            placeholder="their-sandbox"
            className="input mt-1 w-56"
          />
        </label>
        <label className="text-sm">
          <div className="text-xs text-dim">Note (who / why, optional)</div>
          <input
            type="text"
            name="note"
            maxLength={200}
            placeholder="acme pilot, 2026-08-18"
            className="input mt-1 w-64"
          />
        </label>
        <label className="text-sm">
          <div className="text-xs text-dim">Tier</div>
          <select name="tier" defaultValue="shared" className="input mt-1">
            <option value="shared">Shared</option>
            <option value="dedicated">Dedicated</option>
          </select>
        </label>
        <SubmitButton />
      </form>

      {failure ? (
        <div className="mt-3 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
          {failure.error}
        </div>
      ) : null}

      {invited ? (
        <div className="mt-3 rounded-md border border-edge px-3 py-2 text-sm">
          <span className="font-mono">{invited.login}</span> has not signed in
          yet, so the invite is recorded. When they sign in with GitHub, the
          dashboard offers them the environment{" "}
          <span className="font-mono">{invited.name}</span> and shows the admin
          key to them, once.
        </div>
      ) : null}

      {created ? (
        <div
          className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-fg/40 p-6"
          role="dialog"
          aria-modal="true"
        >
          <div className="panel w-full max-w-2xl p-6 shadow-float">
            <h2 className="text-lg font-semibold">
              Environment <span className="font-mono">{created.name}</span>{" "}
              created for <span className="font-mono">{created.login}</span>
            </h2>
            <p className="mt-1 text-sm text-dim">
              It lives in their org: they see it on their own dashboard from
              now on. The admin key below is shown to you once, to hand over.
            </p>

            {created.keyError ? (
              <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
                {created.keyError}
              </div>
            ) : null}
            {created.mgmtError ? (
              <div className="mt-5 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-sm text-danger">
                {created.mgmtError}
              </div>
            ) : null}

            {created.adminKey ? (
              <div className="mt-5">
                <h3 className="text-sm font-semibold">
                  Admin API key{" "}
                  <span className="font-mono text-xs text-dim">
                    ({created.adminKey.id})
                  </span>
                </h3>
                <div className="mt-2">
                  <KeySecret secret={created.adminKey.secret} />
                </div>
              </div>
            ) : null}

            <div className="mt-6 flex justify-end">
              <button
                type="button"
                className="btn"
                onClick={() => setDismissed(result)}
              >
                I handed the key over, close
              </button>
            </div>
          </div>
        </div>
      ) : null}
    </div>
  );
}

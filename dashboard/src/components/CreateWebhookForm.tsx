"use client";

import { useState } from "react";
import { useFormState } from "react-dom";
import { createWebhookAction } from "@/app/webhook-actions";
import { WEBHOOK_EVENTS, type CreateWebhookResult } from "@/lib/types";
import { CopyButton } from "./CopyButton";
import { SubmitButton } from "./SubmitButton";

// Registering an endpoint. The secret comes back exactly once, in the create response, and this
// is the only place it can ever be shown: the API derives it at delivery time and stores it
// nowhere, so there is no "show it again".
export function CreateWebhookForm({ envId }: { envId: string }) {
  const [result, formAction] = useFormState<CreateWebhookResult | null, FormData>(
    createWebhookAction,
    null,
  );
  const [dismissed, setDismissed] = useState<CreateWebhookResult | null>(null);

  const active = result !== dismissed ? result : null;
  const created = active?.ok === true ? active : null;
  const failed = active?.ok === false ? active : null;

  return (
    <div>
      <form action={formAction} className="flex flex-col gap-3">
        <input type="hidden" name="envId" value={envId} />
        <div className="flex flex-wrap items-end gap-3">
          <label className="flex flex-col gap-1 text-xs text-dim">
            Endpoint URL
            <input
              type="url"
              name="url"
              required
              placeholder="https://example.com/hooks/clobber"
              className="input w-96 font-mono text-xs"
            />
          </label>
          <label className="flex flex-col gap-1 text-xs text-dim">
            Description (optional)
            <input
              type="text"
              name="description"
              maxLength={128}
              placeholder="orders service"
              className="input w-56"
            />
          </label>
        </div>
        <fieldset className="flex flex-wrap gap-x-5 gap-y-2">
          <legend className="mb-1 text-xs text-dim">Events</legend>
          {WEBHOOK_EVENTS.map((event) => (
            <label key={event} className="flex items-center gap-2 text-xs">
              <input
                type="checkbox"
                name="events"
                value={event}
                defaultChecked={event === "order.filled"}
              />
              <span className="font-mono">{event}</span>
            </label>
          ))}
        </fieldset>
        <div>
          <SubmitButton label="Register endpoint" pendingLabel="Registering..." />
        </div>
      </form>

      {failed ? (
        <div className="mt-3 text-sm text-danger">{failed.error}</div>
      ) : null}

      {created ? (
        <div className="mt-4">
          <div className="rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-xs font-semibold text-danger">
            Shown once. This is the signing secret for {created.url}: store it
            now. It is never returned again, and rotating means registering a
            replacement and deleting this one.
          </div>
          <div className="mt-3 flex items-center gap-2">
            <code className="code-block flex-1 select-all break-all whitespace-pre-wrap">
              {created.secret}
            </code>
            <CopyButton text={created.secret} label="Copy secret" />
          </div>
          <button
            type="button"
            className="btn mt-3 px-3 py-1 text-xs"
            onClick={() => setDismissed(result)}
          >
            I have stored it
          </button>
        </div>
      ) : null}
    </div>
  );
}

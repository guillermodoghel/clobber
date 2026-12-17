"use client";

import { useState, useTransition } from "react";
import { deleteWebhookAction } from "@/app/webhook-actions";

// Deleting a registration stops its deliveries immediately, pending ones included, so it asks
// first. The confirmation is the same shape the key revoke uses.
export function DeleteWebhookButton({
  envId,
  webhookId,
}: {
  envId: string;
  webhookId: string;
}) {
  const [confirming, setConfirming] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [pending, startTransition] = useTransition();

  function remove() {
    setError(null);
    startTransition(async () => {
      const res = await deleteWebhookAction(envId, webhookId);
      if (!res.ok) {
        setError(res.error);
      }
      setConfirming(false);
    });
  }

  return (
    <span className="inline-flex flex-col items-end gap-1">
      {confirming ? (
        <span className="inline-flex items-center gap-2">
          <span className="text-xs text-dim">
            Delete this endpoint? Queued deliveries are cancelled.
          </span>
          <button
            type="button"
            className="btn btn-danger px-3 py-1 text-xs"
            onClick={remove}
            disabled={pending}
          >
            {pending ? "Deleting..." : "Yes, delete"}
          </button>
          <button
            type="button"
            className="btn px-3 py-1 text-xs"
            onClick={() => setConfirming(false)}
            disabled={pending}
          >
            Keep it
          </button>
        </span>
      ) : (
        <button
          type="button"
          className="btn btn-danger px-3 py-1 text-xs"
          onClick={() => setConfirming(true)}
        >
          Delete
        </button>
      )}
      {error ? <span className="text-xs text-danger">{error}</span> : null}
    </span>
  );
}

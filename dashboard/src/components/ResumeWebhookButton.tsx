"use client";

import { useState, useTransition } from "react";
import { resumeWebhookAction } from "@/app/webhook-actions";

// The way back from a suspension, for the person who has just fixed their server.
//
// The cell suspends an endpoint that spends a quarter of an hour refusing everything: it cancels
// the queue and stops queueing new events, and an hourly probe brings it back on its own. This
// button is that probe on demand, and it is worth having because the alternative is a developer
// watching a screen that says "suspended" with nothing to press.
export function ResumeWebhookButton({
  envId,
  webhookId,
}: {
  envId: string;
  webhookId: string;
}) {
  const [pending, startTransition] = useTransition();
  const [error, setError] = useState<string | null>(null);

  function resume() {
    setError(null);
    startTransition(async () => {
      const res = await resumeWebhookAction(envId, webhookId);
      if (!res.ok) setError(res.error);
    });
  }

  return (
    <span className="inline-flex flex-wrap items-center gap-2">
      <button
        type="button"
        className="btn px-3 py-1 text-xs"
        onClick={resume}
        disabled={pending}
      >
        {pending ? "Resuming..." : "Resume deliveries"}
      </button>
      {error ? <span className="text-[11px] text-danger">{error}</span> : null}
    </span>
  );
}

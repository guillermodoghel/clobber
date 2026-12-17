"use client";

import { useState, useTransition, type ReactNode } from "react";
import { rotateWebhookAction } from "@/app/webhook-actions";
import type { RotateWebhookResult } from "@/lib/types";
import { CopyButton } from "./CopyButton";
import { DeleteWebhookButton } from "./DeleteWebhookButton";

// One registration's header: its details, its two destructive actions, and the rotation dialog.
//
// The three live in one component because the dialog needs a full width row of its own. Nested
// inside the button column it squeezed the URL to a third of its width and stacked the event
// tags one per line, which is the kind of thing that made the old screen unreadable. As a
// sibling with basis-full inside the wrapping flex row, it claims its own line and leaves the
// header alone.
//
// Rotating a signing secret is a create followed by a delete, and the dialog says exactly that
// instead of pretending a secret was regenerated in place. It cannot be regenerated: it derives
// from the registration id (DECISIONS 2026-08-16), so a new secret means a new id, which is the
// procedure the contract already prescribes.
export function WebhookHeader({
  envId,
  webhookId,
  url,
  children,
}: {
  envId: string;
  webhookId: string;
  url: string;
  children: ReactNode;
}) {
  const [confirming, setConfirming] = useState(false);
  const [result, setResult] = useState<RotateWebhookResult | null>(null);
  const [pending, startTransition] = useTransition();

  function rotate() {
    startTransition(async () => {
      const res = await rotateWebhookAction(envId, webhookId);
      setResult(res);
      setConfirming(false);
    });
  }

  const rotated = result?.ok ? result : null;
  const refused = result && !result.ok ? result : null;

  return (
    <div className="flex flex-wrap items-start gap-4 p-4">
      <div className="min-w-0 flex-1">{children}</div>

      <div className="flex shrink-0 items-start gap-2">
        <button
          type="button"
          className="btn px-3 py-1 text-xs"
          onClick={() => setConfirming(true)}
          disabled={confirming || pending || rotated !== null}
        >
          Rotate secret
        </button>
        <DeleteWebhookButton envId={envId} webhookId={webhookId} />
      </div>

      {confirming || pending ? (
        <div className="w-full basis-full rounded-md border border-edge bg-ink p-3">
          <p className="text-xs text-dim">
            Rotating registers a replacement for{" "}
            <span className="font-mono text-fg">{url}</span> with the same
            events and description, shows you its new secret once, then deletes
            this one. <span className="text-fg">The endpoint id changes.</span>{" "}
            For a moment both are registered, so your handler may see one event
            twice: the duplicate carries the same{" "}
            <span className="font-mono">event.id</span>, which is what the docs
            already tell you to deduplicate on.
          </p>
          <div className="mt-3 flex items-center gap-2">
            <button
              type="button"
              className="btn btn-danger px-3 py-1 text-xs"
              onClick={rotate}
              disabled={pending}
            >
              {pending ? "Rotating..." : "Yes, rotate the secret"}
            </button>
            <button
              type="button"
              className="btn px-3 py-1 text-xs"
              onClick={() => setConfirming(false)}
              disabled={pending}
            >
              Cancel
            </button>
          </div>
        </div>
      ) : null}

      {rotated ? (
        <div className="w-full basis-full">
          <div className="rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-xs font-semibold text-danger">
            Shown once. This is the new signing secret for {rotated.url}: store
            it now and deploy it to your handler. It is never returned again.
          </div>
          <div className="mt-3 flex items-center gap-2">
            <code className="code-block flex-1 select-all break-all whitespace-pre-wrap">
              {rotated.secret}
            </code>
            <CopyButton text={rotated.secret} label="Copy secret" />
          </div>
          <p className="mt-2 text-xs text-dim">
            The endpoint is now registered as{" "}
            <span className="font-mono text-fg">{rotated.id}</span>. Deliveries
            already queued against{" "}
            <span className="font-mono">{rotated.oldId}</span> were signed with
            the old secret, so keep verifying against both until the queue
            drains.
          </p>
          {!rotated.oldDeleted ? (
            <div className="mt-2 rounded-md border border-danger/40 bg-danger/10 px-3 py-2 text-xs text-danger">
              The new endpoint is live, but the old registration{" "}
              <span className="font-mono">{rotated.oldId}</span> could not be
              deleted: {rotated.deleteError}. Both are receiving right now, so
              your handler gets every event twice until you delete it by hand.
              The duplicates carry the same event id.
            </div>
          ) : null}
          <button
            type="button"
            className="btn mt-3 px-3 py-1 text-xs"
            onClick={() => setResult(null)}
          >
            I have stored it
          </button>
        </div>
      ) : null}

      {refused ? (
        <div className="w-full basis-full text-xs text-danger">
          {refused.error}
        </div>
      ) : null}
    </div>
  );
}

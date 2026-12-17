import { notFound } from "next/navigation";
import {
  describeApiError,
  listWebhookDeliveries,
  listWebhooks,
  type Webhook,
} from "@/lib/api";
import type { WebhookDeliveryView } from "@/lib/types";
import { loadEnvironment, managementKey } from "@/lib/environments";
import { CreateWebhookForm } from "@/components/CreateWebhookForm";
import { ManagementKeyNotice } from "@/components/ManagementKeyNotice";
import { WebhookDeliveries } from "@/components/WebhookDeliveries";
import { WebhookHeader } from "@/components/WebhookHeader";
import { ResumeWebhookButton } from "@/components/ResumeWebhookButton";

export const dynamic = "force-dynamic";

// The registration limit the engine enforces (engine/webhooks.go). Saying it here means a
// customer meets the number before the API refuses them.
const MAX_WEBHOOKS = 20;

// The first page of deliveries rendered per registration. The panel walks the rest on demand
// with the cursor the API hands back.
const DELIVERY_PAGE = 10;

function when(iso: string | undefined): string {
  if (!iso) return "-";
  return new Date(iso).toLocaleString("en-US");
}

type DeliveryPage = {
  rows: WebhookDeliveryView[];
  cursor?: string;
  error?: string;
};

export default async function WebhooksPage({
  params,
}: {
  params: { id: string };
}) {
  const found = await loadEnvironment(params.id);
  if (!found.ok) {
    if (found.notFound) notFound();
    return <div className="panel p-6 text-sm text-dim">{found.error}</div>;
  }
  const env = found.env;

  const key = managementKey(env);
  if (!key.ok) {
    return <ManagementKeyNotice error={key.missing ? undefined : key.error} />;
  }

  let hooks: Webhook[] | null = null;
  let error: string | null = null;
  let notImplemented = false;
  try {
    hooks = (await listWebhooks(key.secret)).data;
  } catch (err) {
    error = describeApiError(err);
    // A cell without a webhook root answers the documented 501 for this whole surface. That is
    // a configuration fact, not a failure, and the screen says which one it is.
    notImplemented = error.includes("not_implemented") || error.includes("501");
  }

  // The most recent attempts per registration, which is the answer to "it never arrived". One
  // request per registration, all in flight together: a tenant at the cap would otherwise pay
  // twenty round trips in series before the page paints.
  const pages = new Map<string, DeliveryPage>();
  await Promise.all(
    (hooks ?? []).map(async (hook) => {
      try {
        const page = await listWebhookDeliveries(key.secret, hook.id, {
          limit: DELIVERY_PAGE,
        });
        pages.set(hook.id, { rows: page.data, cursor: page.next_cursor });
      } catch (err) {
        pages.set(hook.id, { rows: [], error: describeApiError(err) });
      }
    }),
  );

  return (
    <section>
      <h2 className="text-base font-semibold">Webhooks</h2>
      <p className="mt-1 text-sm text-dim">
        Your endpoints for this environment. Deliveries are at-least-once and
        retried on any non-2xx with exponential backoff for 24 hours, so make
        your handler idempotent on the event id. Up to {MAX_WEBHOOKS}{" "}
        registrations.
      </p>

      {notImplemented ? (
        <div className="panel mt-4 p-5 text-sm text-dim">
          This environment&apos;s cell runs without a webhook root, so the
          webhook surface answers the documented 501. Nothing is broken and
          nothing is queued; the endpoints appear once the cell carries one.
        </div>
      ) : (
        <div className="mt-4">
          <CreateWebhookForm envId={env.id} />
        </div>
      )}

      {error && !notImplemented ? (
        <div className="panel mt-6 p-5 text-sm text-danger">
          Webhooks could not be listed: {error}
        </div>
      ) : hooks && hooks.length === 0 ? (
        <div className="panel mt-6 p-5 text-sm text-dim">
          No endpoints registered. Add one above.
        </div>
      ) : hooks ? (
        <div className="mt-6 flex flex-col gap-4">
          {hooks.map((hook) => {
            const page = pages.get(hook.id) ?? { rows: [] };
            return (
              <div key={hook.id} className="panel">
                <WebhookHeader
                  envId={env.id}
                  webhookId={hook.id}
                  url={hook.url}
                >
                  <div className="font-mono text-xs break-all text-fg">
                    {hook.url}
                  </div>
                  <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-dim">
                    <span className="font-mono">{hook.id}</span>
                    <span>registered {when(hook.created_at)}</span>
                    {hook.description ? <span>{hook.description}</span> : null}
                  </div>
                  <div className="mt-2 flex flex-wrap gap-1">
                    {hook.events.map((event) => (
                      <span
                        key={event}
                        className="rounded border border-edge bg-ink px-2 py-0.5 font-mono text-[11px] text-dim"
                      >
                        {event}
                      </span>
                    ))}
                  </div>
                </WebhookHeader>

                {hook.status === "suspended" ? (
                  <div className="border-t border-edge bg-danger/10 px-4 py-3">
                    <p className="text-xs text-danger">
                      <span className="font-semibold">
                        Suspended {when(hook.suspended_at)}
                      </span>
                      {hook.suspended_reason ? `: ${hook.suspended_reason}.` : "."}{" "}
                      Nothing is being queued for this endpoint, and{" "}
                      {(hook.dropped_events ?? 0).toLocaleString("en-US")} events
                      have been dropped rather than delivered. One event an hour
                      is still sent as a probe, and the first success resumes it
                      on its own.
                    </p>
                    <div className="mt-2">
                      <ResumeWebhookButton envId={env.id} webhookId={hook.id} />
                    </div>
                  </div>
                ) : hook.dropped_events ? (
                  <div className="border-t border-edge px-4 py-2 text-[11px] text-dim">
                    {hook.dropped_events.toLocaleString("en-US")} events were
                    dropped while this endpoint was suspended. They are not
                    replayed; the orders, fills and ledger endpoints are the way
                    to reconcile them.
                  </div>
                ) : null}

                <WebhookDeliveries
                  envId={env.id}
                  webhookId={hook.id}
                  initial={page.rows}
                  initialCursor={page.cursor}
                  error={page.error}
                />
              </div>
            );
          })}
        </div>
      ) : null}
    </section>
  );
}

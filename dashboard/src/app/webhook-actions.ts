"use server";

import { revalidatePath } from "next/cache";
import {
  createWebhook,
  deleteWebhook,
  describeApiError,
  getWebhookDelivery,
  listWebhookDeliveries,
  listWebhooks,
  resumeWebhook,
  retryWebhookDelivery,
} from "@/lib/api";
import {
  loadEnvironment,
  requireManagementKey,
  type EnvironmentRow,
} from "@/lib/environments";
import { auth } from "@/auth";
import { db } from "@/lib/db";
import { requireRole } from "@/lib/members";
import { orgOf } from "@/lib/provision";
import {
  WEBHOOK_EVENTS,
  type ActionResult,
  type CreateWebhookResult,
  type DeliveryPageResult,
  type RetryDeliveryResult,
  type RotateWebhookResult,
} from "@/lib/types";

// The webhook screen's actions. Same rule as every other management action in this dashboard:
// they call the PUBLIC documented API with the environment's stored management key, server side,
// so the key never crosses to the client and an API refusal comes back with the code, message,
// param and request id the API wrote. Nothing here reaches into a cell or the engine.
//
// Its own file rather than another entry in env-actions.ts, which is long enough that two
// sessions editing it collide.

type EnvKey =
  | { ok: true; env: EnvironmentRow; secret: string }
  | { ok: false; error: string };

async function envKey(envId: string): Promise<EnvKey> {
  const found = await loadEnvironment(envId);
  if (!found.ok) {
    if (found.notFound) return { ok: false, error: "Unknown environment." };
    return { ok: false, error: found.error };
  }
  const key = requireManagementKey(found.env);
  if (!key.ok) {
    return { ok: false, error: key.error ?? "Management key unavailable." };
  }
  return { ok: true, env: found.env, secret: key.secret };
}

function field(formData: FormData, name: string): string {
  const value = formData.get(name);
  return typeof value === "string" ? value.trim() : "";
}

export async function createWebhookAction(
  _prev: CreateWebhookResult | null,
  formData: FormData,
): Promise<CreateWebhookResult> {
  const envId = field(formData, "envId");
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  const url = field(formData, "url");
  if (!url) return { ok: false, error: "Give the endpoint a URL." };
  if (!url.startsWith("https://")) {
    return {
      ok: false,
      error: "The endpoint must be https: the API refuses anything else.",
    };
  }

  const events = formData
    .getAll("events")
    .filter((v): v is string => typeof v === "string")
    .filter((v) => (WEBHOOK_EVENTS as readonly string[]).includes(v));
  if (events.length === 0) {
    return { ok: false, error: "Pick at least one event to receive." };
  }

  const description = field(formData, "description");
  try {
    const hook = await createWebhook(key.secret, {
      url,
      events,
      description: description || undefined,
    });
    revalidatePath(`/dashboard/env/${envId}/webhooks`);
    // The secret exists exactly once, in this response. Handing it back to the form is the only
    // moment it can be shown; the dashboard stores nothing.
    return { ok: true, id: hook.id, url: hook.url, secret: hook.secret ?? "" };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

export async function deleteWebhookAction(
  envId: string,
  webhookId: string,
): Promise<ActionResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  // Deleting stops deliveries for everyone using that endpoint, so it takes the same role gate
  // the other destructive management actions take.
  const who = await orgOf(await auth());
  if (!who.ok) return { ok: false, error: who.error };
  try {
    const sql = await db();
    const gate = await requireRole(sql, who.userId, who.orgId, "admin");
    if (!gate.ok) return { ok: false, error: gate.error };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Checking your role failed: ${detail}` };
  }

  try {
    await deleteWebhook(key.secret, webhookId);
    revalidatePath(`/dashboard/env/${envId}/webhooks`);
    return {
      ok: true,
      message: `Endpoint ${webhookId} deleted. Pending deliveries are cancelled on the next dispatcher pass.`,
    };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

// How many deliveries one page of the panel shows. The API caps limit itself; this is the
// screen's own appetite, small enough that the first paint of a busy endpoint stays cheap and
// the walk continues on demand.
const DELIVERY_PAGE = 10;

// One page of a registration's deliveries. Read only: it takes no role gate beyond the
// management key the environment already holds, the same as the server component's first page.
export async function loadDeliveriesAction(
  envId: string,
  webhookId: string,
  opts: { status?: string; cursor?: string } = {},
): Promise<DeliveryPageResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  try {
    const page = await listWebhookDeliveries(key.secret, webhookId, {
      limit: DELIVERY_PAGE,
      status: opts.status || undefined,
      cursor: opts.cursor || undefined,
    });
    return { ok: true, data: page.data, nextCursor: page.next_cursor };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

// Putting a suspended endpoint back in service. Same gate as the resend: the management key,
// and no role check beyond it. Suspension is the cell protecting itself from a dead endpoint,
// and the developer who just fixed that endpoint is exactly who should be able to say so.
export async function resumeWebhookAction(
  envId: string,
  webhookId: string,
): Promise<ActionResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  try {
    const hook = await resumeWebhook(key.secret, webhookId);
    revalidatePath(`/dashboard/env/${envId}/webhooks`);
    return {
      ok: true,
      message: `Endpoint ${hook.id} is live again. Events dropped while it was suspended are not replayed.`,
    };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

// Sending one delivery again. No role gate beyond the environment's management key, unlike the
// delete and the rotation: those break every handler pointed at that endpoint, while this one
// re-sends an event the endpoint already had to be idempotent about. A developer chasing a
// missed event is exactly who needs it.
export async function retryDeliveryAction(
  envId: string,
  webhookId: string,
  event: string,
): Promise<RetryDeliveryResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  try {
    const delivery = await retryWebhookDelivery(key.secret, webhookId, event);
    return { ok: true, delivery };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

// One delivery, read back. The panel calls this on a timer after a resend: the API queues the
// row due now and the dispatcher ticks every couple of seconds, so the answer to "what happened"
// exists shortly after the click, and until this action there was no way to go and get it.
export async function loadDeliveryAction(
  envId: string,
  webhookId: string,
  event: string,
): Promise<RetryDeliveryResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };
  try {
    const delivery = await getWebhookDelivery(key.secret, webhookId, event);
    return { ok: true, delivery };
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
}

// Rotating a signing secret.
//
// The secret is not a stored value that could be replaced in place: it derives as
// HMAC(region root, tenant/webhook id) and is never written down (DECISIONS 2026-08-16). The
// same id always yields the same secret, so the only rotation that exists is a new id, which is
// exactly the procedure the contract prescribes: create the replacement first, then delete the
// old one.
//
// The order matters and is not an implementation detail. Create first: if it fails, nothing was
// destroyed and the endpoint keeps receiving on its current secret. Delete second: if THAT
// fails, the rotation still succeeded, because the new secret is already live and already in
// this response. Reporting that case as a failure would make the caller discard a secret they
// now need, so it comes back ok with oldDeleted false and the old id named.
export async function rotateWebhookAction(
  envId: string,
  webhookId: string,
): Promise<RotateWebhookResult> {
  const key = await envKey(envId);
  if (!key.ok) return { ok: false, error: key.error };

  // Rotation invalidates the secret every handler for this endpoint is verifying with, so it
  // takes the same admin gate the delete takes.
  const who = await orgOf(await auth());
  if (!who.ok) return { ok: false, error: who.error };
  try {
    const sql = await db();
    const gate = await requireRole(sql, who.userId, who.orgId, "admin");
    if (!gate.ok) return { ok: false, error: gate.error };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: `Checking your role failed: ${detail}` };
  }

  // The replacement copies the original's configuration, so it has to be read first. The
  // listing is the only read the public API offers for a single registration.
  let current;
  try {
    const hooks = await listWebhooks(key.secret);
    current = hooks.data.find((h) => h.id === webhookId);
  } catch (err) {
    return { ok: false, error: describeApiError(err) };
  }
  if (!current) {
    return {
      ok: false,
      error: `Endpoint ${webhookId} is not registered in this environment.`,
    };
  }

  let replacement;
  try {
    replacement = await createWebhook(key.secret, {
      url: current.url,
      events: current.events,
      description: current.description || undefined,
    });
  } catch (err) {
    // Nothing was destroyed. The most likely refusal here is the registration cap, and the API
    // names the cap in its own message, so it goes through untouched.
    return {
      ok: false,
      error: `${describeApiError(err)} Nothing was rotated: ${webhookId} is untouched and still receiving.`,
    };
  }

  let oldDeleted = true;
  let deleteError: string | undefined;
  try {
    await deleteWebhook(key.secret, webhookId);
  } catch (err) {
    oldDeleted = false;
    deleteError = describeApiError(err);
  }

  revalidatePath(`/dashboard/env/${envId}/webhooks`);
  return {
    ok: true,
    id: replacement.id,
    url: replacement.url,
    secret: replacement.secret ?? "",
    oldId: webhookId,
    oldDeleted,
    deleteError,
  };
}

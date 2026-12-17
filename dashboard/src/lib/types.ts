// Shared result types for server actions. Kept out of the "use server" files,
// which may only export async functions.

export interface MintedKey {
  id: string;
  secret: string;
  role: string;
}

export type CreateEnvResult =
  | {
      ok: true;
      envId: string;
      name: string;
      adminKey: MintedKey | null;
      // Set when the key exists on the cell but recording its metadata in the
      // dashboard database failed: the secret is still shown once as usual.
      keyError?: string;
      // Set when the dashboard's own management key could not be minted or
      // stored: the environment works for API calls, but the management screens
      // in this dashboard cannot serve it.
      mgmtError?: string;
    }
  | { ok: false; error: string };

// The end of the sign-up flow (CLO-256). There is no "created: false" arm: an
// org that already holds an environment is redirected to the console from the
// action, because a screen with no key on it has nothing to say.
export type WelcomeResult =
  | {
      ok: true;
      created: true;
      envId: string;
      name: string;
      adminKey: MintedKey | null;
      mgmtError?: string;
    }
  // code is set only where the form has to say something different: a refusal
  // for the terms saved no answers and left no sandbox, so the "your answers
  // are saved, create it from the console" hint would be a lie (CLO-260).
  | { ok: false; error: string; code?: "terms_not_accepted" };

// What the "Go live" form knows after it posts (CLO-262). The email comes back
// so the confirmation can say where the answer is going, which is the one
// thing somebody double checks after asking for a call.
export type GoLiveResult =
  | { ok: true; email: string }
  | { ok: false; error: string };

export type MintKeyResult =
  | { ok: true; key: MintedKey }
  | { ok: false; error: string };

export interface RevokeResult {
  ok: boolean;
  error?: string;
}

// The result shape every management action shares: a plain sentence on success,
// the API's own code and message on failure.
export type ActionResult =
  | { ok: true; message: string }
  | { ok: false; error: string };

// A registered webhook's result: the secret exists exactly once, in the create response, and
// this is the only place it can be shown.
export type CreateWebhookResult =
  | { ok: true; id: string; url: string; secret: string }
  | { ok: false; error: string };

// Rotating a signing secret is a create followed by a delete, because the secret derives from
// the registration id and cannot change under it. Both halves are reported: a delete that fails
// after a successful create must never look like a failed rotation, or the caller throws away a
// secret that is already live.
export type RotateWebhookResult =
  | {
      ok: true;
      id: string;
      url: string;
      secret: string;
      oldId: string;
      oldDeleted: boolean;
      deleteError?: string;
    }
  | { ok: false; error: string };

// One page of a registration's deliveries, as the filters and the cursor walk hand it back.
export type DeliveryPageResult =
  | { ok: true; data: WebhookDeliveryView[]; nextCursor?: string }
  | { ok: false; error: string };

// The delivery fields the screen renders. A structural copy of the API's WebhookDelivery, kept
// here so a client component can hold one without importing the server-only API client.
export type WebhookDeliveryView = {
  event: string;
  type: string;
  status: string;
  attempts: number;
  created_at: string;
  next_attempt?: string;
  delivered_at?: string;
  last_status?: number | null;
  last_duration_ms?: number | null;
  last_error?: string;
  last_body?: string;
};

// One hand retry: the row as the API handed it back, so the panel can repaint that line
// without walking the whole page again.
export type RetryDeliveryResult =
  | { ok: true; delivery: WebhookDeliveryView }
  | { ok: false; error: string };

// The four states the contract names for a delivery.
export const DELIVERY_STATUSES = [
  "pending",
  "delivered",
  "failed",
  "cancelled",
] as const;

// The operator's access grant: either the environment exists now (the user had
// signed in before, the admin key is handed to the operator once) or an invite
// waits for the login's first sign-in (the key is then shown to its owner).
export type ProvisionAccessResult =
  | {
      ok: true;
      mode: "created";
      login: string;
      envId: string;
      name: string;
      adminKey: MintedKey | null;
      keyError?: string;
      mgmtError?: string;
    }
  | { ok: true; mode: "invited"; login: string; name: string }
  | { ok: false; error: string };

// The migrate-environment form's result: the new migration's id and the state it landed in
// ("succeeded", "failed" or "scheduled", per controlplane/migrate.go), or a validation/API
// failure (including a confirmation mismatch, caught before the control plane is ever called).
export type StartMigrationResult =
  | { ok: true; migrationId: string; state: string; detail: string }
  | { ok: false; error: string };

export const API_BASE_URL = "https://api-sandbox.clobberhq.com";
export const FEED_BASE_URL = "wss://feed-sandbox.clobberhq.com";
export const DOCS_URL = "https://docs.clobberhq.com";

// The six webhook event types the contract publishes. They live here rather than in lib/api.ts
// because the registration form is a client component and api.ts is server-only: a list of
// strings the form renders must be importable from both sides.
export const WEBHOOK_EVENTS = [
  "market.opened",
  "market.halted",
  "market.resolved",
  "market.settled",
  "order.filled",
  "account.balance_changed",
] as const;

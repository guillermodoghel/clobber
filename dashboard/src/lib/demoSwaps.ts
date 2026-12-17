import "server-only";
import { db } from "./db";
import type { DemoSession } from "./demo";
import {
  DIRECTIONS,
  SWAP_ID_PATTERN,
  TERMINAL_STATES,
  type StoredSwap,
  type SwapDirection,
  type SwapStatus,
} from "./solada";

// The demo's swap history: the corridor swaps one identity started, recorded
// from the browser's own creation answer (soladad keeps no per-visitor list
// and a swap has no owner there), refreshed against the daemon on every read
// until they reach a terminal state, which is then cached so a finished swap
// never costs the daemon another call.

const STATUS_TIMEOUT_MS = 5000;
const MAX_SWAPS = 20;
const MAX_ADDRESS = 256;

// unknown is our own state: the daemon does not know the id (a different
// daemon, or one that forgot it). Final, so it is never asked again.
const UNKNOWN = "unknown";

function isFinal(state: string | null): boolean {
  return state !== null && (TERMINAL_STATES.has(state) || state === UNKNOWN);
}

export interface DemoSwap {
  swap_id: string;
  direction: SwapDirection;
  to_address: string;
  deposit_address: string;
  deposit_chain: string;
  expires_at: string;
  created_at: string;
  // The last state read, cached or fresh; null when never read.
  state: string | null;
  // The daemon's full answer from this read; null when it was not asked
  // (final state) or did not answer.
  status: SwapStatus | null;
  // What the corridor panel needs to follow this swap again.
  stored: StoredSwap;
}

// parseStoredSwap admits what the corridor panel posts, bounded field by
// field, or null. The daemon's answer is stored whole but only these fields
// are trusted enough to name in a query.
export function parseStoredSwap(body: unknown): StoredSwap | null {
  if (!body || typeof body !== "object") return null;
  const { direction, toAddress, swap } = body as Record<string, unknown>;
  if (typeof direction !== "string" || !(direction in DIRECTIONS)) return null;
  if (typeof toAddress !== "string" || toAddress.length > MAX_ADDRESS) return null;
  if (!swap || typeof swap !== "object") return null;
  const s = swap as Record<string, unknown>;
  if (typeof s.swap_id !== "string" || !SWAP_ID_PATTERN.test(s.swap_id)) return null;
  if (typeof s.deposit_address !== "string" || s.deposit_address.length > MAX_ADDRESS) {
    return null;
  }
  return {
    direction: direction as SwapDirection,
    toAddress,
    swap: swap as StoredSwap["swap"],
  };
}

export async function recordSwap(
  session: DemoSession,
  stored: StoredSwap,
): Promise<void> {
  const sql = await db();
  await sql`
    insert into demo_swaps (swap_id, session_id, direction, to_address, created)
    values (
      ${stored.swap.swap_id}, ${session.id}, ${stored.direction},
      ${stored.toAddress}, ${JSON.stringify(stored.swap)}::jsonb
    )
    on conflict do nothing
  `;
}

// corridorConfigured says whether this deployment can ask the daemon at all.
export function corridorConfigured(): boolean {
  return Boolean(process.env.SOLADA_URL);
}

async function fetchStatus(
  swapId: string,
): Promise<{ status: SwapStatus | null; state: string | null }> {
  const base = process.env.SOLADA_URL;
  if (!base) return { status: null, state: null };
  try {
    const res = await fetch(
      `${base.replace(/\/+$/, "")}/swaps/${encodeURIComponent(swapId)}`,
      {
        headers: { Accept: "application/json" },
        cache: "no-store",
        signal: AbortSignal.timeout(STATUS_TIMEOUT_MS),
      },
    );
    if (res.status === 404) return { status: null, state: UNKNOWN };
    if (!res.ok) return { status: null, state: null };
    const body = (await res.json()) as SwapStatus;
    return typeof body?.state === "string"
      ? { status: body, state: body.state }
      : { status: null, state: null };
  } catch {
    return { status: null, state: null };
  }
}

export async function listSwaps(session: DemoSession): Promise<DemoSwap[]> {
  const sql = await db();
  const rows = await sql<
    {
      swap_id: string;
      direction: string;
      to_address: string;
      created: StoredSwap["swap"];
      state: string | null;
      created_at: Date;
    }[]
  >`
    select swap_id, direction, to_address, created, state, created_at
    from demo_swaps
    where session_id = ${session.id}
    order by created_at desc
    limit ${MAX_SWAPS}
  `;

  return Promise.all(
    rows.map(async (row) => {
      let state = row.state;
      let status: SwapStatus | null = null;
      if (!isFinal(state)) {
        const fresh = await fetchStatus(row.swap_id);
        status = fresh.status;
        if (fresh.state && fresh.state !== state) {
          state = fresh.state;
          await sql`
            update demo_swaps set state = ${state} where swap_id = ${row.swap_id}
          `;
        }
      }
      return {
        swap_id: row.swap_id,
        direction: row.direction as SwapDirection,
        to_address: row.to_address,
        deposit_address: row.created.deposit_address,
        deposit_chain: row.created.deposit_chain,
        expires_at: row.created.expires_at,
        created_at: row.created_at.toISOString(),
        state,
        status,
        stored: {
          direction: row.direction as SwapDirection,
          toAddress: row.to_address,
          swap: row.created,
        },
      };
    }),
  );
}

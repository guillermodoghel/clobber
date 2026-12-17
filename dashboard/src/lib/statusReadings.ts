// How the status page reads a probe's answer, with no IO in it.
//
// Kept apart from status.ts (which carries the "server-only" guard, and does the fetching) so
// statusReadings.test.ts can drive it, the same arrangement cp-client.ts and commandMix.ts use.
// That separation is not decoration: on 2026-09-07 the page published the REST API, the feed and
// the matching engine as Down for as long as nobody looked, while the cell was answering every
// request correctly and sequencing six hundred thousand commands a day. Nothing tested the
// interpretation, because the interpretation was welded to the fetch.

export type SurfaceState = "operational" | "degraded" | "down" | "unknown";

export interface Reading {
  state: SurfaceState;
  detail: string;
  ms: number | null;
}

export const up = (detail: string, ms: number | null): Reading => ({ state: "operational", detail, ms });
export const down = (detail: string, ms: number | null): Reading => ({ state: "down", detail, ms });
export const degraded = (detail: string, ms: number | null = null): Reading => ({
  state: "degraded",
  detail,
  ms,
});
export const unknown = (detail: string): Reading => ({ state: "unknown", detail, ms: null });

// There is deliberately no engine reading here. The engine had a row until 2026-09-07, read out
// of whatever answered /healthz, and the public hostname is the router: the cell's own engine and
// journal booleans are not on the public surface at all, so the row could only ever have said
// "no reading". A probe that cannot run is not a system, and the engine's evidence on that page is
// its own measurements, which are live and labelled with their window. See CLO-203.

export function describe(status: number | null, body: string): string {
  return status === null ? `nothing (${body.slice(0, 80)})` : String(status);
}

// Two different services answer /healthz on the public hostname, and which one you get is
// architecture rather than luck. api-sandbox.clobberhq.com is the ROUTER, and the router serves
// /healthz itself, ahead of the proxy (router/assembly.go, newMux). So the body is the router's
// own health: the table version it is serving, how many cells are in it, how many are migrating.
// The cell's health, the one carrying the engine and journal booleans, sits behind that door and
// is not on the public surface at all.
//
// Until 2026-09-07 this check read `status` and required "ok", which is the CELL's shape. The
// router's body has no `status` field, so the comparison was `undefined !== "ok"` and three rows
// went red. Both shapes are recognised now, and an unrecognised one says so rather than guessing.
export interface CellHealth {
  status?: string;
  engine?: boolean;
  journal?: boolean;
  uptime_s?: number;
}

export interface RouterHealth {
  version?: number;
  cell_count?: number;
  migrating?: number;
  consecutive_failures?: number;
}

export type Health =
  | { kind: "cell"; cell: CellHealth }
  | { kind: "router"; router: RouterHealth };

// A reading of null means "nothing wrong so far, carry on to the next check".
export function readHealth(
  status: number | null,
  body: string,
  ms: number,
): { reading: Reading | null; health: Health | null } {
  if (status !== 200) {
    return { reading: down(`The health endpoint answered ${describe(status, body)}.`, ms), health: null };
  }
  let parsed: CellHealth & RouterHealth;
  try {
    parsed = JSON.parse(body) as CellHealth & RouterHealth;
  } catch {
    return { reading: down("The health endpoint answered something that is not JSON.", ms), health: null };
  }

  if (typeof parsed.status === "string") {
    // The cell answering directly, which is what a probe inside the cell's network sees.
    const health: Health = { kind: "cell", cell: parsed };
    if (parsed.status !== "ok") {
      return { reading: down(`The cell reports status ${JSON.stringify(parsed.status)}.`, ms), health };
    }
    return { reading: null, health };
  }

  if (typeof parsed.cell_count === "number") {
    // The router. A table with no cells in it routes nothing, and that is the one condition
    // here worth failing on: everything else the router says is a table it is happily serving.
    const health: Health = { kind: "router", router: parsed };
    if (parsed.cell_count < 1) {
      return { reading: down("The router is serving a routing table with no cells in it.", ms), health };
    }
    return { reading: null, health };
  }

  return {
    reading: down("The health endpoint answered JSON this check does not recognise.", ms),
    health: null,
  };
}

function errorCode(body: string): unknown {
  try {
    return (JSON.parse(body) as { error?: { code?: unknown } })?.error?.code;
  } catch {
    return undefined;
  }
}

// An unauthenticated read is the check that matters: it exercises routing, the auth path and the
// error catalog in one request, and unlike a health endpoint it is the surface customers use.
export function readUnauthenticated(status: number | null, body: string, ms: number): Reading | null {
  if (status !== 401) {
    return down(`An unauthenticated request answered ${describe(status, body)}, not 401.`, ms);
  }
  const code = errorCode(body);
  if (code !== "invalid_api_key") {
    return down(`An unauthenticated request answered 401 with code ${JSON.stringify(code)}.`, ms);
  }
  return null;
}

// The feed is a WebSocket endpoint, so a plain GET is meant to be refused, and there are two
// correct refusals depending on who answers. The cell's feed answers 426, the upgrade complaint.
// The public hostname is the router, and the router has to read the key before it can pick a cell
// to proxy to, so it refuses an unauthenticated handshake with 401 and the documented
// invalid_api_key. That is the auth path working, and it exercises more than a 426 does.
//
// A 401 carrying some other code is a real failure: the refusal is no longer the documented one.
export function readFeed(status: number | null, body: string, ms: number): Reading {
  if (status === 426) return up("Answers the WebSocket handshake.", ms);
  if (status === 401) {
    const code = errorCode(body);
    if (code === "invalid_api_key") {
      return up("Refuses an unauthenticated handshake with the documented invalid_api_key.", ms);
    }
    return down(`The feed refused a handshake with code ${JSON.stringify(code)}, not invalid_api_key.`, ms);
  }
  return down(`The feed answered ${describe(status, body)} to a handshake.`, ms);
}

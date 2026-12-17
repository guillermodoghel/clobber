import { NextResponse } from "next/server";

// The browser's only door to soladad. The daemon listens on localhost next to
// clobberd (or through a tunnel) and is never addressable from the page, so
// SOLADA_URL stays server side and this handler forwards the four endpoints
// pinned in docs/solada-demo-plan.md, nothing else:
//
//   GET  /healthz
//   GET  /quote
//   POST /swaps
//   GET  /swaps/{id}
//
// When SOLADA_URL is unset the corridor is not deployed on this deployment and
// every call answers 503 with offline: true, which is what puts the page into
// paper mode. Rate limiting belongs to the daemon: it is the thing that mints
// addresses and it is the only party that can count them honestly.

export const dynamic = "force-dynamic";

const SWAP_ID = /^[A-Za-z0-9_-]{1,64}$/;
const MAX_BODY_BYTES = 4096;
const UPSTREAM_TIMEOUT_MS = 8000;

function offline(): NextResponse {
  return NextResponse.json(
    {
      error: "The testnet corridor is not configured on this deployment.",
      offline: true,
    },
    { status: 503, headers: { "Cache-Control": "no-store" } },
  );
}

function badPath(): NextResponse {
  return NextResponse.json(
    { error: "No such corridor endpoint." },
    { status: 404, headers: { "Cache-Control": "no-store" } },
  );
}

// resolve maps the segments the page asked for onto an allowed upstream path.
function resolve(method: "GET" | "POST", path: string[]): string | null {
  if (method === "GET") {
    if (path.length === 1 && (path[0] === "healthz" || path[0] === "quote")) {
      return "/" + path[0];
    }
    if (path.length === 2 && path[0] === "swaps" && SWAP_ID.test(path[1])) {
      return `/swaps/${path[1]}`;
    }
    return null;
  }
  if (path.length === 1 && path[0] === "swaps") return "/swaps";
  return null;
}

async function forward(
  method: "GET" | "POST",
  path: string[],
  body?: string,
): Promise<NextResponse> {
  const base = process.env.SOLADA_URL;
  if (!base) return offline();
  const upstream = resolve(method, path);
  if (!upstream) return badPath();

  let res: Response;
  try {
    res = await fetch(base.replace(/\/+$/, "") + upstream, {
      method,
      headers: body
        ? { "Content-Type": "application/json", Accept: "application/json" }
        : { Accept: "application/json" },
      body,
      cache: "no-store",
      signal: AbortSignal.timeout(UPSTREAM_TIMEOUT_MS),
    });
  } catch {
    // Never leak the upstream address or the transport error into the page.
    return NextResponse.json(
      { error: "The testnet corridor is not answering right now.", offline: true },
      { status: 502, headers: { "Cache-Control": "no-store" } },
    );
  }

  const text = await res.text();
  let payload: unknown;
  try {
    payload = text ? JSON.parse(text) : {};
  } catch {
    return NextResponse.json(
      { error: "The testnet corridor answered with something unreadable." },
      { status: 502, headers: { "Cache-Control": "no-store" } },
    );
  }
  return NextResponse.json(payload, {
    status: res.status,
    headers: { "Cache-Control": "no-store" },
  });
}

export async function GET(
  _req: Request,
  { params }: { params: { path: string[] } },
): Promise<NextResponse> {
  return forward("GET", params.path ?? []);
}

export async function POST(
  req: Request,
  { params }: { params: { path: string[] } },
): Promise<NextResponse> {
  const body = await req.text();
  if (body.length > MAX_BODY_BYTES) {
    return NextResponse.json(
      { error: "That request is too large." },
      { status: 413, headers: { "Cache-Control": "no-store" } },
    );
  }
  return forward("POST", params.path ?? [], body || "{}");
}

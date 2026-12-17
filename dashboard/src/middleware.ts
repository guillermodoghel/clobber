import { NextResponse, type NextRequest } from "next/server";
import {
  ENTRADAS_ALIAS,
  ENTRADAS_PATH,
  ENTRADAS_SURFACE,
  RESERVAS_ALIAS,
  RESERVAS_PATH,
  RESERVAS_SURFACE,
  SOLADA_HOST,
  SOLADA_SURFACE,
  STATUS_HOST,
  STATUS_SURFACE,
  SURFACE_HEADER,
} from "@/lib/solada";

// Host based routing for the front doors that are not the sandbox dashboard.
//
// solada.clobberhq.com serves ONE page, /solada: every path on that host is
// rewritten to it, except the two API prefixes the page itself calls, which
// pass through untouched:
//
//   /api/solada/...     the swap proxy (healthz, quote, swaps), server side
//                       SOLADA_URL, the only door to the daemon
//   /api/corridor/...   the read side seed (market, candles, tape)
//
// status.clobberhq.com serves ONE page too, /status: every path on that host
// rewrites to it, no exceptions, since the status page has no API routes of
// its own (it probes and reads the metrics inline, server side, on every render).
//
// The rewrite is invisible to the browser: the URL stays on the host it
// arrived on. SOLADA_HOST_EXTRA names one more hostname for a preview
// deployment; the corridor page is always reachable at /solada on any host,
// so it is optional.
//
// Requests the middleware owns carry a marker header, and the root layout
// reads it to render the page as its own product surface instead of a screen
// inside the sandbox dashboard. The header is deleted from whatever the client
// sent before it is set here, so nobody can hand themselves a different one.

export const config = {
  matcher: ["/((?!_next/static|_next/image|favicon.ico).*)"],
};

const PASS_THROUGH = ["/api/solada", "/api/corridor"];
const SOLADA_PATH = "/solada";
const STATUS_PATH = "/status";

export function middleware(req: NextRequest): NextResponse {
  const host = (req.headers.get("host") ?? "").split(":")[0].toLowerCase();
  const path = req.nextUrl.pathname;

  if (host === STATUS_HOST) {
    return forward(req, STATUS_SURFACE, path === STATUS_PATH ? undefined : STATUS_PATH);
  }

  const onCorridorHost =
    host === SOLADA_HOST ||
    (process.env.SOLADA_HOST_EXTRA !== undefined &&
      host === process.env.SOLADA_HOST_EXTRA.toLowerCase());

  if (!onCorridorHost) {
    // The standalone pages are reachable on any host; they render bare there
    // too, which is also why /status supplies its own header everywhere: on
    // status.clobberhq.com it is the whole page, on any other host it is
    // still a bare page rather than a screen inside the sandbox chrome.
    if (onStatusPath(path)) return forward(req, STATUS_SURFACE);
    if (path === RESERVAS_ALIAS || path.startsWith(RESERVAS_ALIAS + "/")) {
      return forward(req, RESERVAS_SURFACE, RESERVAS_PATH + path.slice(RESERVAS_ALIAS.length));
    }
    if (path === RESERVAS_PATH || path.startsWith(RESERVAS_PATH + "/")) {
      return forward(req, RESERVAS_SURFACE);
    }
    if (path === ENTRADAS_ALIAS || path.startsWith(ENTRADAS_ALIAS + "/")) {
      return forward(req, ENTRADAS_SURFACE, ENTRADAS_PATH + path.slice(ENTRADAS_ALIAS.length));
    }
    if (path === ENTRADAS_PATH || path.startsWith(ENTRADAS_PATH + "/")) {
      return forward(req, ENTRADAS_SURFACE);
    }
    return forward(req, onSoladaPath(path) ? SOLADA_SURFACE : null);
  }
  if (PASS_THROUGH.some((p) => path === p || path.startsWith(p + "/"))) {
    return forward(req, null);
  }
  if (onSoladaPath(path)) {
    return forward(req, SOLADA_SURFACE);
  }
  return forward(req, SOLADA_SURFACE, SOLADA_PATH);
}

function onSoladaPath(path: string): boolean {
  return path === SOLADA_PATH || path.startsWith(SOLADA_PATH + "/");
}

function onStatusPath(path: string): boolean {
  return path === STATUS_PATH || path.startsWith(STATUS_PATH + "/");
}

// forward passes the request on, with the marker header set to exactly what
// this middleware decided, and optionally rewritten to another path.
function forward(
  req: NextRequest,
  surface: string | null,
  rewriteTo?: string,
): NextResponse {
  const headers = new Headers(req.headers);
  headers.delete(SURFACE_HEADER);
  if (surface) headers.set(SURFACE_HEADER, surface);
  const init = { request: { headers } };
  if (rewriteTo) {
    const url = req.nextUrl.clone();
    url.pathname = rewriteTo;
    return NextResponse.rewrite(url, init);
  }
  return NextResponse.next(init);
}

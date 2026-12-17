// The share id: one opaque token that says which environment, which market and how to draw it.
//
// A page pointed at a market by a link has to carry three things, and carrying them as readable
// query fields (`k=pk_test_...&u=wss%3A%2F%2F...&m=SYMBOL`) has two costs. It is long, because
// the endpoint arrives percent encoded and the prefixes repeat in every link. And it puts the
// string `pk_test_...` in front of every reader of a chat, where a credential shaped like that
// reads as a leak even though a publishable key is made to be published, and where a secret
// scanner will say so.
//
// So the fields are packed and base64url encoded into one token. Be clear about what that is:
// an ENCODING, not a secret. Anyone holding the link can decode it back to the same publishable
// key, which is fine, because that key grants public channels and nothing else. What the token
// buys is a link that is shorter, that is one thing rather than four, and that does not look
// like a credential spill. What it does not buy is confidentiality, and a page that implied
// otherwise would be lying to the person sharing it.
//
// The two published endpoints are a single character each, which is where most of the length
// goes; anything else travels whole. `view` is opaque here on purpose: what a page remembers
// about how it draws (a skin, a set of panels) is the page's business, not the protocol's.

export interface ShareLink {
  /** The environment's publishable key. */
  key: string;
  /** wss:// endpoint of that environment's feed. */
  url: string;
  /** Market symbol, or empty for "whatever this environment has". */
  market?: string;
  /** The page's own compact view state, carried verbatim. Kept out of the address bar by the
   * page that writes it, so a reader's own taste travels only when they mean to share it. */
  view?: string;
}

const ENDPOINTS: Record<string, string> = {
  s: "wss://feed-sandbox.clobberhq.com",
  p: "wss://feed.clobberhq.com",
};
const PREFIXES: Record<string, string> = { t: "pk_test_", l: "pk_live_" };
const VERSION = "1";
const SEP = "~";

function code(table: Record<string, string>, value: string): string | null {
  for (const [letter, full] of Object.entries(table)) if (full === value) return letter;
  return null;
}

function toBase64Url(raw: string): string {
  const b64 =
    typeof btoa === "function"
      ? btoa(raw)
      : Buffer.from(raw, "binary").toString("base64");
  return b64.replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function fromBase64Url(token: string): string {
  const b64 = token.replace(/-/g, "+").replace(/_/g, "/");
  const padded = b64 + "=".repeat((4 - (b64.length % 4)) % 4);
  return typeof atob === "function"
    ? atob(padded)
    : Buffer.from(padded, "base64").toString("binary");
}

/** encodeShare packs a link into the token that goes after the `#`. Throws on a credential that
 * is not a publishable key: an API key in a link is the one mistake this cannot make quietly. */
export function encodeShare(link: ShareLink): string {
  const prefix = code(PREFIXES, link.key.slice(0, 8));
  if (!prefix) throw new Error("@clobber/ui: a share link takes a publishable key (pk_test_ or pk_live_)");
  const fields = [
    VERSION,
    code(ENDPOINTS, link.url) ?? link.url,
    prefix + link.key.slice(8),
    link.market ?? "",
  ];
  if (link.view) fields.push(link.view);
  return toBase64Url(fields.join(SEP));
}

/** decodeShare reads one back, or answers null for anything it does not recognise: a truncated
 * paste, a token from a later version, a string that was never one of these. */
export function decodeShare(token: string): ShareLink | null {
  let raw: string;
  try {
    raw = fromBase64Url(token.trim());
  } catch {
    return null;
  }
  const fields = raw.split(SEP);
  if (fields.length < 4 || fields[0] !== VERSION) return null;
  const [, endpoint, key, market, view] = fields;
  const prefix = PREFIXES[key.slice(0, 1)];
  if (!prefix || key.length < 2) return null;
  const url = ENDPOINTS[endpoint] ?? endpoint;
  if (!/^wss?:\/\/.+/.test(url)) return null;
  const link: ShareLink = { key: prefix + key.slice(1), url };
  if (market) link.market = market;
  if (view) link.view = view;
  return link;
}

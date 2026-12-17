// The Solada corridor's client side vocabulary: the shapes soladad returns
// (pinned in docs/solada-demo-plan.md, field names verbatim), the minor unit
// arithmetic, and the address checks the form runs before it spends a swap.
//
// Amounts cross the wire as minor unit integers in strings and are formatted
// here by string surgery, never through a float: SOL is scale 3 and ADA is
// scale 6, and 0.1 + 0.2 has no business anywhere near a payout.

export const SOLADA_MARKET = "SOL-ADA";

// The corridor's read-side seed, outside /demo because two surfaces fetch it:
// the demo's Solada tab and the standalone page.
export const CORRIDOR_SEED_URL = "/api/corridor/market-data";

// The corridor's own host, and the request header the middleware stamps on the
// requests it owns. The root layout reads the header and drops the dashboard
// chrome, so solada.clobberhq.com is a product page rather than a tab inside
// somebody else's sandbox. The header is set by the middleware and stripped
// from anything a client sends, so it cannot be spoofed into the layout.
export const SOLADA_HOST = "solada.clobberhq.com";
export const SURFACE_HEADER = "x-clobber-surface";
export const SOLADA_SURFACE = "solada";

// status.clobberhq.com is the same mechanism, one more product page (the live
// status page, dashboard/src/app/status) rather than a tab inside the
// sandbox. Kept here rather than in a status-only file because the surface
// header is the shared thing: any host this dashboard answers for as its own
// product, not as the sandbox, drops the chrome the same way.
export const STATUS_HOST = "status.clobberhq.com";
export const STATUS_SURFACE = "status";

// The reservations demo (/demoReservasReventa, CLO-283) is a restaurant's page,
// not a sandbox screen: same mechanism, no host of its own.
export const RESERVAS_PATH = "/demoReservasReventa";
// The English address to share: the same page, rewritten, so the bar keeps it,
// and every path under it (the agents' API, llms.txt) mapped the same way. The
// page's own API calls stay under RESERVAS_PATH, where its cookie lives.
export const RESERVAS_ALIAS = "/reservations-demo";
export const RESERVAS_SURFACE = "reservas";

// The concert tickets demo (/demoEntradasReventa, CLO-289), the same mechanism:
// a stadium residency's page, its English address rewritten onto it.
export const ENTRADAS_PATH = "/demoEntradasReventa";
export const ENTRADAS_ALIAS = "/concert-demo";
export const ENTRADAS_SURFACE = "entradas";

// The corridor's own environment carries these, from the corridor spec: SOL-ADA
// is a pair market with SOL as the base and ADA as the settlement currency, so
// fees are charged in ADA in both directions. The constant is the fallback for
// a deployment that can read the feed (a publishable key) but not the REST
// market object, which needs a management key.
export const SOLADA_SETTLEMENT_CURRENCY = "ADA";

// Scales of the corridor environment's currencies, from the corridor spec.
export const SCALE_SOL = 3;
export const SCALE_ADA = 6;

export type SwapDirection = "ada_to_sol" | "sol_to_ada";

export interface SoladaQuote {
  bid: string;
  ask: string;
  ref_usdt: string;
  spread_bps?: number;
}

export interface SwapCreated {
  swap_id: string;
  deposit_address: string;
  deposit_chain: string;
  quote: SoladaQuote;
  min_minor: string;
  max_minor: string;
  expires_at: string;
}

export interface SwapStatus {
  state: string;
  confirmations?: number;
  confirmations_needed?: number;
  deposited_minor?: string;
  credited_minor?: string;
  fill?: { rate?: string; fee_minor?: string };
  payout?: { txid?: string; state?: string };
  explorer?: { deposit?: string; payout?: string };
}

export interface DirectionSpec {
  id: SwapDirection;
  label: string;
  // The chain the visitor sends on, and the currency they send.
  depositChain: string;
  depositCurrency: "SOL" | "ADA";
  depositScale: number;
  // The chain and currency they receive, which is where to_address lives.
  payoutChain: string;
  payoutCurrency: "SOL" | "ADA";
  payoutScale: number;
  addressLabel: string;
  addressHint: string;
  validate: (value: string) => boolean;
}

// Solana addresses are base58 encoded 32 byte public keys: no 0, O, I or l.
const SOLANA_ADDRESS = /^[1-9A-HJ-NP-Za-km-z]{32,44}$/;

// Cardano preprod addresses are bech32 with the addr_test human readable part;
// the data part uses bech32's charset, which drops 1, b, i and o.
const CARDANO_TEST_ADDRESS = /^addr_test1[02-9ac-hj-np-z]{40,120}$/;

export function isSolanaAddress(value: string): boolean {
  return SOLANA_ADDRESS.test(value.trim());
}

export function isCardanoTestnetAddress(value: string): boolean {
  return CARDANO_TEST_ADDRESS.test(value.trim());
}

export const DIRECTIONS: Record<SwapDirection, DirectionSpec> = {
  ada_to_sol: {
    id: "ada_to_sol",
    label: "ADA to SOL",
    depositChain: "Cardano preprod",
    depositCurrency: "ADA",
    depositScale: SCALE_ADA,
    payoutChain: "Solana devnet",
    payoutCurrency: "SOL",
    payoutScale: SCALE_SOL,
    addressLabel: "Your Solana devnet address",
    addressHint:
      "Base58, 32 to 44 characters. This is where the SOL lands once the market fills.",
    validate: isSolanaAddress,
  },
  sol_to_ada: {
    id: "sol_to_ada",
    label: "SOL to ADA",
    depositChain: "Solana devnet",
    depositCurrency: "SOL",
    depositScale: SCALE_SOL,
    payoutChain: "Cardano preprod",
    payoutCurrency: "ADA",
    payoutScale: SCALE_ADA,
    addressLabel: "Your Cardano preprod address",
    addressHint:
      "Bech32 starting with addr_test1. This is where the ADA lands once the market fills.",
    validate: isCardanoTestnetAddress,
  },
};

export const DIRECTION_LIST: DirectionSpec[] = [
  DIRECTIONS.ada_to_sol,
  DIRECTIONS.sol_to_ada,
];

// formatMinor renders a minor unit integer string at its currency scale, with
// trailing zeros trimmed but at least two decimals kept. Anything that is not
// an integer string comes back untouched: the daemon is the authority on its
// own numbers and a display helper must not invent one.
export function formatMinor(
  minor: string | undefined | null,
  scale: number,
): string {
  if (minor === undefined || minor === null || minor === "") return "-";
  if (!/^-?\d+$/.test(minor)) return minor;
  const negative = minor.startsWith("-");
  const digits = (negative ? minor.slice(1) : minor).replace(/^0+(?=\d)/, "");
  if (scale <= 0) return (negative ? "-" : "") + digits;
  const padded = digits.padStart(scale + 1, "0");
  const whole = padded.slice(0, padded.length - scale);
  let frac = padded.slice(padded.length - scale);
  frac = frac.replace(/0+$/, "");
  while (frac.length < 2) frac += "0";
  return `${negative ? "-" : ""}${whole}.${frac}`;
}

// toScaled parses a decimal string into an integer at the given scale, or null
// when the string is not a plain decimal. Truncation, never rounding.
function toScaled(value: string | undefined, scale: number): bigint | null {
  if (!value || !/^-?\d+(\.\d+)?$/.test(value)) return null;
  const negative = value.startsWith("-");
  const body = negative ? value.slice(1) : value;
  const [whole, frac = ""] = body.split(".");
  const digits = whole + frac.slice(0, scale).padEnd(scale, "0");
  const n = BigInt(digits);
  return negative ? -n : n;
}

const PRICE_SCALE = 9;

function fromScaled(value: bigint, scale: number, places: number): string {
  const negative = value < 0n;
  const digits = (negative ? -value : value).toString().padStart(scale + 1, "0");
  const whole = digits.slice(0, digits.length - scale);
  const frac = digits.slice(digits.length - scale).slice(0, places);
  return `${negative ? "-" : ""}${whole}${places > 0 ? "." + frac : ""}`;
}

// midPrice is the cross: the midpoint of the two sides, truncated for display.
export function midPrice(
  bid: string | undefined,
  ask: string | undefined,
  places = 4,
): string | null {
  const b = toScaled(bid, PRICE_SCALE);
  const a = toScaled(ask, PRICE_SCALE);
  if (b === null || a === null || b <= 0n || a <= 0n) return null;
  return fromScaled((a + b) / 2n, PRICE_SCALE, places);
}

// spreadBps is the two sided spread relative to the mid, in basis points.
// Integer arithmetic on the decimal strings, so the number on screen is the
// number the book actually shows.
export function spreadBps(
  bid: string | undefined,
  ask: string | undefined,
): string | null {
  const b = toScaled(bid, PRICE_SCALE);
  const a = toScaled(ask, PRICE_SCALE);
  if (b === null || a === null || b <= 0n || a <= 0n || a <= b) return null;
  return (((a - b) * 20000n) / (a + b)).toString();
}

// The states soladad's orchestrator moves a swap through, grouped into the
// steps the timeline shows. Order matters: it is the timeline's order.
export interface SwapStep {
  key: string;
  title: string;
  states: string[];
}

export const SWAP_STEPS: SwapStep[] = [
  {
    key: "awaiting_deposit",
    title: "Awaiting your deposit",
    states: ["quoted", "awaiting_deposit"],
  },
  { key: "confirming", title: "Confirming on chain", states: ["confirming"] },
  { key: "credited", title: "Credited to the corridor", states: ["credited"] },
  { key: "filled", title: "Filled on SOL-ADA", states: ["filling", "filled"] },
  { key: "paying", title: "Paying out", states: ["paying"] },
  { key: "done", title: "Done", states: ["done"] },
];

export const TERMINAL_STATES = new Set(["done", "expired", "failed"]);

// The swap ids soladad mints, as the proxy admits them.
export const SWAP_ID_PATTERN = /^[A-Za-z0-9_-]{1,64}$/;

// What the browser keeps about the swap it is following, and what the demo's
// account view records per identity so the visitor can come back to it. One
// key: the corridor panel follows exactly one swap at a time.
export const SWAP_STORAGE_KEY = "clobber_solada_swap";

export interface StoredSwap {
  direction: SwapDirection;
  toAddress: string;
  swap: SwapCreated;
}

// stepIndexFor locates a state in the timeline; -1 for the terminal states
// that are not part of the happy path.
export function stepIndexFor(state: string): number {
  return SWAP_STEPS.findIndex((s) => s.states.includes(state));
}

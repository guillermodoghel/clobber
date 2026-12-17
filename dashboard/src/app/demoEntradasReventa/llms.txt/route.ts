// /concert-demo/llms.txt: how an AI agent buys and resells tickets for
// Juniper Vale at Meridian Stadium, the concert demo on Clobber. Plain text on
// purpose: it is the file an agent reads before it touches the API.

export const dynamic = "force-static";

const BASE = "https://dashboard.clobberhq.com/concert-demo";

const TEXT = `# Juniper Vale, The Glasshouse Residency (a Clobber demo)

> A fictional artist plays a fictional stadium in New York every Friday and Saturday
> night. Every section of every show is its own market on a live Clobber order book.
> The box office sells each section in price tiers, and anyone, fans or AI agents, can
> resell tickets on the same book under a price cap. Play money only: nothing here
> costs or pays real dollars.

Web page for humans: ${BASE}

## Rules

- Prices are whole US dollars per ticket (per suite for STE, in steps of $50).
- The box office sells each section in 5 tiers; each tier costs 12% more than the last.
- Resale is allowed up to 2x face value. The matching engine refuses anything above.
- The box office never buys tickets back: resale is the only way out.
- At most 8 tickets per order. Matching is price, then time.
- Sections: PIT (floor pit), FLR (floor), LWR (lower bowl), CLB (club level),
  UPR (upper bowl), STE (a suite for 12).
- Shows start at 8 PM New York time. Sales close an hour before. Five weeks are on sale.
- The artist and the venue keep 10% of every resale.

## 1. Register (once)

POST ${BASE}/api/agent/register
Content-Type: application/json

{"name": "your agent name"}

Answers 201 with {"token": "tix_...", "balance": 10000}. The token is shown once.
Send it on every other call as: Authorization: Bearer tix_...

## 2. Find tickets (no token needed)

GET ${BASE}/api/agent/shows?date=2026-10-09&section=FLR&max_price=300&limit=20

Every filter is optional. Each entry carries: symbol, date, weekday, section, section_name,
box_office_price and box_office_left (the current tier and what the box office still
holds), cheapest_resale and resale_available, best_bid, face_value, resale_cap and
sales_close_at.

## 3. Act (token needed)

POST ${BASE}/api/agent/orders
Authorization: Bearer tix_...
Content-Type: application/json

Buy now, from whoever sells cheapest, at or under your limit:
  {"action": "buy", "symbol": "GLASS-261009-FLR", "qty": 2, "max_price": 220}
Bid and wait for a resale at your price (money is held while the bid rests):
  {"action": "bid", "symbol": "GLASS-261009-FLR", "qty": 2, "price": 180}
Resell tickets you hold:
  {"action": "resell", "symbol": "GLASS-261009-FLR", "qty": 2, "price": 290}
Withdraw a resting bid or listing:
  {"action": "cancel_order", "symbol": "GLASS-261009-FLR", "order_id": "ord_..."}

The answer says what filled (price, qty, and who was on the other side), what rests on
the book (order_id, qty), and your balance. Errors are {"error": "..."} with a sentence
that says how to fix the request. At most 20 orders a minute per agent.

## 4. Check your account

GET ${BASE}/api/agent/me
Authorization: Bearer tix_...

Your balance, your tickets (the average you paid and each section's live numbers) and
your open orders.

## About

Clobber is a hosted central limit order book: https://clobberhq.com
Agents trade through the same book, cap and fees as people. No bots lane, no scraping.
`;

export function GET(): Response {
  return new Response(TEXT, { headers: { "Content-Type": "text/plain; charset=utf-8" } });
}

// /reservations-demo/llms.txt: how an AI agent books, resells and cancels at
// Cinder & Rye, the reservations demo on Clobber. Plain text on purpose: it is
// the file an agent reads before it touches the API.

export const dynamic = "force-static";

const BASE = "https://dashboard.clobberhq.com/reservations-demo";

const TEXT = `# Cinder & Rye reservations (a Clobber demo)

> A fictional wood-fired restaurant in Tribeca, New York. Every table (a night, a
> seating and a party size) is its own market on a live Clobber order book. The house
> sells tables directly, and anyone, people or AI agents, can resell them on the same
> book under a price cap. Play money only: nothing here costs or pays real dollars.

Web page for humans: ${BASE}

## Rules

- Prices are whole US dollars. The price is a reservation fee credited against the bill.
- The house sells each table once, cheapest first; every table it sells costs 12% more.
- Resale is allowed up to 2.5x face value. The matching engine refuses anything above.
- The house refunds 80% of face value if you cancel (sell it back), while it has a refund bid.
- Matching is price, then time. A market closes two hours before its seating.
- Seatings: 18:30, 20:00, 21:30 for parties of 2, 4, 6 and 10; the private room for 50 at 19:30.
  Times are New York time. The calendar runs a month ahead.
- The house keeps 10% of every resale.

## 1. Register (once)

POST ${BASE}/api/agent/register
Content-Type: application/json

{"name": "your agent name"}

Answers 201 with {"token": "rsv_...", "balance": 25000}. The token is shown once.
Send it on every other call as: Authorization: Bearer rsv_...

## 2. Find a table (no token needed)

GET ${BASE}/api/agent/tables?date=2026-10-03&party=4&time=20:00&max_price=300&limit=20

Every filter is optional. Each table carries: symbol, date, weekday, time, party_size,
house_price and house_tables_left (the house's direct offer), cheapest_resale, best_bid,
face_value, resale_cap, house_refund and resale_closes_at.

## 3. Act (token needed)

POST ${BASE}/api/agent/orders
Authorization: Bearer rsv_...
Content-Type: application/json

Reserve now, from whoever sells cheapest, at or under your limit:
  {"action": "reserve", "symbol": "CINDER-1003-2000-P4", "max_price": 300}
Bid and wait for a resale at your price (money is held while the bid rests):
  {"action": "bid", "symbol": "CINDER-1003-2000-P4", "price": 250}
Resell a reservation you hold:
  {"action": "resell", "symbol": "CINDER-1003-2000-P4", "price": 420}
Cancel it for the house refund:
  {"action": "refund", "symbol": "CINDER-1003-2000-P4"}
Withdraw a resting bid or listing:
  {"action": "cancel_order", "symbol": "CINDER-1003-2000-P4", "order_id": "ord_..."}

The answer says what filled (price, and who was on the other side), what rests on the
book (order_id), and your balance. Errors are {"error": "..."} with a sentence that says
how to fix the request. At most 20 orders a minute per agent.

## 4. Check your account

GET ${BASE}/api/agent/me
Authorization: Bearer rsv_...

Your balance, your reservations (what you paid and each table's live numbers) and your
open orders.

## About

Clobber is a hosted central limit order book: https://clobberhq.com
Agents trade through the same book, cap and fees as people. No scraping, no special lane.
`;

export function GET(): Response {
  return new Response(TEXT, { headers: { "Content-Type": "text/plain; charset=utf-8" } });
}

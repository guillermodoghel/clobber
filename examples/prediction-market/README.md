# From zero to a prediction market

A working prediction market in two files: a small Node server and one HTML page. You can trade on it,
watch the book move, settle it and see the payout.

![The finished app: price chart, order ticket, order book, depth and trades](../../docs/images/example-app.png)

| File | What it is |
| --- | --- |
| [`server.mjs`](server.mjs) | your backend: holds the API key, creates the market, places the orders, settles |
| [`index.html`](index.html) | your frontend: [`@clobber/ui`](../../ui/README.md) loaded with a script tag |

You need Docker with Compose v2 and Node 22. There is nothing to install with npm.

## 1. Start Clobber

From the root of the repository:

```bash
docker compose up --build -d --wait
export CLOBBER_KEY=$(docker compose logs --no-log-prefix clobber | grep -o 'ck_test_[A-Za-z0-9]*' | tail -1)
```

The key is printed only the first time the stack starts. If that came back empty,
[mint another](../../README.md#get-an-api-key).

## 2. Start the app

```bash
node examples/prediction-market/server.mjs
```

On the first run it creates a currency, the `RAIN-TOMORROW` market and one user with 1,000.00 in
play money. Open <http://localhost:3000>. The book is empty, because nobody is trading yet.

## 3. Bring in some traders

In another terminal, with the same `CLOBBER_KEY` exported:

```bash
CLOBBERSIM_KEY=$CLOBBER_KEY docker compose --profile sim up -d sim
```

`clobbersim` runs a market maker and a taker against the public API. The book, the depth chart and
the trades start moving within a few seconds.

## 4. Trade

Click a price in the order book to copy it to the ticket, type a size and buy. A price of 0.60 means
you pay 0.60 for something worth 1.00 if it rains and nothing if it does not. Selling is the
opposite bet: you lock up 0.40.

Your balance and position are at the top of the page. This is the path the order takes:

```
ticket -> POST /api/orders (your server, adds the key and the account) -> POST /v1/orders (Clobber)
```

The browser never sees the API key. It only gets a feed token, which reads one market, expires in 15
minutes and cannot trade.

## 5. Settle it

Press **It rained**. Clobber cancels the open orders and pays every position in one ledger
transaction: 1.00 for each contract on the winning side. Settling is final, so start another market
to play again:

```bash
MARKET=SNOW-TOMORROW QUESTION="Will it snow tomorrow?" node examples/prediction-market/server.mjs
```

The bots look for new markets once a minute.

## Make it yours

- **Users.** `server.mjs` treats everyone as `demo-user`. Create one Clobber account per signed-in
  user, with your own user id as the `reference`.
- **Money.** The 1,000.00 is a ledger credit. Post one when a real deposit clears, and a negative one
  when a withdrawal does.
- **Settlement.** The two buttons are open to anybody who can load the page. Put `/api/resolve`
  behind an operator login.
- **Another kind of market.** Change `kind` to `scalar` or `pair` in `setUp()`. The
  [API reference](../../docs/api-contract.md#markets) lists the extra fields each one needs.
- **Looks.** Change `skin` in `index.html`, or draw only the `panels` you want.

| Variable | Default |
| --- | --- |
| `CLOBBER_KEY` | required |
| `CLOBBER_URL` | `http://localhost:8080` |
| `CLOBBER_FEED_URL` | `ws://localhost:8081` |
| `MARKET` | `RAIN-TOMORROW` |
| `QUESTION` | `Will it rain tomorrow?` |
| `PORT` | `3000` |

The server listens on localhost only. To stop everything and delete its data, run
`docker compose --profile sim down -v` from the root of the repository.

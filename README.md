# Clobber

**Launch your own market.** Clobber is an open source order book you run yourself: matching engine,
ledger, REST API and live feed, in Go.

[![ci](https://github.com/guillermodoghel/clobber/actions/workflows/ci.yml/badge.svg)](https://github.com/guillermodoghel/clobber/actions/workflows/ci.yml)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

[Website](https://clobberhq.com) · [API reference](https://docs.clobberhq.com) ·
[Discord](https://discord.gg/sX4grAexKM) · [Contributing](CONTRIBUTING.md) ·
[Clobber Cloud](#clobber-cloud)

![An order book, its depth chart and the trade tape updating live](docs/images/order-book.gif)

<sub>A local Clobber with bots trading, drawn with [`@clobber/ui`](ui/README.md).</sub>

**New here?** [Build a prediction market from zero](examples/prediction-market/README.md): two files,
about ten minutes.

## What you can launch

| Market | Kind | Examples |
| --- | --- | --- |
| Prediction market | `binary` | Will it rain tomorrow? Pays 1.00 if yes, 0 if no. |
| Market on a number | `scalar` | A temperature, a vote share, a date. Pays in proportion inside a range. |
| Exchange | `pair` | Tokens, game items, GPU hours, tickets: anything quoted in something else. |

You bring the users, the money flow, the interface and the rules of your market. Clobber keeps the
book, matches the orders, holds the balances and settles the outcome.

## Why this one

- **You can replay everything.** The engine is a pure, single-threaded state machine with no IO,
  clock reads, randomness or floats. Replaying the same log gives byte-identical state and events.
- **The ledger is in the engine.** Integer-only, double-entry, with value conservation checked by
  the test suite after every command.
- **Durable before acknowledged.** Every command is journaled and fsynced before the client gets an
  answer. Recovery is snapshot plus replay.
- **Checked against other engines.** Random command streams are compared with a second, naive
  engine in this repo and with [exchange-core](https://github.com/exchange-core/exchange-core).

Orders can be limit or market, with GTC, IOC, FOK and day time in force, post-only, reduce-only,
batches and idempotency keys.

## Run it yourself

You need Docker with Compose v2, plus `curl` and [`jq`](https://jqlang.org) for the examples.

```bash
git clone https://github.com/guillermodoghel/clobber.git
cd clobber
docker compose up --build -d --wait
```

| Service | Address | What it is |
| --- | --- | --- |
| REST API | `http://localhost:8080` | public API under `/v1`, health at `/healthz` |
| WebSocket feed | `ws://localhost:8081` | books, trades, tickers, orders, balances |
| Admin API | `http://localhost:9090` | tenants, keys, limits and `/metrics` |
| Postgres | `localhost:5432` | query side: history, trades, candles |

If a port is taken, set `CLOBBER_PORT`, `CLOBBER_FEED_PORT`, `CLOBBER_ADMIN_PORT` or
`POSTGRES_PORT` before starting.

> The credentials in `compose.yaml` are public defaults and the ports are bound to localhost. Change
> the tokens before you expose any of this to a network.

### Get an API key

The first start creates a tenant called `env_local` and prints its admin key once, in the logs:

```bash
export CLOBBER_KEY=$(docker compose logs --no-log-prefix clobber | grep -o 'ck_test_[A-Za-z0-9]*' | tail -1)
```

If you lose it, mint another through the admin API:

```bash
curl -sS http://localhost:9090/admin/v1/tenants/env_local/keys \
  -H "Authorization: Bearer local-admin-token" -d '{"role":"admin"}' | jq -r .key.secret
```

### Launch your first market

```bash
api() { curl -sS "http://localhost:8080/v1$1" -H "Authorization: Bearer $CLOBBER_KEY" -H "Content-Type: application/json" "${@:2}"; }

# A currency and a binary market
api /currencies -d '{"code":"USDC","scale":2}'
api /markets -d '{"symbol":"WILL-IT-RAIN","kind":"binary","tick_size":"0.01","settlement_currency":"USDC"}'

# Two funded accounts
ALICE=$(api /accounts -d '{"reference":"alice"}' | jq -r .id)
BOB=$(api /accounts -d '{"reference":"bob"}' | jq -r .id)
api /accounts/$ALICE/credits -d '{"currency":"USDC","amount":"1000.00"}'
api /accounts/$BOB/credits -d '{"currency":"USDC","amount":"1000.00"}'

# Alice bids, Bob crosses her
api /orders -H "Clobber-Account: $ALICE" -d '{"market":"WILL-IT-RAIN","side":"buy","type":"limit","price":"0.61","qty":"250"}'
api /orders -H "Clobber-Account: $BOB" -d '{"market":"WILL-IT-RAIN","side":"sell","type":"limit","price":"0.61","qty":"250"}'

# It rained: Alice paid 152.50 and receives 250.00, so she ends with 1097.50
api /markets/WILL-IT-RAIN/resolve -d '{"outcome":"yes"}'
api /accounts/$ALICE/balances
```

That is the whole cycle. For the same market with a web page on top, follow
[the example](examples/prediction-market/README.md).

### Add some traffic

`clobbersim` runs market makers and takers on every open market. Create a market first (the one
above is settled once you resolve it), then:

```bash
CLOBBERSIM_KEY=$CLOBBER_KEY docker compose --profile sim up -d sim
api /markets/YOUR-MARKET/book
```

### Stop it

```bash
docker compose --profile sim down      # keeps your data
docker compose --profile sim down -v   # deletes the journal and the database
```

## Put it on a page

[`@clobber/ui`](ui/README.md) is the order book, depth chart, candles, trade tape and order ticket as
components. It works from a script tag, as ES modules or as React components, and handles snapshots,
deltas and reconnection for you.

[![The example app: price chart, order ticket, order book, depth and trades](docs/images/example-app.png)](examples/prediction-market/README.md)

```bash
npm install @clobber/ui
```

```js
import { mountMarket } from "@clobber/ui/vanilla";
import "@clobber/ui/clobber-ui.css";

mountMarket({
  target: "#market",
  url: "ws://localhost:8081",
  market: "WILL-IT-RAIN",
  // Your backend mints this with POST /v1/feed_tokens. The API key never reaches the browser.
  credential: { getToken: () => fetch("/api/feed-token").then((r) => r.json()).then((t) => t.feed_token) },
  skin: "terminal", // or dashboard, neon, contrast
});
```

[See every component live](https://docs.clobberhq.com/ui/), or run the gallery from this repo with
`cd ui && npm ci && npm run demo`.

## Going to production

Self-hosting is the default way to use Clobber, and the operations are yours. Before real users
arrive:

- Replace every default credential in `compose.yaml` and keep the admin API off the public network.
- Terminate TLS in front of the REST API and the feed.
- Back up the journal: it is the source of truth, and it can ship to S3.
- Scrape `/metrics` on the admin port.

[docs/ENVIRONMENT.md](docs/ENVIRONMENT.md) lists the environment variables and
`go run ./cmd/clobberd -help` the flags.

## Clobber Cloud

Would you rather not run it? Clobber Cloud is the same engine and the same API, operated by us. It
is optional, and nothing in this repository depends on it.
**[Contact us](https://clobberhq.com/#contact)** and tell us what you are launching.

## Run it from source

You need Go 1.25 or later. Postgres is optional: without it the cell still trades, but history
endpoints answer `501`.

```bash
go run ./cmd/clobberd -journal ./.data/local -bootstrap env_local
```

`go run ./cmd/clobberd -help` lists every flag.

## Run the dashboard

The dashboard is a Next.js app for creating environments and managing keys, markets and accounts.
It talks to the control plane, so it needs `-all-in-one` mode, which runs a control plane, a router
and one cell in a single process. You also need Node 22 and a
[GitHub OAuth app](https://github.com/settings/developers) with the callback URL
`http://localhost:3000/api/auth/callback/github`.

```bash
# 1. Postgres only. Run "docker compose down" first if the full stack is up: both use port 8080.
docker compose up -d --wait postgres

# 2. The backend. The control plane is in memory here, so start with an empty journal each time.
go run ./cmd/clobberd -all-in-one -journal "$(mktemp -d)" -listen 127.0.0.1:8080 \
  -cp-listen 127.0.0.1:8090 -cp-token-dashboard local-dashboard-token

# 3. In another terminal, the dashboard
cd dashboard
npm ci
cat > .env.local <<EOF
AUTH_SECRET=$(openssl rand -base64 32)
AUTH_GITHUB_ID=your-oauth-client-id
AUTH_GITHUB_SECRET=your-oauth-client-secret
DATABASE_URL=postgres://postgres:postgres@localhost:5432/postgres
CP_URL=http://localhost:8090
CP_TOKEN=local-dashboard-token
CELL_API_URL=http://localhost:8080
DASHBOARD_KEK=$(openssl rand -hex 32)
EOF
npm run dev
```

Then open <http://localhost:3000>. [dashboard/README.md](dashboard/README.md) covers the rest.

## How it works

```
client -> router -> gateway -> journal (fsync) -> engine -> events -> WebSocket feed
                                                              \-> Postgres (history)
```

A tenant lives in one cell. A cell has one engine goroutine that owns all the state, so there are no
locks around matching. Nothing on the write path waits for Postgres, and its tables can be rebuilt
from the journal. The router and control plane matter once you run more than one cell.

On an Apple M1 the engine measured about 850,000 matching commands a second in memory (an early
build; later features roughly doubled the cost of a cross). In practice the disk is the limit: one
cell journaled 2,434 commands a second on AWS gp3 and 22,351 on local NVMe.
[docs/PERFORMANCE.md](docs/PERFORMANCE.md) has the method, the hardware and the caveats.

## What is in the repo

| Path | What |
| --- | --- |
| `engine/` | the matching engine and ledger |
| `journal/` | the write-ahead log, snapshots, recovery and shipping to S3 |
| `gateway/`, `feed/` | REST API and WebSocket feed |
| `store/` | the Postgres projection |
| `controlplane/`, `router/` | placement, keys, live tenant migration, request routing |
| `cmd/` | `clobberd` (the server), `clobber-router`, `clobbersim` (bots), load and log tools |
| `difftest/` | property, crash, differential and reconciliation tests |
| `dashboard/` | the web dashboard |
| `examples/` | [a prediction market from zero](examples/prediction-market/README.md), server and page |
| `ui/` | [`@clobber/ui`](ui/README.md), embeddable order book, chart and tape components |
| `solada/`, `onchain/` | a testnet-only SOL/ADA swap demo and its escrow contracts |

## Documentation

- [API reference](docs/api-contract.md): the examples use the local addresses from `compose.yaml`.
- [Architecture](docs/ARCHITECTURE.md)
- [Journal lifecycle](docs/journal-lifecycle.md) (in Spanish)
- [Ingress and idempotency](docs/ingress-and-idempotency.md) (in Spanish)
- [Environment variables](docs/ENVIRONMENT.md)

Some comments and documents cite `DECISIONS`, `CLAUDE.md`, the runbook or `CLO-123` style tickets.
Those are internal records from before the project was opened and are not in this repository.

## Tests

```bash
make test             # unit tests with the invariant checker and the race detector
make test-prop        # property tests
make difftest-naive   # compare with the naive reference engine
make check            # all of the usual checks
```

Tests that need Postgres skip themselves unless `CLOBBER_TEST_PG` is set, for example to
`postgres://postgres:postgres@localhost:5432/postgres`. Comparing with exchange-core needs Java 11
and Maven: `make oracle-build difftest-oracle`.

## Community

- **Questions, ideas, or a market you launched:** [Discord](https://discord.gg/sX4grAexKM).
- **Bugs and feature requests:** [issues](https://github.com/guillermodoghel/clobber/issues).
- **Changes:** read [CONTRIBUTING.md](CONTRIBUTING.md), run `make check`, open a pull request.
- **Security problems:** [report them privately](SECURITY.md), not in a public issue.

Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).

## License

[Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for attribution.

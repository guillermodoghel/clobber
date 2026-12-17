# Clobber dashboard (M5-lite)

Self-serve sandbox dashboard: sign in with GitHub, create a sandbox
environment, get API keys, run the quickstart, then manage the environment's
currencies, markets and accounts from here. Next.js App Router + TypeScript +
Tailwind, deployable to Vercel as-is. It is the control plane preview from
DECISIONS.md ("The adventure gets its closing shape", 2026-08-06): it creates
environments through the control plane (which places them on a cell and
creates the tenant there), does every management action through the PUBLIC
documented API, and keeps its own small Postgres for
users/orgs/environments/key metadata.

Vocabulary rule: the user-facing word is **environment**, everywhere, in copy,
routes and variable names. "Tenant" is the cell's internal word and survives
only in the cell's and the control plane's own admin paths
(`/admin/v1/tenants/...`, `/cp/v1/environments/...`, where the control
plane's environment id is that same tenant id), in the database column
`cell_tenant_id`, and in comments explaining that one environment is exactly
one cell tenant.

User key secrets are shown once at mint time and stored nowhere. The one secret
this dashboard does store is its own per-environment management key, encrypted
(see below). Sessions are JWT (Auth.js), so no session table exists either.

## Environment variables

| Variable | One line |
| --- | --- |
| `AUTH_SECRET` | Auth.js JWT encryption secret; generate with `openssl rand -base64 32`. |
| `AUTH_GITHUB_ID` | GitHub OAuth app client id. |
| `AUTH_GITHUB_SECRET` | GitHub OAuth app client secret. |
| `DATABASE_URL` | Neon Postgres, pooled URL; set by the Vercel Neon integration (store `clobber-dashboard-db`), not by hand. |
| `CP_URL` | Base URL of the control plane's dashboard-audience API, e.g. `https://cp-sandbox.clobberhq.com`. Environment creation, key mint/revoke, the publishable key and limits all go through here (W6-D2, docs/BACKLOG.md P3). |
| `CP_TOKEN` | Dashboard-audience bearer token for the control plane. |
| `DASHBOARD_KEK` | 64 hex characters (32 bytes) encrypting the per-environment management keys; generate with `openssl rand -hex 32`. |
| *(operator only)* `CELL_ADMIN_URL` | Optional. Base URL of a cell's admin listener, e.g. `https://admin-sandbox.clobberhq.com`, called directly only by the staff-only screens that read one cell straight: the command tape, the cell snapshot, and the environment overview's per-tenant `/metrics` and limits read, until a usage endpoint lands on the control plane. Unset, those reads degrade instead of crashing. |
| *(operator only)* `CELL_ADMIN_TOKEN` | Optional. Operator bearer token for the cell admin API above. |
| `DATADOG_TOKEN`, or `DATADOG_API_KEY` + `DATADOG_APP_KEY` | Optional. With a credential set, the operator admin's Cell screen reads the last hour of every tile back from Datadog and draws it under the number. A personal access token (`ddpat_...`) stands in for both keys; an application key needs only `metrics_read`. The data comes from the cell's own push (`CLOBBER_DATADOG_API_KEY` on the cell, see `docs/runbook.md`). |
| `DATADOG_SITE` | Optional. Datadog site, default `datadoghq.com`. |
| `DATADOG_DASHBOARD_URL` | Optional. The "Open in Datadog" link on the Cell screen; `deploy/datadog/apply.sh` prints it. |
| `CELL_API_URL` | Optional. Base URL of the public API the management screens call; defaults to `https://api-sandbox.clobberhq.com`. |
| `DEMO_TENANT_ID` | Optional. The demo environment's tenant id on the cell, default `env_demo`; the `/demo` command log (`/demo/api/tape`) pins its reads to it. |
| `ADMIN_GITHUB_LOGINS` | Optional. Comma separated GitHub logins that see the operator admin (`/dashboard/admin`), compared case-insensitively. Unset means no admin surface exists. These logins also create environments past their org's cap (`orgs.max_environments`), so the variable grants two powers, not one. |

`CP_URL`, `CP_TOKEN`, `CELL_ADMIN_URL`, `CELL_ADMIN_TOKEN` and `DASHBOARD_KEK`
are read server-side only (`src/lib/cp.ts` and `src/lib/crypto.ts`, both
guarded by `server-only`); they never reach the browser bundle. If the control
plane is down or unconfigured, the dashboard still runs for auth and listing,
and environment creation reports it as unreachable, honestly. `DASHBOARD_KEK`
is not optional: without it environment creation refuses to start (before
anything is created) and the management screens say so instead of half
working. `CELL_ADMIN_URL` / `CELL_ADMIN_TOKEN` are optional: without them the
tape, the operator admin's Cell screen, and the per-tenant metrics and limits
on an environment's Overview screen say so and degrade, but environment
creation, key management, the publishable key and setting limits (all of
which go through `CP_URL` now) are unaffected.

## The per-environment management key

CLAUDE.md M5.1 is explicit that dashboard management actions go through
documented API keys the dashboard backend holds per environment, never a
private backdoor into the cell. So creating an environment mints two admin
keys:

1. the key the cell returns with the environment, shown to you once and stored
   nowhere, and
2. a second admin key the dashboard mints for itself, encrypted with
   AES-256-GCM under `DASHBOARD_KEK` (the environment id rides along as
   additional authenticated data) and stored in `environments.mgmt_key_encrypted`.

The management key is never shown, never logged and never sent to the client.
Every Currencies, Markets and Accounts action is a server action that calls the
public API (`https://api-sandbox.clobberhq.com/v1`) with it. It is deliberately
absent from the key list, so nobody revokes the dashboard's own credential by
accident. Environments created before this existed have no management key: the
management screens detect that and say "management key missing, recreate this
environment" instead of crashing.

## Environment ids in URLs

Environment ids are 12 unguessable hex characters (`crypto.randomBytes(6)`), so
a URL reads `/dashboard/env/e88cb19870c5`. Sequential ids invite walking the
range. Access is still checked against the signed-in user's org on every load;
the id shape is defence in depth, not the defence. The cell-side id keeps its
own format (`env_<random>`) and stays internal.

## Local dev

```bash
cd dashboard
npm install
cp .env.example .env.local   # fill in the variables above
npm run dev                  # http://localhost:3000
```

`npm run typecheck` runs tsc, `npm run build` a production build.

## Database schema

Created lazily: on the first query of a process the app runs the
`create table if not exists` statements from `src/lib/schema.ts`, then the
recorded migrations from the same file (one advisory lock, one row per applied
migration in `schema_migrations`, so two serverless instances cannot both run
one). `db/schema.sql` is the same schema as a reference copy for psql or the
Supabase SQL editor; keep the two in sync.

Migration `2026-08-06-unguessable-environment-ids` changes the environments
primary key from `bigserial` to text, which no `create table if not exists` can
do, so it **drops and recreates** `environments`, `api_keys` and
`env_accounts`. Every environment row created before it is deleted: this is a
sandbox dashboard holding test data only, and the cell-side tenants those rows
pointed at simply become unreferenced (they keep existing on the cell, with
their keys, unreachable from this dashboard). Recreate the environments you
still want after deploying; the new ones come with a management key.

## Screens

- **Environments**: list and create. The create form offers a region picker,
  fed by the control plane's fleet (`GET /cp/v1/fleet`); creation places the
  environment (kind `sandbox`, tier `shared`) on a cell in that region through
  the control plane, shows the admin key once, and mints the dashboard's
  management key behind the scenes.
- **Keys**: mint (admin/trading/read_only) and revoke; secrets shown once.
- **Currencies**: list and create. A currency is a code plus a scale, the scale
  is immutable, and sandbox environments start empty.
- **Markets**: list (cursor pagination), create (symbol, kind, tick size,
  settlement currency, optional lot size, price bounds and fees; `closes_at` is
  not offered because the cell answers 501 for it), and per-market halt, resume,
  close and resolve. Resolve asks for the symbol typed exactly, shows the
  outcome picker (yes/no/void for binary, a decimal for scalar) and says plainly
  that resolution is irreversible. Best bid and ask come from the market detail
  endpoint.
- **Accounts**: create (reference only: `display_name` and `metadata` answer 501
  today), credit through the documented credits endpoint, and balances. The API
  has no list-accounts endpoint yet, so the dashboard lists the accounts it
  created itself, and says so on screen.

Every mutating call is a server action. API failures are surfaced with the code,
message, param and request id the API returned: no fake successes, no swallowed
errors.

## The operator admin (staff only)

`/dashboard/admin` is the internal ops screen from MILESTONES M5.4, visible
only to the GitHub logins in `ADMIN_GITHUB_LOGINS` (everyone else gets a 404,
and every mutating action re-checks staff server-side). Four tabs:

- **Cell**: health, uptime, throughput, ack latency, journal seq, WS
  connections, and the process/host resources (CPU, RSS, heap, host memory,
  swap, load) off the cell's own `/healthz` and `/metrics`. The resource
  gauges ship with the 2026-08-18 clobberd; against an older cell the cards
  say "not exposed yet" instead of showing zeros. Since 2026-08-25 the screen
  also reports the cell's Datadog export (not configured, configured but
  refused, shipping with the last push age) and, with `DATADOG_API_KEY` and
  `DATADOG_APP_KEY` set here, puts the last hour under every tile that has
  one as a sparkline, read back from Datadog in a single query per load.
- **Tenants**: the cell's tenant listing joined with the dashboard's
  environments, per-tenant rates measured at page load, orphans flagged in
  both directions, and the bots toggle per environment (the same
  `simulate_activity` column the sim fleet polls).
- **Users**: everyone who signed in, with environment counts and first/last
  seen (`last_seen_at` is stamped on every sign-in).
- **Access**: grant a GitHub login a sandbox environment. If they signed in
  before, the environment is created in their org immediately and the admin
  key is shown once to the operator, to hand over. If not, an invite waits;
  on their first sign-in the dashboard offers it and the key is shown to its
  owner instead. Both paths provision through the exact same code path the
  self-serve form uses (`src/lib/provision.ts`).

## Database setup

The database is Neon (since 2026-09-27; Supabase before, left over its free
egress quota), used as plain Postgres through the `postgres` npm package
(postgres.js). No vendor SDK, no RLS: a handful of small tables, and Auth.js
owns sign-in.

1. In Vercel, add the Neon integration and create a store in the functions'
   region (`vercel integration add neon -m region=iad1 --no-connect`), then
   connect it to the project (`vercel integration-resource connect <store>
   <project>`). It sets `DATABASE_URL` (pooled) and `DATABASE_URL_UNPOOLED`.
2. The pooled URL is a transaction pooler: the client already runs with
   `prepare: false` (src/lib/db.ts), which it requires.
3. Nothing else: tables appear on first use, or run `db/schema.sql` with psql
   against `DATABASE_URL_UNPOOLED` if you prefer explicit creation.

## GitHub OAuth app setup

1. GitHub, Settings, Developer settings, OAuth Apps, New OAuth App.
2. Homepage URL: `http://localhost:3000` for dev, your Vercel URL for prod.
3. Authorization callback URL: `<origin>/api/auth/callback/github`, so
   `http://localhost:3000/api/auth/callback/github` locally and
   `https://<your-app>.vercel.app/api/auth/callback/github` in production.
4. Put the client id and secret in `AUTH_GITHUB_ID` / `AUTH_GITHUB_SECRET`.

A GitHub OAuth app has exactly one callback URL, so use two apps (one dev, one
prod) rather than sharing credentials.

## Deploy to Vercel

The dashboard deploys to Vercel as it is:

```bash
cd dashboard
vercel --prod
```

First time on a fresh Vercel project, with the CLI:

```bash
cd dashboard
npm i -g vercel        # if not installed
vercel login
vercel                 # first deploy, answer the prompts; project root is dashboard/
vercel env add AUTH_SECRET production
vercel env add AUTH_GITHUB_ID production
vercel env add AUTH_GITHUB_SECRET production
vercel env add DATABASE_URL production
vercel env add CP_URL production
vercel env add CP_TOKEN production
vercel env add DASHBOARD_KEK production
# operator only, optional:
vercel env add CELL_ADMIN_URL production
vercel env add CELL_ADMIN_TOKEN production
vercel --prod
```

Or through the Vercel dashboard: New Project, import the repo, set
**Root Directory to `dashboard`** (the repo root is a Go module), framework
auto-detects as Next.js, then add the environment variables under Settings,
Environment Variables, and deploy. After the first deploy, update the GitHub
OAuth app callback URL to the production domain; no redeploy is needed (the
callback lives on GitHub's side).

`trustHost` is set in `src/auth.ts`, so no `AUTH_URL` is required on Vercel.

## Layout

```
src/auth.ts                            Auth.js config (GitHub, JWT sessions)
src/lib/cp.ts                           control plane + cell admin API client (place environment, keys, operator-only cell reads)
src/lib/cp-client.ts                    the control plane HTTP client itself (no server-only, so cp.test.ts can import it)
src/lib/api.ts                         public documented API client (management screens)
src/lib/crypto.ts                      AES-256-GCM under DASHBOARD_KEK
src/lib/db.ts                          lazy Postgres client + schema and migrations
src/lib/schema.ts                      schema statements (mirrored in db/schema.sql)
src/lib/environments.ts                environment ids, lookup, management key
src/lib/users.ts                       user upsert + auto "personal" org
src/app/actions.ts                     server actions: create environment, mint key, revoke key
src/app/env-actions.ts                 server actions: currencies, markets, accounts
src/app/page.tsx                       landing / sign-in
src/app/dashboard/                     environment list + create (key shown once)
src/app/dashboard/env/[id]/            layout with tabs, keys, currencies, markets, accounts
```

#!/usr/bin/env node
// W8-G1 (docs/BACKLOG.md), the first M5 gate in docs/MILESTONES.md: "A new org can sign up,
// create a sandbox environment, get a key, and run the docs quickstart with zero
// operator involvement." This script proves that mechanically, end to end, with nobody at a
// keyboard:
//
//   1. builds clobberd and starts it with -all-in-one on ephemeral ports and a scratch journal,
//   2. builds and starts the dashboard (`next build` then `next start`) against a scratch
//      Postgres database, pointed at the all-in-one process's control plane and router,
//   3. signs in through the test-only credentials provider (src/auth.ts, active only because
//      E2E_LOGIN_SECRET is set below; it refuses everything when that variable is absent and
//      must never be set on a real deployment),
//   4. creates a sandbox environment, and mints a key, through
//      /api/e2e/provision and /api/e2e/key (also gated on E2E_LOGIN_SECRET). Those routes call
//      the exact same functions the dashboard's own server actions call
//      (lib/provision.ts's provisionEnvironment, lib/cp.ts's createKey); a route exists because
//      a plain Node script has no practical way to POST a Next.js server action, which is a
//      framework-internal call carrying a build-time action id, not a documented HTTP endpoint,
//   5. runs the documented quickstart's six calls against the router's public listener with
//      that key, and asserts the ack shapes on the same fields difftest/quickstart_test.go
//      checks.
//
// The minted key is an admin-role key, not trading: the quickstart's currency, market, account,
// credit and resolve calls are all gated at the admin floor (gateway/endpoints.go), so a
// trading-role key could only run step 4 (placing orders) and would be refused on the rest.
//
// Plain Node, no dependencies beyond what dashboard/node_modules already has (postgres.js, to
// create and drop the scratch database). Exits 0 on success, 1 naming the failing step on
// failure. Everything this script starts (clobberd, `next start`, the scratch database) is
// torn down at exit, success or failure.

import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import crypto from "node:crypto";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import postgres from "postgres";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const dashboardDir = path.resolve(__dirname, "..");
const repoRoot = path.resolve(dashboardDir, "..");

function log(step, msg) {
  console.log(`[e2e-signup] ${step}: ${msg}`);
}

class StepError extends Error {}

function fail(step, detail) {
  throw new StepError(`${step}: ${detail}`);
}

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address();
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

function randomHex(bytes) {
  return crypto.randomBytes(bytes).toString("hex");
}

// waitFor retries fn until it resolves or timeoutMs elapses; fn should throw (or reject) while
// not-yet-ready.
async function waitFor(name, fn, timeoutMs = 30000, intervalMs = 200) {
  const deadline = Date.now() + timeoutMs;
  let lastErr;
  while (Date.now() < deadline) {
    try {
      return await fn();
    } catch (err) {
      lastErr = err;
      await new Promise((r) => setTimeout(r, intervalMs));
    }
  }
  throw new Error(`timed out waiting for ${name}: ${lastErr}`);
}

const cleanups = [];
async function cleanupAll() {
  while (cleanups.length) {
    const fn = cleanups.pop();
    try {
      await fn();
    } catch (err) {
      console.error("[e2e-signup] cleanup step failed (continuing):", err);
    }
  }
}

// killProcess sends SIGTERM, waits briefly, then SIGKILL: used for both clobberd and
// `next start`, which otherwise outlive the script on a failing assertion.
function killProcess(child, exitedRef) {
  return async () => {
    if (exitedRef.value) return;
    child.kill("SIGTERM");
    await Promise.race([
      once(child, "exit"),
      new Promise((r) => setTimeout(r, 5000)),
    ]);
    if (!exitedRef.value) child.kill("SIGKILL");
  };
}

async function main() {
  const runStart = Date.now();

  // --- 1a. build clobberd ---
  log("build", "go build ./cmd/clobberd");
  const clobberdBin = path.join(os.tmpdir(), `clobberd-e2e-${process.pid}`);
  const build = spawnSync(
    "go",
    ["build", "-o", clobberdBin, "./cmd/clobberd"],
    { cwd: repoRoot, stdio: "inherit" },
  );
  if (build.status !== 0) {
    fail("build", `go build exited ${build.status}`);
  }
  cleanups.push(() => fs.rmSync(clobberdBin, { force: true }));

  // --- 1b. a scratch Postgres database, dropped at exit ---
  const baseDbUrl =
    process.env.DATABASE_URL || "postgres://localhost:5432/postgres?sslmode=disable";
  const scratchDbName = `clobber_e2e_${Date.now()}_${process.pid}`;
  log("db", `creating scratch database ${scratchDbName}`);
  {
    const adminSql = postgres(baseDbUrl, { max: 1, prepare: false });
    try {
      await adminSql.unsafe(`create database ${scratchDbName}`);
    } finally {
      await adminSql.end({ timeout: 5 });
    }
  }
  const scratchUrl = new URL(baseDbUrl);
  scratchUrl.pathname = `/${scratchDbName}`;
  const scratchDbUrl = scratchUrl.toString();
  cleanups.push(async () => {
    log("db", `dropping scratch database ${scratchDbName}`);
    const sql = postgres(baseDbUrl, { max: 1, prepare: false });
    try {
      await sql.unsafe(
        `select pg_terminate_backend(pid) from pg_stat_activity where datname = '${scratchDbName}' and pid <> pg_backend_pid()`,
      );
      await sql.unsafe(`drop database if exists ${scratchDbName}`);
    } finally {
      await sql.end({ timeout: 5 });
    }
  });

  // --- 2. clobberd -all-in-one, ephemeral ports pinned by us so nothing needs parsing them ---
  const journalDir = fs.mkdtempSync(
    path.join(os.tmpdir(), "clobber-e2e-journal-"),
  );
  cleanups.push(() => fs.rmSync(journalDir, { recursive: true, force: true }));
  const publicPort = await freePort();
  const cpPort = await freePort();
  const cpTokenDashboard = randomHex(32);
  const cpTokenRouter = randomHex(32);

  log(
    "all-in-one",
    `starting: router 127.0.0.1:${publicPort}, control plane 127.0.0.1:${cpPort}`,
  );
  const clobberd = spawn(
    clobberdBin,
    [
      "-all-in-one",
      "-journal",
      journalDir,
      "-listen",
      `127.0.0.1:${publicPort}`,
      "-cp-listen",
      `127.0.0.1:${cpPort}`,
      "-cp-token-dashboard",
      cpTokenDashboard,
      "-cp-token-router",
      cpTokenRouter,
    ],
    { cwd: repoRoot },
  );
  let clobberdOut = "";
  let clobberdErr = "";
  const clobberdExited = { value: null };
  clobberd.stdout.on("data", (d) => {
    clobberdOut += d.toString();
  });
  clobberd.stderr.on("data", (d) => {
    clobberdErr += d.toString();
  });
  clobberd.on("exit", (code, signal) => {
    clobberdExited.value = { code, signal };
  });
  cleanups.push(killProcess(clobberd, clobberdExited));

  const cpBaseUrl = `http://127.0.0.1:${cpPort}`;
  const routerBaseUrl = `http://127.0.0.1:${publicPort}`;

  await waitFor("clobberd -all-in-one", async () => {
    if (clobberdExited.value) {
      throw new Error(
        `clobberd exited early (code ${clobberdExited.value.code}): ${clobberdErr.slice(-2000)}`,
      );
    }
    const res = await fetch(`${cpBaseUrl}/cp/v1/fleet`, {
      headers: { Authorization: `Bearer ${cpTokenDashboard}` },
    });
    if (!res.ok) throw new Error(`control plane answered ${res.status}`);
  });
  // The printed line is a sanity check on the tokens actually taking effect, not the mechanism
  // this script depends on for the address (which it pinned itself above).
  if (!clobberdOut.includes(`all-in-one: control plane ${cpBaseUrl}`)) {
    fail(
      "all-in-one",
      `expected the printed control plane line to name ${cpBaseUrl}, got:\n${clobberdOut}`,
    );
  }
  log("all-in-one", "control plane and router ready");

  // --- 3. build and start the dashboard against it ---
  const authSecret = randomHex(32);
  const e2eLoginSecret = randomHex(32);
  const dashboardKek = randomHex(32);
  const dashboardEnv = {
    ...process.env,
    DATABASE_URL: scratchDbUrl,
    AUTH_SECRET: authSecret,
    E2E_LOGIN_SECRET: e2eLoginSecret,
    CP_URL: cpBaseUrl,
    CP_TOKEN: cpTokenDashboard,
    CELL_API_URL: routerBaseUrl,
    DASHBOARD_KEK: dashboardKek,
  };
  const nextBin = path.join(dashboardDir, "node_modules", ".bin", "next");

  log("dashboard", "next build");
  const nextBuild = spawnSync(nextBin, ["build"], {
    cwd: dashboardDir,
    env: dashboardEnv,
    stdio: "inherit",
  });
  if (nextBuild.status !== 0) {
    fail("dashboard build", `next build exited ${nextBuild.status}`);
  }

  const dashboardPort = await freePort();
  log("dashboard", `next start on 127.0.0.1:${dashboardPort}`);
  const nextStart = spawn(
    nextBin,
    ["start", "-p", String(dashboardPort), "-H", "127.0.0.1"],
    { cwd: dashboardDir, env: dashboardEnv },
  );
  let nextErr = "";
  const nextExited = { value: null };
  nextStart.stderr.on("data", (d) => {
    nextErr += d.toString();
  });
  nextStart.on("exit", (code, signal) => {
    nextExited.value = { code, signal };
  });
  cleanups.push(killProcess(nextStart, nextExited));

  const dashboardBaseUrl = `http://127.0.0.1:${dashboardPort}`;
  await waitFor("next start", async () => {
    if (nextExited.value) {
      throw new Error(
        `next start exited early (code ${nextExited.value.code}): ${nextErr.slice(-2000)}`,
      );
    }
    const res = await fetch(dashboardBaseUrl + "/api/auth/csrf");
    if (!res.ok) throw new Error(`dashboard answered ${res.status}`);
  });
  log("dashboard", "up");

  // --- 4. sign in through the test-only credentials provider, zero operator involved ---
  const signupStart = Date.now();
  const login = "e2e-signup";

  log("signin", "GET csrf token");
  const csrfRes = await fetch(dashboardBaseUrl + "/api/auth/csrf");
  const csrfCookies = csrfRes.headers.getSetCookie().map((c) => c.split(";")[0]);
  const { csrfToken } = await csrfRes.json();
  if (!csrfToken) fail("signin", "no csrfToken in /api/auth/csrf response");

  log("signin", `POST the credentials callback as ${login}`);
  const callbackRes = await fetch(dashboardBaseUrl + "/api/auth/callback/e2e", {
    method: "POST",
    redirect: "manual",
    headers: {
      "Content-Type": "application/x-www-form-urlencoded",
      Cookie: csrfCookies.join("; "),
    },
    body: new URLSearchParams({ csrfToken, login, secret: e2eLoginSecret }),
  });
  const sessionCookies = callbackRes.headers
    .getSetCookie()
    .map((c) => c.split(";")[0]);
  if (sessionCookies.length === 0) {
    const body = await callbackRes.text().catch(() => "");
    fail(
      "signin",
      `credentials callback answered ${callbackRes.status} with no session cookie: ${body}`,
    );
  }
  const cookieHeader = [...csrfCookies, ...sessionCookies].join("; ");

  const sessionRes = await fetch(dashboardBaseUrl + "/api/auth/session", {
    headers: { Cookie: cookieHeader },
  });
  const session = await sessionRes.json();
  if (!session?.login) {
    fail("signin", `no session after sign-in: ${JSON.stringify(session)}`);
  }
  log("signin", `signed in as ${session.login}`);

  // --- 5. create a sandbox environment, mint a key ---
  log("provision", "creating a sandbox environment");
  const provisionRes = await fetch(dashboardBaseUrl + "/api/e2e/provision", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: cookieHeader,
      Authorization: `Bearer ${e2eLoginSecret}`,
    },
    body: JSON.stringify({ envName: "E2E sandbox" }),
  });
  const provisioned = await provisionRes.json();
  if (!provisionRes.ok || !provisioned.envId) {
    fail("provision", `status ${provisionRes.status}: ${JSON.stringify(provisioned)}`);
  }
  log(
    "provision",
    `environment ${provisioned.envId}`,
  );

  // An admin-role key: the quickstart's currency, market, account, credit and resolve calls are
  // all gated at RequireRole(RoleAdmin, ...) in gateway/endpoints.go, so a trading-role key
  // could only run the order-placement call and would be refused on the rest.
  log("key", "minting an admin key");
  const keyRes = await fetch(dashboardBaseUrl + "/api/e2e/key", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Cookie: cookieHeader,
      Authorization: `Bearer ${e2eLoginSecret}`,
    },
    body: JSON.stringify({ envId: provisioned.envId, role: "admin" }),
  });
  const minted = await keyRes.json();
  if (!keyRes.ok || !minted?.key?.secret) {
    fail("key", `status ${keyRes.status}: ${JSON.stringify(minted)}`);
  }
  const apiKey = minted.key.secret;
  if (!apiKey.startsWith("ck_")) {
    fail("key", `minted key lacks the documented ck_ prefix: ${apiKey}`);
  }
  log("key", `minted ${minted.key.id}`);

  // --- 6. the documented quickstart, verbatim, against the router's public listener ---
  async function call(method, p, { account, idempotencyKey, body } = {}) {
    const headers = { Authorization: `Bearer ${apiKey}` };
    if (body) headers["Content-Type"] = "application/json";
    if (account) headers["Clobber-Account"] = account;
    if (idempotencyKey) headers["Idempotency-Key"] = idempotencyKey;
    const res = await fetch(routerBaseUrl + p, { method, headers, body });
    const text = await res.text();
    let json = null;
    try {
      json = text ? JSON.parse(text) : null;
    } catch {
      // left null; callers that need the body see it in the failure message via got.text
    }
    return { status: res.status, json, text, headers: res.headers };
  }
  function assertShape(step, got, wantStatus, checks) {
    if (got.status !== wantStatus) {
      fail(
        `quickstart:${step}`,
        `status ${got.status}, want ${wantStatus}: ${got.text}`,
      );
    }
    for (const [field, want] of Object.entries(checks)) {
      const val = field
        .split(".")
        .reduce((o, k) => (o == null ? o : o[k]), got.json);
      if (val !== want) {
        fail(
          `quickstart:${step}`,
          `${field} = ${JSON.stringify(val)}, want ${JSON.stringify(want)}: ${got.text}`,
        );
      }
    }
  }

  log("quickstart", "1. configure the settlement currency");
  // The key was just minted through the control plane, which indexes it into the routing
  // table the router long-polls for; the router can lag that by up to a couple of the control
  // plane's long-poll cycles, so the very first call may still see the router's stale table and
  // answer invalid_api_key (401) for a fresh key that is entirely valid. Retried here, on this
  // one call only: every call after it is against a key the router has already proven it knows.
  const currency = await waitFor(
    "the router to learn the freshly minted key",
    async () => {
      const got = await call("POST", "/v1/currencies", {
        body: JSON.stringify({ code: "USDC", scale: 2 }),
      });
      if (got.status === 401) throw new Error(`still 401: ${got.text}`);
      return got;
    },
    10000,
    250,
  );
  assertShape("currency", currency, 201, { code: "USDC", scale: 2 });
  if (!currency.json.created_at) {
    fail("quickstart:currency", `missing created_at: ${currency.text}`);
  }
  const firstAckMs = Date.now() - signupStart;

  log("quickstart", "2. create a market");
  const market = await call("POST", "/v1/markets", {
    body: JSON.stringify({
      symbol: "WILL-IT-RAIN-BA",
      kind: "binary",
      tick_size: "0.01",
      settlement_currency: "USDC",
    }),
  });
  assertShape("market", market, 201, {
    symbol: "WILL-IT-RAIN-BA",
    status: "open",
    tick_size: "0.01",
    lot_size: "1",
    min_price: "0.00",
    max_price: "1.00",
  });
  if (!market.json.id?.startsWith("mkt_")) {
    fail("quickstart:market", `id lacks the documented prefix: ${market.text}`);
  }

  log("quickstart", "3. create two accounts and fund them");
  const alice = await call("POST", "/v1/accounts", {
    body: JSON.stringify({ reference: "user_alice" }),
  });
  assertShape("alice", alice, 201, { reference: "user_alice" });
  if (!alice.json.id?.startsWith("acc_")) {
    fail("quickstart:alice", `id lacks the documented prefix: ${alice.text}`);
  }
  const aliceCredit = await call("POST", `/v1/accounts/${alice.json.id}/credits`, {
    body: JSON.stringify({ currency: "USDC", amount: "1000.00" }),
  });
  if (aliceCredit.status !== 201) {
    fail("quickstart:alice-credit", `status ${aliceCredit.status}: ${aliceCredit.text}`);
  }

  const bob = await call("POST", "/v1/accounts", {
    body: JSON.stringify({ reference: "user_bob" }),
  });
  assertShape("bob", bob, 201, { reference: "user_bob" });
  const bobCredit = await call("POST", `/v1/accounts/${bob.json.id}/credits`, {
    body: JSON.stringify({ currency: "USDC", amount: "1000.00" }),
  });
  if (bobCredit.status !== 201) {
    fail("quickstart:bob-credit", `status ${bobCredit.status}: ${bobCredit.text}`);
  }

  log("quickstart", "4. send a resting bid");
  const bidBody = JSON.stringify({
    market: "WILL-IT-RAIN-BA",
    side: "buy",
    type: "limit",
    price: "0.61",
    qty: "250",
  });
  const bid = await call("POST", "/v1/orders", {
    account: alice.json.id,
    idempotencyKey: "7f3c1a90-bid-1",
    body: bidBody,
  });
  assertShape("bid", bid, 201, {
    status: "open",
    filled_qty: "0",
    remaining_qty: "250",
    price: "0.61",
    qty: "250",
  });

  const aliceHeld = await call("GET", `/v1/accounts/${alice.json.id}/balances`);
  if (
    aliceHeld.status !== 200 ||
    aliceHeld.json.balances?.[0]?.held !== "152.50" ||
    aliceHeld.json.balances?.[0]?.available !== "847.50"
  ) {
    fail("quickstart:alice-held", `unexpected hold while resting: ${aliceHeld.text}`);
  }

  log("quickstart", "5. cross it from the other account");
  const crossBody = JSON.stringify({
    market: "WILL-IT-RAIN-BA",
    side: "sell",
    type: "limit",
    price: "0.61",
    qty: "250",
  });
  const cross = await call("POST", "/v1/orders", { account: bob.json.id, body: crossBody });
  assertShape("cross", cross, 201, {
    status: "filled",
    filled_qty: "250",
    avg_fill_price: "0.6100",
    fees_paid: "0.00",
  });
  if (
    cross.json.fills?.length !== 1 ||
    cross.json.fills[0].price !== "0.61" ||
    cross.json.fills[0].qty !== "250" ||
    cross.json.fills[0].liquidity !== "taker"
  ) {
    fail("quickstart:cross", `fill off the contract: ${cross.text}`);
  }

  const retried = await call("POST", "/v1/orders", {
    account: alice.json.id,
    idempotencyKey: "7f3c1a90-bid-1",
    body: bidBody,
  });
  if (retried.status !== 201) {
    fail("quickstart:retry", `status ${retried.status}, want the original 201: ${retried.text}`);
  }
  if (retried.headers.get("Clobber-Idempotent-Replay") !== "true") {
    fail("quickstart:retry", "missing Clobber-Idempotent-Replay: true");
  }
  if (retried.text !== bid.text) {
    fail(
      "quickstart:retry",
      `retried ack is not byte-identical to the original:\n got ${retried.text}\nwant ${bid.text}`,
    );
  }

  log("quickstart", "6. resolve and settle");
  const resolved = await call("POST", "/v1/markets/WILL-IT-RAIN-BA/resolve", {
    body: JSON.stringify({ outcome: "yes" }),
  });
  assertShape("resolve", resolved, 200, { status: "settled" });

  const aliceFinal = await call("GET", `/v1/accounts/${alice.json.id}/balances`);
  const bobFinal = await call("GET", `/v1/accounts/${bob.json.id}/balances`);
  if (
    aliceFinal.json.balances?.[0]?.available !== "1097.50" ||
    aliceFinal.json.balances?.[0]?.total !== "1097.50" ||
    aliceFinal.json.balances?.[0]?.held !== "0.00"
  ) {
    fail("quickstart:final", `alice off the contract's arithmetic: ${aliceFinal.text}`);
  }
  if (
    bobFinal.json.balances?.[0]?.available !== "902.50" ||
    bobFinal.json.balances?.[0]?.held !== "0.00"
  ) {
    fail("quickstart:final", `bob off conservation: ${bobFinal.text}`);
  }

  const totalMs = Date.now() - runStart;
  console.log(
    `[e2e-signup] OK: signup to first ack in ${firstAckMs}ms, full run ${totalMs}ms`,
  );
}

main()
  .then(async () => {
    await cleanupAll();
    process.exit(0);
  })
  .catch(async (err) => {
    console.error(
      `[e2e-signup] FAILED: ${err instanceof Error ? err.message : err}`,
    );
    await cleanupAll();
    process.exit(1);
  });

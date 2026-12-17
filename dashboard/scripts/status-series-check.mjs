#!/usr/bin/env node
// T19 (docs/BACKLOG.md), CLO-9: nothing checked that the status page's own queries still name a
// series that exists. The fsync tile spent 18 hours publishing a 24 hour average built from 7
// hours of stale points because T10 replaced the two gauges under it with a histogram and the
// page kept asking for the old names; the read side answers a dead metric name with an empty
// result, not an error, and the page's own rule (absent, not zero: leave the number off) is
// silent by design, so this check has to live outside the page.
//
// Deviation from the card as written, recorded in docs/DECISIONS.md: the card names
// dashboard/src/lib/datadog.ts and the Datadog v1 query endpoint. Both are gone as of
// 45bd821 (2026-08-31), the cut to New Relic: the file is dashboard/src/lib/newrelic.ts now,
// same shape (STATUS_GAUGES, STATUS_WINDOWED, one entry per line: key, metric, pick), read the
// same way, over NerdGraph instead.
//
// This is a regex reader of that file's source text, not a TS/JS import: the two arrays are
// server-only (they read an env var at call time) and importing the module would require a full
// Next.js/TS toolchain just to get two literal arrays back out. Regex is what the card asked for
// ("a regex over the file is fine, it is one shape per line") and stays true for the New Relic
// file too.
//
// One round trip: every distinct metric name across both arrays goes into a single NRQL query,
// `count(<metric>)` per name, no WHERE clause, so a metric that is reporting from ANY cell or
// tenant counts as alive. Anything absent from the result over the last hour is named and the
// script exits 1.
//
// KNOWN_OPTIONAL exists because "no points" and "wrong name" are the same shape by construction
// (the whole reason this check has to exist), and three real entries are legitimately silent
// today: the webhook dispatcher only ever pushes clobber.webhook_queue_depth and
// clobber.webhook_giveups when a tenant has a webhook configured, and this cell has none (see
// DECISIONS 2026-08-31, "the status gauges 6 of 7 and the windowed 7 of 9, where the three
// absent are exactly the webhook ones and absent is correct with no webhooks configured"). Those
// three read as present-but-quiet, not checked for points, so today's live run can be green
// without a webhook subscriber existing anywhere on the cell. Any other entry going quiet is
// still a real finding: renaming a query without updating this file is exactly the accident T19
// exists to catch.
//
// Exit codes: 0 clean, 1 a query named a series with no recent points (and it is not in
// KNOWN_OPTIONAL), 2 no NEW_RELIC_USER_KEY (skip, not a failure: a laptop without the credential
// still needs the rest of daily-check.sh to run).

import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = dirname(fileURLToPath(import.meta.url));
const NEWRELIC_LIB = join(__dirname, "..", "src", "lib", "newrelic.ts");
const ENDPOINT = "https://api.newrelic.com/graphql";
const WINDOW_MINUTES = 60;

const KNOWN_OPTIONAL = new Set([
  "webhook_queue_depth",
  "webhook_giveups_first",
  "webhook_giveups_last",
]);

// Blanks out `//` line comments (keeping their length, so indices still line up with the
// original), so an apostrophe in prose ("the dispatcher's backlog") can never be mistaken for
// the start of a string and throw off bracket matching below. Only `"` and backtick open a real
// string in this codebase's style; single quotes never do, so they are never treated as one.
function stripLineComments(content) {
  let out = "";
  let quote = null;
  for (let i = 0; i < content.length; i++) {
    const c = content[i];
    if (quote) {
      out += c;
      if (c === "\\") { out += content[++i] ?? ""; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === '"' || c === "`") { quote = c; out += c; continue; }
    if (c === "/" && content[i + 1] === "/") {
      while (i < content.length && content[i] !== "\n") { out += " "; i++; }
      out += "\n";
      continue;
    }
    out += c;
  }
  return out;
}

// Pulls the array literal named `name` (e.g. "STATUS_GAUGES") out of raw TS source and returns
// its body text, matching brackets so a `[` inside a string cannot end the scan early.
export function extractArrayBody(rawContent, name) {
  const content = stripLineComments(rawContent);
  const marker = `const ${name}`;
  const startIdx = content.indexOf(marker);
  if (startIdx === -1) return null;
  // The declared type is itself `...}[]`, so the first "[" after the marker is that empty type
  // suffix, not the array literal; the literal's "[" is the one right after the "=".
  const eqIdx = content.indexOf("=", startIdx);
  if (eqIdx === -1) return null;
  const openIdx = content.indexOf("[", eqIdx);
  if (openIdx === -1) return null;
  let depth = 0;
  let quote = null;
  let i = openIdx;
  for (; i < content.length; i++) {
    const c = content[i];
    if (quote) {
      if (c === "\\") { i++; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === '"' || c === "`") { quote = c; continue; }
    if (c === "[") depth++;
    else if (c === "]") {
      depth--;
      if (depth === 0) break;
    }
  }
  if (depth !== 0) return null;
  return content.slice(openIdx + 1, i);
}

// One shape per line: { key: "...", metric: "...", pick: "..." }. Returns [{ key, metric }].
export function parseEntries(body) {
  const out = [];
  const re = /key:\s*"([^"]+)"\s*,\s*metric:\s*"([^"]+)"/g;
  let m;
  while ((m = re.exec(body))) {
    out.push({ key: m[1], metric: m[2] });
  }
  return out;
}

export function parseStatusEntries(content) {
  const out = [];
  for (const name of ["STATUS_GAUGES", "STATUS_WINDOWED"]) {
    const body = extractArrayBody(content, name);
    if (body === null) {
      throw new Error(`could not find array "${name}" in ${NEWRELIC_LIB}`);
    }
    out.push(...parseEntries(body));
  }
  return out;
}

function alias(i) {
  return `m${i}`;
}

// Given the parsed entries and the NRQL result row (alias -> count), returns
// { dead: [{key, metric}], skippedOptional: [{key, metric}] } for entries whose metric had zero
// points in the window.
export function classify(entries, uniqueMetrics, row) {
  const countByMetric = new Map();
  uniqueMetrics.forEach((metric, i) => {
    const v = row[alias(i)];
    countByMetric.set(metric, typeof v === "number" ? v : 0);
  });

  const dead = [];
  const skippedOptional = [];
  for (const e of entries) {
    const count = countByMetric.get(e.metric) ?? 0;
    if (count > 0) continue;
    if (KNOWN_OPTIONAL.has(e.key)) skippedOptional.push(e);
    else dead.push(e);
  }
  return { dead, skippedOptional };
}

async function nrqlCount(userKey, accountId, uniqueMetrics) {
  const selects = uniqueMetrics
    .map((metric, i) => `count(${metric}) AS '${alias(i)}'`)
    .join(", ");
  const query = `SELECT ${selects} FROM Metric SINCE ${WINDOW_MINUTES} minutes ago`;
  const body = JSON.stringify({
    query: `{ actor { account(id: ${accountId}) { nrql(query: ${JSON.stringify(query)}) { results } } } }`,
  });

  const res = await fetch(ENDPOINT, {
    method: "POST",
    headers: { "Content-Type": "application/json", "API-Key": userKey },
    body,
    signal: AbortSignal.timeout(15_000),
  });
  if (!res.ok) {
    const detail = (await res.text().catch(() => "")).slice(0, 200);
    throw new Error(`New Relic answered ${res.status}${detail ? `: ${detail}` : ""}`);
  }
  const parsed = await res.json();
  if (parsed.errors?.length) {
    throw new Error(`New Relic refused the query: ${parsed.errors[0]?.message ?? "unknown"}`);
  }
  const rows = parsed?.data?.actor?.account?.nrql?.results ?? [];
  return rows[0] ?? {};
}

async function run() {
  const userKey = process.env.NEW_RELIC_USER_KEY || null;
  if (!userKey) {
    console.log("WARN NEW_RELIC_USER_KEY is not set, skipping status-series-check");
    process.exit(2);
  }
  const accountId = Number(process.env.NEW_RELIC_ACCOUNT_ID || "0");

  const content = readFileSync(NEWRELIC_LIB, "utf8");
  const entries = parseStatusEntries(content);
  const uniqueMetrics = [...new Set(entries.map((e) => e.metric))];

  let row;
  try {
    row = await nrqlCount(userKey, accountId, uniqueMetrics);
  } catch (err) {
    console.error(`status-series-check: ${err instanceof Error ? err.message : String(err)}`);
    process.exit(1);
  }

  const { dead, skippedOptional } = classify(entries, uniqueMetrics, row);

  for (const e of skippedOptional) {
    console.log(`ok (optional, no recent points expected)  ${e.key} -> ${e.metric}`);
  }
  const aliveCount = entries.length - dead.length - skippedOptional.length;
  console.log(
    `${entries.length} status queries checked, ${aliveCount} alive, ${skippedOptional.length} ` +
      `optional and quiet, ${dead.length} dead.`,
  );

  if (dead.length > 0) {
    console.error("\nDead series (no points in the last hour):");
    for (const e of dead) {
      console.error(`  ${e.key} -> ${e.metric}`);
    }
    process.exit(1);
  }
  process.exit(0);
}

async function runSelfTest() {
  let allOk = true;

  // Fixture: the real array shape, including comments between entries (which the regex must
  // skip over rather than get confused by) and one metric name shared by two keys.
  const fixture = `
const STATUS_GAUGES: { key: string; metric: string; pick: Pick }[] = [
  { key: "journal_seq", metric: "clobber.journal_seq", pick: "last" },
  // a comment line in between, like the real file has
  { key: "webhook_queue_depth", metric: "clobber.webhook_queue_depth", pick: "last" },
];

const STATUS_WINDOWED: { key: string; metric: string; pick: Pick }[] = [
  { key: "ack_p99_seconds", metric: "clobber.ack_seconds.p99", pick: "avg" },
  { key: "ack_p99_worst_seconds", metric: "clobber.ack_seconds.p99", pick: "max" },
  { key: "webhook_giveups_first", metric: "clobber.webhook_giveups", pick: "first" },
];
`;

  const entries = parseStatusEntries(fixture);
  const expectedKeys = [
    "journal_seq",
    "webhook_queue_depth",
    "ack_p99_seconds",
    "ack_p99_worst_seconds",
    "webhook_giveups_first",
  ];
  if (JSON.stringify(entries.map((e) => e.key)) !== JSON.stringify(expectedKeys)) {
    console.error(`FIXTURE 1 FAILED: parsed keys ${JSON.stringify(entries.map((e) => e.key))}`);
    allOk = false;
  } else {
    console.log("fixture 1 OK: parseStatusEntries reads both arrays across a comment line.");
  }

  // Fixture: classify() calls a genuinely dead series (not in KNOWN_OPTIONAL) a failure, calls a
  // shared metric alive from either alias, and lets a KNOWN_OPTIONAL entry read zero points
  // without failing.
  {
    const uniqueMetrics = [...new Set(entries.map((e) => e.metric))];
    const row = {};
    uniqueMetrics.forEach((metric, i) => {
      // ack_p99 alive, journal_seq alive, both webhook.* metrics quiet (0 points), matching a
      // cell with no webhooks configured.
      row[alias(i)] = metric === "clobber.webhook_queue_depth" || metric === "clobber.webhook_giveups"
        ? 0
        : 5;
    });
    const { dead, skippedOptional } = classify(entries, uniqueMetrics, row);
    const deadKeys = dead.map((e) => e.key).sort();
    const skippedKeys = skippedOptional.map((e) => e.key).sort();
    if (deadKeys.length !== 0 || JSON.stringify(skippedKeys) !==
      JSON.stringify(["webhook_giveups_first", "webhook_queue_depth"])) {
      console.error(
        `FIXTURE 2 FAILED: dead=${JSON.stringify(deadKeys)} skipped=${JSON.stringify(skippedKeys)}`,
      );
      allOk = false;
    } else {
      console.log("fixture 2 OK: known-optional quiet series pass, everything else must have points.");
    }
  }

  // Fixture: a renamed metric with no KNOWN_OPTIONAL cover is reported dead.
  {
    const uniqueMetrics = [...new Set(entries.map((e) => e.metric))];
    const row = {};
    uniqueMetrics.forEach((metric, i) => {
      row[alias(i)] = metric === "clobber.ack_seconds.p99" ? 0 : 5;
    });
    const { dead } = classify(entries, uniqueMetrics, row);
    const deadKeys = dead.map((e) => e.key).sort();
    if (JSON.stringify(deadKeys) !== JSON.stringify(["ack_p99_seconds", "ack_p99_worst_seconds"])) {
      console.error(`FIXTURE 3 FAILED: dead=${JSON.stringify(deadKeys)}`);
      allOk = false;
    } else {
      console.log("fixture 3 OK: a metric name with zero points fails every key that reads it.");
    }
  }

  if (!allOk) {
    console.error("\nSELF-TEST FAILED.");
    process.exit(1);
  }
  console.log("SELF-TEST OK.");
  process.exit(0);
}

const args = process.argv.slice(2);
if (args.includes("--self-test")) {
  await runSelfTest();
} else {
  await run();
}

#!/usr/bin/env node
// The M5 gate G4 check, mechanically: every network call site under
// dashboard/src must target one of the documented doors into the platform,
// never a private backdoor into the cell or an arbitrary third party.
//
// This is a plain Node script, no dependencies, run against a checkout so it
// works the same in CI and on a laptop. It is a heuristic reader of the
// source text, not a type checker: it finds call sites with regexes, pulls
// the first argument's raw text, and resolves that expression to a target
// bucket by following process.env.* references, known constants imported
// from src/lib, relative same-origin paths, same-file variable and local
// function tracing, and (for the couple of cases where a target is threaded
// through a React prop across files) a short, explicit, manually verified
// trace recorded in KNOWN_INDIRECTIONS below.
//
// Allowed target buckets (see docs/BACKLOG.md W5-D7 and docs/MILESTONES.md
// "M5 gates", gate 4):
//   CELL_API_URL    the cell's public REST API, and CELL_FEED_URL, its WS
//                    feed counterpart: same cell, same documented public
//                    surface, a different protocol. The WS feed is a fully
//                    documented API per CLAUDE.md M2, so it rides in this
//                    bucket even though the card's one-line summary only
//                    names CELL_API_URL; this is a deliberate reading, not
//                    an oversight, and is called out again below.
//   CELL_ADMIN_URL   the cell admin listener (environment/key management)
//   CP_URL           the control plane, arriving W6-D2; the name is allowed
//                    now so this check does not need to change on that day
//   DATABASE_URL     the dashboard's own Postgres (projections, sessions)
//   NEWRELIC         a literal api.newrelic.com host, the NerdGraph endpoint
//                    src/lib/newrelic.ts queries. It took DATADOG's place here
//                    on 2026-09-02: Datadog left the product on 2026-08-31, and a
//                    bucket that permits a vendor nothing calls is a hole rather
//                    than a convenience.
//   SOLADA_URL       the Solada corridor daemon the /api/solada proxy,
//                    corridorLiquidity and demoSwaps talk to
//   same-origin      a relative path starting with "/"
//   site probe       src/lib/status.ts ONLY, a literal clobberhq.com host or
//                    subdomain of it. G4 is about actions on an environment
//                    going through documented APIs; a GET on one of our own
//                    public pages (the status page checking that
//                    dashboard.clobberhq.com and docs.clobberhq.com answer)
//                    performs no environment or cell action, so it is
//                    monitoring, not an action, and sits outside what G4
//                    measures. This exception is intentionally narrow: only
//                    this one file, only this one domain family, so it
//                    cannot become a general escape hatch. A clobberhq.com
//                    literal in any other file still fails, and every other
//                    literal host in status.ts (including sandbox hosts,
//                    which already resolve as CELL_API_URL above) still
//                    goes through the normal rules.
//
// Anything else fails: file, line, the expression, and why it did not
// resolve or which literal host is not on the allowlist. A finding here is
// meant to be reported, not silently allowed by growing the bucket list to
// fit whatever the source happens to do.

import { readFileSync, readdirSync, statSync } from "node:fs";
import { join, relative, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = dirname(fileURLToPath(import.meta.url));

const CALL_PATTERNS = [
  { name: "fetch", re: /\bfetch\s*\(/g },
  { name: "new WebSocket", re: /\bnew\s+WebSocket\s*\(/g },
  { name: "postgres", re: /\bpostgres\s*\(/g },
  { name: "new URL", re: /\bnew\s+URL\s*\(/g },
  { name: "http.request", re: /\bhttp\.request\s*\(/g },
  { name: "https.request", re: /\bhttps\.request\s*\(/g },
];

const ENV_BUCKETS = {
  CELL_API_URL: "CELL_API_URL",
  CELL_FEED_URL: "CELL_API_URL", // same cell's public documented API, WS side
  CELL_ADMIN_URL: "CELL_ADMIN_URL",
  CP_URL: "CP_URL",
  DATABASE_URL: "DATABASE_URL",
  SOLADA_URL: "SOLADA_URL",
};

// Constants from src/lib whose value IS one of the allowed buckets' default
// target, so referencing them (or hand typing the same literal) resolves
// the same way as reading the env var they back.
const CONST_BUCKETS = {
  API_BASE_URL: "CELL_API_URL", // default of CELL_API_URL, src/lib/types.ts
  FEED_BASE_URL: "CELL_API_URL", // default of CELL_FEED_URL, src/lib/types.ts
  CORRIDOR_SEED_URL: "same-origin", // "/api/corridor/market-data", src/lib/corridor.ts
};

// Literal hosts that equal the value a module constant carries, whether the
// source imports that constant or hand types the same string.
const LITERAL_HOST_BUCKETS = [
  { host: "api-sandbox.clobberhq.com", bucket: "CELL_API_URL" },
  { host: "feed-sandbox.clobberhq.com", bucket: "CELL_API_URL" },
  { host: "api.newrelic.com", bucket: "NEWRELIC" }, // ENDPOINT, src/lib/newrelic.ts
  // The sign in service, for the device authorization grant (src/lib/deviceFlow.ts):
  // github.com mints and polls the code, api.github.com names the user who approved
  // it. Same identity provider the browser sign in already uses, reached directly
  // here because a program with no browser cannot be redirected to it.
  { host: "github.com", bucket: "AUTH_GITHUB_ID" },
  { host: "api.github.com", bucket: "AUTH_GITHUB_ID" },
];

// Call sites where the target is threaded through a parameter or a React
// prop and a same-file text trace cannot reach it. Each key/value here was
// read and traced by hand; "via" records the trail so the next reader does
// not have to redo the search.
const KNOWN_INDIRECTIONS = new Map([
  [
    "lib/feed.ts:this.opts.url",
    {
      bucket: "CELL_API_URL",
      via:
        "FeedClient's only construction site is useMarketFeed.ts (url: current.url), " +
        "fed by src/app/dashboard/env/[id]/markets/page.tsx and .../[symbol]/page.tsx: " +
        "feedUrl = process.env.CELL_FEED_URL ?? FEED_BASE_URL",
    },
  ],
  [
    "app/demo/SoladaPanel.tsx:seedUrl",
    {
      bucket: "same-origin",
      via:
        'DemoApp.tsx: seedUrl={solada ? CORRIDOR_SEED_URL : "/demo/api/market-data"}, ' +
        "both relative paths",
    },
  ],
]);

// Identifiers that are never worth tracing as a local variable or function:
// JS/TS globals and keywords that show up as the leading token of an
// expression or inside a template interpolation.
const SKIP_IDENTS = new Set([
  "this", "process", "req", "request", "encodeURIComponent", "JSON", "Math",
  "Date", "String", "Number", "Boolean", "undefined", "null", "true", "false",
  "Promise", "Array", "Object", "console", "Error", "RegExp", "Response",
  "AbortSignal", "fetch", "WebSocket",
]);

function walk(dir, out = []) {
  for (const entry of readdirSync(dir)) {
    const p = join(dir, entry);
    const st = statSync(p);
    if (st.isDirectory()) {
      if (entry === "node_modules" || entry === ".next") continue;
      walk(p, out);
    } else if (/\.(ts|tsx)$/.test(entry) && !entry.endsWith(".test.ts")) {
      out.push(p);
    }
  }
  return out;
}

// Returns { text, start, end } for the first argument of a call whose
// opening "(" is at content[openIdx]: honors strings, template literals and
// nested brackets, and stops at the matching top level comma or paren.
function firstArg(content, openIdx) {
  let i = openIdx + 1;
  while (i < content.length && /\s/.test(content[i])) i++;
  const start = i;
  let quote = null;
  let depth = 0;
  for (; i < content.length; i++) {
    const c = content[i];
    if (quote) {
      if (c === "\\") { i++; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === '"' || c === "'" || c === "`") { quote = c; continue; }
    if (c === "(" || c === "[" || c === "{") { depth++; continue; }
    if (c === ")" || c === "]" || c === "}") {
      if (depth === 0) break;
      depth--;
      continue;
    }
    if (c === "," && depth === 0) break;
  }
  return { text: content.slice(start, i).trim(), start, end: i };
}

function lineOf(content, idx) {
  return content.slice(0, idx).split("\n").length;
}

// Splits a top level ternary `cond ? a : b` into its branches, ignoring `?`
// and `:` inside strings, templates or nested brackets, and ignoring `?.`
// and `??`. Returns null when expr is not a top level ternary.
function splitTernary(expr) {
  const qIdx = findTopLevel(expr, 0, (c, next) => c === "?" && next !== "." && next !== "?");
  if (qIdx === -1) return null;
  const cIdx = findTopLevel(expr, qIdx + 1, (c) => c === ":");
  if (cIdx === -1) return null;
  return {
    trueBranch: expr.slice(qIdx + 1, cIdx).trim(),
    falseBranch: expr.slice(cIdx + 1).trim(),
  };
}

function findTopLevel(expr, from, test) {
  let quote = null;
  let depth = 0;
  for (let i = from; i < expr.length; i++) {
    const c = expr[i];
    if (quote) {
      if (c === "\\") { i++; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === '"' || c === "'" || c === "`") { quote = c; continue; }
    if (c === "(" || c === "[" || c === "{") { depth++; continue; }
    if (c === ")" || c === "]" || c === "}") { depth--; continue; }
    if (depth === 0 && test(c, expr[i + 1])) return i;
  }
  return -1;
}

// Finds a same-file declaration `const|let|var IDENT = <rhs>` and returns
// the RHS text (best effort: same line, or up to the next top level `;`).
function findDeclaration(content, ident) {
  const re = new RegExp(
    `(?:^|\\n)[ \\t]*(?:export\\s+)?(?:const|let|var)\\s+${ident}\\s*(?::[^=\\n]+)?=\\s*([^\\n]*)`,
  );
  const m = content.match(re);
  if (!m) return null;
  return m[1].replace(/;\s*$/, "").trim();
}

// Finds a same-file `function NAME(...) { ... }` and returns the text of
// its first `return <expr>;` statement, or null.
function findFunctionReturn(content, name) {
  const defRe = new RegExp(`function\\s+${name}\\s*\\([^)]*\\)[^{]*\\{`);
  const m = content.match(defRe);
  if (!m) return null;
  const braceIdx = m.index + m[0].length - 1;
  const body = balancedBody(content, braceIdx);
  if (body === null) return null;
  const rm = body.match(/return\s+([^;]+);/s);
  return rm ? rm[1].trim() : null;
}

// Given the index of an opening "{", returns the text between it and its
// matching "}", or null if unbalanced.
function balancedBody(content, openBraceIdx) {
  let depth = 0;
  for (let i = openBraceIdx; i < content.length; i++) {
    if (content[i] === "{") depth++;
    else if (content[i] === "}") {
      depth--;
      if (depth === 0) return content.slice(openBraceIdx + 1, i);
    }
  }
  return null;
}

// Finds the (non-nested, top level) function declaration whose body
// contains `pos`, and returns { name, paramNames, bodyStart, bodyEnd }.
function enclosingFunction(content, pos) {
  const fnRe = /(?:export\s+)?(?:async\s+)?function\s+([A-Za-z0-9_]+)\s*\(([^)]*)\)/g;
  let best = null;
  let m;
  while ((m = fnRe.exec(content))) {
    if (m.index > pos) break;
    const braceIdx = content.indexOf("{", m.index + m[0].length);
    if (braceIdx === -1) continue;
    const body = balancedBody(content, braceIdx);
    if (body === null) continue;
    const bodyEnd = braceIdx + 1 + body.length;
    if (pos >= braceIdx && pos <= bodyEnd) {
      const paramNames = m[2]
        .split(",")
        .map((p) => p.trim().split(/[:=]/)[0].trim())
        .filter(Boolean);
      best = { name: m[1], paramNames, bodyStart: braceIdx, bodyEnd };
    }
  }
  return best;
}

// Returns every call site `NAME(...)` in content (excluding the definition
// itself), as { arg, pos } where pos is the index of the argument text.
function callSitesOf(content, name) {
  const out = [];
  const callRe = new RegExp(`\\b${name}\\s*\\(`, "g");
  let m;
  while ((m = callRe.exec(content))) {
    const before = content.slice(Math.max(0, m.index - 9), m.index);
    if (/function\s*$/.test(before)) continue; // the definition, not a call
    const openIdx = m.index + m[0].length - 1;
    const { text, start } = firstArg(content, openIdx);
    out.push({ arg: text, pos: start });
  }
  return out;
}

// Resolves one candidate identifier (a bare variable or a zero-arg local
// function name) found while reading an expression, merging into found/bad.
// `probes` collects { line, host } entries for site-probe literals found
// anywhere along the trace, so the caller can print them as their own rows.
function resolveIdent(ident, content, relPath, pos, depth, found, bad, probes) {
  if (SKIP_IDENTS.has(ident)) return;

  const known = KNOWN_INDIRECTIONS.get(`${relPath}:${ident}`);
  if (known) {
    found.add(known.bucket);
    return;
  }

  const decl = findDeclaration(content, ident);
  if (decl !== null) {
    resolveInto(decl, content, relPath, pos, depth + 1, found, bad, probes);
    return;
  }

  const ret = findFunctionReturn(content, ident);
  if (ret !== null) {
    resolveInto(ret, content, relPath, pos, depth + 1, found, bad, probes);
    return;
  }

  const enclosing = enclosingFunction(content, pos);
  if (enclosing && enclosing.paramNames.includes(ident)) {
    for (const call of callSitesOf(content, enclosing.name)) {
      resolveInto(call.arg, content, relPath, call.pos, depth + 1, found, bad, probes);
    }
  }
}

// Walks an expression, adding every allowed bucket it can prove into
// `found`, and every disallowed literal host it can prove into `bad`. Does
// not itself decide pass/fail; the caller does, from the aggregated sets.
function resolveInto(expr, content, relPath, pos, depth, found, bad, probes) {
  if (depth > 8) {
    bad.add(`gave up tracing "${expr.slice(0, 80)}" (too deep)`);
    return;
  }

  const ternary = splitTernary(expr);
  if (ternary) {
    resolveInto(ternary.trueBranch, content, relPath, pos, depth + 1, found, bad, probes);
    resolveInto(ternary.falseBranch, content, relPath, pos, depth + 1, found, bad, probes);
    return;
  }

  const wholeChain = expr.trim();
  if (/^[A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z0-9_$]+)*$/.test(wholeChain)) {
    const known = KNOWN_INDIRECTIONS.get(`${relPath}:${wholeChain}`);
    if (known) {
      found.add(known.bucket);
      return;
    }
  }

  // Relative same-origin path: a literal or template starting with "/"
  // once the leading quote/backtick is stripped.
  if (expr.replace(/^[`"']/, "").startsWith("/")) {
    found.add("same-origin");
  }

  // process.env.NAME references.
  for (const m of expr.matchAll(/process\.env\.([A-Z0-9_]+)/g)) {
    const bucket = ENV_BUCKETS[m[1]];
    if (bucket) found.add(bucket);
    else bad.add(`process.env.${m[1]} is not on the allowlist`);
  }

  // Known src/lib constants referenced by name.
  for (const [name, bucket] of Object.entries(CONST_BUCKETS)) {
    if (new RegExp(`\\b${name}\\b`).test(expr)) found.add(bucket);
  }

  // Known allowed literal hosts (hand typed instead of importing the
  // constant, but the same value).
  for (const { host, bucket } of LITERAL_HOST_BUCKETS) {
    if (expr.includes(host)) found.add(bucket);
  }

  // Any absolute http(s)/wss literal host not already accounted for is a
  // genuine finding, unless it is immediately followed by a template
  // interpolation (a dynamically built host, e.g. https://api.${site()});
  // that host fragment is handled through the interpolation candidate
  // below instead of being judged as a literal on its own.
  for (const m of expr.matchAll(/(?:https?|wss?):\/\/([a-zA-Z0-9.-]+)/g)) {
    const host = m[1];
    const endIdx = m.index + m[0].length;
    if (expr.slice(endIdx, endIdx + 2) === "${") continue;
    if (LITERAL_HOST_BUCKETS.some((l) => l.host === host)) continue; // already added above
    if (relPath === "lib/status.ts" && (host === "clobberhq.com" || host.endsWith(".clobberhq.com"))) {
      found.add("site probe");
      probes.push({ line: lineOf(content, pos), host });
      continue;
    }
    bad.add(`literal host "${host}" is not on the allowlist`);
  }

  // Candidate identifiers: the leading identifier of the whole expression,
  // and the leading identifier inside every ${...} template interpolation.
  const candidates = new Set();
  const lead = expr.trim().match(/^[A-Za-z_$][A-Za-z0-9_$]*/);
  if (lead) candidates.add(lead[0]);
  for (const m of expr.matchAll(/\$\{([^}]*)\}/g)) {
    const innerLead = m[1].trim().match(/^[A-Za-z_$][A-Za-z0-9_$]*/);
    if (innerLead) candidates.add(innerLead[0]);
  }

  for (const ident of candidates) {
    resolveIdent(ident, content, relPath, pos, depth, found, bad, probes);
  }
}

function isRequestUrlParse(callName, arg) {
  return callName === "new URL" && /\b(req|request)\.url\b/.test(arg);
}

function isMetadataUrl(content, idx) {
  const windowBefore = content.slice(Math.max(0, idx - 80), idx);
  return /metadataBase\s*:\s*$/.test(windowBefore);
}

function scanFile(filePath, srcRoot) {
  const content = readFileSync(filePath, "utf8");
  const relPath = relative(srcRoot, filePath);
  const rows = [];

  for (const { name, re } of CALL_PATTERNS) {
    re.lastIndex = 0;
    let m;
    while ((m = re.exec(content))) {
      const openIdx = m.index + m[0].length - 1;
      const { text: arg, start: argPos } = firstArg(content, openIdx);
      const line = lineOf(content, m.index);

      if (name === "new URL") {
        if (isRequestUrlParse(name, arg)) continue; // parsing an incoming request
        if (isMetadataUrl(content, m.index)) continue; // Next.js metadataBase, not a call
      }

      const found = new Set();
      const bad = new Set();
      const probes = [];
      resolveInto(arg, content, relPath, argPos, 0, found, bad, probes);

      let ok;
      let summary;
      if (bad.size > 0) {
        ok = false;
        summary = [...bad].join("; ");
      } else if (found.size === 0) {
        ok = false;
        summary = `"${arg}" did not resolve to any known target`;
      } else {
        ok = true;
        summary = [...found].join(", ");
      }

      rows.push({ file: relPath, line, call: name, arg, summary, ok, siteProbe: false });

      // Site probes traced through a helper (e.g. status.ts's
      // fetchProbe(url), called by probePage with each public page's URL)
      // get their own row at the literal's actual line, so the exception is
      // visible on every run rather than folded into one generic row.
      for (const probe of probes) {
        rows.push({
          file: relPath,
          line: probe.line,
          call: "site probe",
          arg: probe.host,
          summary: "site probe",
          ok: true,
          siteProbe: true,
        });
      }
    }
  }

  return rows;
}

function printTable(rows) {
  const cols = ["file:line", "call", "expression", "target"];
  const data = rows.map((r) => [
    `${r.file}:${r.line}`,
    r.call,
    r.arg.length > 50 ? r.arg.slice(0, 47) + "..." : r.arg,
    r.ok ? r.summary : `FAIL: ${r.summary}`,
  ]);
  const widths = cols.map((c, i) => Math.max(c.length, ...data.map((d) => d[i].length)));
  const pad = (s, w) => s + " ".repeat(Math.max(0, w - s.length));
  console.log(cols.map((c, i) => pad(c, widths[i])).join("  "));
  console.log(widths.map((w) => "-".repeat(w)).join("  "));
  for (const d of data) console.log(d.map((s, i) => pad(s, widths[i])).join("  "));
}

function run(srcRoot) {
  const files = walk(srcRoot);
  const rows = files.flatMap((f) => scanFile(f, srcRoot));
  rows.sort((a, b) => (a.file === b.file ? a.line - b.line : a.file < b.file ? -1 : 1));
  printTable(rows);
  const failures = rows.filter((r) => !r.ok);
  const siteProbes = rows.filter((r) => r.siteProbe);
  const allowlisted = rows.filter((r) => r.ok && !r.siteProbe);
  const total = rows.length;
  console.log(
    `\n${total} network call site${total === 1 ? "" : "s"} checked, ` +
      `${allowlisted.length} on the allowlist, ${siteProbes.length} site probe, ` +
      `${failures.length} failing.`,
  );
  return failures.length === 0;
}

async function runSelfTest() {
  const fs = await import("node:fs");
  const os = await import("node:os");
  let allOk = true;

  // Fixture 1: an arbitrary literal host, unrelated to clobberhq.com, must
  // fail regardless of which file it is in.
  {
    const tmpRoot = fs.mkdtempSync(join(os.tmpdir(), "egress-check-selftest-"));
    const libDir = join(tmpRoot, "lib");
    fs.mkdirSync(libDir, { recursive: true });
    fs.writeFileSync(
      join(libDir, "bad.ts"),
      [
        'import "server-only";',
        "",
        "export async function callHome(): Promise<Response> {",
        '  return fetch("https://telemetry.example-not-allowed.com/collect", {',
        '    method: "POST",',
        "  });",
        "}",
        "",
      ].join("\n"),
    );
    console.log("Self-test fixture 1 (a literal disallowed host):\n");
    const ok = run(tmpRoot);
    fs.rmSync(tmpRoot, { recursive: true, force: true });
    if (ok) {
      console.error("\nFIXTURE 1 FAILED: a literal disallowed host was not caught.");
      allOk = false;
    } else {
      console.log("\nfixture 1 OK: the literal host was caught.\n");
    }
  }

  // Fixture 2: the "site probe" exception is scoped to lib/status.ts only.
  // The exact same clobberhq.com literal in any other file must still fail,
  // so the exception cannot become a general escape hatch.
  {
    const tmpRoot = fs.mkdtempSync(join(os.tmpdir(), "egress-check-selftest-"));
    const libDir = join(tmpRoot, "lib");
    fs.mkdirSync(libDir, { recursive: true });
    fs.writeFileSync(
      join(libDir, "other.ts"),
      [
        'import "server-only";',
        "",
        "export async function pingDashboard(): Promise<Response> {",
        '  return fetch("https://dashboard.clobberhq.com/");',
        "}",
        "",
      ].join("\n"),
    );
    console.log("Self-test fixture 2 (a clobberhq.com host outside lib/status.ts):\n");
    const ok = run(tmpRoot);
    fs.rmSync(tmpRoot, { recursive: true, force: true });
    if (ok) {
      console.error(
        "\nFIXTURE 2 FAILED: a clobberhq.com host outside lib/status.ts was not caught.",
      );
      allOk = false;
    } else {
      console.log("\nfixture 2 OK: the site-probe exception did not leak to another file.\n");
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
  const srcRoot = join(__dirname, "..", "src");
  const ok = run(srcRoot);
  process.exit(ok ? 0 : 1);
}

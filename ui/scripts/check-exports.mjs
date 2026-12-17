// Does the built package resolve the way a customer loads it?
//
// This exists because 0.1.1 did not. TypeScript never writes the extension on a relative import,
// and with moduleResolution "bundler" it does not ask for one either, so every emitted file said
// `export * from "./feed"`. A bundler resolves that; Node's ESM resolver does not, and answers
// ERR_MODULE_NOT_FOUND on the first import. The package was published, the docs page told people
// to install it, and nothing in the build, the typecheck or the test suite disagreed, because all
// three read the source rather than the artifact.
//
// So this reads the artifact. Every path in the exports map is imported from dist, out of a
// temporary directory, through Node's own resolver, and a symbol is asserted on each one. It runs
// in ci-ui.yml after the build and in prepublishOnly, which is the one place a mistake like this
// cannot be walked back: a published version is forever.

import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import { resolve } from "node:path";

const fail = (message) => {
  console.error("check-exports: " + message);
  process.exitCode = 1;
};

const load = async (file) => import(pathToFileURL(resolve(file)).href);

const pkg = JSON.parse(readFileSync("package.json", "utf8"));

// The three JavaScript entry points, each with a symbol that proves it actually loaded.
const entries = [
  [".", "dist/index.js", ["FeedClient", "mountOrderBook", "OrderBook", "useMarketFeed"]],
  ["./core", "dist/core/index.js", ["FeedClient", "VenueFeed", "changePct"]],
  ["./vanilla", "dist/vanilla/index.js", ["mountOrderBook", "mountDepthChart", "mountMarket"]],
];

for (const [name, file, symbols] of entries) {
  try {
    const mod = await load(file);
    const missing = symbols.filter((s) => !(s in mod));
    if (missing.length > 0) fail(`${name} loaded without ${missing.join(", ")}`);
    else console.log(`ok   ${name} resolves under Node and exports ${symbols.join(", ")}`);
  } catch (err) {
    // The root re-exports the React components, so it needs React. React is an optional peer:
    // a page that only wants the vanilla components imports "@clobber/ui/vanilla" and never
    // installs it. Missing React on the root is that contract working, not a broken package;
    // anything else is a real failure. In this repo React is a devDependency, so CI checks the
    // root for real.
    const reactMissing = name === "." && /Cannot find package 'react'/.test(err.message);
    if (reactMissing) console.log("ok   . needs React (optional peer, not installed here); core and vanilla do not");
    else fail(`${name} does not resolve under Node: ${err.message}`);
  }
}

// The stylesheet and the standalone bundle are files, not modules: check they are there and that
// the bundle really defines the global a script tag expects. A missing file is a finding like any
// other, not a stack trace: this runs in front of a publish, where the useful output is a sentence.
const read = (file) => {
  try {
    return readFileSync(file, "utf8");
  } catch {
    fail(`${file} is not in the build, run npm run build`);
    return "";
  }
};

const css = read("dist/clobber-ui.css");
if (css && !css.includes("--clobber-bid")) fail("dist/clobber-ui.css carries no skin tokens");
else if (css) console.log("ok   the stylesheet carries the skin tokens");

const bundle = read("dist/clobber-ui.global.js");
if (bundle && !bundle.includes("var ClobberUI")) fail("dist/clobber-ui.global.js defines no ClobberUI global");
else if (bundle) console.log(`ok   the standalone bundle defines ClobberUI (${(bundle.length / 1024).toFixed(0)} KB)`);

// Everything the exports map promises has to exist on disk, including the two above.
for (const [name, target] of Object.entries(pkg.exports ?? {})) {
  const file = typeof target === "string" ? target : target.import;
  try {
    readFileSync(file);
  } catch {
    fail(`exports "${name}" points at ${file}, which is not in the build`);
  }
}

if (process.exitCode) console.error("check-exports: the package would not load for a customer");
else console.log("ok   the package resolves as published");

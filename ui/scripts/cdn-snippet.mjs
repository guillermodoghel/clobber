// Writes the gallery's install snippet from what is actually published.
//
// Two facts decide the shape of that snippet, and both were measured rather than assumed:
//
//   - `https://unpkg.com/@clobber/ui` is a 302 to the current version, cached for 60 seconds. A
//     URL whose bytes change cannot carry an integrity hash: the next publish would break every
//     page that pinned one. So the snippet names the version.
//   - The pinned file is served immutable (max-age one year) with `access-control-allow-origin: *`
//     by both unpkg and jsDelivr, and the two return byte-identical files, so one sha384 is valid
//     on either. The snippet uses jsDelivr, which is multi-CDN.
//
// The version it pins is the latest one on the registry, not the one in package.json: the page
// may only offer a reader something that answers today. Run it after a publish (`make gallery`
// runs it) and commit what it writes.

import { createHash } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";

const PAGE = new URL("../demo/index.html", import.meta.url).pathname;
const START = "<!-- cdn:start -->";
const END = "<!-- cdn:end -->";
const CDN = "https://cdn.jsdelivr.net/npm/@clobber/ui";

const arg = (name) => process.argv.find((a) => a.startsWith(`--${name}=`))?.split("=")[1];

async function latestPublished() {
  const pinned = arg("version");
  if (pinned) return pinned;
  const res = await fetch("https://registry.npmjs.org/@clobber%2Fui");
  if (!res.ok) throw new Error(`the registry answered ${res.status}`);
  return (await res.json())["dist-tags"].latest;
}

async function sri(url) {
  const res = await fetch(url);
  if (!res.ok) throw new Error(`${url} answered ${res.status}`);
  const body = Buffer.from(await res.arrayBuffer());
  return { hash: "sha384-" + createHash("sha384").update(body).digest("base64"), bytes: body };
}

const version = await latestPublished();
const js = await sri(`${CDN}@${version}/dist/clobber-ui.global.js`);
const css = await sri(`${CDN}@${version}/dist/clobber-ui.css`);

// The claim that one hash works on both CDNs is checked, not repeated.
const other = await sri(`https://unpkg.com/@clobber/ui@${version}/dist/clobber-ui.global.js`);
if (other.hash !== js.hash) throw new Error("unpkg and jsDelivr disagree on the bytes");

const e = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
const k = (s) => `<span class="c-k">${e(s)}</span>`;
const v = (s) => `<span class="c-s">${e(s)}</span>`;

// Cloudflare's Email Address Obfuscation reads `@clobber/ui@0.2.1` as an address and rewrites the
// URL into a `[email protected]` link with a decoder script, which leaves the page showing a
// broken URL to anyone without JavaScript and makes the edge permanently differ from the repo.
// The zone setting is a founder level change, so the snippet does not hand it a target: the URL
// is split into two text nodes at the version, which is invisible in the page, identical in
// textContent (so the copy button still copies the real URL) and not an address to a scanner.
const url = (s) => {
  const at = s.lastIndexOf("@");
  return at < 0 ? v(s) : v(s.slice(0, at)) + v(s.slice(at));
};

const snippet = [
  `${k("<link")} rel=${v('"stylesheet"')} href=${url(`"${CDN}@${version}/dist/clobber-ui.css"`)}`,
  `      integrity=${v(`"${css.hash}"`)} crossorigin=${v('"anonymous"')}${k(">")}`,
  `${k("<script")} src=${url(`"${CDN}@${version}/dist/clobber-ui.global.js"`)}`,
  `        integrity=${v(`"${js.hash}"`)} crossorigin=${v('"anonymous"')}${k("></script>")}`,
  "",
  `${k('<div')} id=${v('"market"')}${k("></div>")}`,
  "",
  k("<script>"),
  "  ClobberUI.mountMarket({",
  `    target: ${v('"#market"')},`,
  `    url: ${v('"wss://feed-sandbox.clobberhq.com"')},`,
  `    credential: { publishableKey: ${v('"pk_live_..."')} },`,
  `    market: ${v('"WILL-IT-RAIN-BA"')},`,
  "  });",
  k("</script>"),
].join("\n");

const page = readFileSync(PAGE, "utf8");
const a = page.indexOf(START);
const b = page.indexOf(END);
if (a < 0 || b < 0) throw new Error(`demo/index.html carries no ${START} ... ${END} block`);
const next = page.slice(0, a + START.length) + snippet + page.slice(b);

if (process.argv.includes("--check")) {
  if (next !== page) {
    console.error(`cdn-snippet: the install snippet is not ${version}, run make gallery`);
    process.exit(1);
  }
  console.log(`ok   the install snippet pins ${version} with its integrity hashes`);
} else {
  writeFileSync(PAGE, next);
  console.log(`wrote the install snippet: @clobber/ui@${version}, sha384 verified on jsDelivr and unpkg`);
}

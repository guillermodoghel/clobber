// The standalone build: one file a page can load with a script tag, no bundler and no npm.
//
// It is the same source the ESM package ships, with lightweight-charts folded in, because the
// alternative is asking a plain HTML page to resolve a bare specifier. React is not in here by
// design (see src/global.ts).
import { build } from "esbuild";
import { copyFileSync, writeFileSync } from "node:fs";
import { CSS } from "../dist/styles/css.js";

const result = await build({
  entryPoints: ["src/global.ts"],
  bundle: true,
  format: "iife",
  globalName: "ClobberUI",
  target: ["es2020"],
  outfile: "dist/clobber-ui.global.js",
  minify: true,
  sourcemap: false,
  legalComments: "none",
  metafile: true,
});

writeFileSync("dist/clobber-ui.css", CSS.trimStart());

// The gallery loads the bundle from beside itself rather than from ../dist, so demo/ is a static
// site root: `wrangler pages deploy demo` publishes it with no rewriting and no wrapper. Both
// copies are the build's output, and demo/clobber-ui.* is gitignored for that reason.
copyFileSync("dist/clobber-ui.global.js", "demo/clobber-ui.global.js");
copyFileSync("dist/clobber-ui.css", "demo/clobber-ui.css");

const out = result.metafile.outputs["dist/clobber-ui.global.js"];
console.log(`dist/clobber-ui.global.js  ${(out.bytes / 1024).toFixed(1)} KB minified`);
console.log(`dist/clobber-ui.css        ${(CSS.length / 1024).toFixed(1)} KB`);

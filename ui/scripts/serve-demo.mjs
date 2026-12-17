// Serves ui/ so the gallery at /demo/ can load /dist/ next to it. Static files, no dependency,
// no build server: the page is plain HTML and the bundle is already built.
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { extname, join, normalize } from "node:path";

const root = new URL("..", import.meta.url).pathname;
const port = Number(process.env.PORT ?? 5173);
const types = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json",
  ".map": "application/json",
};

createServer(async (req, res) => {
  const url = new URL(req.url ?? "/", "http://localhost");
  let path = normalize(decodeURIComponent(url.pathname));
  if (path === "/") path = "/demo/";
  // The demo folder is two pages now (the gallery and the share view), so a directory asks for
  // its index the way a static host answers it.
  if (!extname(path)) path = path.replace(/\/?$/, "/") + "index.html";
  if (path === "/clobber-ui.global.js" || path === "/clobber-ui.css") path = "/demo" + path;
  if (path.includes("..")) {
    res.writeHead(403).end("no");
    return;
  }
  try {
    const body = await readFile(join(root, path));
    res.writeHead(200, { "content-type": types[extname(path)] ?? "application/octet-stream" });
    res.end(body);
  } catch {
    res.writeHead(404, { "content-type": "text/plain" }).end("not found");
  }
}).listen(port, () => {
  console.log(`gallery on http://localhost:${port}/demo/`);
});

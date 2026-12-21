// Same-origin gateway for static site files, ordinary wallet RPC and public immutable bridge data.
import { createReadStream, existsSync, readFileSync, statSync } from "node:fs";
import { createServer } from "node:http";
import { basename, extname, join, resolve, sep } from "node:path";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import { pathToFileURL } from "node:url";

const types = {
  ".html": "text/html; charset=utf-8",
  ".json": "application/json",
  ".css": "text/css",
  ".js": "text/javascript",
  ".svg": "image/svg+xml",
  ".woff2": "font/woff2",
  ".png": "image/png",
};

export function createBridgeSite(work) {
  const load = (name) => JSON.parse(readFileSync(join(work, name)));
  const urls = {
    "/rpc/l1": load("sources.json").el1,
    "/rpc/l2": "http://127.0.0.1:" + load("sequencer-a/network.json").RPC.HTTPPort,
  };
  const store = load("store.json");
  const origin = store.Endpoint + "/" + store.Bucket + "/";
  const root = resolve("build/bridge-spa");
  return createServer(async (req, res) => {
    try {
      const url = new URL(req.url, "http://localhost");
      const rpc = urls[url.pathname];
      if (rpc || url.pathname.startsWith("/proofs/v1/")) {
        if (req.method !== (rpc ? "POST" : "GET")) {
          res.writeHead(405).end();
          return;
        }
        const target = rpc ?? new URL(url.pathname.slice("/proofs/".length), origin);
        const upstream = await fetch(
          target,
          rpc
            ? {
                method: "POST",
                body: Readable.toWeb(req),
                duplex: "half",
                headers: { "content-type": "application/json" },
              }
            : {},
        );
        res.writeHead(upstream.status, {
          "content-type": upstream.headers.get("content-type") ?? "application/octet-stream",
        });
        if (upstream.body) await pipeline(Readable.fromWeb(upstream.body), res);
        else res.end();
        return;
      }
      if (req.method !== "GET" && req.method !== "HEAD") {
        res.writeHead(405).end();
        return;
      }
      const name = decodeURIComponent(url.pathname);
      let file = resolve(root, "." + name);
      if (file !== root && !file.startsWith(root + sep)) {
        res.writeHead(404).end();
        return;
      }
      if (name === "/bridge-config.json") file = join(work, "site", "bridge-config.json");
      else if (!extname(basename(name))) file = join(root, "index.html");
      if (!existsSync(file) || !statSync(file).isFile()) {
        res.writeHead(404).end();
        return;
      }
      res.writeHead(200, {
        "content-type": types[extname(file)] ?? "application/octet-stream",
        "cache-control": "no-cache",
      });
      if (req.method === "HEAD") res.end();
      else await pipeline(createReadStream(file), res);
    } catch (error) {
      if (!res.headersSent) res.writeHead(502);
      res.end();
      console.error(error.message);
    }
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [work, port] = process.argv.slice(2);
  createBridgeSite(work).listen(Number(port), "127.0.0.1");
}

import "./build.mjs";
import { createServer } from "node:http";
import { createReadStream } from "node:fs";
import { stat } from "node:fs/promises";
import { extname, resolve, sep } from "node:path";
const mime = {
  ".vtt": "text/vtt",
  ".html": "text/html; charset=utf-8",
  ".woff2": "font/woff2",
  ".webp": "image/webp",
  ".js": "text/javascript",
  ".svg": "image/svg+xml",
  ".css": "text/css",
  ".mp4": "video/mp4",
  ".jpg": "image/jpeg",
};
const root = resolve("dist");
const port = Number(process.env.PORT || 4317);
createServer(async (req, res) => {
  const { pathname } = new URL(req.url, "http://localhost");
  if (pathname === "/thingus") {
    res.writeHead(302, { Location: "/thingus/" });
    return res.end();
  }
  if (pathname.startsWith("/api/")) {
    res.writeHead(503, { "Content-Type": "application/json" });
    return res.end(
      JSON.stringify({
        error: {
          message:
            "The preview has no connected server. Open the sample workspace to explore.",
        },
      }),
    );
  }
  const file = resolve(
    root,
    "." + pathname + (pathname.endsWith("/") ? "index.html" : ""),
  );
  const type = mime[extname(file)];
  if (
    !type ||
    !file.startsWith(root + sep) ||
    !(await stat(file).catch(() => null))?.isFile()
  ) {
    res.writeHead(404);
    return res.end();
  }
  res.writeHead(200, {
    "Content-Type": type,
    "Cache-Control": "no-store",
    "X-Content-Type-Options": "nosniff",
  });
  createReadStream(file)
    .on("error", () => res.destroy())
    .pipe(res);
}).listen(port, "127.0.0.1", () => console.log("http://127.0.0.1:" + port));

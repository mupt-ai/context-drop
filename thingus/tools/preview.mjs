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
const server = createServer(async (req, res) => {
  const { pathname, search } = new URL(req.url, "http://localhost");
  if (pathname === "/thingus") {
    res.writeHead(302, { Location: "/thingus/" + search });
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
  const info =
    type && file.startsWith(root + sep) && (await stat(file).catch(() => null));
  if (!info?.isFile()) {
    res.writeHead(404);
    return res.end();
  }
  // Native media controls use byte ranges to probe and seek the film.
  const range =
    type === "video/mp4" && req.headers.range?.match(/^bytes=(\d+)-(\d*)$/);
  const start = range ? Number(range[1]) : 0;
  const end =
    range && range[2]
      ? Math.min(info.size - 1, Number(range[2]))
      : info.size - 1;
  if (range && end < start) {
    res.writeHead(416, { "Content-Range": "bytes */" + info.size });
    return res.end();
  }
  if (type === "video/mp4") res.setHeader("Accept-Ranges", "bytes");
  if (range)
    res.setHeader(
      "Content-Range",
      "bytes " + start + "-" + end + "/" + info.size,
    );
  res.writeHead(range ? 206 : 200, {
    "Content-Length": end - start + 1,
    "Content-Type": type,
    "Cache-Control": "no-store",
    "X-Content-Type-Options": "nosniff",
  });
  if (req.method === "HEAD" || !info.size) return res.end();
  const stream = createReadStream(file, { start, end });
  res.on("close", () => stream.destroy());
  stream.on("error", () => res.destroy()).pipe(res);
});
server.listen(port, "127.0.0.1", () =>
  console.log("http://127.0.0.1:" + server.address().port),
);

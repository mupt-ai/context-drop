import { cp, mkdir, copyFile, rm, readFile, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
const root = fileURLToPath(new URL("../", import.meta.url));
process.chdir(root);
await rm("dist", { recursive: true, force: true });
await mkdir("dist/thingus/discord", { recursive: true });
await cp("public", "dist/thingus", { recursive: true });
await cp("src", "dist/thingus", { recursive: true });
for (const file of ["manage.js", "manage.css"]) {
  await copyFile(
    "../cli/extensions/discord/" + file,
    "dist/thingus/discord/" + file,
  );
}
const landing = await readFile("landing.html", "utf8");
let consolePage = await readFile("console.html", "utf8");
function host(setting, path = false) {
  if (!process.env[setting]) return "";
  const url = new URL(process.env[setting]);
  if (
    url.protocol !== "https:" ||
    url.username ||
    url.password ||
    (!path && url.pathname !== "/") ||
    url.search ||
    url.hash
  ) {
    throw Error(
      "Set " +
        setting +
        " to an HTTPS " +
        (path ? "page" : "origin") +
        " without credentials, queries or fragments.",
    );
  }
  return path
    ? url.href.replaceAll("&", "&amp;").replaceAll('"', "&quot;")
    : url.origin;
}
const desktop = host("THINGUS_DESKTOP_URL", true);
if (desktop) {
  consolePage = consolePage.replace(
    "</head>",
    () => '<meta name="thingus-desktop" content="' + desktop + '" /></head>',
  );
}
const site = host("THINGUS_SITE_ORIGIN");
if (site)
  consolePage = consolePage.replace('href="../"', () => 'href="' + site + '/"');
await writeFile("dist/thingus/index.html", consolePage);

// An optional split host for the public site. Console requests themselves
// always stay same-origin with the authenticated cdrop service.
const consoleOrigin = host("THINGUS_CONSOLE_ORIGIN");
const page = landing.replace(
  /href="(\/thingus\/[^"]*)"\s+data-console/g,
  (_, path) => 'href="' + consoleOrigin + path + '" data-console',
);
await writeFile("dist/index.html", page);

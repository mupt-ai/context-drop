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
await copyFile("landing.html", "dist/index.html");
await copyFile("console.html", "dist/thingus/index.html");

// An optional split host for the public site. Console requests themselves
// always stay same-origin with the authenticated cdrop service.
if (process.env.THINGUS_CONSOLE_ORIGIN) {
  const target = new URL(process.env.THINGUS_CONSOLE_ORIGIN);
  if (
    target.protocol !== "https:" ||
    target.username ||
    target.password ||
    target.pathname !== "/" ||
    target.search ||
    target.hash
  )
    throw Error(
      "Set THINGUS_CONSOLE_ORIGIN to an HTTPS origin without a path.",
    );
  const landing = await readFile("landing.html", "utf8");
  await writeFile(
    "dist/index.html",
    landing
      .replaceAll(
        'href="/thingus/" data-console',
        'href="' + target.origin + '/thingus/" data-console',
      )
      .replaceAll(
        'href="/thingus/#setup" data-console',
        'href="' + target.origin + '/thingus/#setup" data-console',
      ),
  );
}

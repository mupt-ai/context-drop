import { Template } from "e2b";
import { execFileSync } from "node:child_process";
import { copyFileSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const name = process.argv[2];
if (!name) throw Error("Pass the new Pi template name");
const dir = mkdtempSync(join(tmpdir(), "cdrop-pi-"));
try {
  execFileSync("go", ["build", "-trimpath", "-o", join(dir, "cdrop"), "./cmd/cdrop"], {
    cwd: new URL("../../", import.meta.url), stdio: "inherit",
    env: { ...process.env, CGO_ENABLED: "0", GOOS: "linux", GOARCH: "amd64" },
  });
  for (const file of ["install", "guest.py", "cdrop-inspect"]) {
    copyFileSync(new URL("../guest/" + file, import.meta.url), join(dir, file));
  }
  const template = Template({ fileContextPath: dir })
    .fromImage("node:24-trixie-slim")
    .setUser("root")
    .copy("cdrop", "/usr/local/bin/cdrop", { mode: 0o755 })
    .copy(["install", "guest.py", "cdrop-inspect"], "/opt/pi/")
    .runCmd("sh /opt/pi/install");
  if (process.argv.includes("--offline")) {
    console.log("Template assembled locally");
  } else {
    console.log((await Template.build(template, name)).templateId);
  }
} finally {
  rmSync(dir, { recursive: true, force: true });
}

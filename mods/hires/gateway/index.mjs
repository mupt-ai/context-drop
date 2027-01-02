#!/usr/bin/env node
// Only this launcher owns protocol stdout. SDK/native diagnostics go to /dev/null,
// not a log sink; the one private protocol reply travels over a separate pipe.
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const failure = { error: { code: "gateway_error" } };
const child = spawn(process.execPath, [fileURLToPath(new URL("./request.mjs", import.meta.url))], {
  stdio: ["inherit", "ignore", "ignore", "pipe", "ipc"],
});
let chunks = [];
let size = 0;
let oversized = false;
let answered = false;
function answer(value, code) {
  if (answered) return;
  answered = true;
  process.exitCode = code;
  process.stdout.end(`${JSON.stringify(value)}\n`);
}
child.stdio[3].on("data", (chunk) => {
  size += chunk.length;
  if (size > 2 * 1024 * 1024) {
    oversized = true;
    chunks = [];
    child.kill("SIGKILL");
  } else if (!oversized) chunks.push(chunk);
});
child.on("error", () => answer(failure, 1));
child.on("close", (code) => {
  if (!oversized && (code === 0 || code === 1)) {
    try {
      const result = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      if (result && typeof result === "object" && !Array.isArray(result)) {
        answer(result, code);
        return;
      }
    } catch { /* Never expose a malformed private reply. */ }
  }
  answer(failure, 1);
});
process.stdout.on("error", () => {
  child.kill("SIGKILL");
  process.exitCode = 1;
});
for (const signal of ["SIGINT", "SIGTERM"]) {
  process.on(signal, () => {
    child.kill("SIGKILL");
    answer(failure, 1);
  });
}

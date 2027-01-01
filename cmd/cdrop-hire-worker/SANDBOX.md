# Optional computation for a hire

Choose at most one mode: [persistent remote workspace](WORKSPACE.md) or
fresh local JavaScript. There is no fallback between them.

## Local JavaScript

Off by default. The worker can offer one exact **person** sender a fresh
JavaScript interpreter per call. It is not a shell, workspace, provider or
relay method. The model uses the existing JSON tool protocol, e.g.:

```json
{"method":"sandbox.exec","target":"js","text":"print([3, 5, 8].reduce((a, b) => a+b))"}
```

This consumes one of the same four model tool slots. Local computation has no
relay side effects, does not consume a relay step or produce an activity
receipt, and can repeat on turn retry. Other tools still require their existing
grants. `hires.setTools` does **not** enable or revoke this local capability.
The worker checks the claimed turn sender even if the model invents a call.
Stop the worker and remove all sandbox settings to revoke it. Use the same
settings on every replica serving this hire.

## Provision offline (Linux or macOS)

1. Install a reviewed, patched Wasmtime CLI at an absolute path. Pin the
   runtime in the worker image. Never use a wrapper, shell or PATH lookup.
   Run the worker unprivileged with service-level CPU, memory and core-dump
   limits. Wasmtime itself, the worker, and their install paths are trusted;
   keep them and the module immutable to the worker and other tenants.
2. Supply a **standalone core Wasm** WASI Preview 1 command (≤16 MiB, one
   linear memory) that reads a UTF-8 JavaScript program from stdin through
   EOF, supports `print(value)` on stdout and exits nonzero on exceptions.
   For example, compile [the guest adapter](sandbox/interpreter.js) offline
   with a reviewed Javy toolchain supporting `Javy.IO`, TextEncoder/Decoder
   and runtime `eval` in static mode (`javy build sandbox/interpreter.js -o
   interpreter.wasm` from this directory). Never evaluate model programs
   using Node or another host interpreter. Neither build tools nor runtime
   artifacts are fetched or bundled by the worker.
3. Verify the artifact and supply all five settings to **this worker only**:

   ```text
   HIRE_SANDBOX=wasmtime
   HIRE_SANDBOX_SENDER=person:<exact-id>
   HIRE_SANDBOX_WASMTIME=/opt/hire/bin/wasmtime
   HIRE_SANDBOX_MODULE=/opt/hire/guest/interpreter.wasm
   HIRE_SANDBOX_SHA256=<lowercase SHA-256 of the reviewed wasm file>
   ```

   A partial configuration, unsupported runtime flags, wrong module digest or
   failed arithmetic probe aborts startup before any claim. Verify the exact
   runtime/module pair offline with `TestWasmtimeInterpreter` in this package
   by setting `CDROP_TEST_WASMTIME`, `CDROP_TEST_JS_MODULE` and
   `CDROP_TEST_JS_SHA256` to those paths and digest. This test otherwise skips.

## Boundary and limits

Wasmtime starts afresh with an empty host environment and compilation cache
turned off. Only the pinned module descriptor goes to the runtime in addition
to stdio. WASI receives no directory preopens, inherited environment, network,
container sockets or other host handles. The sole program input is `text`
through stdin, never arguments, instructions, memory, worker or model keys.
As with other tools, a model can itself include conversation data in `text`;
stdout is untrusted, returns to the same model, and may enter a reply or
memory. Don't put credentials in model context. No script or output is logged
by the worker.

Each call has 50 million fuel units, 32 MiB linear memory, 10,000 table
entries, a five-second process deadline and 8,192 bytes each of input and
stdout. Guest limits are not host RSS limits. Cancellation kills the runtime.
Only successful UTF-8 stdout without NULs returns as `ok`; traps, timeouts,
invalid or excessive output and runtime errors return `sandbox_failed`
without partial output or stderr. Module verification fails the turn closed.
No other runner is tried.

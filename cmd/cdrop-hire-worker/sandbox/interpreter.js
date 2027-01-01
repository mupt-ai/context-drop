// Optional standalone Javy guest. All evaluation happens inside WebAssembly.
const input = new Uint8Array(8193);
let length = 0;
while (length < input.length) {
  const n = Javy.IO.readSync(0, input.subarray(length));
  if (!n) break;
  length += n;
}
if (!length || length > 8192) throw new Error('invalid input length');

globalThis.print = value => {
  const bytes = new TextEncoder().encode(String(value) + '\n');
  for (let i = 0; i < bytes.length;) {
    const n = Javy.IO.writeSync(1, bytes.subarray(i));
    if (!n) throw new Error('write failed');
    i += n;
  }
};
(0, eval)(new TextDecoder().decode(input.subarray(0, length)));

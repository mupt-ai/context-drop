// HMAC-SHA256 request signing and verification for Context Drop core -> extension calls.
// Zero external dependencies; uses Web Crypto (Deno, Bun, Node 20+, Cloudflare Workers).

export const HEADER_ORG = "X-ContextDrop-Org"
export const HEADER_TIMESTAMP = "X-ContextDrop-Timestamp"
export const HEADER_SIGNATURE = "X-ContextDrop-Signature"
export const HEADER_HOST_URL = "X-ContextDrop-Host-URL"
export const HEADER_HOST_TOKEN = "X-ContextDrop-Host-Token"

export const DEFAULT_SIGNATURE_SKEW_SECONDS = 300

const encoder = new TextEncoder()

function toHex(buf: ArrayBuffer): string {
  return [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, "0")).join("")
}

function constantTimeEqual(a: string, b: string): boolean {
  if (a.length !== b.length) return false
  let diff = 0
  for (let i = 0; i < a.length; i++) {
    diff |= a.charCodeAt(i) ^ b.charCodeAt(i)
  }
  return diff === 0
}

export async function signRequest(
  secret: string,
  method: string,
  path: string,
  body: Uint8Array,
  timestampSeconds: number,
): Promise<string> {
  const bodyDigest = toHex(await crypto.subtle.digest("SHA-256", body as BufferSource))
  const payload = `${timestampSeconds}.${method.toUpperCase()}.${path}.${bodyDigest}`
  const key = await crypto.subtle.importKey(
    "raw",
    encoder.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  )
  const sig = await crypto.subtle.sign("HMAC", key, encoder.encode(payload))
  return `sha256=${toHex(sig)}`
}

export async function verifyRequest(
  secret: string,
  method: string,
  path: string,
  body: Uint8Array,
  tsHeader: string | null,
  sigHeader: string | null,
  nowSeconds = Math.floor(Date.now() / 1000),
): Promise<boolean> {
  if (!secret || !tsHeader || !sigHeader) return false
  const ts = Number.parseInt(tsHeader, 10)
  if (!Number.isFinite(ts)) return false
  if (Math.abs(nowSeconds - ts) > DEFAULT_SIGNATURE_SKEW_SECONDS) return false
  const expected = await signRequest(secret, method, path, body, ts)
  return constantTimeEqual(expected, sigHeader)
}

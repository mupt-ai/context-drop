// Calls to the server.

// The server requires this header, so another site can't act with this session.
export const HEADERS = { "X-Context-Drop": "web", "Content-Type": "application/json" };

// api makes a call and returns its answer. body is sent as JSON, or as it is when it is a file.
export async function api(method, path, body) {
  const file = body instanceof Blob;
  const res = await fetch("/api/" + path, {
    method,
    headers: file ? { ...HEADERS, "Content-Type": body.type } : HEADERS,
    body: file ? body : JSON.stringify(body),
  });
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (res.ok) return data;
  throw Object.assign(new Error(data.error?.message || res.statusText), { status: res.status, code: data.error?.code });
}

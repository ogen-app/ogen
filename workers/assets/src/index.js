// Assets Worker: serves the storage bucket on our own domain
// (plugin-assets.getogen.com) through an R2 binding, for clients that can reach no
// other host, such as a published Figma plugin. R2 presigned URLs only work on
// R2's S3 API host, so the API signs these URLs itself (storage.SignedURLs in
// src/infra/storage/client_urls.go) with a secret this Worker shares:
//
//   /<key>?m=PUT&exp=<unix>&ct=<content type>&max=<bytes>&sig=<sig>
//   /<key>?m=GET&exp=<unix>&sig=<sig>
//
// sig is the unpadded base64url HMAC-SHA256 of
// "v1\n<m>\n<key>\n<exp>\n<ct>\n<max>" (ct and max empty on a GET). The
// signed URL is the only credential; no cookies are involved, so any origin
// may use it, including the plugin's "null".

const CORS = {
  "Access-Control-Allow-Origin": "*",
  "Access-Control-Allow-Methods": "GET, HEAD, PUT, OPTIONS",
  "Access-Control-Allow-Headers": "content-type, range, if-none-match",
  "Access-Control-Expose-Headers": "content-length, content-range, etag",
  "Access-Control-Max-Age": "86400",
};

const encoder = new TextEncoder();

export default {
  async fetch(request, env) {
    try {
      return await handle(request, env);
    } catch (err) {
      console.error("assets worker", err);
      return reply(500, "internal error");
    }
  },
};

export async function handle(request, env, now = Date.now()) {
  if (request.method === "OPTIONS") {
    return new Response(null, { status: 204, headers: CORS });
  }
  const method = request.method === "HEAD" ? "GET" : request.method;
  if (method !== "GET" && method !== "PUT") {
    return reply(405, "method not allowed", { Allow: CORS["Access-Control-Allow-Methods"] });
  }

  const url = new URL(request.url);
  const claims = await verify(url, method, env, now);
  if (!claims) {
    return reply(403, "forbidden");
  }
  return method === "PUT" ? put(request, env, claims) : get(request, env, claims, now);
}

// verify returns the URL's claims when its signature, expiry and method allow
// this request, and null otherwise.
export async function verify(url, method, env, now) {
  let key;
  try {
    key = decodeURIComponent(url.pathname.slice(1));
  } catch {
    return null;
  }
  const q = url.searchParams;
  const m = q.get("m");
  const exp = q.get("exp") ?? "";
  const sig = q.get("sig") ?? "";
  const ct = m === "PUT" ? q.get("ct") ?? "" : "";
  const max = m === "PUT" ? q.get("max") ?? "" : "";
  if (!key || m !== method || !/^\d+$/.test(exp) || !sig) {
    return null;
  }
  if (Number(exp) * 1000 <= now) {
    return null;
  }
  if (m === "PUT" && (!ct || !/^\d+$/.test(max) || Number(max) <= 0)) {
    return null;
  }
  const payload = ["v1", m, key, exp, ct, max].join("\n");
  for (const secret of [env.SIGNING_KEY, env.SIGNING_KEY_PREVIOUS]) {
    if (secret && (await signatureMatches(secret, payload, sig))) {
      return { key, exp: Number(exp), ct, max: Number(max) };
    }
  }
  return null;
}

export async function sign(secret, payload) {
  const k = await crypto.subtle.importKey("raw", encoder.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, [
    "sign",
  ]);
  const mac = new Uint8Array(await crypto.subtle.sign("HMAC", k, encoder.encode(payload)));
  return btoa(String.fromCharCode(...mac)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

// signatureMatches compares in constant time: crypto.subtle.verify checks the
// MAC without leaking where it first differs.
async function signatureMatches(secret, payload, sig) {
  let mac;
  try {
    const b64 = sig.replace(/-/g, "+").replace(/_/g, "/");
    mac = Uint8Array.from(atob(b64 + "=".repeat((4 - (b64.length % 4)) % 4)), (c) => c.charCodeAt(0));
  } catch {
    return false;
  }
  const k = await crypto.subtle.importKey("raw", encoder.encode(secret), { name: "HMAC", hash: "SHA-256" }, false, [
    "verify",
  ]);
  return crypto.subtle.verify("HMAC", k, mac, encoder.encode(payload));
}

async function put(request, env, claims) {
  const ct = (request.headers.get("content-type") ?? "").trim().toLowerCase();
  if (ct !== claims.ct.toLowerCase()) {
    return reply(403, "content type does not match the signed one");
  }
  const lengthHeader = request.headers.get("content-length");
  if (lengthHeader === null || !/^\d+$/.test(lengthHeader)) {
    return reply(411, "content-length required");
  }
  const length = Number(lengthHeader);
  if (length > claims.max) {
    return reply(413, "upload too large");
  }
  if (length === 0 || !request.body) {
    return reply(400, "empty upload");
  }
  // The runtime holds the body to its Content-Length, so the object is never
  // larger than the size just checked.
  await env.BUCKET.put(claims.key, request.body, { httpMetadata: { contentType: claims.ct } });
  return new Response(null, { status: 200, headers: CORS });
}

async function get(request, env, claims, now) {
  const object = await env.BUCKET.get(claims.key, { range: request.headers, onlyIf: request.headers });
  if (object === null) {
    return reply(404, "not found");
  }
  const headers = new Headers(CORS);
  object.writeHttpMetadata(headers);
  headers.set("ETag", object.httpEtag);
  headers.set("Accept-Ranges", "bytes");
  // The URL is good until exp, so the browser may keep what it loaded as long.
  const maxAge = Math.max(0, Math.floor(claims.exp - now / 1000));
  headers.set("Cache-Control", `private, max-age=${maxAge}`);

  // A failed precondition (If-None-Match matched) leaves no body.
  if (!("body" in object)) {
    return new Response(null, { status: 304, headers });
  }
  const body = request.method === "HEAD" ? null : object.body;
  if (object.range && request.headers.has("range")) {
    const { offset, length } = resolveRange(object.range, object.size);
    headers.set("Content-Range", `bytes ${offset}-${offset + length - 1}/${object.size}`);
    headers.set("Content-Length", String(length));
    return new Response(body, { status: 206, headers });
  }
  headers.set("Content-Length", String(object.size));
  return new Response(body, { status: 200, headers });
}

// resolveRange turns R2's range ({offset, length} or {suffix}) into the bytes
// served.
function resolveRange(range, size) {
  if ("suffix" in range) {
    const length = Math.min(range.suffix, size);
    return { offset: size - length, length };
  }
  const offset = range.offset ?? 0;
  const length = range.length ?? size - offset;
  return { offset, length };
}

function reply(status, message, extra = {}) {
  return new Response(message, { status, headers: { ...CORS, ...extra, "Content-Type": "text/plain; charset=utf-8" } });
}

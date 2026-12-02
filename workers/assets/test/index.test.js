import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { handle, verify } from "../src/index.js";

// Minted by the API's signer (src/infra/storage/client_urls_test.go).
const { secret, vectors } = JSON.parse(readFileSync(new URL("../testdata/vectors.json", import.meta.url)));
const vector = (name) => vectors.find((v) => v.name === name);
const at = (v) => v.now * 1000;

// fakeBucket is the subset of an R2 binding the Worker uses.
function fakeBucket() {
  const objects = new Map();
  return {
    objects,
    async put(key, body, { httpMetadata }) {
      const bytes = new Uint8Array(await new Response(body).arrayBuffer());
      objects.set(key, { bytes, contentType: httpMetadata.contentType });
    },
    async get(key, { range } = {}) {
      const o = objects.get(key);
      if (!o) return null;
      const base = {
        size: o.bytes.length,
        httpEtag: '"etag"',
        writeHttpMetadata: (h) => h.set("Content-Type", o.contentType),
      };
      const r = range?.get?.("range");
      if (r) {
        const [, from, to] = /bytes=(\d+)-(\d+)/.exec(r);
        const offset = Number(from);
        const length = Number(to) - offset + 1;
        return { ...base, range: { offset, length }, body: o.bytes.slice(offset, offset + length) };
      }
      return { ...base, body: o.bytes };
    },
  };
}

const env = (bucket = fakeBucket()) => ({ BUCKET: bucket, SIGNING_KEY: secret });

test("accepts exactly the vectors the API marks valid", async () => {
  for (const v of vectors) {
    const method = new URL(v.url).searchParams.get("m");
    const claims = await verify(new URL(v.url), method, { SIGNING_KEY: secret }, at(v));
    assert.equal(claims !== null, v.valid, v.name);
    if (v.valid) {
      assert.equal(claims.key, v.key, v.name);
      assert.equal(claims.exp, v.exp, v.name);
    }
  }
});

test("accepts the previous key during a rotation", async () => {
  const v = vector("get");
  const rotating = { SIGNING_KEY: "a-new-key-that-signed-nothing-yet-000000", SIGNING_KEY_PREVIOUS: secret };
  assert.notEqual(await verify(new URL(v.url), "GET", rotating, at(v)), null);
  assert.equal(await verify(new URL(v.url), "GET", { SIGNING_KEY: rotating.SIGNING_KEY }, at(v)), null);
});

test("PUT stores the object, then GET serves it", async () => {
  const bucket = fakeBucket();
  const put = vector("put");
  const res = await handle(
    new Request(put.url, { method: "PUT", headers: { "content-type": "video/mp4", "content-length": "3" }, body: "abc" }),
    env(bucket),
    at(put),
  );
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("access-control-allow-origin"), "*");
  assert.deepEqual(bucket.objects.get(put.key), { bytes: new TextEncoder().encode("abc"), contentType: "video/mp4" });

  const get = vector("get");
  bucket.objects.set(get.key, { bytes: new TextEncoder().encode("image"), contentType: "image/png" });
  const got = await handle(new Request(get.url), env(bucket), at(get));
  assert.equal(got.status, 200);
  assert.equal(await got.text(), "image");
  assert.equal(got.headers.get("content-type"), "image/png");
  assert.equal(got.headers.get("cache-control"), `private, max-age=${get.exp - get.now}`);
  assert.equal(got.headers.get("access-control-allow-origin"), "*");
});

test("GET serves a range", async () => {
  const bucket = fakeBucket();
  const get = vector("get");
  bucket.objects.set(get.key, { bytes: new TextEncoder().encode("0123456789"), contentType: "video/mp4" });
  const res = await handle(new Request(get.url, { headers: { range: "bytes=2-5" } }), env(bucket), at(get));
  assert.equal(res.status, 206);
  assert.equal(res.headers.get("content-range"), "bytes 2-5/10");
  assert.equal(await res.text(), "2345");
});

test("refuses what the signature does not allow", async () => {
  const put = vector("put");
  const get = vector("get");
  const body = { method: "PUT", headers: { "content-type": "video/mp4", "content-length": "3" }, body: "abc" };
  const cases = [
    ["expired", new Request(put.url, body), at(vector("put expired")), 403],
    ["tampered max", new Request(vector("put tampered max").url, body), at(put), 403],
    ["GET with a PUT URL", new Request(put.url), at(put), 403],
    ["PUT with a GET URL", new Request(get.url, body), at(get), 403],
    [
      "another content type",
      new Request(put.url, { ...body, headers: { "content-type": "video/webm", "content-length": "3" } }),
      at(put),
      403,
    ],
    [
      "over the signed size",
      new Request(put.url, { ...body, headers: { "content-type": "video/mp4", "content-length": String(put.max + 1) } }),
      at(put),
      413,
    ],
    ["unsupported method", new Request(get.url, { method: "DELETE" }), at(get), 405],
  ];
  for (const [name, req, now, status] of cases) {
    const res = await handle(req, env(), now);
    assert.equal(res.status, status, name);
    assert.equal(res.headers.get("access-control-allow-origin"), "*", name);
  }
});

test("GET of a missing object is 404", async () => {
  const get = vector("get");
  const res = await handle(new Request(get.url), env(), at(get));
  assert.equal(res.status, 404);
});

test("answers the CORS preflight for any path", async () => {
  const res = await handle(
    new Request("https://assets.example.com/cors-check", {
      method: "OPTIONS",
      headers: { Origin: "null", "Access-Control-Request-Method": "PUT", "Access-Control-Request-Headers": "content-type" },
    }),
    env(),
  );
  assert.equal(res.status, 204);
  assert.equal(res.headers.get("access-control-allow-origin"), "*");
  assert.match(res.headers.get("access-control-allow-methods"), /PUT/);
  assert.match(res.headers.get("access-control-allow-headers"), /content-type/);
});

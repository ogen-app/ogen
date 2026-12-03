# Assets Worker

Serves the storage bucket on `plugin-assets.getogen.com` through an R2 binding, for
clients that may reach only our own domains — a published Figma plugin's
`networkAccess.allowedDomains` has `api.getogen.com` and `plugin-assets.getogen.com`.
R2 presigned URLs work on R2's S3 API host only, so the API signs these URLs
itself (`storage.SignedURLs`, `src/infra/storage/client_urls.go`) and this
Worker checks them:

| Request | Checked | Refused with |
| -- | -- | -- |
| `OPTIONS` any path | — | never (CORS preflight, `Allow-Origin: *`) |
| `GET`/`HEAD` `?m=GET` | signature, expiry | 403; 404 when missing |
| `PUT` `?m=PUT` | signature, expiry, `Content-Type` = `ct`, `Content-Length` ≤ `max` | 403, 411, 413 |

The URL is the only credential; no cookies are read, so any origin may use it.
`GET` honours `Range` and `If-None-Match` and sets `Cache-Control` until the URL
expires.

Today the API uses it for the Figma plugin's video uploads and board media
previews. Everything else (the web app, image-service, Zernio) keeps R2
presigns.

## Settings

| Where | Name | Value |
| -- | -- | -- |
| Worker secret | `SIGNING_KEY` | `openssl rand -base64 32` |
| Worker secret | `SIGNING_KEY_PREVIOUS` | the old key, during a rotation only |
| API (Railway) | `ASSETS_SIGNED_URL_BASE` | `https://plugin-assets.getogen.com` |
| API (Railway) | `ASSETS_SIGNING_KEY` | the same value as `SIGNING_KEY` |
| API (Railway) | `ASSETS_MAX_PUT_BYTES` | the plan's request body limit; default `100000000` (Free/Pro) |

Leaving `ASSETS_SIGNED_URL_BASE` empty keeps the R2 presigns (dev, local).

## Develop

```sh
npm install
npm test          # node --test, no dependencies; testdata/ vectors come from the Go signer
npm run dev       # wrangler dev, local R2 bucket; put SIGNING_KEY in .dev.vars
```

After changing the URL format, regenerate the shared vectors:
`go test ./src/infra/storage -run TestSignedURLVectors -update-vectors`.

## Deploy

```sh
npx wrangler login
npx wrangler secret put SIGNING_KEY --env production
npm run deploy    # wrangler deploy --env production
```

The custom domain route in `wrangler.toml` creates the `plugin-assets.getogen.com`
DNS record and certificate; the `getogen.com` zone must be in the same
Cloudflare account as the `ogen-production` bucket. The hostname must have no
DNS record of its own, or Cloudflare refuses the domain (code 100117); that is
why the Worker is not on `assets.getogen.com`, which is already in use.

## Rotate the key

1. `wrangler secret put SIGNING_KEY_PREVIOUS --env production` with the current key.
2. `wrangler secret put SIGNING_KEY --env production` with a new one.
3. Set `ASSETS_SIGNING_KEY` on the API to the new key and redeploy it.
4. After the longest URL lifetime (an hour), `wrangler secret delete SIGNING_KEY_PREVIOUS --env production`.

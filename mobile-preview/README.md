# FormBuddy Mobile Preview (`https://formbuddy.fit/mobile-preview/`)

Protected read-only web preview of the React Native mobile UI (`app/(tabs)/*`, `app/workout/player.tsx`, and `app/stretch/[key].tsx`) using real backend data pinned strictly to a single test profile (`sunjin2`).

## Security Model

- **Hybrid Auth Gate** (`infra/worker/mobile-preview.js`):
  - Browser / AI browser agents: HTML password form (`POST /mobile-preview/__auth`) issuing an HMAC-SHA256 signed `HttpOnly; Secure; SameSite=Lax; Path=/mobile-preview` cookie (12h TTL). HTML login responses intentionally omit `WWW-Authenticate` so browsers do not trap agents in OS Basic Auth dialogs.
  - CLI / scripts: standard `Authorization: Basic <base64>` header (also triggered by `?auth=basic` or non-HTML `Accept`).
  - Fails closed with `503` if any required Wrangler secret is missing or invalid.
- **Read-Only + Profile Isolation (`/mobile-preview/api/*`)**:
  - Allows only `GET` and `HEAD`; rejects `POST`/`PUT`/`PATCH`/`DELETE` with `403`.
  - Authenticates server-side with `PREVIEW_API_USER`/`PREVIEW_API_PASS` and keeps the backend JWT strictly inside the Cloudflare Worker.
  - Pins `profile_id` to `PREVIEW_PROFILE_ID`, filters `/profiles` to that single profile, strips `archived=true`, and verifies session/highlight ownership against `PREVIEW_PROFILE_ID`'s non-archived `/history`.
- **Static Assets**:
  - `mobile-preview/dist/` contains zero secrets and zero hardcoded user data.
  - Served through the Worker with `X-Robots-Tag: noindex, nofollow, noarchive` and `Cache-Control: private, no-store` on HTML.

## Local Build

```bash
./web/node_modules/.bin/vite build --config mobile-preview/vite.config.ts
```

## One-Time Secret Setup

Install Worker tooling and authenticate with Cloudflare `cf` CLI (secrets are stored encrypted in Cloudflare, never committed to git):

```bash
npm --prefix infra/worker install
cd infra/worker
./node_modules/.bin/cf auth login

./node_modules/.bin/cf workers secrets update PREVIEW_AUTH_USER --worker formbuddy-api-proxy --type secret_text
./node_modules/.bin/cf workers secrets update PREVIEW_AUTH_PASS --worker formbuddy-api-proxy --type secret_text
./node_modules/.bin/cf workers secrets update PREVIEW_COOKIE_SECRET --worker formbuddy-api-proxy --type secret_text   # e.g. openssl rand -hex 32
./node_modules/.bin/cf workers secrets update PREVIEW_PROFILE_ID --worker formbuddy-api-proxy --type secret_text      # numeric profile_id for sunjin2
./node_modules/.bin/cf workers secrets update PREVIEW_API_USER --worker formbuddy-api-proxy --type secret_text        # FormBuddy login username owning sunjin2
./node_modules/.bin/cf workers secrets update PREVIEW_API_PASS --worker formbuddy-api-proxy --type secret_text        # FormBuddy login password owning sunjin2
```

> You can also bulk-upload secrets during deploy with `./node_modules/.bin/cf deploy --secrets-file <PATH>` (JSON or `.env` format). **Never commit `.dev.vars` or `.secrets.json`.** Existing remote secrets are preserved across `cf deploy` runs when `--secrets-file` is omitted.

To look up `sunjin2`'s numeric `profile_id`, call `GET https://formbuddy.fit/api/v1/profiles` while logged in (or inspect the profile ID in the web app).

## Deploy

```bash
./scripts/deploy-mobile-preview.sh
```

To verify the Worker bundle and config locally without uploading:

```bash
cd infra/worker && ./node_modules/.bin/cf deploy --dry-run
```

`scripts/deploy-web.sh` excludes `^mobile-preview/` during `gsutil rsync -d` so normal web SPA deploys never wipe preview assets.

## Access

- **Browser / AI browser agent**: open `https://formbuddy.fit/mobile-preview/` and submit the login form (`username` + `password`). Add `?lang=ko` or `?lang=en` for initial language, or `?frame=0` to disable the `390×844` desktop bezel.
- **curl / script**:

```bash
curl -u "$PREVIEW_AUTH_USER:$PREVIEW_AUTH_PASS" \
  https://formbuddy.fit/mobile-preview/api/profiles
```

## Tests

```bash
node --test infra/worker/mobile-preview.test.mjs
```

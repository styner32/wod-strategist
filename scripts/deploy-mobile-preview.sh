#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$SCRIPT_DIR/.."
PREVIEW_DIR="$REPO_ROOT/mobile-preview"
WORKER_DIR="$REPO_ROOT/infra/worker"
BUCKET="gs://formbuddy.fit/mobile-preview"

echo "==> Building mobile preview SPA..."
cd "$REPO_ROOT"
./web/node_modules/.bin/vite build --config mobile-preview/vite.config.ts

echo "==> Syncing mobile-preview/dist/ to $BUCKET..."
gsutil -m rsync -d -r "$PREVIEW_DIR/dist/" "$BUCKET"

echo "==> Setting cache headers for hashed assets..."
gsutil -m setmeta -h "Cache-Control:public, max-age=31536000, immutable" \
  "${BUCKET}/assets/**"

echo "==> Setting private no-store header on index.html..."
gsutil -m setmeta -h "Cache-Control:private, no-store" \
  "${BUCKET}/index.html"

echo "==> Deploying Cloudflare Worker (API proxy + mobile-preview gate)..."
cd "$WORKER_DIR"
if [ -x "./node_modules/.bin/cf" ]; then
  ./node_modules/.bin/cf deploy
elif command -v cf >/dev/null 2>&1; then
  cf deploy
else
  echo "Error: Cloudflare cf CLI not found. Run 'npm --prefix infra/worker install' or 'npm install -g cf'." >&2
  exit 1
fi

echo ""
echo "Done! Preview URL: https://formbuddy.fit/mobile-preview/"
echo "Ensure these one-time Cloudflare secrets are set for formbuddy-api-proxy:"
echo "  cf workers secrets update <KEY> --worker formbuddy-api-proxy --type secret_text"
echo "  (or bulk upload via: cf deploy --secrets-file <PATH>)"
echo "  Keys:"
echo "    PREVIEW_AUTH_USER      (preview gate username)"
echo "    PREVIEW_AUTH_PASS      (preview gate password)"
echo "    PREVIEW_COOKIE_SECRET  (random 32+ byte hex secret)"
echo "    PREVIEW_PROFILE_ID     (numeric profile_id for sunjin2)"
echo "    PREVIEW_API_USER       (FormBuddy username owning sunjin2)"
echo "    PREVIEW_API_PASS       (FormBuddy password owning sunjin2)"

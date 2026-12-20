const BACKEND_ORIGIN =
  "https://wod-strategist-api-dev-620752272029.asia-northeast3.run.app";
const GCS_PREVIEW_ORIGIN =
  "https://storage.googleapis.com/formbuddy.fit/mobile-preview";
const COOKIE_NAME = "fb_mobile_preview";
const COOKIE_TTL_SECONDS = 43200; // 12 hours
const SESSION_CACHE_TTL_MS = 60_000;
const SESSION_FORCE_REFRESH_COOLDOWN_MS = 5_000;
const TOKEN_REFRESH_BUFFER_MS = 5 * 60_000;
const TOKEN_FALLBACK_TTL_MS = 60 * 60_000;
const MAX_HIGHLIGHT_DISCOVERY_SESSIONS = 15;

const ALLOWED_VIDEO_KINDS = new Set(["merged", "hardsubbed", "encoded"]);
const SAFE_NEXT_RE = /^\/mobile-preview\/(?!\/)/;

const encoder = new TextEncoder();
const decoder = new TextDecoder();

/** @type {{ key: string, token: string, expMs: number } | null} */
let tokenCache = null;
/** @type {{ key: string, ids: Set<string>, list: string[], fetchedAtMs: number } | null} */
let sessionCache = null;
/** @type {{ key: string, ids: Set<number> } | null} */
let highlightCache = null;

export function resetPreviewCachesForTests() {
  tokenCache = null;
  sessionCache = null;
  highlightCache = null;
}

function baseSecurityHeaders(extra = {}) {
  return {
    "X-Robots-Tag": "noindex, nofollow, noarchive",
    "X-Content-Type-Options": "nosniff",
    "Referrer-Policy": "no-referrer",
    "Cache-Control": "private, no-store",
    ...extra,
  };
}

function jsonResponse(body, status, extraHeaders = {}) {
  return new Response(JSON.stringify(body), {
    status,
    headers: baseSecurityHeaders({
      "Content-Type": "application/json; charset=utf-8",
      ...extraHeaders,
    }),
  });
}

function escapeHtml(value) {
  return String(value)
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

function sanitizeNext(next) {
  if (
    typeof next === "string" &&
    SAFE_NEXT_RE.test(next) &&
    !next.includes("\\") &&
    !next.includes("\r") &&
    !next.includes("\n") &&
    !next.includes("..")
  ) {
    return next;
  }
  return "/mobile-preview/";
}

function renderLoginHtml({ next = "/mobile-preview/", error = "" } = {}) {
  const safeNext = escapeHtml(sanitizeNext(next));
  const errorBlock = error
    ? `<div class="error" role="alert">${escapeHtml(error)}</div>`
    : "";

  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <meta name="robots" content="noindex, nofollow, noarchive" />
  <title>FormBuddy Mobile Preview · Sign In</title>
  <style>
    :root { color-scheme: light; }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100vh;
      display: grid;
      place-items: center;
      padding: 24px;
      background: #F1F5F9;
      color: #0F172A;
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    }
    .card {
      width: 100%;
      max-width: 380px;
      background: #FFFFFF;
      border: 1px solid #CBD5E1;
      border-radius: 18px;
      padding: 24px;
      box-shadow: 0 12px 32px rgba(15, 23, 42, 0.08);
    }
    .badge {
      display: inline-flex;
      align-items: center;
      gap: 6px;
      padding: 4px 10px;
      border-radius: 999px;
      background: #0F172A;
      color: #D2FF1F;
      font-size: 11px;
      font-weight: 800;
      letter-spacing: 0.06em;
      text-transform: uppercase;
      margin-bottom: 14px;
    }
    h1 {
      margin: 0 0 6px;
      font-size: 22px;
      font-weight: 900;
      letter-spacing: -0.02em;
    }
    p {
      margin: 0 0 18px;
      font-size: 13px;
      line-height: 1.5;
      color: #475569;
    }
    .error {
      margin-bottom: 14px;
      padding: 10px 12px;
      border-radius: 10px;
      background: #FEF2F2;
      border: 1px solid #FECACA;
      color: #B91C1C;
      font-size: 13px;
      font-weight: 600;
    }
    label {
      display: block;
      margin-bottom: 6px;
      font-size: 12px;
      font-weight: 700;
      color: #334155;
      text-transform: uppercase;
      letter-spacing: 0.04em;
    }
    input[type="text"],
    input[type="password"] {
      width: 100%;
      min-height: 44px;
      margin-bottom: 14px;
      padding: 10px 12px;
      border: 1px solid #CBD5E1;
      border-radius: 10px;
      font-size: 16px;
      color: #0F172A;
      background: #F8FAFC;
    }
    input:focus {
      outline: 2px solid #2563EB;
      outline-offset: 1px;
      background: #FFFFFF;
    }
    button {
      width: 100%;
      min-height: 46px;
      border: 1px solid #B5E600;
      border-radius: 12px;
      background: #D2FF1F;
      color: #0F172A;
      font-size: 14px;
      font-weight: 900;
      letter-spacing: 0.03em;
      text-transform: uppercase;
      cursor: pointer;
    }
    button:hover { filter: brightness(0.97); }
    .hint {
      margin-top: 14px;
      font-size: 11px;
      color: #64748B;
      text-align: center;
    }
  </style>
</head>
<body>
  <main class="card">
    <div class="badge">Read-Only Preview</div>
    <h1>FormBuddy Mobile Preview</h1>
    <p>Sign in with preview credentials to inspect the mobile design using read-only sample data.</p>
    ${errorBlock}
    <form method="POST" action="/mobile-preview/__auth">
      <input type="hidden" name="next" value="${safeNext}" />
      <label for="username">Username</label>
      <input id="username" name="username" type="text" autocomplete="username" required />
      <label for="password">Password</label>
      <input id="password" name="password" type="password" autocomplete="current-password" required />
      <button type="submit">Enter Preview</button>
    </form>
    <div class="hint">CLI clients may also send an Authorization: Basic header.</div>
  </main>
</body>
</html>`;
}

function isValidConfig(env) {
  if (!env || typeof env !== "object") return false;
  const required = [
    "PREVIEW_AUTH_USER",
    "PREVIEW_AUTH_PASS",
    "PREVIEW_COOKIE_SECRET",
    "PREVIEW_PROFILE_ID",
    "PREVIEW_API_USER",
    "PREVIEW_API_PASS",
  ];
  for (const key of required) {
    if (typeof env[key] !== "string" || env[key].length === 0) {
      return false;
    }
  }
  return /^\d+$/.test(env.PREVIEW_PROFILE_ID);
}

function cacheKey(env) {
  return `${env.PREVIEW_API_USER}:${env.PREVIEW_PROFILE_ID}`;
}

function bytesEqualConstantTime(a, b) {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) {
    diff |= a[i] ^ b[i];
  }
  return diff === 0;
}

async function timingSafeEqualString(a, b) {
  if (typeof a !== "string" || typeof b !== "string") return false;
  const [hashA, hashB] = await Promise.all([
    crypto.subtle.digest("SHA-256", encoder.encode(a)),
    crypto.subtle.digest("SHA-256", encoder.encode(b)),
  ]);
  return bytesEqualConstantTime(new Uint8Array(hashA), new Uint8Array(hashB));
}

function toBase64Url(bytes) {
  let binary = "";
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

function fromBase64Url(str) {
  if (typeof str !== "string" || !/^[A-Za-z0-9\-_]+$/.test(str)) {
    throw new Error("invalid base64url");
  }
  const padded = str.replaceAll("-", "+").replaceAll("_", "/");
  const padLen = (4 - (padded.length % 4)) % 4;
  const binary = atob(padded + "=".repeat(padLen));
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

async function importHmacKey(secret) {
  return crypto.subtle.importKey(
    "raw",
    encoder.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
}

async function signPayload(payloadB64, secret) {
  const key = await importHmacKey(secret);
  const sig = await crypto.subtle.sign("HMAC", key, encoder.encode(payloadB64));
  return toBase64Url(new Uint8Array(sig));
}

async function createSessionCookieValue(env, nowMs) {
  const payload = {
    u: env.PREVIEW_AUTH_USER,
    exp: nowMs + COOKIE_TTL_SECONDS * 1000,
  };
  const payloadB64 = toBase64Url(encoder.encode(JSON.stringify(payload)));
  const sigB64 = await signPayload(payloadB64, env.PREVIEW_COOKIE_SECRET);
  return `${payloadB64}.${sigB64}`;
}

function parseCookies(headerValue) {
  const cookies = new Map();
  if (!headerValue) return cookies;
  for (const part of headerValue.split(";")) {
    const idx = part.indexOf("=");
    if (idx === -1) continue;
    const name = part.slice(0, idx).trim();
    const val = part.slice(idx + 1).trim();
    if (name) cookies.set(name, val);
  }
  return cookies;
}

async function verifySessionCookie(cookieHeader, env, nowFn) {
  const cookies = parseCookies(cookieHeader);
  const token = cookies.get(COOKIE_NAME);
  if (!token) return false;
  const dot = token.indexOf(".");
  if (dot <= 0 || token.indexOf(".", dot + 1) !== -1) return false;
  const payloadB64 = token.slice(0, dot);
  const sigB64 = token.slice(dot + 1);
  if (!payloadB64 || !sigB64) return false;

  const expectedSigB64 = await signPayload(payloadB64, env.PREVIEW_COOKIE_SECRET);
  if (!(await timingSafeEqualString(sigB64, expectedSigB64))) {
    return false;
  }

  let payload;
  try {
    payload = JSON.parse(decoder.decode(fromBase64Url(payloadB64)));
  } catch {
    return false;
  }
  if (
    !payload ||
    typeof payload.u !== "string" ||
    typeof payload.exp !== "number" ||
    payload.exp <= nowFn()
  ) {
    return false;
  }
  return timingSafeEqualString(payload.u, env.PREVIEW_AUTH_USER);
}

async function verifyCredentials(username, password, env) {
  const [userOk, passOk] = await Promise.all([
    timingSafeEqualString(username, env.PREVIEW_AUTH_USER),
    timingSafeEqualString(password, env.PREVIEW_AUTH_PASS),
  ]);
  return userOk && passOk;
}

async function verifyBasicAuth(authHeader, env) {
  if (!authHeader) return false;
  const match = authHeader.match(/^Basic\s+([A-Za-z0-9+/=]+)$/i);
  if (!match) return false;
  let decoded;
  try {
    decoded = atob(match[1]);
  } catch {
    return false;
  }
  const colon = decoded.indexOf(":");
  if (colon === -1) return false;
  const username = decoded.slice(0, colon);
  const password = decoded.slice(colon + 1);
  return verifyCredentials(username, password, env);
}

async function isAuthenticated(request, env, nowFn) {
  if (await verifyBasicAuth(request.headers.get("Authorization"), env)) {
    return true;
  }
  return verifySessionCookie(request.headers.get("Cookie"), env, nowFn);
}

function buildSetCookieHeader(value) {
  return `${COOKIE_NAME}=${value}; Path=/mobile-preview; HttpOnly; Secure; SameSite=Lax; Max-Age=${COOKIE_TTL_SECONDS}`;
}

function buildClearCookieHeader() {
  return `${COOKIE_NAME}=; Path=/mobile-preview; HttpOnly; Secure; SameSite=Lax; Max-Age=0`;
}

function unauthenticatedResponse(request, url) {
  const isApi = url.pathname.startsWith("/mobile-preview/api/");
  const accept = request.headers.get("Accept") || "";
  const forceBasic = url.searchParams.get("auth") === "basic";

  if (
    request.method === "GET" &&
    !isApi &&
    accept.includes("text/html") &&
    !forceBasic
  ) {
    const next = sanitizeNext(`${url.pathname}${url.search}`);
    return new Response(renderLoginHtml({ next }), {
      status: 401,
      headers: baseSecurityHeaders({
        "Content-Type": "text/html; charset=utf-8",
      }),
    });
  }

  const basicHeader = {
    "WWW-Authenticate": 'Basic realm="FormBuddy Mobile Preview"',
  };
  if (isApi) {
    return jsonResponse({ error: "Authentication required" }, 401, basicHeader);
  }
  return new Response("Authentication required", {
    status: 401,
    headers: baseSecurityHeaders({
      "Content-Type": "text/plain; charset=utf-8",
      ...basicHeader,
    }),
  });
}

async function handleAuthLogin(request, env, nowFn) {
  if (request.method !== "POST") {
    return new Response("Method Not Allowed", {
      status: 405,
      headers: baseSecurityHeaders({ Allow: "POST" }),
    });
  }

  const contentType = (request.headers.get("Content-Type") || "").toLowerCase();
  const isJson = contentType.includes("application/json");
  let username = "";
  let password = "";
  let next = "/mobile-preview/";

  try {
    if (isJson) {
      const data = await request.json();
      username = typeof data?.username === "string" ? data.username : "";
      password = typeof data?.password === "string" ? data.password : "";
      next = sanitizeNext(data?.next);
    } else {
      const text = await request.text();
      const params = new URLSearchParams(text);
      username = params.get("username") || "";
      password = params.get("password") || "";
      next = sanitizeNext(params.get("next"));
    }
  } catch {
    if (isJson) {
      return jsonResponse({ error: "Invalid request body" }, 400);
    }
    return new Response(
      renderLoginHtml({ next, error: "Invalid form submission." }),
      {
        status: 400,
        headers: baseSecurityHeaders({
          "Content-Type": "text/html; charset=utf-8",
        }),
      },
    );
  }

  const ok = await verifyCredentials(username, password, env);
  if (!ok) {
    if (isJson) {
      return jsonResponse({ error: "Invalid credentials" }, 401);
    }
    return new Response(
      renderLoginHtml({ next, error: "Invalid username or password." }),
      {
        status: 401,
        headers: baseSecurityHeaders({
          "Content-Type": "text/html; charset=utf-8",
        }),
      },
    );
  }

  const cookieValue = await createSessionCookieValue(env, nowFn());
  const setCookie = buildSetCookieHeader(cookieValue);
  if (isJson) {
    return jsonResponse({ ok: true }, 200, { "Set-Cookie": setCookie });
  }
  return new Response(null, {
    status: 303,
    headers: baseSecurityHeaders({
      Location: next,
      "Set-Cookie": setCookie,
    }),
  });
}

function handleAuthLogout(request) {
  if (request.method !== "POST") {
    return new Response("Method Not Allowed", {
      status: 405,
      headers: baseSecurityHeaders({ Allow: "POST" }),
    });
  }
  const accept = (request.headers.get("Accept") || "").toLowerCase();
  const clearCookie = buildClearCookieHeader();
  if (accept.includes("application/json")) {
    return jsonResponse({ ok: true }, 200, { "Set-Cookie": clearCookie });
  }
  return new Response(null, {
    status: 303,
    headers: baseSecurityHeaders({
      Location: "/mobile-preview/",
      "Set-Cookie": clearCookie,
    }),
  });
}

function parseJwtExpiryMs(token, nowMs) {
  try {
    const parts = token.split(".");
    if (parts.length !== 3) return nowMs + TOKEN_FALLBACK_TTL_MS;
    const payload = JSON.parse(decoder.decode(fromBase64Url(parts[1])));
    if (typeof payload?.exp === "number" && Number.isFinite(payload.exp)) {
      return payload.exp * 1000 - TOKEN_REFRESH_BUFFER_MS;
    }
  } catch {
    // Fall back to default TTL
  }
  return nowMs + TOKEN_FALLBACK_TTL_MS;
}

async function getBackendToken(env, fetchFn, nowFn, forceRefresh = false) {
  const key = cacheKey(env);
  const nowMs = nowFn();
  if (
    !forceRefresh &&
    tokenCache &&
    tokenCache.key === key &&
    tokenCache.expMs > nowMs
  ) {
    return tokenCache.token;
  }

  const loginRes = await fetchFn(`${BACKEND_ORIGIN}/api/v1/auth/login`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Accept: "application/json",
    },
    body: JSON.stringify({
      username: env.PREVIEW_API_USER,
      password: env.PREVIEW_API_PASS,
    }),
  });
  if (!loginRes.ok) {
    throw new Error(`Backend login failed (${loginRes.status})`);
  }
  const data = await loginRes.json();
  if (!data || typeof data.token !== "string" || data.token.length === 0) {
    throw new Error("Backend login response missing token");
  }

  tokenCache = {
    key,
    token: data.token,
    expMs: parseJwtExpiryMs(data.token, nowMs),
  };
  return tokenCache.token;
}

async function fetchBackend(upstreamUrl, method, env, fetchFn, nowFn) {
  let token = await getBackendToken(env, fetchFn, nowFn, false);
  let res = await fetchFn(upstreamUrl, {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      Accept: "application/json",
    },
  });
  if (res.status === 401) {
    token = await getBackendToken(env, fetchFn, nowFn, true);
    res = await fetchFn(upstreamUrl, {
      method,
      headers: {
        Authorization: `Bearer ${token}`,
        Accept: "application/json",
      },
    });
  }
  return res;
}

function updateSessionCacheFromHistory(key, items, nowMs) {
  const ids = new Set();
  const list = [];
  if (Array.isArray(items)) {
    for (const item of items) {
      if (item?.archived_at) continue;
      const sid = item?.session_id;
      if (typeof sid === "string" && sid.length > 0 && !ids.has(sid)) {
        ids.add(sid);
        list.push(sid);
      }
    }
  }
  sessionCache = { key, ids, list, fetchedAtMs: nowMs };
  return sessionCache;
}

async function getAllowedSessionCache(env, fetchFn, nowFn, forceRefresh = false) {
  const key = cacheKey(env);
  const nowMs = nowFn();
  if (
    !forceRefresh &&
    sessionCache &&
    sessionCache.key === key &&
    nowMs - sessionCache.fetchedAtMs < SESSION_CACHE_TTL_MS
  ) {
    return sessionCache;
  }

  const historyUrl = `${BACKEND_ORIGIN}/api/v1/history?profile_id=${encodeURIComponent(
    env.PREVIEW_PROFILE_ID,
  )}`;
  const res = await fetchBackend(historyUrl, "GET", env, fetchFn, nowFn);
  if (!res.ok) {
    throw new Error(`Failed to load preview history (${res.status})`);
  }
  const items = await res.json();
  return updateSessionCacheFromHistory(key, items, nowMs);
}

async function isAllowedSession(sessionId, env, fetchFn, nowFn) {
  let cache = await getAllowedSessionCache(env, fetchFn, nowFn, false);
  if (cache.ids.has(sessionId)) return true;

  if (nowFn() - cache.fetchedAtMs > SESSION_FORCE_REFRESH_COOLDOWN_MS) {
    cache = await getAllowedSessionCache(env, fetchFn, nowFn, true);
    return cache.ids.has(sessionId);
  }
  return false;
}

function ensureHighlightCache(key) {
  if (!highlightCache || highlightCache.key !== key) {
    highlightCache = { key, ids: new Set() };
  }
  return highlightCache;
}

function recordHighlights(key, items) {
  const cache = ensureHighlightCache(key);
  if (Array.isArray(items)) {
    for (const item of items) {
      if (typeof item?.id === "number" && Number.isFinite(item.id)) {
        cache.ids.add(item.id);
      }
    }
  }
}

async function isAllowedHighlight(highlightId, env, fetchFn, nowFn) {
  const key = cacheKey(env);
  const cache = ensureHighlightCache(key);
  if (cache.ids.has(highlightId)) return true;

  const sessions = await getAllowedSessionCache(env, fetchFn, nowFn, false);
  const recentSessions = sessions.list.slice(0, MAX_HIGHLIGHT_DISCOVERY_SESSIONS);
  for (const sid of recentSessions) {
    const res = await fetchBackend(
      `${BACKEND_ORIGIN}/api/v1/highlight/${encodeURIComponent(sid)}`,
      "GET",
      env,
      fetchFn,
      nowFn,
    );
    if (!res.ok) continue;
    const items = await res.json().catch(() => null);
    recordHighlights(key, items);
    if (cache.ids.has(highlightId)) return true;
  }
  return false;
}

function isSafePathRaw(pathname) {
  if (!pathname.startsWith("/")) return false;
  if (pathname.includes("\\") || pathname.includes("\0")) return false;
  if (pathname.includes("..")) return false;
  let decoded;
  try {
    decoded = decodeURIComponent(pathname);
  } catch {
    return false;
  }
  if (decoded.includes("..") || decoded.includes("\\") || decoded.includes("\0")) {
    return false;
  }
  return true;
}

function decodeSessionIdSegment(rawSegment) {
  let sid;
  try {
    sid = decodeURIComponent(rawSegment);
  } catch {
    return null;
  }
  if (
    !sid ||
    sid.includes("/") ||
    sid.includes("\\") ||
    sid.includes("..") ||
    sid.includes("?") ||
    sid.includes("#") ||
    sid.includes("\0") ||
    /\s/.test(sid)
  ) {
    return null;
  }
  return sid;
}

function copyUpstreamResponse(upstreamRes) {
  const headers = new Headers();
  const contentType = upstreamRes.headers.get("Content-Type");
  if (contentType) headers.set("Content-Type", contentType);
  for (const [k, v] of Object.entries(
    baseSecurityHeaders({ "X-Preview-Read-Only": "1" }),
  )) {
    headers.set(k, v);
  }
  return new Response(upstreamRes.body, {
    status: upstreamRes.status,
    headers,
  });
}

function copyAllowedParams(sourceParams, targetParams, allowedKeys) {
  for (const key of allowedKeys) {
    const val = sourceParams.get(key);
    if (val !== null && val !== "") {
      targetParams.set(key, val);
    }
  }
}

async function handleApiProxy(request, url, env, fetchFn, nowFn) {
  if (request.method !== "GET" && request.method !== "HEAD") {
    return jsonResponse(
      { error: "Preview mode is read-only", read_only: true },
      403,
      { "X-Preview-Read-Only": "1" },
    );
  }

  const apiPath = url.pathname.slice("/mobile-preview/api".length);
  if (!isSafePathRaw(apiPath)) {
    return jsonResponse({ error: "Invalid path" }, 400);
  }

  const profileId = env.PREVIEW_PROFILE_ID;
  const key = cacheKey(env);
  const method = request.method;

  try {
    // 1. GET /profiles (filter response strictly to PREVIEW_PROFILE_ID)
    if (apiPath === "/profiles") {
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/profiles`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      if (!upstreamRes.ok || method === "HEAD") {
        return copyUpstreamResponse(upstreamRes);
      }
      const profiles = await upstreamRes.json();
      const filtered = Array.isArray(profiles)
        ? profiles.filter((p) => String(p?.id) === String(profileId))
        : [];
      return jsonResponse(filtered, 200, { "X-Preview-Read-Only": "1" });
    }

    // 2. GET /profiles/:id
    const profileMatch = apiPath.match(/^\/profiles\/(\d+)$/);
    if (profileMatch) {
      if (profileMatch[1] !== String(profileId)) {
        return jsonResponse(
          { error: "Forbidden in preview mode" },
          403,
          { "X-Preview-Read-Only": "1" },
        );
      }
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/profiles/${profileId}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 3. GET /history (pin profile_id, strip archived, update allowedSessionIds)
    if (apiPath === "/history") {
      const params = new URLSearchParams();
      params.set("profile_id", profileId);
      copyAllowedParams(url.searchParams, params, ["limit", "missing", "type", "q"]);
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/history?${params.toString()}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      if (!upstreamRes.ok || method === "HEAD") {
        return copyUpstreamResponse(upstreamRes);
      }
      const body = await upstreamRes.json();
      updateSessionCacheFromHistory(key, body, nowFn());
      return jsonResponse(body, upstreamRes.status, { "X-Preview-Read-Only": "1" });
    }

    // 4. GET /strategies/readiness
    if (apiPath === "/strategies/readiness") {
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/strategies/readiness?profile_id=${encodeURIComponent(profileId)}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 5. GET /stretches/recommended
    if (apiPath === "/stretches/recommended") {
      const params = new URLSearchParams();
      params.set("profile_id", profileId);
      copyAllowedParams(url.searchParams, params, ["key"]);
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/stretches/recommended?${params.toString()}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 6. GET /related-wods
    if (apiPath === "/related-wods") {
      const sessionIdParam = url.searchParams.get("session_id");
      if (sessionIdParam) {
        const sid = decodeSessionIdSegment(sessionIdParam);
        if (!sid || !(await isAllowedSession(sid, env, fetchFn, nowFn))) {
          return jsonResponse(
            { error: "Session not accessible in preview mode" },
            403,
            { "X-Preview-Read-Only": "1" },
          );
        }
      }
      const params = new URLSearchParams();
      params.set("profile_id", profileId);
      copyAllowedParams(url.searchParams, params, [
        "movements",
        "limit",
        "session_id",
      ]);
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/related-wods?${params.toString()}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 7. GET /wod-training-load
    if (apiPath === "/wod-training-load") {
      const params = new URLSearchParams();
      params.set("profile_id", profileId);
      copyAllowedParams(url.searchParams, params, ["timezone"]);
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/wod-training-load?${params.toString()}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 8. GET /performance-benchmarks
    if (apiPath === "/performance-benchmarks") {
      const sessionIdParam = url.searchParams.get("session_id");
      if (sessionIdParam) {
        const sid = decodeSessionIdSegment(sessionIdParam);
        if (!sid || !(await isAllowedSession(sid, env, fetchFn, nowFn))) {
          return jsonResponse(
            { error: "Session not accessible in preview mode" },
            403,
            { "X-Preview-Read-Only": "1" },
          );
        }
      }
      const params = new URLSearchParams();
      params.set("profile_id", profileId);
      copyAllowedParams(url.searchParams, params, [
        "movement",
        "movements",
        "limit",
        "session_id",
      ]);
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/performance-benchmarks?${params.toString()}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 9. Static catalog reads
    if (
      apiPath === "/movements" ||
      apiPath === "/movement-groups" ||
      apiPath === "/injuries"
    ) {
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1${apiPath}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 10. Session-scoped endpoints (must belong to PREVIEW_PROFILE_ID non-archived history)
    const videoMatch = apiPath.match(/^\/video-download\/([^/]+)$/);
    if (videoMatch) {
      const sid = decodeSessionIdSegment(videoMatch[1]);
      if (!sid || !(await isAllowedSession(sid, env, fetchFn, nowFn))) {
        return jsonResponse(
          { error: "Session not accessible in preview mode" },
          403,
          { "X-Preview-Read-Only": "1" },
        );
      }
      const rawKind = url.searchParams.get("kind") || "merged";
      const kind = ALLOWED_VIDEO_KINDS.has(rawKind) ? rawKind : "merged";
      const params = new URLSearchParams({ kind, profile_id: profileId });
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/video-download/${encodeURIComponent(sid)}?${params.toString()}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    const chunkMatch = apiPath.match(/^\/chunk-analysis\/([^/]+)$/);
    if (chunkMatch) {
      const sid = decodeSessionIdSegment(chunkMatch[1]);
      if (!sid || !(await isAllowedSession(sid, env, fetchFn, nowFn))) {
        return jsonResponse(
          { error: "Session not accessible in preview mode" },
          403,
          { "X-Preview-Read-Only": "1" },
        );
      }
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/chunk-analysis/${encodeURIComponent(sid)}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    const highlightMatch = apiPath.match(/^\/highlight\/([^/]+)$/);
    if (highlightMatch) {
      const sid = decodeSessionIdSegment(highlightMatch[1]);
      if (!sid || !(await isAllowedSession(sid, env, fetchFn, nowFn))) {
        return jsonResponse(
          { error: "Session not accessible in preview mode" },
          403,
          { "X-Preview-Read-Only": "1" },
        );
      }
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/highlight/${encodeURIComponent(sid)}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      if (!upstreamRes.ok || method === "HEAD") {
        return copyUpstreamResponse(upstreamRes);
      }
      const body = await upstreamRes.json();
      recordHighlights(key, body);
      return jsonResponse(body, upstreamRes.status, { "X-Preview-Read-Only": "1" });
    }

    const sessionSubMatch = apiPath.match(
      /^\/sessions\/([^/]+)\/(activity-summary|workout-progress|wod-training|share-context)$/,
    );
    if (sessionSubMatch) {
      const sid = decodeSessionIdSegment(sessionSubMatch[1]);
      const sub = sessionSubMatch[2];
      if (!sid || !(await isAllowedSession(sid, env, fetchFn, nowFn))) {
        return jsonResponse(
          { error: "Session not accessible in preview mode" },
          403,
          { "X-Preview-Read-Only": "1" },
        );
      }
      const query =
        sub === "activity-summary" || sub === "share-context"
          ? `?profile_id=${encodeURIComponent(profileId)}`
          : "";
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/sessions/${encodeURIComponent(sid)}/${sub}${query}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 11. GET /highlight-download/:id
    const hlDownloadMatch = apiPath.match(/^\/highlight-download\/(\d+)$/);
    if (hlDownloadMatch) {
      const hlId = Number(hlDownloadMatch[1]);
      if (
        !Number.isSafeInteger(hlId) ||
        !(await isAllowedHighlight(hlId, env, fetchFn, nowFn))
      ) {
        return jsonResponse(
          { error: "Highlight not accessible in preview mode" },
          403,
          { "X-Preview-Read-Only": "1" },
        );
      }
      const upstreamRes = await fetchBackend(
        `${BACKEND_ORIGIN}/api/v1/highlight-download/${hlId}`,
        method,
        env,
        fetchFn,
        nowFn,
      );
      return copyUpstreamResponse(upstreamRes);
    }

    // 12. Reject everything else
    return jsonResponse(
      { error: "Endpoint disabled in preview mode" },
      403,
      { "X-Preview-Read-Only": "1" },
    );
  } catch (err) {
    return jsonResponse(
      { error: err instanceof Error ? err.message : "Preview proxy error" },
      502,
      { "X-Preview-Read-Only": "1" },
    );
  }
}

async function handleStaticProxy(request, url, fetchFn) {
  if (request.method !== "GET" && request.method !== "HEAD") {
    return new Response("Method Not Allowed", {
      status: 405,
      headers: baseSecurityHeaders({ Allow: "GET, HEAD" }),
    });
  }

  if (url.pathname === "/mobile-preview") {
    return new Response(null, {
      status: 302,
      headers: baseSecurityHeaders({
        Location: `/mobile-preview/${url.search}`,
      }),
    });
  }

  const subPath = url.pathname.slice("/mobile-preview".length);
  if (!isSafePathRaw(subPath)) {
    return new Response("Bad Request", {
      status: 400,
      headers: baseSecurityHeaders({
        "Content-Type": "text/plain; charset=utf-8",
      }),
    });
  }

  const isRoot = subPath === "/" || subPath === "";
  const targetPath = isRoot ? "/index.html" : subPath;
  let upstreamRes = await fetchFn(`${GCS_PREVIEW_ORIGIN}${targetPath}`, {
    method: request.method,
  });

  const lastSegment = subPath.slice(subPath.lastIndexOf("/") + 1);
  const hasExtension = lastSegment.includes(".");
  if (upstreamRes.status === 404 && !isRoot && !hasExtension) {
    upstreamRes = await fetchFn(`${GCS_PREVIEW_ORIGIN}/index.html`, {
      method: request.method,
    });
  }

  const isHashedAsset =
    upstreamRes.ok && subPath.startsWith("/assets/") && hasExtension;
  const headers = new Headers();
  const contentType = upstreamRes.headers.get("Content-Type");
  if (contentType) headers.set("Content-Type", contentType);
  const security = baseSecurityHeaders({
    "Cache-Control": isHashedAsset
      ? "private, max-age=3600"
      : "private, no-store",
  });
  for (const [k, v] of Object.entries(security)) {
    headers.set(k, v);
  }

  return new Response(upstreamRes.body, {
    status: upstreamRes.status,
    headers,
  });
}

export async function handleMobilePreview(request, env, options = {}) {
  const fetchFn = options.fetchFn || fetch;
  const nowFn = options.nowFn || (() => Date.now());
  const url = new URL(request.url);

  if (!isValidConfig(env)) {
    if (url.pathname.startsWith("/mobile-preview/api/")) {
      return jsonResponse({ error: "Preview not configured" }, 503);
    }
    return new Response("Mobile preview is not configured.", {
      status: 503,
      headers: baseSecurityHeaders({
        "Content-Type": "text/plain; charset=utf-8",
      }),
    });
  }

  if (url.pathname === "/mobile-preview/__auth") {
    return handleAuthLogin(request, env, nowFn);
  }
  if (url.pathname === "/mobile-preview/__logout") {
    return handleAuthLogout(request);
  }

  if (!(await isAuthenticated(request, env, nowFn))) {
    return unauthenticatedResponse(request, url);
  }

  if (url.pathname.startsWith("/mobile-preview/api/")) {
    return handleApiProxy(request, url, env, fetchFn, nowFn);
  }
  if (url.pathname === "/mobile-preview/api") {
    return jsonResponse(
      { error: "Endpoint disabled in preview mode" },
      403,
      { "X-Preview-Read-Only": "1" },
    );
  }

  return handleStaticProxy(request, url, fetchFn);
}

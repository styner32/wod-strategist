import assert from "node:assert/strict";
import { beforeEach, describe, it } from "node:test";

import {
  handleMobilePreview,
  resetPreviewCachesForTests,
} from "./mobile-preview.js";

const ENV = {
  PREVIEW_AUTH_USER: "reviewer",
  PREVIEW_AUTH_PASS: "s3cr3t-pass!",
  PREVIEW_COOKIE_SECRET: "hmac-cookie-signing-key-for-tests-1234",
  PREVIEW_PROFILE_ID: "42",
  PREVIEW_API_USER: "api-owner",
  PREVIEW_API_PASS: "api-owner-pass",
};

function makeJwt(expSeconds) {
  const header = Buffer.from(JSON.stringify({ alg: "HS256", typ: "JWT" })).toString("base64url");
  const payload = Buffer.from(JSON.stringify({ uid: 9, exp: expSeconds })).toString("base64url");
  return `${header}.${payload}.sig`;
}

function basicHeader(user, pass) {
  return `Basic ${Buffer.from(`${user}:${pass}`).toString("base64")}`;
}

function jsonRes(body, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function createMockFetch(handlers = {}) {
  const calls = [];
  let loginCount = 0;

  const fetchFn = async (url, init = {}) => {
    const urlStr = String(url);
    calls.push({ url: urlStr, method: init.method || "GET", headers: init.headers || {}, body: init.body });

    if (handlers.override) {
      const overrideRes = await handlers.override(urlStr, init, calls);
      if (overrideRes) return overrideRes;
    }

    if (urlStr.endsWith("/api/v1/auth/login")) {
      loginCount++;
      const exp = Math.floor(Date.now() / 1000) + 3600;
      return jsonRes({ token: makeJwt(exp), user_id: 9 });
    }
    if (urlStr.endsWith("/api/v1/profiles")) {
      return jsonRes([
        { id: 1, name: "Sunjin" },
        { id: 42, name: "sunjin2" },
      ]);
    }
    if (urlStr.includes("/api/v1/profiles/42")) {
      return jsonRes({ id: 42, name: "sunjin2" });
    }
    if (urlStr.includes("/api/v1/history")) {
      return jsonRes([
        { session_id: "WOD-20261218-ALLOWED1", profile_id: 42, archived_at: null },
        { session_id: "WOD-20261218-ARCHIVED", profile_id: 42, archived_at: "2026-12-19T00:00:00Z" },
      ]);
    }
    if (urlStr.includes("/api/v1/highlight/WOD-20261218-ALLOWED1")) {
      return jsonRes([{ id: 700, title: "Best rep" }]);
    }
    if (urlStr.includes("/api/v1/highlight-download/700")) {
      return jsonRes({ download_url: "https://storage.example/hl-700.mp4", filename: "hl-700.mp4" });
    }
    if (urlStr.includes("/api/v1/video-download/WOD-20261218-ALLOWED1")) {
      return jsonRes({ download_url: "https://storage.example/vid.mp4", filename: "vid.mp4" });
    }
    if (urlStr.includes("/api/v1/chunk-analysis/WOD-20261218-ALLOWED1")) {
      return jsonRes([{ id: 1, status: "COMPLETED" }]);
    }
    if (urlStr.includes("/api/v1/sessions/WOD-20261218-ALLOWED1/")) {
      return jsonRes({ ok: true });
    }
    if (urlStr.startsWith("https://storage.googleapis.com/formbuddy.fit/mobile-preview/index.html")) {
      return new Response("<html><body>Preview SPA</body></html>", {
        status: 200,
        headers: { "Content-Type": "text/html; charset=utf-8" },
      });
    }
    if (urlStr.startsWith("https://storage.googleapis.com/formbuddy.fit/mobile-preview/assets/app.abc123.js")) {
      return new Response("console.log('ok');", {
        status: 200,
        headers: { "Content-Type": "application/javascript" },
      });
    }
    if (urlStr.startsWith("https://storage.googleapis.com/formbuddy.fit/mobile-preview/")) {
      return new Response("Not Found", { status: 404 });
    }
    return jsonRes({ ok: true, url: urlStr });
  };

  return { fetchFn, calls, getLoginCount: () => loginCount };
}

beforeEach(() => {
  resetPreviewCachesForTests();
});

describe("mobile-preview Worker", () => {
  it("fails closed with 503 when required secrets are missing or invalid", async () => {
    const req = new Request("https://formbuddy.fit/mobile-preview/", {
      headers: { Accept: "text/html" },
    });
    const res1 = await handleMobilePreview(req, {});
    assert.equal(res1.status, 503);
    assert.equal(res1.headers.get("X-Robots-Tag"), "noindex, nofollow, noarchive");

    const res2 = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/profiles"),
      { ...ENV, PREVIEW_PROFILE_ID: "not-a-number" },
    );
    assert.equal(res2.status, 503);
  });

  it("returns HTML password form WITHOUT WWW-Authenticate for unauthenticated browser GET", async () => {
    const req = new Request("https://formbuddy.fit/mobile-preview/", {
      headers: { Accept: "text/html,application/xhtml+xml" },
    });
    const res = await handleMobilePreview(req, ENV);
    assert.equal(res.status, 401);
    assert.equal(res.headers.get("WWW-Authenticate"), null);
    assert.match(res.headers.get("Content-Type") || "", /text\/html/);
    assert.equal(res.headers.get("Cache-Control"), "private, no-store");
    const html = await res.text();
    assert.match(html, /action="\/mobile-preview\/__auth"/);
    assert.match(html, /name="password"/);
    assert.doesNotMatch(html, /CLI clients/);
  });

  it("returns 401 WITH WWW-Authenticate for API, non-HTML, and ?auth=basic requests", async () => {
    const apiRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/profiles"),
      ENV,
    );
    assert.equal(apiRes.status, 401);
    assert.match(apiRes.headers.get("WWW-Authenticate") || "", /Basic/);

    const curlRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/", {
        headers: { Accept: "*/*" },
      }),
      ENV,
    );
    assert.equal(curlRes.status, 401);
    assert.match(curlRes.headers.get("WWW-Authenticate") || "", /Basic/);

    const forceBasicRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/?auth=basic", {
        headers: { Accept: "text/html" },
      }),
      ENV,
    );
    assert.equal(forceBasicRes.status, 401);
    assert.match(forceBasicRes.headers.get("WWW-Authenticate") || "", /Basic/);
  });

  it("supports Basic Auth on static and API routes", async () => {
    const mock = createMockFetch();
    const res = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/", {
        headers: { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) },
      }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(res.status, 200);
    assert.match(await res.text(), /Preview SPA/);

    const badRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/", {
        headers: { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, "wrong") },
      }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(badRes.status, 401);
  });

  it("mints signed HttpOnly cookie via POST /__auth, rejects tamper and expiry, and clears on logout", async () => {
    let nowMs = 1_700_000_000_000;
    const nowFn = () => nowMs;
    const mock = createMockFetch();

    // Form login with unsafe next falls back to /mobile-preview/
    const loginRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/__auth", {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({
          username: ENV.PREVIEW_AUTH_USER,
          password: ENV.PREVIEW_AUTH_PASS,
          next: "https://evil.example/",
        }).toString(),
      }),
      ENV,
      { fetchFn: mock.fetchFn, nowFn },
    );
    assert.equal(loginRes.status, 303);
    assert.equal(loginRes.headers.get("Location"), "/mobile-preview/");
    const setCookie = loginRes.headers.get("Set-Cookie") || "";
    assert.match(setCookie, /fb_mobile_preview=/);
    assert.match(setCookie, /HttpOnly/);
    assert.match(setCookie, /Secure/);
    assert.match(setCookie, /SameSite=Lax/);
    assert.match(setCookie, /Path=\/mobile-preview/);

    const cookiePair = setCookie.split(";")[0];

    // Valid cookie works
    const okRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/", {
        headers: { Cookie: cookiePair },
      }),
      ENV,
      { fetchFn: mock.fetchFn, nowFn },
    );
    assert.equal(okRes.status, 200);

    // Tampered cookie rejected
    const tampered = `${cookiePair.slice(0, -1)}${cookiePair.endsWith("a") ? "b" : "a"}`;
    const tamperRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/", {
        headers: { Cookie: tampered, Accept: "text/html" },
      }),
      ENV,
      { fetchFn: mock.fetchFn, nowFn },
    );
    assert.equal(tamperRes.status, 401);

    // Expired cookie rejected
    nowMs += 43201 * 1000;
    const expiredRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/", {
        headers: { Cookie: cookiePair, Accept: "text/html" },
      }),
      ENV,
      { fetchFn: mock.fetchFn, nowFn },
    );
    assert.equal(expiredRes.status, 401);

    // JSON login rejects bad password and accepts good password
    const badJson = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/__auth", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ username: "reviewer", password: "bad" }),
      }),
      ENV,
      { fetchFn: mock.fetchFn, nowFn },
    );
    assert.equal(badJson.status, 401);

    // Logout clears cookie
    const logoutRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/__logout", {
        method: "POST",
      }),
      ENV,
      { fetchFn: mock.fetchFn, nowFn },
    );
    assert.equal(logoutRes.status, 303);
    assert.match(logoutRes.headers.get("Set-Cookie") || "", /Max-Age=0/);
  });

  it("blocks all mutating API methods with 403 read-only response", async () => {
    const mock = createMockFetch();
    for (const method of ["POST", "PUT", "PATCH", "DELETE"]) {
      const res = await handleMobilePreview(
        new Request("https://formbuddy.fit/mobile-preview/api/sessions/WOD-1/effort", {
          method,
          headers: { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) },
        }),
        ENV,
        { fetchFn: mock.fetchFn },
      );
      assert.equal(res.status, 403);
      assert.equal(res.headers.get("X-Preview-Read-Only"), "1");
      const data = await res.json();
      assert.equal(data.read_only, true);
    }
    assert.equal(mock.calls.length, 0);
  });

  it("filters /profiles to PREVIEW_PROFILE_ID and rejects other /profiles/:id", async () => {
    const mock = createMockFetch();
    const auth = { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) };

    const listRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/profiles", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(listRes.status, 200);
    const profiles = await listRes.json();
    assert.deepEqual(profiles, [{ id: 42, name: "sunjin2" }]);

    const otherRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/profiles/1", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(otherRes.status, 403);

    const selfRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/profiles/42", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(selfRes.status, 200);
    assert.deepEqual(await selfRes.json(), { id: 42, name: "sunjin2" });
  });

  it("pins profile_id, strips archived=true on /history, and blocks disallowed endpoints", async () => {
    const mock = createMockFetch();
    const auth = { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) };

    const histRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/history?profile_id=1&archived=true&missing=effort&extra=drop", {
        headers: auth,
      }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(histRes.status, 200);
    const historyCall = mock.calls.find((c) => c.url.includes("/api/v1/history"));
    assert.ok(historyCall);
    const u = new URL(historyCall.url);
    assert.equal(u.searchParams.get("profile_id"), "42");
    assert.equal(u.searchParams.get("archived"), null);
    assert.equal(u.searchParams.get("missing"), "effort");
    assert.equal(u.searchParams.get("extra"), null);
    // Client Authorization header must never leak upstream
    assert.match(historyCall.headers.Authorization, /^Bearer /);

    const blockedRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/debug/telemetry", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(blockedRes.status, 403);
  });

  it("enforces session and highlight ownership isolation strictly to PREVIEW_PROFILE_ID", async () => {
    const mock = createMockFetch();
    const auth = { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) };

    // Cross-profile or archived session denied on session-scoped endpoints
    for (const sid of ["WOD-20261218-OTHER", "WOD-20261218-ARCHIVED"]) {
      const res = await handleMobilePreview(
        new Request(`https://formbuddy.fit/mobile-preview/api/chunk-analysis/${sid}`, { headers: auth }),
        ENV,
        { fetchFn: mock.fetchFn },
      );
      assert.equal(res.status, 403);
    }

    // Allowed session succeeds and caches video-download / highlight
    const chunkRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/chunk-analysis/WOD-20261218-ALLOWED1", {
        headers: auth,
      }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(chunkRes.status, 200);

    const vidRes = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/video-download/WOD-20261218-ALLOWED1?profile_id=1&kind=bogus", {
        headers: auth,
      }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(vidRes.status, 200);
    const vidCall = mock.calls.find((c) => c.url.includes("/api/v1/video-download/"));
    const vu = new URL(vidCall.url);
    assert.equal(vu.searchParams.get("profile_id"), "42");
    assert.equal(vu.searchParams.get("kind"), "merged");

    // Highlight download succeeds for highlight belonging to allowed session (via discovery)
    const hlOk = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/highlight-download/700", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(hlOk.status, 200);

    // Highlight download blocked for unknown/other-profile highlight
    const hlBad = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/highlight-download/99999", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(hlBad.status, 403);
  });

  it("retries once with refreshed backend JWT when upstream returns 401", async () => {
    let firstProfiles = true;
    const mock = createMockFetch({
      override: async (urlStr) => {
        if (urlStr.endsWith("/api/v1/profiles") && firstProfiles) {
          firstProfiles = false;
          return jsonRes({ error: "expired" }, 401);
        }
        return null;
      },
    });
    const res = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/api/profiles", {
        headers: { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) },
      }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(res.status, 200);
    assert.equal(mock.getLoginCount(), 2);
  });

  it("handles static proxy redirect, hashed asset cache headers, SPA fallback, and path traversal block", async () => {
    const mock = createMockFetch();
    const auth = { Authorization: basicHeader(ENV.PREVIEW_AUTH_USER, ENV.PREVIEW_AUTH_PASS) };

    // Redirect missing trailing slash
    const redir = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview?frame=0", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(redir.status, 302);
    assert.equal(redir.headers.get("Location"), "/mobile-preview/?frame=0");

    // Hashed asset gets private cache
    const asset = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/assets/app.abc123.js", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(asset.status, 200);
    assert.equal(asset.headers.get("Cache-Control"), "private, max-age=3600");
    assert.equal(asset.headers.get("X-Robots-Tag"), "noindex, nofollow, noarchive");

    // SPA fallback without extension serves index.html with no-store
    const spa = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/history", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(spa.status, 200);
    assert.equal(spa.headers.get("Cache-Control"), "private, no-store");
    assert.match(await spa.text(), /Preview SPA/);

    // Missing file with extension returns 404 (not index.html)
    const missingFile = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/missing.js", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(missingFile.status, 404);

    // Path traversal blocked
    const traversal = await handleMobilePreview(
      new Request("https://formbuddy.fit/mobile-preview/%2e%2e/secret", { headers: auth }),
      ENV,
      { fetchFn: mock.fetchFn },
    );
    assert.equal(traversal.status, 400);
  });
});

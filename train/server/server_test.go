package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerSecurityAndMediaRangeAndSPA(t *testing.T) {
	dataDir, store := setupTestDataDir(t)
	uiDist := t.TempDir()
	if err := os.WriteFile(filepath.Join(uiDist, "index.html"), []byte("<!doctype html><title>Studio</title>"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(store, uiDist)

	// Health & Bootstrap.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("health unexpected: code=%d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}

	// Missing X-FormBuddy-Studio -> 403.
	req := httptest.NewRequest(http.MethodPatch, "/api/decisions", strings.NewReader(`{"decisions":{"r2":"accept"}}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without studio header, got %d", rec.Code)
	}

	// Cross-origin Origin -> 403.
	req = httptest.NewRequest(http.MethodPatch, "/api/decisions", strings.NewReader(`{"decisions":{"r2":"accept"}}`))
	req.Header.Set(studioHeaderName, studioHeaderValue)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin request, got %d", rec.Code)
	}

	// Valid loopback mutation -> 200.
	req = httptest.NewRequest(http.MethodPatch, "/api/decisions", strings.NewReader(`{"decisions":{"r2":"accept"}}`))
	req.Header.Set(studioHeaderName, studioHeaderValue)
	req.Header.Set("Origin", "http://127.0.0.1:5174")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid loopback patch, got %d: %s", rec.Code, rec.Body.String())
	}

	// Import conflict -> 409 with conflicts count.
	req = httptest.NewRequest(http.MethodPost, "/api/import", strings.NewReader(`{"version":2,"decisions":{"r1":"reject"}}`))
	req.Header.Set(studioHeaderName, studioHeaderValue)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on conflict, got %d: %s", rec.Code, rec.Body.String())
	}
	var errBody map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody["conflicts"] != float64(1) {
		t.Fatalf("expected conflicts=1, got %+v", errBody)
	}

	// Export endpoint.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/export", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), "motion-decisions.json") {
		t.Fatalf("export unexpected: code=%d cd=%q", rec.Code, rec.Header().Get("Content-Disposition"))
	}

	// Disallowed media paths and JSON files -> 403.
	outsideFile := filepath.Join(t.TempDir(), "escape.mp4")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	s1 := "WOD-20261218-01TEST00000000000000000001"
	if err := os.Symlink(outsideFile, filepath.Join(dataDir, "sessions", s1, "clips", "link.mp4")); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{
		"../decisions.json",
		"sessions/" + s1 + "/rows.json",
		"sessions/" + s1 + "/clips/link.mp4",
		"models/reviewed.json",
	} {
		if _, err := store.ResolveMediaPath(rel); err == nil {
			t.Fatalf("expected ResolveMediaPath(%q) to fail", rel)
		}
	}
	for _, urlPath := range []string{
		"/media/sessions/" + s1 + "/rows.json",
		"/media/sessions/" + s1 + "/clips/link.mp4",
		"/media/models/reviewed.json",
	} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, urlPath, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d", urlPath, rec.Code)
		}
	}

	// Valid media Range request -> 206 Partial Content.
	req = httptest.NewRequest(http.MethodGet, "/media/sessions/"+s1+"/clips/r1.mp4", nil)
	req.Header.Set("Range", "bytes=0-15")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", rec.Code)
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if !bytes.Equal(body, bytes.Repeat([]byte("A"), 16)) {
		t.Fatalf("unexpected range bytes len=%d", len(body))
	}

	// SPA fallback serves index.html.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sessions/anything", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>Studio</title>") {
		t.Fatalf("expected SPA index fallback, got %d: %s", rec.Code, rec.Body.String())
	}
}

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	studioHeaderName  = "X-FormBuddy-Studio"
	studioHeaderValue = "1"
	maxJSONBodyBytes  = 10 << 20 // 10 MiB
)

// Server wires the Store and optional static UI dist directory into an http.Handler.
type Server struct {
	store  *Store
	uiDist string
	mux    *http.ServeMux
}

// NewServer constructs a configured loopback Studio HTTP server.
func NewServer(store *Store, uiDist string) *Server {
	s := &Server{
		store:  store,
		uiDist: uiDist,
		mux:    http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/bootstrap", s.handleBootstrap)
	s.mux.HandleFunc("PATCH /api/decisions", s.requireMutationGuard(s.handlePatchDecisions))
	s.mux.HandleFunc("PATCH /api/relabels", s.requireMutationGuard(s.handlePatchRelabels))
	s.mux.HandleFunc("POST /api/import", s.requireMutationGuard(s.handleImport))
	s.mux.HandleFunc("GET /api/export", s.handleExport)
	s.mux.HandleFunc("GET /media/{path...}", s.handleMedia)
	s.mux.HandleFunc("GET /", s.handleStatic)
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	h := host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		h = parsedHost
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (s *Server) requireMutationGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get(studioHeaderName) != studioHeaderValue {
			writeError(w, http.StatusForbidden, "요청 보안 헤더가 누락되었습니다.")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !isLoopbackHost(u.Host) {
				writeError(w, http.StatusForbidden, "로컬 루프백 이외의 출처는 허용되지 않습니다.")
				return
			}
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func writeStoreError(w http.ResponseWriter, err error) {
	var conflict *ConflictError
	switch {
	case errors.Is(err, ErrLocked):
		writeError(w, http.StatusLocked, err.Error())
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":     conflict.Message,
			"conflicts": conflict.Conflicts,
		})
	case errors.Is(err, ErrValidation):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrForbiddenPath):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, "파일을 찾을 수 없습니다.")
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(out); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "요청 본문이 너무 큽니다.")
			return false
		}
		writeError(w, http.StatusBadRequest, fmt.Sprintf("JSON 요청 파싱 실패: %v", err))
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "JSON 본문에 추가 데이터가 있습니다.")
		return false
	}
	return true
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"profile": s.store.Profile,
	})
}

func (s *Server) handleBootstrap(w http.ResponseWriter, _ *http.Request) {
	resp, err := s.store.LoadBootstrap()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePatchDecisions(w http.ResponseWriter, r *http.Request) {
	var req PatchDecisionsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.PatchDecisions(req.Decisions)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePatchRelabels(w http.ResponseWriter, r *http.Request) {
	var req PatchRelabelsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.PatchRelabels(req.Relabels)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	var req ImportDecisionsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := s.store.ImportDecisions(req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleExport(w http.ResponseWriter, _ *http.Request) {
	data, err := s.store.ExportDecisions()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="motion-decisions.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("path")
	target, err := s.store.ResolveMediaPath(rel)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, target)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/media/") {
		writeError(w, http.StatusNotFound, "경로를 찾을 수 없습니다.")
		return
	}
	if s.uiDist == "" {
		s.writeMissingUI(w)
		return
	}
	indexPath := filepath.Join(s.uiDist, "index.html")
	if info, err := os.Stat(indexPath); err != nil || info.IsDir() {
		s.writeMissingUI(w)
		return
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if cleaned != "" && cleaned != "." && !strings.Contains(cleaned, "..") {
		cand := filepath.Join(s.uiDist, filepath.FromSlash(cleaned))
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			rootReal, errRoot := filepath.EvalSymlinks(s.uiDist)
			candReal, errCand := filepath.EvalSymlinks(cand)
			if errRoot == nil && errCand == nil && strings.HasPrefix(candReal, rootReal+string(os.PathSeparator)) {
				http.ServeFile(w, r, candReal)
				return
			}
		}
	}
	http.ServeFile(w, r, indexPath)
}

func (s *Server) writeMissingUI(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!doctype html>
<html lang="ko">
<head><meta charset="utf-8"><title>FormBuddy Studio</title></head>
<body style="font-family:-apple-system,BlinkMacSystemFont,sans-serif;max-width:680px;margin:48px auto;padding:0 20px;line-height:1.6">
<h1>FormBuddy 로컬 검수 스튜디오 API 실행 중</h1>
<p><code>train/ui/dist</code> 빌드가 아직 없습니다. 아래 명령으로 빌드하거나 개발 서버를 실행하세요.</p>
<pre style="background:#f4f7fb;padding:12px;border-radius:8px">npm --prefix train/ui run build
# 또는 개발 모드
npm --prefix train/ui run dev</pre>
<p>API 상태: <a href="/api/health">/api/health</a></p>
</body></html>`)
}

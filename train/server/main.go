package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func discoverRepoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	dir := wd
	for range 6 {
		if info, err := os.Stat(filepath.Join(dir, "train", "run.py")); err == nil && !info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return wd
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "로컬 바인드 주소 (루프백 전용)")
	profile := flag.Int("profile", 1, "원본 프로필 번호 (재생용 프로필 10 제외)")
	dataRoot := flag.String("data-root", "", "train/data 루트 경로 (기본: 자동 탐색)")
	uiDist := flag.String("ui-dist", "", "train/ui/dist 정적 빌드 경로 (기본: 자동 탐색)")
	flag.Parse()

	host, _, err := net.SplitHostPort(*addr)
	if err != nil || !isLoopbackHost(host) {
		fmt.Fprintf(os.Stderr, "중단 · 보안상 루프백 주소(127.0.0.1, localhost, ::1)만 바인드할 수 있습니다: %s\n", *addr)
		os.Exit(1)
	}
	if *profile <= 0 || *profile == 10 {
		fmt.Fprintln(os.Stderr, "중단 · 양수인 원본 프로필 번호를 지정하세요. 재생용 프로필 10은 제외됩니다.")
		os.Exit(1)
	}

	repoRoot := discoverRepoRoot()
	resolvedDataRoot := *dataRoot
	if resolvedDataRoot == "" {
		resolvedDataRoot = filepath.Join(repoRoot, "train", "data")
	}
	resolvedUIDist := *uiDist
	if resolvedUIDist == "" {
		cand := filepath.Join(repoRoot, "train", "ui", "dist")
		if info, err := os.Stat(filepath.Join(cand, "index.html")); err == nil && !info.IsDir() {
			resolvedUIDist = cand
		}
	}

	dataDir := filepath.Join(resolvedDataRoot, fmt.Sprintf("%d", *profile))
	store := NewStore(*profile, dataDir, repoRoot)
	srv := NewServer(store, resolvedUIDist)

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	uiMode := "API 전용 (train/ui/dist 없음 — npm --prefix train/ui run dev 또는 build)"
	if resolvedUIDist != "" {
		uiMode = resolvedUIDist
	}
	fmt.Printf("FormBuddy 로컬 검수 스튜디오 시작\n")
	fmt.Printf("  주소:   http://%s\n", *addr)
	fmt.Printf("  프로필: %d\n", *profile)
	fmt.Printf("  데이터: %s\n", dataDir)
	fmt.Printf("  UI:     %s\n", uiMode)

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		fmt.Printf("\n종료 신호(%s) 수신 · 서버를 정리합니다.\n", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "중단 · 서버 실행 오류: %v\n", err)
			os.Exit(1)
		}
	}
}

package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"aura/internal/config"
	"aura/internal/db"
	"aura/internal/health"
	"aura/internal/notify"
	"aura/internal/push"
	"aura/internal/queue"
	"aura/internal/server"
)

//go:embed web/**
var webEmbed embed.FS

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}

	// Ensure PATH for child processes includes yt-dlp/deno even if systemd is sparse
	os.Setenv("PATH", cfg.Path+":"+os.Getenv("PATH"))

	store, err := db.Open(filepath.Join(cfg.DataDir, "jobs.json"))
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	logs := queue.NewLogHub()
	// Web Push is optional: a broken push.json must not keep the queue down.
	pusher, err := push.Open(filepath.Join(cfg.DataDir, "push.json"), cfg.PushSubject)
	if err != nil {
		log.Printf("web push disabled: %v", err)
		pusher = nil
	}
	notifier := notify.New(cfg.NotifyURL, cfg.NotifyToken).WithPush(pusher)
	worker := queue.NewWorker(cfg, store, logs, notifier)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker.Start(ctx)
	defer worker.Stop()

	embedded, err := fs.Sub(webEmbed, "web")
	if err != nil {
		log.Fatal(err)
	}
	webFS := embedded
	if dir := os.Getenv("AURA_WEB_DIR"); dir != "" {
		dfs := os.DirFS(dir)
		if _, err := fs.Stat(dfs, "templates"); err != nil {
			log.Printf("AURA_WEB_DIR %s unusable (%v); falling back to embedded web UI", dir, err)
		} else {
			webFS = dfs
			log.Printf("serving web UI from %s", dir)
		}
	}

	checker := health.New(cfg)
	srv := server.New(cfg, store, worker, logs, checker, pusher, webFS)

	// Request contexts derive from baseCtx, which is cancelled on shutdown so
	// long-lived log streams (SSE) and terminal sockets end immediately
	// instead of holding Shutdown for its full timeout.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}

	go func() {
		log.Printf("aura listening on %s", cfg.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	log.Printf("shutting down")
	cancelBase()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}

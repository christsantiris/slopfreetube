package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"slopfreetube/internal/config"
	"slopfreetube/internal/db"
	"slopfreetube/internal/web"
)

func main() {
	cfg := config.Load()

	store, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Failed to initialize SQLite database: %v", err)
	}
	defer store.Close()

	if err := store.Ping(context.Background()); err != nil {
		log.Fatalf("SQLite health check failed: %v", err)
	}
	if purged, err := store.PurgeUnauditedVideos(context.Background()); err == nil && purged > 0 {
		log.Printf("Cleaned up %d un-audited legacy Stage 2 videos from SQLite", purged)
	}

	server := web.NewServer(cfg, store, "static")

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("SlopFreeTube ready at http://localhost:%s", cfg.Port)
	log.Printf("SQLite database: %s (connected)", cfg.DBPath)
	log.Printf("API keys loaded — Gemini: %v | YouTube: %v", cfg.HasGeminiKey(), cfg.HasYouTubeKey())

	// Graceful shutdown on Ctrl+C (SIGINT) or SIGTERM.
	go func() {
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
		<-stop
		log.Println("Shutting down SlopFreeTube...")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}()

	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP server error: %v", err)
	}
}

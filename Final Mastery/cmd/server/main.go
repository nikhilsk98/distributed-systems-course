// Command server runs the Album Store HTTP service.
package main

import (
	"context"
	"log"
	"net/http"
	_ "net/http/pprof" // registers on DefaultServeMux, served only on localhost
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"albumstore/internal/app"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

func main() {
	cfg := app.Config{
		DataDir:         env("DATA_DIR", "data"),
		BaseURL:         env("PUBLIC_BASE_URL", "http://localhost"),
		Workers:         envInt("WORKERS", 4*runtime.NumCPU()),
		QueueSize:       envInt("QUEUE_SIZE", 10000),
		PersistBatch:    envInt("PERSIST_BATCH", 500),
		PersistInterval: time.Duration(envInt("PERSIST_INTERVAL_MS", 10)) * time.Millisecond,
		HealthDrain:     env("HEALTH_DRAIN", "true") == "true",
		StageDir:        os.Getenv("STAGE_DIR"),
		MigrateWorkers:  envInt("MIGRATE_WORKERS", 0),
		AccessLog:       app.AccessLogPath(os.Getenv("ACCESS_LOG"), env("DATA_DIR", "data")),
		ConnClose:       env("CONN_CLOSE", "false") == "1" || env("CONN_CLOSE", "false") == "true",
	}
	st, err := app.New(cfg)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	if env("PPROF", "true") == "true" {
		go func() { log.Println(http.ListenAndServe("localhost:6060", nil)) }()
	}
	srv := &http.Server{
		Addr:              env("ADDR", ":80"),
		Handler:           st,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       0, // large uploads
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	log.Printf("listening on %s (workers=%d drain=%v stage=%q)", srv.Addr, cfg.Workers, cfg.HealthDrain, cfg.StageDir)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	if err := st.Close(); err != nil {
		log.Printf("close: %v", err)
	}
}

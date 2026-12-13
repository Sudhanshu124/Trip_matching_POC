// Command api serves the trip search and join-request endpoints.
//
//	DATABASE_URL=postgres://postgres:postgres@localhost:5432/trips?sslmode=disable go run ./cmd/api
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"tripmatch/internal/app"
	"tripmatch/web"
)

func main() {
	dsn := env("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/trips?sslmode=disable")
	addr := env("ADDR", ":8080")
	maxConns, _ := strconv.Atoi(env("DB_MAX_CONNS", "20"))

	db, err := app.Open(dsn, maxConns)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer db.Close()

	srv := &http.Server{
		Addr:              addr,
		Handler:           (&app.Server{DB: db, LogQueries: os.Getenv("LOG_REQUESTS") == "1", UI: web.Handler()}).Routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("listening on %s (db pool: %d connections)", addr, maxConns)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

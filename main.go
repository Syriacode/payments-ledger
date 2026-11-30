// Command payments-ledger serves the double-entry ledger over HTTP.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Syriacode/payments-ledger/ledger"
)

// The Postgres from docker-compose.yml. Local development only, not a secret.
const defaultDatabaseURL = "postgres://ledger:ledger@127.0.0.1:5434/ledger?sslmode=disable"

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// run connects to Postgres, creates the tables and serves until it fails.
func run() error {
	databaseURL := getenv("DATABASE_URL", defaultDatabaseURL)
	addr := getenv("ADDR", "localhost:8080")

	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		return fmt.Errorf("connect to Postgres: %w", err)
	}
	defer pool.Close()

	store := ledger.NewStore(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.Migrate(ctx); err != nil {
		return err
	}

	// Take the port first, so "listening" is only printed if it worked.
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	// The timeouts stop a stalled client from holding a connection forever.
	server := &http.Server{
		Handler:      newServer(store),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	log.Printf("ledger listening on http://%s", addr)
	return server.Serve(listener)
}

// getenv returns the environment variable, or fallback when it's empty.
func getenv(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

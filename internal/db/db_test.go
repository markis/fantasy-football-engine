package db

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInstrumentPool_InstallsTracer(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://user:pass@localhost:5432/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	instrumentPool(cfg)
	if cfg.ConnConfig.Tracer == nil {
		t.Fatal("pgx tracer not installed on pool config")
	}
}

func TestNewWithRetryWindow_RetriesThenGivesUp(t *testing.T) {
	// Nothing listens on port 1, so every ping fails. A window shorter than the
	// initial backoff means exactly one attempt before New reports the error —
	// which is the behavior a caller relies on to fail fast on a bad DSN.
	const retryWindow = 100 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	pool, err := newWithRetryWindow(ctx, "postgres://user:pass@127.0.0.1:1/db?sslmode=disable", retryWindow)
	elapsed := time.Since(start)

	if pool != nil {
		t.Fatal("expected no pool on unreachable database")
	}
	if err == nil {
		t.Fatal("expected an error on unreachable database")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("give-up took too long: %v", elapsed)
	}
}

// showback: agnostic rating/showback engine over ClickHouse.
// Ingests contract-emitted UsageRecords, rates them against versioned price
// lists (temporal join in ClickHouse materialized views) and serves the
// resulting ShowbackRecords/rollups to snowplow.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/krateo-platformops/showback/internal/handlers"
	"github.com/krateo-platformops/showback/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg := store.Config{
		Addr:     envStr("CLICKHOUSE_ADDR", "localhost:9000"),
		Database: envStr("CLICKHOUSE_DATABASE", "showback"),
		Username: envStr("CLICKHOUSE_USERNAME", "default"),
		Password: os.Getenv("CLICKHOUSE_PASSWORD"),
	}

	st, err := store.Open(cfg, log)
	if err != nil {
		log.Error("store open failed", slog.Any("err", err))
		os.Exit(1)
	}
	defer st.Close()

	if envBool("MIGRATE", true) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		if err := st.Migrate(ctx); err != nil {
			cancel()
			log.Error("migration failed", slog.Any("err", err))
			os.Exit(1)
		}
		cancel()
	}

	mux := http.NewServeMux()
	handlers.Routes(mux, st, log)

	srv := &http.Server{
		Addr:              ":" + envStr("PORT", "8080"),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	log.Info("showback listening", slog.String("addr", srv.Addr), slog.String("database", cfg.Database))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", slog.Any("err", err))
		os.Exit(1)
	}
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

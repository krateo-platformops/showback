package handlers

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

// WithReady keeps /readyz at 503 while the daemon waits for ClickHouse and the migration, and /healthz at 200 throughout.
func TestReadyzWaitsForStartup(t *testing.T) {
	var startupErr = errors.New("waiting for clickhouse")
	mux := http.NewServeMux()
	Routes(mux, &fakeBackend{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, WithReady(func() error { return startupErr }))
	get := func(p string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		return rec.Code
	}
	if get("/readyz") != 503 || get("/healthz") != 200 {
		t.Fatalf("readyz=%d healthz=%d while starting", get("/readyz"), get("/healthz"))
	}
	startupErr = nil
	if get("/readyz") != 200 {
		t.Fatalf("readyz=%d once ready", get("/readyz"))
	}
}

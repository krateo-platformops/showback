//go:build e2e

package telemetry

import (
	"context"
	"os"
	"testing"

	"github.com/krateo-platformops/showback/internal/startup"
)

// TestRealCollector sends spans to a real collector (REAL_COLLECTOR_ENDPOINT, a bare base address); hack/telemetry/real-collector.sh then
// reads what the collector wrote to a file.
func TestRealCollector(t *testing.T) {
	ep := os.Getenv("REAL_COLLECTOR_ENDPOINT")
	if ep == "" {
		t.Skip("REAL_COLLECTOR_ENDPOINT is not set")
	}
	t.Setenv(envEndpoint, ep)
	shutdown, on, err := Setup(context.Background())
	if err != nil || !on {
		t.Fatalf("on=%v err=%v", on, err)
	}
	var g startup.Gate
	g.Open()
	h := Middleware(g.Wrap(testMux())) // the chain main.go runs
	call(h, "GET", "/v1/showback?tenant=REALSENTINELTENANT&from=2026-12-01")
	call(h, "POST", "/v1/usage")
	call(h, "GET", "/healthz")
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

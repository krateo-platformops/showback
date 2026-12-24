package startup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

func TestClassify(t *testing.T) {
	dnsErr := &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "ch", IsNotFound: true}}
	refused := &net.OpError{Op: "dial", Err: &net.OpError{Op: "connect", Err: syscall.ECONNREFUSED}}
	cases := []struct {
		name string
		err  error
		want Class
	}{
		{"dns", fmt.Errorf("migration failed: lookup ch: %w", dnsErr), ClassDNS},
		{"refused", fmt.Errorf("creating database: %w", refused), ClassConnRefused},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), ClassTimeout},
		{"eof", io.EOF, ClassTimeout},
		{"auth wrong password", &clickhouse.Exception{Code: 193, Message: "bad password"}, ClassAuth},
		{"auth failed", fmt.Errorf("wrapped: %w", &clickhouse.Exception{Code: 516}), ClassAuth},
		{"not ready", &clickhouse.Exception{Code: 210}, ClassNotReady},
		{"our ddl is wrong", &clickhouse.Exception{Code: 62, Message: "Syntax error"}, ClassSQL},
		{"unknown", errors.New("something else"), ClassUnknown},
		{"tls: unknown authority", fmt.Errorf("x: %w", x509.UnknownAuthorityError{}), ClassTLS},
		{"tls: wrong name", fmt.Errorf("x: %w", x509.HostnameError{Host: "h"}), ClassTLS},
		{"tls: plain port answered", fmt.Errorf("x: %w", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), ClassTLS},
		{"tls: verification", fmt.Errorf("x: %w", &tls.CertificateVerificationError{Err: errors.New("e")}), ClassTLS},
	}
	for _, c := range cases {
		got := Classify(c.err)
		if got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	for _, c := range []Class{ClassDNS, ClassConnRefused, ClassTimeout, ClassNotReady} {
		if !c.Transient() {
			t.Errorf("%s must be transient", c)
		}
	}
	for _, c := range []Class{ClassAuth, ClassSQL, ClassTLS, ClassUnknown} {
		if c.Transient() {
			t.Errorf("%s must be permanent", c)
		}
	}
}

func TestBackoff(t *testing.T) {
	b := DefaultBackoff
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i, w := range want {
		if got := b.Delay(i + 1); got != w*time.Second {
			t.Errorf("attempt %d: got %s want %ds", i+1, got, w)
		}
	}
	if got := b.Delay(10000); got != 30*time.Second {
		t.Errorf("huge attempt: %s", got)
	}
}

// fakeClock advances only when Sleep is called.
type fakeClock struct {
	now    time.Time
	sleeps []time.Duration
}

func (f *fakeClock) Now() time.Time { return f.now }
func (f *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.sleeps = append(f.sleeps, d)
	f.now = f.now.Add(d)
	return nil
}

var dnsFail = &net.DNSError{Err: "no such host", Name: "ch", IsNotFound: true}

func waiter(clk Clock, deadline time.Duration) (Waiter, *strings.Builder) {
	var sb strings.Builder
	return Waiter{Log: slog.New(slog.NewTextHandler(&sb, nil)), Backoff: DefaultBackoff, Deadline: deadline, Clock: clk}, &sb
}

func TestWaitRetriesTransientThenSucceeds(t *testing.T) {
	clk := &fakeClock{now: time.Unix(0, 0)}
	w, logs := waiter(clk, 0)
	calls := 0
	err := w.Wait(context.Background(), "migration", func(context.Context) error {
		calls++
		switch calls {
		case 1, 2:
			return dnsFail
		case 3:
			return &net.OpError{Err: syscall.ECONNREFUSED}
		}
		return nil
	})
	if err != nil || calls != 4 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	if fmt.Sprint(clk.sleeps) != "[1s 2s 4s]" {
		t.Errorf("sleeps %v", clk.sleeps)
	}
	for _, s := range []string{"class=dns", "class=connection-refused", "level=INFO"} {
		if !strings.Contains(logs.String(), s) {
			t.Errorf("log lacks %q:\n%s", s, logs)
		}
	}
}

func TestWaitPermanentExitsAtOnce(t *testing.T) {
	for name, e := range map[string]error{
		"auth": &clickhouse.Exception{Code: 516, Message: "auth failed"},
		"sql":  &clickhouse.Exception{Code: 62, Message: "syntax"},
	} {
		clk := &fakeClock{now: time.Unix(0, 0)}
		w, _ := waiter(clk, 0)
		calls := 0
		err := w.Wait(context.Background(), "migration", func(context.Context) error { calls++; return e })
		if !errors.Is(err, ErrPermanent) || calls != 1 || len(clk.sleeps) != 0 {
			t.Errorf("%s: err=%v calls=%d sleeps=%v", name, err, calls, clk.sleeps)
		}
	}
}

func TestWaitDeadline(t *testing.T) {
	clk := &fakeClock{now: time.Unix(0, 0)}
	w, _ := waiter(clk, 10*time.Second)
	err := w.Wait(context.Background(), "migration", func(context.Context) error { return dnsFail })
	if err == nil || errors.Is(err, ErrPermanent) || !strings.Contains(err.Error(), "not ready after 10s") {
		t.Fatalf("err=%v", err)
	}
	var total time.Duration
	for _, s := range clk.sleeps {
		total += s
	}
	if total > 10*time.Second {
		t.Errorf("slept %s past the deadline", total)
	}
}

func TestWaitStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w, _ := waiter(&fakeClock{now: time.Unix(0, 0)}, 0)
	err := w.Wait(ctx, "migration", func(context.Context) error { cancel(); return dnsFail })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestGate(t *testing.T) {
	var g Gate
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	code := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code
	}
	if code("/healthz") != 200 || code("/readyz") != 200 {
		t.Error("probes must pass the gate")
	}
	if code("/v1/showback") != 503 || g.Ready() == nil {
		t.Error("data endpoints and readiness must refuse before Open")
	}
	g.Open()
	if code("/v1/showback") != 200 || g.Ready() != nil {
		t.Error("open gate must pass")
	}
}

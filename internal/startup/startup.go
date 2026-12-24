// Package startup holds what the daemon does between "process started" and "schema migrated": it waits for ClickHouse, with a capped
// exponential backoff, instead of exiting while ClickHouse is still coming up (a cluster scaling up from zero starts both at once).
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// Class says what a startup error means for the wait.
type Class string

const (
	ClassDNS         Class = "dns"
	ClassConnRefused Class = "connection-refused"
	ClassTimeout     Class = "timeout"
	ClassNotReady    Class = "clickhouse-not-ready"
	ClassAuth        Class = "auth"
	ClassSQL         Class = "migration-sql"
	ClassTLS         Class = "tls"
	ClassUnknown     Class = "unknown"
)

// Transient reports whether waiting can fix a class. Auth, a SQL error in our own DDL and anything not recognised are permanent: a
// misconfiguration must fail loudly, not hide behind endless retries.
func (c Class) Transient() bool {
	switch c {
	case ClassDNS, ClassConnRefused, ClassTimeout, ClassNotReady:
		return true
	}
	return false
}

// ClickHouse server error codes (src/Common/ErrorCodes.cpp).
var (
	authCodes = map[int32]bool{
		192: true, // UNKNOWN_USER
		193: true, // WRONG_PASSWORD
		194: true, // REQUIRED_PASSWORD
		516: true, // AUTHENTICATION_FAILED
		497: true, // ACCESS_DENIED
	}
	notReadyCodes = map[int32]bool{
		159:  true, // TIMEOUT_EXCEEDED
		202:  true, // TOO_MANY_SIMULTANEOUS_QUERIES
		203:  true, // NO_FREE_CONNECTION
		209:  true, // SOCKET_TIMEOUT
		210:  true, // NETWORK_ERROR
		242:  true, // TABLE_IS_READ_ONLY
		319:  true, // UNKNOWN_STATUS_OF_INSERT
		999:  true, // KEEPER_EXCEPTION
		1002: true, // UNKNOWN_EXCEPTION while starting
	}
)

// Classify puts an error from the connection or the migration into a Class.
func Classify(err error) Class {
	if err == nil {
		return ClassUnknown
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) {
		switch {
		case authCodes[ex.Code]:
			return ClassAuth
		case notReadyCodes[ex.Code]:
			return ClassNotReady
		}
		return ClassSQL
	}
	var (
		certErr *tls.CertificateVerificationError
		unknown x509.UnknownAuthorityError
		hostErr x509.HostnameError
		invalid x509.CertificateInvalidError
		rec     tls.RecordHeaderError // TLS is on but the address answered without TLS: most likely the plain port
	)
	if errors.As(err, &certErr) || errors.As(err, &unknown) || errors.As(err, &hostErr) || errors.As(err, &invalid) || errors.As(err, &rec) {
		return ClassTLS
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return ClassDNS
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return ClassConnRefused
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ClassTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return ClassTimeout
	}
	return ClassUnknown
}

// Backoff is a capped exponential delay: Initial, then doubling, never above Max.
type Backoff struct{ Initial, Max time.Duration }

// DefaultBackoff is 1s doubling to 30s.
var DefaultBackoff = Backoff{Initial: time.Second, Max: 30 * time.Second}

// Delay is the wait before retry number attempt (1 is the first retry).
func (b Backoff) Delay(attempt int) time.Duration {
	d := b.Initial
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= b.Max {
			return b.Max
		}
	}
	if d > b.Max {
		return b.Max
	}
	return d
}

// Clock is what Wait needs of time, so tests inject one.
type Clock interface {
	Now() time.Time
	// Sleep waits d or until ctx is done (then returns its error).
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Waiter retries Step until it succeeds.
type Waiter struct {
	Log     *slog.Logger
	Backoff Backoff
	// Deadline bounds the whole wait for transient errors; 0 waits indefinitely.
	Deadline time.Duration
	Clock    Clock // nil: the real one
}

// ErrPermanent wraps an error that waiting cannot fix.
var ErrPermanent = errors.New("permanent startup error")

// Wait calls step until it returns nil. A permanent error, an exceeded deadline or a done ctx ends it with an error. Each failed
// attempt is logged at info level with its class.
func (w Waiter) Wait(ctx context.Context, what string, step func(context.Context) error) error {
	clk := w.Clock
	if clk == nil {
		clk = realClock{}
	}
	b := w.Backoff
	if b.Initial <= 0 {
		b = DefaultBackoff
	}
	start := clk.Now()
	for attempt := 1; ; attempt++ {
		err := step(ctx)
		if err == nil {
			if attempt > 1 {
				w.Log.Info("clickhouse is ready", slog.String("step", what), slog.Int("attempts", attempt))
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		class := Classify(err)
		if !class.Transient() {
			return fmt.Errorf("%w: %s (%s): %w", ErrPermanent, what, class, err)
		}
		delay := b.Delay(attempt)
		if w.Deadline > 0 && clk.Now().Add(delay).Sub(start) > w.Deadline {
			return fmt.Errorf("clickhouse not ready after %s: %s (%s): %w", w.Deadline, what, class, err)
		}
		w.Log.Info("waiting for clickhouse", slog.String("step", what), slog.String("class", string(class)),
			slog.Int("attempt", attempt), slog.Duration("retryIn", delay), slog.String("err", err.Error()))
		if err := clk.Sleep(ctx, delay); err != nil {
			return err
		}
	}
}

// Gate holds the data endpoints back until Open: /healthz and /readyz pass through (readyz is gated by the handler itself, through
// Ready), everything else answers 503 so a caller retries instead of hitting an unmigrated schema.
type Gate struct{ open atomic.Bool }

// Open marks the schema migrated.
func (g *Gate) Open() { g.open.Store(true) }

// Ready is nil once open.
func (g *Gate) Ready() error {
	if !g.open.Load() {
		return errors.New("waiting for clickhouse and the schema migration")
	}
	return nil
}

// Wrap puts the gate in front of next.
func (g *Gate) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.open.Load() && r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			http.Error(w, "starting: waiting for clickhouse", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

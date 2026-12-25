package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// jwksCA holds the trust of the JWKS connection: the system roots plus one CA file, read again for every new connection.
//
// A changed good file replaces the pool, so a renewed CA is trusted at the next fetch without a restart. A file that
// turns unreadable or empty after start keeps the last good CA in use (never "trust nothing", never "trust anything") and
// the problem is logged with the time since which the file is unusable, again at most once an hour while it lasts. At start an unreadable or empty file is an error (see newJWKSClient).
// Mount the file from a directory, not with a single-file (subPath) mount, or a replaced ConfigMap never shows up.
type jwksCA struct {
	path string
	log  *slog.Logger

	// now is the clock (tests replace it).
	now func() time.Time

	mu       sync.Mutex
	pem      []byte
	pool     *x509.CertPool
	badSince time.Time // when the file was first seen unusable; zero while it is usable
	lastWarn time.Time // when the warning was last written
	lastBad  string    // the problem of the last warning
}

// jwksCAWarnEvery is how often the warning about a file that stays unusable is written again: at most once an hour, so a log
// alert can find it without being flooded by every key fetch.
const jwksCAWarnEvery = time.Hour

func systemRoots() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return x509.NewCertPool()
	}
	return pool
}

// load reads the file and returns its content with the pool (system roots plus the file), or an error naming the file.
func (c *jwksCA) load() ([]byte, *x509.CertPool, error) {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return nil, nil, fmt.Errorf("jwt: the CA file %q cannot be read: %w", c.path, err)
	}
	pool := systemRoots()
	if !pool.AppendCertsFromPEM(b) {
		return nil, nil, fmt.Errorf("jwt: the CA file %q is empty or holds no certificate", c.path)
	}
	return b, pool, nil
}

// current returns the pool for a new connection.
func (c *jwksCA) current() *x509.CertPool {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, pool, err := c.load()
	now := c.now()
	if err != nil {
		if c.badSince.IsZero() {
			c.badSince = now
		}
		// First sight, a different problem, or an hour since the last line: say it, and since when.
		if msg := err.Error(); c.lastWarn.IsZero() || msg != c.lastBad || now.Sub(c.lastWarn) >= jwksCAWarnEvery {
			c.lastBad, c.lastWarn = msg, now
			c.log.Warn("JWKS CA file is unusable; the last good CA stays in use",
				slog.Any("err", err), slog.Time("unusable_since", c.badSince), slog.Duration("unusable_for", now.Sub(c.badSince)))
		}
		return c.pool
	}
	if !c.badSince.IsZero() {
		c.log.Info("JWKS CA file is usable again", slog.String("file", c.path), slog.Time("unusable_since", c.badSince))
		c.badSince, c.lastWarn, c.lastBad = time.Time{}, time.Time{}, ""
	}
	if !bytes.Equal(b, c.pem) {
		c.pem, c.pool = b, pool
		c.log.Info("JWKS CA file changed; new connections use it", slog.String("file", c.path))
	}
	return c.pool
}

// newJWKSClient returns an HTTP client for the JWKS call that verifies an https server against the system roots plus the
// CA in path (TLS 1.2 or higher, no setting that skips verification). An unreadable file or one without a certificate is an
// error here, at start. Connections are not kept alive: the key set is fetched every few minutes, and every fetch must see
// the current CA file. Plain http requests go through the transport's ordinary dialer, unchanged.
func newJWKSClient(path string, timeout time.Duration, log *slog.Logger) (*http.Client, error) {
	if log == nil {
		log = slog.Default()
	}
	ca := &jwksCA{path: path, log: log, now: func() time.Time { return time.Now().UTC() }}
	b, pool, err := ca.load()
	if err != nil {
		return nil, err
	}
	ca.pem, ca.pool = b, pool
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := tls.Dialer{
				NetDialer: &net.Dialer{Timeout: timeout},
				// ServerName empty: the dialer verifies against the host of addr.
				Config: &tls.Config{RootCAs: ca.current(), MinVersion: tls.VersionTLS12},
			}
			conn, err := d.DialContext(ctx, network, addr)
			var rec tls.RecordHeaderError
			if errors.As(err, &rec) {
				return nil, fmt.Errorf("jwt: %s did not answer with TLS (is it the plain port?): %w", addr, err)
			}
			return conn, err
		},
	}
	return &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: httpsOnlyRedirect}, nil
}

// httpsOnlyRedirect refuses every redirect that does not lead to an https URL, so a call that started on https with a CA configured
// can never be sent on to plain http (the default client would follow it). A redirect to another https URL is followed as usual, up to ten.
func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("jwt: the key endpoint redirected to %s, which is not https: refused", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("jwt: stopped after 10 redirects")
	}
	return nil
}

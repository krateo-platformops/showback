package store

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"
)

// TLSConfig is the optional encryption of the ClickHouse connection. The zero value is off: the connection is
// exactly what it was before this option existed.
//
// When on, the server certificate is always verified: against the system roots and, in addition, the CA in CAFile
// (the system roots stay trusted), for the name in ServerName or, when that is empty, the host of the address.
// The lowest protocol version is TLS 1.2. There is no setting that skips verification.
//
// CAFile is read again for every new connection, so a changed CA takes effect without a restart: the next connection
// the driver opens trusts the new file. If the file is unreadable or holds no certificate at that later moment, the
// last good CA stays in use (never "no check"), and the problem is logged once for each distinct problem. Connections
// that are already open keep the trust they were opened with until the driver closes them: its connection lifetime,
// one hour by default. Mount the file from a directory, not with a single-file mount, or a changed file never shows up.
type TLSConfig struct {
	Enabled    bool
	CAFile     string
	ServerName string
	// Log receives the warning about a CA file that went bad after start and the note about a changed one. Nil uses the
	// default logger.
	Log *slog.Logger
}

// caSource holds the trust of the connection: the system roots plus the CA file, read again on demand.
type caSource struct {
	path string
	log  *slog.Logger

	mu      sync.Mutex
	pem     []byte // content of the last good file
	pool    *x509.CertPool
	lastBad string // the problem already logged, so the same problem is logged once
}

func systemPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return x509.NewCertPool()
	}
	return pool
}

// load reads the file and returns the pool with its content, or an error that names the file.
func (c *caSource) load() ([]byte, *x509.CertPool, error) {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return nil, nil, fmt.Errorf("TLS: the CA file %q cannot be read: %w", c.path, err)
	}
	pool := systemPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, nil, fmt.Errorf("TLS: the CA file %q holds no certificate", c.path)
	}
	return b, pool, nil
}

// current returns the pool for a new connection. A changed good file replaces the pool; a bad file keeps the last
// good one.
func (c *caSource) current() *x509.CertPool {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, pool, err := c.load()
	if err != nil {
		if msg := err.Error(); msg != c.lastBad {
			c.lastBad = msg
			c.log.Warn("TLS: the CA file is unusable; the last good CA stays in use", slog.Any("err", err))
		}
		return c.pool
	}
	if c.lastBad != "" {
		c.lastBad = ""
		c.log.Info("TLS: the CA file is usable again", slog.String("file", c.path))
	}
	if !bytes.Equal(b, c.pem) {
		c.pem, c.pool = b, pool
		c.log.Info("TLS: the CA file changed; new connections use it", slog.String("file", c.path))
	}
	return c.pool
}

// dialer validates the setting and returns the function the driver calls for every new connection, or nil when TLS
// is off. It refuses a setting that would be ignored (a CA or a name with TLS off: the connection would stay plain
// while the person who set them believes it is not) and a CA file that is missing, unreadable or holds no certificate.
func (t TLSConfig) dialer(timeout time.Duration) (func(ctx context.Context, addr string) (net.Conn, error), error) {
	if !t.Enabled {
		if t.CAFile != "" || t.ServerName != "" {
			return nil, errors.New("TLS: a CA file or a server name is set while TLS is off; turn TLS on or clear them")
		}
		return nil, nil
	}
	log := t.Log
	if log == nil {
		log = slog.Default()
	}
	var src *caSource
	if t.CAFile != "" {
		src = &caSource{path: t.CAFile, log: log}
		b, pool, err := src.load()
		if err != nil {
			return nil, err
		}
		src.pem, src.pool = b, pool
	}
	sys := systemPool()
	return func(ctx context.Context, addr string) (net.Conn, error) {
		pool := sys
		if src != nil {
			pool = src.current()
		}
		d := tls.Dialer{
			NetDialer: &net.Dialer{Timeout: timeout},
			// ServerName empty: the dialer uses the host of addr.
			Config: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, ServerName: t.ServerName},
		}
		conn, err := d.DialContext(ctx, "tcp", addr)
		var rec tls.RecordHeaderError
		if errors.As(err, &rec) {
			return nil, fmt.Errorf("TLS is on but %s did not answer with TLS: is it the plain port? Use the secure port of the server, or turn TLS off: %w", addr, err)
		}
		return conn, err
	}, nil
}

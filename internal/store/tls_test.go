package store

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, cn string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf issues a server certificate valid for the DNS names and IPs given.
func (ca testCA) leaf(t *testing.T, dns []string, ips []net.IP) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "server"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: dns, IPAddresses: ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// serve starts a TLS listener that completes the handshake and closes. It returns host:port.
func serve(t *testing.T, cfg *tls.Config) string {
	t.Helper()
	addr, _ := serveCount(t, cfg)
	return addr
}

// serveCount is serve that also counts the handshakes that completed.
func serveCount(t *testing.T, cfg *tls.Config) (string, *atomic.Int32) {
	t.Helper()
	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var done atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				if tc, ok := c.(*tls.Conn); ok {
					if tc.Handshake() == nil {
						done.Add(1)
					}
				}
				c.Close()
			}()
		}
	}()
	return l.Addr().String(), &done
}

// servePlain starts a listener that answers with bytes that are not TLS (what the plain port of ClickHouse does).
func servePlain(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = c.Write([]byte("HTTP/1.0 400 Bad Request\r\n\r\nnot tls\r\n"))
				time.Sleep(200 * time.Millisecond)
				c.Close()
			}()
		}
	}()
	return l.Addr().String()
}

func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func dialOnce(t *testing.T, c TLSConfig, addr string) (net.Conn, error) {
	t.Helper()
	d, err := c.dialer(5 * time.Second)
	if err != nil {
		t.Fatalf("dialer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return d(ctx, addr)
}

func isCertErr(err error) bool {
	var u x509.UnknownAuthorityError
	var h x509.HostnameError
	var v *tls.CertificateVerificationError
	return errors.As(err, &u) || errors.As(err, &h) || errors.As(err, &v)
}

func TestTLSRightCA(t *testing.T) {
	ca := newTestCA(t, "ca")
	addr := serve(t, &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, []string{"clickhouse.test"}, []net.IP{net.ParseIP("127.0.0.1")})}})
	f := writeFile(t, t.TempDir(), "ca.crt", ca.pem)
	conn, err := dialOnce(t, TLSConfig{Enabled: true, CAFile: f}, addr)
	if err != nil {
		t.Fatalf("right CA, name is the address host (IP SAN): %v", err)
	}
	defer conn.Close()
	st := conn.(*tls.Conn).ConnectionState()
	if st.Version < tls.VersionTLS12 {
		t.Errorf("negotiated version %x, want TLS 1.2 or higher", st.Version)
	}
}

func TestTLSWrongCA(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "other")
	addr := serve(t, &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, nil, []net.IP{net.ParseIP("127.0.0.1")})}})
	f := writeFile(t, t.TempDir(), "ca.crt", other.pem)
	if _, err := dialOnce(t, TLSConfig{Enabled: true, CAFile: f}, addr); err == nil || !isCertErr(err) {
		t.Fatalf("a server signed by another CA must be refused with a certificate error, got %v", err)
	}
}

func TestTLSNoCAMeansSystemRootsOnly(t *testing.T) {
	ca := newTestCA(t, "ca")
	addr := serve(t, &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, nil, []net.IP{net.ParseIP("127.0.0.1")})}})
	if _, err := dialOnce(t, TLSConfig{Enabled: true}, addr); err == nil || !isCertErr(err) {
		t.Fatalf("a private CA that is not given must be refused, got %v", err)
	}
}

func TestTLSWrongName(t *testing.T) {
	ca := newTestCA(t, "ca")
	// The certificate has a DNS name only: the host of the address (an IP) is not in it.
	addr := serve(t, &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, []string{"clickhouse.test"}, nil)}})
	f := writeFile(t, t.TempDir(), "ca.crt", ca.pem)
	_, err := dialOnce(t, TLSConfig{Enabled: true, CAFile: f}, addr)
	var h x509.HostnameError
	if !errors.As(err, &h) {
		t.Fatalf("the host of the address is not in the certificate: want a hostname error, got %v", err)
	}
	// The right name given by ServerName passes; another name is refused.
	if c, err := dialOnce(t, TLSConfig{Enabled: true, CAFile: f, ServerName: "clickhouse.test"}, addr); err != nil {
		t.Fatalf("ServerName in the certificate: %v", err)
	} else {
		c.Close()
	}
	if _, err := dialOnce(t, TLSConfig{Enabled: true, CAFile: f, ServerName: "other.test"}, addr); !errors.As(err, &h) {
		t.Fatalf("ServerName not in the certificate: want a hostname error, got %v", err)
	}
}

func TestTLSRefusesOldProtocol(t *testing.T) {
	ca := newTestCA(t, "ca")
	addr := serve(t, &tls.Config{
		Certificates: []tls.Certificate{ca.leaf(t, nil, []net.IP{net.ParseIP("127.0.0.1")})},
		MinVersion:   tls.VersionTLS10, MaxVersion: tls.VersionTLS11,
	})
	f := writeFile(t, t.TempDir(), "ca.crt", ca.pem)
	if c, err := dialOnce(t, TLSConfig{Enabled: true, CAFile: f}, addr); err == nil {
		c.Close()
		t.Fatal("a server that offers TLS 1.1 at most must be refused")
	}
}

// logBuf is a logger whose output the tests can read.
type logBuf struct{ b bytes.Buffer }

func (l *logBuf) Write(p []byte) (int, error) { return l.b.Write(p) }
func (l *logBuf) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
func (l *logBuf) count(sub string) int { return strings.Count(l.b.String(), sub) }

// A changed CA takes effect at the next connection, with the same dial function and no restart. Every refusal has its
// positive control: the same server, accepted once the file holds its CA.
func TestTLSChangedCAIsReadAgain(t *testing.T) {
	oldCA, newCA := newTestCA(t, "old"), newTestCA(t, "new")
	ip := []net.IP{net.ParseIP("127.0.0.1")}
	oldSrv := serve(t, &tls.Config{Certificates: []tls.Certificate{oldCA.leaf(t, nil, ip)}})
	newSrv := serve(t, &tls.Config{Certificates: []tls.Certificate{newCA.leaf(t, nil, ip)}})
	dir := t.TempDir()
	f := writeFile(t, dir, "ca.crt", oldCA.pem)
	dial, err := TLSConfig{Enabled: true, CAFile: f, Log: (&logBuf{}).logger()}.dialer(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	mustAccept := func(addr, why string) {
		t.Helper()
		c, err := dial(ctx, addr)
		if err != nil {
			t.Fatalf("%s: want accepted, got %v", why, err)
		}
		c.Close()
	}
	mustRefuse := func(addr, why string) {
		t.Helper()
		if _, err := dial(ctx, addr); err == nil || !isCertErr(err) {
			t.Fatalf("%s: want a certificate error, got %v", why, err)
		}
	}
	mustAccept(oldSrv, "old CA, server of the old CA (positive control)")
	mustRefuse(newSrv, "old CA, server of the new CA")
	// The CA is replaced while the program runs (a ConfigMap that is rewritten).
	writeFile(t, dir, "ca.crt", newCA.pem)
	mustAccept(newSrv, "new CA, server of the new CA")
	mustRefuse(oldSrv, "new CA replaced the old one: a server of the old CA is refused now")
}

// A file that goes bad later keeps the last good CA, never no check, and the problem is logged once for each distinct problem.
func TestTLSBrokenFileKeepsLastGood(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "other")
	ip := []net.IP{net.ParseIP("127.0.0.1")}
	srv := serve(t, &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, nil, ip)}})
	otherSrv := serve(t, &tls.Config{Certificates: []tls.Certificate{other.leaf(t, nil, ip)}})
	dir := t.TempDir()
	f := writeFile(t, dir, "ca.crt", ca.pem)
	lb := &logBuf{}
	dial, err := TLSConfig{Enabled: true, CAFile: f, Log: lb.logger()}.dialer(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ok := func(addr string) error {
		c, err := dial(ctx, addr)
		if err == nil {
			c.Close()
		}
		return err
	}
	if err := ok(srv); err != nil {
		t.Fatalf("positive control: %v", err)
	}
	check := func(why string) {
		t.Helper()
		if err := ok(srv); err != nil {
			t.Fatalf("%s: the last good CA must stay in use, got %v", why, err)
		}
		if err := ok(otherSrv); err == nil || !isCertErr(err) {
			t.Fatalf("%s: a server outside the last good CA must still be refused (never no check), got %v", why, err)
		}
	}
	// Garbage in the file.
	writeFile(t, dir, "ca.crt", []byte("not a certificate\n"))
	check("garbage")
	check("garbage, second connection")
	if n := lb.count("holds no certificate"); n != 1 {
		t.Errorf("the same problem must be logged once, logged %d times:\n%s", n, lb.b.String())
	}
	// The file is gone: a different problem, logged once more.
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	check("file removed")
	check("file removed, second connection")
	if n := lb.count("cannot be read"); n != 1 {
		t.Errorf("a missing file must be logged once, logged %d times:\n%s", n, lb.b.String())
	}
	// It comes back with another good CA: that one is used, and the recovery is logged.
	writeFile(t, dir, "ca.crt", other.pem)
	if err := ok(otherSrv); err != nil {
		t.Fatalf("a good file again: the new CA must be used: %v", err)
	}
	if err := ok(srv); err == nil || !isCertErr(err) {
		t.Fatalf("the replaced CA no longer counts, got %v", err)
	}
	if lb.count("usable again") != 1 {
		t.Errorf("recovery must be logged once:\n%s", lb.b.String())
	}
}

func TestTLSValidate(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t, "ca")
	good := writeFile(t, dir, "ca.crt", ca.pem)
	empty := writeFile(t, dir, "empty.crt", []byte("not a certificate\n"))
	zero := writeFile(t, dir, "zero.crt", nil)
	cases := []struct {
		name string
		cfg  TLSConfig
		want string // substring of the error, "" = no error
	}{
		{"off", TLSConfig{}, ""},
		{"on, system roots only", TLSConfig{Enabled: true}, ""},
		{"on, good CA", TLSConfig{Enabled: true, CAFile: good}, ""},
		{"on, CA file missing", TLSConfig{Enabled: true, CAFile: filepath.Join(dir, "nope.crt")}, "cannot be read"},
		{"on, CA file without a certificate", TLSConfig{Enabled: true, CAFile: empty}, "holds no certificate"},
		{"on, CA file empty", TLSConfig{Enabled: true, CAFile: zero}, "holds no certificate"},
		{"off, CA file set", TLSConfig{CAFile: good}, "TLS is off"},
		{"off, server name set", TLSConfig{ServerName: "x"}, "TLS is off"},
	}
	for _, c := range cases {
		_, err := c.cfg.dialer(time.Second)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want an error containing %q, got %v", c.name, c.want, err)
		}
	}
}

// Through the driver: Open refuses a bad CA file at once, and the first connection of a wrong-CA setup fails with a
// certificate error while the right CA gets past the handshake (the test server then hangs up, which is not a certificate error).
func TestOpenTLS(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "other")
	addr, handshakes := serveCount(t, &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, nil, []net.IP{net.ParseIP("127.0.0.1")})}})
	dir := t.TempDir()
	good := writeFile(t, dir, "good.crt", ca.pem)
	wrong := writeFile(t, dir, "wrong.crt", other.pem)

	if _, err := Open(Config{Addr: addr, Database: "showback", TLS: TLSConfig{Enabled: true, CAFile: filepath.Join(dir, "nope.crt")}}, nil); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("Open with a missing CA file: want a clear error, got %v", err)
	}
	if _, err := Open(Config{Addr: addr, Database: "showback", TLS: TLSConfig{CAFile: good}}, nil); err == nil {
		t.Fatal("Open with a CA file and TLS off must be refused")
	}

	ping := func(cafile string) error {
		st, err := Open(Config{Addr: addr, Database: "showback", TLS: TLSConfig{Enabled: true, CAFile: cafile}}, nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return st.Ping(ctx)
	}
	if err := ping(wrong); err == nil || !isCertErr(err) {
		t.Fatalf("wrong CA through the driver: want a certificate error, got %v", err)
	}
	before := handshakes.Load()
	if before != 0 {
		t.Fatalf("a wrong CA must not complete a handshake, server counted %d", before)
	}
	_ = ping(good) // the test server hangs up after the handshake, so the ping itself ends with another error
	deadline := time.Now().Add(3 * time.Second)
	for handshakes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if handshakes.Load() == 0 {
		t.Fatal("right CA through the driver: the server saw no completed handshake")
	}
}

// TLS is on and the address is the PLAIN port: a clear message, and the error is the TLS class's (see startup.Classify).
func TestTLSPlainPortAnswers(t *testing.T) {
	addr := servePlain(t)
	_, err := dialOnce(t, TLSConfig{Enabled: true}, addr)
	var rec tls.RecordHeaderError
	if !errors.As(err, &rec) {
		t.Fatalf("want a record header error, got %v", err)
	}
	if !strings.Contains(err.Error(), "plain port") {
		t.Errorf("the message must say what is likely wrong, got %v", err)
	}
}

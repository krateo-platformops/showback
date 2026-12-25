package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A test CA and the server certificates it signs are generated per run; no key material is in the source.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{cert: c, key: k, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf issues a server certificate for 127.0.0.1.
func (ca *testCA) leaf(t *testing.T) tls.Certificate {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "authn"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(12 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &k.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

// caServer serves a JWKS over https with a certificate that can be swapped while it runs.
type caServer struct {
	*httptest.Server
	cert atomic.Pointer[tls.Certificate]
	hits atomic.Int64
}

func newCAServer(t *testing.T, first tls.Certificate) *caServer {
	t.Helper()
	k := testKey(t)
	s := &caServer{}
	s.cert.Store(&first)
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		_, _ = w.Write([]byte(`{"keys":[{"kty":"RSA","use":"sig","kid":"k1","n":"` + b64u(k.N.Bytes()) + `","e":"` + b64u(big.NewInt(int64(k.E)).Bytes()) + `"}]}`))
	}))
	// GetConfigForClient is called for every handshake, with or without SNI (a connection to an IP sends none, and GetCertificate
	// would then be skipped for the Certificates that httptest adds).
	s.TLS = &tls.Config{Certificates: []tls.Certificate{first}, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{Certificates: []tls.Certificate{*s.cert.Load()}}, nil
	}}
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// writeCA replaces the file the way a mounted ConfigMap is replaced: a new directory, then the ..data symlink swapped by rename.
func writeCA(t *testing.T, dir string, version int, content []byte) {
	t.Helper()
	d := filepath.Join(dir, "..v"+string(rune('a'+version)))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "ca.crt"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "..data_tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Base(d), tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ca.crt")
	if _, err := os.Lstat(link); err != nil {
		if err := os.Symlink(filepath.Join("..data", "ca.crt"), link); err != nil {
			t.Fatal(err)
		}
	}
}

func caConfig(url, file string) JWTConfig {
	return JWTConfig{JWKSURL: url, CAFile: file, Issuer: "i", GroupsClaim: "groups"}
}

func TestJWKSWithCA(t *testing.T) {
	ca := newTestCA(t, "test-ca")
	srv := newCAServer(t, ca.leaf(t))
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	v, err := NewJWTVerifier(caConfig(srv.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.fetchJWKS(context.Background()); err != nil {
		t.Fatalf("a server signed by the configured CA must verify: %v", err)
	}
}

func TestJWKSWrongCARefused(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "other")
	srv := newCAServer(t, ca.leaf(t))
	dir := t.TempDir()
	writeCA(t, dir, 0, other.pem)
	v, err := NewJWTVerifier(caConfig(srv.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.fetchJWKS(context.Background()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a server signed by a CA that is not configured must be refused with a certificate error, got %v", err)
	}
	if srv.hits.Load() != 0 {
		t.Fatalf("the handler ran %d times: the handshake must have failed first", srv.hits.Load())
	}
}

// Without a CA file the client is the plain one: a private CA is not trusted (nothing weaker, nothing different).
func TestJWKSNoCAFileTrustsOnlySystemRoots(t *testing.T) {
	ca := newTestCA(t, "ca")
	srv := newCAServer(t, ca.leaf(t))
	v, err := NewJWTVerifier(JWTConfig{JWKSURL: srv.URL, Issuer: "i", GroupsClaim: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.fetchJWKS(context.Background()); err == nil {
		t.Fatal("a private CA must not be trusted when none is configured")
	}
}

// A renewed CA (the ConfigMap replaced by a symlink swap) is trusted by the next fetch of the same verifier, with no restart.
func TestJWKSRenewedCAWithoutRestart(t *testing.T) {
	ca1, ca2 := newTestCA(t, "ca1"), newTestCA(t, "ca2")
	srv := newCAServer(t, ca1.leaf(t))
	dir := t.TempDir()
	writeCA(t, dir, 0, ca1.pem)
	v, err := NewJWTVerifier(caConfig(srv.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := v.fetchJWKS(ctx); err != nil {
		t.Fatalf("before the renewal: %v", err)
	}
	// the server moves to a certificate of the new CA while the file still holds the old one: refused
	leaf2 := ca2.leaf(t)
	srv.cert.Store(&leaf2)
	if _, err := v.fetchJWKS(ctx); err == nil {
		t.Fatal("a certificate of a CA that is not in the file must be refused")
	}
	// the file is replaced: the next fetch of the same verifier works
	writeCA(t, dir, 1, ca2.pem)
	if _, err := v.fetchJWKS(ctx); err != nil {
		t.Fatalf("after the CA file changed, without a restart: %v", err)
	}
	// and a bundle holding both CAs trusts both
	writeCA(t, dir, 2, append(append([]byte{}, ca1.pem...), ca2.pem...))
	leaf1 := ca1.leaf(t)
	srv.cert.Store(&leaf1)
	if _, err := v.fetchJWKS(ctx); err != nil {
		t.Fatalf("a bundle with both CAs: %v", err)
	}
}

// Start: an unreadable, empty or certificate-less file is an error that names the file; it never becomes "trust nothing" or "trust anything".
func TestJWKSCAFileUnusableAtStart(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.crt")
	junk := filepath.Join(dir, "junk.crt")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(junk, []byte("not a certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]string{"missing": filepath.Join(dir, "none.crt"), "empty": empty, "no certificate": junk, "a directory": dir} {
		_, err := NewJWTVerifier(caConfig("https://authn.example.svc:8443/jwks", f))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), f) {
			t.Errorf("%s: the error does not name the file: %v", name, err)
		}
	}
}

// After start a file that goes bad keeps the last good CA: still verified, never skipped.
func TestJWKSCAFileGoesBadAfterStart(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "other")
	srv := newCAServer(t, ca.leaf(t))
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	v, err := NewJWTVerifier(caConfig(srv.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	writeCA(t, dir, 1, nil)
	if _, err := v.fetchJWKS(ctx); err != nil {
		t.Fatalf("an emptied file must keep the last good CA: %v", err)
	}
	// still verified: a server of another CA is refused while the file is bad
	leaf := other.leaf(t)
	srv.cert.Store(&leaf)
	if _, err := v.fetchJWKS(ctx); err == nil {
		t.Fatal("a bad file must never turn into trusting anything")
	}
}

// A file that stays bad is logged with its start time, at most once an hour; a change of problem and the recovery are logged at once.
func TestJWKSCABadFileLogIsHourly(t *testing.T) {
	ca := newTestCA(t, "ca")
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	var buf strings.Builder
	clock := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	c := &jwksCA{path: filepath.Join(dir, "ca.crt"), log: slog.New(slog.NewTextHandler(&buf, nil)), now: func() time.Time { return clock }}
	b, pool, err := c.load()
	if err != nil {
		t.Fatal(err)
	}
	c.pem, c.pool = b, pool
	writeCA(t, dir, 1, nil)
	warns := func() int { return strings.Count(buf.String(), "level=WARN") }
	for i := 0; i < 5; i++ { // many fetches within the hour: one line
		if c.current() == nil {
			t.Fatal("no pool")
		}
		clock = clock.Add(5 * time.Minute)
	}
	if warns() != 1 || !strings.Contains(buf.String(), "unusable_since=2026-12-24T10:00:00.000Z") {
		t.Fatalf("want one warning with the start time, got:\n%s", buf.String())
	}
	clock = clock.Add(time.Hour)
	c.current()
	if warns() != 2 || !strings.Contains(buf.String(), "unusable_for=1h25m0s") {
		t.Fatalf("want a second warning after an hour that says how long, got:\n%s", buf.String())
	}
	writeCA(t, dir, 2, ca.pem)
	c.current()
	if !strings.Contains(buf.String(), "usable again") {
		t.Fatalf("recovery not logged:\n%s", buf.String())
	}
}

// A CA that is set while the URL is plain, or without a URL, is refused: the person would believe the call is protected.
func TestJWKSCASettingRefusals(t *testing.T) {
	ca := newTestCA(t, "ca")
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	f := filepath.Join(dir, "ca.crt")
	for name, c := range map[string]JWTConfig{
		"http .svc url":   caConfig("http://authn.krateo-system.svc:8082/.well-known/jwks.json", f),
		"public key":      {PublicKeyPEM: "x", CAFile: f, Issuer: "i", GroupsClaim: "groups"},
		"own HTTP client": {JWKSURL: "https://x.test/jwks", CAFile: f, HTTP: &http.Client{}, Issuer: "i", GroupsClaim: "groups"},
	} {
		if _, err := NewJWTVerifier(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// http to a cluster-local Service host works exactly as before (no CA file), and http to any other host is still refused, CA file or not.
func TestJWKSPlainHTTPUnchanged(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := testKey(t)
		_, _ = w.Write([]byte(`{"keys":[{"kty":"RSA","kid":"k1","n":"` + b64u(k.N.Bytes()) + `","e":"` + b64u(big.NewInt(int64(k.E)).Bytes()) + `"}]}`))
	}))
	defer plain.Close()
	addr := plain.Listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, addr) // authn.krateo-system.svc resolves to the test server
	}}}
	v, err := NewJWTVerifier(JWTConfig{JWKSURL: "http://authn.krateo-system.svc:8082/.well-known/jwks.json", HTTP: client, Issuer: "i", GroupsClaim: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.fetchJWKS(context.Background()); err != nil {
		t.Fatalf("http to a Service host: %v", err)
	}
	ca := newTestCA(t, "ca")
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	for _, c := range []JWTConfig{
		{JWKSURL: "http://authn.example.test:8082/jwks", Issuer: "i", GroupsClaim: "groups"},
		{JWKSURL: "http://evil.svc.example.com/jwks", Issuer: "i", GroupsClaim: "groups"},
		{JWKSURL: "http://authn.example.test:8082/jwks", CAFile: filepath.Join(dir, "ca.crt"), Issuer: "i", GroupsClaim: "groups"},
	} {
		if _, err := NewJWTVerifier(c); err == nil {
			t.Errorf("%s: http to another host accepted", c.JWKSURL)
		}
	}
}

// With a CA set, a redirect from https to http is refused (and names the target); https to https with the same CA is followed.
func TestJWKSCARedirects(t *testing.T) {
	ca := newTestCA(t, "ca")
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	good := newCAServer(t, ca.leaf(t))
	plainHits := atomic.Int64{}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { plainHits.Add(1) }))
	defer plain.Close()
	toHTTP := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/jwks", http.StatusFound)
	}))
	toHTTP.TLS = &tls.Config{Certificates: []tls.Certificate{ca.leaf(t)}}
	toHTTP.StartTLS()
	defer toHTTP.Close()
	toHTTPS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, good.URL+"/jwks", http.StatusFound)
	}))
	toHTTPS.TLS = &tls.Config{Certificates: []tls.Certificate{ca.leaf(t)}}
	toHTTPS.StartTLS()
	defer toHTTPS.Close()

	v, err := NewJWTVerifier(caConfig(toHTTP.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.fetchJWKS(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not https") || !strings.Contains(err.Error(), plain.URL) {
		t.Fatalf("a redirect from https to http must be refused, naming the target %s; got %v", plain.URL, err)
	}
	if plainHits.Load() != 0 {
		t.Fatalf("the plain http server was called %d times", plainHits.Load())
	}
	v, err = NewJWTVerifier(caConfig(toHTTPS.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.fetchJWKS(context.Background()); err != nil {
		t.Fatalf("a redirect from https to https signed by the same CA must be followed: %v", err)
	}
	if good.hits.Load() != 1 {
		t.Fatalf("the target answered %d times, want 1", good.hits.Load())
	}
}

// The pool is the system roots plus the file, and the lowest protocol version is TLS 1.2.
func TestJWKSCAPoolAndMinVersion(t *testing.T) {
	ca := newTestCA(t, "ca")
	dir := t.TempDir()
	writeCA(t, dir, 0, ca.pem)
	c := &jwksCA{path: filepath.Join(dir, "ca.crt")}
	_, pool, err := c.load()
	if err != nil {
		t.Fatal(err)
	}
	want := systemRoots()
	want.AppendCertsFromPEM(ca.pem)
	if !pool.Equal(want) {
		t.Fatal("the pool must be the system roots plus the CA file")
	}
	// a server that offers at most TLS 1.1 is refused
	ca2 := newTestCA(t, "ca2")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	leaf := ca2.leaf(t)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}
	srv.StartTLS()
	defer srv.Close()
	writeCA(t, dir, 1, ca2.pem)
	v, err := NewJWTVerifier(caConfig(srv.URL, filepath.Join(dir, "ca.crt")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.fetchJWKS(context.Background()); err == nil {
		t.Fatal("TLS 1.1 must be refused")
	}
}

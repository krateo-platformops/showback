package handlers

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/auth"
)

// A test-only signing key, generated per run. No real issuer key is in this repository.
var (
	jwtKeyOnce sync.Once
	jwtKey     *rsa.PrivateKey
)

func testJWTKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	jwtKeyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		jwtKey = k
	})
	return jwtKey
}

func newVerifier(t *testing.T) *auth.JWTVerifier {
	t.Helper()
	der, _ := x509.MarshalPKIXPublicKey(&testJWTKey(t).PublicKey)
	v, err := auth.NewJWTVerifier(auth.JWTConfig{PublicKeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
		Issuer: "https://issuer.test", Audience: "showback", RequirePrincipal: "human", GroupsClaim: "groups"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// jwt signs (RS256) a token of the test issuer for sub with groups; mod may change any claim (nil deletes it).
func jwt(t *testing.T, sub string, groups []string, mod map[string]any) string {
	t.Helper()
	c := map[string]any{"iss": "https://issuer.test", "aud": []string{"showback"}, "sub": sub, "groups": groups, "principal": "human", "exp": time.Now().Add(time.Hour).Unix()}
	for k, v := range mod {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	p, _ := json.Marshal(c)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, testJWTKey(t), crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

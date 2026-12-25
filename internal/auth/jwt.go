package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrInvalidJWT means the bearer token is not a valid token of the configured issuer: malformed, unsigned or wrongly signed, an algorithm
// that is not allowed (never "none"), another issuer or audience, expired. ErrForbidden means it is valid but its user is not an admin.
var (
	ErrInvalidJWT = errors.New("invalid token")
	ErrForbidden  = errors.New("forbidden")
)

// JWTConfig configures the verification of the signed-in user's JWT (issued by the platform's authn) for reads across tenants.
// Nothing here names a cluster: every value comes from the deployer.
type JWTConfig struct {
	// Exactly one of JWKSURL and PublicKeyPEM: where the verification key comes from.
	JWKSURL      string
	PublicKeyPEM string
	// CAFile, when set, is a PEM file with a CA to trust IN ADDITION to the system roots for the https JWKS call. It is read again
	// for every fetch, so a renewed CA is picked up without a restart. It needs an https JWKSURL and no HTTP client of your own.
	CAFile string
	Issuer string // the `iss` claim, exactly
	// Audience, when set, must be among the `aud` claim; when empty the claim is not checked (authn issues tokens with no audience).
	Audience string
	// RequirePrincipal, when set, is the value the `principal` claim must have for a read across tenants ("human": a person's sign-in; a
	// token of a service, an agent or a controller, or one from an authn that issues no principal, is refused). Empty: not checked.
	RequirePrincipal string
	GroupsClaim      string // the claim that lists the user's groups (an array of strings, or one string)
	Algs             []string
	Leeway           time.Duration // clock skew tolerated on exp and nbf
	JWKSTTL          time.Duration // how long a fetched key set is trusted
	HTTP             *http.Client
	Now              func() time.Time
}

var allowedAlgs = map[string]crypto.Hash{"RS256": crypto.SHA256, "RS384": crypto.SHA384, "RS512": crypto.SHA512}

// JWTVerifier verifies RS256/RS384/RS512 tokens against one issuer's key.
type JWTVerifier struct {
	cfg  JWTConfig
	algs map[string]crypto.Hash

	mu      sync.Mutex
	static  map[string]*rsa.PublicKey // kid -> key ("" for a PEM key)
	fetched time.Time
	lastTry time.Time
	keys    map[string]*rsa.PublicKey
}

// Claims are what the handlers need of a verified token.
type Claims struct {
	Subject   string
	Groups    []string
	Principal string // the `principal` claim ("" when absent)
	Delegated bool   // the token carries an `act` claim: someone acts on the subject's behalf
}

// NewJWTVerifier validates the configuration and, for a PEM key, parses it.
func NewJWTVerifier(cfg JWTConfig) (*JWTVerifier, error) {
	switch {
	case (cfg.JWKSURL == "") == (cfg.PublicKeyPEM == ""):
		return nil, errors.New("jwt: give exactly one of a JWKS URL and a public key")
	case cfg.Issuer == "":
		return nil, errors.New("jwt: the issuer is required")
	case cfg.GroupsClaim == "":
		return nil, errors.New("jwt: the groups claim name is required")
	}
	if cfg.JWKSURL != "" {
		if err := ValidateJWKSURL(cfg.JWKSURL); err != nil {
			return nil, err
		}
	}
	if cfg.CAFile != "" {
		switch {
		case cfg.JWKSURL == "":
			return nil, errors.New("jwt: a CA file is set but there is no JWKS URL (a PEM public key needs no CA)")
		case !strings.HasPrefix(strings.ToLower(cfg.JWKSURL), "https://"):
			return nil, errors.New("jwt: a CA file is set but the JWKS URL is not https://; the CA would be ignored while the call stays plain")
		case cfg.HTTP != nil:
			return nil, errors.New("jwt: a CA file and an HTTP client cannot both be given")
		}
	}
	if len(cfg.Algs) == 0 {
		cfg.Algs = []string{"RS256"}
	}
	v := &JWTVerifier{cfg: cfg, algs: map[string]crypto.Hash{}}
	for _, a := range cfg.Algs {
		h, ok := allowedAlgs[a]
		if !ok {
			return nil, fmt.Errorf("jwt: algorithm %q is not supported (RS256, RS384, RS512)", a)
		}
		v.algs[a] = h
	}
	if cfg.Leeway == 0 {
		v.cfg.Leeway = 30 * time.Second
	}
	if cfg.JWKSTTL <= 0 {
		v.cfg.JWKSTTL = 5 * time.Minute
	}
	if v.cfg.HTTP == nil {
		if cfg.CAFile != "" {
			c, err := newJWKSClient(cfg.CAFile, 10*time.Second, nil)
			if err != nil {
				return nil, err
			}
			v.cfg.HTTP = c
		} else {
			v.cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
		}
	}
	if v.cfg.Now == nil {
		v.cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.PublicKeyPEM != "" {
		k, err := parsePEMKey(cfg.PublicKeyPEM)
		if err != nil {
			return nil, err
		}
		v.static = map[string]*rsa.PublicKey{"": k}
	}
	return v, nil
}

// ValidateJWKSURL accepts an https URL for any host, and an http URL only when its host is cluster-local Service DNS: the hostname (port
// excluded, compared case-insensitively) ends in ".svc" or ".svc.cluster.local" with a non-empty name before it. A host that merely contains
// ".svc" (evil.svc.example.com) is not cluster-local. Key material fetched over plain http from anywhere else could be forged on the path.
func ValidateJWKSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("jwt: the JWKS URL is not a valid URL")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		h := strings.ToLower(u.Hostname())
		for _, suffix := range []string{".svc.cluster.local", ".svc"} {
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return nil
			}
		}
		return errors.New("jwt: the JWKS URL must be https, or http only for a cluster-local Service host (ending in .svc or .svc.cluster.local)")
	}
	return errors.New("jwt: the JWKS URL must be https, or http for a cluster-local Service host (ending in .svc or .svc.cluster.local)")
}

func parsePEMKey(s string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, errors.New("jwt: the public key is not PEM")
	}
	if k, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PublicKey); ok {
			return rk, nil
		}
		return nil, errors.New("jwt: the public key is not an RSA key")
	}
	if rk, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return rk, nil
	}
	return nil, errors.New("jwt: cannot parse the public key (PKIX or PKCS1 RSA)")
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

func (v *JWTVerifier) fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := v.cfg.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS answered %d", res.StatusCode)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	out := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(n) == 0 || len(e) == 0 || len(e) > 4 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(out) == 0 {
		return nil, errors.New("JWKS holds no usable RSA signing key")
	}
	return out, nil
}

// key returns the verification key for kid. A key set is trusted for JWKSTTL; an unknown kid refetches it, at most every 30 seconds.
func (v *JWTVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if v.static != nil {
		return v.static[""], nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.cfg.Now()
	if k, ok := v.keys[kid]; ok && now.Sub(v.fetched) < v.cfg.JWKSTTL {
		return k, nil
	}
	if v.keys == nil || now.Sub(v.fetched) >= v.cfg.JWKSTTL || now.Sub(v.lastTry) >= 30*time.Second {
		v.lastTry = now
		keys, err := v.fetchJWKS(ctx)
		if err != nil {
			if k, ok := v.keys[kid]; ok {
				return k, nil // keep serving the last good set through an outage of the key endpoint
			}
			return nil, &refusal{ReasonKeySetUnavailable, ErrInvalidJWT, fmt.Sprintf("%s: key set unavailable: %v", ErrInvalidJWT, err)}
		}
		v.keys, v.fetched = keys, now
	}
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	if kid == "" && len(v.keys) == 1 {
		for _, k := range v.keys {
			return k, nil
		}
	}
	return nil, &refusal{ReasonUnknownKey, ErrInvalidJWT, ErrInvalidJWT.Error() + ": unknown signing key"}
}

func b64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// Verify checks the signature, the algorithm, the issuer, the audience, the expiry and the not-before of a compact JWT, and returns its
// subject and groups. Every refusal wraps ErrInvalidJWT.
func (v *JWTVerifier) Verify(ctx context.Context, token string) (Claims, error) {
	bad := func(r Reason, why string) (Claims, error) {
		return Claims{}, &refusal{r, ErrInvalidJWT, ErrInvalidJWT.Error() + ": " + why}
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return bad(ReasonMalformed, "not a compact JWT")
	}
	hb, err1 := b64(parts[0])
	pb, err2 := b64(parts[1])
	sig, err3 := b64(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return bad(ReasonMalformed, "not base64url")
	}
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &h) != nil {
		return bad(ReasonMalformed, "unreadable header")
	}
	hash, ok := v.algs[h.Alg] // "none", HS* and anything not configured are refused here
	if !ok {
		return bad(ReasonAlgNotAllowed, "algorithm not allowed")
	}
	key, err := v.key(ctx, h.Kid)
	if err != nil {
		return Claims{}, err
	}
	hh := hash.New()
	hh.Write([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, hash, hh.Sum(nil), sig) != nil {
		return bad(ReasonBadSignature, "bad signature")
	}
	var c map[string]any
	if json.Unmarshal(pb, &c) != nil {
		return bad(ReasonMalformed, "unreadable claims")
	}
	if iss, _ := c["iss"].(string); iss != v.cfg.Issuer {
		return bad(ReasonWrongIssuer, "wrong issuer")
	}
	if v.cfg.Audience != "" && !audContains(c["aud"], v.cfg.Audience) {
		return bad(ReasonWrongAudience, "wrong audience")
	}
	now := v.cfg.Now()
	exp, ok := c["exp"].(float64)
	if !ok {
		return bad(ReasonNoExpiry, "no expiry")
	}
	if now.After(time.Unix(int64(exp), 0).Add(v.cfg.Leeway)) {
		return bad(ReasonExpired, "expired")
	}
	if nbf, ok := c["nbf"].(float64); ok && now.Add(v.cfg.Leeway).Before(time.Unix(int64(nbf), 0)) {
		return bad(ReasonNotYetValid, "not yet valid")
	}
	sub, _ := c["sub"].(string)
	principal, _ := c["principal"].(string)
	_, delegated := c["act"]
	return Claims{Subject: sub, Groups: stringList(c[v.cfg.GroupsClaim]), Principal: principal, Delegated: delegated}, nil
}

func audContains(aud any, want string) bool {
	switch a := aud.(type) {
	case string:
		return a == want
	case []any:
		for _, x := range a {
			if s, _ := x.(string); s == want {
				return true
			}
		}
	}
	return false
}

func stringList(v any) []string {
	switch x := v.(type) {
	case string:
		if x != "" {
			return []string{x}
		}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// SetAdminJWT enables reads across tenants for the users whose verified JWT lists one of adminGroups. Without it no one may.
func (a *Authenticator) SetAdminJWT(v *JWTVerifier, adminGroups []string) {
	a.jwt = v
	a.adminGroups = map[string]struct{}{}
	for _, g := range adminGroups {
		if g != "" {
			a.adminGroups[g] = struct{}{}
		}
	}
}

// AdminJWTConfigured reports whether reads across tenants can be answered at all.
func (a *Authenticator) AdminJWTConfigured() bool {
	return a != nil && a.jwt != nil && len(a.adminGroups) > 0
}

// VerifyAdmin verifies the signed-in user's JWT and returns the subject: ErrInvalidJWT when the token is not valid, ErrForbidden when it is
// valid but none of its groups is an admin group.
func (a *Authenticator) VerifyAdmin(ctx context.Context, token string) (string, error) {
	if !a.AdminJWTConfigured() {
		return "", &refusal{ReasonNotConfigured, ErrInvalidJWT, ErrInvalidJWT.Error() + ": no JWT verification is configured"}
	}
	c, err := a.jwt.Verify(ctx, token)
	if err != nil {
		return "", err
	}
	// A read across tenants is for a person acting for themselves: not a service or an agent (principal), and not anyone acting on a user's
	// behalf (act), whatever groups the token carries.
	if c.Delegated {
		return c.Subject, &refusal{ReasonDelegated, ErrForbidden, ErrForbidden.Error()}
	}
	if a.jwt.cfg.RequirePrincipal != "" && c.Principal != a.jwt.cfg.RequirePrincipal {
		return c.Subject, &refusal{ReasonNotAPerson, ErrForbidden, ErrForbidden.Error()}
	}
	for _, g := range c.Groups {
		if _, ok := a.adminGroups[g]; ok {
			return c.Subject, nil
		}
	}
	return c.Subject, &refusal{ReasonNotAdminGroup, ErrForbidden, ErrForbidden.Error()}
}

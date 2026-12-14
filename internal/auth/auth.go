// Package auth authenticates write requests with Kubernetes TokenReview and authorizes them
// against a static map from the authenticated username to the usage sources it may write.
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Mode selects whether write endpoints are protected.
type Mode string

const (
	// ModeEnforce requires a valid token and a matching writer entry on every write.
	ModeEnforce Mode = "enforce"
	// ModeOff disables authentication and authorization. It exists for the tests' legacy
	// path only and must never be used in production.
	ModeOff Mode = "off"
)

// MaxCacheTTL is the longest a positive TokenReview result is remembered.
const MaxCacheTTL = 60 * time.Second

// ErrUnauthenticated means the token is missing, invalid, or not issued for the audience.
var ErrUnauthenticated = errors.New("unauthenticated")

// ErrUnavailable means the token could not be checked (the API server did not answer).
// It is not an authentication verdict, so callers must not cache it or report it as one.
var ErrUnavailable = errors.New("token review unavailable")

// Reviewer validates a bearer token for an audience and returns the username it belongs to.
type Reviewer interface {
	Review(ctx context.Context, token, audience string) (username string, err error)
}

// KubeReviewer reviews tokens with the Kubernetes TokenReview API.
type KubeReviewer struct{ client kubernetes.Interface }

// NewKubeReviewerInCluster builds a KubeReviewer from the pod's in-cluster configuration.
func NewKubeReviewerInCluster() (*KubeReviewer, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config (auth.mode=enforce needs a Kubernetes API server): %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &KubeReviewer{client: cs}, nil
}

// NewKubeReviewer wraps an existing client (tests use a fake clientset).
func NewKubeReviewer(c kubernetes.Interface) *KubeReviewer { return &KubeReviewer{client: c} }

// Review implements Reviewer. The token is only ever sent to the API server.
func (k *KubeReviewer) Review(ctx context.Context, token, audience string) (string, error) {
	// An empty audience reviews the token for the API server's own audiences (a long-lived ServiceAccount token Secret).
	tr := &authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: token}}
	if audience != "" {
		tr.Spec.Audiences = []string{audience}
	}
	res, err := k.client.AuthenticationV1().TokenReviews().Create(ctx, tr, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if !res.Status.Authenticated {
		return "", ErrUnauthenticated
	}
	// The API server answers with the audiences of the token it accepted. Requiring ours here
	// keeps a token minted for another audience from passing on an old API server that ignores
	// spec.audiences.
	ok := audience == ""
	for _, a := range res.Status.Audiences {
		if a == audience {
			ok = true
		}
	}
	if !ok || res.Status.User.Username == "" {
		return "", ErrUnauthenticated
	}
	return res.Status.User.Username, nil
}

// ReservedSources are the usage sources showback writes itself (the rows derived from the resource ledger, and the rows of a Charge). They
// can never be listed in a writer's sources: no HTTP caller may write them, so the credits and showback totals built on them cannot be
// forged through the API.
var ReservedSources = []string{"ledger", "charge"}

// Writer is one entry of the static authorization map.
type Writer struct {
	User    string   `json:"user"`
	Sources []string `json:"sources"`
	Admin   bool     `json:"admin"`
}

// Reader is one entry of the read authorization map: the metrics a user may sum. "*" is every metric.
type Reader struct {
	User    string   `json:"user"`
	Metrics []string `json:"metrics"`
}

type grant struct {
	sources map[string]struct{}
	admin   bool
}

// Authenticator authenticates tokens (with a short positive cache) and authorizes users.
type Authenticator struct {
	Mode     Mode
	Audience string

	reviewer Reviewer
	ttl      time.Duration
	now      func() time.Time
	writers  map[string]grant
	readers  map[string]map[string]struct{}
	// apiAudience lists the users whose token may be a long-lived ServiceAccount token (audience: the API server), which cannot carry the
	// audience of showback: the portal's own reader, read from a Secret the control plane fills in. Nobody else is accepted that way.
	apiAudience map[string]struct{}

	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	user    string
	expires time.Time
}

const maxCacheEntries = 4096

// New builds an Authenticator. ttl is clamped to MaxCacheTTL; 0 disables the cache.
func New(mode Mode, audience string, r Reviewer, writers []Writer, ttl time.Duration) (*Authenticator, error) {
	switch mode {
	case ModeEnforce, ModeOff:
	default:
		return nil, fmt.Errorf("auth mode %q: must be %q or %q", mode, ModeEnforce, ModeOff)
	}
	if mode == ModeEnforce {
		if r == nil {
			return nil, errors.New("auth enforce needs a token reviewer")
		}
		if audience == "" {
			return nil, errors.New("auth audience is empty")
		}
	}
	if ttl < 0 || ttl > MaxCacheTTL {
		ttl = MaxCacheTTL
	}
	m := make(map[string]grant, len(writers))
	for i, w := range writers {
		if w.User == "" {
			return nil, fmt.Errorf("writers[%d]: user is empty", i)
		}
		if _, dup := m[w.User]; dup {
			return nil, fmt.Errorf("writers[%d]: user %q listed twice", i, w.User)
		}
		g := grant{sources: map[string]struct{}{}, admin: w.Admin}
		for _, s := range w.Sources {
			if s == "" {
				return nil, fmt.Errorf("writers[%d] (%s): empty source", i, w.User)
			}
			for _, r := range ReservedSources {
				if s == r {
					return nil, fmt.Errorf("writers[%d] (%s): source %q is written by showback itself and cannot be granted to a writer", i, w.User, s)
				}
			}
			g.sources[s] = struct{}{}
		}
		m[w.User] = g
	}
	return &Authenticator{Mode: mode, Audience: audience, reviewer: r, ttl: ttl, now: time.Now, writers: m, cache: map[string]cacheEntry{}}, nil
}

// Enforcing reports whether write requests are checked.
func (a *Authenticator) Enforcing() bool { return a != nil && a.Mode == ModeEnforce }

// Authenticate returns the username a bearer token belongs to.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", ErrUnauthenticated
	}
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	now := a.now()
	if a.ttl > 0 {
		a.mu.Lock()
		e, ok := a.cache[key]
		a.mu.Unlock()
		if ok && now.Before(e.expires) {
			return e.user, nil
		}
	}
	user, err := a.reviewer.Review(ctx, token, a.Audience)
	if errors.Is(err, ErrUnauthenticated) && len(a.apiAudience) > 0 {
		// Not a token for showback: it may be the portal reader's ServiceAccount token. Only the listed users pass this way.
		u, err2 := a.reviewer.Review(ctx, token, "")
		if _, listed := a.apiAudience[u]; err2 == nil && listed {
			user, err = u, nil
		}
	}
	if err != nil {
		return "", err
	}
	if a.ttl > 0 {
		a.mu.Lock()
		if len(a.cache) >= maxCacheEntries {
			for k, v := range a.cache {
				if !now.Before(v.expires) {
					delete(a.cache, k)
				}
			}
			if len(a.cache) >= maxCacheEntries {
				a.cache = map[string]cacheEntry{}
			}
		}
		a.cache[key] = cacheEntry{user: user, expires: now.Add(a.ttl)}
		a.mu.Unlock()
	}
	return user, nil
}

// SourceAllowed reports whether user may write usage records with this source.
func (a *Authenticator) SourceAllowed(user, source string) bool {
	g, ok := a.writers[user]
	if !ok {
		return false
	}
	_, ok = g.sources[source]
	return ok
}

// IsAdmin reports whether user may call admin and price list mutations.
func (a *Authenticator) IsAdmin(user string) bool { return a.writers[user].admin }

// SetReaders installs the read authorization map (users allowed GET /v1/usage/sum).
func (a *Authenticator) SetReaders(readers []Reader) error {
	m := make(map[string]map[string]struct{}, len(readers))
	for i, r := range readers {
		if r.User == "" {
			return fmt.Errorf("readers[%d]: user is empty", i)
		}
		if _, dup := m[r.User]; dup {
			return fmt.Errorf("readers[%d]: user %q listed twice", i, r.User)
		}
		if len(r.Metrics) == 0 {
			return fmt.Errorf("readers[%d] (%s): no metrics (use \"*\" for every metric)", i, r.User)
		}
		set := map[string]struct{}{}
		for _, mt := range r.Metrics {
			if mt == "" {
				return fmt.Errorf("readers[%d] (%s): empty metric", i, r.User)
			}
			set[mt] = struct{}{}
		}
		m[r.User] = set
	}
	a.readers = m
	return nil
}

// SetAPIAudienceUsers lists the users (by username) whose token may be a long-lived ServiceAccount token reviewed against the API
// server's audience. It never widens who may write: a user still needs a writer or reader entry.
func (a *Authenticator) SetAPIAudienceUsers(users []string) {
	m := make(map[string]struct{}, len(users))
	for _, u := range users {
		if u != "" {
			m[u] = struct{}{}
		}
	}
	a.apiAudience = m
}

// CanReadAll reports whether user may read across tenants: a reader entry that lists "*".
func (a *Authenticator) CanReadAll(user string) bool {
	_, all := a.readers[user]["*"]
	return all
}

// IsReader reports whether user is listed as a reader at all.
func (a *Authenticator) IsReader(user string) bool { _, ok := a.readers[user]; return ok }

// MetricReadable reports whether user may sum this metric.
func (a *Authenticator) MetricReadable(user, metric string) bool {
	set, ok := a.readers[user]
	if !ok {
		return false
	}
	if _, all := set["*"]; all {
		return true
	}
	_, ok = set[metric]
	return ok
}

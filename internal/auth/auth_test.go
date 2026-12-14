package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type fakeReviewer struct {
	users map[string]string // token -> username
	err   error
	calls atomic.Int64
}

func (f *fakeReviewer) Review(_ context.Context, token, _ string) (string, error) {
	f.calls.Add(1)
	if f.err != nil {
		return "", f.err
	}
	if u, ok := f.users[token]; ok {
		return u, nil
	}
	return "", ErrUnauthenticated
}

func TestCachePositiveOnly(t *testing.T) {
	f := &fakeReviewer{users: map[string]string{"good": "u"}}
	a, err := New(ModeEnforce, "showback", f, nil, 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	a.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if u, err := a.Authenticate(context.Background(), "good"); err != nil || u != "u" {
			t.Fatalf("got %q %v", u, err)
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Errorf("positive result must be cached: %d reviews", n)
	}
	now = now.Add(61 * time.Second)
	if _, err := a.Authenticate(context.Background(), "good"); err != nil {
		t.Fatal(err)
	}
	if n := f.calls.Load(); n != 2 {
		t.Errorf("cache must expire after the ttl: %d reviews", n)
	}
	// Negative results are never cached.
	for i := 0; i < 2; i++ {
		if _, err := a.Authenticate(context.Background(), "bad"); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("got %v", err)
		}
	}
	if n := f.calls.Load(); n != 4 {
		t.Errorf("a refusal must not be cached: %d reviews", n)
	}
}

func TestTTLIsClamped(t *testing.T) {
	a, _ := New(ModeEnforce, "showback", &fakeReviewer{}, nil, time.Hour)
	if a.ttl != MaxCacheTTL {
		t.Errorf("ttl %v", a.ttl)
	}
}

func TestNewValidates(t *testing.T) {
	r := &fakeReviewer{}
	for name, fn := range map[string]func() error{
		"bad mode":    func() error { _, e := New("warn", "a", r, nil, 0); return e },
		"no reviewer": func() error { _, e := New(ModeEnforce, "a", nil, nil, 0); return e },
		"no audience": func() error { _, e := New(ModeEnforce, "", r, nil, 0); return e },
		"dup user": func() error {
			_, e := New(ModeEnforce, "a", r, []Writer{{User: "x"}, {User: "x"}}, 0)
			return e
		},
		"empty user": func() error { _, e := New(ModeEnforce, "a", r, []Writer{{}}, 0); return e },
		"empty source": func() error {
			_, e := New(ModeEnforce, "a", r, []Writer{{User: "x", Sources: []string{""}}}, 0)
			return e
		},
	} {
		if fn() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(ModeOff, "", nil, nil, 0); err != nil {
		t.Errorf("off needs nothing: %v", err)
	}
}

func TestSourceAndAdmin(t *testing.T) {
	a, _ := New(ModeEnforce, "showback", &fakeReviewer{}, []Writer{
		{User: "c", Sources: []string{"s1"}},
		{User: "adm", Admin: true},
	}, 0)
	if !a.SourceAllowed("c", "s1") || a.SourceAllowed("c", "s2") || a.SourceAllowed("adm", "s1") || a.SourceAllowed("nobody", "s1") {
		t.Error("source map")
	}
	if a.IsAdmin("c") || !a.IsAdmin("adm") || a.IsAdmin("nobody") {
		t.Error("admin flag")
	}
}

// The reviewer against a fake clientset: it must ask for the audience, and refuse a response
// that does not carry it.
func TestKubeReviewer(t *testing.T) {
	respond := func(authenticated bool, aud []string, user string) *KubeReviewer {
		cs := fake.NewSimpleClientset()
		cs.PrependReactor("create", "tokenreviews", func(act k8stesting.Action) (bool, runtime.Object, error) {
			tr := act.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview)
			if len(tr.Spec.Audiences) != 1 || tr.Spec.Audiences[0] != "showback" {
				t.Errorf("audiences %v", tr.Spec.Audiences)
			}
			tr.Status = authnv1.TokenReviewStatus{Authenticated: authenticated, Audiences: aud, User: authnv1.UserInfo{Username: user}}
			return true, tr, nil
		})
		return NewKubeReviewer(cs)
	}
	ctx := context.Background()
	if u, err := respond(true, []string{"showback"}, "sa").Review(ctx, "t", "showback"); err != nil || u != "sa" {
		t.Errorf("%q %v", u, err)
	}
	if _, err := respond(false, nil, "").Review(ctx, "t", "showback"); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("%v", err)
	}
	if _, err := respond(true, []string{"other"}, "sa").Review(ctx, "t", "showback"); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("wrong audience: %v", err)
	}
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	if _, err := NewKubeReviewer(cs).Review(ctx, "t", "showback"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("api error: %v", err)
	}
}

func TestReaders(t *testing.T) {
	a, _ := New(ModeEnforce, "showback", &fakeReviewer{}, nil, 0)
	if err := a.SetReaders([]Reader{{User: "r", Metrics: []string{"m1"}}, {User: "all", Metrics: []string{"*"}}}); err != nil {
		t.Fatal(err)
	}
	if !a.IsReader("r") || a.IsReader("x") {
		t.Error("IsReader")
	}
	if !a.MetricReadable("r", "m1") || a.MetricReadable("r", "m2") || a.MetricReadable("x", "m1") {
		t.Error("metric map")
	}
	if !a.MetricReadable("all", "anything") {
		t.Error("wildcard")
	}
	for name, rs := range map[string][]Reader{
		"empty user":   {{Metrics: []string{"m"}}},
		"no metrics":   {{User: "u"}},
		"empty metric": {{User: "u", Metrics: []string{""}}},
		"duplicate":    {{User: "u", Metrics: []string{"m"}}, {User: "u", Metrics: []string{"m"}}},
	} {
		if a.SetReaders(rs) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The sources showback writes itself cannot be granted to an HTTP writer.
func TestReservedSourcesCannotBeGranted(t *testing.T) {
	for _, src := range []string{"ledger", "charge"} {
		_, err := New(ModeOff, "showback", nil, []Writer{{User: "u", Sources: []string{"host-meter", src}}}, 0)
		if err == nil {
			t.Errorf("source %q was accepted", src)
		}
	}
	if _, err := New(ModeOff, "showback", nil, []Writer{{User: "u", Sources: []string{"host-meter", "ledger-reader", "gateway"}}}, 0); err != nil {
		t.Errorf("an ordinary list: %v", err)
	}
}

// audReviewer accepts a token only for the audience it was minted for ("" = the API server's own).
type audReviewer map[string]struct{ aud, user string }

func (r audReviewer) Review(_ context.Context, token, audience string) (string, error) {
	if t, ok := r[token]; ok && t.aud == audience {
		return t.user, nil
	}
	return "", ErrUnauthenticated
}

// The portal reader's long-lived ServiceAccount token (audience: the API server) is accepted for the listed user only; every other
// token of that audience, a token for nothing, and a listed user's token for showback itself keep working as before.
func TestAPIAudienceUsers(t *testing.T) {
	rv := audReviewer{
		"projected": {"showback", "writer"},
		"portal":    {"", "portal"},
		"stranger":  {"", "stranger"},
	}
	a, err := New(ModeEnforce, "showback", rv, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := a.Authenticate(ctx, "portal"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("PLANTED CONTROL: with nobody listed, an API-audience token is refused: %v", err)
	}
	a.SetAPIAudienceUsers([]string{"portal"})
	if u, err := a.Authenticate(ctx, "portal"); err != nil || u != "portal" {
		t.Fatalf("the listed user: %q %v", u, err)
	}
	if _, err := a.Authenticate(ctx, "stranger"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("an unlisted ServiceAccount token of the same audience: %v", err)
	}
	if _, err := a.Authenticate(ctx, "nothing"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("garbage: %v", err)
	}
	if u, err := a.Authenticate(ctx, "projected"); err != nil || u != "writer" {
		t.Fatalf("a projected token is unaffected: %q %v", u, err)
	}
	// An outage is still an outage, never a verdict.
	a2, _ := New(ModeEnforce, "showback", &fakeReviewer{err: ErrUnavailable}, nil, 0)
	a2.SetAPIAudienceUsers([]string{"portal"})
	if _, err := a2.Authenticate(ctx, "portal"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("outage: %v", err)
	}
}

func TestCanReadAll(t *testing.T) {
	a, _ := New(ModeOff, "showback", nil, nil, 0)
	if err := a.SetReaders([]Reader{{User: "all", Metrics: []string{"*"}}, {User: "one", Metrics: []string{"llm_cost_usd"}}, {User: "both", Metrics: []string{"llm_cost_usd", "*"}}}); err != nil {
		t.Fatal(err)
	}
	for u, want := range map[string]bool{"all": true, "both": true, "one": false, "nobody": false} {
		if a.CanReadAll(u) != want {
			t.Errorf("CanReadAll(%s) = %v", u, !want)
		}
	}
}

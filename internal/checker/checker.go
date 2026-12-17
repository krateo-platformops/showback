// Package checker logs the two conditions an operator is alerted on: observed usage that was not attributed, and a feed that has gone
// quiet. Each is one log line carrying a fixed marker, which the chart's Alert objects count.
package checker

import (
	"context"
	"log/slog"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// The markers the Alerts match on (Body LIKE '%marker%').
const (
	MarkerUnattributed = "showback.unattributed.nonzero"
	MarkerStale        = "showback.feed.stale"
)

// Source is the part of the store the checker reads.
type Source interface {
	FeedStates(ctx context.Context) ([]store.FeedState, error)
	Unattributed(ctx context.Context, from, to time.Time) ([]store.UnattributedRow, error)
}

// Config configures the checker.
type Config struct {
	// FreshnessEvery is how often the feeds are checked (default 1m): a stale feed logs its line at this rate, once at the transition and
	// every period after.
	FreshnessEvery time.Duration
	// UnattributedEvery is how often the closed windows are checked (default 5m).
	UnattributedEvery time.Duration
	// Window is how far back the unattributed check looks, over closed windows (default 2h).
	Window time.Duration
	// StaleAfter is, per feed, how long without a heartbeat ok makes it stale (defaults: compute 15m, external 10m, llm 15m: three
	// windows).
	StaleAfter map[string]time.Duration
	// NeverAfter is how long a feed that never completed a snapshot may exist before it is stale (default 15m).
	NeverAfter time.Duration
	Log        *slog.Logger
	Now        func() time.Time
}

func (c *Config) defaults() {
	if c.FreshnessEvery <= 0 {
		c.FreshnessEvery = time.Minute
	}
	if c.UnattributedEvery <= 0 {
		c.UnattributedEvery = 5 * time.Minute
	}
	if c.Window <= 0 {
		c.Window = 2 * time.Hour
	}
	if c.NeverAfter <= 0 {
		c.NeverAfter = 15 * time.Minute
	}
	def := map[string]time.Duration{store.FeedCompute: 15 * time.Minute, store.FeedExternal: 10 * time.Minute, store.FeedLLM: 15 * time.Minute}
	for f, d := range c.StaleAfter {
		if d > 0 {
			def[f] = d
		}
	}
	c.StaleAfter = def
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
}

// failureClass is why a feed is not advancing: the status of its last heartbeat when that was a failure, else "silent" (the reader
// stopped reporting).
func failureClass(f store.FeedState) string {
	if f.Status == "" || f.Status == store.HeartbeatOK {
		return "silent"
	}
	return f.Status
}

// Freshness is the freshness verdict of one feed of one tenant.
type Freshness struct {
	Stale bool
	// Class is why the feed is not advancing (the last failure status, or "silent"); "" when the feed is fresh.
	Class string
	// Age is the time since the last heartbeat ok (since first seen, for a feed that never completed a snapshot).
	Age time.Duration
	// Limit is the age past which the feed is stale.
	Limit time.Duration
	// Retired is true for a feed whose tenant is gone (absent from the latest roster): it is never stale, whatever its age.
	Retired bool
}

// WithDefaults returns cfg with every unset field at its default (the limits of CheckFreshness).
func (c Config) WithDefaults() Config {
	c.defaults()
	return c
}

// Evaluate judges one feed state against cfg (which must come from WithDefaults or have been used by a Check). A retired feed (its tenant
// left the roster) is never stale. A feed with no
// heartbeat ok yet is stale NeverAfter after it first reported; one that stopped is stale StaleAfter[feed] after its last heartbeat ok.
func Evaluate(f store.FeedState, now time.Time, cfg Config) Freshness {
	var r Freshness
	if f.Never() {
		r.Age, r.Limit = now.Sub(f.FirstSeenAt), cfg.NeverAfter
	} else {
		r.Age, r.Limit = now.Sub(f.LastObservedAt), cfg.StaleAfter[f.Feed]
		if r.Limit <= 0 {
			r.Limit = cfg.NeverAfter
		}
	}
	if f.Retired {
		r.Retired = true
		return r
	}
	if r.Age > r.Limit {
		r.Stale, r.Class = true, failureClass(f)
	}
	return r
}

// CheckFreshness logs showback.feed.stale for every feed that has not completed a snapshot within its limit, and returns how many.
// Feeds of retired tenants (absent from the latest roster) are not expected and are skipped; before any roster was received none is retired.
// A feed with no heartbeat ok yet is stale NeverAfter after it first reported (or was first expected); one that stopped is stale
// StaleAfter[feed] after its last heartbeat ok. The line carries the failure class the reader last reported.
func CheckFreshness(ctx context.Context, src Source, cfg Config) (int, error) {
	cfg.defaults()
	states, err := src.FeedStates(ctx)
	if err != nil {
		return 0, err
	}
	now := cfg.Now().UTC()
	n := 0
	for _, f := range states {
		v := Evaluate(f, now, cfg)
		if !v.Stale {
			continue
		}
		n++
		cfg.Log.Warn(MarkerStale,
			slog.String("feed", f.Feed), slog.String("tenant", f.Tenant), slog.String("class", v.Class),
			slog.Bool("never_observed", f.Never()), slog.Int64("age_seconds", int64(v.Age.Seconds())), slog.Int64("limit_seconds", int64(v.Limit.Seconds())),
			slog.Time("last_observed_at", f.LastObservedAt), slog.String("detail", f.Detail))
	}
	return n, nil
}

// CheckUnattributed logs showback.unattributed.nonzero for every (feed, tenant, metric, window) of the closed windows of the last
// Window where observed and attributed differ by more than float noise, and returns how many.
func CheckUnattributed(ctx context.Context, src Source, cfg Config) (int, error) {
	cfg.defaults()
	now := cfg.Now().UTC()
	rows, err := src.Unattributed(ctx, now.Add(-cfg.Window), now)
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		cfg.Log.Warn(MarkerUnattributed,
			slog.String("feed", r.Feed), slog.String("tenant", r.Tenant), slog.String("metric", r.Metric),
			slog.Time("window_start", r.WindowStart), slog.Time("window_end", r.WindowEnd), slog.String("unit", r.Unit),
			slog.Float64("observed", r.Observed), slog.Float64("attributed", r.Attributed), slog.Float64("unattributed", r.Unattributed))
	}
	return len(rows), nil
}

// Run checks until ctx is done: the feeds every FreshnessEvery, the closed windows every UnattributedEvery. A failed read is logged
// (no marker) and retried at the next tick.
func Run(ctx context.Context, src Source, cfg Config) {
	cfg.defaults()
	fresh := time.NewTicker(cfg.FreshnessEvery)
	unattr := time.NewTicker(cfg.UnattributedEvery)
	defer fresh.Stop()
	defer unattr.Stop()
	check := func(name string, f func(context.Context, Source, Config) (int, error)) {
		if _, err := f(ctx, src, cfg); err != nil && ctx.Err() == nil {
			cfg.Log.Warn("showback check failed", slog.String("check", name), slog.Any("err", err))
		}
	}
	check("freshness", CheckFreshness)
	check("unattributed", CheckUnattributed)
	for {
		select {
		case <-ctx.Done():
			return
		case <-fresh.C:
			check("freshness", CheckFreshness)
		case <-unattr.C:
			check("unattributed", CheckUnattributed)
		}
	}
}

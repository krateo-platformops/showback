// Package repair finds stored usage that has no rating and rates it (see internal/store/unrated.go). Every pass logs what it found and
// did under a fixed marker and keeps the figures GET /metrics serves.
package repair

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// The markers an alert matches on.
const (
	MarkerMissing = "showback.rating.missing"
	MarkerFailed  = "showback.rating.repair_failed"
	// MarkerPricedLater logs unpriced rows rated because a price for their period was added. It is not a fault.
	MarkerPricedLater = "showback.rating.priced_later"
)

// Store is the part of the store the repair uses.
type Store interface {
	MissingRatings(ctx context.Context, since, until time.Time, limit int) ([]store.UnratedRow, uint64, error)
	RateAgain(ctx context.Context, rows []store.UnratedRow) error
	PriceMark(ctx context.Context) (string, error)
	UnpricedNowPriced(ctx context.Context, limit int) ([]store.UnratedRow, uint64, error)
}

// Config configures the repair.
type Config struct {
	// Every is how often a pass runs (default 5m).
	Every time.Duration
	// After is how long a row must be stored before it counts as missing its rating (default 5m).
	After time.Duration
	// Lookback is how far back (by store time) an ordinary pass looks (default 72h). The first pass and one pass every FullEvery
	// (default 24h) look at every row kept.
	Lookback, FullEvery time.Duration
	// FullRetry is how long after a failed look over every row (or for unpriced rows) it is tried again (default 1h). The ordinary
	// look over Lookback goes on every Every.
	FullRetry time.Duration
	// Batch is how many rows one statement rates again (default 1000); MaxBatches how many of them one pass does (default 50).
	Batch, MaxBatches int
	// MaxPriceBatches is how many batches of unpriced rows with a newly added price one pass rates (default 10), so that a price list
	// that covers many months is worked off over several passes, beside the live rating.
	MaxPriceBatches int
	Log             *slog.Logger
	Now             func() time.Time
}

func (c *Config) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.Every, 5*time.Minute)
	def(&c.After, 5*time.Minute)
	def(&c.Lookback, 72*time.Hour)
	def(&c.FullEvery, 24*time.Hour)
	def(&c.FullRetry, time.Hour)
	if c.Batch <= 0 {
		c.Batch = 1000
	}
	if c.MaxBatches <= 0 {
		c.MaxBatches = 50
	}
	if c.MaxPriceBatches <= 0 {
		c.MaxPriceBatches = 10
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Repairer runs the passes.
type Repairer struct {
	st       Store
	cfg      Config
	lastFull time.Time
	// the price list state and time of the last completed look for unpriced rows a price now covers
	priceMark  string
	lastPriced time.Time
	// not before these is a failed full look, or a failed look for unpriced rows, tried again
	nextFull, nextPriced time.Time
	// figures of /metrics
	missing        atomic.Int64
	repaired, fail atomic.Uint64
	priced         atomic.Uint64
}

// New returns a Repairer.
func New(st Store, cfg Config) *Repairer {
	cfg.defaults()
	return &Repairer{st: st, cfg: cfg}
}

// Pass does one pass and returns how many rows it found without a rating and how many it rated. A failed statement ends the pass: the
// rows stay, and the next pass tries again.
func (r *Repairer) Pass(ctx context.Context) (found, repaired int, err error) {
	now := r.cfg.Now().UTC()
	since, full := now.Add(-r.cfg.Lookback), now.Sub(r.lastFull) >= r.cfg.FullEvery && !now.Before(r.nextFull)
	if full {
		since = time.Time{}
	}
	done := false // nothing is left in what this pass looked at
	for i := 0; i < r.cfg.MaxBatches; i++ {
		rows, total, err := r.st.MissingRatings(ctx, since, now.Add(-r.cfg.After), r.cfg.Batch)
		if err != nil {
			if full {
				r.nextFull = now.Add(r.cfg.FullRetry)
			}
			return found, repaired, r.failed(err)
		}
		if i == 0 {
			found = int(total)
			r.missing.Store(int64(total))
			if total > 0 {
				r.cfg.Log.Warn(MarkerMissing, slog.Uint64("rows", total), slog.Time("oldest_window", rows[0].WindowStart))
			}
		}
		if len(rows) == 0 {
			done = true
			break
		}
		if err := r.st.RateAgain(ctx, rows); err != nil {
			if full {
				r.nextFull = now.Add(r.cfg.FullRetry)
			}
			return found, repaired, r.failed(err)
		}
		repaired += len(rows)
		r.repaired.Add(uint64(len(rows)))
		r.missing.Store(int64(total) - int64(len(rows)))
		if len(rows) < r.cfg.Batch {
			done = true
			break
		}
	}
	// A look from the beginning that stopped at MaxBatches is not done: the next pass looks from the beginning again.
	if full && done {
		r.lastFull = now
	}
	if repaired > 0 {
		r.cfg.Log.Info("stored usage without a rating was rated", slog.Int("rows", repaired), slog.Int("found", found))
	}
	return found, repaired, nil
}

// priceLater rates the unpriced rows whose window a price period now covers. It looks when the price list has changed, when the last
// look did not finish, and every FullEvery. It returns how many rows it rated.
func (r *Repairer) priceLater(ctx context.Context) (int, error) {
	now := r.cfg.Now().UTC()
	mark, err := r.st.PriceMark(ctx)
	if err != nil {
		return 0, r.failed(err)
	}
	if now.Before(r.nextPriced) || (mark == r.priceMark && now.Sub(r.lastPriced) < r.cfg.FullEvery) {
		return 0, nil
	}
	rated, done := 0, false
	var first, last uint64 // how many there were at the start, and at the batch before
	for i := 0; i < r.cfg.MaxPriceBatches; i++ {
		rows, total, err := r.st.UnpricedNowPriced(ctx, r.cfg.Batch)
		if err != nil {
			r.nextPriced = now.Add(r.cfg.FullRetry)
			return rated, r.failed(err)
		}
		if i == 0 {
			first = total
		} else if total >= last { // rating them again did not take them out: stop, and look again at the next change or FullEvery
			r.cfg.Log.Warn(MarkerPricedLater+": no progress", slog.Uint64("rows", total))
			done = true
			break
		}
		last = total
		if len(rows) == 0 {
			done = true
			break
		}
		if err := r.st.RateAgain(ctx, rows); err != nil {
			r.nextPriced = now.Add(r.cfg.FullRetry)
			return rated, r.failed(err)
		}
		rated += len(rows)
		r.priced.Add(uint64(len(rows)))
		if len(rows) < r.cfg.Batch {
			done = true
			break
		}
	}
	if done {
		r.priceMark, r.lastPriced = mark, now
	} else {
		r.priceMark = "" // go on at the next pass
	}
	if rated > 0 {
		r.cfg.Log.Info(MarkerPricedLater, slog.Int("rows", rated), slog.Uint64("found", first), slog.Bool("more", !done))
	}
	return rated, nil
}

func (r *Repairer) failed(err error) error {
	r.fail.Add(1)
	r.cfg.Log.Error(MarkerFailed, slog.Any("err", err))
	return err
}

// Run does a pass now and then every Every, until ctx is done.
func (r *Repairer) Run(ctx context.Context) {
	t := time.NewTicker(r.cfg.Every)
	defer t.Stop()
	for {
		_, _, _ = r.Pass(ctx)    // logged by Pass
		_, _ = r.priceLater(ctx) // logged by priceLater
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Metrics serves the figures in the Prometheus text format: numbers only.
func (r *Repairer) Metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# HELP showback_usage_rows_without_rating Stored usage rows without a rating at the last pass.\n# TYPE showback_usage_rows_without_rating gauge\nshowback_usage_rows_without_rating %d\n", r.missing.Load())
	fmt.Fprintf(w, "# HELP showback_usage_rows_rated_again_total Stored usage rows the repair rated.\n# TYPE showback_usage_rows_rated_again_total counter\nshowback_usage_rows_rated_again_total %d\n", r.repaired.Load())
	fmt.Fprintf(w, "# HELP showback_usage_rows_priced_later_total Unpriced rows rated after a price for their period was added.\n# TYPE showback_usage_rows_priced_later_total counter\nshowback_usage_rows_priced_later_total %d\n", r.priced.Load())
	fmt.Fprintf(w, "# HELP showback_rating_repair_failures_total Repair passes that failed.\n# TYPE showback_rating_repair_failures_total counter\nshowback_rating_repair_failures_total %d\n", r.fail.Load())
}

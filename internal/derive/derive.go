// Package derive runs the derivation loop: it turns the resource ledger into hourly usage rows, window by closed window.
package derive

import (
	"context"
	"log/slog"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

// Deriver is the part of the store the loop uses.
type Deriver interface {
	Derive(ctx context.Context, p store.DeriveParams) (store.DeriveResult, error)
}

// Config configures the loop.
type Config struct {
	// Interval is the time between passes (default 5m).
	Interval time.Duration
	// Grace is how far past a window's end a feed's watermark must be before the window is derived (default 2m).
	Grace time.Duration
	// Lookback is how far back every pass re-derives (default 72h): a late ledger correction inside it is picked up; an outage longer
	// than it needs POST /v1/admin/remeter.
	Lookback time.Duration
	Log      *slog.Logger
	Now      func() time.Time
}

func (c *Config) defaults() {
	if c.Interval <= 0 {
		c.Interval = 5 * time.Minute
	}
	if c.Grace <= 0 {
		c.Grace = 2 * time.Minute
	}
	if c.Lookback <= 0 {
		c.Lookback = 72 * time.Hour
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
}

// Pass runs one derivation over the closed windows of the lookback: [now - lookback, now) on whole hours. It returns what the store
// reported. A window is only derived once its tenant's watermark has passed it (see store.DeriveParams), so a pass that finds a feed
// stalled derives nothing for it: never a zero row.
func Pass(ctx context.Context, d Deriver, cfg Config) (store.DeriveResult, error) {
	cfg.defaults()
	now := cfg.Now().UTC()
	p := store.DeriveParams{From: now.Add(-cfg.Lookback).Truncate(time.Hour), To: now.Truncate(time.Hour), Grace: cfg.Grace}
	res, err := d.Derive(ctx, p)
	if err != nil {
		return res, err
	}
	if res.Written > 0 {
		cfg.Log.Info("ledger windows derived", slog.Uint64("rows", res.Written), slog.Time("from", p.From), slog.Time("to", p.To))
	}
	return res, nil
}

// Run derives every Interval (and once at start) until ctx is done. An error is logged and the next pass tries again.
func Run(ctx context.Context, d Deriver, cfg Config) {
	cfg.defaults()
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		if _, err := Pass(ctx, d, cfg); err != nil && ctx.Err() == nil {
			cfg.Log.Warn("ledger derivation failed", slog.Any("err", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

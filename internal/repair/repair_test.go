package repair

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/krateo-platformops/showback/internal/store"
)

type fake struct {
	mark           string
	unpriced, asks int
	left           int
	broken         bool
	since          []time.Time
}

func (f *fake) MissingRatings(_ context.Context, since, _ time.Time, limit int) ([]store.UnratedRow, uint64, error) {
	f.since = append(f.since, since)
	return make([]store.UnratedRow, min(f.left, limit)), uint64(f.left), nil
}

func (f *fake) RateAgain(_ context.Context, rows []store.UnratedRow) error {
	if f.broken {
		return errors.New("still broken")
	}
	if len(rows) > 0 && rows[0].RecordID == "unpriced" {
		f.unpriced -= len(rows)
		return nil
	}
	f.left -= len(rows)
	return nil
}

func (f *fake) PriceMark(context.Context) (string, error) { return f.mark, nil }

func (f *fake) UnpricedNowPriced(_ context.Context, limit int) ([]store.UnratedRow, uint64, error) {
	f.asks++
	rows := make([]store.UnratedRow, min(f.unpriced, limit))
	for i := range rows {
		rows[i].RecordID = "unpriced"
	}
	return rows, uint64(f.unpriced), nil
}

func TestPass(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	f := &fake{left: 25, broken: true}
	r := New(f, Config{Batch: 10, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	// While the fault lasts a pass tries once and stops: no loop.
	if found, done, err := r.Pass(context.Background()); err == nil || found != 25 || done != 0 || len(f.since) != 1 || !f.since[0].IsZero() {
		t.Fatalf("broken: %d %d %v %v", found, done, err, f.since)
	}
	f.broken = false
	if found, done, err := r.Pass(context.Background()); err != nil || found != 25 || done != 25 || f.left != 0 {
		t.Fatalf("repaired: %d %d %v", found, done, err)
	}
	// After a full pass that worked, the next looks only at the lookback.
	now = now.Add(5 * time.Minute)
	f.since = nil
	if _, _, err := r.Pass(context.Background()); err != nil || f.since[0].IsZero() {
		t.Fatalf("lookback: %v %v", f.since, err)
	}
}

// A look from the beginning that stops at MaxBatches goes on in the next pass: old rows are not left for a day.
func TestPass_FullLookGoesOnUntilNothingIsLeft(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	f := &fake{left: 7}
	r := New(f, Config{Batch: 2, MaxBatches: 2, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for i, want := range []int{3, 0} {
		f.since = nil
		if _, _, err := r.Pass(context.Background()); err != nil || f.left != want || !f.since[0].IsZero() {
			t.Fatalf("pass %d: left %d, since %v, %v", i, f.left, f.since, err)
		}
		now = now.Add(5 * time.Minute)
	}
	f.since = nil
	if _, _, err := r.Pass(context.Background()); err != nil || f.since[0].IsZero() {
		t.Fatalf("after it: %v %v", f.since, err)
	}
}

// Bounded per pass, goes on until done, then looks again only when the price list changes or after FullEvery.
func TestPriceLater_BoundedAndOnlyOnChange(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	f := &fake{mark: "a", unpriced: 5}
	r := New(f, Config{Batch: 2, MaxPriceBatches: 2, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for i, want := range []int{4, 1} {
		n, err := r.priceLater(context.Background())
		if err != nil || n != want {
			t.Fatalf("pass %d: rated %d, want %d, %v", i, n, want, err)
		}
	}
	asks := f.asks
	if _, err := r.priceLater(context.Background()); err != nil || f.asks != asks {
		t.Fatalf("looked again with an unchanged price list: %d %v", f.asks-asks, err)
	}
	f.mark, f.unpriced = "b", 1
	if n, err := r.priceLater(context.Background()); err != nil || n != 1 {
		t.Fatalf("after a change: %d %v", n, err)
	}
}

// A failed look over every row is not repeated at every pass: the ordinary look goes on, the full one after FullRetry.
func TestPass_FailedFullLookWaits(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	f := &fake{left: 3, broken: true}
	r := New(f, Config{Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for i, wantFull := range []bool{true, false, false, true} {
		if i == 3 {
			now = now.Add(time.Hour)
		}
		f.since = nil
		_, _, _ = r.Pass(context.Background())
		if got := f.since[0].IsZero(); got != wantFull {
			t.Fatalf("pass %d: full look %v, want %v", i, got, wantFull)
		}
		now = now.Add(5 * time.Minute)
	}
}

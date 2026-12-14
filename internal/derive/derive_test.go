package derive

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
	got []store.DeriveParams
	res store.DeriveResult
	err error
}

func (f *fake) Derive(_ context.Context, p store.DeriveParams) (store.DeriveResult, error) {
	f.got = append(f.got, p)
	return f.res, f.err
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A pass covers the closed whole hours of the 72 hour lookback and never the hour in progress.
func TestPassWindowsAreClosedHoursOfTheLookback(t *testing.T) {
	f := &fake{}
	now := time.Date(2026, 12, 14, 10, 37, 0, 0, time.UTC)
	if _, err := Pass(context.Background(), f, Config{Now: func() time.Time { return now }, Log: quiet()}); err != nil {
		t.Fatal(err)
	}
	p := f.got[0]
	if !p.To.Equal(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("to %v: the hour in progress is not derived", p.To)
	}
	if !p.From.Equal(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("from %v: 72 hours back, on the hour", p.From)
	}
	if p.Grace != 2*time.Minute {
		t.Errorf("grace %v", p.Grace)
	}
	f.got = nil
	_, _ = Pass(context.Background(), f, Config{Now: func() time.Time { return now }, Lookback: 6 * time.Hour, Grace: time.Minute, Log: quiet()})
	if f.got[0].From != time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC) || f.got[0].Grace != time.Minute {
		t.Errorf("%+v", f.got[0])
	}
}

func TestPassReportsErrors(t *testing.T) {
	f := &fake{err: errors.New("boom")}
	if _, err := Pass(context.Background(), f, Config{Log: quiet()}); err == nil {
		t.Error("the error is lost")
	}
}

func TestRunPassesUntilCancelled(t *testing.T) {
	f := &fake{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Run(ctx, f, Config{Interval: 10 * time.Millisecond, Log: quiet()}); close(done) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
	if len(f.got) < 2 {
		t.Errorf("%d passes", len(f.got))
	}
}

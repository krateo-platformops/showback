package startup

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func serve(t *testing.T, h http.Handler) (*http.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	return srv, "http://" + ln.Addr().String()
}

// A slow request running when the stop comes still gets its complete answer, and the flush runs after it.
func TestRequestInFlightIsFinishedAndSpansAreSentBeforeTheEnd(t *testing.T) {
	started := make(chan struct{})
	srv, url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(1500 * time.Millisecond)
		_, _ = io.WriteString(w, "complete answer")
	}))
	ctx, stop := context.WithCancel(context.Background())
	var flushed atomic.Bool
	wait := OnDone(ctx, srv, 5*time.Second, func(context.Context) error { flushed.Store(true); return nil })
	type res struct {
		body string
		err  error
	}
	got := make(chan res, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			got <- res{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- res{string(b), err}
	}()
	<-started
	stop()
	wait()
	if !flushed.Load() {
		t.Fatal("the spans were not sent before the end")
	}
	r := <-got
	if r.err != nil || r.body != "complete answer" {
		t.Fatalf("the request in flight did not get its complete answer: %q %v", r.body, r.err)
	}
}

// PLANTED CASE: a collector that swallows the connection and never answers. The end comes within the limit, and nothing hangs.
func TestAFlushThatNeverAnswersEndsWithinTheLimit(t *testing.T) {
	srv, _ := serve(t, http.NotFoundHandler())
	ctx, stop := context.WithCancel(context.Background())
	limit := 1500 * time.Millisecond
	wait := OnDone(ctx, srv, limit, func(c context.Context) error { <-c.Done(); return c.Err() })
	t0 := time.Now()
	stop()
	wait()
	if d := time.Since(t0); d > limit+500*time.Millisecond {
		t.Fatalf("the end took %s, the limit is %s", d, limit)
	}
}

// The way out while the start-up is still waiting for the database: the server never got a request, the stop comes, and the end is prompt.
func TestStopWhileStartingUpIsPrompt(t *testing.T) {
	srv, _ := serve(t, http.NotFoundHandler())
	ctx, stop := context.WithCancel(context.Background())
	var flushed atomic.Bool
	wait := OnDone(ctx, srv, 5*time.Second, func(context.Context) error { flushed.Store(true); return nil })
	t0 := time.Now()
	stop()
	wait()
	if d := time.Since(t0); d > time.Second || !flushed.Load() {
		t.Fatalf("took %s, flushed %v", d, flushed.Load())
	}
}

// While the process runs, waiting does not block: main defers it on every path out, also an error exit that was not a stop.
func TestWaitReturnsAtOnceWhileRunning(t *testing.T) {
	srv, _ := serve(t, http.NotFoundHandler())
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	wait := OnDone(ctx, srv, 5*time.Second, func(context.Context) error { return nil })
	t0 := time.Now()
	wait()
	if time.Since(t0) > 100*time.Millisecond {
		t.Fatal("wait blocked while the context was still running")
	}
}

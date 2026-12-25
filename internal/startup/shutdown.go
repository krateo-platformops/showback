package startup

import (
	"context"
	"net/http"
	"time"
)

// ShutdownLimit is the longest the process spends finishing requests in flight and sending the last spans once it is asked to stop. It is below
// the 30 seconds Kubernetes gives a pod by default (the chart sets none), so a collector that does not answer cannot hold the pod until it is killed.
const ShutdownLimit = 10 * time.Second

// OnDone shuts srv down when ctx ends: requests in flight are finished (srv.Shutdown), then flush is called with what is left of limit. It
// returns a function that main defers: once ctx has ended it waits for both to be done (never longer than limit, plus the time of one flush that
// ignores its context), and it returns at once while ctx is still running. Without that wait main returns as soon as the listener is closed and the
// process ends before the answers are written and the spans are sent.
func OnDone(ctx context.Context, srv *http.Server, limit time.Duration, flush func(context.Context) error) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		// ctx has ended; the drain and the flush have a limit of their own, started from it.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
		defer cancel()
		_ = srv.Shutdown(sctx)
		_ = flush(sctx)
	}()
	return func() {
		if ctx.Err() == nil {
			return
		}
		select {
		case <-done:
		case <-time.After(limit + time.Second):
		}
	}
}

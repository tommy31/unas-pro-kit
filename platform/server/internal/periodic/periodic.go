// Package periodic repeats a piece of background work until the service
// stops, and logs a failure that repeats only once.
package periodic

import (
	"context"
	"log/slog"
	"time"
)

// AfterEach runs work after each period until ctx is cancelled, and not at
// once: what it does needs the rest of the service started. A failure that
// repeats is logged once.
func AfterEach(ctx context.Context, period time.Duration, what string, work func() error) {
	select {
	case <-ctx.Done():
	case <-time.After(period):
		Every(ctx, period, what, work)
	}
}

// Every runs work now, then at each period until ctx is cancelled. A
// failure that repeats is logged once.
func Every(ctx context.Context, period time.Duration, what string, work func() error) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	logged := ""
	for {
		if err := work(); err == nil {
			logged = ""
		} else if ctx.Err() == nil && err.Error() != logged {
			logged = err.Error()
			slog.Error("background work failed", "work", what, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// A tick that came with the stop does not start the work again.
		if ctx.Err() != nil {
			return
		}
	}
}

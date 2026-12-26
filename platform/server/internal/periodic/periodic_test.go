package periodic

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestAfterEachWaitsBeforeTheFirstRun checks that the work is not done at
// once, that it then repeats, and that a failure that repeats is logged once.
func TestAfterEachWaitsBeforeTheFirstRun(t *testing.T) {
	logs := testkit.CaptureJournal(t)
	stopped, cancelStopped := context.WithCancel(context.Background())
	cancelStopped()
	AfterEach(stopped, time.Hour, "never", func() error { t.Error("work done after the stop"); return nil })

	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	AfterEach(ctx, time.Millisecond, "failing work", func() error {
		if runs++; runs == 3 {
			cancel()
		}
		return errors.New("still broken")
	})
	if runs != 3 {
		t.Errorf("%d runs, want 3", runs)
	}
	if got := strings.Count(logs.String(), `level=ERROR msg="background work failed" work="failing work" err="still broken"`); got != 1 {
		t.Errorf("the failure is logged %d times, want once: %s", got, logs.String())
	}
}

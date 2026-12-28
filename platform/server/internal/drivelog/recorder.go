package drivelog

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
)

// recordTimeout is how long the rows of one change may take to be written.
const recordTimeout = 30 * time.Second

// Actor is who makes a change: a user of UniFi OS, by its identifier, or a
// program that has no user, by its name.
type Actor struct {
	UserID  string
	Program string
}

// Recorder tells the System Logs of Drive what each change did to the LUNs
// and host groups. It reads LIO before and after the change, so it tells
// what happened, whoever asked and through which API. The System Logs are
// internal to Drive: a failure is logged and never stops a change.
type Recorder struct {
	LIO *lio.Store
	// Author returns the name UniFi OS shows for a user.
	Author func(ctx context.Context, id string) (string, error)
	// Pool returns the name Drive shows for the storage pool of the LUNs.
	Pool func(ctx context.Context) (string, error)
	// Known tells whether Drive shows the events as the kit writes them:
	// ErrChanged when it does not.
	Known func(ctx context.Context) error
	// Write adds the rows to the System Logs.
	Write func(ctx context.Context, rows []Row) error
	Now   func() time.Time
	// Pending ends when every row asked for is written or given up.
	Pending sync.WaitGroup

	mu      sync.Mutex
	known   bool
	refused error
}

// Watch reads LIO before a change, and returns what to call once the change
// is applied: it reads LIO again and writes the events, without making the
// caller wait. The caller holds the lock of LIO from one to the other.
func (r *Recorder) Watch(actor Actor) (applied func()) {
	if r == nil {
		return func() {}
	}
	before, err := r.LIO.State()
	if err != nil {
		slog.Error("System Logs of Drive: LIO unreadable before the change", "err", err)
		return func() {}
	}
	return func() {
		after, err := r.LIO.State()
		if err != nil {
			slog.Error("System Logs of Drive: LIO unreadable after the change", "err", err)
			return
		}
		events, at := changesOf(before, after), r.Now().UnixMicro()
		if len(events) == 0 {
			return
		}
		r.Pending.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
			defer cancel()
			if err := r.record(ctx, actor, events, at); err != nil {
				slog.Error("System Logs of Drive: events not written", "events", len(events), "err", err)
			}
		})
	}
}

// record names the author and the pool of the events, then writes their
// rows, one microsecond apart so that Drive keeps their order.
func (r *Recorder) record(ctx context.Context, actor Actor, events []event, at int64) error {
	if err := r.check(ctx); err != nil {
		return err
	}
	author := actor.Program
	if actor.UserID != "" {
		var err error
		if author, err = r.Author(ctx, actor.UserID); err != nil {
			return err
		}
	}
	pool, err := r.Pool(ctx)
	if err != nil {
		return err
	}
	rows := make([]Row, 0, len(events))
	for i, e := range events {
		e.texts["user"], e.texts["storagePool"], e.ids["performedBy"] = author, pool, actor.UserID
		rows = append(rows, e.row(at+int64(i)))
	}
	return r.Write(ctx, rows)
}

// check asks Drive once whether it shows the events as the kit writes them.
// A refusal lasts until the service starts again; a failure to ask is asked again.
func (r *Recorder) check(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused != nil || r.known {
		return r.refused
	}
	err := r.Known(ctx)
	switch {
	case err == nil:
		r.known = true
	case errors.Is(err, ErrChanged):
		r.refused = err
	}
	return err
}

// Refused returns why the kit writes nothing to the System Logs, or nil.
func (r *Recorder) Refused() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refused
}

package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Routes of the snapshots, all added by the kit to the API of Drive.
const (
	Route           = web.DrivePrefix + "ext/luns/{id}/snapshots"
	oneRoute        = Route + "/{snap}"
	restoreRoute    = oneRoute + "/restore"
	revertRoute     = oneRoute + "/revert"
	UsageRoute      = web.DrivePrefix + "ext/luns/{id}/snapshot-usage"
	ScheduleRoute   = web.DrivePrefix + "ext/luns/{id}/snapshot-schedule"
	BeforeStopRoute = web.DrivePrefix + "ext/snapshots/before-stop"
)

// timeout bounds the answer to one snapshot call: a clone is quick, but it
// first waits for the pending writes of a busy LUN to reach the disk. It
// stays under the 60 seconds nginx waits for an answer.
const timeout = 55 * time.Second

// Handler serves the snapshots and their schedules to the Drive UI.
type Handler struct {
	Snapshots *Service
	// Changes is the gate of the changes; ReadRoutes does not need it.
	Changes web.Changes
}

// ReadRoutes registers the routes that only read.
func (h Handler) ReadRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.list)
	mux.HandleFunc("GET "+UsageRoute, Slow(h.usage))
}

// WriteRoutes registers the changes of the snapshots and their schedules.
func (h Handler) WriteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+BeforeStopRoute, h.Changes.Handle(h.beforeStop))
	mux.HandleFunc("POST "+Route, Slow(h.Changes.Handle(h.create)))
	mux.HandleFunc("DELETE "+Route, Slow(h.Changes.Handle(h.removeAll)))
	mux.HandleFunc("DELETE "+oneRoute, h.onSnapshot(h.remove))
	mux.HandleFunc("POST "+restoreRoute, h.onSnapshot(h.restore))
	mux.HandleFunc("POST "+revertRoute, h.onSnapshot(h.revert))
	mux.HandleFunc("GET "+ScheduleRoute, h.getSchedule)
	mux.HandleFunc("PATCH "+ScheduleRoute, h.Changes.Handle(h.setSchedule))
}

// Slow gives a snapshot call the time it may need, beyond the write timeout
// of the server.
func Slow(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout)); err != nil {
			web.InternalError(w, "extend the answer deadline", err)
			return
		}
		next(w, req)
	}
}

// onSnapshot serves a change that concerns one snapshot, named in the path.
func (h Handler) onSnapshot(do func(snap string) web.Change) http.HandlerFunc {
	return Slow(func(w http.ResponseWriter, req *http.Request) {
		h.Changes.Handle(do(req.PathValue("snap")))(w, req)
	})
}

// found answers what a read found: a refusal as it is, any other failure as a 500.
func found[T any](what string, doc T, err error) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var refused *web.Refusal
		switch {
		case errors.As(err, &refused):
			web.RespondError(w, req, err)
		case err != nil:
			web.InternalError(w, what, err)
		default:
			web.WriteJSON(w, http.StatusOK, doc)
		}
	}
}

// list answers GET /ext/luns/{id}/snapshots.
func (h Handler) list(w http.ResponseWriter, req *http.Request) {
	list, err := h.Snapshots.List(req.PathValue("id"))
	found("list snapshots", map[string][]Snapshot{"snapshots": list}, err)(w, req)
}

// usage answers GET /ext/luns/{id}/snapshot-usage.
func (h Handler) usage(w http.ResponseWriter, req *http.Request) {
	usage, err := h.Snapshots.Measure(req.Context(), req.PathValue("id"))
	found("measure the snapshots", usage, err)(w, req)
}

// getSchedule answers GET /ext/luns/{id}/snapshot-schedule. It reads under
// the lock of the changes: the last error of the schedule is written under it.
func (h Handler) getSchedule(w http.ResponseWriter, req *http.Request) {
	h.Changes.Lock.Lock()
	defer h.Changes.Lock.Unlock()
	setting, err := h.Snapshots.ScheduleOf(req.PathValue("id"))
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	web.WriteJSON(w, http.StatusOK, setting)
}

// create answers POST /ext/luns/{id}/snapshots.
func (h Handler) create(_ context.Context, id string, _ json.RawMessage) (any, error) {
	return web.Answer(h.Snapshots.Create(id))
}

// remove answers DELETE /ext/luns/{id}/snapshots/{snap} with an empty document.
func (h Handler) remove(snap string) web.Change {
	return func(_ context.Context, id string, _ json.RawMessage) (any, error) {
		return web.Answer(struct{}{}, h.Snapshots.Delete(id, snap))
	}
}

// removeAll answers DELETE /ext/luns/{id}/snapshots with the number deleted.
func (h Handler) removeAll(_ context.Context, id string, _ json.RawMessage) (any, error) {
	deleted, err := h.Snapshots.DeleteAll(id)
	return web.Answer(map[string]int{"deleted": deleted}, err)
}

// restore answers POST /ext/luns/{id}/snapshots/{snap}/restore with the new LUN.
func (h Handler) restore(snap string) web.Change {
	return func(ctx context.Context, id string, body json.RawMessage) (any, error) {
		in, err := web.DecodeBody[RestoreRequest](body)
		if err != nil {
			return nil, err
		}
		return web.Answer(h.Snapshots.Restore(ctx, id, snap, in))
	}
}

// revert answers POST /ext/luns/{id}/snapshots/{snap}/revert with the
// snapshot that keeps what the LUN held.
func (h Handler) revert(snap string) web.Change {
	return func(_ context.Context, id string, _ json.RawMessage) (any, error) {
		kept, err := h.Snapshots.Revert(id, snap)
		return web.Answer(map[string]*Snapshot{"kept": kept}, err)
	}
}

// setSchedule answers PATCH /ext/luns/{id}/snapshot-schedule.
func (h Handler) setSchedule(_ context.Context, id string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[ScheduleSetting](body)
	if err != nil {
		return nil, err
	}
	return web.Answer(h.Snapshots.SetSchedule(id, in))
}

// beforeStop answers POST /ext/snapshots/before-stop, which the NAS calls when it stops.
func (h Handler) beforeStop(_ context.Context, _ string, _ json.RawMessage) (any, error) {
	return web.Answer(h.Snapshots.BeforeStop())
}

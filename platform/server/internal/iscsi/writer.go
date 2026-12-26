package iscsi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// lioState is what LIO holds when a change is checked.
type lioState struct {
	stores  []lio.Backstore
	targets []lio.Target
}

// volume is what the service asks of the volume that holds the LUN images.
type volume interface {
	// Check verifies that dir can hold LUN images.
	Check(dir string) error
	// Clone creates dst as a copy of src that shares its data on disk.
	Clone(src, dst string) error
	// CloneOver gives the existing file dst the data of src.
	CloneOver(src, dst string) error
	// FreeBytes returns the space a write can still use in dir.
	FreeBytes(dir string) (int64, error)
	// TotalBytes returns the size of the volume that holds dir.
	TotalBytes(dir string) (int64, error)
}

// notifier tells the owner of the NAS that something needs attention.
type notifier interface {
	// Raise sends the event of this id, with this text.
	Raise(id, body string)
}

// silent is the notifier of a service that tells nobody.
type silent struct{}

// Raise drops the event.
func (silent) Raise(string, string) {}

// writer applies the changes asked by the Drive UI, one at a time.
type writer struct {
	read    api
	lio     lio.Changer
	now     func() time.Time
	lunDir  string
	roles   []string
	volume  volume
	reserve spaceReserve
	notify  notifier
	// spaceState is the state of the LUN volume at the last look, to tell a change once.
	spaceState string
	attempts   map[string]attempt
	backups    *backups
	mu         sync.Mutex
}

// change is one operation of the API: it returns the document to answer.
type change func(ctx context.Context, id string, body json.RawMessage) (any, error)

// routes registers the changes the service can apply.
func (wr *writer) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+spaceRoute, wr.getSpace)
	mux.HandleFunc("POST "+beforeStopRoute, wr.handle(wr.snapshotBeforeStop))
	mux.HandleFunc("POST "+web.APIPrefix+"luns", wr.handle(wr.createLUN))
	mux.HandleFunc("PATCH "+web.APIPrefix+"luns/{id}", wr.handle(wr.updateLUN))
	mux.HandleFunc("DELETE "+web.APIPrefix+"luns/{id}", wr.handle(wr.deleteLUN))
	mux.HandleFunc("POST "+web.APIPrefix+"host-groups", wr.handle(wr.createHostGroup))
	mux.HandleFunc("PATCH "+web.APIPrefix+"host-groups/{id}", wr.handle(wr.updateHostGroup))
	mux.HandleFunc("DELETE "+web.APIPrefix+"host-groups/{id}", wr.handle(wr.deleteHostGroup))
	mux.HandleFunc("PATCH "+chapRoute, wr.handle(wr.setCHAP))
	wr.snapshotRoutes(mux)
	if wr.backups != nil {
		wr.backups.routes(mux)
	}
}

// handle checks who asks, then applies the change alone. The journal keeps who
// made it, its method and its path, never its body: a body can carry a secret.
func (wr *writer) handle(do change) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := wr.authorize(req); err != nil {
			web.RespondError(w, req, err)
			return
		}
		body, status, err := web.ReadJSONBody(w, req)
		if err != nil {
			web.WriteError(w, status, "ErrBadRequest", err.Error())
			return
		}
		wr.mu.Lock()
		defer wr.mu.Unlock()
		result, err := do(req.Context(), req.PathValue("id"), body)
		if err != nil {
			web.RespondError(w, req, err)
			return
		}
		slog.Info("applied", "method", req.Method, "path", req.URL.Path, "user", web.Clip(req.Header.Get("X-UserId"), 64))
		web.WriteJSON(w, http.StatusOK, result)
	}
}

// authorize accepts a change only from an allowed role with the CSRF token of its session.
func (wr *writer) authorize(req *http.Request) error {
	return web.AuthorizeChange(req, wr.roles)
}

// state reads the storage objects and targets of LIO.
func (wr *writer) state() (lioState, error) {
	stores, err := wr.read.lio.Backstores()
	if err != nil {
		return lioState{}, err
	}
	targets, err := wr.read.lio.Targets()
	return lioState{stores: stores, targets: targets}, err
}

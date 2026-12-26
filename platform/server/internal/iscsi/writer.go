package iscsi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// lioState is what LIO holds when a change is checked.
type lioState struct {
	stores  []lio.Backstore
	targets []lio.Target
}

// writer applies the changes asked by the Drive UI, one at a time.
type writer struct {
	read      api
	lio       lio.Changer
	now       func() time.Time
	lunDir    string
	roles     []string
	checkDir  func(dir string) error
	clone     func(src, dst string) error
	overwrite func(src, dst string) error
	free      func(dir string) (int64, error)
	capacity  func(dir string) (int64, error)
	reserve   spaceReserve
	alarms    *unifi.Notifier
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

package web

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
)

// Change is one change of the API: it gets the identifier of the path and
// the body, and returns the document to answer.
type Change func(ctx context.Context, id string, body json.RawMessage) (any, error)

// Changes is the gate every change goes through: who may make it, one at a
// time, and its line in the journal.
type Changes struct {
	// Roles are the roles of UniFi OS that may change the NAS.
	Roles []string
	// Lock keeps two changes apart: a change checks the state and applies under it.
	Lock sync.Locker
	// Watch, when it is set, is called before a change, under the lock, and
	// returns what to call once the change is applied.
	Watch func(req *http.Request) (applied func())
}

// Authorize accepts a change only from an allowed role with the CSRF token of its session.
func (c Changes) Authorize(req *http.Request) error {
	return AuthorizeChange(req, c.Roles)
}

// Handle checks who asks, then applies the change alone. The journal keeps
// who made it, its method and its path, never its body: a body can carry a secret.
func (c Changes) Handle(do Change) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if err := c.Authorize(req); err != nil {
			RespondError(w, req, err)
			return
		}
		body, status, err := ReadJSONBody(w, req)
		if err != nil {
			WriteError(w, status, "ErrBadRequest", err.Error())
			return
		}
		c.Lock.Lock()
		defer c.Lock.Unlock()
		applied := func() {}
		if c.Watch != nil {
			applied = c.Watch(req)
		}
		result, err := do(req.Context(), req.PathValue("id"), body)
		if err != nil {
			RespondError(w, req, err)
			return
		}
		applied()
		slog.Info("applied", "method", req.Method, "path", req.URL.Path, "user", Clip(req.Header.Get("X-UserId"), 64))
		WriteJSON(w, http.StatusOK, result)
	}
}

// Answer gives the document of a change to the gate, or its failure alone.
func Answer[T any](doc T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return doc, nil
}

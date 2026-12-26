package lun

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Route is where the Drive UI reads and changes the LUNs.
const Route = web.DrivePrefix + "luns"

// Handler serves the LUNs to the Drive UI.
type Handler struct {
	LUNs *Service
	// Changes is the gate of the changes; ReadRoutes does not need it.
	Changes web.Changes
}

// ReadRoutes registers the route that only reads.
func (h Handler) ReadRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.list)
}

// WriteRoutes registers the routes that change a LUN.
func (h Handler) WriteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+Route, h.Changes.Handle(h.create))
	mux.HandleFunc("PATCH "+Route+"/{id}", h.Changes.Handle(h.update))
	mux.HandleFunc("DELETE "+Route+"/{id}", h.Changes.Handle(h.remove))
}

// list answers GET /luns.
func (h Handler) list(w http.ResponseWriter, _ *http.Request) {
	luns, err := h.LUNs.List()
	if err != nil {
		web.InternalError(w, "read the LUNs", err)
		return
	}
	web.WriteJSON(w, http.StatusOK, map[string][]LUN{"luns": luns})
}

// create answers POST /luns.
func (h Handler) create(ctx context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[Request](body)
	if err != nil {
		return nil, err
	}
	return web.Answer(h.LUNs.Create(ctx, in))
}

// update answers PATCH /luns/{id}.
func (h Handler) update(ctx context.Context, id string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[Patch](body)
	if err != nil {
		return nil, err
	}
	return web.Answer(h.LUNs.Update(ctx, id, in))
}

// remove answers DELETE /luns/{id} with an empty document.
func (h Handler) remove(ctx context.Context, id string, _ json.RawMessage) (any, error) {
	return web.Answer(struct{}{}, h.LUNs.Delete(ctx, id))
}

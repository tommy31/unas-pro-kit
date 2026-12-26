package hostgroup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Routes of the host groups: the ones of Drive, and the CHAP setting the kit adds.
const (
	Route     = web.APIPrefix + "host-groups"
	CHAPRoute = web.APIPrefix + "ext/host-groups/{id}/chap"
)

// Handler serves the host groups to the Drive UI.
type Handler struct {
	Groups *Service
	// Changes is the gate of the changes; ReadRoutes does not need it.
	Changes web.Changes
}

// ReadRoutes registers the routes that only read.
func (h Handler) ReadRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.list)
	mux.HandleFunc("GET "+CHAPRoute, h.getCHAP)
}

// WriteRoutes registers the routes that change a host group.
func (h Handler) WriteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+Route, h.Changes.Handle(h.create))
	mux.HandleFunc("PATCH "+Route+"/{id}", h.Changes.Handle(h.update))
	mux.HandleFunc("DELETE "+Route+"/{id}", h.Changes.Handle(h.remove))
	mux.HandleFunc("PATCH "+CHAPRoute, h.Changes.Handle(h.setCHAP))
}

// RefuseSecret answers a CHAP change when the service is read-only, without reading its body.
func RefuseSecret(w http.ResponseWriter, _ *http.Request) {
	web.WriteError(w, http.StatusNotImplemented, "ErrNotImplemented", "unas-kitd is read-only: CHAP cannot be changed")
}

// list answers GET /host-groups.
func (h Handler) list(w http.ResponseWriter, _ *http.Request) {
	groups, err := h.Groups.List()
	if err != nil {
		web.InternalError(w, "read the host groups", err)
		return
	}
	web.WriteJSON(w, http.StatusOK, map[string][]HostGroup{"hostGroups": groups})
}

// getCHAP answers GET /ext/host-groups/{id}/chap. The secret is never sent back.
func (h Handler) getCHAP(w http.ResponseWriter, req *http.Request) {
	setting, err := h.Groups.CHAPOf(req.PathValue("id"))
	var refused *web.Refusal
	switch {
	case errors.As(err, &refused):
		web.WriteError(w, refused.Status, refused.Code, refused.Msg)
	case err != nil:
		web.InternalError(w, "read targets", err)
	default:
		web.WriteJSON(w, http.StatusOK, setting)
	}
}

// create answers POST /host-groups.
func (h Handler) create(ctx context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[Request](body)
	if err != nil {
		return nil, err
	}
	return answer(h.Groups.Create(ctx, in))
}

// update answers PATCH /host-groups/{id}.
func (h Handler) update(ctx context.Context, id string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[Patch](body)
	if err != nil {
		return nil, err
	}
	return answer(h.Groups.Update(ctx, id, in))
}

// remove answers DELETE /host-groups/{id} with an empty document.
func (h Handler) remove(ctx context.Context, id string, _ json.RawMessage) (any, error) {
	if err := h.Groups.Delete(ctx, id); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// setCHAP answers PATCH /ext/host-groups/{id}/chap. Its refusal of a broken
// body never repeats it: the body carries the secret.
func (h Handler) setCHAP(ctx context.Context, id string, body json.RawMessage) (any, error) {
	var in CHAPRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, web.BadRequest("body is not a CHAP setting")
	}
	return answer(h.Groups.SetCHAP(ctx, id, in))
}

// answer gives the document of a change to the gate, or its failure alone.
func answer[T any](doc T, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return doc, nil
}

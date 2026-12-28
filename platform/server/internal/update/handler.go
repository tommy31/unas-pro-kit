package update

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Route is where the Updates page asks for an update and reads how far it
// is; RevertRoute where it asks to go back to the release before.
const (
	Route       = web.DrivePrefix + "ext/kit/update"
	RevertRoute = web.DrivePrefix + "ext/kit/revert"
)

// Handler serves the update of the kit to the Updates page.
type Handler struct {
	Requests *Requests
	Changes  web.Changes
}

// ReadRoutes registers the read of the state of the update.
func (h Handler) ReadRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.get)
}

// WriteRoutes registers the request of an update.
func (h Handler) WriteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+Route, h.Changes.Handle(h.ask))
	mux.HandleFunc("POST "+RevertRoute, h.Changes.Handle(h.revert))
}

// get answers GET /ext/kit/update with how far the update is, and the
// release the kit can go back to.
func (h Handler) get(w http.ResponseWriter, _ *http.Request) {
	web.WriteJSON(w, http.StatusOK, struct {
		State
		RevertTo string `json:"revertTo"`
	}{h.Requests.Current(), h.Requests.RevertTo()})
}

// revert answers POST /ext/kit/revert {"version": "v1.2.3"}: it leaves the
// request of a way back to that release, when it is the one before.
func (h Handler) revert(_ context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[struct {
		Version string `json:"version"`
	}](body)
	if err != nil {
		return nil, err
	}
	return web.Answer(h.Requests.Revert(in.Version))
}

// ask answers POST /ext/kit/update {"version": "v1.2.3"}: it leaves the request.
func (h Handler) ask(_ context.Context, _ string, body json.RawMessage) (any, error) {
	in, err := web.DecodeBody[struct {
		Version string `json:"version"`
	}](body)
	if err != nil {
		return nil, err
	}
	return web.Answer(h.Requests.Ask(in.Version))
}

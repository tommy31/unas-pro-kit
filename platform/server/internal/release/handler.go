package release

import (
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Route is where the pages read the release of the kit.
const Route = web.DrivePrefix + "ext/kit/version"

// Handler serves the release of the kit to the pages.
type Handler struct{ Releases *Service }

// Routes registers the route of the handler.
func (h Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.get)
}

// get answers GET /ext/kit/version from what the last look found.
func (h Handler) get(w http.ResponseWriter, _ *http.Request) {
	web.WriteJSON(w, http.StatusOK, h.Releases.Status())
}

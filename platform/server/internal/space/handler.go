package space

import (
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Route is where the pages read the space of the volumes.
const Route = web.DrivePrefix + "ext/space"

// Handler serves the space of the volumes to the pages.
type Handler struct{ Space *Service }

// Routes registers the route of the handler.
func (h Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.get)
}

// get answers GET /ext/space: the volume of the LUNs and, when backups are
// on, the one of the shared drives.
func (h Handler) get(w http.ResponseWriter, _ *http.Request) {
	luns, err := h.Space.Of(h.Space.LunDir)
	if err != nil {
		web.InternalError(w, "read the space of the LUN volume", err)
		return
	}
	answer := map[string]Usage{"luns": luns}
	if h.Space.SharesDir != "" {
		shared, err := h.Space.Of(h.Space.SharesDir)
		if err != nil {
			web.InternalError(w, "read the space of the shared drives", err)
			return
		}
		answer["sharedDrives"] = shared
	}
	web.WriteJSON(w, http.StatusOK, answer)
}

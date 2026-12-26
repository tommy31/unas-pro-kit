package backup

import (
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Handler serves the backup page of Drive.
type Handler struct {
	Backups *Service
	// Changes is the gate of the changes, and the lock the reads take.
	Changes web.Changes
}

// Routes registers the calls of the backup page.
func (h Handler) Routes(mux *http.ServeMux) {
	b := h.Backups
	mux.HandleFunc("GET "+backupSharesRoute, h.locked(b.listShares))
	mux.HandleFunc("GET "+backupFoldersRoute, b.listFolders)
	mux.HandleFunc("GET "+backupTasksRoute, h.locked(b.listTasks))
	mux.HandleFunc("POST "+backupTasksRoute, h.Changes.Handle(b.createTask))
	mux.HandleFunc("PATCH "+backupTaskRoute, h.Changes.Handle(b.updateTask))
	mux.HandleFunc("DELETE "+backupTaskRoute, h.Changes.Handle(b.deleteTask))
	mux.HandleFunc("POST "+backupTaskRoute+"/run", h.Changes.Handle(b.runTask))
	mux.HandleFunc("POST "+backupTaskRoute+"/cancel", h.Changes.Handle(b.cancelTask))
	mux.HandleFunc("GET "+backupCopiesRoute, b.listCopies)
	mux.HandleFunc("POST "+backupCopiesRoute+"/restore", h.Changes.Handle(b.restoreCopy))
	mux.HandleFunc("POST "+backupCopiesRoute+"/restore/cancel", h.Changes.Handle(b.cancelRestore))
	mux.HandleFunc("POST "+backupCopiesRoute+"/delete", h.Changes.Handle(b.deleteCopy))
}

// locked answers a read with the lock of the changes held.
func (h Handler) locked(read func() (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		h.Changes.Lock.Lock()
		defer h.Changes.Lock.Unlock()
		result, err := read()
		if err != nil {
			web.RespondError(w, req, err)
			return
		}
		web.WriteJSON(w, http.StatusOK, result)
	}
}

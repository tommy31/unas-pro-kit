package iscsi

import (
	"net/http"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/backup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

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
	read api
	// lio is the LIO tree, its changes and the lock shared by every change.
	lio    *lio.Store
	now    func() time.Time
	lunDir string
	roles  []string
	volume volume
	// snapshots takes and restores the snapshots, and follows their schedules.
	snapshots *snapshot.Service
	// luns creates, changes and deletes the LUNs.
	luns *lun.Service
	// space is the reserve of free space that snapshots and backups respect.
	space   *space.Service
	notify  notifier
	backups *backup.Service
}

// routes registers the changes the service can apply.
func (wr *writer) routes(mux *http.ServeMux) {
	space.Handler{Space: wr.space}.Routes(mux)
	if wr.backups != nil {
		backup.Handler{Backups: wr.backups, Changes: wr.changes()}.Routes(mux)
	}
}

// changes is the gate every change of the service goes through.
func (wr *writer) changes() web.Changes {
	return web.Changes{Roles: wr.roles, Lock: wr.lio}
}

// authorize accepts a change only from an allowed role with the CSRF token of its session.
func (wr *writer) authorize(req *http.Request) error {
	return web.AuthorizeChange(req, wr.roles)
}

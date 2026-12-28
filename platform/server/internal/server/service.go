package server

import (
	"context"
	"net/http"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/backup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/dashboard"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/drivelog"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/release"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/update"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// service is every subject of the kit, built once and shared by the server
// of Drive, the server of the CSI driver and the background work.
type service struct {
	// lio is the LIO tree and the lock every change takes.
	lio *lio.Store
	// readRoles are the UniFi OS roles that may call the service from Drive.
	readRoles []string
	// writes tells that the service can change LIO, for Drive or for the CSI driver.
	writes bool
	// writeRoles are the roles that may change LIO from Drive. Without one,
	// Drive stays read-only even when the CSI driver writes.
	writeRoles []string
	lunDir     string
	volume     volume

	groups    *hostgroup.Service
	luns      *lun.Service
	snapshots *snapshot.Service
	// space and backups are set only when the service writes.
	space   *space.Service
	backups *backup.Service

	// s3 is the setup of the S3 page.
	s3 s3.Config
	// dashboard serves the dashboard figures when it is set.
	dashboard *dashboard.Service
	// health tells what an update of UniFi OS or of Drive broke, when it is set.
	health *health.Checker
	// alarms sends the notifications to UniFi OS, and takes its callback, when it is set.
	alarms *unifi.Notifier
	// releases tells the release installed and the latest published, when it is set.
	releases *release.Service
	// updates leaves the request of an update and reads how far it is, when the releases are known.
	updates *update.Requests
	// journal tells the System Logs of Drive what changes a LUN or a host group, when it is set.
	journal *drivelog.Recorder
}

// newService builds the subjects on a platform. A service that does not
// write only reads LIO: its subjects have no volume, no reserve and no backup.
// The background work of the backups runs under work.
func newService(work context.Context, c config.Config, p platform) service {
	s := service{
		lio: p.lio, readRoles: config.Roles(c.ReadRoles), s3: s3.Config{Settings: c.S3Settings, Dir: c.S3Dir},
		groups:    &hostgroup.Service{LIO: p.lio, NICs: p.nics},
		luns:      &lun.Service{LIO: p.lio, PoolID: c.PoolID},
		snapshots: &snapshot.Service{LIO: p.lio, Extents: p.extents},
	}
	if !c.Writes() {
		return s
	}
	s.writes, s.writeRoles, s.lunDir, s.volume = true, config.Roles(c.WriteRoles), c.LunDir, p.volume
	s.space = &space.Service{
		Volume: p.volume, Reserve: space.Reserve{WarnPercent: c.SpaceWarn, BlockPercent: c.SpaceBlock},
		Notify: p.notify, LunDir: c.LunDir, SharesDir: c.SharedDrives(),
	}
	s.luns.Dir, s.luns.Volume = c.LunDir, p.volume
	s.snapshots = &snapshot.Service{
		LIO: p.lio, Dir: c.LunDir, Volume: p.volume, Space: s.space, LUNs: s.luns,
		Notify: p.notify, Now: p.now, Extents: p.extents,
	}
	s.luns.Snapshots = s.snapshots
	s.backups = &backup.Service{
		LIO: p.lio, Dir: c.LunDir, SharesDir: c.SharedDrives(), Volume: p.volume, Space: s.space,
		Snapshots: s.snapshots, LUNs: s.luns, Notify: p.notify, Now: p.now, Work: work, Copy: backup.SparseCopy,
	}
	return s
}

// changes is the gate every change of Drive goes through.
func (s service) changes() web.Changes {
	c := web.Changes{Roles: s.writeRoles, Lock: s.lio}
	if s.journal != nil {
		c.Watch = func(req *http.Request) func() {
			return s.journal.Watch(drivelog.Actor{UserID: req.Header.Get("X-UserId")})
		}
	}
	return c
}

// routes registers what Drive may call: the reads always, the changes when
// a role may write, and a refusal for every other call.
func (s service) routes(mux *http.ServeMux) {
	groups := hostgroup.Handler{Groups: s.groups, Changes: s.changes()}
	luns := lun.Handler{LUNs: s.luns, Changes: s.changes()}
	snapshots := snapshot.Handler{Snapshots: s.snapshots, Changes: s.changes()}
	groups.ReadRoutes(mux)
	luns.ReadRoutes(mux)
	snapshots.ReadRoutes(mux)
	if s.dashboard != nil {
		dashboard.Handler{Dashboard: s.dashboard}.Routes(mux)
	}
	if s.health != nil {
		mux.HandleFunc("GET "+health.Route, s.health.Get)
	}
	if s.releases != nil {
		release.Handler{Releases: s.releases}.Routes(mux)
	}
	if s.updates != nil {
		updates := update.Handler{Requests: s.updates, Changes: s.changes()}
		updates.ReadRoutes(mux)
		if len(s.writeRoles) > 0 {
			updates.WriteRoutes(mux)
		}
	}
	if len(s.writeRoles) > 0 {
		groups.WriteRoutes(mux)
		luns.WriteRoutes(mux)
		snapshots.WriteRoutes(mux)
		space.Handler{Space: s.space}.Routes(mux)
		backup.Handler{Backups: s.backups, Changes: s.changes()}.Routes(mux)
	} else {
		mux.HandleFunc("PATCH "+hostgroup.CHAPRoute, hostgroup.RefuseSecret)
	}
	page := s3.API{Cfg: s.s3}
	if s.writes {
		page.Roles = s.writeRoles
		page.Authorize = func(req *http.Request) error { return web.AuthorizeChange(req, s.writeRoles) }
	}
	page.Routes(mux)
	mux.HandleFunc(web.DrivePrefix, web.NotImplemented)
}

// handler is what the server of Drive serves: the routes, for a user with
// a reader role. The Alarm Manager calls back on the loopback, outside the
// path the UniFi OS proxy serves, with the token the kit gave it: it has no user.
func (s service) handler() http.Handler {
	mux := http.NewServeMux()
	s.routes(mux)
	handler := web.RequireUser(web.RequireRole(s.readRoles, mux))
	if s.alarms == nil {
		return handler
	}
	outer := http.NewServeMux()
	outer.HandleFunc(unifi.NotifyPath, s.alarms.Notify)
	outer.Handle("/", handler)
	return outer
}

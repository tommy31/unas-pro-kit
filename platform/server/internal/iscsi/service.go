// Package iscsi is the service itself: the LUNs, the host groups and their
// CHAP, the snapshots and their schedules, the backup tasks, the reserve of
// free space and the volume API of the Kubernetes CSI driver. It reads and
// changes LIO through the package lio, and Run wires the other packages to
// the two HTTP servers.
package iscsi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/backup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/csi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lun"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// service is what the HTTP server of Drive serves.
type service struct {
	// read answers the lists of Drive from LIO.
	read api
	// wr applies the changes when it is set; without it the service is read-only.
	wr *writer
	// readRoles are the UniFi OS roles that may call the service from Drive.
	readRoles []string
	// s3 is the setup of the S3 page.
	s3 s3.Config
	// metrics serves the dashboard figures when it is set.
	metrics *metrics
	// health tells what an update of UniFi OS or of Drive broke, when it is set.
	health *health.Checker
	// alarms sends the notifications to UniFi OS, and takes its callback, when it is set.
	alarms *unifi.Notifier
}

// newServer builds the HTTP server: the two lists are read from LIO, the
// changes of the writer are applied when it is set, and every other call is refused.
func newServer(addr string, s service) *http.Server {
	a, wr := s.read, s.wr
	mux := http.NewServeMux()
	groups := hostgroup.Handler{Groups: &hostgroup.Service{LIO: lio.NewStore(a.lio, nil), NICs: a.nics}}
	if wr != nil {
		groups.Groups.LIO, groups.Changes = wr.lio, wr.changes()
	}
	groups.ReadRoutes(mux)
	luns := lun.Handler{LUNs: &lun.Service{LIO: groups.Groups.LIO, PoolID: a.poolID}}
	if wr != nil {
		luns.LUNs, luns.Changes = wr.luns, wr.changes()
	}
	luns.ReadRoutes(mux)
	snapshots := snapshot.Handler{Snapshots: &snapshot.Service{LIO: groups.Groups.LIO, Extents: a.extents}}
	if wr != nil {
		snapshots.Snapshots, snapshots.Changes = wr.snapshots, wr.changes()
	}
	snapshots.ReadRoutes(mux)
	if s.metrics != nil {
		mux.HandleFunc("GET "+metricsRoute, s.metrics.get)
	}
	if s.health != nil {
		mux.HandleFunc("GET "+health.Route, s.health.Get)
	}
	if wr != nil && len(wr.roles) > 0 {
		groups.WriteRoutes(mux)
		luns.WriteRoutes(mux)
		snapshots.WriteRoutes(mux)
		wr.routes(mux)
	} else {
		mux.HandleFunc("PATCH "+hostgroup.CHAPRoute, hostgroup.RefuseSecret)
	}
	page := s3.API{Cfg: s.s3}
	if wr != nil {
		page.Roles, page.Authorize = wr.roles, wr.authorize
	}
	page.Routes(mux)
	mux.HandleFunc(web.APIPrefix, web.NotImplemented)
	// The Alarm Manager calls back on the loopback, outside the path the
	// UniFi OS proxy serves, with the token the kit gave it: it has no user.
	var handler http.Handler = web.RequireUser(web.RequireRole(s.readRoles, mux))
	if s.alarms != nil {
		outer := http.NewServeMux()
		outer.HandleFunc(unifi.NotifyPath, s.alarms.Notify)
		outer.Handle("/", handler)
		handler = outer
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Run serves until ctx is cancelled, then shuts down within five seconds.
func Run(ctx context.Context, s config.Config) error {
	if err := s.Validate(); err != nil {
		return err
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	svc, err := newService(work, s)
	if err != nil {
		return err
	}
	servers, err := newServers(s, svc)
	if err != nil {
		return err
	}
	var tasks sync.WaitGroup
	svc.start(work, &tasks)
	slog.Info("listening", "addr", s.Addr, "configfs", s.ConfigFS, "writeRoles", s.WriteRoles, "csiAddr", s.CSIAddr)
	err = serve(ctx, servers)
	// A scheduled snapshot in progress ends before the service does, and a
	// backup in progress is cancelled and removes its incomplete copy.
	stop()
	tasks.Wait()
	if svc.alarms != nil {
		svc.alarms.Pending.Wait()
	}
	return err
}

// newService builds what the servers serve. The background work of the writer
// runs under work, which ends when the service stops.
func newService(work context.Context, s config.Config) (service, error) {
	read := api{lio: lio.Reader{Root: s.ConfigFS}, poolID: s.PoolID, nics: hostgroup.SystemNICs, extents: storage.FileExtents}
	svc := service{read: read, readRoles: config.Roles(s.ReadRoles), s3: s3.Config{Settings: s.S3Settings, Dir: s.S3Dir}, metrics: newMetrics(read.lio, s.Throughput)}
	if s.KitDir != "" {
		svc.health = health.OfNAS(s.KitDir, s.ConfigFS, s.LunDir)
		svc.health.NoteChanges()
	}
	if !s.Writes() {
		return svc, nil
	}
	wr := &writer{
		read: read, lio: lio.NewStore(read.lio, lio.Helper{Python: config.PythonPath, Script: s.Helper}), now: time.Now,
		lunDir: s.LunDir, roles: config.Roles(s.WriteRoles), volume: storage.Btrfs{}, notify: silent{},
		space: &space.Service{Volume: storage.Btrfs{}, Reserve: space.Reserve{WarnPercent: s.SpaceWarn, BlockPercent: s.SpaceBlock}, Notify: silent{}, LunDir: s.LunDir},
	}
	wr.luns = &lun.Service{LIO: wr.lio, PoolID: s.PoolID, Dir: s.LunDir, Volume: wr.volume}
	wr.snapshots = &snapshot.Service{LIO: wr.lio, Dir: s.LunDir, Volume: wr.volume, Space: wr.space, LUNs: wr.luns, Notify: silent{}, Now: time.Now, Extents: read.extents}
	wr.luns.Snapshots = wr.snapshots
	wr.backups = &backup.Service{
		LIO: wr.lio, Dir: s.LunDir, SharesDir: s.SharedDrives(), Volume: wr.volume, Space: wr.space, Snapshots: wr.snapshots, LUNs: wr.luns,
		Notify: silent{}, Now: time.Now, Work: work, Copy: backup.SparseCopy,
	}
	wr.space.SharesDir = s.SharedDrives()
	if s.AlarmAgent != "" {
		alarms, err := unifi.NewNotifier(s.AlarmAgent, s.UnifiCore, s.Addr, filepath.Join(s.LunDir, snapshot.Dir, unifi.MarkerFile))
		if err != nil {
			return service{}, err
		}
		wr.notify, wr.space.Notify, wr.snapshots.Notify, wr.backups.Notify, svc.alarms = alarms, alarms, alarms, alarms, alarms
	}
	svc.wr = wr
	return svc, nil
}

// newServers returns the server of Drive and, when it is asked for, the one of the CSI driver.
func newServers(s config.Config, svc service) ([]*http.Server, error) {
	servers := []*http.Server{newServer(s.Addr, svc)}
	if s.CSIAddr == "" {
		return servers, nil
	}
	token, err := csi.LoadToken(s.CSIToken)
	if err != nil {
		return nil, err
	}
	return append(servers, csi.NewServer(s.CSIAddr, csi.API{
		LIO: svc.wr.lio, Dir: s.LunDir, Volume: svc.wr.volume, Snapshots: svc.wr.snapshots, LUNs: svc.wr.luns,
		Base: s.CSIIQNBase, Token: token,
	})), nil
}

// start runs the background work until ctx is cancelled: the figures of the
// dashboard, the health told once, the alarms declared, and the snapshots
// and backups that are due. tasks ends when what must finish cleanly has.
func (s service) start(ctx context.Context, tasks *sync.WaitGroup) {
	tasks.Go(func() { s.metrics.run(ctx, sampleEvery, spaceEvery) })
	wr := s.wr
	if s.health != nil {
		tell := func(string) {}
		if s.alarms != nil {
			tell = func(found string) { s.alarms.Raise(unifi.KitBroken, found) }
		}
		go s.health.TellAfter(ctx, health.Grace, tell)
	}
	if wr == nil {
		return
	}
	if s.alarms != nil {
		go s.alarms.Run(ctx)
	}
	tasks.Go(func() { afterEach(ctx, snapshot.ScheduleTick, "scheduled snapshots", wr.snapshots.TakeDue) })
	tasks.Go(func() {
		afterEach(ctx, snapshot.ScheduleTick, "scheduled backups", wr.backups.StartDue)
		wr.backups.Wait()
	})
}

// serve runs the servers until ctx is cancelled or one of them fails, then
// shuts them all down within five seconds.
func serve(ctx context.Context, servers []*http.Server) error {
	group, running := errgroup.WithContext(ctx)
	for _, srv := range servers {
		group.Go(func() error {
			if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serve: %w", err)
			}
			return nil
		})
	}
	group.Go(func() error {
		<-running.Done()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var failed error
		for _, srv := range servers {
			if err := srv.Shutdown(stop); err != nil && failed == nil {
				failed = fmt.Errorf("shutdown: %w", err)
			}
		}
		return failed
	})
	return group.Wait()
}

// afterEach runs work after each period until ctx is cancelled, and not at
// once: what it does needs the rest of the service started. A failure that
// repeats is logged once.
func afterEach(ctx context.Context, period time.Duration, what string, work func() error) {
	select {
	case <-ctx.Done():
	case <-time.After(period):
		every(ctx, period, what, work)
	}
}

// every runs work now, then at each period until ctx is cancelled. A
// failure that repeats is logged once.
func every(ctx context.Context, period time.Duration, what string, work func() error) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	logged := ""
	for {
		if err := work(); err == nil {
			logged = ""
		} else if ctx.Err() == nil && err.Error() != logged {
			logged = err.Error()
			slog.Error("background work failed", "work", what, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

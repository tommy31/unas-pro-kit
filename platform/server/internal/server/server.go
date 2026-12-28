// Package server assembles the kit: it builds every subject from the
// settings, serves them to Drive and to the Kubernetes CSI driver over two
// HTTP servers, and runs their background work until the service stops.
package server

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

	"github.com/tommy31/unas-pro-kit/platform/server/internal/config"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/csi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/dashboard"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/drivelog"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/health"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/periodic"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/release"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/update"
)

// newServer returns an HTTP server of the kit on addr, with its timeouts.
func newServer(addr string, handler http.Handler) *http.Server {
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
func Run(ctx context.Context, c config.Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	svc, err := assemble(work, c)
	if err != nil {
		return err
	}
	servers, err := newServers(c, svc)
	if err != nil {
		return err
	}
	var tasks sync.WaitGroup
	svc.start(work, &tasks)
	slog.Info("listening", "addr", c.Addr, "configfs", c.ConfigFS, "writeRoles", c.WriteRoles, "csiAddr", c.CSIAddr)
	err = serve(ctx, servers)
	// A scheduled snapshot in progress ends before the service does, and a
	// backup in progress is cancelled and removes its incomplete copy.
	stop()
	tasks.Wait()
	if svc.alarms != nil {
		svc.alarms.Pending.Wait()
	}
	if svc.journal != nil {
		svc.journal.Pending.Wait()
	}
	return err
}

// assemble builds the service of these settings on the NAS itself. The
// alarms of UniFi OS replace the silent notifier when the settings name
// its Alarm Manager.
func assemble(work context.Context, c config.Config) (service, error) {
	reader := lio.Reader{Root: c.ConfigFS}
	p := platform{
		lio: lio.NewStore(reader, nil), volume: storage.Btrfs{}, notify: silent{},
		now: time.Now, nics: hostgroup.SystemNICs, extents: storage.FileExtents,
	}
	var alarms *unifi.Notifier
	if c.Writes() {
		p.lio = lio.NewStore(reader, lio.Helper{Python: config.PythonPath, Script: c.Helper})
	}
	if c.Writes() && c.AlarmAgent != "" {
		var err error
		alarms, err = unifi.NewNotifier(c.AlarmAgent, c.UnifiCore, c.Addr, filepath.Join(c.LunDir, snapshot.Dir, unifi.MarkerFile))
		if err != nil {
			return service{}, err
		}
		p.notify = alarms
	}
	s := newService(work, c, p)
	s.alarms, s.dashboard = alarms, dashboard.New(reader, c.Throughput)
	if c.Writes() && c.Psql != "" {
		s.journal = journalOf(c, p.lio)
	}
	if c.KitDir != "" {
		s.health = health.OfNAS(c.KitDir, c.ConfigFS, c.LunDir)
		s.health.NoteChanges()
		if s.journal != nil {
			s.health.SystemLogs = s.journal.Refused
		}
	}
	if c.Releases != "" {
		s.releases = release.New(c.Version, c.Releases)
		s.updates = &update.Requests{Releases: s.releases, RequestFile: update.RequestFile, StateFile: update.StateFile, Now: time.Now, Dir: c.KitDir}
	}
	return s, nil
}

// csiDriver is the author of the changes the Kubernetes CSI driver asks for.
const csiDriver = "Kubernetes CSI driver"

// journalOf returns what tells the System Logs of Drive the changes of
// LIO, with the database and the internal APIs of the NAS.
func journalOf(c config.Config, store *lio.Store) *drivelog.Recorder {
	unifiOS, db := drivelog.UniFi{Core: c.UnifiCore, Drive: c.DriveAPI}, drivelog.Postgres{Bin: c.Psql}
	return &drivelog.Recorder{
		LIO: store, Author: unifiOS.FullName, Known: unifiOS.Known, Write: db.Write, Now: time.Now,
		Pool: func(ctx context.Context) (string, error) { return db.PoolName(ctx, c.PoolID) },
	}
}

// newServers returns the server of Drive and, when it is asked for, the one of the CSI driver.
func newServers(c config.Config, s service) ([]*http.Server, error) {
	servers := []*http.Server{newServer(c.Addr, s.handler())}
	if c.CSIAddr == "" {
		return servers, nil
	}
	token, err := csi.LoadToken(c.CSIToken)
	if err != nil {
		return nil, err
	}
	api := csi.API{
		LIO: s.lio, Dir: c.LunDir, Volume: s.volume, Snapshots: s.snapshots, LUNs: s.luns,
		Base: c.CSIIQNBase, Token: token,
	}
	if s.journal != nil {
		api.Watch = func() func() { return s.journal.Watch(drivelog.Actor{Program: csiDriver}) }
	}
	return append(servers, csi.NewServer(c.CSIAddr, api)), nil
}

// start runs the background work until ctx is cancelled: the figures of the
// dashboard, the health told once, the alarms declared, and the snapshots
// and backups that are due when the service writes. tasks ends when what must finish cleanly has.
func (s service) start(ctx context.Context, tasks *sync.WaitGroup) {
	tasks.Go(func() { s.dashboard.Run(ctx, dashboard.SampleEvery, dashboard.SpaceEvery) })
	if s.health != nil {
		tell := func(string) {}
		if s.alarms != nil {
			tell = func(found string) { s.alarms.Raise(unifi.KitBroken, found) }
		}
		go s.health.TellAfter(ctx, health.Grace, tell)
	}
	if s.releases != nil {
		go periodic.Every(ctx, release.CheckEvery, "look for a release of the kit", func() error { return s.releases.Check(ctx) })
	}
	if !s.writes {
		return
	}
	if s.alarms != nil {
		go s.alarms.Run(ctx)
	}
	tasks.Go(func() { periodic.AfterEach(ctx, snapshot.ScheduleTick, "scheduled snapshots", s.snapshots.TakeDue) })
	tasks.Go(func() {
		periodic.AfterEach(ctx, snapshot.ScheduleTick, "scheduled backups", s.backups.StartDue)
		s.backups.Wait()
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

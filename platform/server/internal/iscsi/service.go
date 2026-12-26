// Package iscsi is the service itself: the LUNs, the host groups and their
// CHAP, the snapshots and their schedules, the backup tasks, the reserve of
// free space and the volume API of the Kubernetes CSI driver. It reads and
// changes LIO through the package lio, and Run wires the other packages to
// the two HTTP servers.
package iscsi

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"time"
	"unas-kitd/internal/health"
	"unas-kitd/internal/lio"
	"unas-kitd/internal/s3"
	"unas-kitd/internal/storage"
	"unas-kitd/internal/unifi"
	"unas-kitd/internal/web"
)

// newServer builds the HTTP server: the two lists are read from LIO, the
// changes of wr are applied when it is set, and every other call is refused.
func newServer(addr string, a api, wr *writer) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+web.APIPrefix+"luns", a.listLUNs)
	mux.HandleFunc("GET "+web.APIPrefix+"host-groups", a.listHostGroups)
	mux.HandleFunc("GET "+chapRoute, a.getCHAP)
	mux.HandleFunc("GET "+snapshotsRoute, a.getSnapshots)
	mux.HandleFunc("GET "+usageRoute, slow(a.getSnapshotUsage))
	if a.metrics != nil {
		mux.HandleFunc("GET "+metricsRoute, a.metrics.get)
	}
	if a.health != nil {
		mux.HandleFunc("GET "+health.Route, a.health.Get)
	}
	if wr != nil && len(wr.roles) > 0 {
		wr.routes(mux)
	} else {
		mux.HandleFunc("PATCH "+chapRoute, refuseSecret)
	}
	page := s3.API{Cfg: a.s3}
	if wr != nil {
		page.Roles, page.Authorize = wr.roles, wr.authorize
	}
	page.Routes(mux)
	mux.HandleFunc(web.APIPrefix, web.NotImplemented)
	// The Alarm Manager calls back on the loopback, outside the path the
	// UniFi OS proxy serves, with the token the kit gave it: it has no user.
	var handler http.Handler = web.RequireUser(web.RequireRole(a.readRoles, mux))
	if wr != nil && wr.alarms != nil {
		outer := http.NewServeMux()
		outer.HandleFunc(unifi.NotifyPath, wr.alarms.Notify)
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
func Run(ctx context.Context, s Config) error {
	if err := s.validate(); err != nil {
		return err
	}
	read := api{lio: lio.Reader{Root: s.ConfigFS}, poolID: s.PoolID, nics: systemNICs, extents: storage.FileExtents, readRoles: roleList(s.ReadRoles)}
	read.s3 = s3.Config{Settings: s.S3Settings, Dir: s.S3Dir}
	read.metrics = newMetrics(read.lio, s.Throughput)
	if s.KitDir != "" {
		read.health = s.Health()
		read.health.NoteChanges()
	}
	var wr *writer
	if s.WriteRoles != "" || s.CSIAddr != "" {
		wr = &writer{
			read: read, lio: lio.Helper{Python: pythonPath, Script: s.Helper}, now: time.Now,
			lunDir: s.LunDir, roles: roleList(s.WriteRoles), checkDir: storage.CheckLUNDir, clone: storage.ReflinkCopy, overwrite: storage.ReflinkOver, free: storage.FreeBytes,
			capacity: storage.TotalBytes, reserve: spaceReserve{warnPercent: s.SpaceWarn, blockPercent: s.SpaceBlock},
		}
	}
	work, stopWork := context.WithCancel(ctx)
	scheduler, sampler, copier := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if wr != nil {
		wr.backups = &backups{wr: wr, sharesDir: s.sharedDrives(), ctx: work, copy: sparseCopy}
	}
	if wr != nil && s.AlarmAgent != "" {
		alarms, err := unifi.NewNotifier(s.AlarmAgent, s.UnifiCore, s.Addr, filepath.Join(s.LunDir, snapshotDir, unifi.MarkerFile))
		if err != nil {
			stopWork()
			return err
		}
		wr.alarms = alarms
		go alarms.Run(work)
		defer alarms.Pending.Wait()
	}
	go func() {
		defer close(scheduler)
		if wr != nil {
			afterEach(work, scheduleTick, "scheduled snapshots", wr.takeDue)
		}
	}()
	go func() {
		defer close(copier)
		if wr != nil && wr.backups != nil {
			afterEach(work, scheduleTick, "scheduled backups", wr.backups.startDue)
			wr.backups.jobs.Wait()
		}
	}()
	if read.health != nil {
		var alarms *unifi.Notifier
		if wr != nil {
			alarms = wr.alarms
		}
		go read.health.TellAfter(work, health.Grace, alarms)
	}
	go func() {
		defer close(sampler)
		read.metrics.run(work, sampleEvery, spaceEvery)
	}()
	// A scheduled snapshot in progress ends before the service does, and a
	// backup in progress is cancelled and removes its incomplete copy.
	defer func() {
		stopWork()
		<-scheduler
		<-sampler
		<-copier
	}()
	servers := []*http.Server{newServer(s.Addr, read, wr)}
	if s.CSIAddr != "" {
		token, err := loadToken(s.CSIToken)
		if err != nil {
			return err
		}
		servers = append(servers, newCSIServer(s.CSIAddr, csiAPI{wr: wr, base: s.CSIIQNBase, token: token}))
	}
	log.Printf("INFO listening on %s, reading %s, write roles %q, CSI API on %q", s.Addr, s.ConfigFS, s.WriteRoles, s.CSIAddr)
	return serve(ctx, servers)
}

// serve runs the servers until ctx is cancelled or one of them fails, then
// shuts them all down within five seconds.
func serve(ctx context.Context, servers []*http.Server) error {
	failed := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { failed <- srv.ListenAndServe() }()
	}
	var result error
	select {
	case err := <-failed:
		result = fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(stop); err != nil && result == nil {
			result = fmt.Errorf("shutdown: %w", err)
		}
	}
	return result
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
			log.Printf("ERROR %s: %v", what, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

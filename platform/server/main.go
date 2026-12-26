// Command unas-kitd answers the iSCSI calls of the UniFi Drive web UI.
//
// It lists the LUNs and host groups from the live LIO configuration, applies
// the changes of the allowed roles, and refuses every other call with 501.
// Under ext/ it serves what Drive does not have: a script
// that adds panels to the Drive screens (CHAP of a host group, snapshots of a
// LUN) and the API of these panels. It also takes the snapshots that the
// schedule of a LUN asks for.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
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

// run serves until ctx is cancelled, then shuts down within five seconds.
func run(ctx context.Context, s settings) error {
	if err := s.validate(); err != nil {
		return err
	}
	read := api{lio: lio.Reader{Root: s.configfs}, poolID: s.poolID, nics: systemNICs, extents: storage.FileExtents, readRoles: roleList(s.readRoles)}
	read.s3 = s3.Config{Settings: s.s3Settings, Dir: s.s3Dir}
	read.metrics = newMetrics(read.lio, s.throughput)
	if s.kitDir != "" {
		read.health = s.health()
		read.health.NoteChanges()
	}
	var wr *writer
	if s.writeRoles != "" || s.csiAddr != "" {
		wr = &writer{
			read: read, lio: lio.Helper{Python: pythonPath, Script: s.helper}, now: time.Now,
			lunDir: s.lunDir, roles: roleList(s.writeRoles), checkDir: storage.CheckLUNDir, clone: storage.ReflinkCopy, overwrite: storage.ReflinkOver, free: storage.FreeBytes,
			capacity: storage.TotalBytes, reserve: spaceReserve{warnPercent: s.spaceWarn, blockPercent: s.spaceBlock},
		}
	}
	work, stopWork := context.WithCancel(ctx)
	scheduler, sampler, copier := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if wr != nil {
		wr.backups = &backups{wr: wr, sharesDir: s.sharedDrives(), ctx: work, copy: sparseCopy}
	}
	if wr != nil && s.alarmAgent != "" {
		alarms, err := unifi.NewNotifier(s.alarmAgent, s.unifiCore, s.addr, filepath.Join(s.lunDir, snapshotDir, unifi.MarkerFile))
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
	servers := []*http.Server{newServer(s.addr, read, wr)}
	if s.csiAddr != "" {
		token, err := loadToken(s.csiToken)
		if err != nil {
			return err
		}
		servers = append(servers, newCSIServer(s.csiAddr, csiAPI{wr: wr, base: s.csiIQNBase, token: token}))
	}
	log.Printf("INFO listening on %s, reading %s, write roles %q, CSI API on %q", s.addr, s.configfs, s.writeRoles, s.csiAddr)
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

// main parses the flags and runs the service until SIGINT or SIGTERM.
func main() {
	var s settings
	flag.StringVar(&s.addr, "listen", "127.0.0.1:16090", "loopback address to listen on")
	flag.StringVar(&s.configfs, "configfs", "/sys/kernel/config/target", "LIO configuration tree to read")
	flag.StringVar(&s.poolID, "pool-id", "", "identifier of the Drive storage pool that holds the LUN images")
	flag.StringVar(&s.writeRoles, "write-roles", "", "comma-separated UniFi OS roles allowed to change LIO; empty keeps the service read-only")
	flag.StringVar(&s.readRoles, "read-roles", "owner", "comma-separated UniFi OS roles allowed to call the service from Drive")
	flag.StringVar(&s.lunDir, "lun-dir", "/mnt/iscsi", "mounted directory that holds the LUN images")
	flag.StringVar(&s.helper, "helper", "/persistent/unas-kit/ui/lio_apply.py", "rtslib script that applies the changes")
	flag.StringVar(&s.csiAddr, "csi-listen", "", "loopback address of the API of the Kubernetes CSI driver; empty disables it")
	flag.StringVar(&s.csiToken, "csi-token-file", "", "private file that holds the token of the CSI driver")
	flag.StringVar(&s.csiIQNBase, "csi-iqn-base", "iqn.2026-12.lan.unas", "IQN prefix of the targets of the Kubernetes volumes")
	flag.StringVar(&s.s3Settings, "s3-settings", "/persistent/unas-kit/settings.env", "settings file that names the shared drive, the port and the hosts of the S3 server")
	flag.StringVar(&s.s3Dir, "s3-dir", "/persistent/unas-kit/s3", "directory where s3-install.sh keeps the certificate and the key pairs of the S3 server")
	flag.StringVar(&s.sharesDir, "shares-dir", "", "directory that holds the Drive shared drives, where the backup tasks copy the LUNs; empty names the one of the pool of -pool-id")
	flag.StringVar(&s.throughput, "throughput-file", "", "file that keeps the iSCSI throughput of the last week across a restart; empty keeps it in memory only")
	flag.IntVar(&s.spaceWarn, "space-warn-percent", 15, "free space of a volume, in percent, under which the pages warn")
	flag.IntVar(&s.spaceBlock, "space-block-percent", 10, "free space of a volume, in percent, under which snapshots and backups are refused; 0 refuses nothing")
	flag.StringVar(&s.alarmAgent, "alarm-manager", "http://127.0.0.1:11010", "internal API of the Alarm Manager of UniFi OS, told when a backup or a snapshot fails or the volume fills up; empty tells nothing")
	flag.StringVar(&s.unifiCore, "unifi-core", "http://127.0.0.1:11081", "internal API of UniFi OS that sends the push of an alarm")
	flag.StringVar(&s.kitDir, "kit-dir", "/persistent/unas-kit", "directory of the kit on the NAS, whose modules, saved targets and versions the health check reads; empty skips the check")
	check := flag.Bool("check", false, "print what an update of UniFi OS or of Drive broke, then exit: 1 when something is broken")
	images := flag.Bool("check-images", false, "exit with 1 when a saved LUN has no image: run before the targets are restored, because LIO creates a missing image empty")
	flag.Parse()
	if *images {
		missing, err := health.MissingImages(health.NASPaths(s.kitDir).Saved)
		if err != nil {
			log.Fatalf("ERROR saved targets: %v", err)
		}
		if len(missing) > 0 {
			log.Fatalf("ERROR the targets are not restored: %d LUN images are missing (%s). LIO would create them empty and a host would get an empty disk. Check the volume of the LUNs, then see Recovery in docs/installation.md", len(missing), strings.Join(missing, ", "))
		}
		return
	}
	if *check {
		checks := s.health().Report()
		for _, c := range checks {
			fmt.Printf("%-8s %-15s %s\n", c.State, c.ID, c.Detail)
			if c.Remedy != "" {
				fmt.Printf("         %-15s -> %s\n", "", c.Remedy)
			}
		}
		if health.Worst(checks) == health.Broken {
			os.Exit(1)
		}
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, s); err != nil {
		log.Fatalf("ERROR %v", err)
	}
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

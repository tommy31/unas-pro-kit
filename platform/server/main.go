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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	apiPrefix    = "/api/v2/iscsi/"
	maxBodyBytes = 64 << 10
)

// requireUser refuses calls that did not pass the UniFi OS session check of nginx.
func requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-UserId") == "" {
			writeError(w, http.StatusForbidden, "ErrForbidden", "no authenticated user: call through the UniFi OS proxy")
			return
		}
		next.ServeHTTP(w, req)
	})
}

// requireRole refuses calls from a UniFi OS role that may not use the service:
// the LUNs, the hosts and the figures are not for every user of Drive.
func requireRole(roles []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if role := req.Header.Get("X-UserRole"); !contains(roles, role) {
			log.Printf("INFO refused %s %.80q: role %.40q may not read", req.Method, req.URL.Path, role)
			writeError(w, http.StatusForbidden, "ErrForbidden", fmt.Sprintf("role %.40q may not use the iSCSI and S3 screens", role))
			return
		}
		next.ServeHTTP(w, req)
	})
}

// notImplemented answers a call the service does not know with 501, in the
// error format of Drive. The journal keeps its method and path, never its body.
func notImplemented(w http.ResponseWriter, req *http.Request) {
	if !allowedMethod(req.Method) {
		writeError(w, http.StatusMethodNotAllowed, "ErrMethodNotAllowed", "method not allowed")
		return
	}
	log.Printf("INFO unknown call %s %.200q", req.Method, req.URL.Path)
	writeError(w, http.StatusNotImplemented, "ErrNotImplemented", "unas-kitd does not support this call")
}

// allowedMethod reports whether the Drive UI uses this method on the iSCSI API.
func allowedMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// readJSONBody returns the request body, which must be empty or valid JSON of
// at most maxBodyBytes. On failure it returns the HTTP status to answer.
func readJSONBody(w http.ResponseWriter, req *http.Request) (json.RawMessage, int, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("body larger than %d bytes", maxBodyBytes)
	}
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read body: %w", err)
	}
	if len(body) == 0 {
		return nil, http.StatusOK, nil
	}
	if !json.Valid(body) {
		return nil, http.StatusBadRequest, errors.New("body is not valid JSON")
	}
	return body, http.StatusOK, nil
}

// writeError answers with the error envelope the Drive UI already reads.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := map[string]map[string]string{"err": {"msg": msg, "code": code}}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("ERROR write response: %v", err)
	}
}

// loopbackAddr rejects any listen address that is not a loopback IP: the
// service trusts the X-UserId header, which only the local nginx may set.
func loopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen address %q is not a loopback IP", addr)
	}
	return nil
}

// settings are the command-line options of the service.
type settings struct {
	addr       string
	configfs   string
	poolID     string
	writeRoles string
	readRoles  string
	lunDir     string
	helper     string
	csiAddr    string
	csiToken   string
	csiIQNBase string
	s3Settings string
	s3Dir      string
	throughput string
	sharesDir  string
	spaceWarn  int
	spaceBlock int
	alarmAgent string
	unifiCore  string
	kitDir     string
}

// sharedDrives returns the directory that holds the Drive shared drives:
// the one the options name, else the one Drive keeps in the pool.
func (s settings) sharedDrives() string {
	if s.sharesDir != "" {
		return s.sharesDir
	}
	return filepath.Join("/volume", s.poolID, ".srv", ".unifi-drive")
}

// health returns the check of a kit installed in the directory of the settings.
func (s settings) health() *health {
	return &health{paths: nasPaths(s.kitDir), configfs: s.configfs, lunDir: s.lunDir, checkDir: checkLUNDir}
}

// pythonPath is the interpreter of the rtslib helper on the NAS.
const pythonPath = "/usr/bin/python3"

var poolIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// validate rejects the settings the service cannot run with.
func (s settings) validate() error {
	if err := loopbackAddr(s.addr); err != nil {
		return err
	}
	if err := (spaceReserve{warnPercent: s.spaceWarn, blockPercent: s.spaceBlock}).validate(); err != nil {
		return err
	}
	if !poolIDPattern.MatchString(s.poolID) {
		return fmt.Errorf("-pool-id %q is not a UUID", s.poolID)
	}
	info, err := os.Stat(s.configfs)
	if err != nil {
		return fmt.Errorf("-configfs: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("-configfs %s is not a directory", s.configfs)
	}
	readers := roleList(s.readRoles)
	if len(readers) == 0 {
		return errors.New("-read-roles is required: without a role, nobody reads the service from Drive")
	}
	for _, role := range roleList(s.writeRoles) {
		if !contains(readers, role) {
			return fmt.Errorf("-write-roles names %q, which -read-roles does not: a role that changes must read", role)
		}
	}
	if s.writeRoles == "" && s.csiAddr == "" {
		return nil
	}
	if info, err := os.Stat(s.lunDir); err != nil || !info.IsDir() {
		return fmt.Errorf("-lun-dir %q is not a directory", s.lunDir)
	}
	if info, err := os.Stat(s.helper); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("-helper %q is not a file", s.helper)
	}
	if s.csiAddr == "" {
		return nil
	}
	if !iqnBasePattern.MatchString(s.csiIQNBase) {
		return fmt.Errorf("-csi-iqn-base %q must look like iqn.2026-12.lan.unas", s.csiIQNBase)
	}
	return loopbackAddr(s.csiAddr)
}

// roleList returns the roles an option names, none when it is empty.
func roleList(option string) []string {
	if option == "" {
		return nil
	}
	return strings.Split(option, ",")
}

// newServer builds the HTTP server: the two lists are read from LIO, the
// changes of wr are applied when it is set, and every other call is refused.
func newServer(addr string, a api, wr *writer) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+apiPrefix+"luns", a.listLUNs)
	mux.HandleFunc("GET "+apiPrefix+"host-groups", a.listHostGroups)
	mux.HandleFunc("GET "+chapRoute, a.getCHAP)
	mux.HandleFunc("GET "+snapshotsRoute, a.getSnapshots)
	mux.HandleFunc("GET "+usageRoute, slow(a.getSnapshotUsage))
	if a.metrics != nil {
		mux.HandleFunc("GET "+metricsRoute, a.metrics.get)
	}
	if a.health != nil {
		mux.HandleFunc("GET "+healthRoute, a.health.get)
	}
	if wr != nil && len(wr.roles) > 0 {
		wr.routes(mux)
	} else {
		mux.HandleFunc("PATCH "+chapRoute, refuseSecret)
	}
	s3API{cfg: a.s3, wr: wr}.routes(mux)
	mux.HandleFunc(apiPrefix, notImplemented)
	// The Alarm Manager calls back on the loopback, outside the path the
	// UniFi OS proxy serves, with the token the kit gave it: it has no user.
	var handler http.Handler = requireUser(requireRole(a.readRoles, mux))
	if wr != nil && wr.alarms != nil {
		outer := http.NewServeMux()
		outer.HandleFunc(alarmNotifyPath, wr.alarms.notify)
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
	read := api{lio: lioReader{root: s.configfs}, poolID: s.poolID, nics: systemNICs, extents: fileExtents, readRoles: roleList(s.readRoles)}
	read.s3 = s3Config{settings: s.s3Settings, dir: s.s3Dir}
	read.metrics = newMetrics(read.lio, s.throughput)
	if s.kitDir != "" {
		read.health = s.health()
		read.health.noteChanges()
	}
	var wr *writer
	if s.writeRoles != "" || s.csiAddr != "" {
		wr = &writer{
			read: read, lio: helper{python: pythonPath, script: s.helper}, now: time.Now,
			lunDir: s.lunDir, roles: roleList(s.writeRoles), checkDir: checkLUNDir, clone: reflinkCopy, overwrite: reflinkOver, free: freeBytes,
			capacity: totalBytes, reserve: spaceReserve{warnPercent: s.spaceWarn, blockPercent: s.spaceBlock},
		}
	}
	work, stopWork := context.WithCancel(ctx)
	scheduler, sampler, copier := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if wr != nil {
		wr.backups = &backups{wr: wr, sharesDir: s.sharedDrives(), ctx: work, copy: sparseCopy}
	}
	if wr != nil && s.alarmAgent != "" {
		alarms, err := newNotifier(s.alarmAgent, s.unifiCore, s.addr, filepath.Join(s.lunDir, snapshotDir, alarmsMarker))
		if err != nil {
			stopWork()
			return err
		}
		wr.alarms = alarms
		go alarms.run(work)
		defer alarms.pending.Wait()
	}
	go func() {
		defer close(scheduler)
		if wr != nil {
			wr.runSchedules(work, scheduleTick)
		}
	}()
	go func() {
		defer close(copier)
		if wr != nil && wr.backups != nil {
			wr.backups.runDue(work, scheduleTick)
			wr.backups.jobs.Wait()
		}
	}()
	if read.health != nil {
		var alarms *notifier
		if wr != nil {
			alarms = wr.alarms
		}
		go read.health.tellAfter(work, healthGrace, alarms)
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
		missing, err := missingImages(nasPaths(s.kitDir).saved)
		if err != nil {
			log.Fatalf("ERROR saved targets: %v", err)
		}
		if len(missing) > 0 {
			log.Fatalf("ERROR the targets are not restored: %d LUN images are missing (%s). LIO would create them empty and a host would get an empty disk. Check the volume of the LUNs, then see Recovery in docs/installation.md", len(missing), strings.Join(missing, ", "))
		}
		return
	}
	if *check {
		checks := s.health().report()
		for _, c := range checks {
			fmt.Printf("%-8s %-15s %s\n", c.State, c.ID, c.Detail)
			if c.Remedy != "" {
				fmt.Printf("         %-15s -> %s\n", "", c.Remedy)
			}
		}
		if worst(checks) == healthBroken {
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

// Command unas-csi-driver-iscsi is the CSI driver of the iSCSI service of a
// UNAS Pro.
//
// Its controller asks unas-kitd for one LUN behind its own target per volume
// and allows on it the initiator of the node that mounts it. Its node plugin
// logs the initiator of the host in to that target and mounts the disk.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
)

const (
	driverName      = "iscsi.csi.unas.lan"
	socketScheme    = "unix://"
	shutdownTimeout = 10 * time.Second
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// settings are the command-line options of the driver.
type settings struct {
	endpoint          string
	controller        bool
	node              bool
	nas               nasSettings
	cluster           clusterSettings
	chrootDir         string
	iscsiadmPath      string
	initiatorNameFile string
	stateDir          string
}

// parseFlags reads the command line.
func parseFlags(args []string) (settings, error) {
	var s settings
	flags := flag.NewFlagSet("unas-csi-driver-iscsi", flag.ContinueOnError)
	flags.StringVar(&s.endpoint, "endpoint", "unix:///csi/csi.sock", "unix socket the CSI services listen on")
	flags.BoolVar(&s.controller, "controller", false, "serve the controller service: needs the -nas options")
	flags.BoolVar(&s.node, "node", false, "serve the node service: needs the root of the host under -chroot-dir")
	flags.StringVar(&s.nas.url, "nas-url", "", "volume API of unas-kitd, such as https://192.168.1.106/unas-iscsi/csi/v1")
	flags.StringVar(&s.nas.tokenFile, "nas-token-file", "", "file that holds the bearer token of the NAS")
	flags.StringVar(&s.nas.caFile, "nas-ca-file", "", "PEM certificate that signs the NAS certificate; no other authority is trusted")
	flags.StringVar(&s.nas.serverName, "nas-tls-server-name", "", "name expected in the NAS certificate, when it differs from the host of -nas-url")
	flags.StringVar(&s.cluster.url, "kube-url", "https://kubernetes.default.svc", "API of Kubernetes, where the controller reads the name a claim asks for its LUN")
	flags.StringVar(&s.cluster.tokenFile, "kube-token-file", "/var/run/secrets/kubernetes.io/serviceaccount/token", "file that holds the token of the service account")
	flags.StringVar(&s.cluster.caFile, "kube-ca-file", "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt", "PEM certificate that signs the certificate of the API of Kubernetes")
	flags.StringVar(&s.chrootDir, "chroot-dir", "/host", "where the root of the host is mounted")
	flags.StringVar(&s.iscsiadmPath, "iscsiadm-path", "/usr/local/sbin/iscsiadm", "iscsiadm of the host, as a path inside -chroot-dir")
	flags.StringVar(&s.initiatorNameFile, "initiator-name-file", "/etc/iscsi/initiatorname.iscsi", "initiator name of the host, as a path inside -chroot-dir")
	flags.StringVar(&s.stateDir, "state-dir", "/csi/state", "directory that records the session of each staged volume; must survive a restart of the plugin")
	if err := flags.Parse(args); err != nil {
		return settings{}, err
	}
	if flags.NArg() > 0 {
		return settings{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return s, nil
}

// validate rejects the settings the driver cannot run with.
func (s settings) validate() error {
	if _, err := socketPath(s.endpoint); err != nil {
		return err
	}
	if !s.controller && !s.node {
		return errors.New("nothing to serve: give -controller, -node or both")
	}
	if !s.node {
		return nil
	}
	if info, err := os.Stat(s.chrootDir); err != nil || !info.IsDir() {
		return fmt.Errorf("-chroot-dir %q is not a directory: mount the root of the host there", s.chrootDir)
	}
	for option, path := range map[string]string{"-iscsiadm-path": s.iscsiadmPath, "-initiator-name-file": s.initiatorNameFile} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("%s %q must be an absolute, clean path", option, path)
		}
	}
	info, err := os.Stat(filepath.Join(s.chrootDir, s.iscsiadmPath))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("-iscsiadm-path %q is not an executable under %s: is the iscsi-tools extension installed?", s.iscsiadmPath, s.chrootDir)
	}
	if !filepath.IsAbs(s.stateDir) {
		return fmt.Errorf("-state-dir %q must be an absolute path", s.stateDir)
	}
	return nil
}

// socketPath returns the path of the unix socket named by an endpoint.
func socketPath(endpoint string) (string, error) {
	path := strings.TrimPrefix(endpoint, socketScheme)
	if path == endpoint || !filepath.IsAbs(path) {
		return "", fmt.Errorf("-endpoint %q must look like unix:///csi/csi.sock", endpoint)
	}
	return path, nil
}

// newServer builds the gRPC server with the services the settings ask for.
func newServer(s settings) (*grpc.Server, error) {
	srv := grpc.NewServer(grpc.UnaryInterceptor(logCalls))
	csi.RegisterIdentityServer(srv, identityServer{controller: s.controller})
	if s.controller {
		nas, err := newNASClient(s.nas)
		if err != nil {
			return nil, err
		}
		cluster, err := newClusterClient(s.cluster)
		if err != nil {
			return nil, err
		}
		csi.RegisterControllerServer(srv, &controllerServer{nas: nas, cluster: cluster, locks: newInFlight()})
	}
	if s.node {
		node, err := newNode(s)
		if err != nil {
			return nil, err
		}
		csi.RegisterNodeServer(srv, node)
		log.Printf("INFO node identified by its initiator name %s", node.nodeID)
	}
	return srv, nil
}

// volumeNamer is any CSI request about one volume.
type volumeNamer interface{ GetVolumeId() string }

// logCalls logs each call about a volume with its outcome. Requests are never
// logged whole: they can carry secrets.
func logCalls(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	started := time.Now()
	resp, err := handler(ctx, req)
	id := ""
	switch named := req.(type) {
	case volumeNamer:
		id = named.GetVolumeId()
	case *csi.CreateVolumeRequest:
		id = named.GetName()
	}
	took := time.Since(started).Round(time.Millisecond)
	switch {
	case err != nil:
		log.Printf("ERROR %s volume=%.80q after %s: %v", info.FullMethod, id, took, err)
	case id != "":
		log.Printf("INFO %s volume=%s done in %s", info.FullMethod, id, took)
	}
	return resp, err
}

// listen opens the unix socket, after removing the one a previous run left behind.
func listen(path string) (net.Listener, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("endpoint: %w", err)
	case info.Mode()&os.ModeSocket == 0:
		return nil, fmt.Errorf("endpoint %s exists and is not a socket: refusing to replace it", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	return listener, nil
}

// run serves until ctx is cancelled, then lets running calls finish for at
// most shutdownTimeout.
func run(ctx context.Context, s settings) error {
	if err := s.validate(); err != nil {
		return err
	}
	path, err := socketPath(s.endpoint)
	if err != nil {
		return err
	}
	srv, err := newServer(s)
	if err != nil {
		return err
	}
	listener, err := listen(path)
	if err != nil {
		return err
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	log.Printf("INFO %s %s listening on %s (controller: %t, node: %t)", driverName, version, path, s.controller, s.node)

	select {
	case err := <-failed:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	stopped := make(chan struct{})
	go func() { srv.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(shutdownTimeout):
		srv.Stop()
	}
	return nil
}

// main parses the flags and runs the driver until SIGINT or SIGTERM.
func main() {
	s, err := parseFlags(os.Args[1:])
	if err != nil {
		log.Fatalf("ERROR %v", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, s); err != nil {
		log.Fatalf("ERROR %v", err)
	}
}

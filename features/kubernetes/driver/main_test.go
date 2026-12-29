package main

import (
	"bytes"
	"context"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// fakeHost builds the part of a Talos root the node plugin reads: an
// executable at the place of iscsiadm and the initiator name of the node.
func fakeHost(t *testing.T) string {
	t.Helper()
	host := t.TempDir()
	for _, dir := range []string{"usr/local/sbin", "etc/iscsi"} {
		if err := os.MkdirAll(filepath.Join(host, dir), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(host, "usr/local/sbin/iscsiadm"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write iscsiadm: %v", err)
	}
	writeFile(t, filepath.Join(host, "etc/iscsi/initiatorname.iscsi"), "InitiatorName="+testNode+"\n")
	return host
}

// TestParseFlags checks the defaults, which are those of a Talos node, and the options.
func TestParseFlags(t *testing.T) {
	defaults, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if defaults.endpoint != "unix:///csi/csi.sock" || defaults.chrootDir != "/host" || defaults.iscsiadmPath != "/usr/local/sbin/iscsiadm" ||
		defaults.initiatorNameFile != "/etc/iscsi/initiatorname.iscsi" || defaults.stateDir != "/csi/state" || defaults.controller || defaults.node {
		t.Fatalf("defaults %+v", defaults)
	}
	inPod := clusterSettings{url: "https://kubernetes.default.svc", tokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token", caFile: "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"}
	if defaults.cluster != inPod {
		t.Fatalf("defaults of the cluster %+v", defaults.cluster)
	}
	s, err := parseFlags([]string{"-controller", "-node", "-nas-url=https://nas/x", "-nas-token-file=/t", "-nas-ca-file=/c", "-nas-tls-server-name=unifi.local"})
	if err != nil || !s.controller || !s.node || s.nas != (nasSettings{url: "https://nas/x", tokenFile: "/t", caFile: "/c", serverName: "unifi.local"}) {
		t.Fatalf("parseFlags: %+v, %v", s, err)
	}
	if _, err := parseFlags([]string{"-unknown"}); err == nil {
		t.Fatal("an unknown option must be refused")
	}
	if _, err := parseFlags([]string{"-node", "extra"}); err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Fatalf("a stray argument: got %v", err)
	}
}

// TestValidateSettings checks the settings the driver refuses to start with.
func TestValidateSettings(t *testing.T) {
	host := fakeHost(t)
	writeFile(t, filepath.Join(host, "not-executable"), "")
	valid := settings{endpoint: "unix:///csi/csi.sock", node: true, chrootDir: host, iscsiadmPath: "/usr/local/sbin/iscsiadm", initiatorNameFile: "/etc/iscsi/initiatorname.iscsi", stateDir: "/csi/state"}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid settings: %v", err)
	}
	cases := []struct {
		name   string
		change func(*settings)
		want   string
	}{
		{"tcp endpoint", func(s *settings) { s.endpoint = "tcp://0.0.0.0:9000" }, "-endpoint"},
		{"relative socket", func(s *settings) { s.endpoint = "unix://csi.sock" }, "-endpoint"},
		{"nothing to serve", func(s *settings) { s.node = false }, "nothing to serve"},
		{"no host root", func(s *settings) { s.chrootDir = filepath.Join(host, "absent") }, "-chroot-dir"},
		{"relative iscsiadm", func(s *settings) { s.iscsiadmPath = "iscsiadm" }, "-iscsiadm-path"},
		{"iscsiadm outside the host", func(s *settings) { s.iscsiadmPath = "/usr/../../bin/sh" }, "-iscsiadm-path"},
		{"missing iscsiadm", func(s *settings) { s.iscsiadmPath = "/usr/sbin/iscsiadm" }, "iscsi-tools"},
		{"iscsiadm not executable", func(s *settings) { s.iscsiadmPath = "/not-executable" }, "iscsi-tools"},
		{"unclean initiator file", func(s *settings) { s.initiatorNameFile = "/etc/../../x" }, "-initiator-name-file"},
		{"relative state dir", func(s *settings) { s.stateDir = "state" }, "-state-dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := valid
			tc.change(&s)
			if err := s.validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error about %q", err, tc.want)
			}
		})
	}
	controllerOnly := settings{endpoint: "unix:///csi/csi.sock", controller: true}
	if err := controllerOnly.validate(); err != nil {
		t.Fatalf("a controller needs no host root: %v", err)
	}
}

// TestListen checks that only a socket left by a previous run is replaced.
func TestListen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "csi.sock")
	first, err := listen(path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// A unix listener removes its socket when closed: keep the file, as a crash does.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	first.Close()
	second, err := listen(path)
	if err != nil {
		t.Fatalf("listen over a stale socket: %v", err)
	}
	second.Close()

	writeFile(t, filepath.Join(dir, "file"), "data")
	if _, err := listen(filepath.Join(dir, "file")); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("a regular file must not be replaced, got %v", err)
	}
	if _, err := listen(filepath.Join(dir, "absent", "csi.sock")); err == nil {
		t.Fatal("a socket in a missing directory must fail")
	}
	if _, err := listen(filepath.Join(dir, "file", "csi.sock")); err == nil {
		t.Fatal("a socket under a file must fail")
	}
}

// dial connects a CSI client to the socket of a running driver.
func dial(t *testing.T, socket string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// TestRun starts the driver with both services against a fake NAS and a fake
// host, calls it as the sidecars do, then stops it.
func TestRun(t *testing.T) {
	nas := newFakeNAS(t)
	host := fakeHost(t)
	socket := filepath.Join(t.TempDir(), "csi.sock")
	s := settings{
		endpoint: "unix://" + socket, controller: true, node: true, nas: nas.settings(t), cluster: newFakeCluster(t).settings(t),
		chrootDir: host, iscsiadmPath: "/usr/local/sbin/iscsiadm", initiatorNameFile: "/etc/iscsi/initiatorname.iscsi",
		stateDir: filepath.Join(host, "state"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, s) }()

	conn := dial(t, socket)
	call, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	info, err := csi.NewIdentityClient(conn).GetPluginInfo(call, &csi.GetPluginInfoRequest{}, grpc.WaitForReady(true))
	if err != nil || info.GetName() != driverName || info.GetVendorVersion() != version {
		t.Fatalf("GetPluginInfo: %+v, %v", info, err)
	}
	probe, err := csi.NewIdentityClient(conn).Probe(call, &csi.ProbeRequest{})
	if err != nil || !probe.GetReady().GetValue() {
		t.Fatalf("Probe: %+v, %v", probe, err)
	}
	capabilities, err := csi.NewIdentityClient(conn).GetPluginCapabilities(call, &csi.GetPluginCapabilitiesRequest{})
	if err != nil || len(capabilities.GetCapabilities()) != 1 || capabilities.GetCapabilities()[0].GetService().GetType() != csi.PluginCapability_Service_CONTROLLER_SERVICE {
		t.Fatalf("GetPluginCapabilities: %+v, %v", capabilities, err)
	}
	created, err := csi.NewControllerClient(conn).CreateVolume(call, createRequestFor(testVolume))
	if err != nil || created.GetVolume().GetVolumeId() != testVolume {
		t.Fatalf("CreateVolume through gRPC: %+v, %v", created, err)
	}
	node, err := csi.NewNodeClient(conn).NodeGetInfo(call, &csi.NodeGetInfoRequest{})
	if err != nil || node.GetNodeId() != testNode {
		t.Fatalf("NodeGetInfo through gRPC: %+v, %v", node, err)
	}
	_, err = csi.NewControllerClient(conn).ControllerExpandVolume(call, &csi.ControllerExpandVolumeRequest{})
	wantCode(t, err, codes.Unimplemented)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(shutdownTimeout + 5*time.Second):
		t.Fatal("run did not stop")
	}
}

// TestRunFailures checks that the driver does not start half configured.
func TestRunFailures(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "csi.sock")
	ctx := context.Background()
	if err := run(ctx, settings{endpoint: "unix://" + socket}); err == nil || !strings.Contains(err.Error(), "nothing to serve") {
		t.Fatalf("no service: got %v", err)
	}
	if err := run(ctx, settings{endpoint: "unix://" + socket, controller: true}); err == nil || !strings.Contains(err.Error(), "-nas-url") {
		t.Fatalf("controller without NAS: got %v", err)
	}
	host := fakeHost(t)
	node := settings{endpoint: "unix://" + socket, node: true, chrootDir: host, iscsiadmPath: "/usr/local/sbin/iscsiadm", initiatorNameFile: "/etc/hostname", stateDir: filepath.Join(host, "state")}
	if err := run(ctx, node); err == nil || !strings.Contains(err.Error(), "initiator name") {
		t.Fatalf("node without initiator name: got %v", err)
	}
	node.initiatorNameFile = "/etc/iscsi/initiatorname.iscsi"
	node.endpoint = "unix://" + filepath.Join(host, "absent", "csi.sock")
	if err := run(ctx, node); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("socket in a missing directory: got %v", err)
	}
}

// TestIdentityOfANode checks that a node plugin does not announce a controller.
func TestIdentityOfANode(t *testing.T) {
	capabilities, err := identityServer{}.GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
	if err != nil || len(capabilities.GetCapabilities()) != 0 {
		t.Fatalf("GetPluginCapabilities: %+v, %v", capabilities, err)
	}
}

// TestLogCalls checks what is logged for a call: its volume and outcome, never its content.
func TestLogCalls(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	info := &grpc.UnaryServerInfo{FullMethod: "/csi.v1.Node/NodeStageVolume"}
	ok := func(context.Context, any) (any, error) { return "done", nil }
	failing := func(context.Context, any) (any, error) { return nil, status.Error(codes.Internal, "exit 24") }

	secret := &csi.NodeStageVolumeRequest{VolumeId: testVolume, Secrets: map[string]string{"password": "s3cr3t-value"}}
	if resp, err := logCalls(context.Background(), secret, info, ok); err != nil || resp != "done" {
		t.Fatalf("logCalls changed the answer: %v, %v", resp, err)
	}
	if _, err := logCalls(context.Background(), secret, info, failing); status.Code(err) != codes.Internal {
		t.Fatalf("logCalls changed the error: %v", err)
	}
	if _, err := logCalls(context.Background(), createRequestFor("pvc-new"), info, ok); err != nil {
		t.Fatalf("logCalls: %v", err)
	}
	if _, err := logCalls(context.Background(), &csi.ProbeRequest{}, info, ok); err != nil {
		t.Fatalf("logCalls: %v", err)
	}
	logged := out.String()
	for _, want := range []string{"INFO /csi.v1.Node/NodeStageVolume volume=" + testVolume, "ERROR", "exit 24", "volume=pvc-new"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log lacks %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, "s3cr3t-value") {
		t.Fatalf("a secret was logged:\n%s", logged)
	}
	if strings.Count(logged, "\n") != 3 {
		t.Fatalf("a call without volume must not be logged:\n%s", logged)
	}
}

// TestSocketPath checks the only form of endpoint the driver accepts.
func TestSocketPath(t *testing.T) {
	if path, err := socketPath("unix:///csi/csi.sock"); err != nil || path != "/csi/csi.sock" {
		t.Fatalf("socketPath: %q, %v", path, err)
	}
	for _, endpoint := range []string{"", "/csi/csi.sock", "unix://", "tcp://127.0.0.1:1"} {
		if _, err := socketPath(endpoint); err == nil {
			t.Fatalf("endpoint %q must be refused", endpoint)
		}
	}
}

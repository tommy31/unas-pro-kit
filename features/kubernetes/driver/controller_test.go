package main

import (
	"context"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testPortal = "192.168.1.106:3260"

// mountCapability is what the kubelet asks for a ReadWriteOnce file system.
func mountCapability(fsType string, flags ...string) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: fsType, MountFlags: flags}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

// blockCapability asks for a raw block device, which the driver refuses.
func blockCapability() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

// sharedCapability asks for a volume written from several nodes, which the driver refuses.
func sharedCapability() *csi.VolumeCapability {
	shared := mountCapability("ext4")
	shared.AccessMode.Mode = csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	return shared
}

// newTestController returns a controller wired to a fake NAS.
func newTestController(t *testing.T) (*controllerServer, *fakeNAS) {
	t.Helper()
	nas := newFakeNAS(t)
	return &controllerServer{nas: nas.client(t), locks: newInFlight()}, nas
}

// createRequestFor is a valid creation of the test volume.
func createRequestFor(name string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 10 << 30},
		VolumeCapabilities: []*csi.VolumeCapability{mountCapability("ext4")},
		Parameters:         map[string]string{paramPortal: testPortal, "csi.storage.k8s.io/pvc/name": "data"},
	}
}

// wantCode fails the test unless err carries the gRPC code.
func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if status.Code(err) != want {
		t.Fatalf("got %v (%s), want code %s", err, status.Code(err), want)
	}
}

// TestCreateVolume checks a creation, its volume context and its repetition.
func TestCreateVolume(t *testing.T) {
	ctrl, nas := newTestController(t)
	req := createRequestFor(testVolume)
	req.Parameters[paramProvisioning] = "thick"
	req.Parameters[paramWriteCache] = "true"
	first, err := ctrl.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	vol := first.GetVolume()
	if vol.GetVolumeId() != testVolume || vol.GetCapacityBytes() != 10<<30 {
		t.Fatalf("volume %+v", vol)
	}
	want := map[string]string{contextPortal: testPortal, contextTargetIQN: "iqn.2026-12.lan.unas:" + testVolume, contextLUN: "0"}
	for key, value := range want {
		if vol.GetVolumeContext()[key] != value {
			t.Fatalf("volume context %s = %q, want %q", key, vol.GetVolumeContext()[key], value)
		}
	}
	if spec := nas.specs[testVolume]; !spec.Thick || !spec.WriteCache {
		t.Fatalf("parameters not sent to the NAS: %+v", spec)
	}
	again, err := ctrl.CreateVolume(context.Background(), req)
	if err != nil || again.GetVolume().GetVolumeId() != testVolume || len(nas.volumes) != 1 {
		t.Fatalf("repeated CreateVolume: %+v, %v, %d volumes", again, err, len(nas.volumes))
	}
	req.CapacityRange.RequiredBytes = 20 << 30
	_, err = ctrl.CreateVolume(context.Background(), req)
	wantCode(t, err, codes.AlreadyExists)
}

// TestCreateVolumeSize checks the default size, the rounding and the limit.
func TestCreateVolumeSize(t *testing.T) {
	cases := []struct {
		name            string
		required, limit int64
		want            int64
		code            codes.Code
	}{
		{"default", 0, 0, 1 << 30, codes.OK},
		{"rounded up", 1<<30 + 1, 0, 1<<30 + 1<<20, codes.OK},
		{"exact", 5 << 20, 5 << 20, 5 << 20, codes.OK},
		{"over the limit", 1<<30 + 1, 1<<30 + 2, 0, codes.OutOfRange},
		{"default over the limit", 0, 1 << 20, 0, codes.OutOfRange},
		{"negative", -1, 0, 0, codes.InvalidArgument},
		{"overflow", math.MaxInt64, 0, 0, codes.OutOfRange},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			size, err := volumeSize(&csi.CapacityRange{RequiredBytes: tc.required, LimitBytes: tc.limit})
			wantCode(t, err, tc.code)
			if size != tc.want {
				t.Fatalf("size %d, want %d", size, tc.want)
			}
		})
	}
}

// TestCreateVolumeRejects checks that an invalid creation never reaches the NAS.
func TestCreateVolumeRejects(t *testing.T) {
	cases := []struct {
		name   string
		change func(*csi.CreateVolumeRequest)
	}{
		{"empty name", func(r *csi.CreateVolumeRequest) { r.Name = "" }},
		{"foreign name", func(r *csi.CreateVolumeRequest) { r.Name = "k8s-test" }},
		{"path traversal", func(r *csi.CreateVolumeRequest) { r.Name = "pvc-../../etc" }},
		{"upper case", func(r *csi.CreateVolumeRequest) { r.Name = "pvc-ABC" }},
		{"too long", func(r *csi.CreateVolumeRequest) { r.Name = "pvc-" + string(make([]byte, 60)) }},
		{"no capability", func(r *csi.CreateVolumeRequest) { r.VolumeCapabilities = nil }},
		{"nil capability", func(r *csi.CreateVolumeRequest) { r.VolumeCapabilities = []*csi.VolumeCapability{nil} }},
		{"block", func(r *csi.CreateVolumeRequest) { r.VolumeCapabilities = []*csi.VolumeCapability{blockCapability()} }},
		{"shared", func(r *csi.CreateVolumeRequest) { r.VolumeCapabilities = []*csi.VolumeCapability{sharedCapability()} }},
		{"btrfs", func(r *csi.CreateVolumeRequest) {
			r.VolumeCapabilities = []*csi.VolumeCapability{mountCapability("btrfs")}
		}},
		{"from snapshot", func(r *csi.CreateVolumeRequest) { r.VolumeContentSource = &csi.VolumeContentSource{} }},
		{"no portal", func(r *csi.CreateVolumeRequest) { delete(r.Parameters, paramPortal) }},
		{"portal by name", func(r *csi.CreateVolumeRequest) { r.Parameters[paramPortal] = "unas.lan:3260" }},
		{"portal without port", func(r *csi.CreateVolumeRequest) { r.Parameters[paramPortal] = "192.168.1.106" }},
		{"portal port 0", func(r *csi.CreateVolumeRequest) { r.Parameters[paramPortal] = "192.168.1.106:0" }},
		{"portal padded port", func(r *csi.CreateVolumeRequest) { r.Parameters[paramPortal] = "192.168.1.106:03260" }},
		{"portal IPv6", func(r *csi.CreateVolumeRequest) { r.Parameters[paramPortal] = "[fd00::1]:3260" }},
		{"bad provisioning", func(r *csi.CreateVolumeRequest) { r.Parameters[paramProvisioning] = "fat" }},
		{"bad write cache", func(r *csi.CreateVolumeRequest) { r.Parameters[paramWriteCache] = "yes" }},
		{"unknown parameter", func(r *csi.CreateVolumeRequest) { r.Parameters["compression"] = "lz4" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nas := newTestController(t)
			req := createRequestFor(testVolume)
			tc.change(req)
			_, err := ctrl.CreateVolume(context.Background(), req)
			wantCode(t, err, codes.InvalidArgument)
			if nas.callCount() != 0 {
				t.Fatalf("the NAS was called %d times", nas.callCount())
			}
		})
	}
}

// TestNASErrorMapping checks the gRPC code given to each failure of the NAS.
func TestNASErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   codes.Code
	}{
		{"out of space", http.StatusBadRequest, `{"err":{"code":"ErrBadRequest","msg":"not enough free space: 10 bytes asked, 5 free"}}`, codes.ResourceExhausted},
		{"under the reserve", http.StatusConflict, `{"err":{"code":"ErrConflict","msg":"not enough free space on the volume: 9% free, copies stop under 10%"}}`, codes.ResourceExhausted},
		{"bad request", http.StatusBadRequest, `{"err":{"code":"ErrBadRequest","msg":"size must be a multiple of 512"}}`, codes.InvalidArgument},
		{"unavailable", http.StatusServiceUnavailable, `{"err":{"code":"ErrUnavailable","msg":"LUN directory is not mounted"}}`, codes.Unavailable},
		{"forbidden", http.StatusForbidden, `{"err":{"code":"ErrForbidden","msg":"wrong token"}}`, codes.PermissionDenied},
		{"internal", http.StatusInternalServerError, `{"err":{"code":"ErrInternal","msg":"see the journal"}}`, codes.Internal},
		{"nginx 404", http.StatusNotFound, "<html>404</html>", codes.Unavailable},
		{"nginx 502", http.StatusBadGateway, "<html>502</html>", codes.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nas := newTestController(t)
			nas.force("PUT /volumes/"+testVolume, tc.status, tc.body)
			_, err := ctrl.CreateVolume(context.Background(), createRequestFor(testVolume))
			wantCode(t, err, tc.want)
		})
	}
}

// TestNASUnreachable checks the codes of a NAS that is down or too slow.
func TestNASUnreachable(t *testing.T) {
	ctrl, nas := newTestController(t)
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := ctrl.CreateVolume(expired, createRequestFor(testVolume))
	wantCode(t, err, codes.DeadlineExceeded)

	cancelled, stop := context.WithCancel(context.Background())
	stop()
	_, err = ctrl.CreateVolume(cancelled, createRequestFor(testVolume))
	wantCode(t, err, codes.Canceled)

	nas.server.Close()
	_, err = ctrl.CreateVolume(context.Background(), createRequestFor(testVolume))
	wantCode(t, err, codes.Unavailable)
}

// TestCreateVolumeDistrustsTheAnswer checks that an inconsistent answer of the NAS is not passed on.
func TestCreateVolumeDistrustsTheAnswer(t *testing.T) {
	bodies := map[string]string{
		"other name": `{"name":"pvc-other","sizeBytes":10737418240,"targetIqn":"iqn.2026-12.lan.unas:pvc-other","lun":0}`,
		"bad target": `{"name":"` + testVolume + `","sizeBytes":10737418240,"targetIqn":"not-an-iqn","lun":0}`,
		"too small":  `{"name":"` + testVolume + `","sizeBytes":512,"targetIqn":"iqn.2026-12.lan.unas:x","lun":0}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			ctrl, nas := newTestController(t)
			nas.force("PUT /volumes/"+testVolume, http.StatusOK, body)
			_, err := ctrl.CreateVolume(context.Background(), createRequestFor(testVolume))
			wantCode(t, err, codes.Internal)
		})
	}
}

// TestDeleteVolume checks a deletion, its repetition and the identifiers that cannot exist.
func TestDeleteVolume(t *testing.T) {
	ctrl, nas := newTestController(t)
	ctx := context.Background()
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testVolume}); err != nil {
			t.Fatalf("DeleteVolume, attempt %d: %v", attempt, err)
		}
	}
	if _, found := nas.stored(testVolume); found {
		t.Fatal("the volume is still on the NAS")
	}
	calls := nas.callCount()
	for _, id := range []string{"k8s-test", "pvc-../x", "pvc-a/../../b"} {
		if _, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id}); err != nil {
			t.Fatalf("DeleteVolume %q: %v", id, err)
		}
	}
	if nas.callCount() != calls {
		t.Fatal("an identifier the driver never gives reached the NAS")
	}
	_, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{})
	wantCode(t, err, codes.InvalidArgument)
}

// TestDeleteVolumeRefused checks that a volume in use, or a NAS that answers
// with something else than its API, is never reported as deleted.
func TestDeleteVolumeRefused(t *testing.T) {
	ctrl, nas := newTestController(t)
	ctx := context.Background()
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	nas.volumes[testVolume].ActiveInitiators = []string{testNode}
	_, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testVolume})
	wantCode(t, err, codes.FailedPrecondition)

	nas.force("DELETE /volumes/"+testVolume, http.StatusNotFound, "<html>404 Not Found</html>")
	_, err = ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testVolume})
	wantCode(t, err, codes.Unavailable)
}

// publishRequestFor attaches the test volume to a node.
func publishRequestFor(node string) *csi.ControllerPublishVolumeRequest {
	return &csi.ControllerPublishVolumeRequest{VolumeId: testVolume, NodeId: node, VolumeCapability: mountCapability("ext4")}
}

// TestControllerPublish checks an attachment, its repetition and the refusal
// of a second node, which is what protects a ReadWriteOnce volume.
func TestControllerPublish(t *testing.T) {
	ctrl, nas := newTestController(t)
	ctx := context.Background()
	_, err := ctrl.ControllerPublishVolume(ctx, publishRequestFor(testNode))
	wantCode(t, err, codes.NotFound)
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := ctrl.ControllerPublishVolume(ctx, publishRequestFor(testNode)); err != nil {
			t.Fatalf("ControllerPublishVolume, attempt %d: %v", attempt, err)
		}
	}
	if vol, _ := nas.stored(testVolume); len(vol.Initiators) != 1 || vol.Initiators[0] != testNode {
		t.Fatalf("initiators on the NAS: %v", vol.Initiators)
	}
	_, err = ctrl.ControllerPublishVolume(ctx, publishRequestFor(otherNode))
	wantCode(t, err, codes.FailedPrecondition)
	if vol, _ := nas.stored(testVolume); len(vol.Initiators) != 1 {
		t.Fatalf("a second node was allowed: %v", vol.Initiators)
	}
	nas.force("PUT /volumes/"+testVolume+"/initiators/"+testNode, http.StatusServiceUnavailable, `{"err":{"code":"ErrUnavailable","msg":"busy"}}`)
	_, err = ctrl.ControllerPublishVolume(ctx, publishRequestFor(testNode))
	wantCode(t, err, codes.Unavailable)
}

// TestControllerPublishRejects checks the validation of an attachment.
func TestControllerPublishRejects(t *testing.T) {
	cases := []struct {
		name   string
		change func(*csi.ControllerPublishVolumeRequest)
		want   codes.Code
	}{
		{"no volume", func(r *csi.ControllerPublishVolumeRequest) { r.VolumeId = "" }, codes.InvalidArgument},
		{"no node", func(r *csi.ControllerPublishVolumeRequest) { r.NodeId = "" }, codes.InvalidArgument},
		{"foreign volume", func(r *csi.ControllerPublishVolumeRequest) { r.VolumeId = "pvc-../x" }, codes.NotFound},
		{"node by name", func(r *csi.ControllerPublishVolumeRequest) { r.NodeId = "worker-0" }, codes.NotFound},
		{"no capability", func(r *csi.ControllerPublishVolumeRequest) { r.VolumeCapability = nil }, codes.InvalidArgument},
		{"block", func(r *csi.ControllerPublishVolumeRequest) { r.VolumeCapability = blockCapability() }, codes.InvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nas := newTestController(t)
			req := publishRequestFor(testNode)
			tc.change(req)
			_, err := ctrl.ControllerPublishVolume(context.Background(), req)
			wantCode(t, err, tc.want)
			if nas.callCount() != 0 {
				t.Fatalf("the NAS was called %d times", nas.callCount())
			}
		})
	}
}

// TestControllerUnpublish checks a detachment, its repetition, and the cases with nothing to detach.
func TestControllerUnpublish(t *testing.T) {
	ctrl, nas := newTestController(t)
	ctx := context.Background()
	unpublish := func(id, node string) error {
		_, err := ctrl.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: node})
		return err
	}
	for _, node := range []string{testNode, ""} {
		if err := unpublish(testVolume, node); err != nil {
			t.Fatalf("unpublish of a missing volume from %q: %v", node, err)
		}
	}
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if _, err := ctrl.ControllerPublishVolume(ctx, publishRequestFor(testNode)); err != nil {
		t.Fatalf("ControllerPublishVolume: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := unpublish(testVolume, testNode); err != nil {
			t.Fatalf("unpublish, attempt %d: %v", attempt, err)
		}
	}
	if vol, _ := nas.stored(testVolume); len(vol.Initiators) != 0 {
		t.Fatalf("initiators left on the NAS: %v", vol.Initiators)
	}
	nas.volumes[testVolume].Initiators = []string{testNode, otherNode}
	if err := unpublish(testVolume, ""); err != nil {
		t.Fatalf("unpublish from every node: %v", err)
	}
	if vol, _ := nas.stored(testVolume); len(vol.Initiators) != 0 {
		t.Fatalf("initiators left on the NAS: %v", vol.Initiators)
	}
	calls := nas.callCount()
	if err := unpublish("pvc-../x", testNode); err != nil {
		t.Fatalf("unpublish of a foreign volume: %v", err)
	}
	if err := unpublish(testVolume, "not-an-iqn"); err != nil {
		t.Fatalf("unpublish from a foreign node: %v", err)
	}
	if nas.callCount() != calls {
		t.Fatal("an identifier the driver never gives reached the NAS")
	}
	wantCode(t, unpublish("", testNode), codes.InvalidArgument)
}

// TestControllerUnpublishFailures checks that a failure of the NAS is reported.
func TestControllerUnpublishFailures(t *testing.T) {
	ctrl, nas := newTestController(t)
	ctx := context.Background()
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	busyBody := `{"err":{"code":"ErrUnavailable","msg":"busy"}}`
	nas.force("DELETE /volumes/"+testVolume+"/initiators/"+testNode, http.StatusServiceUnavailable, busyBody)
	_, err := ctrl.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testVolume, NodeId: testNode})
	wantCode(t, err, codes.Unavailable)
	nas.force("GET /volumes/"+testVolume, http.StatusServiceUnavailable, busyBody)
	_, err = ctrl.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testVolume})
	wantCode(t, err, codes.Unavailable)
}

// TestOneOperationPerVolume checks that a call on a busy volume is told to retry.
func TestOneOperationPerVolume(t *testing.T) {
	ctrl, nas := newTestController(t)
	ctx := context.Background()
	ctrl.locks.acquire(testVolume)
	_, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume))
	wantCode(t, err, codes.Aborted)
	_, err = ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testVolume})
	wantCode(t, err, codes.Aborted)
	_, err = ctrl.ControllerPublishVolume(ctx, publishRequestFor(testNode))
	wantCode(t, err, codes.Aborted)
	_, err = ctrl.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testVolume, NodeId: testNode})
	wantCode(t, err, codes.Aborted)
	if nas.callCount() != 0 {
		t.Fatalf("the NAS was called %d times", nas.callCount())
	}
	ctrl.locks.release(testVolume)
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume after release: %v", err)
	}
}

// TestValidateVolumeCapabilities checks the confirmation of supported capabilities only.
func TestValidateVolumeCapabilities(t *testing.T) {
	ctrl, _ := newTestController(t)
	ctx := context.Background()
	validate := func(id string, capabilities ...*csi.VolumeCapability) (*csi.ValidateVolumeCapabilitiesResponse, error) {
		return ctrl.ValidateVolumeCapabilities(ctx, &csi.ValidateVolumeCapabilitiesRequest{VolumeId: id, VolumeCapabilities: capabilities})
	}
	_, err := validate(testVolume, mountCapability("ext4"))
	wantCode(t, err, codes.NotFound)
	_, err = validate("pvc-../x", mountCapability("ext4"))
	wantCode(t, err, codes.NotFound)
	_, err = validate(testVolume)
	wantCode(t, err, codes.InvalidArgument)
	if _, err := ctrl.CreateVolume(ctx, createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	confirmed, err := validate(testVolume, mountCapability("xfs"))
	if err != nil || confirmed.GetConfirmed() == nil {
		t.Fatalf("supported capability: %+v, %v", confirmed, err)
	}
	refused, err := validate(testVolume, blockCapability())
	if err != nil || refused.GetConfirmed() != nil || refused.GetMessage() == "" {
		t.Fatalf("unsupported capability: %+v, %v", refused, err)
	}
}

// TestControllerCapabilities checks that only creation and attachment are announced.
func TestControllerCapabilities(t *testing.T) {
	ctrl, _ := newTestController(t)
	resp, err := ctrl.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("ControllerGetCapabilities: %v", err)
	}
	got := map[csi.ControllerServiceCapability_RPC_Type]bool{}
	for _, capability := range resp.GetCapabilities() {
		got[capability.GetRpc().GetType()] = true
	}
	if len(got) != 3 || !got[csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME] || !got[csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME] || !got[csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT] {
		t.Fatalf("capabilities %v", got)
	}
}

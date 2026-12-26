package main

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testSnapshot   = "snapshot-0a1b2c3d-0000-4000-8000-000000000001"
	testSnapshotID = testVolume + "@" + testSnapshot
)

// snapshotRequest is a valid request for a snapshot of the test volume.
func snapshotRequest() *csi.CreateSnapshotRequest {
	return &csi.CreateSnapshotRequest{SourceVolumeId: testVolume, Name: testSnapshot}
}

// fromSnapshot is a valid creation of a volume from a snapshot.
func fromSnapshot(name, id string) *csi.CreateVolumeRequest {
	req := createRequestFor(name)
	req.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{
		Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: id},
	}}
	return req
}

// controllerWithVolume returns a controller whose NAS holds the test volume.
func controllerWithVolume(t *testing.T) (*controllerServer, *fakeNAS) {
	t.Helper()
	ctrl, nas := newTestController(t)
	if _, err := ctrl.CreateVolume(context.Background(), createRequestFor(testVolume)); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	return ctrl, nas
}

// TestCreateSnapshot checks what the snapshotter is told of a snapshot, and
// that asking again takes no second one.
func TestCreateSnapshot(t *testing.T) {
	ctrl, nas := controllerWithVolume(t)
	for attempt := 1; attempt <= 2; attempt++ {
		resp, err := ctrl.CreateSnapshot(context.Background(), snapshotRequest())
		if err != nil {
			t.Fatalf("CreateSnapshot, attempt %d: %v", attempt, err)
		}
		got := resp.GetSnapshot()
		if got.GetSnapshotId() != testSnapshotID || got.GetSourceVolumeId() != testVolume || got.GetSizeBytes() != 10<<30 || !got.GetReadyToUse() || !got.GetCreationTime().AsTime().Equal(fakeSnapshotTime) {
			t.Fatalf("attempt %d: snapshot %v", attempt, got)
		}
	}
	if len(nas.snapshots) != 1 {
		t.Fatalf("the NAS holds %d snapshots, want one", len(nas.snapshots))
	}
}

// TestCreateSnapshotRejects checks the requests that never reach the NAS,
// and the codes of those the NAS refuses.
func TestCreateSnapshotRejects(t *testing.T) {
	ctrl, nas := controllerWithVolume(t)
	ctx := context.Background()
	calls := nas.callCount()
	for name, c := range map[string]struct {
		change func(*csi.CreateSnapshotRequest)
		want   codes.Code
	}{
		"no volume":         {func(r *csi.CreateSnapshotRequest) { r.SourceVolumeId = "" }, codes.InvalidArgument},
		"volume of Drive":   {func(r *csi.CreateSnapshotRequest) { r.SourceVolumeId = "vm1" }, codes.NotFound},
		"name with a path":  {func(r *csi.CreateSnapshotRequest) { r.Name = "snapshot-../x" }, codes.InvalidArgument},
		"name of the NAS":   {func(r *csi.CreateSnapshotRequest) { r.Name = "20261224T120000Z" }, codes.InvalidArgument},
		"unknown parameter": {func(r *csi.CreateSnapshotRequest) { r.Parameters = map[string]string{"compress": "true"} }, codes.InvalidArgument},
	} {
		req := snapshotRequest()
		c.change(req)
		if _, err := ctrl.CreateSnapshot(ctx, req); status.Code(err) != c.want {
			t.Errorf("%s: got %v, want %s", name, err, c.want)
		}
	}
	if nas.callCount() != calls {
		t.Fatal("a refused request reached the NAS")
	}
	req := snapshotRequest()
	req.Parameters = map[string]string{"csi.storage.k8s.io/volumesnapshot/name": "nightly"}
	if _, err := ctrl.CreateSnapshot(ctx, req); err != nil {
		t.Fatalf("with a parameter of the snapshotter: %v", err)
	}
	req.SourceVolumeId = "pvc-none"
	_, err := ctrl.CreateSnapshot(ctx, req)
	wantCode(t, err, codes.NotFound)
	if _, err := ctrl.CreateVolume(ctx, createRequestFor("pvc-other")); err != nil {
		t.Fatal(err)
	}
	req.SourceVolumeId = "pvc-other"
	_, err = ctrl.CreateSnapshot(ctx, req)
	wantCode(t, err, codes.AlreadyExists)
	nas.force("PUT /volumes/"+testVolume+"/snapshots/"+testSnapshot, http.StatusConflict, `{"err":{"code":"ErrConflict","msg":"not enough free space to keep a copy of \"x\""}}`)
	_, err = ctrl.CreateSnapshot(ctx, snapshotRequest())
	wantCode(t, err, codes.ResourceExhausted)
	nas.force("PUT /volumes/"+testVolume+"/snapshots/"+testSnapshot, http.StatusOK, `{"name":"snapshot-else","volume":"`+testVolume+`","sizeBytes":1,"createdAt":"2026-12-24T12:00:00Z"}`)
	_, err = ctrl.CreateSnapshot(ctx, snapshotRequest())
	wantCode(t, err, codes.Internal)
}

// TestDeleteSnapshot checks that a snapshot is deleted once, that an
// identifier the driver never gives is already deleted, and that a snapshot
// the NAS took by itself is kept.
func TestDeleteSnapshot(t *testing.T) {
	ctrl, nas := controllerWithVolume(t)
	ctx := context.Background()
	if _, err := ctrl.CreateSnapshot(ctx, snapshotRequest()); err != nil {
		t.Fatal(err)
	}
	_, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testVolume})
	wantCode(t, err, codes.FailedPrecondition)
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := ctrl.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{SnapshotId: testSnapshotID}); err != nil {
			t.Fatalf("DeleteSnapshot, attempt %d: %v", attempt, err)
		}
	}
	if len(nas.snapshots) != 0 {
		t.Fatal("the snapshot is still on the NAS")
	}
	calls := nas.callCount()
	for _, id := range []string{testSnapshot, "vm1@" + testSnapshot, testVolume + "@../x", testVolume + "@" + testSnapshot + "@x"} {
		if _, err := ctrl.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{SnapshotId: id}); err != nil {
			t.Errorf("DeleteSnapshot %q: %v", id, err)
		}
	}
	_, err = ctrl.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{SnapshotId: testVolume + "@20261224T120000Z-auto"})
	wantCode(t, err, codes.FailedPrecondition)
	_, err = ctrl.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{})
	wantCode(t, err, codes.InvalidArgument)
	if nas.callCount() != calls {
		t.Fatal("an identifier that is not of a snapshot of Kubernetes reached the NAS")
	}
	nas.force("DELETE /volumes/"+testVolume+"/snapshots/"+testSnapshot, http.StatusNotFound, "<html>404</html>")
	_, err = ctrl.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{SnapshotId: testSnapshotID})
	wantCode(t, err, codes.Unavailable)
}

// TestCreateVolumeFromSnapshot checks that the NAS is asked for the data of
// the snapshot, and what is refused as a source.
func TestCreateVolumeFromSnapshot(t *testing.T) {
	ctrl, nas := controllerWithVolume(t)
	ctx := context.Background()
	if _, err := ctrl.CreateSnapshot(ctx, snapshotRequest()); err != nil {
		t.Fatal(err)
	}
	resp, err := ctrl.CreateVolume(ctx, fromSnapshot("pvc-copy", testSnapshotID))
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if got := resp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId(); got != testSnapshotID {
		t.Errorf("content source %q, want the snapshot", got)
	}
	want := &snapshotRef{Volume: testVolume, Snapshot: testSnapshot}
	if got := nas.specs["pvc-copy"].Source; !reflect.DeepEqual(got, want) {
		t.Errorf("the NAS was asked for the source %v, want %v", got, want)
	}
	smaller := fromSnapshot("pvc-small", testSnapshotID)
	smaller.CapacityRange.RequiredBytes = 20 << 30
	_, err = ctrl.CreateVolume(ctx, smaller)
	wantCode(t, err, codes.InvalidArgument)
	_, err = ctrl.CreateVolume(ctx, fromSnapshot("pvc-none", testVolume+"@snapshot-none"))
	wantCode(t, err, codes.NotFound)
	calls := nas.callCount()
	_, err = ctrl.CreateVolume(ctx, fromSnapshot("pvc-bad", "vm1@"+testSnapshot))
	wantCode(t, err, codes.NotFound)
	clone := createRequestFor("pvc-clone")
	clone.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: testVolume}}}
	_, err = ctrl.CreateVolume(ctx, clone)
	wantCode(t, err, codes.InvalidArgument)
	if nas.callCount() != calls {
		t.Fatal("a refused source reached the NAS")
	}
}

// TestSnapshotOfTheNASAsASource checks that a snapshot the NAS took by
// itself is accepted as the source of a volume.
func TestSnapshotOfTheNASAsASource(t *testing.T) {
	for id, want := range map[string]bool{
		testVolume + "@20261224T120000Z": true, testVolume + "@20261224T120000Z-auto": true, testVolume + "@20261224T120000Z-stop": true,
		testVolume + "@20261224T120000Z-k8s-x": false, testVolume + "@": false, "@" + testSnapshot: false,
	} {
		if _, ok := splitSnapshotID(id); ok != want {
			t.Errorf("%s: accepted %v, want %v", id, ok, want)
		}
	}
}

// TestMountFlags checks that XFS alone is told not to compare identifiers,
// once, and that the options asked are kept.
func TestMountFlags(t *testing.T) {
	for _, c := range []struct {
		fsType string
		asked  []string
		want   []string
	}{
		{"ext4", []string{"noatime"}, []string{"noatime"}},
		{"xfs", []string{"noatime"}, []string{"noatime", "nouuid"}},
		{"xfs", []string{"nouuid"}, []string{"nouuid"}},
		{"xfs", nil, []string{"nouuid"}},
	} {
		if got := mountFlags(c.fsType, c.asked); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %v: got %v, want %v", c.fsType, c.asked, got, c.want)
		}
	}
}

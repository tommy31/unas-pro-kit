package csi

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/snapshot"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

const (
	csiSnapshot     = "snapshot-0a1b2c3d"
	csiSnapshotPath = "volumes/" + csiVolume + "/snapshots/" + csiSnapshot
	// testSnapshot is the identifier of a snapshot taken at the instant of the tests.
	testSnapshot    = "20261224T120000Z"
	csiSnapshotFile = testSnapshot + snapshot.KubernetesMark + csiSnapshot + ".img"
	csiCopy         = "pvc-copy"
)

// snapshotFiles lists the snapshot files of a volume.
func (s csiSetup) snapshotFiles(t *testing.T, volume string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.lunDir, snapshot.Dir, volume))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// serial returns the identifier the Drive API gives to a volume.
func (s csiSetup) serial(t *testing.T, volume string) string {
	t.Helper()
	stores, err := s.store.Backstores()
	if err != nil {
		t.Fatal(err)
	}
	b := lio.FindStore(stores, volume)
	if b == nil {
		t.Fatalf("no volume %s", volume)
	}
	return b.Serial
}

// TestCSISnapshot checks that Kubernetes takes a snapshot once under its
// name, and that only Kubernetes deletes it.
func TestCSISnapshot(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	s.as(t, http.MethodPut, "volumes/pvc-other", volumeBody)
	want := `{"name":"` + csiSnapshot + `","volume":"` + csiVolume + `","createdAt":"2026-12-24T12:00:00Z","sizeBytes":1048576}`
	status, body := s.as(t, http.MethodPut, csiSnapshotPath, "")
	if status != http.StatusOK || body != want {
		t.Fatalf("got %d %s\nwant 200 %s", status, body, want)
	}
	s.snapshots.Now = func() time.Time { return testkit.FixedNow().Add(time.Hour) }
	if status, body = s.as(t, http.MethodPut, csiSnapshotPath, ""); status != http.StatusOK || body != want {
		t.Errorf("repeat: got %d %s, want the snapshot already taken", status, body)
	}
	if got := s.snapshotFiles(t, csiVolume); !reflect.DeepEqual(got, []string{csiSnapshotFile}) {
		t.Errorf("snapshots %v, want one, %s", got, csiSnapshotFile)
	}
	status, body = s.as(t, http.MethodPut, "volumes/pvc-other/snapshots/"+csiSnapshot, "")
	if status != http.StatusConflict || !strings.Contains(body, csiVolume) || len(s.snapshotFiles(t, "pvc-other")) != 0 {
		t.Errorf("same name on another volume: got %d %s, want 409 naming the volume", status, body)
	}
	ops := len(s.lio.Ops)
	status, body = s.as(t, http.MethodDelete, "volumes/"+csiVolume, "")
	if status != http.StatusConflict || !strings.Contains(body, csiSnapshot) || len(s.lio.Ops) != ops {
		t.Errorf("delete the volume: got %d %s, sent %v, want 409 naming the snapshot and no change", status, body, s.lio.Ops[ops:])
	}
	if status, body = s.as(t, http.MethodDelete, "volumes/pvc-other/snapshots/"+csiSnapshot, ""); status != http.StatusNotFound {
		t.Errorf("delete through another volume: got %d %s, want 404", status, body)
	}
	if status, body = s.as(t, http.MethodDelete, csiSnapshotPath, ""); status != http.StatusOK || body != "{}" || len(s.snapshotFiles(t, csiVolume)) != 0 {
		t.Fatalf("delete: got %d %s, snapshots %v", status, body, s.snapshotFiles(t, csiVolume))
	}
	if status, body = s.as(t, http.MethodDelete, csiSnapshotPath, ""); status != http.StatusNotFound || testkit.ErrCode(t, body) != "ErrNotFound" {
		t.Errorf("repeat: got %d %s, want 404", status, body)
	}
	if status, body = s.as(t, http.MethodDelete, "volumes/"+csiVolume, ""); status != http.StatusOK {
		t.Errorf("delete the volume without snapshot: got %d %s", status, body)
	}
}

// TestCSISnapshotInDrive checks that Drive lists a snapshot of Kubernetes
// and deletes it neither alone, nor with the others, nor with its LUN.
func TestCSISnapshotInDrive(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	s.as(t, http.MethodPut, csiSnapshotPath, "")
	s.snapshots.Now = func() time.Time { return testkit.FixedNow().Add(time.Minute) }
	snapshots := "ext/luns/" + s.serial(t, csiVolume) + "/snapshots"
	if status, body := s.send(t, http.MethodPost, snapshots, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot by hand: got %d %s", status, body)
	}
	if _, body := s.send(t, http.MethodGet, snapshots, "", nil); !strings.Contains(body, `"scheduled":false,"kubernetes":"`+csiSnapshot+`"`) {
		t.Errorf("list %s does not tell the snapshot of Kubernetes", body)
	}
	id := strings.TrimSuffix(csiSnapshotFile, ".img")
	if status, body := s.send(t, http.MethodDelete, snapshots+"/"+id, "", nil); status != http.StatusConflict || !strings.Contains(body, csiSnapshot) {
		t.Errorf("delete in Drive: got %d %s, want 409 naming the VolumeSnapshot", status, body)
	}
	if status, body := s.send(t, http.MethodDelete, snapshots, "", nil); status != http.StatusOK || body != `{"deleted":1}` {
		t.Errorf("delete all in Drive: got %d %s, want the one taken by hand deleted", status, body)
	}
	status, body := s.send(t, http.MethodDelete, "luns/"+s.serial(t, csiVolume), "", nil)
	if status != http.StatusConflict || !strings.Contains(body, csiSnapshot) {
		t.Errorf("delete the LUN in Drive: got %d %s, want 409 naming the snapshot", status, body)
	}
	if got := s.snapshotFiles(t, csiVolume); !reflect.DeepEqual(got, []string{csiSnapshotFile}) || len(s.images(t)) != 2 {
		t.Errorf("snapshots %v, images %v, want the snapshot of Kubernetes and its LUN kept", got, s.images(t))
	}
}

// TestCSISnapshotRefusals checks what is refused before a snapshot is taken or deleted.
func TestCSISnapshotRefusals(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	for name, c := range map[string]struct {
		method, path string
		want         int
	}{
		"name of another kind":   {http.MethodPut, "volumes/" + csiVolume + "/snapshots/" + testSnapshot, http.StatusBadRequest},
		"name with a path":       {http.MethodPut, "volumes/" + csiVolume + "/snapshots/snapshot-..%2Fx", http.StatusBadRequest},
		"LUN of Drive":           {http.MethodPut, "volumes/vm1/snapshots/" + csiSnapshot, http.StatusBadRequest},
		"unknown volume":         {http.MethodPut, "volumes/pvc-none/snapshots/" + csiSnapshot, http.StatusNotFound},
		"delete of another":      {http.MethodDelete, "volumes/" + csiVolume + "/snapshots/" + testSnapshot, http.StatusBadRequest},
		"delete, unknown":        {http.MethodDelete, csiSnapshotPath, http.StatusNotFound},
		"delete, no such volume": {http.MethodDelete, "volumes/pvc-none/snapshots/" + csiSnapshot, http.StatusNotFound},
	} {
		if status, body := s.as(t, c.method, c.path, ""); status != c.want {
			t.Errorf("%s: got %d %s, want %d", name, status, body, c.want)
		}
	}
	s.reserve(9)
	status, body := s.as(t, http.MethodPut, csiSnapshotPath, "")
	if status != http.StatusConflict || !strings.Contains(body, "not enough free space") || len(s.snapshotFiles(t, csiVolume)) != 0 {
		t.Errorf("under the reserve: got %d %s, want 409 and no snapshot", status, body)
	}
}

// TestCSIVolumeFromSnapshot checks that a new volume starts with the data
// of a snapshot, taken by Kubernetes or not.
func TestCSIVolumeFromSnapshot(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	image := filepath.Join(s.lunDir, csiVolume+".img")
	testkit.WriteStart(t, image, "before")
	s.as(t, http.MethodPut, csiSnapshotPath, "")
	testkit.WriteStart(t, image, "after!")
	source := `{"sizeBytes":1048576,"source":{"volume":"` + csiVolume + `","snapshot":"` + csiSnapshot + `"}}`
	status, body := s.as(t, http.MethodPut, "volumes/"+csiCopy, source)
	if status != http.StatusOK || !strings.Contains(body, `"name":"`+csiCopy+`","sizeBytes":1048576`) {
		t.Fatalf("got %d %s", status, body)
	}
	if got := s.lio.Ops[len(s.lio.Ops)-2:]; !reflect.DeepEqual(got, []string{"create_lun", "create_target"}) {
		t.Errorf("sent %v, want the storage object then its target", got)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, csiCopy+".img"), 6); got != "before" {
		t.Errorf("the new volume starts with %q, want the data of the snapshot", got)
	}
	s.snapshots.Now = func() time.Time { return testkit.FixedNow().Add(time.Minute) }
	if status, body = s.send(t, http.MethodPost, "ext/luns/"+s.serial(t, csiVolume)+"/snapshots", "", nil); status != http.StatusOK {
		t.Fatalf("snapshot by hand: got %d %s", status, body)
	}
	byHand := `{"sizeBytes":1048576,"source":{"volume":"` + csiVolume + `","snapshot":"20261224T120100Z"}}`
	if status, body = s.as(t, http.MethodPut, "volumes/pvc-by-hand", byHand); status != http.StatusOK || testkit.ReadStart(t, filepath.Join(s.lunDir, "pvc-by-hand.img"), 6) != "after!" {
		t.Errorf("from a snapshot taken in Drive: got %d %s", status, body)
	}
}

// TestCSIVolumeFromSnapshotRefusals checks the sources a new volume is refused.
func TestCSIVolumeFromSnapshotRefusals(t *testing.T) {
	s := newCSISetup(t)
	s.as(t, http.MethodPut, "volumes/"+csiVolume, volumeBody)
	s.as(t, http.MethodPut, "volumes/pvc-other", volumeBody)
	s.as(t, http.MethodPut, csiSnapshotPath, "")
	ops := len(s.lio.Ops)
	for name, c := range map[string]struct {
		size, volume, snapshot string
		want                   int
	}{
		"another size":              {"2097152", csiVolume, csiSnapshot, http.StatusBadRequest},
		"unknown snapshot":          {"1048576", csiVolume, "snapshot-none", http.StatusNotFound},
		"snapshot of another":       {"1048576", "pvc-other", csiSnapshot, http.StatusNotFound},
		"unknown volume":            {"1048576", "pvc-none", csiSnapshot, http.StatusNotFound},
		"LUN of Drive":              {"1048576", "vm1", csiSnapshot, http.StatusBadRequest},
		"snapshot that is a path":   {"1048576", csiVolume, "../" + csiVolume, http.StatusBadRequest},
		"unknown snapshot of Drive": {"1048576", csiVolume, "20200101T000000Z", http.StatusNotFound},
	} {
		body := `{"sizeBytes":` + c.size + `,"source":{"volume":"` + c.volume + `","snapshot":"` + c.snapshot + `"}}`
		if status, answer := s.as(t, http.MethodPut, "volumes/"+csiCopy, body); status != c.want {
			t.Errorf("%s: got %d %s, want %d", name, status, answer, c.want)
		}
	}
	s.reserve(9)
	body := `{"sizeBytes":1048576,"source":{"volume":"` + csiVolume + `","snapshot":"` + csiSnapshot + `"}}`
	if status, answer := s.as(t, http.MethodPut, "volumes/"+csiCopy, body); status != http.StatusConflict {
		t.Errorf("under the reserve: got %d %s, want 409", status, answer)
	}
	if len(s.lio.Ops) != ops || len(s.images(t)) != 3 {
		t.Errorf("sent %v, images %v, want no change", s.lio.Ops[ops:], s.images(t))
	}
}

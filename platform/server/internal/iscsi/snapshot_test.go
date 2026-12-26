package iscsi

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/hostgroup"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/lio"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	snapshotsPath = "ext/luns/serial-db1/snapshots"
	testSnapshot  = "20261224T120000Z"
	restoreBody   = `{"name":"db2","hostGroupIds":[]}`
)

// copyStart stands in for the reflink copy, which needs btrfs: it copies the
// first block of src, where the tests write, and gives dst the size of src.
func copyStart(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.CopyN(out, in, 4096); err != nil {
		return err
	}
	if err := out.Truncate(info.Size()); err != nil {
		return err
	}
	return out.Sync()
}

// snapshotSetup is a service with one LUN, db1, that holds "before".
func snapshotSetup(t *testing.T) writeSetup {
	t.Helper()
	s := newWriteSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	testkit.WriteStart(t, filepath.Join(s.lunDir, "db1.img"), "before")
	return s
}

// TestSnapshotThenRestore checks that a snapshot keeps the data of its instant
// and comes back as a new LUN, while the original goes on.
func TestSnapshotThenRestore(t *testing.T) {
	s := snapshotSetup(t)
	image := filepath.Join(s.lunDir, "db1.img")
	want := `{"id":"` + testSnapshot + `","createdAt":"2026-12-24T12:00:00Z","sizeBytes":1000000000,"scheduled":false}`
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK || answer != want {
		t.Fatalf("snapshot: got %d %s, want 200 %s", status, answer, want)
	}
	testkit.WriteStart(t, image, "after!")
	if status, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil); status != http.StatusOK || answer != `{"snapshots":[`+want+`]}` {
		t.Errorf("list: got %d %s", status, answer)
	}

	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/restore", restoreBody, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"name":"db2"`) || !strings.Contains(answer, `"id":"serial-db2"`) {
		t.Fatalf("restore: got %d %s, want the new LUN", status, answer)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, "db2.img"), 6); got != "before" {
		t.Errorf("restored LUN holds %q, want the data of the snapshot", got)
	}
	if got := testkit.ReadStart(t, image, 6); got != "after!" {
		t.Errorf("original LUN holds %q after the restore, want it untouched", got)
	}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_lun", "create_lun"}) {
		t.Errorf("sent %v", s.lio.Ops)
	}
	if s.lio.Params["write_back"] != true || s.lio.Params["size"] != int64(1000000000) {
		t.Errorf("restored with %v, want the cache setting and the size of the original", s.lio.Params)
	}
	if !strings.Contains(s.journal.String(), "level=INFO msg=applied method=POST path="+web.APIPrefix+snapshotsPath+" user=") {
		t.Errorf("snapshot missing from the journal: %s", s.journal.String())
	}
}

// TestSnapshotRefusals checks every refused snapshot call, and that it changes nothing.
func TestSnapshotRefusals(t *testing.T) {
	one := snapshotsPath + "/" + testSnapshot
	viewer := map[string]string{"X-UserRole": "viewer"}
	cases := []struct {
		name, method, path, body string
		headers                  map[string]string
		status                   int
	}{
		{"second snapshot in one second", http.MethodPost, snapshotsPath, "", nil, http.StatusConflict},
		{"snapshot by a viewer", http.MethodPost, snapshotsPath, "", viewer, http.StatusForbidden},
		{"snapshot of an unknown LUN", http.MethodPost, "ext/luns/nope/snapshots", "", nil, http.StatusNotFound},
		{"snapshot of an image kept elsewhere", http.MethodPost, "ext/luns/" + testkit.Serial + "/snapshots", "", nil, http.StatusConflict},
		{"delete with a bad identifier", http.MethodDelete, snapshotsPath + "/yesterday", "", nil, http.StatusBadRequest},
		{"delete an unknown snapshot", http.MethodDelete, snapshotsPath + "/20200101T000000Z", "", nil, http.StatusNotFound},
		{"delete by a viewer", http.MethodDelete, one, "", viewer, http.StatusForbidden},
		{"restore of an unknown LUN", http.MethodPost, "ext/luns/nope/snapshots/" + testSnapshot + "/restore", restoreBody, nil, http.StatusNotFound},
		{"restore an unknown snapshot", http.MethodPost, snapshotsPath + "/20200101T000000Z/restore", restoreBody, nil, http.StatusNotFound},
		{"restore without a body", http.MethodPost, one + "/restore", "", nil, http.StatusBadRequest},
		{"restore under a bad name", http.MethodPost, one + "/restore", `{"name":"../db2"}`, nil, http.StatusBadRequest},
		{"restore under a used name", http.MethodPost, one + "/restore", `{"name":"db1"}`, nil, http.StatusConflict},
		{"restore to an unknown host group", http.MethodPost, one + "/restore", `{"name":"db2","hostGroupIds":["nope"]}`, nil, http.StatusBadRequest},
	}
	s := snapshotSetup(t)
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	for _, c := range cases {
		if status, answer := s.send(t, c.method, c.path, c.body, c.headers); status != c.status {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.status)
		}
	}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_lun"}) || !reflect.DeepEqual(s.images(t), []string{snapshotDir, "db1.img"}) {
		t.Errorf("a refused call changed something: %v %v", s.lio.Ops, s.images(t))
	}
	if status, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil); strings.Count(answer, `"id"`) != 1 {
		t.Errorf("list after the refusals: got %d %s, want one snapshot", status, answer)
	}
}

// TestSnapshotNeedsRoom checks that no copy is made when the volume could not
// hold a rewrite of the data it shares.
func TestSnapshotNeedsRoom(t *testing.T) {
	s := snapshotSetup(t)
	vol(s.wr).free = func(string) (int64, error) { return 1, nil }
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusConflict || !strings.Contains(answer, "free space") {
		t.Errorf("snapshot on a full volume: got %d %s, want 409", status, answer)
	}
	vol(s.wr).free = storage.FreeBytes
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	vol(s.wr).free = func(string) (int64, error) { return 1, nil }
	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/restore", restoreBody, nil)
	if status != http.StatusConflict || !strings.Contains(answer, "free space") {
		t.Errorf("restore on a full volume: got %d %s, want 409", status, answer)
	}
	vol(s.wr).free = func(string) (int64, error) { return 0, errors.New("volume gone") }
	if status, _ := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/restore", restoreBody, nil); status != http.StatusInternalServerError {
		t.Errorf("unreadable free space: got %d, want 500", status)
	}
	if !reflect.DeepEqual(s.images(t), []string{snapshotDir, "db1.img"}) {
		t.Errorf("a refused restore left an image: %v", s.images(t))
	}
}

// TestRestoreLeavesNoImageOnFailure checks that a restore LIO refuses, or
// that cannot be copied, leaves nothing behind.
func TestRestoreLeavesNoImageOnFailure(t *testing.T) {
	s := snapshotSetup(t)
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	restore := snapshotsPath + "/" + testSnapshot + "/restore"
	s.lio.Fail = "create_lun"
	if status, _ := s.send(t, http.MethodPost, restore, restoreBody, nil); status != http.StatusInternalServerError {
		t.Errorf("restore refused by LIO: got %d, want 500", status)
	}
	s.lio.Fail = ""
	vol(s.wr).clone = func(string, string) error { return errors.New("not a btrfs volume") }
	if status, _ := s.send(t, http.MethodPost, restore, restoreBody, nil); status != http.StatusInternalServerError {
		t.Errorf("restore that cannot be copied: got %d, want 500", status)
	}
	if status, _ := s.send(t, http.MethodPost, "ext/luns/serial-db1/snapshots", "", nil); status != http.StatusInternalServerError {
		t.Errorf("snapshot that cannot be copied: got %d, want 500", status)
	}
	if !reflect.DeepEqual(s.images(t), []string{snapshotDir, "db1.img"}) {
		t.Errorf("a failed restore left an image: %v", s.images(t))
	}
}

// TestSnapshotsAreListedWithoutWrites checks the list on a service that
// applies no change, and that it shows snapshot images only.
func TestSnapshotsAreListedWithoutWrites(t *testing.T) {
	root := testkit.FakeLIO(t)
	image, err := lio.ReadTrimmed(filepath.Join(root, "core", "fileio_0", "vm1", "udev_path"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(image), snapshotDir, "vm1")
	for _, name := range []string{testSnapshot + ".img", "notes.txt", "copy-of-monday.img"} {
		testkit.Put(t, filepath.Join(dir, name), "data")
	}
	srv, _ := testServer(t, root, oneNIC)
	path := web.APIPrefix + "ext/luns/" + testkit.Serial + "/snapshots"
	want := `{"snapshots":[{"id":"` + testSnapshot + `","createdAt":"2026-12-24T12:00:00Z","sizeBytes":5,"scheduled":false}]}`
	if status, answer := do(t, srv, http.MethodGet, path, "", testkit.User); status != http.StatusOK || answer != want {
		t.Errorf("list: got %d %s, want 200 %s", status, answer, want)
	}
	if status, _ := do(t, srv, http.MethodGet, web.APIPrefix+"ext/luns/nope/snapshots", "", testkit.User); status != http.StatusNotFound {
		t.Errorf("unknown LUN: got %d, want 404", status)
	}
	if status, _ := do(t, srv, http.MethodPost, path, "", testkit.User); status != http.StatusNotImplemented {
		t.Errorf("snapshot without writes: got %d, want 501", status)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if status, _ := do(t, srv, http.MethodGet, path, "", testkit.User); os.Geteuid() != 0 && status != http.StatusInternalServerError {
		t.Errorf("unreadable snapshot directory: got %d, want 500", status)
	}
}

// copyOver stands in for the reflink over an existing image, which needs
// btrfs: it copies the first block of src into dst, which must exist.
func copyOver(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.CopyN(out, in, 4096); err != nil {
		return err
	}
	return out.Sync()
}

// revertSetup is a service with one LUN, db1, exported by the test host
// group. A snapshot holds "before", the LUN holds "after!", and one minute
// has passed since the snapshot.
func revertSetup(t *testing.T) writeSetup {
	t.Helper()
	s := newWriteSetup(t)
	body := strings.Replace(lunBody, `"hostGroupIds":[]`, `"hostGroupIds":["`+hostgroup.ID(testkit.Target)+`"]`, 1)
	if status, answer := s.send(t, http.MethodPost, "luns", body, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	image := filepath.Join(s.lunDir, "db1.img")
	testkit.WriteStart(t, image, "before")
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	testkit.WriteStart(t, image, "after!")
	s.wr.now = func() time.Time { return testkit.FixedNow().Add(time.Minute) }
	return s
}

// TestRevertPutsTheLUNBack checks that a revert gives the LUN the data of the
// snapshot, keeps what it replaces as a new snapshot, and leaves LIO alone.
func TestRevertPutsTheLUNBack(t *testing.T) {
	s := revertSetup(t)
	const kept = "20261224T120100Z"
	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `"kept":{"id":"`+kept+`"`) {
		t.Fatalf("revert: got %d %s, want 200 naming the snapshot kept", status, answer)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "before" {
		t.Errorf("LUN holds %q after the revert, want the data of the snapshot", got)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, snapshotDir, "db1", kept+".img"), 6); got != "after!" {
		t.Errorf("snapshot kept holds %q, want what the LUN held before the revert", got)
	}
	if !reflect.DeepEqual(s.lio.Ops, []string{"create_lun"}) {
		t.Errorf("sent %v, want no change to LIO", s.lio.Ops)
	}
	if status, answer := s.send(t, http.MethodGet, "luns", "", nil); !strings.Contains(answer, `"id":"serial-db1"`) || !strings.Contains(answer, hostgroup.ID(testkit.Target)) {
		t.Errorf("LUN after the revert: got %d %s, want its identifier and its host group", status, answer)
	}
}

// TestRevertRefusals checks every refused revert, and that it changes nothing.
func TestRevertRefusals(t *testing.T) {
	revert := snapshotsPath + "/" + testSnapshot + "/revert"
	session := func(t *testing.T, s writeSetup) {
		testkit.Put(t, filepath.Join(s.lio.Root, "iscsi", testkit.Target, lio.PortalGroup, "acls", testkit.Host, "info"), "InitiatorName: "+testkit.Host)
	}
	cases := []struct {
		name, path string
		headers    map[string]string
		arrange    func(t *testing.T, s writeSetup)
		status     int
		says       string
	}{
		{"by a viewer", revert, map[string]string{"X-UserRole": "viewer"}, nil, http.StatusForbidden, ""},
		{"of an unknown LUN", "ext/luns/nope/snapshots/" + testSnapshot + "/revert", nil, nil, http.StatusNotFound, ""},
		{"to an unknown snapshot", snapshotsPath + "/20200101T000000Z/revert", nil, nil, http.StatusNotFound, ""},
		{"to a bad identifier", snapshotsPath + "/yesterday/revert", nil, nil, http.StatusBadRequest, ""},
		{"while a host is connected", revert, nil, session, http.StatusConflict, testkit.Host},
		{"on a full volume", revert, nil, func(_ *testing.T, s writeSetup) {
			vol(s.wr).free = func(string) (int64, error) { return 1, nil }
		}, http.StatusConflict, "free space"},
		{"in the second of a snapshot", revert, nil, func(_ *testing.T, s writeSetup) { s.wr.now = testkit.FixedNow }, http.StatusConflict, "this second"},
		{"to a snapshot of another size", revert, nil, func(t *testing.T, s writeSetup) {
			if err := os.Truncate(filepath.Join(s.lunDir, snapshotDir, "db1", testSnapshot+".img"), 4096); err != nil {
				t.Fatal(err)
			}
		}, http.StatusConflict, "size"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := revertSetup(t)
			if c.arrange != nil {
				c.arrange(t, s)
			}
			status, answer := s.send(t, http.MethodPost, c.path, "", c.headers)
			if status != c.status || !strings.Contains(answer, c.says) {
				t.Errorf("got %d %s, want %d saying %q", status, answer, c.status, c.says)
			}
			if got := testkit.ReadStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "after!" || len(s.lio.Ops) != 1 {
				t.Errorf("a refused revert changed something: LUN holds %q, sent %v", got, s.lio.Ops)
			}
			if status, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil); strings.Count(answer, `"id"`) != 1 {
				t.Errorf("snapshots after the refusal: got %d %s, want one", status, answer)
			}
		})
	}
}

// TestRevertThatCannotBeWritten checks that a revert whose write fails
// leaves the LUN as it was.
func TestRevertThatCannotBeWritten(t *testing.T) {
	s := revertSetup(t)
	vol(s.wr).overwrite = func(string, string) error { return errors.New("not a btrfs volume") }
	if status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil); status != http.StatusInternalServerError {
		t.Errorf("got %d %s, want 500", status, answer)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "after!" || len(s.lio.Ops) != 1 {
		t.Errorf("LUN holds %q after %v, want it and LIO as before", got, s.lio.Ops)
	}
}

// TestSnapshotBeforeStop checks that a stop of the NAS leaves a snapshot of
// every LUN, keeps the last three of them, and never deletes the others.
func TestSnapshotBeforeStop(t *testing.T) {
	s := revertSetup(t)
	const route = "ext/snapshots/before-stop"
	for minute := 1; minute <= 4; minute++ {
		at := testkit.FixedNow().Add(time.Duration(minute) * time.Minute)
		s.wr.now = func() time.Time { return at }
		status, answer := s.send(t, http.MethodPost, route, "", nil)
		if status != http.StatusOK || answer != `{"failed":{},"taken":["db1"]}` {
			t.Fatalf("stop %d: got %d %s, want the LUN taken", minute, status, answer)
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.lunDir, snapshotDir, "db1"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{testSnapshot + ".img", "20261224T120200Z-stop.img", "20261224T120300Z-stop.img", "20261224T120400Z-stop.img"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("snapshots %v, want the one taken by hand and the last three stops %v", names, want)
	}
	if _, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil); !strings.Contains(answer, `"id":"20261224T120400Z-stop","createdAt":"2026-12-24T12:04:00Z","sizeBytes":1000000000,"scheduled":false,"beforeStop":true`) {
		t.Errorf("list %s does not tell the snapshots of a stop", answer)
	}
	if status, _ := s.send(t, http.MethodPost, snapshotsPath+"/20261224T120400Z-stop/revert", "", nil); status != http.StatusConflict && status != http.StatusOK {
		t.Errorf("revert to a snapshot of a stop: got %d, want it found", status)
	}
	reserve(s.wr, 9)
	status, answer := s.send(t, http.MethodPost, route, "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `"failed":{"db1":"not enough free space`) || !strings.Contains(answer, `"taken":[]`) {
		t.Errorf("stop on a full volume: got %d %s, want the LUN failed and the stop not held up", status, answer)
	}
	if status, _ := s.send(t, http.MethodPost, route, "", map[string]string{"X-UserRole": "viewer"}); status != http.StatusForbidden {
		t.Errorf("by a viewer: got %d, want 403", status)
	}
}

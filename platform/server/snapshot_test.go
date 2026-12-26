package main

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

// writeStart writes text at the start of an image and keeps its size.
func writeStart(t *testing.T, file, text string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(text), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// readStart returns the first bytes of an image.
func readStart(t *testing.T, file string, length int) string {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	start := make([]byte, length)
	if _, err := io.ReadFull(f, start); err != nil {
		t.Fatal(err)
	}
	return string(start)
}

// snapshotSetup is a service with one LUN, db1, that holds "before".
func snapshotSetup(t *testing.T) writeSetup {
	t.Helper()
	s := newWriteSetup(t)
	if status, answer := s.send(t, http.MethodPost, "luns", lunBody, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	writeStart(t, filepath.Join(s.lunDir, "db1.img"), "before")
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
	writeStart(t, image, "after!")
	if status, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil); status != http.StatusOK || answer != `{"snapshots":[`+want+`]}` {
		t.Errorf("list: got %d %s", status, answer)
	}

	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/restore", restoreBody, nil)
	if status != http.StatusOK || !strings.Contains(answer, `"name":"db2"`) || !strings.Contains(answer, `"id":"serial-db2"`) {
		t.Fatalf("restore: got %d %s, want the new LUN", status, answer)
	}
	if got := readStart(t, filepath.Join(s.lunDir, "db2.img"), 6); got != "before" {
		t.Errorf("restored LUN holds %q, want the data of the snapshot", got)
	}
	if got := readStart(t, image, 6); got != "after!" {
		t.Errorf("original LUN holds %q after the restore, want it untouched", got)
	}
	if !reflect.DeepEqual(s.lio.ops, []string{"create_lun", "create_lun"}) {
		t.Errorf("sent %v", s.lio.ops)
	}
	if s.lio.params["write_back"] != true || s.lio.params["size"] != int64(1000000000) {
		t.Errorf("restored with %v, want the cache setting and the size of the original", s.lio.params)
	}
	if !strings.Contains(s.journal.String(), "INFO applied POST "+apiPrefix+snapshotsPath+" user=") {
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
		{"snapshot of an image kept elsewhere", http.MethodPost, "ext/luns/" + testSerial + "/snapshots", "", nil, http.StatusConflict},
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
	if !reflect.DeepEqual(s.lio.ops, []string{"create_lun"}) || !reflect.DeepEqual(s.images(t), []string{snapshotDir, "db1.img"}) {
		t.Errorf("a refused call changed something: %v %v", s.lio.ops, s.images(t))
	}
	if status, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil); strings.Count(answer, `"id"`) != 1 {
		t.Errorf("list after the refusals: got %d %s, want one snapshot", status, answer)
	}
}

// TestSnapshotNeedsRoom checks that no copy is made when the volume could not
// hold a rewrite of the data it shares.
func TestSnapshotNeedsRoom(t *testing.T) {
	s := snapshotSetup(t)
	s.wr.free = func(string) (int64, error) { return 1, nil }
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusConflict || !strings.Contains(answer, "free space") {
		t.Errorf("snapshot on a full volume: got %d %s, want 409", status, answer)
	}
	s.wr.free = freeBytes
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	s.wr.free = func(string) (int64, error) { return 1, nil }
	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/restore", restoreBody, nil)
	if status != http.StatusConflict || !strings.Contains(answer, "free space") {
		t.Errorf("restore on a full volume: got %d %s, want 409", status, answer)
	}
	s.wr.free = func(string) (int64, error) { return 0, errors.New("volume gone") }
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
	s.lio.fail = "create_lun"
	if status, _ := s.send(t, http.MethodPost, restore, restoreBody, nil); status != http.StatusInternalServerError {
		t.Errorf("restore refused by LIO: got %d, want 500", status)
	}
	s.lio.fail = ""
	s.wr.clone = func(string, string) error { return errors.New("not a btrfs volume") }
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
	root := fakeLIO(t)
	image, err := readTrimmed(filepath.Join(root, "core", "fileio_0", "vm1", "udev_path"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(image), snapshotDir, "vm1")
	for _, name := range []string{testSnapshot + ".img", "notes.txt", "copy-of-monday.img"} {
		put(t, filepath.Join(dir, name), "data")
	}
	srv, _ := testServer(t, root, oneNIC)
	path := apiPrefix + "ext/luns/" + testSerial + "/snapshots"
	want := `{"snapshots":[{"id":"` + testSnapshot + `","createdAt":"2026-12-24T12:00:00Z","sizeBytes":5,"scheduled":false}]}`
	if status, answer := do(t, srv, http.MethodGet, path, "", testUser); status != http.StatusOK || answer != want {
		t.Errorf("list: got %d %s, want 200 %s", status, answer, want)
	}
	if status, _ := do(t, srv, http.MethodGet, apiPrefix+"ext/luns/nope/snapshots", "", testUser); status != http.StatusNotFound {
		t.Errorf("unknown LUN: got %d, want 404", status)
	}
	if status, _ := do(t, srv, http.MethodPost, path, "", testUser); status != http.StatusNotImplemented {
		t.Errorf("snapshot without writes: got %d, want 501", status)
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if status, _ := do(t, srv, http.MethodGet, path, "", testUser); os.Geteuid() != 0 && status != http.StatusInternalServerError {
		t.Errorf("unreadable snapshot directory: got %d, want 500", status)
	}
}

// TestReflinkCopy checks the copy where the volume allows it, and that a copy
// the volume refuses leaves no file: the real sharing is checked on the NAS.
func TestReflinkCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "dst.img")
	put(t, src, "content")
	if err := reflinkCopy(filepath.Join(dir, "missing.img"), dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	if err := reflinkCopy(src, src); !errors.Is(err, os.ErrExist) {
		t.Errorf("existing destination: got %v, want exist", err)
	}
	if got := readStart(t, src, 7); got != "content" {
		t.Errorf("refused copy changed its destination: %q", got)
	}
	err := reflinkCopy(src, dst)
	_, statErr := os.Stat(dst)
	switch {
	case err == nil && readStart(t, dst, 7) != "content":
		t.Error("copy differs from its source")
	case err != nil && !errors.Is(statErr, os.ErrNotExist):
		t.Errorf("failed copy (%v) left a file behind: %v", err, statErr)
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
	body := strings.Replace(lunBody, `"hostGroupIds":[]`, `"hostGroupIds":["`+hostGroupID(testTarget)+`"]`, 1)
	if status, answer := s.send(t, http.MethodPost, "luns", body, nil); status != http.StatusOK {
		t.Fatalf("create: %d %s", status, answer)
	}
	image := filepath.Join(s.lunDir, "db1.img")
	writeStart(t, image, "before")
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	writeStart(t, image, "after!")
	s.wr.now = func() time.Time { return fixedNow().Add(time.Minute) }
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
	if got := readStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "before" {
		t.Errorf("LUN holds %q after the revert, want the data of the snapshot", got)
	}
	if got := readStart(t, filepath.Join(s.lunDir, snapshotDir, "db1", kept+".img"), 6); got != "after!" {
		t.Errorf("snapshot kept holds %q, want what the LUN held before the revert", got)
	}
	if !reflect.DeepEqual(s.lio.ops, []string{"create_lun"}) {
		t.Errorf("sent %v, want no change to LIO", s.lio.ops)
	}
	if status, answer := s.send(t, http.MethodGet, "luns", "", nil); !strings.Contains(answer, `"id":"serial-db1"`) || !strings.Contains(answer, hostGroupID(testTarget)) {
		t.Errorf("LUN after the revert: got %d %s, want its identifier and its host group", status, answer)
	}
}

// TestRevertRefusals checks every refused revert, and that it changes nothing.
func TestRevertRefusals(t *testing.T) {
	revert := snapshotsPath + "/" + testSnapshot + "/revert"
	session := func(t *testing.T, s writeSetup) {
		put(t, filepath.Join(s.lio.root, "iscsi", testTarget, portalGroup, "acls", testHost, "info"), "InitiatorName: "+testHost)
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
		{"while a host is connected", revert, nil, session, http.StatusConflict, testHost},
		{"on a full volume", revert, nil, func(_ *testing.T, s writeSetup) {
			s.wr.free = func(string) (int64, error) { return 1, nil }
		}, http.StatusConflict, "free space"},
		{"in the second of a snapshot", revert, nil, func(_ *testing.T, s writeSetup) { s.wr.now = fixedNow }, http.StatusConflict, "this second"},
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
			if got := readStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "after!" || len(s.lio.ops) != 1 {
				t.Errorf("a refused revert changed something: LUN holds %q, sent %v", got, s.lio.ops)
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
	s.wr.overwrite = func(string, string) error { return errors.New("not a btrfs volume") }
	if status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil); status != http.StatusInternalServerError {
		t.Errorf("got %d %s, want 500", status, answer)
	}
	if got := readStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "after!" || len(s.lio.ops) != 1 {
		t.Errorf("LUN holds %q after %v, want it and LIO as before", got, s.lio.ops)
	}
}

// TestReflinkOver checks that only an existing image is written over, and
// that a refused write leaves it as it was: the real sharing is checked on
// the NAS.
func TestReflinkOver(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "dst.img")
	put(t, src, "content")
	if err := reflinkOver(src, dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing destination: got %v, want not exist", err)
	}
	put(t, dst, "present")
	if err := reflinkOver(filepath.Join(dir, "missing.img"), dst); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: got %v, want not exist", err)
	}
	want := "content"
	if err := reflinkOver(src, dst); err != nil {
		want = "present"
	}
	if got := readStart(t, dst, 7); got != want {
		t.Errorf("destination holds %q, want %q", got, want)
	}
}

// TestSnapshotBeforeStop checks that a stop of the NAS leaves a snapshot of
// every LUN, keeps the last three of them, and never deletes the others.
func TestSnapshotBeforeStop(t *testing.T) {
	s := revertSetup(t)
	const route = "ext/snapshots/before-stop"
	for minute := 1; minute <= 4; minute++ {
		at := fixedNow().Add(time.Duration(minute) * time.Minute)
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

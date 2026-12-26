package iscsi

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi/unifitest"
)

const testVolumeBytes = int64(100) << 30

// reserve gives the writer the default reserve, on a volume that has the
// given share of its space free.
func reserve(wr *writer, freePercent int64) {
	wr.reserve = spaceReserve{warnPercent: 15, blockPercent: 10}
	wr.capacity = func(string) (int64, error) { return testVolumeBytes, nil }
	wr.free = func(string) (int64, error) { return testVolumeBytes / 100 * freePercent, nil }
}

// TestSpaceStates checks the state the pages read at each side of the two
// thresholds, for the volume of the LUNs and for the shared drives.
func TestSpaceStates(t *testing.T) {
	s := newBackupSetup(t)
	for percent, state := range map[int64]string{50: spaceOK, 15: spaceOK, 14: spaceLow, 10: spaceLow, 9: spaceBlocked, 0: spaceBlocked} {
		reserve(s.wr, percent)
		status, answer := s.send(t, http.MethodGet, "ext/space", "", nil)
		want := `"warnPercent":15,"blockPercent":10,"state":"` + state + `"`
		if status != http.StatusOK || strings.Count(answer, want) != 2 || !strings.Contains(answer, `"luns":{`) || !strings.Contains(answer, `"sharedDrives":{`) {
			t.Errorf("%d%% free: got %d %s, want both volumes %s", percent, status, answer, state)
		}
	}
}

// TestSpaceWithoutBackups checks that a service without backup tasks tells
// the volume of the LUNs only.
func TestSpaceWithoutBackups(t *testing.T) {
	s := newWriteSetup(t)
	status, answer := s.send(t, http.MethodGet, "ext/space", "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `"state":"ok"`) || strings.Contains(answer, "sharedDrives") {
		t.Errorf("got %d %s, want the LUN volume alone, with no reserve", status, answer)
	}
}

// TestSpaceThatCannotBeRead checks that an unreadable volume is an error, not
// a volume with room.
func TestSpaceThatCannotBeRead(t *testing.T) {
	s := newBackupSetup(t)
	gone := func(string) (int64, error) { return 0, errors.New("volume gone") }
	s.wr.capacity = gone
	if status, _ := s.send(t, http.MethodGet, "ext/space", "", nil); status != http.StatusInternalServerError {
		t.Errorf("unreadable size: got %d, want 500", status)
	}
	s.wr.capacity = func(dir string) (int64, error) {
		if dir == s.shares {
			return 0, errors.New("volume gone")
		}
		return testVolumeBytes, nil
	}
	if status, _ := s.send(t, http.MethodGet, "ext/space", "", nil); status != http.StatusInternalServerError {
		t.Errorf("unreadable shared drives: got %d, want 500", status)
	}
	s.wr.capacity, s.wr.free = storage.TotalBytes, gone
	if status, _ := s.send(t, http.MethodGet, "ext/space", "", nil); status != http.StatusInternalServerError {
		t.Errorf("unreadable free space: got %d, want 500", status)
	}
	if _, err := storage.TotalBytes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("the size of the volume of a missing directory was read")
	}
}

// TestSnapshotUnderTheReserve checks that a snapshot is taken while the
// volume only warns, and refused once it is under the blocking threshold.
func TestSnapshotUnderTheReserve(t *testing.T) {
	s := revertSetup(t)
	reserve(s.wr, 12)
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot at 12%% free: got %d %s, want 200", status, answer)
	}
	reserve(s.wr, 9)
	status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil)
	if status != http.StatusConflict || !strings.Contains(answer, "stop under 10%") {
		t.Errorf("snapshot at 9%% free: got %d %s, want 409 naming the threshold", status, answer)
	}
	if status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/restore", `{"name":"db2","hostGroupIds":[]}`, nil); status != http.StatusConflict {
		t.Errorf("restore at 9%% free: got %d %s, want 409", status, answer)
	}
}

// TestRevertUnderTheReserve checks that a revert still goes through under the
// blocking threshold, without the snapshot that would undo it.
func TestRevertUnderTheReserve(t *testing.T) {
	s := revertSetup(t)
	reserve(s.wr, 9)
	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `"kept":null`) {
		t.Fatalf("revert at 9%% free: got %d %s, want 200 with no snapshot kept", status, answer)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "before" {
		t.Errorf("LUN holds %q after the revert, want the data of the snapshot", got)
	}
	taken, err := os.ReadDir(filepath.Join(s.lunDir, snapshotDir, "db1"))
	if err != nil || len(taken) != 1 {
		t.Errorf("snapshots after the revert: %v %v, want the one reverted to", taken, err)
	}
	if logged := s.journal.String(); !strings.Contains(logged, `level=WARN msg="revert without a safety snapshot: the volume is under its reserve" lun=db1`) {
		t.Errorf("the journal must tell the revert kept nothing: %s", logged)
	}
	s.wr.free = func(string) (int64, error) { return 0, errors.New("volume gone") }
	if status, _ := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil); status != http.StatusInternalServerError {
		t.Errorf("revert on an unreadable volume: got %d, want 500", status)
	}
}

// TestBackupUnderTheReserve checks that no copy starts on a shared drive that
// is under the blocking threshold.
func TestBackupUnderTheReserve(t *testing.T) {
	s := newBackupSetup(t)
	id := s.task(t, backupBody)
	reserve(s.wr, 9)
	status, answer := s.send(t, http.MethodPost, backupTasksPath+"/"+id+"/run", "", nil)
	if status != http.StatusConflict || !strings.Contains(answer, "stop under 10%") || len(s.copies(t)) != 0 {
		t.Errorf("run at 9%% free: got %d %s, want 409 and no copy", status, answer)
	}
}

// TestReserveThresholds checks which thresholds the service starts with.
func TestReserveThresholds(t *testing.T) {
	for _, r := range []spaceReserve{{15, 10}, {0, 0}, {90, 90}} {
		if err := r.validate(); err != nil {
			t.Errorf("%+v refused: %v", r, err)
		}
	}
	for _, r := range []spaceReserve{{10, 15}, {15, -1}, {95, 10}} {
		if err := r.validate(); err == nil {
			t.Errorf("%+v accepted", r)
		}
	}
	s := validSettings(t)
	s.SpaceWarn, s.SpaceBlock = 5, 10
	if err := s.validate(); err == nil || !strings.Contains(err.Error(), "-space-block-percent") {
		t.Errorf("settings that block before they warn: got %v, want a refusal", err)
	}
}

// TestWatchSpace checks that a volume that fills up is told once per
// threshold, and not again while it stays there or gets room back.
func TestWatchSpace(t *testing.T) {
	f := unifitest.NewUniFiOS(t)
	s := newWriteSetup(t)
	s.wr.alarms = unifitest.Notifier(t, f)
	look := func(percent int64) []string {
		reserve(s.wr, percent)
		s.wr.watchSpace()
		s.wr.alarms.Pending.Wait()
		return f.Asked("/alarms/events")
	}
	if got := look(50); len(got) != 0 {
		t.Errorf("room: %v, want no alarm", got)
	}
	if got := look(12); len(got) != 1 || !strings.Contains(got[0], `"id":"lun.volume.low"`) || !strings.Contains(got[0], "stop under 10% free") {
		t.Errorf("under 15%%: %v, want the alarm of a volume almost full", got)
	}
	if got := look(11); len(got) != 0 {
		t.Errorf("still under 15%%: %v, want no second alarm", got)
	}
	if got := look(9); len(got) != 1 || !strings.Contains(got[0], `"id":"lun.volume.full"`) {
		t.Errorf("under 10%%: %v, want the alarm of a full volume", got)
	}
	if got := look(12); len(got) != 0 {
		t.Errorf("back over 10%%: %v, want no alarm", got)
	}
	s.wr.free = func(string) (int64, error) { return 0, errors.New("volume gone") }
	s.wr.watchSpace()
	if got := f.Asked("/alarms/events"); len(got) != 0 {
		t.Errorf("unreadable volume: %v, want no alarm", got)
	}
}

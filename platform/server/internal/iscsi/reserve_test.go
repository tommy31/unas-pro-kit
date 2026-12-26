package iscsi

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

const testVolumeBytes = int64(100) << 30

// reserve gives the writer the default reserve, on a volume that has the
// given share of its space free.
func reserve(wr *writer, freePercent int64) {
	wr.space.Reserve = space.Reserve{WarnPercent: 15, BlockPercent: 10}
	vol(wr).capacity = func(string) (int64, error) { return testVolumeBytes, nil }
	vol(wr).free = func(string) (int64, error) { return testVolumeBytes / 100 * freePercent, nil }
}

// TestSpaceStates checks that the service serves the space of the volume of
// the LUNs and of the shared drives, against the reserve it was given.
func TestSpaceStates(t *testing.T) {
	s := newBackupSetup(t)
	for percent, state := range map[int64]string{50: space.OK, 14: space.Low, 9: space.Blocked} {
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
	vol(s.wr).free = func(string) (int64, error) { return 0, errors.New("volume gone") }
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

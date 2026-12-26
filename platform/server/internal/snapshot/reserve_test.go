package snapshot

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
)

// TestSnapshotUnderTheReserve checks that a snapshot is taken while the
// volume only warns, and refused once it is under the blocking threshold.
func TestSnapshotUnderTheReserve(t *testing.T) {
	s := revertSetup(t)
	s.reserve(12)
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot at 12%% free: got %d %s, want 200", status, answer)
	}
	s.reserve(9)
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
	s.reserve(9)
	status, answer := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil)
	if status != http.StatusOK || !strings.Contains(answer, `"kept":null`) {
		t.Fatalf("revert at 9%% free: got %d %s, want 200 with no snapshot kept", status, answer)
	}
	if got := testkit.ReadStart(t, filepath.Join(s.lunDir, "db1.img"), 6); got != "before" {
		t.Errorf("LUN holds %q after the revert, want the data of the snapshot", got)
	}
	taken, err := os.ReadDir(filepath.Join(s.lunDir, Dir, "db1"))
	if err != nil || len(taken) != 1 {
		t.Errorf("snapshots after the revert: %v %v, want the one reverted to", taken, err)
	}
	if logged := s.journal.String(); !strings.Contains(logged, `level=WARN msg="revert without a safety snapshot: the volume is under its reserve" lun=db1`) {
		t.Errorf("the journal must tell the revert kept nothing: %s", logged)
	}
	s.volume.free = func(string) (int64, error) { return 0, errors.New("volume gone") }
	if status, _ := s.send(t, http.MethodPost, snapshotsPath+"/"+testSnapshot+"/revert", "", nil); status != http.StatusInternalServerError {
		t.Errorf("revert on an unreadable volume: got %d, want 500", status)
	}
}

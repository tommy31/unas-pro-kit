package iscsi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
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

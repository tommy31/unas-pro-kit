package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/space"
)

const testVolumeBytes = int64(100) << 30

// reserve gives the service the default reserve, on a volume that has the
// given share of its space free.
func reserve(s writeSetup, freePercent int64) {
	s.svc.space.Reserve = space.Reserve{WarnPercent: 15, BlockPercent: 10}
	s.volume.Total = func(string) (int64, error) { return testVolumeBytes, nil }
	s.volume.Free = func(string) (int64, error) { return testVolumeBytes / 100 * freePercent, nil }
}

// TestSpaceStates checks that the service serves the space of the volume of
// the LUNs and of the shared drives, against the reserve it was given.
func TestSpaceStates(t *testing.T) {
	s := newWriteSetup(t)
	for percent, state := range map[int64]string{50: space.OK, 14: space.Low, 9: space.Blocked} {
		reserve(s, percent)
		status, answer := s.send(t, http.MethodGet, "ext/space", "", nil)
		want := `"warnPercent":15,"blockPercent":10,"state":"` + state + `"`
		if status != http.StatusOK || strings.Count(answer, want) != 2 || !strings.Contains(answer, `"luns":{`) || !strings.Contains(answer, `"sharedDrives":{`) {
			t.Errorf("%d%% free: got %d %s, want both volumes %s", percent, status, answer, state)
		}
	}
}

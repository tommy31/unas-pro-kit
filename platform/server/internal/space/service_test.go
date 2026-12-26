package space

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/unifi"
)

const volumeBytes = int64(100) << 30

// fakeVolume is a volume of 100 GiB with a given share free, or one that
// cannot be read for the directories it is told.
type fakeVolume struct {
	freePercent int64
	gone        map[string]bool
	noFree      bool
}

func (v *fakeVolume) FreeBytes(dir string) (int64, error) {
	if v.noFree {
		return 0, errors.New("volume gone")
	}
	return volumeBytes / 100 * v.freePercent, nil
}

func (v *fakeVolume) TotalBytes(dir string) (int64, error) {
	if v.gone[dir] {
		return 0, errors.New("volume gone")
	}
	return volumeBytes, nil
}

// raised keeps the events a service raised.
type raised struct{ events []string }

// Raise records the event.
func (r *raised) Raise(id, body string) { r.events = append(r.events, id+": "+body) }

// newService returns a service with the default reserve of the NAS.
func newService(v *fakeVolume, told *raised) *Service {
	return &Service{Volume: v, Reserve: Reserve{WarnPercent: 15, BlockPercent: 10}, Notify: told, LunDir: "/luns"}
}

// TestStatesAtEachSideOfTheThresholds checks the state of a volume at each
// side of the two thresholds, and that only a blocked volume refuses a copy.
func TestStatesAtEachSideOfTheThresholds(t *testing.T) {
	v := &fakeVolume{}
	s := newService(v, &raised{})
	for percent, state := range map[int64]string{50: OK, 15: OK, 14: Low, 10: Low, 9: Blocked, 0: Blocked} {
		v.freePercent = percent
		u, err := s.Of("/luns")
		if err != nil || u.State != state || u.WarnPercent != 15 || u.BlockPercent != 10 {
			t.Errorf("%d%% free: got %+v, %v, want %s", percent, u, err, state)
		}
		err = s.Check("/luns")
		if refused := err != nil; refused != (state == Blocked) {
			t.Errorf("%d%% free: Check = %v", percent, err)
		}
		if err != nil && !strings.Contains(err.Error(), "stop under 10%") {
			t.Errorf("the refusal must name the threshold: %v", err)
		}
	}
	s.Reserve = Reserve{}
	v.freePercent = 0
	if err := s.Check("/luns"); err != nil {
		t.Errorf("no reserve: Check = %v, want nothing refused", err)
	}
}

// TestUnreadableVolumeIsAnError checks that a volume that cannot be read is
// an error, not a volume with room.
func TestUnreadableVolumeIsAnError(t *testing.T) {
	v := &fakeVolume{freePercent: 50, gone: map[string]bool{"/luns": true}}
	s := newService(v, &raised{})
	if _, err := s.Of("/luns"); err == nil {
		t.Error("unreadable size: want an error")
	}
	if err := s.Check("/luns"); err == nil {
		t.Error("unreadable size: Check must fail")
	}
	v.gone, v.noFree = nil, true
	if _, err := s.Of("/luns"); err == nil {
		t.Error("unreadable free space: want an error")
	}
}

// TestWatchTellsOncePerThreshold checks that a volume that fills up is told
// once per threshold, and not again while it stays there or gets room back.
func TestWatchTellsOncePerThreshold(t *testing.T) {
	journal := testkit.CaptureJournal(t)
	v, told := &fakeVolume{}, &raised{}
	s := newService(v, told)
	look := func(percent int64) []string {
		told.events = nil
		v.freePercent = percent
		s.Watch()
		return told.events
	}
	if got := look(50); len(got) != 0 {
		t.Errorf("room: %v, want no alarm", got)
	}
	if got := look(12); len(got) != 1 || !strings.HasPrefix(got[0], unifi.VolumeLow+": ") || !strings.Contains(got[0], "stop under 10% free") {
		t.Errorf("under 15%%: %v, want the alarm of a volume almost full", got)
	}
	if got := look(11); len(got) != 0 {
		t.Errorf("still under 15%%: %v, want no second alarm", got)
	}
	if got := look(9); len(got) != 1 || !strings.HasPrefix(got[0], unifi.VolumeFull+": ") {
		t.Errorf("under 10%%: %v, want the alarm of a full volume", got)
	}
	if got := look(12); len(got) != 0 {
		t.Errorf("back over 10%%: %v, want no alarm", got)
	}
	v.noFree = true
	if got := look(1); len(got) != 0 || !strings.Contains(journal.String(), "free space of the LUN volume unreadable") {
		t.Errorf("unreadable volume: %v, want no alarm and a line in the journal", got)
	}
}

// TestHandlerTellsTheVolumesInUse checks that the pages read the volume of
// the LUNs, the one of the shared drives only when backups go there, and a
// 500 when either cannot be read.
func TestHandlerTellsTheVolumesInUse(t *testing.T) {
	testkit.CaptureJournal(t)
	v := &fakeVolume{freePercent: 12}
	s := newService(v, &raised{})
	mux := http.NewServeMux()
	Handler{Space: s}.Routes(mux)
	get := func() (int, string) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, Route, nil))
		return w.Code, w.Body.String()
	}
	if status, answer := get(); status != http.StatusOK || !strings.Contains(answer, `"luns":{`) || !strings.Contains(answer, `"state":"low"`) || strings.Contains(answer, "sharedDrives") {
		t.Errorf("without backups: got %d %s, want the LUN volume alone", status, answer)
	}
	s.SharesDir = "/shares"
	if status, answer := get(); status != http.StatusOK || strings.Count(answer, `"warnPercent":15,"blockPercent":10,"state":"low"`) != 2 || !strings.Contains(answer, `"sharedDrives":{`) {
		t.Errorf("with backups: got %d %s, want both volumes", status, answer)
	}
	v.gone = map[string]bool{"/shares": true}
	if status, _ := get(); status != http.StatusInternalServerError {
		t.Errorf("unreadable shared drives: got %d, want 500", status)
	}
	v.gone = map[string]bool{"/luns": true}
	if status, _ := get(); status != http.StatusInternalServerError {
		t.Errorf("unreadable LUN volume: got %d, want 500", status)
	}
}

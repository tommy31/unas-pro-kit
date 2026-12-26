package iscsi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/storage"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/testkit"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

const (
	schedulePath = "ext/luns/serial-db1/snapshot-schedule"
	hourlyBody   = `{"enabled":true,"frequency":"hourly","minute":0,"keep":2}`
)

// at parses an instant of 2026 written as "12-24 13:00:10", in UTC.
func at(t *testing.T, text string) time.Time {
	t.Helper()
	instant, err := time.Parse("2006-01-02 15:04:05", "2026-"+text)
	if err != nil {
		t.Fatal(err)
	}
	return instant
}

// scheduleSetup is a service with one LUN, db1, and a clock the test moves.
type scheduleSetup struct {
	writeSetup
	clock  *time.Time
	clones *int
}

// newScheduleSetup starts the service at noon on 24 December 2026.
func newScheduleSetup(t *testing.T) scheduleSetup {
	t.Helper()
	s := scheduleSetup{writeSetup: snapshotSetup(t), clock: new(time.Time), clones: new(int)}
	*s.clock = testkit.FixedNow()
	s.wr.now = func() time.Time { return *s.clock }
	vol(s.wr).clone = func(src, dst string) error {
		*s.clones++
		return copyStart(src, dst)
	}
	return s
}

// tick moves the clock, lets the service take what is due, and returns the snapshots of db1.
func (s scheduleSetup) tick(t *testing.T, instant string) []string {
	t.Helper()
	*s.clock = at(t, instant)
	if err := s.wr.takeDue(); err != nil {
		t.Fatalf("at %s: %v", instant, err)
	}
	_, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil)
	var list struct {
		Snapshots []snapshotJSON `json:"snapshots"`
	}
	if err := json.Unmarshal([]byte(answer), &list); err != nil {
		t.Fatalf("list: %v: %s", err, answer)
	}
	ids := []string{}
	for _, snap := range list.Snapshots {
		ids = append(ids, snap.ID)
	}
	return ids
}

// TestScheduleInstants checks the instants a schedule names, before and after a given one.
func TestScheduleInstants(t *testing.T) {
	cases := []struct {
		name           string
		plan           schedule
		now, was, next string
	}{
		{"hourly, past the minute", schedule{Frequency: "hourly", Minute: 30}, "12-24 12:45:00", "12-24 12:30:00", "12-24 13:30:00"},
		{"hourly, before the minute", schedule{Frequency: "hourly", Minute: 30}, "12-24 12:15:00", "12-24 11:30:00", "12-24 12:30:00"},
		{"hourly, on the minute", schedule{Frequency: "hourly", Minute: 30}, "12-24 12:30:00", "12-24 12:30:00", "12-24 13:30:00"},
		{"daily, later that day", schedule{Frequency: "daily", Hour: 2}, "12-24 12:00:00", "12-24 02:00:00", "12-25 02:00:00"},
		{"daily, earlier that day", schedule{Frequency: "daily", Hour: 2}, "12-24 01:59:59", "12-23 02:00:00", "12-24 02:00:00"},
		{"daily, over a month end", schedule{Frequency: "daily", Hour: 23}, "12-01 00:30:00", "11-30 23:00:00", "12-01 23:00:00"},
		{"weekly, mid week", schedule{Frequency: "weekly", Weekday: 0, Hour: 3, Minute: 15}, "12-24 12:00:00", "12-20 03:15:00", "12-27 03:15:00"},
		{"weekly, that day but earlier", schedule{Frequency: "weekly", Weekday: 0, Hour: 3, Minute: 15}, "12-20 03:14:00", "12-13 03:15:00", "12-20 03:15:00"},
	}
	for _, c := range cases {
		now := at(t, c.now)
		if got := c.plan.previous(now); !got.Equal(at(t, c.was)) {
			t.Errorf("%s: previous is %s, want %s", c.name, got, c.was)
		}
		if got := c.plan.next(now); !got.Equal(at(t, c.next)) {
			t.Errorf("%s: next is %s, want %s", c.name, got, c.next)
		}
	}
}

// TestScheduleIsReadAndSet checks what the panel reads before and after it sets a schedule.
func TestScheduleIsReadAndSet(t *testing.T) {
	s := newScheduleSetup(t)
	proposed := `{"enabled":false,"frequency":"daily","weekday":0,"hour":2,"minute":0,"keep":7,"lastError":""}`
	if status, answer := s.send(t, http.MethodGet, schedulePath, "", nil); status != http.StatusOK || answer != proposed {
		t.Errorf("no schedule: got %d %s, want 200 %s", status, answer, proposed)
	}
	set := `{"enabled":true,"frequency":"hourly","weekday":0,"hour":0,"minute":0,"keep":2,"next":"2026-12-24T13:00:00Z","lastError":""}`
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK || answer != set {
		t.Errorf("set: got %d %s, want 200 %s", status, answer, set)
	}
	if status, answer := s.send(t, http.MethodGet, schedulePath, "", nil); status != http.StatusOK || answer != set {
		t.Errorf("read back: got %d %s, want 200 %s", status, answer, set)
	}
	if status, answer := s.send(t, http.MethodPatch, schedulePath, `{"enabled":false}`, nil); status != http.StatusOK || answer != proposed {
		t.Errorf("turn off: got %d %s, want 200 %s", status, answer, proposed)
	}
	if got := s.tick(t, "12-24 15:00:00"); len(got) != 0 {
		t.Errorf("a schedule that was turned off took %v", got)
	}
}

// TestScheduleRefusals checks every refused schedule, and that none is stored.
func TestScheduleRefusals(t *testing.T) {
	cases := []struct {
		name, path, body string
		headers          map[string]string
		status           int
	}{
		{"unknown frequency", schedulePath, `{"enabled":true,"frequency":"monthly","keep":2}`, nil, http.StatusBadRequest},
		{"weekday", schedulePath, `{"enabled":true,"frequency":"weekly","weekday":7,"keep":2}`, nil, http.StatusBadRequest},
		{"hour", schedulePath, `{"enabled":true,"frequency":"daily","hour":24,"keep":2}`, nil, http.StatusBadRequest},
		{"minute", schedulePath, `{"enabled":true,"frequency":"hourly","minute":60,"keep":2}`, nil, http.StatusBadRequest},
		{"nothing kept", schedulePath, `{"enabled":true,"frequency":"hourly","keep":0}`, nil, http.StatusBadRequest},
		{"too many kept", schedulePath, `{"enabled":true,"frequency":"hourly","keep":101}`, nil, http.StatusBadRequest},
		{"half an hour", schedulePath, `{"enabled":true,"frequency":"daily","hour":2.5,"keep":2}`, nil, http.StatusBadRequest},
		{"no body", schedulePath, "", nil, http.StatusBadRequest},
		{"viewer", schedulePath, hourlyBody, map[string]string{"X-UserRole": "viewer"}, http.StatusForbidden},
		{"unknown LUN", "ext/luns/nope/snapshot-schedule", hourlyBody, nil, http.StatusNotFound},
		{"image kept elsewhere", "ext/luns/" + testkit.Serial + "/snapshot-schedule", hourlyBody, nil, http.StatusConflict},
	}
	s := newScheduleSetup(t)
	for _, c := range cases {
		if status, answer := s.send(t, http.MethodPatch, c.path, c.body, c.headers); status != c.status {
			t.Errorf("%s: got %d %s, want %d", c.name, status, answer, c.status)
		}
	}
	if _, err := os.Stat(schedulesPath(s.lunDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused schedule was stored: %v", err)
	}
	if status, _ := s.send(t, http.MethodGet, "ext/luns/nope/snapshot-schedule", "", nil); status != http.StatusNotFound {
		t.Errorf("schedule of an unknown LUN: got %d, want 404", status)
	}
}

// TestScheduledSnapshots checks that a snapshot is taken once per instant of
// the schedule, and that only scheduled snapshots make room for newer ones.
func TestScheduledSnapshots(t *testing.T) {
	s := newScheduleSetup(t)
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	steps := []struct {
		instant string
		byHand  bool
		want    []string
	}{
		{"12-24 12:59:59", false, []string{}},
		{"12-24 13:00:10", false, []string{"20261224T130010Z-auto"}},
		{"12-24 13:00:40", false, []string{"20261224T130010Z-auto"}},
		{"12-24 13:30:00", true, []string{"20261224T130010Z-auto", "20261224T133000Z"}},
		{"12-24 14:00:05", false, []string{"20261224T130010Z-auto", "20261224T133000Z", "20261224T140005Z-auto"}},
		{"12-24 15:00:00", false, []string{"20261224T133000Z", "20261224T140005Z-auto", "20261224T150000Z-auto"}},
	}
	for _, step := range steps {
		if step.byHand {
			*s.clock = at(t, step.instant)
			if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
				t.Fatalf("snapshot by hand: %d %s", status, answer)
			}
		}
		if got := s.tick(t, step.instant); !reflect.DeepEqual(got, step.want) {
			t.Errorf("at %s: snapshots are %v, want %v", step.instant, got, step.want)
		}
	}
}

// TestScheduledSnapshotFailureIsShown checks that a failure is tried once per
// instant, shown to the panel, and cleared by the next success.
func TestScheduledSnapshotFailureIsShown(t *testing.T) {
	s := newScheduleSetup(t)
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	vol(s.wr).free = func(string) (int64, error) { return 1, nil }
	if got := s.tick(t, "12-24 13:00:00"); len(got) != 0 {
		t.Errorf("snapshot taken on a full volume: %v", got)
	}
	if _, answer := s.send(t, http.MethodGet, schedulePath, "", nil); !strings.Contains(answer, "free space") {
		t.Errorf("the failure is not shown: %s", answer)
	}
	vol(s.wr).free = storage.FreeBytes
	if got := s.tick(t, "12-24 13:30:00"); len(got) != 0 {
		t.Errorf("a failed instant was tried again: %v", got)
	}
	if got := s.tick(t, "12-24 14:00:00"); len(got) != 1 {
		t.Errorf("next instant: snapshots are %v, want one", got)
	}
	if _, answer := s.send(t, http.MethodGet, schedulePath, "", nil); !strings.Contains(answer, `"lastError":""`) {
		t.Errorf("the failure is still shown after a success: %s", answer)
	}
	if *s.clones != 1 {
		t.Errorf("%d copies were made, want 1", *s.clones)
	}
}

// TestMissedInstantsAreCaughtUpOnce checks a service that was stopped for
// days, then started again: the snapshot already taken is not taken twice.
func TestMissedInstantsAreCaughtUpOnce(t *testing.T) {
	s := newScheduleSetup(t)
	daily := `{"enabled":true,"frequency":"daily","hour":2,"minute":0,"keep":7}`
	if status, answer := s.send(t, http.MethodPatch, schedulePath, daily, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	if got := s.tick(t, "12-27 09:00:00"); !reflect.DeepEqual(got, []string{"20261227T090000Z-auto"}) {
		t.Errorf("after three missed days: snapshots are %v, want one", got)
	}
	s.wr.attempts = nil
	if got := s.tick(t, "12-27 09:05:00"); len(got) != 1 {
		t.Errorf("after a restart: snapshots are %v, want the same one", got)
	}
}

// TestSchedulesOfDeletedLUNsAreDropped checks that a schedule does not
// outlive its LUN, and that a damaged schedule file is reported.
func TestSchedulesOfDeletedLUNsAreDropped(t *testing.T) {
	s := newScheduleSetup(t)
	gone := map[string]plan{"serial-gone": {schedule: schedule{Frequency: "hourly", Keep: 1}}}
	if err := saveSchedules(s.lunDir, gone); err != nil {
		t.Fatal(err)
	}
	if got := s.tick(t, "12-24 13:00:00"); len(got) != 0 {
		t.Errorf("the schedule of another LUN took %v", got)
	}
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	plans, err := loadSchedules(s.lunDir)
	if err != nil || len(plans) != 1 || plans["serial-db1"].Keep != 2 {
		t.Errorf("stored schedules are %v (%v), want the one of db1", plans, err)
	}
	testkit.Put(t, schedulesPath(s.lunDir), "{not json")
	if err := s.wr.takeDue(); err == nil {
		t.Error("a damaged schedule file was not reported")
	}
	if status, _ := s.send(t, http.MethodGet, schedulePath, "", nil); status != http.StatusInternalServerError {
		t.Errorf("read with a damaged file: got %d, want 500", status)
	}
	if status, _ := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusInternalServerError {
		t.Errorf("set with a damaged file: got %d, want 500", status)
	}
}

// TestRunSchedulesUntilCancelled checks the loop that follows the schedules.
func TestRunSchedulesUntilCancelled(t *testing.T) {
	s := newScheduleSetup(t)
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	*s.clock = at(t, "12-24 13:00:00")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		afterEach(ctx, 5*time.Millisecond, "scheduled snapshots", s.wr.takeDue)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, answer := s.send(t, http.MethodGet, snapshotsPath, "", nil)
		if strings.Contains(answer, "20261224T130000Z-auto") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no scheduled snapshot within 5 s: %s", answer)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop when cancelled")
	}
}

// TestSchedulesNeedWrites checks that a service that applies no change has no schedule to show.
func TestSchedulesNeedWrites(t *testing.T) {
	srv, _ := testServer(t, testkit.FakeLIO(t), oneNIC)
	if status, _ := do(t, srv, http.MethodGet, web.APIPrefix+"ext/luns/"+testkit.Serial+"/snapshot-schedule", "", testkit.User); status != http.StatusNotImplemented {
		t.Errorf("got %d, want 501", status)
	}
}

// TestDeleteAllSnapshots checks that every snapshot of a LUN goes at once,
// by hand or scheduled, and nothing else: then the LUN can be deleted.
func TestDeleteAllSnapshots(t *testing.T) {
	s := newScheduleSetup(t)
	if status, answer := s.send(t, http.MethodDelete, snapshotsPath, "", nil); status != http.StatusOK || answer != `{"deleted":0}` {
		t.Errorf("nothing to delete: got %d %s, want 200 {\"deleted\":0}", status, answer)
	}
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot by hand: %d %s", status, answer)
	}
	if got := s.tick(t, "12-24 13:00:00"); len(got) != 2 {
		t.Fatalf("snapshots are %v, want one by hand and one scheduled", got)
	}
	notes := filepath.Join(s.lunDir, snapshotDir, "db1", "notes.txt")
	testkit.Put(t, notes, "kept")
	for _, refused := range []struct {
		path    string
		headers map[string]string
		status  int
	}{
		{snapshotsPath, map[string]string{"X-UserRole": "viewer"}, http.StatusForbidden},
		{"ext/luns/nope/snapshots", nil, http.StatusNotFound},
		{"ext/luns/" + testkit.Serial + "/snapshots", nil, http.StatusConflict},
	} {
		if status, answer := s.send(t, http.MethodDelete, refused.path, "", refused.headers); status != refused.status {
			t.Errorf("%s: got %d %s, want %d", refused.path, status, answer, refused.status)
		}
	}
	if status, answer := s.send(t, http.MethodDelete, snapshotsPath, "", nil); status != http.StatusOK || answer != `{"deleted":2}` {
		t.Errorf("delete all: got %d %s, want 200 {\"deleted\":2}", status, answer)
	}
	if got := s.tick(t, "12-24 13:00:30"); len(got) != 0 {
		t.Errorf("snapshots left: %v", got)
	}
	if _, err := os.Stat(notes); err != nil {
		t.Errorf("a file that is not a snapshot was deleted: %v", err)
	}
	if err := os.Remove(notes); err != nil {
		t.Fatal(err)
	}
	if status, answer := s.send(t, http.MethodDelete, snapshotsPath, "", nil); status != http.StatusOK {
		t.Errorf("delete all again: got %d %s, want 200", status, answer)
	}
	if _, err := os.Stat(filepath.Dir(notes)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the empty snapshot directory is still there: %v", err)
	}
	if plans, err := loadSchedules(s.lunDir); err != nil || len(plans) != 1 {
		t.Errorf("the schedule did not stay: %v (%v)", plans, err)
	}
	if status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil); status != http.StatusOK {
		t.Errorf("delete the LUN afterwards: got %d %s, want 200", status, answer)
	}
}

// TestDeletingALUNDeletesItsSnapshots checks that a deleted LUN leaves
// nothing behind: neither its snapshots, nor their directory, nor its image,
// nor its schedule.
func TestDeletingALUNDeletesItsSnapshots(t *testing.T) {
	s := newScheduleSetup(t)
	if status, answer := s.send(t, http.MethodPatch, schedulePath, hourlyBody, nil); status != http.StatusOK {
		t.Fatalf("set: %d %s", status, answer)
	}
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot by hand: %d %s", status, answer)
	}
	if got := s.tick(t, "12-24 13:00:00"); len(got) != 2 {
		t.Fatalf("snapshots are %v, want one by hand and one scheduled", got)
	}
	if status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil); status != http.StatusOK || answer != "{}" {
		t.Fatalf("delete the LUN: got %d %s, want 200 {}", status, answer)
	}
	for _, gone := range []string{filepath.Join(s.lunDir, snapshotDir, "db1"), filepath.Join(s.lunDir, "db1.img")} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	plans, err := loadSchedules(s.lunDir)
	if err != nil || len(plans) != 0 {
		t.Errorf("schedules after the delete: %v %v, want none", plans, err)
	}
}

// TestDeletingALUNKeepsWhatItCannotDelete checks that a snapshot that cannot
// be deleted is reported, and that the image of the LUN stays.
func TestDeletingALUNKeepsWhatItCannotDelete(t *testing.T) {
	s := newScheduleSetup(t)
	if status, answer := s.send(t, http.MethodPost, snapshotsPath, "", nil); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, answer)
	}
	// A directory that has the name of a snapshot and holds a file cannot be removed as one.
	testkit.Put(t, filepath.Join(s.lunDir, snapshotDir, "db1", "20260101T000000Z.img", "inside"), "kept")
	status, answer := s.send(t, http.MethodDelete, "luns/serial-db1", "", nil)
	if status != http.StatusInternalServerError {
		t.Errorf("delete with a snapshot that stays: got %d %s, want 500", status, answer)
	}
	if _, err := os.Stat(filepath.Join(s.lunDir, "db1.img")); err != nil {
		t.Errorf("the image was deleted although a snapshot remains: %v", err)
	}
}
